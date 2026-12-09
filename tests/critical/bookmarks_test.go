package critical_test

import (
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	ck "github.com/open-rails/contentkit"
	"github.com/open-rails/contentkit/catalog"
	"github.com/open-rails/contentkit/discovery"
	"github.com/open-rails/contentkit/entities"
	"github.com/open-rails/contentkit/kinds"
)

var loopbackProxies = []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8"), netip.MustParsePrefix("::1/128")}

type analyticsWorld struct {
	*world
	a *application
}

func newAnalyticsWorld(t *testing.T, configure ...func(*ck.Config)) *analyticsWorld {
	t.Helper()
	w := newWorld(t, configure...)
	a := w.apps[0]
	startPublicationRuntime(t, a)
	return &analyticsWorld{world: w, a: a}
}

func (x *analyticsWorld) app() uuid.UUID { return uuid.UUID(x.a.cfg.Scope.AppID) }

func (x *analyticsWorld) article(t *testing.T, title string, pages int) catalog.Content {
	t.Helper()
	item := publishedArticle(t, x.a, title)
	_, err := x.pool.Exec(t.Context(), `UPDATE `+x.schema+`.content_versions SET pages = $1 WHERE content_id = $2`, pages, item.ID)
	must(t, err)
	return item
}

type readingRow struct {
	firstDay, lastSeen *time.Time
	outcome            int16
	furthest           int32
	position           *int32
	hidden             bool
}

func (x *analyticsWorld) state(t *testing.T, who uuid.UUID, content string) (readingRow, bool) {
	t.Helper()
	var r readingRow
	err := x.pool.QueryRow(t.Context(), `SELECT first_day, last_seen_at, best_outcome, furthest, "position", hidden FROM `+x.schema+`.reading_state
 WHERE app_id = $1 AND subject = $2 AND content_id = $3`, x.app(), who, content).Scan(&r.firstDay, &r.lastSeen, &r.outcome, &r.furthest, &r.position, &r.hidden)
	if err != nil && strings.Contains(err.Error(), "no rows") {
		return r, false
	}
	must(t, err)
	return r, true
}

func opened(t *testing.T, client *ck.Client, content string) {
	t.Helper()
	must(t, client.PostActivity(t.Context(), discovery.Activity{Events: []discovery.ActivityEvent{{Type: discovery.ActivityOpen, ContentID: content}}}))
}

func ids(page discovery.ContentPage) []string {
	out := []string{}
	for _, c := range page.Contents {
		out = append(out, c.ID)
	}
	return out
}

// TestViewerBookmarks verifies the synchronous PostgreSQL viewer bookmarking
// surface (reading_state, history, continue, hidden) and guest filter merge
// without ClickHouse or delayed fold jobs.
func TestViewerBookmarks(t *testing.T) {
	w := newWorld(t, func(cfg *ck.Config) {
		cfg.Content.EntityKinds["tag"] = kinds.EntityKind{Route: "tags"}
		article := cfg.Content.Kinds["article"]
		article.Entities = []string{"tag"}
		cfg.Content.Kinds["article"] = article
	})
	a := w.apps[0]
	admin := a.engine.Client()
	tags, err := admin.PostEntities(t.Context(), []entities.EntityInput{
		{Kind: "tag", Slug: "spoilers", Names: []entities.Name{{Language: "en", Kind: "name", Name: "Spoilers"}}},
		{Kind: "tag", Slug: "mature", Names: []entities.Name{{Language: "en", Kind: "name", Name: "Mature"}}},
	})
	must(t, err)
	a.server.Close()
	must(t, a.engine.Close(t.Context()))
	a.cfg.Content.ContentFilters = kinds.ContentFilters{AppliesTo: []string{"article"}, Domains: []kinds.Domain{
		{Name: "main", Filters: []kinds.ContentFilter{
			{Entity: kinds.EntityRef{Kind: "tag", Slug: "spoilers"}, Visible: true},
			{Entity: kinds.EntityRef{Kind: "tag", Slug: "mature"}, Visible: true},
		}},
	}}
	a.cfg.Database.SkipMigrations = true
	a.engine, err = ck.New(t.Context(), a.cfg, a.deps)
	must(t, err)
	a.server = mountEngine(t, a.engine)

	first := publishedArticle(t, a, "Bookmark first")
	second := publishedArticle(t, a, "Bookmark second")
	_, token := w.person(t, 0)
	reader, anon := a.client(token), a.client("")
	ctx := t.Context()

	t.Run("CK-J32-S01_synchronous_activity_and_continue_reading", func(t *testing.T) {
		// Signed-out activity & continue are refused (401).
		requireError(t, anon.PostActivity(ctx, discovery.Activity{Events: []discovery.ActivityEvent{{Type: discovery.ActivityOpen, ContentID: first.ID}}}), 401, "unauthorized")
		_, err := anon.GetMeContinue(ctx, ck.GetMeContinueQuery{Kind: "article"})
		requireError(t, err, 401, "unauthorized")

		// Signed-in open + partial progress immediately reflects in history and continue.
		must(t, reader.PostActivity(ctx, discovery.Activity{Events: []discovery.ActivityEvent{
			{Type: discovery.ActivityOpen, ContentID: first.ID},
			{Type: discovery.ActivityProgress, ContentID: first.ID, ActiveMS: 5000, Furthest: 3, Current: 3, Length: 10},
		}}))
		cont, err := reader.GetMeContinue(ctx, ck.GetMeContinueQuery{Kind: "article"})
		must(t, err)
		if len(cont.Contents) != 1 || cont.Contents[0].ID != first.ID || cont.Contents[0].Viewer == nil || cont.Contents[0].Viewer.Position == nil || *cont.Contents[0].Viewer.Position != 3 {
			t.Fatalf("continue reading after partial progress = %+v", cont.Contents)
		}
		hist, err := reader.GetMeHistory(ctx, ck.GetMeHistoryQuery{Kind: "article", Status: "in_progress"})
		must(t, err)
		if len(hist.Contents) != 1 || hist.Contents[0].ID != first.ID {
			t.Fatalf("in_progress history = %v; want [%s]", ids(hist), first.ID)
		}
		// Unseen excludes the opened item.
		unseen, err := reader.GetContents(ctx, ck.GetContentsQuery{Kind: "article", ViewStatus: "unseen"})
		must(t, err)
		assertCards(t, unseen, second.ID)

		// Completing the item immediately moves it out of continue into completed history.
		must(t, reader.PostActivity(ctx, discovery.Activity{Events: []discovery.ActivityEvent{
			{Type: discovery.ActivityProgress, ContentID: first.ID, ActiveMS: 10000, Furthest: 10, Current: 10, Length: 10},
		}}))
		cont, err = reader.GetMeContinue(ctx, ck.GetMeContinueQuery{Kind: "article"})
		must(t, err)
		if len(cont.Contents) != 0 {
			t.Fatalf("completed item stayed in continue: %v", ids(cont))
		}
		done, err := reader.GetMeHistory(ctx, ck.GetMeHistoryQuery{Kind: "article", Status: "completed"})
		must(t, err)
		if len(done.Contents) != 1 || done.Contents[0].ID != first.ID {
			t.Fatalf("completed history = %v; want [%s]", ids(done), first.ID)
		}
		must(t, reader.DeleteMeHistory(ctx, ck.DeleteMeHistoryQuery{ContentId: first.ID}))
		afterClear, err := reader.GetMeHistory(ctx, ck.GetMeHistoryQuery{Kind: "article"})
		must(t, err)
		if len(afterClear.Contents) != 0 {
			t.Fatalf("history remained after delete: %v", ids(afterClear))
		}
	})

	t.Run("CK-J32-S08_hide_and_unhide_is_immediate", func(t *testing.T) {
		requireError(t, anon.PutContentHidden(ctx, first.ID), 401, "unauthorized")
		requireError(t, anon.DeleteContentHidden(ctx, first.ID), 401, "unauthorized")

		must(t, reader.PutContentHidden(ctx, first.ID))
		listed, err := reader.GetContents(ctx, ck.GetContentsQuery{Kind: "article"})
		must(t, err)
		assertCards(t, listed, second.ID)
		must(t, reader.DeleteContentHidden(ctx, first.ID))
		listed, err = reader.GetContents(ctx, ck.GetContentsQuery{Kind: "article"})
		must(t, err)
		assertCards(t, listed, first.ID, second.ID)
	})

	t.Run("CK-J32-S09_continue_pages_fill_past_filtered_rows", func(t *testing.T) {
		_, token := w.person(t, 0)
		reader := a.client(token)
		admin := a.engine.Client()
		var articles []string
		for _, title := range []string{"Continue oldest", "Continue middle", "Continue newest visible", "Continue unpublished first", "Continue unpublished second"} {
			articles = append(articles, publishedArticle(t, a, title).ID)
		}
		base := w.clock.now()
		t.Cleanup(func() { w.clock.set(base) })
		for i, id := range articles {
			w.clock.set(base.Add(time.Duration(i) * time.Second))
			opened(t, reader, id)
		}
		for _, id := range articles[3:] {
			_, err := admin.PostContentUnpublish(ctx, id)
			must(t, err)
		}

		query := ck.GetMeContinueQuery{Kind: "article", Limit: 2}
		page, err := reader.GetMeContinue(ctx, query)
		must(t, err)
		if got, want := ids(page), []string{articles[2], articles[1]}; !slices.Equal(got, want) || page.NextCursor == "" {
			t.Fatalf("continue page 1 = %v, cursor %q; want %v and a next cursor", got, page.NextCursor, want)
		}
		query.Cursor = page.NextCursor
		page, err = reader.GetMeContinue(ctx, query)
		must(t, err)
		if got, want := ids(page), articles[:1]; !slices.Equal(got, want) || page.NextCursor != "" {
			t.Fatalf("continue page 2 = %v, cursor %q; want %v and an empty cursor", got, page.NextCursor, want)
		}
	})

	t.Run("CK-J40-S08_signin_merges_browser_filters", func(t *testing.T) {
		person, personToken := w.person(t, 0)
		signed := a.client(personToken)
		falseVal, trueVal := false, true
		// Account already explicitly allows mature; guest hid spoilers and mature.
		_, err := signed.PatchMeContentFilters(ctx, discovery.ContentFiltersUpdate{
			Filters: []discovery.GuestFilterSetting{{EntityID: string(tags[1].ID), Visible: &trueVal}},
		}, ck.PatchMeContentFiltersQuery{})
		must(t, err)
		merged, err := signed.PostMeContentFiltersMerge(ctx, discovery.ContentFiltersMerge{
			AccountID: person.ID,
			Filters: []discovery.GuestFilterSetting{
				{EntityID: string(tags[0].ID), Visible: &falseVal},
				{EntityID: string(tags[1].ID), Visible: &falseVal},
			},
		}, ck.PostMeContentFiltersMergeQuery{})
		must(t, err)
		vis := map[string]bool{}
		for _, f := range merged.Filters {
			vis[string(f.Entity.ID)] = f.Visible
		}
		if vis[string(tags[0].ID)] || vis[string(tags[1].ID)] {
			t.Fatalf("merged guest filters did not apply hide-wins: %+v", vis)
		}
	})
}
