package discoverystore

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgconn/ctxwatch"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/open-rails/authkit/auth"
	"github.com/open-rails/contentkit/access"
	discovery "github.com/open-rails/contentkit/discovery"
	"github.com/open-rails/contentkit/entities"
	catalogstore "github.com/open-rails/contentkit/internal/catalogstore"
	entitlement "github.com/open-rails/contentkit/internal/entitlement"
	entitystore "github.com/open-rails/contentkit/internal/entitystore"
	"github.com/open-rails/contentkit/internal/gate"
	"github.com/open-rails/contentkit/internal/migrations"
	"github.com/open-rails/contentkit/internal/search"
	"github.com/open-rails/contentkit/kinds"
)

type pgSummaryAuth struct {
	staffUsers    map[string]bool
	channelScopes map[string]map[string]map[string]bool // userID -> scope -> perm -> allowed
}

func (a pgSummaryAuth) Authenticate(*http.Request) (auth.Verified, error) {
	return nil, auth.ErrUnauthenticated
}
func (a pgSummaryAuth) ResolveScopedActor(_ context.Context, v auth.Verified) (gate.ScopedActor, error) {
	if v == nil {
		return gate.ScopedActor{}, nil
	}
	sub := v.Identity().Subject
	return gate.ScopedActor{ActorID: sub, AccountID: sub}, nil
}
func (a pgSummaryAuth) Authorize(_ context.Context, v auth.Verified, scope, perm string) (bool, error) {
	if v == nil {
		return false, nil
	}
	uid := v.Identity().Subject
	if scope == "" {
		return a.staffUsers[uid], nil
	}
	if a.staffUsers[uid] {
		return true, nil
	}
	return a.channelScopes[uid][scope][perm], nil
}

type pgSummaryScopes struct {
	tenant        string
	channelScopes map[string]map[string]map[string]bool
}

func (s pgSummaryScopes) Provision(context.Context, []entities.Scope) error { return nil }
func (s pgSummaryScopes) ContentKitScope() (string, string)                 { return s.tenant, s.tenant }
func (s pgSummaryScopes) Retire(context.Context, []string) error            { return nil }
func (s pgSummaryScopes) HoldingScopes(_ context.Context, user string, _, scopeIDs []string) (map[string][]string, error) {
	out := map[string][]string{}
	for _, id := range scopeIDs {
		for perm, ok := range s.channelScopes[user][id] {
			if ok {
				out[id] = append(out[id], perm)
			}
		}
	}
	return out, nil
}

type pgSummaryVerified struct{ id string }

func (v pgSummaryVerified) Identity() auth.Identity { return auth.Identity{Subject: v.id} }

type pgSummaryBilling struct {
	held map[string][]string // subject -> held keys
}

func (b pgSummaryBilling) Held(_ context.Context, subject string, q access.Query) (access.Answer, error) {
	ans := access.Answer{Keys: map[string]bool{}, Held: map[string]access.HeldKeys{}}
	keys := b.held[subject]
	for _, k := range q.Keys {
		ans.Keys[k] = slices.Contains(keys, k)
	}
	for _, p := range q.Prefixes {
		var matched []string
		for _, k := range keys {
			if strings.HasPrefix(k, p) {
				matched = append(matched, k)
			}
		}
		ans.Held[p] = access.HeldKeys{Keys: matched}
	}
	return ans, nil
}

func openDiscoveryTestPG(t *testing.T) (*pgxpool.Pool, string) {
	t.Helper()
	dsn := os.Getenv("CONTENTKIT_TEST_URL")
	if dsn == "" {
		t.Skip("CONTENTKIT_TEST_URL is required for Postgres discovery integration tests")
	}
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatalf("connect postgres: %v", err)
	}
	t.Cleanup(pool.Close)

	schema := "ck_it_disc_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	qs := pgx.Identifier{schema}.Sanitize()
	if _, err := pool.Exec(t.Context(), "CREATE SCHEMA "+qs); err != nil {
		t.Fatalf("create schema: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if _, err := pool.Exec(ctx, "DROP SCHEMA IF EXISTS "+qs+" CASCADE"); err != nil {
			t.Errorf("drop schema %s: %v", schema, err)
		}
	})

	var hasPGroonga bool
	if err := pool.QueryRow(t.Context(), `SELECT EXISTS (SELECT 1 FROM pg_available_extensions WHERE name = 'pgroonga')`).Scan(&hasPGroonga); err != nil {
		t.Fatalf("check pgroonga: %v", err)
	}
	applyFile := func(name string, stripPGroonga bool) {
		raw, err := fs.ReadFile(migrations.Postgres, name)
		if err != nil {
			t.Fatalf("read migration %s: %v", name, err)
		}
		sql := string(raw)
		if stripPGroonga {
			var kept []string
			for line := range strings.Lines(sql) {
				if strings.Contains(strings.ToLower(line), "pgroonga") {
					continue
				}
				kept = append(kept, line)
			}
			sql = strings.Join(kept, "")
		}
		tx, err := pool.Begin(t.Context())
		if err != nil {
			t.Fatalf("begin %s: %v", name, err)
		}
		defer tx.Rollback(t.Context())
		if _, err := tx.Exec(t.Context(), "SET LOCAL search_path TO "+qs+", public"); err != nil {
			t.Fatalf("set search_path %s: %v", name, err)
		}
		if _, err := tx.Exec(t.Context(), sql); err != nil {
			t.Fatalf("apply %s: %v", name, err)
		}
		if err := tx.Commit(t.Context()); err != nil {
			t.Fatalf("commit %s: %v", name, err)
		}
	}
	applyFile("0001_baseline.up.sql", !hasPGroonga)
	applyFile("0002_eventlog_flush_linear.up.sql", false)
	applyFile("0003_entity_lookup_indexes.up.sql", false)
	applyFile("0004_entities_rollup_and_sort_key.up.sql", false)
	applyFile("0016_content_view_counts.up.sql", false)
	return pool, schema
}

func newTestDiscoveryHarness(t *testing.T, pool *pgxpool.Pool, schema string, tenant uuid.UUID, cfg kinds.Config, authz pgSummaryAuth, billing access.Billing, now func() time.Time) *Service {
	t.Helper()
	entGate, err := entitlement.NewGate(entitlement.GateConfig{
		Tenant:  tenant.String(),
		Kinds:   cfg,
		Billing: billing,
		Now:     now,
	})
	if err != nil {
		t.Fatalf("new gate: %v", err)
	}
	entStore, err := entitystore.New(entitystore.Options{
		Pool:   pool,
		Schema: schema,
		Tenant: tenant.String(),
		Kinds:  cfg,
		Gate:   entGate,
		Scopes: pgSummaryScopes{tenant: tenant.String(), channelScopes: authz.channelScopes},
	})
	if err != nil {
		t.Fatalf("new entitystore: %v", err)
	}
	catStore, err := catalogstore.New(t.Context(), catalogstore.Options{
		Pool:     pool,
		Schema:   schema,
		Tenant:   tenant.String(),
		Kinds:    cfg,
		Auth:     authz,
		Gate:     entGate,
		Entities: entStore,
		Now:      now,
	})
	if err != nil {
		t.Fatalf("new catalogstore: %v", err)
	}
	q := func(name string) string { return pgx.Identifier{schema, name}.Sanitize() }
	return &Service{
		o: Options{
			Pool:       pool,
			Schema:     schema,
			Tenant:     tenant.String(),
			Kinds:      cfg,
			Visibility: catStore,
			Gate:       entGate,
			Entities:   entStore,
			Now:        now,
		},
		appID: tenant,
		t: tables{
			facets:      q("content_facets"),
			items:       q("content_items"),
			versions:    q("content_versions"),
			versionText: q("content_version_text"),
			codes:       q("content_codes"),
			memberships: q("content_memberships"),
			entities:    q("content_entities"),
			prefs:       q("content_filter_prefs"),
			favorites:   q("content_favorites"),
			reactions:   q("content_reactions"),
			counts:      q("content_interaction_counts"),
			views:       q("content_view_counts"),
			erased:      q("content_erased_subjects"),
			creators:    q("content_creators"),
			comments:    q("content_comments"),
			reposts:     q("content_channel_reposts"),
			reading:     q("reading_state"),
		},
	}
}

func TestNameSearchStopsStatementAtCallerDeadline(t *testing.T) {
	pool, schema := openDiscoveryTestPG(t)
	var hasPGroonga bool
	if err := pool.QueryRow(t.Context(), `SELECT EXISTS (SELECT 1 FROM pg_extension WHERE extname = 'pgroonga')`).Scan(&hasPGroonga); err != nil {
		t.Fatal(err)
	}
	if !hasPGroonga {
		t.Skip("PGroonga is required for management name search")
	}
	qs := pgx.Identifier{schema}.Sanitize()
	if _, err := pool.Exec(t.Context(), `INSERT INTO `+qs+`.content_entities (tenant_id, id, kind, slug, state, internal)
VALUES ('tenant', 'item', 'tag', 'ok', 'active', false)`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(t.Context(), `INSERT INTO `+qs+`.content_entity_names (tenant_id, entity_id, language, kind, name)
VALUES ('tenant', 'item', 'en', 'name', 'ok')`); err != nil {
		t.Fatal(err)
	}
	// Let Postgres report the timeout before pgx can cancel the statement.
	cfg := pool.Config()
	cfg.ConnConfig.BuildContextWatcherHandler = func(conn *pgconn.PgConn) ctxwatch.Handler {
		return &pgconn.DeadlineContextWatcherHandler{Conn: conn.Conn(), DeadlineDelay: 2 * time.Second}
	}
	searchPool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer searchPool.Close()
	if err := searchPool.Ping(t.Context()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	_, err = search.NameSearchFrom(ctx, searchPool, "ok", search.Options{Schema: schema, Tenant: "tenant", Language: "en", Limit: 1,
		Eligibility: &search.Eligibility{SQL: `SELECT 0 AS priority FROM pg_sleep(4) WHERE sd.content_id <> ''`}}, search.CurrentEntityNames)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "57014" {
		t.Fatalf("search returned %v, want a Postgres statement timeout", err)
	}
	deadline, _ := ctx.Deadline()
	if late := time.Since(deadline); late > 250*time.Millisecond {
		t.Fatalf("Postgres canceled the statement %s after the search deadline", late)
	}
	var sleeping bool
	err = pool.QueryRow(t.Context(), `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
WHERE wait_event = 'PgSleep' AND strpos(query, $1) > 0)`, qs+".content_management_entity_names").Scan(&sleeping)
	if err != nil {
		t.Fatal(err)
	}
	if sleeping {
		t.Fatal("Postgres is still running pg_sleep")
	}
}

func TestSortTitleAndListingSummaryPostgresParity(t *testing.T) {
	pool, schema := openDiscoveryTestPG(t)
	qs := pgx.Identifier{schema}.Sanitize()
	tenant := uuid.MustParse("11111111-1111-7111-8111-111111111111")
	nowTime := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return nowTime }

	// Configure kinds: gallery uses TitleOriginalAndVersion + hides entities when locked;
	// article uses TitleLocalized + shows entities when locked.
	toggleTrue := true
	cfg := kinds.Config{
		Languages: []string{"en", "de", "ja"},
		Tiers:     []string{"gold"},
		EntityKinds: map[string]kinds.EntityKind{
			"tag": {Route: "tags"},
		},
		Channels: &kinds.Channels{
			Creation: "users",
			Route:    "channels",
			Entitled: true,
		},
		Kinds: map[string]kinds.Kind{
			"gallery": {
				Route:        "galleries",
				Presentation: "reader",
				Versions:     kinds.VersionRules{Languages: "many"},
				TitlePolicy:  kinds.TitleOriginalAndVersion,
				Entities:     []string{"tag"},
				Locked:       &kinds.Locked{Show: []string{kinds.ShowCover}},
			},
			"article": {
				Route:        "articles",
				Presentation: "post",
				Versions:     kinds.VersionRules{Languages: "many"},
				TitlePolicy:  kinds.TitleLocalized,
				Entities:     []string{"tag"},
				Locked:       &kinds.Locked{Show: []string{kinds.ShowEntities}},
			},
		},
		ContentFilters: kinds.ContentFilters{
			AppliesTo: []string{"gallery", "article"},
			Domains: []kinds.Domain{
				{
					Name:  "main",
					Hosts: []string{"main.invalid"},
					Filters: []kinds.ContentFilter{
						{Entity: kinds.EntityRef{Kind: "tag", Slug: "hidden-tag"}, Visible: false, UserToggle: &toggleTrue},
					},
				},
			},
		},
	}

	const (
		c1        = "00000000-0000-7000-8000-000000000001"
		c2        = "00000000-0000-7000-8000-000000000002"
		c3        = "00000000-0000-7000-8000-000000000003"
		c4        = "00000000-0000-7000-8000-000000000004"
		c5        = "00000000-0000-7000-8000-000000000005"
		c6        = "00000000-0000-7000-8000-000000000006"
		c7        = "00000000-0000-7000-8000-000000000007"
		v1a       = "00000000-0000-7000-8000-000000000101"
		v1b       = "00000000-0000-7000-8000-000000000102"
		v2a       = "00000000-0000-7000-8000-000000000201"
		v3a       = "00000000-0000-7000-8000-000000000301"
		v4a       = "00000000-0000-7000-8000-000000000401"
		v5a       = "00000000-0000-7000-8000-000000000501"
		v6a       = "00000000-0000-7000-8000-000000000601"
		v7a       = "00000000-0000-7000-8000-000000000701"
		tagA      = "00000000-0000-7000-8000-000000001001"
		tagHidden = "00000000-0000-7000-8000-000000001002"
		chan1     = "00000000-0000-7000-8000-000000001003"
	)

	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(t.Context(), sql, args...); err != nil {
			t.Fatalf("exec failed: %v\nSQL: %s", err, sql)
		}
	}

	exec(fmt.Sprintf(`INSERT INTO %s.content_entities (tenant_id, id, kind, slug, state, internal, auth_scope) VALUES
  ($1, $2, 'tag', 'tag-a', 'active', false, NULL),
  ($1, $3, 'tag', 'hidden-tag', 'active', false, NULL),
  ($1, $4, 'channel', 'chan-1', 'active', false, $4)`, qs), tenant.String(), tagA, tagHidden, chan1)
	exec(fmt.Sprintf(`INSERT INTO %s.content_entity_names (tenant_id, entity_id, language, kind, name) VALUES
  ($1, $2, 'en', 'name', 'Tag A'),
  ($1, $3, 'en', 'name', 'Hidden Tag'),
  ($1, $4, 'en', 'name', 'Channel One')`, qs), tenant.String(), tagA, tagHidden, chan1)
	chanAccess := fmt.Sprintf(`{"level":"group","group_id":"%s"}`, chan1)
	exec(fmt.Sprintf(`INSERT INTO %s.content_items (tenant_id, id, kind, state, published, published_at, access, owner_entity_id, created_by) VALUES
  ($1, $2, 'gallery', 'published', true, '2026-01-01T00:00:00Z', '{"level":"public"}', NULL, NULL),
  ($1, $3, 'gallery', 'published', true, '2026-01-02T00:00:00Z', '{"level":"tier","tiers":["gold"]}', NULL, NULL),
  ($1, $4, 'gallery', 'published', true, '2026-01-03T00:00:00Z', '{"level":"ppv"}', $9, 'user-creator'),
  ($1, $5, 'gallery', 'published', true, '2026-01-04T00:00:00Z', '{"level":"tier","tiers":["gold"],"releases":[{"level":"public","at":"2026-05-01T00:00:00Z"}]}', NULL, NULL),
  ($1, $6, 'article', 'published', true, '2026-01-05T00:00:00Z', '{"level":"tier","tiers":["gold"]}', NULL, NULL),
  ($1, $7, 'article', 'published', true, '2026-01-06T00:00:00Z', '{"level":"public"}', NULL, NULL),
  ($1, $8, 'gallery', 'published', true, '2026-01-07T00:00:00Z', $10::jsonb, $9, NULL)`, qs), tenant.String(), c1, c2, c3, c4, c5, c6, c7, chan1, chanAccess)
	exec(fmt.Sprintf(`INSERT INTO %s.content_versions (tenant_id, id, content_id, position, languages, state, published, released, access, released_access, published_at, original_title) VALUES
  ($1, $9,  $2, 0, ARRAY['en','ja'], 'published', true, true, '{"level":"public"}', '{"level":"public"}', '2026-01-01T00:00:00Z', 'Bbb Orig One'),
  ($1, $10, $2, 1, ARRAY['de'],      'published', true, true, '{"level":"public"}', '{"level":"public"}', '2026-01-01T00:00:00Z', 'Aaa Sibling'),
  ($1, $11, $3, 0, ARRAY['en'],      'published', true, true, '{"level":"tier","tiers":["gold"]}', '{"level":"tier","tiers":["gold"]}', '2026-01-02T00:00:00Z', 'Delta Fallback'),
  ($1, $12, $4, 0, ARRAY['en'],      'published', true, true, '{"level":"ppv"}', '{"level":"ppv"}', '2026-01-03T00:00:00Z', 'Charlie PPV'),
  ($1, $13, $5, 0, ARRAY['en'],      'published', true, true, '{"level":"tier","tiers":["gold"],"releases":[{"level":"public","at":"2026-05-01T00:00:00Z"}]}', '{"level":"tier","tiers":["gold"],"releases":[{"level":"public","at":"2026-05-01T00:00:00Z"}]}', '2026-01-04T00:00:00Z', 'Echo Mature'),
  ($1, $14, $6, 0, ARRAY['en'],      'published', true, true, '{"level":"tier","tiers":["gold"]}', '{"level":"tier","tiers":["gold"]}', '2026-01-05T00:00:00Z', 'Ignored Localized Orig'),
  ($1, $15, $7, 0, ARRAY['en','de'], 'published', true, true, '{"level":"public"}', '{"level":"public"}', '2026-01-06T00:00:00Z', NULL),
  ($1, $16, $8, 0, ARRAY['en'],      'published', true, true, $17::jsonb, $17::jsonb, '2026-01-07T00:00:00Z', 'Golf Channel')`, qs),
		tenant.String(), c1, c2, c3, c4, c5, c6, c7, v1a, v1b, v2a, v3a, v4a, v5a, v6a, v7a, chanAccess)
	exec(fmt.Sprintf(`INSERT INTO %s.content_version_text (tenant_id, version_id, language, title, sort_key) VALUES
  ($1, $2, 'en', 'Zebra Main', ''),
  ($1, $2, 'ja', '', ''),
  ($1, $3, 'de', 'Aaa German Sibling', ''),
  ($1, $4, 'en', '', ''),
  ($1, $5, 'en', 'Charlie Title', ''),
  ($1, $6, 'en', 'Echo Title', ''),
  ($1, $7, 'en', '', ''),
  ($1, $8, 'en', 'Foxtrot English', ''),
  ($1, $8, 'de', 'Alpha German Override', ''),
  ($1, $9, 'en', 'Golf Title', '')`, qs), tenant.String(), v1a, v1b, v2a, v3a, v4a, v5a, v6a, v7a)
	exec(fmt.Sprintf(`INSERT INTO %s.content_facets (tenant_id, content_id, version_id, kind, released, live_from, deleted, languages, access_level, access_tiers, access_entity_id, access_releases, entity_ids, owner_entity_id, position, published_at) VALUES
  ($1, $2, $9,  'gallery', true, '2026-01-01T00:00:00Z', false, ARRAY['en','ja'], 'public', '{}', NULL, '[]', ARRAY[$17::text], NULL, 0, '2026-01-01T00:00:00Z'),
  ($1, $2, $10, 'gallery', true, '2026-01-01T00:00:00Z', false, ARRAY['de'],      'public', '{}', NULL, '[]', ARRAY[$17::text,$18::text], NULL, 1, '2026-01-01T00:00:00Z'),
  ($1, $3, $11, 'gallery', true, '2026-01-02T00:00:00Z', false, ARRAY['en'],      'tier', ARRAY['gold'], NULL, '[]', ARRAY[$17::text,$18::text], NULL, 0, '2026-01-02T00:00:00Z'),
  ($1, $4, $12, 'gallery', true, '2026-01-03T00:00:00Z', false, ARRAY['en'],      'ppv', '{}', NULL, '[]', ARRAY[$17::text], $19, 0, '2026-01-03T00:00:00Z'),
  ($1, $5, $13, 'gallery', true, '2026-01-04T00:00:00Z', false, ARRAY['en'],      'tier', ARRAY['gold'], NULL, '[{"level":"public","at":"2026-05-01T00:00:00Z"}]', ARRAY[$17::text], NULL, 0, '2026-01-04T00:00:00Z'),
  ($1, $6, $14, 'article', true, '2026-01-05T00:00:00Z', false, ARRAY['en'],      'tier', ARRAY['gold'], NULL, '[]', ARRAY[$17::text,$18::text], NULL, 0, '2026-01-05T00:00:00Z'),
  ($1, $7, $15, 'article', true, '2026-01-06T00:00:00Z', false, ARRAY['en','de'], 'public', '{}', NULL, '[]', ARRAY[$17::text,$18::text], NULL, 0, '2026-01-06T00:00:00Z'),
  ($1, $8, $16, 'gallery', true, '2026-01-07T00:00:00Z', false, ARRAY['en'],      'group', '{}', $19, '[]', ARRAY[$17::text], $19, 0, '2026-01-07T00:00:00Z')`, qs),
		tenant.String(), c1, c2, c3, c4, c5, c6, c7, v1a, v1b, v2a, v3a, v4a, v5a, v6a, v7a, tagA, tagHidden, chan1)
	exec(fmt.Sprintf(`INSERT INTO %s.content_creators (tenant_id, content_id, user_id, role) VALUES ($1, $2, 'user-credited', 'author')`, qs), tenant.String(), c3)

	// Populate sort keys via the migration helper (simulating RefreshFacets on initial seed).
	exec(fmt.Sprintf(`SELECT %s.contentkit_sync_facet_sort_keys(array_agg(tenant_id), array_agg(version_id)) FROM %s.content_facets WHERE tenant_id = $1`, qs, qs), tenant.String())

	ppvKey, err := access.VersionKey(tenant.String(), v3a)
	if err != nil {
		t.Fatalf("version key: %v", err)
	}
	chanKey, err := access.ChannelKey(tenant.String(), chan1)
	if err != nil {
		t.Fatalf("channel key: %v", err)
	}
	authz := pgSummaryAuth{
		staffUsers: map[string]bool{"user-staff": true},
		channelScopes: map[string]map[string]map[string]bool{
			"user-creator": {chan1: {access.ChannelContentEditOwn: true}},
			"user-editor":  {chan1: {access.ChannelContentWrite: true}},
		},
	}
	billing := pgSummaryBilling{
		held: map[string][]string{
			"user-gold":     {"gold"},
			"user-buyer":    {ppvKey.String(), chanKey.String()},
			"user-creator":  {},
			"user-credited": {},
			"user-editor":   {},
			"user-staff":    {},
		},
	}
	svc := newTestDiscoveryHarness(t, pool, schema, tenant, cfg, authz, billing, nowFn)

	t.Run("View_counts_add_their_sources_and_hide_when_locked", func(t *testing.T) {
		ctx := entitlement.WithMemo(t.Context())
		put := func(source discovery.ViewSource, counts ...discovery.ViewCount) {
			t.Helper()
			if err := svc.PutViewCounts(ctx, source, counts); err != nil {
				t.Fatal(err)
			}
		}
		put(discovery.LegacyViews, discovery.ViewCount{ContentID: c1, Views: 1000}, discovery.ViewCount{ContentID: c2, Views: 70},
			discovery.ViewCount{ContentID: uuid.NewString(), Views: 5})
		put(discovery.MeasuredViews, discovery.ViewCount{ContentID: c1, Views: 9})
		put(discovery.MeasuredViews, discovery.ViewCount{ContentID: c1, Views: 41})
		if err := svc.PutViewCounts(ctx, discovery.MeasuredViews, []discovery.ViewCount{{ContentID: c1, Views: -1}}); !errors.Is(err, ErrInvalid) {
			t.Fatalf("negative views: %v, want ErrInvalid", err)
		}
		store := svc.o.Visibility.(*catalogstore.Store)
		for user, want := range map[string]map[string]int64{"": {c1: 1041}, "user-gold": {c1: 1041, c2: 70}} {
			actor := access.Actor{Anonymous: true}
			if user != "" {
				actor = access.Actor{ID: user, AccountID: user, Verified: pgSummaryVerified{id: user}}
			}
			q, err := svc.compile(ctx, discovery.Reader{Actor: actor, Host: "main.invalid", DisplayLanguage: "en", Mode: access.Lock}, Filter{})
			if err != nil {
				t.Fatal(err)
			}
			rows, err := svc.cardRows(ctx, q, []pick{{c1, v1a}, {c2, v2a}, {c6, v6a}}, false)
			if err != nil || len(rows) != 3 {
				t.Fatalf("cards for %q = %d, %v", user, len(rows), err)
			}
			details, err := store.Contents(ctx, q.viewer, []string{c1, c2, c6})
			if err != nil {
				t.Fatal(err)
			}
			cards, pages := map[string]int64{}, map[string]int64{}
			for _, r := range rows {
				if r.Counts.Views != nil {
					cards[r.ID] = *r.Counts.Views
				}
			}
			for _, c := range details {
				if c.Views != nil {
					pages[c.ID] = *c.Views
				}
			}
			if !reflect.DeepEqual(cards, want) || !reflect.DeepEqual(pages, want) {
				t.Fatalf("views for %q: cards %v, detail %v, want %v", user, cards, pages, want)
			}
		}
	})

	t.Run("SortTitle_cursor_pagination_and_selective_parity", func(t *testing.T) {
		ctx := entitlement.WithMemo(t.Context())
		// Test unselective (UNION ALL indexed path) AND selective (single-pass titleDenormExpr path) across en, de, ja!
		for _, display := range []string{"en", "de", "ja"} {
			for _, tc := range []struct {
				name      string
				filter    Filter
				keywordIn []string
			}{
				{"unselective_gallery", Filter{Kind: "gallery"}, nil},
				{"unselective_mixed", Filter{}, nil},
				{"selective_entities", Filter{Entities: []string{tagA}}, nil},
				{"keyword_match_gallery", Filter{Kind: "gallery"}, []string{v1a, v2a, v3a, v4a}},
			} {
				reader := discovery.Reader{Actor: access.Actor{Anonymous: true}, Host: "main.invalid", DisplayLanguage: display, Mode: access.Lock}
				q, err := svc.compile(ctx, reader, tc.filter)
				if err != nil {
					t.Fatalf("%s/%s compile: %v", tc.name, display, err)
				}
				if tc.keywordIn != nil {
					q.and("f.version_id = ANY(@kw_vids::text[])", pgx.NamedArgs{"kw_vids": tc.keywordIn})
					q.selective = true
				}
				o, err := svc.parseSort(ctx, discovery.SortTitle, tc.filter)
				if err != nil {
					t.Fatalf("%s/%s parseSort: %v", tc.name, display, err)
				}

				// Collect all items via Limit=2 cursor pagination!
				var gotIDs []string
				cursorStr := ""
				for range 10 {
					picks, next, err := svc.page(ctx, q, o, cursorStr, 2, 0)
					if err != nil {
						t.Fatalf("%s/%s page(cursor=%q): %v", tc.name, display, cursorStr, err)
					}
					for _, p := range picks {
						gotIDs = append(gotIDs, p.content)
					}
					if next == "" {
						break
					}
					cursorStr = next
				}

				// Reference live SQL joining content_versions + content_version_text.
				refSQL := fmt.Sprintf(`
SELECT c.content_id FROM (
  SELECT DISTINCT ON (f.content_id) f.content_id,
    coalesce((SELECT lower(coalesce(nullif(x.sort_key,''),nullif(x.title,''),CASE WHEN v.kind=ANY(@d_sort_title_kinds::text[]) THEN nullif(v.original_title,'') END,''))
      FROM (SELECT cv.*, f.kind FROM %s cv WHERE cv.tenant_id=f.tenant_id AND cv.id=f.version_id) v
      LEFT JOIN LATERAL (SELECT t.title, t.sort_key FROM %s t WHERE t.tenant_id=v.tenant_id AND t.version_id=v.id
        ORDER BY t.language=@d_display DESC, array_position(v.languages, t.language), t.language LIMIT 1) x ON true), '') AS sk
  FROM %s f WHERE %s ORDER BY f.content_id, %s
) c ORDER BY c.sk ASC, c.content_id ASC`, svc.t.versions, svc.t.versionText, svc.t.facets, q.predicate(), preference)
				refArgs := pgx.NamedArgs{}
				for k, v := range q.args {
					refArgs[k] = v
				}
				for k, v := range o.args {
					refArgs[k] = v
				}
				rows, err := pool.Query(ctx, refSQL, refArgs)
				if err != nil {
					t.Fatalf("%s/%s ref query: %v", tc.name, display, err)
				}
				wantIDs, err := pgx.CollectRows(rows, pgx.RowTo[string])
				if err != nil {
					t.Fatalf("%s/%s collect ref: %v", tc.name, display, err)
				}
				if !slices.Equal(gotIDs, wantIDs) {
					t.Fatalf("%s/%s order mismatch:\n got  %v\n want %v", tc.name, display, gotIDs, wantIDs)
				}
			}
		}
	})

	t.Run("sqlListingSummary_exact_parity_against_summaryRows", func(t *testing.T) {
		actors := []struct {
			name  string
			actor access.Actor
		}{
			{"anon", access.Actor{Anonymous: true}},
			{"gold", access.Actor{ID: "user-gold", AccountID: "user-gold", Verified: pgSummaryVerified{id: "user-gold"}}},
			{"buyer", access.Actor{ID: "user-buyer", AccountID: "user-buyer", Verified: pgSummaryVerified{id: "user-buyer"}}},
			{"creator", access.Actor{ID: "user-creator", AccountID: "user-creator", Verified: pgSummaryVerified{id: "user-creator"}}},
			{"credited", access.Actor{ID: "user-credited", AccountID: "user-credited", Verified: pgSummaryVerified{id: "user-credited"}}},
			{"editor", access.Actor{ID: "user-editor", AccountID: "user-editor", Verified: pgSummaryVerified{id: "user-editor"}}},
			{"staff", access.Actor{ID: "user-staff", AccountID: "user-staff", Verified: pgSummaryVerified{id: "user-staff"}}},
		}
		for _, a := range actors {
			for _, mode := range []access.Mode{access.Lock, access.Hide} {
				for _, filter := range []Filter{
					{},
					{Kind: "gallery"},
					{Kind: "article"},
					{ChannelIDs: []string{chan1}}, // pre-seeds KnownEditors for user-editor!
				} {
					ctx := entitlement.WithMemo(t.Context())
					reader := discovery.Reader{Actor: a.actor, Host: "main.invalid", Mode: mode}
					selected, err := svc.compile(ctx, reader, filter)
					if err != nil {
						t.Fatalf("compile %s/%s/%+v: %v", a.name, mode, filter, err)
					}
					sort, err := svc.parseSort(ctx, discovery.SortNewest, filter)
					if err != nil {
						t.Fatalf("parseSort: %v", err)
					}
					got, unknown, err := svc.settledListingSummary(ctx, filter, selected, sort, &summaryCandidates{timeout: true})
					if err != nil || unknown {
						t.Fatalf("settledListingSummary %s/%s/%+v: err=%v unknown=%v", a.name, mode, filter, err, unknown)
					}

					// Compute ground-truth summary via summaryRows (Go settlement).
					want := &discovery.ListingSummary{FilteredEntities: []discovery.ReleaseFilteredEntity{}}
					visible, err := svc.compileWithViewer(ctx, reader, filter, selected.viewer)
					if err != nil {
						t.Fatalf("compile visible: %v", err)
					}
					visibleIDs := map[string]struct{}{}
					_, truncV, err := svc.summaryRows(ctx, visible, sort, nil, maxSummaryRows, false, func(row cardRow) {
						visibleIDs[row.ID] = struct{}{}
						if !row.Access.Allowed && !row.Access.Unknown {
							switch row.Access.Level {
							case access.TierLevel, access.ChannelLevel, access.PPV, access.ChannelPPV:
								want.LockedCount++
							}
						}
					})
					if err != nil {
						t.Fatalf("summaryRows visible: %v", err)
					}
					want.Total = len(visibleIDs)
					want.Truncated = truncV
					hidden := visible.viewer.HiddenContentFilters()
					var ids []entities.EntityID
					for kind, entries := range hidden {
						if filter.Kind != "" && kind != filter.Kind {
							continue
						}
						for _, id := range entries {
							if !slices.Contains(ids, entities.EntityID(id)) {
								ids = append(ids, entities.EntityID(id))
							}
						}
					}
					if len(ids) > 0 {
						cards, err := svc.o.Entities.Cards(ctx, ids, entitystore.CardOptions{Language: visible.display, NamesOnly: true})
						if err != nil {
							t.Fatalf("entities.Cards: %v", err)
						}
						for _, e := range cards {
							e.Cover = nil
							want.FilteredEntities = append(want.FilteredEntities, discovery.ReleaseFilteredEntity{Entity: e})
						}
						slices.SortFunc(want.FilteredEntities, func(x, y discovery.ReleaseFilteredEntity) int {
							if n := strings.Compare(strings.ToLower(x.Entity.Name), strings.ToLower(y.Entity.Name)); n != 0 {
								return n
							}
							return strings.Compare(string(x.Entity.ID), string(y.Entity.ID))
						})
						relaxed, err := svc.compileWithViewer(ctx, reader, filter, selected.viewer.WithoutContentFilters())
						if err != nil {
							t.Fatalf("compile relaxed: %v", err)
						}
						var counted []string
						for _, e := range want.FilteredEntities {
							counted = append(counted, string(e.Entity.ID))
						}
						_, truncR, err := svc.summaryRows(ctx, relaxed, sort, counted, maxSummaryRows, false, func(row cardRow) {
							if _, ok := visibleIDs[row.ID]; ok {
								return
							}
							want.FilteredCount++
							for i := range want.FilteredEntities {
								entry := &want.FilteredEntities[i]
								if slices.Contains(hidden[row.Kind], string(entry.Entity.ID)) && slices.Contains(row.entityIDs, string(entry.Entity.ID)) {
									entry.Count++
								}
							}
						})
						if err != nil {
							t.Fatalf("summaryRows relaxed: %v", err)
						}
						want.Truncated = want.Truncated || truncR
					}

					if !reflect.DeepEqual(got, want) {
						t.Fatalf("parity mismatch actor=%s mode=%s filter=%+v:\n got  %+v\n want %+v", a.name, mode, filter, got, want)
					}
				}
			}
		}

		// Verify candidates.truncated and distinct visible/relaxed candidate lists preserve parity.
		{
			ctx := entitlement.WithMemo(t.Context())
			reader := discovery.Reader{Actor: access.Actor{Anonymous: true}, Host: "main.invalid", Mode: access.Lock}
			selected, err := svc.compile(ctx, reader, Filter{})
			if err != nil {
				t.Fatalf("compile candidates case: %v", err)
			}
			sort, err := svc.parseSort(ctx, discovery.SortNewest, Filter{})
			if err != nil {
				t.Fatalf("parseSort candidates case: %v", err)
			}
			got, unknown, err := svc.settledListingSummary(ctx, Filter{}, selected, sort, &summaryCandidates{
				visible:   []string{c1, c3},
				relaxed:   []string{c1, c2, c3, c5},
				truncated: true,
			})
			if err != nil || unknown || !got.Truncated || got.Total != 2 || got.LockedCount != 1 || got.FilteredCount != 2 {
				t.Fatalf("candidates summary mismatch: got=%+v unknown=%v err=%v", got, unknown, err)
			}
			// c2 is locked gallery (ShowEntities=false -> not counted in FilteredEntities),
			// c5 is locked article (ShowEntities=true -> counted in FilteredEntities!).
			if len(got.FilteredEntities) != 1 || got.FilteredEntities[0].Entity.ID != tagHidden || got.FilteredEntities[0].Count != 1 {
				t.Fatalf("candidates filtered entities mismatch: %+v", got.FilteredEntities)
			}
		}

		// Verify timeout=true returns search.ErrTimeout when content_items is locked.
		lockTx, err := pool.Begin(t.Context())
		if err != nil {
			t.Fatalf("begin lock tx: %v", err)
		}
		defer lockTx.Rollback(context.Background())
		if _, err := lockTx.Exec(t.Context(), "LOCK TABLE "+svc.t.items+" IN ACCESS EXCLUSIVE MODE"); err != nil {
			t.Fatalf("lock content_items: %v", err)
		}
		ctx := entitlement.WithMemo(t.Context())
		reader := discovery.Reader{Actor: access.Actor{Anonymous: true}, Host: "main.invalid", Mode: access.Lock}
		selected, err := svc.compile(ctx, reader, Filter{Kind: "gallery"})
		if err != nil {
			t.Fatalf("compile locked-table case: %v", err)
		}
		sort, err := svc.parseSort(ctx, discovery.SortNewest, Filter{Kind: "gallery"})
		if err != nil {
			t.Fatalf("parseSort locked-table case: %v", err)
		}
		_, _, err = svc.settledListingSummary(ctx, Filter{Kind: "gallery"}, selected, sort, &summaryCandidates{timeout: true})
		if !errors.Is(err, search.ErrTimeout) {
			t.Fatalf("expected search.ErrTimeout when content_items locked, got %v", err)
		}
		_ = lockTx.Rollback(t.Context())
	})
}
