package entitystore

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	entities "github.com/open-rails/contentkit/entities"
	"github.com/open-rails/contentkit/internal/migrations"
	"github.com/open-rails/contentkit/kinds"
)

func openRollupTestPG(t *testing.T) (*pgxpool.Pool, string) {
	t.Helper()
	dsn := os.Getenv("CONTENTKIT_TEST_URL")
	if dsn == "" {
		t.Skip("CONTENTKIT_TEST_URL is required for Postgres rollup integration tests")
	}
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatalf("connect postgres: %v", err)
	}
	t.Cleanup(pool.Close)

	schema := "ck_it_ent_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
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
	return pool, schema
}

func assertRollupGroundTruth(t *testing.T, pool *pgxpool.Pool, schema, tenant, phase string) {
	t.Helper()
	qs := pgx.Identifier{schema}.Sanitize()
	var onlyLive, onlyRollup int
	err := pool.QueryRow(t.Context(), fmt.Sprintf(`
WITH live AS (
	SELECT f.tenant_id, m.entity_id, k.content_kind, l.language, count(DISTINCT f.content_id)::int AS content_count
	FROM %[1]s.content_facets f
	CROSS JOIN LATERAL unnest(array_append(f.entity_ids, f.owner_entity_id)) AS m(entity_id)
	CROSS JOIN LATERAL (VALUES (f.kind), (''::text)) AS k(content_kind)
	CROSS JOIN LATERAL unnest(array_append(f.languages, ''::text)) AS l(language)
	WHERE f.tenant_id = $1 AND NOT f.deleted AND f.released AND m.entity_id IS NOT NULL
	GROUP BY f.tenant_id, m.entity_id, k.content_kind, l.language
),
rollup AS (
	SELECT tenant_id, entity_id, content_kind, language, content_count
	FROM %[1]s.content_entity_counts
	WHERE tenant_id = $1 AND content_count > 0
)
SELECT
	(SELECT count(*) FROM (TABLE live EXCEPT ALL TABLE rollup) a),
	(SELECT count(*) FROM (TABLE rollup EXCEPT ALL TABLE live) b)`, qs), tenant).Scan(&onlyLive, &onlyRollup)
	if err != nil {
		t.Fatalf("%s: compare counts: %v", phase, err)
	}
	if onlyLive != 0 || onlyRollup != 0 {
		t.Fatalf("%s: content_entity_counts drift: onlyLive=%d onlyRollup=%d", phase, onlyLive, onlyRollup)
	}

	err = pool.QueryRow(t.Context(), fmt.Sprintf(`
WITH live AS (
	SELECT
		f.tenant_id,
		m.entity_id,
		f.content_id,
		min(f.kind) AS kind,
		COALESCE(array_agg(DISTINCT l.lang ORDER BY l.lang) FILTER (WHERE l.lang IS NOT NULL AND l.lang <> ''), '{}'::text[]) AS languages,
		max(f.published_at) AS published_at,
		bool_or(f.access_level = 'public') AS public_cover,
		min(pub_rel.at) AS public_cover_at,
		COALESCE(max(ic.favorites), 0) AS favorites
	FROM %[1]s.content_facets f
	CROSS JOIN LATERAL unnest(array_append(f.entity_ids, f.owner_entity_id)) AS m(entity_id)
	LEFT JOIN LATERAL unnest(f.languages) AS l(lang) ON true
	LEFT JOIN LATERAL (
		SELECT min((rel->>'at')::timestamptz) AS at
		FROM jsonb_array_elements(f.access_releases) AS rel
		WHERE rel->>'level' = 'public'
	) pub_rel ON true
	LEFT JOIN %[1]s.content_interaction_counts ic
		ON ic.tenant_id = f.tenant_id AND ic.content_kind = f.kind AND ic.content_id = f.content_id AND ic.content_version_id IS NULL
	WHERE f.tenant_id = $1 AND NOT f.deleted AND f.released AND m.entity_id IS NOT NULL
	GROUP BY f.tenant_id, m.entity_id, f.content_id
),
rollup AS (
	SELECT tenant_id, entity_id, content_id, kind, languages, published_at, public_cover, public_cover_at, favorites
	FROM %[1]s.content_entity_contents
	WHERE tenant_id = $1
)
SELECT
	(SELECT count(*) FROM (TABLE live EXCEPT ALL TABLE rollup) a),
	(SELECT count(*) FROM (TABLE rollup EXCEPT ALL TABLE live) b)`, qs), tenant).Scan(&onlyLive, &onlyRollup)
	if err != nil {
		t.Fatalf("%s: compare contents: %v", phase, err)
	}
	if onlyLive != 0 || onlyRollup != 0 {
		t.Fatalf("%s: content_entity_contents drift: onlyLive=%d onlyRollup=%d", phase, onlyLive, onlyRollup)
	}
}

func TestEntityRollupTriggersConcurrencyAndFutureLive(t *testing.T) {
	pool, schema := openRollupTestPG(t)
	qs := pgx.Identifier{schema}.Sanitize()
	const tenant = "t1"

	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(t.Context(), sql, args...); err != nil {
			t.Fatalf("exec %q: %v", sql, err)
		}
	}

	// Seed entities and two multi-version items.
	exec(fmt.Sprintf(`INSERT INTO %s.content_entities (tenant_id, id, kind, slug, state, internal) VALUES
  ($1, 'e1', 'tag', 'alpha', 'active', false),
  ($1, 'e2', 'tag', 'beta', 'active', false),
  ($1, 'e3', 'tag', 'gamma', 'active', false)`, qs), tenant)
	exec(fmt.Sprintf(`INSERT INTO %s.content_entity_names (tenant_id, entity_id, language, kind, name) VALUES
  ($1, 'e1', 'en', 'name', 'Alpha'),
  ($1, 'e2', 'en', 'name', 'Beta'),
  ($1, 'e3', 'en', 'name', 'Gamma')`, qs), tenant)
	exec(fmt.Sprintf(`INSERT INTO %s.content_items (tenant_id, id, kind, state, published, published_at, access) VALUES
  ($1, 'c1', 'gallery', 'published', true, '2026-01-01T00:00:00Z', '{"level":"public"}'),
  ($1, 'c2', 'gallery', 'published', true, '2026-01-02T00:00:00Z', '{"level":"public"}')`, qs), tenant)
	exec(fmt.Sprintf(`INSERT INTO %s.content_versions (tenant_id, id, content_id, position, languages, state, published, released, access, released_access, published_at, original_title) VALUES
  ($1, 'v1a', 'c1', 0, ARRAY['en'], 'published', true, true, '{"level":"public"}', '{"level":"public"}', '2026-01-01T00:00:00Z', 'Orig One'),
  ($1, 'v1b', 'c1', 1, ARRAY['de'], 'published', true, true, '{"level":"public"}', '{"level":"public"}', '2026-01-01T00:00:00Z', 'Orig One DE'),
  ($1, 'v2a', 'c2', 0, ARRAY['en'], 'published', true, true, '{"level":"public"}', '{"level":"public"}', '2026-01-02T00:00:00Z', 'Orig Two')`, qs), tenant)
	exec(fmt.Sprintf(`INSERT INTO %s.content_version_text (tenant_id, version_id, language, title) VALUES
  ($1, 'v1a', 'en', 'Title One'),
  ($1, 'v2a', 'en', 'Title Two')`, qs), tenant)
	exec(fmt.Sprintf(`INSERT INTO %s.content_facets (tenant_id, content_id, version_id, kind, released, live_from, deleted, languages, access_level, entity_ids, position, published_at) VALUES
  ($1, 'c1', 'v1a', 'gallery', true, '2026-01-01T00:00:00Z', false, ARRAY['en'], 'public', ARRAY['e1','e2'], 0, '2026-01-01T00:00:00Z'),
  ($1, 'c1', 'v1b', 'gallery', true, '2026-01-01T00:00:00Z', false, ARRAY['de'], 'public', ARRAY['e1'], 1, '2026-01-01T00:00:00Z'),
  ($1, 'c2', 'v2a', 'gallery', true, '2026-01-02T00:00:00Z', false, ARRAY['en'], 'public', ARRAY['e2'], 0, '2026-01-02T00:00:00Z')`, qs), tenant)
	assertRollupGroundTruth(t, pool, schema, tenant, "initial-insert")

	// Verify content_version_text & content_versions triggers sync sort_key / original_sort_key / sort_keys.
	exec(fmt.Sprintf(`UPDATE %s.content_version_text SET sort_key = 'Custom Key' WHERE tenant_id = $1 AND version_id = 'v1a' AND language = 'en'`, qs), tenant)
	exec(fmt.Sprintf(`INSERT INTO %s.content_version_text (tenant_id, version_id, language, title) VALUES ($1, 'v1a', 'ja', 'Japanese Key')`, qs), tenant)
	exec(fmt.Sprintf(`UPDATE %s.content_versions SET original_title = 'Updated Orig' WHERE tenant_id = $1 AND id = 'v1a'`, qs), tenant)
	var sk, origSK, ovJSON string
	if err := pool.QueryRow(t.Context(), fmt.Sprintf(`SELECT sort_key, original_sort_key, sort_keys::text FROM %s.content_facets WHERE tenant_id = $1 AND version_id = 'v1a'`, qs), tenant).Scan(&sk, &origSK, &ovJSON); err != nil {
		t.Fatalf("read facet sort keys: %v", err)
	}
	if sk != "custom key" || origSK != "updated orig" || ovJSON != `{"ja": "japanese key"}` {
		t.Fatalf("sort key trigger mismatch: sort_key=%q original_sort_key=%q sort_keys=%s", sk, origSK, ovJSON)
	}

	// Verify favorites trigger on INSERT (favorites=0 and favorites>0), UPDATE, key-move UPDATE (FULL OUTER JOIN), and DELETE.
	exec(fmt.Sprintf(`INSERT INTO %s.content_interaction_counts (tenant_id, content_kind, content_id, content_version_id, favorites) VALUES ($1, 'gallery', 'c1', NULL, 0), ($1, 'gallery', 'c2', NULL, 25)`, qs), tenant)
	assertRollupGroundTruth(t, pool, schema, tenant, "favorites-insert")
	exec(fmt.Sprintf(`UPDATE %s.content_interaction_counts SET favorites = 50 WHERE tenant_id = $1 AND content_id = 'c1' AND content_version_id IS NULL`, qs), tenant)
	assertRollupGroundTruth(t, pool, schema, tenant, "favorites-update")
	// Re-key a content_interaction_counts row from c2 -> c1-unused? Move c2's row to version-level (NULL -> 'v2a') to exercise FULL OUTER JOIN reset.
	exec(fmt.Sprintf(`UPDATE %s.content_interaction_counts SET content_version_id = 'v2a' WHERE tenant_id = $1 AND content_id = 'c2' AND content_version_id IS NULL`, qs), tenant)
	assertRollupGroundTruth(t, pool, schema, tenant, "favorites-key-move-to-version")
	exec(fmt.Sprintf(`DELETE FROM %s.content_interaction_counts WHERE tenant_id = $1 AND content_id = 'c1' AND content_version_id IS NULL`, qs), tenant)
	assertRollupGroundTruth(t, pool, schema, tenant, "favorites-delete")

	// Verify hasFutureLive bypasses rollups while live_from > now(), then uses rollups once live_from <= now().
	store := &Store{
		pool:   pool,
		schema: schema,
		qs:     qs,
		tenant: tenant,
		cfg: kinds.Config{
			Languages: []string{"en", "de"},
			Kinds: map[string]kinds.Kind{
				"gallery": {Locked: &kinds.Locked{Show: []string{kinds.ShowCover}}},
			},
			EntityKinds: map[string]kinds.EntityKind{
				"tag": {Route: "tags"},
			},
		},
	}
	exec(fmt.Sprintf(`UPDATE %s.content_facets SET live_from = now() + interval '1 hour' WHERE tenant_id = $1 AND version_id = 'v2a'`, qs), tenant)
	future, err := store.hasFutureLive(t.Context(), pool)
	if err != nil || !future {
		t.Fatalf("expected hasFutureLive=true, got (%v, %v)", future, err)
	}
	pageFuture, err := store.List(t.Context(), ListOptions{Kind: "tag", ContentKind: "gallery", Language: "en", Sort: entities.SortCount, Page: 1})
	if err != nil {
		t.Fatalf("List with future live_from: %v", err)
	}
	// While c2 is scheduled in the future, e2 has only c1 (count=1), not c2 (count=2).
	gotCounts := map[entities.EntityID]int{}
	for _, e := range pageFuture.Entities {
		gotCounts[e.ID] = e.Count
	}
	if gotCounts["e1"] != 1 || gotCounts["e2"] != 1 || pageFuture.Total == nil || *pageFuture.Total != 2 {
		t.Fatalf("future live_from counts wrong: %+v total=%v", gotCounts, pageFuture.Total)
	}

	// Bring v2a into the past -> hasFutureLive flips to false and rollup serves count=2 for e2 immediately.
	exec(fmt.Sprintf(`UPDATE %s.content_facets SET live_from = now() - interval '1 minute' WHERE tenant_id = $1 AND version_id = 'v2a'`, qs), tenant)
	future, err = store.hasFutureLive(t.Context(), pool)
	if err != nil || future {
		t.Fatalf("expected hasFutureLive=false, got (%v, %v)", future, err)
	}
	pageNow, err := store.List(t.Context(), ListOptions{Kind: "tag", ContentKind: "gallery", Language: "en", Sort: entities.SortCount, Page: 1})
	if err != nil {
		t.Fatalf("List after live_from passed: %v", err)
	}
	if len(pageNow.Entities) != 2 || pageNow.Entities[0].ID != "e2" || pageNow.Entities[0].Count != 2 || pageNow.Entities[1].ID != "e1" || pageNow.Entities[1].Count != 1 {
		t.Fatalf("rollup list after live_from passed: %+v", pageNow.Entities)
	}
	detailCounts, err := store.counts(t.Context(), pool, []string{"e1"}, readScope{}, false)
	if err != nil {
		t.Fatalf("store.counts rollup: %v", err)
	}
	// e1 has gallery '' (1), gallery 'de' (1), gallery 'en' (1).
	if len(detailCounts["e1"]) != 3 {
		t.Fatalf("expected 3 detail count rows for e1, got %+v", detailCounts["e1"])
	}

	// Concurrent stress: overlapping multi-version facet updates and favorite updates (zero deadlocks, zero drift).
	var wg sync.WaitGroup
	errCh := make(chan error, 16)
	for g := range 6 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for step := range 12 {
				var err error
				switch worker % 3 {
				case 0:
					ents := []string{"e1", "e2"}
					if step%2 == 1 {
						ents = []string{"e1", "e3"}
					}
					_, err = pool.Exec(t.Context(), fmt.Sprintf(`UPDATE %s.content_facets SET entity_ids = $2 WHERE tenant_id = $1 AND version_id = 'v1a'`, qs), tenant, ents)
				case 1:
					deleted := step%2 == 1
					_, err = pool.Exec(t.Context(), fmt.Sprintf(`UPDATE %s.content_facets SET deleted = $2 WHERE tenant_id = $1 AND version_id = 'v1b'`, qs), tenant, deleted)
				case 2:
					favs := (worker+1)*10 + step
					_, err = pool.Exec(t.Context(), fmt.Sprintf(`INSERT INTO %s.content_interaction_counts (tenant_id, content_kind, content_id, content_version_id, favorites)
 VALUES ($1, 'gallery', 'c1', NULL, $2)
 ON CONFLICT (tenant_id, content_kind, content_id, content_version_id) DO UPDATE SET favorites = EXCLUDED.favorites`, qs), tenant, favs)
				}
				if err != nil {
					errCh <- fmt.Errorf("worker %d step %d: %w", worker, step, err)
					return
				}
			}
		}(g)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
	assertRollupGroundTruth(t, pool, schema, tenant, "after-concurrent-stress")

	// Hard-delete content_items via ON DELETE CASCADE -> cleans up all rollup rows.
	exec(fmt.Sprintf(`DELETE FROM %s.content_items WHERE tenant_id = $1`, qs), tenant)
	assertRollupGroundTruth(t, pool, schema, tenant, "after-cascade-delete-all")
	var leftContents, leftCounts int
	if err := pool.QueryRow(t.Context(), fmt.Sprintf(`SELECT (SELECT count(*) FROM %[1]s.content_entity_contents WHERE tenant_id = $1), (SELECT count(*) FROM %[1]s.content_entity_counts WHERE tenant_id = $1)`, qs), tenant).Scan(&leftContents, &leftCounts); err != nil {
		t.Fatalf("count remaining rollup rows: %v", err)
	}
	if leftContents != 0 || leftCounts != 0 {
		t.Fatalf("expected 0 leftover rollup rows after cascade delete, got contents=%d counts=%d", leftContents, leftCounts)
	}
}
