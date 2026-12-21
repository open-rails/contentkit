package critical_test

import (
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	ck "github.com/open-rails/contentkit"
	"github.com/open-rails/contentkit/catalog"
	"github.com/open-rails/contentkit/importer"
	"github.com/open-rails/contentkit/kinds"
)

func TestVersionOwnedContent(t *testing.T) {
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	w := newWorld(t, func(c *ck.Config) {
		c.Content = kinds.Config{Languages: []string{"en", "zh"},
			EntityKinds: map[string]kinds.EntityKind{"tag": {Route: "tags", MembershipScopes: []kinds.MembershipScope{kinds.ContentScope, kinds.VersionScope}}},
			Kinds:       map[string]kinds.Kind{"post": {Route: "posts", Presentation: "post", Entities: []string{"tag"}, Versions: kinds.VersionRules{Languages: "one"}}, "blog": {Route: "blog", Presentation: "post", Versions: kinds.VersionRules{Languages: "one", Hidden: true}}}}
	})
	a := w.apps[0]
	pool, schema := w.pool, w.schema
	engine := a.engine
	admin, public := engine.Client(), a.client("")
	must(engine.StartJobs(ctx))
	diagnose := func(id string) {
		t.Helper()
		var rows string
		err := pool.QueryRow(ctx, "SELECT coalesce(jsonb_agg(to_jsonb(t)),'[]'::jsonb)::text FROM "+pgx.Identifier{schema, "content_versions"}.Sanitize()+" t WHERE content_id=$1", id).Scan(&rows)
		t.Logf("content_versions: %s (%v)", rows, err)
	}
	create := func(kind, language, title, body string) catalog.Content {
		t.Helper()
		item, err := admin.PostContents(ctx, catalog.ContentInput{Kind: kind, Versions: []catalog.VersionInput{{Languages: []string{language}, Text: map[string]catalog.VersionText{language: {Title: title, Description: "Summary " + language, Body: body}}}}})
		must(err)
		return item
	}
	publish := func(item catalog.Content) catalog.Content {
		t.Helper()
		_, err := admin.PostContentPublish(ctx, item.ID, catalog.PublishInput{})
		must(err)
		until := time.Now().Add(20 * time.Second)
		for time.Now().Before(until) {
			// Publication is per edition; an already-live default edition does
			// not prove that a newly authored sibling has finished releasing.
			got, err := admin.GetContent(ctx, item.ID, ck.GetContentQuery{})
			must(err)
			ready := len(got.Versions) > 0
			for _, version := range got.Versions {
				ready = ready && version.Live
			}
			if ready {
				return got
			}
			time.Sleep(30 * time.Millisecond)
		}
		diagnose(item.ID)
		t.Fatal("version publication did not complete")
		return catalog.Content{}
	}
	item := create("post", "en", "English title", "English contentkit:i-11111111-1111-4111-8111-111111111111")
	en := item.Versions[0].ID
	var zh string
	t.Run("initial_and_alternative_versions_own_their_text", func(t *testing.T) {
		if item.Title != "English title" || item.Body != "English contentkit:i-11111111-1111-4111-8111-111111111111" {
			t.Fatalf("wrong initial projection: %+v", item)
		}
		added, err := admin.PostContentVersions(ctx, item.ID, catalog.VersionInput{Languages: []string{"zh"}})
		must(err)
		zh = added.ID
		if len(added.Text) != 0 || added.Title != "" || added.Body != "" || added.Cover != nil && (added.Cover.Image != "" || len(added.Cover.Renditions) > 0) {
			t.Fatalf("new version borrowed content: %+v", added)
		}

		if zh == "" {
			t.Fatal("new version absent")
		}
		_, err = admin.PatchVersion(ctx, zh, catalog.VersionInput{Text: map[string]catalog.VersionText{"zh": {Title: "中文标题", Description: "中文简介", Body: "中文 contentkit:i-22222222-2222-4222-8222-222222222222"}}, State: catalog.StatePublished})
		must(err)
		got, err := admin.GetVersion(ctx, en, ck.GetVersionQuery{})
		must(err)
		if got.Title != "English title" || strings.Contains(got.Body, "22222222") {
			t.Fatal("Chinese edit changed English version")
		}
		got, err = admin.GetVersion(ctx, zh, ck.GetVersionQuery{})
		must(err)
		if got.Title != "中文标题" || strings.Contains(got.Body, "11111111") {
			t.Fatal("Chinese version borrowed English content")
		}
	})
	t.Run("feeds_select_text_and_summary_from_the_same_edition", func(t *testing.T) {
		publish(item)
		for _, test := range []struct{ lang, title, summary string }{{"en", "English title", "Summary en"}, {"zh", "中文标题", "中文简介"}} {
			page, err := public.GetContents(ctx, ck.GetContentsQuery{Kind: "post", Language: test.lang, DisplayLanguage: test.lang})
			must(err)
			if len(page.Contents) != 1 || page.Contents[0].Title != test.title || page.Contents[0].Excerpt != test.summary {
				diagnose(item.ID)
				t.Fatalf("wrong language card: %+v", page)
			}
		}
	})
	t.Run("title_sort_and_cursor_use_the_displayed_edition", func(t *testing.T) {
		makePair := func(enTitle, zhTitle string) catalog.Content {
			pair, err := admin.PostContents(ctx, catalog.ContentInput{Kind: "post", Versions: []catalog.VersionInput{
				{Languages: []string{"en"}, Text: map[string]catalog.VersionText{"en": {Title: enTitle, Body: "English body"}}},
				{Languages: []string{"zh"}, Text: map[string]catalog.VersionText{"zh": {Title: zhTitle, Body: "Chinese body"}}},
			}})
			must(err)
			publish(pair)
			return pair
		}
		zulu, mango := makePair("Zulu English", "Aardvark Chinese"), makePair("Mango English", "Zebra Chinese")
		query := ck.GetContentsQuery{Kind: "post", Ids: []string{zulu.ID, mango.ID}, Language: "en", DisplayLanguage: "zh", Sort: "title", Limit: 1}
		first, err := public.GetContents(ctx, query)
		must(err)
		if len(first.Contents) != 1 || first.Contents[0].ID != mango.ID || first.Contents[0].Title != "Mango English" || first.Contents[0].Version.ID != mango.Versions[0].ID || first.NextCursor == "" {
			t.Fatalf("sort borrowed sibling text: %+v", first)
		}
		query.Cursor = first.NextCursor
		second, err := public.GetContents(ctx, query)
		must(err)
		if len(second.Contents) != 1 || second.Contents[0].ID != zulu.ID || second.Contents[0].Title != "Zulu English" || second.Contents[0].Version.ID != zulu.Versions[0].ID {
			t.Fatalf("title cursor changed selected edition: %+v", second)
		}
	})
	t.Run("hidden_initial_version_and_import_use_the_same_contract", func(t *testing.T) {
		origin := "原題"
		hidden := catalog.VersionInput{
			Languages: []string{"zh"}, OriginalTitle: &origin,
			Text: map[string]catalog.VersionText{"zh": {Title: "Hidden Chinese", Body: "Body of hidden edition"}},
		}
		blog, err := admin.PostContents(ctx, catalog.ContentInput{Kind: "blog", Versions: []catalog.VersionInput{hidden}})
		must(err)
		blog = publish(blog)
		if len(blog.Versions) != 1 || blog.Title != "Hidden Chinese" || blog.Body != "Body of hidden edition" || blog.OriginalTitle != origin {
			t.Fatalf("wrong hidden initial edition: %+v", blog)
		}

		english := catalog.VersionText{Title: "English title", Body: "English body"}
		versions := []importer.VersionRecord{
			{ExternalID: "en", Languages: []string{"en"}, State: catalog.StatePublished, Text: map[string]catalog.VersionText{"en": english}},
			{ExternalID: "zh", Languages: []string{"zh"}, State: catalog.StatePublished, Text: map[string]catalog.VersionText{"zh": {Title: "Initial Chinese", Body: "Initial Chinese body"}}},
		}
		batch := importer.Batch{Source: "version-owned-test", Contents: []importer.ContentRecord{
			{ExternalID: "post", Kind: "post", State: catalog.StatePublished, Access: &item.Access, Versions: versions},
		}}
		result, err := admin.PostImport(ctx, batch)
		must(err)
		importedID := result.IDs[importer.RecordContent]["post"]
		importedEn := result.IDs[importer.RecordVersion]["en"]
		importedZh := result.IDs[importer.RecordVersion]["zh"]
		if len(result.Failed) != 0 || importedID == "" || importedEn == "" || importedZh == "" {
			t.Fatalf("initial import: %+v", result)
		}

		updated := versions[1]
		updated.OriginalTitle = &origin
		updated.Text = map[string]catalog.VersionText{"zh": {Title: "导入标题", Body: "只属于中文版"}}
		batch.Contents[0].Versions = []importer.VersionRecord{updated}
		result, err = admin.PostImport(ctx, batch)
		must(err)
		if len(result.Failed) != 0 || result.IDs[importer.RecordContent]["post"] != importedID || result.IDs[importer.RecordVersion]["zh"] != importedZh {
			t.Fatalf("mapped version update: %+v", result)
		}
		got, err := admin.GetVersion(ctx, importedZh, ck.GetVersionQuery{})
		must(err)
		if got.Title != "导入标题" || got.Body != "只属于中文版" || got.OriginalTitle != origin {
			t.Fatalf("wrong imported version text: %+v", got)
		}
		got, err = admin.GetVersion(ctx, importedEn, ck.GetVersionQuery{})
		must(err)
		if got.Title != english.Title || got.Body != english.Body || got.OriginalTitle != "" {
			t.Fatalf("import changed sibling: %+v", got)
		}
	})
}
