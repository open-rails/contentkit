package critical_test

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	ck "github.com/open-rails/contentkit"
	"github.com/open-rails/contentkit/access"
	"github.com/open-rails/contentkit/catalog"
	"github.com/open-rails/contentkit/discovery"
	"github.com/open-rails/contentkit/entities"
	"github.com/open-rails/contentkit/kinds"
)

type popularity struct {
	t    *testing.T
	w    *world
	a    *application
	tags map[string]entities.EntityID
}

func (p *popularity) tenant() string { return p.a.cfg.Scope.AppID.String() }

func (p *popularity) table(name string) string { return pgx.Identifier{p.w.schema, name}.Sanitize() }

func (p *popularity) tag(slug string, kind ...string) entities.EntityID {
	p.t.Helper()
	k := "tag"
	if len(kind) > 0 {
		k = kind[0]
	}
	created, err := p.a.engine.Client().PostEntities(p.t.Context(), []entities.EntityInput{{Kind: k, Slug: slug,
		Names: []entities.Name{{Language: "en", Kind: "name", Name: "Ranked " + slug}}}})
	must(p.t, err)
	p.tags[slug] = created[0].ID
	return created[0].ID
}

func (p *popularity) article(title string, live time.Time, rule *access.Rule, members ...entities.EntityID) string {
	t := p.t
	t.Helper()
	admin := p.a.engine.Client()
	startPublicationRuntime(t, p.a)
	item, err := admin.PostContents(t.Context(), catalog.ContentInput{Kind: "article", Access: rule, Versions: []catalog.VersionInput{{Languages: []string{"en"},
		Text: map[string]catalog.VersionText{"en": {Title: "Ranked " + title, Body: "Ranked body " + title}}}}})
	must(t, err)
	links := []entities.Membership{}
	for _, id := range members {
		links = append(links, entities.Membership{EntityID: id})
	}
	_, err = admin.PutContentEntitiesShared(t.Context(), item.ID, entities.ContentEntities{Memberships: links}, ck.PutContentEntitiesSharedQuery{})
	must(t, err)
	_, err = admin.PostContentPublish(t.Context(), item.ID, catalog.PublishInput{})
	must(t, err)
	waitForWithin(t, 45*time.Second, func() bool {
		wakeDuePublicationJobs(t, p.a)
		managed, err := admin.GetManage(t.Context(), ck.GetManageQuery{Ids: []string{item.ID}})
		must(t, err)
		return len(managed) == 1 && len(managed[0].Versions) == 1 && managed[0].Versions[0].Live
	})
	for _, q := range []string{
		`UPDATE ` + p.table("content_facets") + ` SET live_from=$3, published_at=$3, updated_at=clock_timestamp() WHERE tenant_id=$1 AND content_id=$2`,
		`UPDATE ` + p.table("content_items") + ` SET published_at=$3 WHERE tenant_id=$1 AND id=$2`,
		`UPDATE ` + p.table("content_access_history") + ` SET occurred_at=$3, snapshot=jsonb_set(snapshot, '{live_from}', to_jsonb($3::timestamptz)) WHERE tenant_id=$1 AND content_id=$2`,
	} {
		_, err := p.w.pool.Exec(t.Context(), q, p.tenant(), item.ID, live)
		must(t, err)
	}
	return item.ID
}

func (p *popularity) reader(host, token string, headers ...string) *ck.Client {
	return ck.NewClient(p.a.server.URL+"/content", &http.Client{Transport: headerTransport{inner: domainTransport{test: p.t, auth: p.w.auth, host: host, token: token}, headers: headers}})
}

type headerTransport struct {
	inner   http.RoundTripper
	headers []string
}

func (h headerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header = r.Header.Clone()
	for i := 0; i+1 < len(h.headers); i += 2 {
		r.Header.Set(h.headers[i], h.headers[i+1])
	}
	return h.inner.RoundTrip(r)
}

func among(page discovery.ContentPage, ids ...string) []string {
	out := []string{}
	for _, c := range page.Contents {
		if slices.Contains(ids, c.ID) {
			out = append(out, c.ID)
		}
	}
	return out
}

func (p *popularity) popular(c *ck.Client, q ck.GetContentsQuery) discovery.ContentPage {
	p.t.Helper()
	q.Kind, q.Sort = "article", "popular"
	if q.Mode == "" {
		q.Mode = "hide"
	}
	if q.Limit == 0 {
		q.Limit = 100
	}
	page, err := c.GetContents(p.t.Context(), q)
	must(p.t, err)
	return page
}

func (p *popularity) entities(c *ck.Client, q ck.GetEntitiesQuery) entities.EntityPage {
	p.t.Helper()
	if q.Limit == 0 {
		q.Limit = 200
	}
	page, err := c.GetEntities(p.t.Context(), q)
	must(p.t, err)
	return page
}

func entityOrder(page entities.EntityPage, ids ...entities.EntityID) []entities.EntityID {
	out := []entities.EntityID{}
	for _, g := range page.Entities {
		if slices.Contains(ids, g.ID) {
			out = append(out, g.ID)
		}
	}
	return out
}

func TestPopularity(t *testing.T) {
	w := newWorld(t, func(cfg *ck.Config) {
		cfg.Content.EntityKinds["tag"] = kinds.EntityKind{Route: "tags"}
		cfg.Content.EntityKinds["artist"] = kinds.EntityKind{Route: "artists", Artist: true}
		article := cfg.Content.Kinds["article"]
		article.Entities = []string{"tag", "artist"}
		cfg.Content.Kinds["article"] = article
		cfg.Content.ContentFilters = kinds.ContentFilters{AppliesTo: []string{"article"}, Domains: []kinds.Domain{
			{Name: "main", Hosts: []string{"popular.invalid"}, Filters: []kinds.ContentFilter{{Entity: kinds.EntityRef{Kind: "tag", Slug: "spoilers"}, Visible: false}}},
			{Name: "second", Hosts: []string{"second.invalid"}},
		}}
	})
	a := w.apps[0]
	now := w.clock.now()
	p := &popularity{t: t, w: w, a: a, tags: map[string]entities.EntityID{}}
	run := func(name string, f func(t *testing.T)) {
		t.Run(name, func(st *testing.T) {
			p.t = st
			defer func() { p.t = t }()
			f(st)
		})
	}
	main := p.reader("popular.invalid", "")
	admin := a.engine.Client()
	_, regularToken := w.person(t, 0)
	regular := p.reader("popular.invalid", regularToken)

	t.Run("concurrent_snapshot_replaces", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		const key = "video:week"
		first := []discovery.RankingSnapshotItem{{ContentID: uuid.NewString(), Score: 4}, {ContentID: uuid.NewString(), Score: 3}}
		second := []discovery.RankingSnapshotItem{{ContentID: uuid.NewString(), Score: 2}, {ContentID: uuid.NewString(), Score: 1}}

		// Pause the first writer during its insert, after its delete has run.
		gate, err := w.pool.Begin(ctx)
		must(t, err)
		defer gate.Rollback(context.Background())
		var gatePID uint32
		must(t, gate.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&gatePID))
		_, err = gate.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", w.schema+":ranking-test")
		must(t, err)
		schema := pgx.Identifier{w.schema}.Sanitize()
		_, err = w.pool.Exec(ctx, fmt.Sprintf(`
CREATE FUNCTION %[1]s.pause_ranking_insert() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN PERFORM pg_advisory_xact_lock(hashtextextended(TG_ARGV[0], 0)); RETURN NEW; END $$;
CREATE TRIGGER pause_ranking_insert AFTER INSERT ON %[1]s.ranking_snapshots FOR EACH ROW
WHEN (NEW.content_id = '%[2]s') EXECUTE FUNCTION %[1]s.pause_ranking_insert('%[3]s')`,
			schema, first[0].ContentID, w.schema+":ranking-test"))
		must(t, err)

		replace := func(items []discovery.RankingSnapshotItem) <-chan error {
			done := make(chan error, 1)
			go func() { done <- a.engine.PutRankingSnapshot(ctx, key, items) }()
			return done
		}
		waitForBlockedWriter := func(blocker uint32, done <-chan error) uint32 {
			t.Helper()
			var pid uint32
			waitFor(t, func() bool {
				select {
				case err := <-done:
					t.Fatalf("replace completed before its blocker was released: %v", err)
				default:
				}
				must(t, w.pool.QueryRow(ctx, `SELECT coalesce(min(pid), 0)
FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid))`, blocker).Scan(&pid))
				return pid != 0
			})
			return pid
		}
		firstDone := replace(first)
		firstPID := waitForBlockedWriter(gatePID, firstDone)
		secondDone := replace(second)
		waitForBlockedWriter(firstPID, secondDone)
		must(t, a.engine.PutRankingSnapshot(ctx, "entities:tag:ranking-test", second))

		must(t, gate.Commit(ctx))
		must(t, <-firstDone)
		must(t, <-secondDone)
		rows, err := w.pool.Query(ctx, `SELECT content_id::text, score FROM `+p.table("ranking_snapshots")+
			` WHERE app_id = $1 AND ranking_key = $2 ORDER BY rank_order`, p.tenant(), key)
		must(t, err)
		got, err := pgx.CollectRows(rows, pgx.RowToStructByPos[discovery.RankingSnapshotItem])
		must(t, err)
		if !slices.Equal(got, second) {
			t.Fatalf("snapshot = %+v, want %+v", got, second)
		}
	})

	heavy, light, spoilers := p.tag("heavy"), p.tag("light"), p.tag("spoilers")
	A := p.article("A oldest", now.Add(-4*time.Hour), nil, heavy)
	B := p.article("B middle", now.Add(-3*time.Hour), nil, heavy)
	C := p.article("C newest", now.Add(-2*time.Hour), nil, light)
	S := p.article("S hidden by default filter", now.Add(-1*time.Hour), nil, spoilers)

	run("CK-J07-S50_empty_snapshots_fall_back_cleanly_and_validate_queries", func(t *testing.T) {
		// With no pushed snapshot yet, sort=popular succeeds and falls back
		// deterministically to newest-first order; spoiler filter still applies.
		page := p.popular(main, ck.GetContentsQuery{})
		if got := among(page, A, B, C, S); !slices.Equal(got, []string{C, B, A}) {
			t.Fatalf("empty snapshot fallback = %v; want [C B A]", got)
		}
		tags := p.entities(main, ck.GetEntitiesQuery{Kind: "tag", Sort: "popular"})
		if got := entityOrder(tags, heavy, light); !slices.Equal(got, []entities.EntityID{heavy, light}) {
			t.Fatalf("empty entity snapshot fallback = %v; want [heavy light]", got)
		}
		for _, q := range []ck.GetContentsQuery{{Window: "bad key!"}, {Window: "../etc"}, {Window: strings.Repeat("a", 129)}, {Page: 2, Cursor: "x"}} {
			q.Kind, q.Sort = "article", "popular"
			_, err := main.GetContents(t.Context(), q)
			requireError(t, err, 400, "invalid_request")
		}
		_, err := main.GetContents(t.Context(), ck.GetContentsQuery{Sort: "popular"})
		requireError(t, err, 400, "invalid_request")
		_, err = main.GetContents(t.Context(), ck.GetContentsQuery{Kind: "article", Sort: "newest", Window: "week"})
		requireError(t, err, 400, "invalid_request")
	})

	run("CK-J07-S51_pushed_snapshots_order_popular_lists_and_enforce_auth", func(t *testing.T) {
		// Non-staff callers cannot push ranking snapshots.
		requireError(t, regular.PutRankingSnapshot(t.Context(), "popular_week", []discovery.RankingSnapshotItem{{ContentID: A, Score: 10}}), 403, "forbidden")
		requireError(t, main.PutRankingSnapshot(t.Context(), "popular_week", []discovery.RankingSnapshotItem{{ContentID: A, Score: 10}}), 401, "unauthorized")
		// Invalid keys and payloads are refused.
		requireError(t, admin.PutRankingSnapshot(t.Context(), "bad key!", []discovery.RankingSnapshotItem{{ContentID: A, Score: 1}}), 400, "invalid_request")
		requireError(t, admin.PutRankingSnapshot(t.Context(), "popular_week", []discovery.RankingSnapshotItem{{ContentID: "not-a-uuid", Score: 1}}), 400, "invalid_request")
		requireError(t, admin.PutRankingSnapshot(t.Context(), "popular_week", []discovery.RankingSnapshotItem{{ContentID: A, Score: 1}, {ContentID: A, Score: 2}}), 400, "invalid_request")

		// Push a week snapshot ordering B > A > S > C; spoilers S remains filtered on main domain.
		must(t, admin.PutRankingSnapshot(t.Context(), "popular_week", []discovery.RankingSnapshotItem{
			{ContentID: B, Score: 95.5},
			{ContentID: A, Score: 42.0},
			{ContentID: S, Score: 30.0},
			{ContentID: C, Score: 10.0},
		}))
		page := p.popular(main, ck.GetContentsQuery{Window: "week"})
		if got := among(page, A, B, C, S); !slices.Equal(got, []string{B, A, C}) {
			t.Fatalf("pushed week snapshot order = %v; want [B A C]", got)
		}
		// Cursor pagination across pushed snapshot preserves exact order.
		var walked []string
		cursor := ""
		for {
			pg := p.popular(main, ck.GetContentsQuery{Window: "week", Limit: 1, Cursor: cursor})
			for _, card := range pg.Contents {
				walked = append(walked, card.ID)
			}
			if pg.NextCursor == "" {
				break
			}
			cursor = pg.NextCursor
		}
		if !slices.Equal(walked, []string{B, A, C}) {
			t.Fatalf("cursor walk = %v; want [B A C]", walked)
		}
		// Kind-scoped snapshot overrides generic window key.
		must(t, a.engine.PutRankingSnapshot(t.Context(), "article:popular_week", []discovery.RankingSnapshotItem{
			{ContentID: C, Score: 500},
			{ContentID: A, Score: 100},
		}))
		page = p.popular(main, ck.GetContentsQuery{Window: "week"})
		if got := among(page, A, B, C); !slices.Equal(got, []string{C, A, B}) {
			t.Fatalf("kind-scoped snapshot order = %v; want [C A B]", got)
		}
		// Entity sort=popular uses pushed entity snapshots (entities:<kind>:<window>).
		must(t, admin.PutRankingSnapshot(t.Context(), "entities:tag:week", []discovery.RankingSnapshotItem{
			{ContentID: string(light), Score: 500},
			{ContentID: string(heavy), Score: 100},
		}))
		tags := p.entities(main, ck.GetEntitiesQuery{Kind: "tag", Sort: "popular", Window: "week"})
		if got := entityOrder(tags, light, heavy); !slices.Equal(got, []entities.EntityID{light, heavy}) {
			t.Fatalf("entity snapshot order = %v; want [light heavy]", got)
		}
		// Atomic clear falls back cleanly to newest order.
		must(t, admin.PutRankingSnapshot(t.Context(), "entities:tag:week", nil))
		must(t, admin.PutRankingSnapshot(t.Context(), "article:popular_week", nil))
		must(t, admin.PutRankingSnapshot(t.Context(), "popular_week", nil))
		page = p.popular(main, ck.GetContentsQuery{Window: "week"})
		if got := among(page, A, B, C); !slices.Equal(got, []string{C, B, A}) {
			t.Fatalf("cleared snapshot fallback = %v; want [C B A]", got)
		}
		// Unknown IDs in a snapshot are harmlessly ignored by catalog joins.
		must(t, admin.PutRankingSnapshot(t.Context(), "popular_30d", []discovery.RankingSnapshotItem{
			{ContentID: uuid.NewString(), Score: 999},
			{ContentID: A, Score: 10},
		}))
		page = p.popular(main, ck.GetContentsQuery{Window: "30d"})
		if got := among(page, A, B, C); !slices.Equal(got, []string{A, C, B}) {
			t.Fatalf("snapshot with unknown ID = %v; want [A C B]", got)
		}
	})

	run("CK-J07-S52_similar_uses_postgres_entity_overlap", func(t *testing.T) {
		sim, err := main.GetContentSimilar(t.Context(), A, ck.GetContentSimilarQuery{Kind: "article", Mode: "hide"})
		must(t, err)
		if len(sim.Contents) == 0 || sim.Contents[0].ID != B {
			t.Fatalf("similar to A = %v; want B first (shared heavy tag)", among(sim, A, B, C, S))
		}
	})
}
