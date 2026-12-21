package critical_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	ck "github.com/open-rails/contentkit"
	"github.com/open-rails/contentkit/catalog"
	"github.com/open-rails/migratekit"
)

// A release keeps running on a schema a newer release migrated further, as an
// old pod in a rolling update, a job on an older image or a rollback does. The
// newer release's migrations are recorded by MigrateKit under ContentKit's own
// ledger identities, as that release's migrator records them.
func TestNewerMigrationHistoryRuns(t *testing.T) {
	accounts := "ckc_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:20] + "_accounts"
	w := newWorld(t, func(c *ck.Config) { c.Accounts = &ck.AccountsConfig{Schema: accounts} })
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if _, err := w.pool.Exec(ctx, "DROP SCHEMA IF EXISTS "+pgx.Identifier{accounts}.Sanitize()+" CASCADE"); err != nil {
			t.Errorf("drop account schema: %v", err)
		}
	})
	a := w.apps[0]
	attachMedia(t, w, a)
	t.Run("account_events_advance_the_stream_once", func(t *testing.T) {
		ctx := t.Context()
		tx, err := w.pool.Begin(ctx)
		must(t, err)
		defer tx.Rollback(ctx)
		q := pgx.Identifier{accounts}.Sanitize()
		_, err = tx.Exec(ctx, `INSERT INTO `+q+`.eventlog_pending
(source, scope, id, event_source, event_type, version, occurred_at, data)
SELECT 'accounts', 'test-scope', id, 'contentkit', 'media.processing.completed', 1, now(), '{}'
FROM unnest(ARRAY['first', 'second', 'first', 'third']) AS id;`)
		must(t, err)
		_, err = tx.Exec(ctx, "SET CONSTRAINTS ALL IMMEDIATE")
		must(t, err)
		var ids []string
		must(t, tx.QueryRow(ctx, "SELECT array_agg(id ORDER BY position) FROM "+q+".eventlog_events WHERE scope = 'test-scope'").Scan(&ids))
		var position, updates int64
		var head string
		must(t, tx.QueryRow(ctx, "SELECT position, head_id FROM "+q+".eventlog_streams WHERE scope = 'test-scope'").Scan(&position, &head))
		if !slices.Equal(ids, []string{"first", "second", "third"}) || position != 3 || head != "third" {
			t.Fatalf("account events or head changed: %v, position=%d head=%s", ids, position, head)
		}
		must(t, tx.QueryRow(ctx, `SELECT n_tup_upd FROM pg_stat_xact_user_tables WHERE schemaname = $1 AND relname = 'eventlog_streams'`, accounts).Scan(&updates))
		if updates != 1 {
			t.Fatalf("flushed 3 distinct account events in %d stream updates, want 1", updates)
		}
	})
	ledgers := []struct{ app, schema, table string }{
		{"contentkit", w.schema, "content_items"},
		{"contentkit-accounts", accounts, "content_account_avatar_placement"},
		{"contentkit-media-worker", a.cfg.Media.WorkerSchema, "encode_run"},
	}
	// shipped is each ledger's newest migration of this release.
	shipped := map[string]int64{}
	newer := map[string][2]string{}
	db := stdlib.OpenDBFromPool(w.pool)
	t.Cleanup(func() { _ = db.Close() })
	for _, l := range ledgers {
		var last int64
		must(t, w.pool.QueryRow(t.Context(), `SELECT max(sequence) FROM public.migrations WHERE app = $1 AND database = 'postgres' AND schema = $2`, l.app, l.schema).Scan(&last))
		shipped[l.app] = last
		expand, contract := fmt.Sprintf("%04d_newer_release_expand.up.sql", last+1), fmt.Sprintf("%04d_newer_release_contract.up.sql", last+2)
		newer[l.app] = [2]string{expand, contract}
		// The newer release widens a table this release reads and writes,
		// then contracts what only it used.
		must(t, migratekit.NewPostgres(db, l.app).WithSchema(l.schema).WithImmutableMigrations().ApplyMigrations(t.Context(), []migratekit.Migration{
			{Name: expand, Content: "ALTER TABLE " + l.table + " ADD COLUMN newer_release_note text;\nCREATE TABLE newer_release_rows (id bigint PRIMARY KEY);\n"},
			{Name: contract, Content: "DROP TABLE newer_release_rows;\n"},
		}))
	}
	ledger := func(t *testing.T) string {
		t.Helper()
		var rows string
		must(t, w.pool.QueryRow(t.Context(), `SELECT coalesce(jsonb_agg(to_jsonb(m) ORDER BY m.app, m.schema, m.sequence), '[]')::text FROM public.migrations m
WHERE m.database = 'postgres' AND (m.app, m.schema) IN (($1, $2), ($3, $4), ($5, $6))`,
			ledgers[0].app, ledgers[0].schema, ledgers[1].app, ledgers[1].schema, ledgers[2].app, ledgers[2].schema).Scan(&rows))
		return rows
	}

	t.Run("CK-J01-S22_a_schema_a_newer_release_migrated_further_keeps_an_older_release_running", func(t *testing.T) {
		before := ledger(t)
		for _, l := range ledgers {
			if !strings.Contains(before, newer[l.app][1]) {
				t.Fatalf("the newer release's migrations are not recorded for %s: %s", l.app, before)
			}
		}
		must(t, ck.MigratePostgres(t.Context(), w.pool, a.cfg))
		logs := &syncLog{}
		deps := a.deps
		deps.Logger = slog.New(slog.NewJSONHandler(logs, nil))
		prepared := a.cfg
		prepared.Database.SkipMigrations = true
		replica, err := ck.New(t.Context(), prepared, deps)
		must(t, err)
		t.Cleanup(func() { must(t, replica.Close(context.Background())) })
		kinds, err := ck.NewClient(mountEngine(t, replica).URL+"/content", nil).GetKinds(t.Context())
		must(t, err)
		if len(kinds.Kinds) != 2 {
			t.Fatalf("an older release on a newer schema served another model: %+v", kinds)
		}
		created, err := replica.Client().PostContents(t.Context(), catalog.ContentInput{Kind: "article", Versions: []catalog.VersionInput{{Languages: []string{"en"}, Text: map[string]catalog.VersionText{"en": {Title: "Written by an older release"}}}}})
		must(t, err)
		migrating := a.cfg
		migrating.Database.SkipMigrations = false
		rolledBack, err := ck.New(t.Context(), migrating, deps)
		must(t, err)
		t.Cleanup(func() { must(t, rolledBack.Close(context.Background())) })
		got, err := rolledBack.Client().GetContent(t.Context(), created.ID, ck.GetContentQuery{})
		must(t, err)
		if got.ID != created.ID || got.Title != "Written by an older release" {
			t.Fatalf("an older release on a newer schema read another item: %+v", got)
		}
		if after := ledger(t); after != before {
			t.Fatalf("an older release rewrote the ledger of a newer schema:\nbefore %s\nafter  %s", before, after)
		}
		records := logs.records(t)
		for _, l := range ledgers {
			for i, level := range []string{"INFO", "WARN"} {
				if !reportsNewer(records, level, l.app, l.schema, newer[l.app][i]) {
					t.Errorf("%s ledger in %s: no %s record names %s: %s", l.app, l.schema, level, newer[l.app][i], logs.String())
				}
			}
		}
	})

	t.Run("CK-J01-S23_a_newer_schema_still_refuses_an_edited_or_missing_migration_of_this_release", func(t *testing.T) {
		catalogLast := shipped["contentkit"]
		if catalogLast < 2 {
			t.Fatalf("the catalog ships no migration after its baseline to edit: %d", catalogLast)
		}
		const row = `app = 'contentkit' AND database = 'postgres' AND schema = $1 AND sequence = $2`
		var digest string
		must(t, w.pool.QueryRow(t.Context(), `SELECT content_sha256 FROM public.migrations WHERE `+row, w.schema, catalogLast).Scan(&digest))
		_, err := w.pool.Exec(t.Context(), `UPDATE public.migrations SET content_sha256 = repeat('0', 64) WHERE `+row, w.schema, catalogLast)
		must(t, err)
		prepared := a.cfg
		prepared.Database.SkipMigrations = true
		refused := func(t *testing.T, schema, unwanted string, want ...string) {
			t.Helper()
			for name, err := range map[string]error{"MigratePostgres": ck.MigratePostgres(t.Context(), w.pool, a.cfg), "New": newEngineError(t, prepared, a.deps)} {
				ok := err != nil && !errors.Is(err, ck.ErrMigrationsRequired) && strings.Contains(err.Error(), schema) && (unwanted == "" || !strings.Contains(err.Error(), unwanted))
				for _, s := range want {
					ok = ok && strings.Contains(err.Error(), s)
				}
				if !ok {
					t.Fatalf("%s on a newer schema: %v", name, err)
				}
			}
		}
		refused(t, w.schema, "", "edited migration", "rebuild it")
		_, err = w.pool.Exec(t.Context(), `UPDATE public.migrations SET content_sha256 = $3 WHERE `+row, w.schema, catalogLast, digest)
		must(t, err)
		// A newer history without one of this release's migrations does not
		// continue it; rebuilding would lose the newer release's data.
		_, err = w.pool.Exec(t.Context(), `DELETE FROM public.migrations WHERE app = 'contentkit-accounts' AND database = 'postgres' AND schema = $1 AND sequence = $2`, accounts, shipped["contentkit-accounts"])
		must(t, err)
		refused(t, accounts, "rebuild", "not this release's")
	})
}

// newEngineError starts an engine that must be refused, closing one that is not.
func newEngineError(t *testing.T, cfg ck.Config, deps ck.Deps) error {
	t.Helper()
	engine, err := ck.New(t.Context(), cfg, deps)
	if engine != nil {
		must(t, engine.Close(context.Background()))
		if err == nil {
			return errors.New("an engine started")
		}
	}
	return err
}

// syncLog is a log sink the engine's goroutines may share.
type syncLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *syncLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *syncLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

func (l *syncLog) records(t *testing.T) []map[string]any {
	t.Helper()
	var records []map[string]any
	for line := range strings.Lines(l.String()) {
		var record map[string]any
		must(t, json.Unmarshal([]byte(line), &record))
		records = append(records, record)
	}
	return records
}

func reportsNewer(records []map[string]any, level, app, schema, migration string) bool {
	for _, r := range records {
		names, _ := r["migrations"].(string)
		if r["level"] == level && r["ledger"] == app && r["schema"] == schema && strings.Contains(names, migration) {
			return true
		}
	}
	return false
}
