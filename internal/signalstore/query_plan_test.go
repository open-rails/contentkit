package signalstore

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
	"github.com/open-rails/contentkit/signal"
)

type recordedCall struct {
	ctx   context.Context
	query string
	args  []any
}

type recordingConn struct {
	execs   []recordedCall
	queries []recordedCall
}

func (c *recordingConn) Exec(ctx context.Context, query string, args ...any) error {
	c.execs = append(c.execs, recordedCall{ctx: ctx, query: query, args: args})
	return nil
}

func (c *recordingConn) Query(ctx context.Context, query string, args ...any) (driver.Rows, error) {
	c.queries = append(c.queries, recordedCall{ctx: ctx, query: query, args: args})
	return emptyRows{}, nil
}

type emptyRows struct{}

func (emptyRows) Next() bool                       { return false }
func (emptyRows) Scan(...any) error                { return nil }
func (emptyRows) ScanStruct(any) error             { return nil }
func (emptyRows) ColumnTypes() []driver.ColumnType { return nil }
func (emptyRows) Totals(...any) error              { return nil }
func (emptyRows) Columns() []string                { return nil }
func (emptyRows) Close() error                     { return nil }
func (emptyRows) Err() error                       { return nil }

func TestReadQueriesScopeErasuresAndApplyGuards(t *testing.T) {
	conn := &recordingConn{}
	st, err := NewStore(conn, "signals")
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	baseCtx := context.Background()
	sub := uuid.MustParse("11111111-1111-4111-8111-111111111111")
	from := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	to := from.Add(24 * time.Hour)

	if _, err := st.Outcomes(baseCtx, "t1", DefaultThresholds, []uuid.UUID{sub}, nil, from, to); err != nil {
		t.Fatalf("Outcomes: %v", err)
	}
	if _, err := st.Timeline(baseCtx, "t1", []uuid.UUID{sub}, nil, from, to); err != nil {
		t.Fatalf("Timeline: %v", err)
	}
	if _, _, err := st.Touched(baseCtx, "t1", from); err != nil {
		t.Fatalf("Touched: %v", err)
	}
	if _, err := st.ActiveSubjects(baseCtx, "t1", from); err != nil {
		t.Fatalf("ActiveSubjects: %v", err)
	}
	if len(conn.queries) != 4 {
		t.Fatalf("expected 4 queries, got %d", len(conn.queries))
	}

	const subjectErased = "a.subject NOT IN (SELECT subject FROM signals.erasures WHERE tenant = ? AND subject IN (SELECT subject FROM contentkit_subjects))"
	if !strings.Contains(conn.queries[0].query, subjectErased) {
		t.Fatalf("Outcomes must scope erasures to contentkit_subjects:\n%s", conn.queries[0].query)
	}
	if !strings.Contains(conn.queries[1].query, subjectErased) {
		t.Fatalf("Timeline must scope erasures to contentkit_subjects:\n%s", conn.queries[1].query)
	}
	if !strings.Contains(conn.queries[2].query, "subject NOT IN (SELECT subject FROM signals.erasures WHERE tenant = ?)") ||
		!strings.Contains(conn.queries[2].query, "ingested_at >= ? AND ts >= ?") {
		t.Fatalf("Touched must retain tenant-scoped erasures and partition/ingested bounds:\n%s", conn.queries[2].query)
	}
	for i, name := range []string{"Outcomes", "Timeline", "Touched", "ActiveSubjects"} {
		if conn.queries[i].ctx == baseCtx {
			t.Fatalf("%s did not attach ClickHouse query guard settings to context", name)
		}
	}

	// RebuildDay still scans whole-day activity without contentkit_subjects.
	rebuildSQL := st.outcomeSQL(true, false, "a.ts >= ? AND a.ts < ?")
	if strings.Contains(rebuildSQL, "contentkit_subjects") ||
		!strings.Contains(rebuildSQL, "a.subject NOT IN (SELECT subject FROM signals.erasures WHERE tenant = ?)") {
		t.Fatalf("RebuildDay outcomeSQL must stay tenant-scoped:\n%s", rebuildSQL)
	}
}

func TestPopularitySetsMemoryAndTimeLimits(t *testing.T) {
	conn := &recordingConn{}
	st, err := NewStore(conn, "signals")
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	from := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	until := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	_, err = st.Popularity(context.Background(), "t1", signal.PopularityQuery{
		Domain:   "main",
		Language: "en",
		Windows:  []time.Time{from},
		Until:    until,
		Quality:  map[string]map[string]float64{"gallery": {"good": 0.5}},
	})
	if err != nil {
		t.Fatalf("Popularity: %v", err)
	}
	if len(conn.queries) != 1 {
		t.Fatalf("expected 1 Popularity query, got %d", len(conn.queries))
	}
	q := conn.queries[0].query
	for _, want := range []string{
		"SETTINGS max_execution_time = 120, max_memory_usage = 2147483648",
		"tenant = ? AND domain = ? AND language = ? AND day >= toDate(?) AND day < toDate(?)",
	} {
		if !strings.Contains(q, want) {
			t.Fatalf("missing %q in Popularity SQL:\n%s", want, q)
		}
	}
}

func TestEraseChunksLargeBatches(t *testing.T) {
	conn := &recordingConn{}
	st, err := NewStore(conn, "signals")
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	subjects := make([]uuid.UUID, eraseBatch*2+17)
	for i := range subjects {
		subjects[i] = uuid.New()
	}
	if err := st.Erase(context.Background(), "t1", subjects, time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)); err != nil {
		t.Fatalf("Erase: %v", err)
	}
	if len(conn.execs) != 3 {
		t.Fatalf("expected 3 chunked Erase INSERTs for %d subjects, got %d", len(subjects), len(conn.execs))
	}
	wantArgs := []int{eraseBatch * 3, eraseBatch * 3, 17 * 3}
	for i, want := range wantArgs {
		if got := len(conn.execs[i].args); got != want {
			t.Fatalf("chunk %d: got %d args, want %d", i, got, want)
		}
	}
}
