package domainpolicy

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/open-rails/contentkit/kinds"
)

func TestPoliciesSQLOmitsNoopClauses(t *testing.T) {
	sql, args := Policies{
		"gallery": {Required: []string{}, Blocked: []string{}},
		"blog":    {},
	}.SQL("f", "cv_domain")
	if sql != "true" {
		t.Fatalf("expected noop policies SQL to simplify to true, got %q", sql)
	}
	if len(args) != 0 {
		t.Fatalf("expected empty args for noop policies, got %v", args)
	}

	sql, args = Policies{
		"gallery": {Blocked: []string{"ent-1"}},
		"blog":    {},
	}.SQL("f", "cv_domain")
	if strings.Contains(sql, "@>") {
		t.Fatalf("did not expect empty Required containment clause in %q", sql)
	}
	if !strings.Contains(sql, "NOT (f.entity_ids && @cv_domain_0_blocked::text[])") {
		t.Fatalf("expected blocked overlap check in %q", sql)
	}
	if _, ok := args["cv_domain_0_required"]; ok {
		t.Fatalf("did not expect unused required arg in %v", args)
	}
}

type fakeEntityRow struct {
	kind, slug, id   string
	internal, active bool
}

type fakeDomainRows struct {
	pgx.Rows
	rows []fakeEntityRow
	idx  int
}

func (r *fakeDomainRows) Close()                                       {}
func (r *fakeDomainRows) Err() error                                   { return nil }
func (r *fakeDomainRows) CommandTag() pgconn.CommandTag                { return pgconn.CommandTag{} }
func (r *fakeDomainRows) FieldDescriptions() []pgconn.FieldDescription { return nil }
func (r *fakeDomainRows) Values() ([]any, error)                       { return nil, nil }
func (r *fakeDomainRows) RawValues() [][]byte                          { return nil }
func (r *fakeDomainRows) Conn() *pgx.Conn                              { return nil }
func (r *fakeDomainRows) Next() bool {
	if r.idx >= len(r.rows) {
		return false
	}
	r.idx++
	return true
}
func (r *fakeDomainRows) Scan(dest ...any) error {
	row := r.rows[r.idx-1]
	*dest[0].(*string) = row.kind
	*dest[1].(*string) = row.slug
	*dest[2].(*string) = row.id
	*dest[3].(*bool) = row.internal
	*dest[4].(*bool) = row.active
	return nil
}

type fakeDomainQuerier struct {
	calls atomic.Int32
	rows  map[string][]fakeEntityRow
}

func (q *fakeDomainQuerier) Query(_ context.Context, _ string, args ...any) (pgx.Rows, error) {
	q.calls.Add(1)
	tenant := args[0].(string)
	return &fakeDomainRows{rows: append([]fakeEntityRow(nil), q.rows[tenant]...)}, nil
}

func TestCacheHitsAndInvalidatesOnWrite(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	c := NewCache(30 * time.Second)
	c.now = func() time.Time { return now }

	q := &fakeDomainQuerier{
		rows: map[string][]fakeEntityRow{
			"tenant-a": {{kind: "tag", slug: "nsfw", id: "ent-a1", internal: false, active: true}},
			"tenant-b": {{kind: "tag", slug: "nsfw", id: "ent-b1", internal: false, active: true}},
		},
	}
	toggle := true
	domain := kinds.Domain{
		Name:    "main",
		Filters: []kinds.ContentFilter{{Entity: kinds.EntityRef{Kind: "tag", Slug: "nsfw"}, Visible: false, UserToggle: &toggle}},
	}
	ctx := context.Background()

	p1, err := c.Resolve(ctx, q, "ck.content_entities", "tenant-a", domain, []string{"gallery"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := p1["gallery"].Toggles["ent-a1"]; !ok {
		t.Fatalf("expected ent-a1 toggle, got %+v", p1["gallery"])
	}

	// Cache hit returns the cached immutable Policies with zero allocations.
	p2, err := c.Resolve(ctx, q, "ck.content_entities", "tenant-a", domain, []string{"gallery"})
	if err != nil {
		t.Fatal(err)
	}
	if q.calls.Load() != 1 {
		t.Fatalf("expected cache hit on second Resolve, got %d queries", q.calls.Load())
	}
	if _, ok := p2["gallery"].Toggles["ent-a1"]; !ok {
		t.Fatalf("expected cached ent-a1 toggle, got %+v", p2["gallery"])
	}
	applies := []string{"gallery"}
	if allocs := testing.AllocsPerRun(50, func() {
		_, _ = c.Resolve(ctx, q, "ck.content_entities", "tenant-a", domain, applies)
	}); allocs != 0 {
		t.Fatalf("expected 0 allocs on domainpolicy cache hit, got %v", allocs)
	}

	// Tenant isolation: tenant-b resolves independently.
	pb, err := c.Resolve(ctx, q, "ck.content_entities", "tenant-b", domain, []string{"gallery"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := pb["gallery"].Toggles["ent-b1"]; !ok {
		t.Fatalf("tenant-b saw wrong entity: %+v", pb["gallery"])
	}
	if q.calls.Load() != 2 {
		t.Fatalf("expected 2 total queries across two tenants, got %d", q.calls.Load())
	}

	// Admin write invalidates tenant-a immediately without evicting tenant-b.
	q.rows["tenant-a"] = []fakeEntityRow{{kind: "tag", slug: "nsfw", id: "ent-a2", internal: false, active: true}}
	c.Invalidate("ck.content_entities", "tenant-a")

	p3, err := c.Resolve(ctx, q, "ck.content_entities", "tenant-a", domain, []string{"gallery"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := p3["gallery"].Toggles["ent-a2"]; !ok {
		t.Fatalf("expected invalidated tenant-a to see ent-a2, got %+v", p3["gallery"])
	}
	if q.calls.Load() != 3 {
		t.Fatalf("expected 3 queries after tenant-a invalidation, got %d", q.calls.Load())
	}

	// tenant-b must still hit cache.
	if _, err := c.Resolve(ctx, q, "ck.content_entities", "tenant-b", domain, []string{"gallery"}); err != nil {
		t.Fatal(err)
	}
	if q.calls.Load() != 3 {
		t.Fatalf("invalidating tenant-a evicted tenant-b: queries=%d, want 3", q.calls.Load())
	}

	// Advancing past TTL triggers refresh.
	now = now.Add(31 * time.Second)
	if _, err := c.Resolve(ctx, q, "ck.content_entities", "tenant-b", domain, []string{"gallery"}); err != nil {
		t.Fatal(err)
	}
	if q.calls.Load() != 4 {
		t.Fatalf("expected refresh after TTL expiry, got %d queries", q.calls.Load())
	}
}
