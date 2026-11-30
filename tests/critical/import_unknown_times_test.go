package critical_test

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	ck "github.com/open-rails/contentkit"
	"github.com/open-rails/contentkit/access"
	"github.com/open-rails/contentkit/catalog"
	"github.com/open-rails/contentkit/discovery"
	"github.com/open-rails/contentkit/importer"
)

// An import that does not know a record's times leaves them unknown, never
// its own instant: the record is still live, lists after every dated one and
// falls in no dated window.
func TestImportUnknownTimes(t *testing.T) {
	w := newWorld(t)
	a := w.apps[0]
	admin, public, ctx := a.engine.Client(), a.client(""), t.Context()
	qs := pgx.Identifier{w.schema}.Sanitize()
	app := a.cfg.Scope.AppID.String()
	native := publishedArticle(t, a, "Native today")
	dated := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	record := func(external, state string, at *time.Time) importer.ContentRecord {
		return importer.ContentRecord{ExternalID: external, Kind: "article", State: state, Access: &access.Rule{Level: access.Public},
			PublishedAt: at, CreatedAt: at, Versions: []importer.VersionRecord{{ExternalID: external + "/version", Languages: []string{"en"},
				State: catalog.StatePublished, Text: map[string]catalog.VersionText{"en": {Title: external, Body: "Imported " + external}}}}}
	}
	batch := importer.Batch{Source: "unknown-times", Contents: []importer.ContentRecord{
		record("dated", catalog.StatePublished, &dated), record("undated", catalog.StatePublished, nil), record("undated-deleted", catalog.StateDeleted, nil)}}
	res, err := admin.PostImport(ctx, batch)
	must(t, err)
	if len(res.Failed) != 0 || res.Written[importer.SectionContents] != 3 {
		t.Fatalf("import: %+v", res)
	}
	ids := res.IDs[importer.RecordContent]
	datedID, undatedID, deletedID := ids["dated"], ids["undated"], ids["undated-deleted"]
	waitForWithin(t, 45*time.Second, func() bool {
		wakeDuePublicationJobs(t, a)
		for _, id := range []string{datedID, undatedID} {
			if got, err := public.GetContent(ctx, id, ck.GetContentQuery{}); err != nil || !got.Live {
				return false
			}
		}
		return true
	})
	// Assertions read columns and wire fields, which exist whether or not a
	// time can be unknown.
	type times struct {
		created, updated, publish, published, deleted                              *time.Time
		versionCreated, versionUpdated, versionPublish, versionPublished, liveFrom *time.Time
	}
	stored := func(t *testing.T, id string) times {
		t.Helper()
		var x times
		must(t, w.pool.QueryRow(ctx, `SELECT c.created_at, c.updated_at, c.publish_at, c.published_at, c.deleted_at, v.created_at, v.updated_at, v.publish_at, v.published_at, f.live_from
 FROM `+qs+`.content_items c JOIN `+qs+`.content_versions v ON v.tenant_id = c.tenant_id AND v.content_id = c.id
 JOIN `+qs+`.content_facets f ON f.tenant_id = v.tenant_id AND f.version_id = v.id WHERE c.tenant_id = $1 AND c.id = $2`, app, id).
			Scan(&x.created, &x.updated, &x.publish, &x.published, &x.deleted, &x.versionCreated, &x.versionUpdated, &x.versionPublish, &x.versionPublished, &x.liveFrom))
		return x
	}
	wire := func(t *testing.T, v any) map[string]any {
		t.Helper()
		raw, err := json.Marshal(v)
		must(t, err)
		var m map[string]any
		must(t, json.Unmarshal(raw, &m))
		return m
	}
	absent := func(t *testing.T, what string, m map[string]any, keys ...string) {
		t.Helper()
		for _, k := range keys {
			if v, ok := m[k]; ok {
				t.Fatalf("%s: %s = %v; an unknown time must be absent", what, k, v)
			}
		}
	}

	t.Run("CK-J27-S11_missing_times_stay_unknown", func(t *testing.T) {
		if x := stored(t, undatedID); x != (times{}) {
			t.Fatalf("an undated import was dated: %+v", x)
		}
		u, err := admin.GetContent(ctx, undatedID, ck.GetContentQuery{})
		must(t, err)
		if !u.Live || len(u.Versions) != 1 || !u.Versions[0].Live || u.State != catalog.StatePublished {
			t.Fatalf("an undated published import is not live: %+v", u)
		}
		absent(t, "undated content", wire(t, u), "created_at", "updated_at", "publish_at", "published_at", "deleted_at")
		absent(t, "undated version", wire(t, u.Versions[0]), "publish_at", "published_at")
		statuses, err := admin.GetVersions(ctx, ck.GetVersionsQuery{Ids: []string{u.Versions[0].ID}})
		must(t, err)
		if len(statuses) != 1 {
			t.Fatalf("undated edition status: %+v", statuses)
		}
		if status := wire(t, statuses[0]); status["live"] != true || status["released"] != true {
			t.Fatalf("undated edition status: %v", status)
		} else {
			absent(t, "undated edition status", status, "live_from")
		}
		// A dated record's version, which gives no time, opens at its content's.
		if x := stored(t, datedID); x.created == nil || !x.created.Equal(dated) || x.published == nil || !x.published.Equal(dated) ||
			x.updated != nil || x.versionCreated != nil || x.versionUpdated != nil || x.versionPublished != nil || x.liveFrom == nil || !x.liveFrom.Equal(dated) {
			t.Fatalf("dated import: %+v; want created, published and live_from %v, the rest unknown", x, dated)
		}
		if x := stored(t, deletedID); x != (times{}) {
			t.Fatalf("an undated deletion was dated: %+v", x)
		}
		del, err := admin.GetContent(ctx, deletedID, ck.GetContentQuery{})
		must(t, err)
		if del.State != catalog.StateDeleted {
			t.Fatalf("an undated deletion is %s", del.State)
		}
		if _, err := public.GetContent(ctx, deletedID, ck.GetContentQuery{}); err == nil {
			t.Fatal("an undated deletion is readable")
		}
		// A replay that still gives no times keeps them unknown.
		again, err := admin.PostImport(ctx, batch)
		must(t, err)
		if len(again.Failed) != 0 {
			t.Fatalf("replay: %+v", again)
		}
		if x := stored(t, undatedID); x != (times{}) {
			t.Fatalf("a replay dated the undated import: %+v", x)
		}
	})

	t.Run("CK-J27-S11_undated_lists_after_dated_items", func(t *testing.T) {
		pages := func(t *testing.T, sort string) []string {
			t.Helper()
			var got []string
			q := ck.GetContentsQuery{Kind: "article", Sort: sort, Limit: 1}
			for range 5 {
				page, err := public.GetContents(ctx, q)
				must(t, err)
				for _, card := range page.Contents {
					got = append(got, card.ID)
				}
				if q.Cursor = page.NextCursor; q.Cursor == "" {
					break
				}
			}
			return got
		}
		if got, want := pages(t, "newest"), []string{native.ID, datedID, undatedID}; !slices.Equal(got, want) {
			t.Fatalf("newest = %v; want %v (native, dated, undated)", got, want)
		}
		if got, want := pages(t, "oldest"), []string{datedID, native.ID, undatedID}; !slices.Equal(got, want) {
			t.Fatalf("oldest = %v; want %v (dated, native, undated)", got, want)
		}
	})

	t.Run("CK-J27-S11_undated_falls_in_no_dated_window", func(t *testing.T) {
		in := func(page discovery.ContentPage, id string) bool {
			return slices.ContainsFunc(page.Contents, func(c discovery.Card) bool { return c.ID == id })
		}
		today, err := public.GetContents(ctx, ck.GetContentsQuery{Kind: "article", ReleasedOn: native.PublishedAt.UTC().Format(time.DateOnly)})
		must(t, err)
		if !in(today, native.ID) || in(today, undatedID) || in(today, datedID) {
			t.Fatalf("released today: %+v", today.Contents)
		}
		then, err := public.GetContents(ctx, ck.GetContentsQuery{Kind: "article", ReleasedOn: dated.Format(time.DateOnly)})
		must(t, err)
		if !in(then, datedID) || in(then, undatedID) || len(then.Contents) != 1 {
			t.Fatalf("released %s: %+v", dated.Format(time.DateOnly), then.Contents)
		}
		releases, err := public.GetReleases(ctx, ck.GetReleasesQuery{Kind: "article", Days: 1})
		must(t, err)
		for _, day := range releases.Days {
			if in(discovery.ContentPage{Contents: day.Contents}, undatedID) || in(discovery.ContentPage{Contents: day.Contents}, datedID) {
				t.Fatalf("today's releases list an import: %+v", releases)
			}
		}
	})

	t.Run("CK-J27-S11_imported_publication_emits_no_published_event", func(t *testing.T) {
		published := map[string]bool{}
		for q := (ck.GetEventsQuery{Limit: 100}); ; {
			events, err := admin.GetEvents(ctx, q)
			must(t, err)
			for _, e := range events.Events {
				if e.Type == catalog.EventContentPublished || e.Type == catalog.EventVersionPublished {
					published[e.ContentID] = true
				}
			}
			if !events.HasMore {
				break
			}
			q.After = events.NextCursor
		}
		if !published[native.ID] || published[datedID] || published[undatedID] {
			t.Fatalf("publication events by content: %v (native %s, dated %s, undated %s)", published, native.ID, datedID, undatedID)
		}
	})
}
