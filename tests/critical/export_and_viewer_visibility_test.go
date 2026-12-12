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
	"github.com/open-rails/contentkit/content"
	"github.com/open-rails/contentkit/entities"
	"github.com/open-rails/contentkit/kinds"
)

func TestExportCatalogAndViewerVisibility(t *testing.T) {
	fixed := false
	w := newWorld(t, func(cfg *ck.Config) {
		cfg.GeoIPCityPath = "../../internal/locationpolicy/testdata/GeoIP2-City-Test.mmdb"
		cfg.Content.EntityKinds["tag"] = kinds.EntityKind{Route: "tags"}
		cfg.Content.EntityKinds["season"] = kinds.EntityKind{Route: "seasons", Ordered: true}
		gallery := cfg.Content.Kinds["gallery"]
		gallery.Entities = []string{"tag", "season"}
		cfg.Content.Kinds["gallery"] = gallery
		article := cfg.Content.Kinds["article"]
		article.Entities = []string{"tag"}
		cfg.Content.Kinds["article"] = article
		cfg.Content.ContentFilters = kinds.ContentFilters{
			AppliesTo: []string{"gallery", "article"},
			Domains: []kinds.Domain{
				{
					Name:  "main",
					Hosts: []string{"main.invalid"},
					Filters: []kinds.ContentFilter{
						{Entity: kinds.EntityRef{Kind: "tag", Slug: "yaoi"}, Visible: false},
						{Entity: kinds.EntityRef{Kind: "tag", Slug: "action"}, Visible: true},
						{Entity: kinds.EntityRef{Kind: "tag", Slug: "restricted"}, Visible: false, UserToggle: &fixed},
					},
				},
				{
					Name:  "required",
					Hosts: []string{"required.invalid"},
					RequireEntities: map[string][]kinds.EntityRef{
						"gallery": {{Kind: "tag", Slug: "sfw"}},
					},
				},
				{
					Name:  "geo-site",
					Hosts: []string{"geo-site.invalid"},
				},
			},
		}
	})

	ctx := t.Context()
	a := w.apps[0]
	admin := a.engine.Client()
	appID := a.cfg.Scope.AppID.String()
	qs := pgx.Identifier{w.schema}.Sanitize()

	createdTags, err := admin.PostEntities(ctx, []entities.EntityInput{
		{Kind: "tag", Slug: "yaoi"},
		{Kind: "tag", Slug: "action"},
		{Kind: "tag", Slug: "restricted", Internal: true},
		{Kind: "tag", Slug: "sfw"},
		{Kind: "tag", Slug: "geo-tag"},
		{Kind: "season", Slug: "season-1"},
	})
	must(t, err)
	tagID := map[string]entities.EntityID{}
	for _, tag := range createdTags {
		tagID[tag.Slug] = tag.ID
	}

	publishAt := func(id string, at time.Time, released bool) {
		t.Helper()
		_, err := w.pool.Exec(ctx, `UPDATE `+qs+`.content_items SET state='published', published=true, published_at=$3 WHERE tenant_id=$1 AND id=$2`, appID, id, at)
		must(t, err)
		_, err = w.pool.Exec(ctx, `UPDATE `+qs+`.content_versions SET state='published', published=true, released=$3, released_access=CASE WHEN $3 THEN COALESCE(released_access, '{"level":"public"}'::jsonb) ELSE NULL END, published_at=$4 WHERE tenant_id=$1 AND content_id=$2`, appID, id, released, at)
		must(t, err)
		_, err = w.pool.Exec(ctx, `UPDATE `+qs+`.content_facets SET released=$3, live_from=$4, published_at=$4, deleted=false WHERE tenant_id=$1 AND content_id=$2`, appID, id, released, at)
		must(t, err)
	}

	now := w.clock.now()
	g1, err := admin.PostContents(ctx, catalog.ContentInput{
		Kind:   "gallery",
		Access: &access.Rule{Level: access.Public},
		Versions: []catalog.VersionInput{{
			Languages: []string{"en"},
			Text: map[string]catalog.VersionText{
				"en": {Title: "Restricted Gallery", Aliases: []string{"RG Alias"}},
				"de": {Title: "Eingeschränkte Galerie"},
			},
		}},
	})
	must(t, err)
	pos2 := 2
	_, err = admin.PutContentEntitiesShared(ctx, g1.ID, entities.ContentEntities{
		Memberships: []entities.Membership{
			{EntityID: tagID["restricted"]},
			{EntityID: tagID["yaoi"]},
			{EntityID: tagID["season-1"], Position: &pos2},
		},
	}, ck.PutContentEntitiesSharedQuery{})
	must(t, err)
	publishAt(g1.ID, now.Add(-time.Hour), true)

	g2, err := admin.PostContents(ctx, catalog.ContentInput{
		Kind:     "gallery",
		Versions: []catalog.VersionInput{{Languages: []string{"en"}, Text: map[string]catalog.VersionText{"en": {Title: "SFW Gallery"}}}},
	})
	must(t, err)
	pos3 := 3
	_, err = admin.PutContentEntitiesShared(ctx, g2.ID, entities.ContentEntities{
		Memberships: []entities.Membership{
			{EntityID: tagID["sfw"]},
			{EntityID: tagID["season-1"], Position: &pos3},
		},
	}, ck.PutContentEntitiesSharedQuery{})
	must(t, err)
	publishAt(g2.ID, now.Add(-30*time.Minute), true)

	draft, err := admin.PostContents(ctx, catalog.ContentInput{
		Kind:     "gallery",
		Versions: []catalog.VersionInput{{Languages: []string{"en"}, Text: map[string]catalog.VersionText{"en": {Title: "Draft"}}}},
	})
	must(t, err)

	// Paginate with Limit: 1 across live items.
	wantIDs := []string{g1.ID, g2.ID}
	slices.Sort(wantIDs)
	var exported []catalog.Content
	cursor := ""
	for {
		page, err := a.engine.ExportCatalogPage(ctx, ck.ExportCatalogQuery{After: cursor, Limit: 1})
		must(t, err)
		exported = append(exported, page.Items...)
		if !page.HasMore {
			if page.NextCursor != "" {
				t.Fatalf("unexpected NextCursor on last page: %q", page.NextCursor)
			}
			break
		}
		cursor = page.NextCursor
	}
	gotIDs := []string{exported[0].ID, exported[1].ID}
	if !slices.Equal(gotIDs, wantIDs) {
		t.Fatalf("exported IDs = %v, want %v", gotIDs, wantIDs)
	}
	byID := map[string]catalog.Content{exported[0].ID: exported[0], exported[1].ID: exported[1]}
	if !slices.ContainsFunc(byID[g1.ID].Entities, func(e catalog.EntitySummary) bool { return e.Slug == "restricted" }) {
		t.Fatalf("internal tag/restricted missing from exported content: %+v", byID[g1.ID].Entities)
	}
	if !slices.ContainsFunc(byID[g1.ID].Entities, func(e catalog.EntitySummary) bool {
		return e.Slug == "season-1" && e.Position != nil && *e.Position == 2
	}) {
		t.Fatalf("ordered season-1 position=2 missing from ExportCatalogPage: %+v", byID[g1.ID].Entities)
	}
	if !slices.ContainsFunc(byID[g1.ID].Entities, func(e catalog.EntitySummary) bool {
		return e.Slug == "restricted" && e.Position == nil
	}) {
		t.Fatalf("unordered tag/restricted unexpectedly carried a position: %+v", byID[g1.ID].Entities)
	}
	gotG2, err := admin.GetContent(ctx, g2.ID, ck.GetContentQuery{})
	must(t, err)
	if !slices.ContainsFunc(gotG2.Entities, func(e catalog.EntitySummary) bool {
		return e.Slug == "season-1" && e.Position != nil && *e.Position == 3
	}) {
		t.Fatalf("ordered season-1 position=3 missing from GetContent: %+v", gotG2.Entities)
	}
	if !slices.ContainsFunc(gotG2.Entities, func(e catalog.EntitySummary) bool {
		return e.Slug == "sfw" && e.Position == nil
	}) {
		t.Fatalf("unordered tag/sfw unexpectedly carried a position on GetContent: %+v", gotG2.Entities)
	}
	if byID[g1.ID].Versions[0].Text["de"].Title != "Eingeschränkte Galerie" {
		t.Fatalf("multi-language text missing from export: %+v", byID[g1.ID].Versions[0].Text)
	}

	batch, err := a.engine.ExportCatalogByIDs(ctx, []string{g1.ID, draft.ID})
	must(t, err)
	if len(batch) != 2 || batch[0].ID != g1.ID || batch[1].ID != draft.ID || batch[1].Live {
		t.Fatalf("ExportCatalogByIDs = %+v", batch)
	}

	// ViewerVisibility checks: domain rules, guest header, signed-in DB prefs, and GeoIP rules.
	_, err = admin.PostModerationLocationRules(ctx, content.LocationRuleInput{
		Locations: []content.LocationEntry{{Country: "GB"}},
		Target:    "site",
		Domains:   []string{"geo-site"},
		Enabled:   true,
	})
	must(t, err)
	_, err = admin.PostModerationLocationRules(ctx, content.LocationRuleInput{
		Locations: []content.LocationEntry{{Country: "GB"}},
		Target:    "entities",
		EntityIDs: []string{string(tagID["geo-tag"])},
		Domains:   []string{"main"},
		Enabled:   true,
	})
	must(t, err)
	_, err = admin.PostModerationLocationRules(ctx, content.LocationRuleInput{
		Locations:  []content.LocationEntry{{Country: "GB"}},
		Target:     "content",
		ContentIDs: []string{g2.ID},
		Domains:    []string{"main"},
		Enabled:    true,
	})
	must(t, err)

	reqVis, err := a.engine.ViewerVisibility(ctx, ck.ViewerVisibilityInput{Host: "required.invalid"})
	must(t, err)
	if !slices.Equal(reqVis.RequiredEntityIDs, []string{string(tagID["sfw"])}) || reqVis.Domain != "required" {
		t.Fatalf("required visibility = %+v", reqVis)
	}

	header, err := json.Marshal(map[string]any{
		"filters": []map[string]any{
			{"entity_id": string(tagID["yaoi"]), "visible": true},
			{"entity_id": string(tagID["action"]), "visible": false},
			{"entity_id": string(tagID["restricted"]), "visible": true},
		},
	})
	must(t, err)
	guestVis, err := a.engine.ViewerVisibility(ctx, ck.ViewerVisibilityInput{
		IP:                "81.2.69.142",
		Host:              "main.invalid",
		PreferencesHeader: string(header),
	})
	must(t, err)
	wantGuest := []string{string(tagID["action"]), string(tagID["restricted"]), string(tagID["geo-tag"])}
	slices.Sort(wantGuest)
	if guestVis.SiteBlocked || guestVis.Country != "GB" || !slices.Equal(guestVis.ExcludedEntityIDs, wantGuest) || !slices.Equal(guestVis.ExcludedContentIDs, []string{g2.ID}) {
		t.Fatalf("guest geo visibility = %+v, want entities=%v content=[%s]", guestVis, wantGuest, g2.ID)
	}

	siteVis, err := a.engine.ViewerVisibility(ctx, ck.ViewerVisibilityInput{IP: "81.2.69.142", Host: "geo-site.invalid"})
	must(t, err)
	if !siteVis.SiteBlocked || siteVis.Domain != "geo-site" || siteVis.Country != "GB" {
		t.Fatalf("site block visibility = %+v", siteVis)
	}
}
