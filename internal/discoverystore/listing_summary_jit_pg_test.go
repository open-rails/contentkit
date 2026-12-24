package discoverystore

import (
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/contentkit/access"
	discovery "github.com/open-rails/contentkit/discovery"
	entitlement "github.com/open-rails/contentkit/internal/entitlement"
	"github.com/open-rails/contentkit/kinds"
)

// JIT compiling the summary costs several times the scan it speeds up, so
// both the plain and the time-limited summary turn it off, for their own
// statement only.
func TestListingSummaryRunsWithoutJIT(t *testing.T) {
	pool, schema := openDiscoveryTestPG(t)
	tenant := uuid.New()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	cfg := kinds.Config{
		Languages:   []string{"en"},
		EntityKinds: map[string]kinds.EntityKind{"tag": {Route: "tags"}},
		Kinds:       map[string]kinds.Kind{"gallery": {Route: "galleries", Presentation: "reader", Versions: kinds.VersionRules{Languages: "many"}, Entities: []string{"tag"}}},
	}
	svc := newTestDiscoveryHarness(t, pool, schema, tenant, cfg, pgSummaryAuth{}, pgSummaryBilling{}, func() time.Time { return now })
	content, version := uuid.NewString(), uuid.NewString()
	qs := pgx.Identifier{schema}.Sanitize()
	for _, stmt := range []string{
		`INSERT INTO %s.content_items (tenant_id, id, kind, state, published, published_at) VALUES ($1, $2, 'gallery', 'published', true, '2026-01-01') RETURNING $3::text`,
		`INSERT INTO %s.content_versions (tenant_id, id, content_id, languages, state, published, released, published_at, access, released_access) VALUES ($1, $3, $2, ARRAY['en'], 'published', true, true, '2026-01-01', '{"level":"public"}', '{"level":"public"}')`,
		`INSERT INTO %s.content_facets (tenant_id, content_id, version_id, kind, released, live_from, languages, access_level, published_at) VALUES ($1, $2, $3, 'gallery', true, '2026-01-01', ARRAY['en'], 'public', '2026-01-01')`,
	} {
		if _, err := pool.Exec(t.Context(), fmt.Sprintf(stmt, qs), tenant.String(), content, version); err != nil {
			t.Fatal(err)
		}
	}

	ctx := entitlement.WithMemo(t.Context())
	filter := Filter{Kind: "gallery"}
	for name, candidates := range map[string]*summaryCandidates{"plain": nil, "time limited": {timeout: true}} {
		t.Run(name, func(t *testing.T) {
			// The selection itself holds only while JIT is off.
			for setting, want := range map[string]int{"off": 1, "on": 0} {
				q, err := svc.compile(ctx, discovery.Reader{Actor: access.Actor{Anonymous: true}, Host: "main.invalid", Mode: access.Lock}, filter)
				if err != nil {
					t.Fatal(err)
				}
				q.and("current_setting('jit') = @want_jit", pgx.NamedArgs{"want_jit": setting})
				sort, err := svc.parseSort(ctx, discovery.SortNewest, filter)
				if err != nil {
					t.Fatal(err)
				}
				got, _, err := svc.settledListingSummary(ctx, filter, q, sort, candidates)
				if err != nil {
					t.Fatal(err)
				}
				if got.Total != want {
					t.Errorf("selection requiring jit=%s counted %d contents, want %d", setting, got.Total, want)
				}
			}
		})
	}
	conn, err := pool.Acquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	var jit, fresh string
	if err := conn.QueryRow(t.Context(), `SELECT current_setting('jit'), reset_val FROM pg_settings WHERE name = 'jit'`).Scan(&jit, &fresh); err != nil {
		t.Fatal(err)
	}
	if jit != fresh {
		t.Errorf("a pooled connection kept jit=%s, want its default %s", jit, fresh)
	}
}
