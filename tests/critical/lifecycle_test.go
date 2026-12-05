package critical_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	ck "github.com/open-rails/contentkit"
	"github.com/open-rails/contentkit/catalog"
)

func TestHostLifecycle(t *testing.T) {
	w := newWorld(t)
	a := w.apps[0]
	appLifetime := t.Context()
	t.Run("CK-J01-S01_empty_migration_and_readiness", func(t *testing.T) {
		if a.engine.Scope() != *a.cfg.Scope {
			t.Fatal("engine reported another immutable app ownership binding")
		}
		if err := a.engine.Ready(t.Context()); err == nil {
			t.Fatal("unstarted engine reported ready")
		}
		must(t, a.engine.StartJobs(appLifetime))
		must(t, a.engine.Ready(t.Context()))
		if err := a.engine.Start(t.Context()); err == nil {
			t.Fatal("second Start created another worker owner")
		}
	})
	t.Run("CK-J01-S03_prepared_schema_can_start_read_only", func(t *testing.T) {
		cfg := a.cfg
		cfg.Database.SkipMigrations = true
		poolConfig := w.pool.Config().Copy()
		poolConfig.ConnConfig.RuntimeParams["default_transaction_read_only"] = "on"
		readOnly, err := pgxpool.NewWithConfig(t.Context(), poolConfig)
		must(t, err)
		defer readOnly.Close()
		_, err = readOnly.Exec(t.Context(), "CREATE TABLE "+w.schema+".must_not_exist(id integer)")
		var refused *pgconn.PgError
		if !errors.As(err, &refused) || refused.Code != "25006" {
			t.Fatalf("provider did not enforce read-only DDL: %v", err)
		}
		deps := a.deps
		deps.Postgres = readOnly
		replica, err := ck.New(t.Context(), cfg, deps)
		must(t, err)
		defer func() { must(t, replica.Close(context.Background())) }()
		model, err := replica.Client().GetKinds(t.Context())
		must(t, err)
		if len(model.Kinds) != 2 {
			t.Fatalf("prepared schema changed the public model: %+v", model)
		}
		cfg.Database.Schema = "ckc_missing"
		unprepared, err := ck.New(t.Context(), cfg, deps)
		if err == nil || unprepared != nil {
			t.Fatal("read-only startup accepted an unprepared schema")
		}
	})
	t.Run("CK-J01-S04_invalid_scope_refuses_before_serving", func(t *testing.T) {
		cfg := a.cfg
		cfg.Scope = &ck.Scope{TenantID: cfg.Scope.TenantID}
		bad, err := ck.New(t.Context(), cfg, a.deps)
		if err == nil || bad != nil {
			t.Fatal("zero app scope was accepted")
		}
		cfg = a.cfg
		cfg.Scope = nil
		bad, err = ck.New(t.Context(), cfg, a.deps)
		if err == nil || bad != nil {
			t.Fatal("missing scope was accepted")
		}
		for _, sample := range []struct {
			name   string
			change func(*ck.Deps)
		}{
			{"postgres", func(d *ck.Deps) { d.Postgres = nil }},
			{"authentication", func(d *ck.Deps) { d.Auth = nil }},
			{"authorization", func(d *ck.Deps) { d.Authorization = nil }},
		} {
			t.Run(sample.name, func(t *testing.T) {
				deps := a.deps
				sample.change(&deps)
				bad, err := ck.New(t.Context(), a.cfg, deps)
				if err == nil || bad != nil {
					t.Fatal("missing required dependency accepted")
				}
			})
		}
	})
	t.Run("CK-J01-S05_route_selection_is_enforced", func(t *testing.T) {
		selected, err := ck.ParseRouteGroups([]string{"content"})
		must(t, err)
		if _, err := ck.ParseRouteGroups([]string{"content", "unconfigured-group"}); err == nil {
			t.Fatal("unknown route group was silently admitted")
		}
		routes, err := a.engine.Routes(ck.Routes{Prefix: "/subset", Groups: selected})
		must(t, err)
		mux := http.NewServeMux()
		for _, route := range routes {
			mux.Handle(route.Path, route.Handler)
		}
		srv := httptest.NewServer(mux)
		defer srv.Close()
		included, err := ck.NewClient(srv.URL+"/subset", nil).GetKinds(t.Context())
		must(t, err)
		if len(included.Kinds) != 2 {
			t.Fatal("selected route positive control missing")
		}
		for _, path := range []string{"/subset/v1/entities", "/subset/v1/media/presets", "/wrong/v1/kinds"} {
			res, err := http.Get(srv.URL + path)
			must(t, err)
			res.Body.Close()
			if res.StatusCode != 404 {
				t.Fatalf("omitted %s returned %d", path, res.StatusCode)
			}
		}
		if _, err := a.engine.Routes(ck.Routes{}); err == nil {
			t.Fatal("empty route selection accepted")
		}
		if _, err := a.engine.Routes(ck.Routes{Prefix: "relative", Groups: ck.ContentRoutes}); err == nil {
			t.Fatal("relative mount accepted")
		}
	})
	t.Run("CK-J01-S08_reopen_preserves_data_and_borrowed_pool", func(t *testing.T) {
		b := w.apps[1]
		created, err := b.engine.Client().PostContents(t.Context(), catalog.ContentInput{Kind: "article", Versions: []catalog.VersionInput{{Languages: []string{"en"}, Text: map[string]catalog.VersionText{"en": {Title: "Persistent draft"}}}}})
		must(t, err)
		must(t, b.engine.Close(t.Context()))
		must(t, b.engine.Close(t.Context()))
		if err := b.engine.Ready(t.Context()); err == nil {
			t.Fatal("closed engine remained ready")
		}
		if err := b.engine.Start(t.Context()); err == nil {
			t.Fatal("closed engine restarted")
		}
		must(t, w.pool.Ping(t.Context()))
		cfg := b.cfg
		cfg.Database.SkipMigrations = true
		reopened, err := ck.New(t.Context(), cfg, b.deps)
		must(t, err)
		b.engine = reopened
		got, err := reopened.Client().GetContent(t.Context(), created.ID, ck.GetContentQuery{})
		must(t, err)
		if got.ID != created.ID || got.Title != "Persistent draft" {
			t.Fatalf("restart changed committed public content: %+v", got)
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		must(t, w.pool.Ping(ctx))
	})
}

// A schema an earlier migration history built is rebuilt, never migrated
// forward: migration and a SkipMigrations start refuse it, naming the
// baselines it predates and the rebuild.
func TestEarlierMigrationHistoryRefused(t *testing.T) {
	w := newWorld(t)
	a := w.apps[0]
	cfg := a.cfg
	cfg.Database.Schema = w.schema + "_earlier"
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		for _, schema := range []string{cfg.Database.Schema, cfg.Database.Schema + "_river"} {
			if _, err := w.pool.Exec(ctx, "DROP SCHEMA IF EXISTS "+pgx.Identifier{schema}.Sanitize()+" CASCADE"); err != nil {
				t.Errorf("drop schema: %v", err)
			}
		}
	})
	t.Run("CK-J01-S19_a_schema_an_earlier_history_built_is_refused_naming_the_rebuild", func(t *testing.T) {
		must(t, ck.MigratePostgres(t.Context(), w.pool, cfg))
		// As a pre-0.147 database records it: its 0001 had other content.
		tag, err := w.pool.Exec(t.Context(), `UPDATE public.migrations SET content_sha256 = repeat('0', 64)
WHERE app = 'contentkit' AND database = 'postgres' AND schema = $1 AND sequence = 1`, cfg.Database.Schema)
		must(t, err)
		if tag.RowsAffected() != 1 {
			t.Fatalf("ledger rows for the baseline: %d", tag.RowsAffected())
		}
		refused := func(err error) {
			t.Helper()
			if err == nil || errors.Is(err, ck.ErrMigrationsRequired) || !strings.Contains(err.Error(), "before 0.147.0's baselines") || !strings.Contains(err.Error(), "rebuild it") || !strings.Contains(err.Error(), cfg.Database.Schema) {
				t.Fatalf("earlier history: %v", err)
			}
		}
		refused(ck.MigratePostgres(t.Context(), w.pool, cfg))
		prepared := cfg
		prepared.Database.SkipMigrations = true
		engine, err := ck.New(t.Context(), prepared, a.deps)
		if engine != nil {
			t.Fatal("an engine started on an earlier history")
		}
		refused(err)
	})
}
