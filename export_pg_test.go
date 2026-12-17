package contentkit

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"maps"
	"math"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/open-rails/authkit/auth"
	"github.com/open-rails/contentkit/access"
	"github.com/open-rails/contentkit/catalog"
	"github.com/open-rails/contentkit/content"
	"github.com/open-rails/contentkit/entities"
	"github.com/open-rails/contentkit/internal/gate"
	"github.com/open-rails/contentkit/kinds"
)

type exportTestAuth struct{}

func (exportTestAuth) Authenticate(*http.Request) (auth.Verified, error) {
	return nil, auth.ErrUnauthenticated
}
func (exportTestAuth) ResolveScopedActor(_ context.Context, v auth.Verified) (gate.ScopedActor, error) {
	if v == nil {
		return gate.ScopedActor{}, nil
	}
	sub := v.Identity().Subject
	return gate.ScopedActor{ActorID: sub, AccountID: sub}, nil
}
func (exportTestAuth) Authorize(_ context.Context, _ auth.Verified, _, _ string) (bool, error) {
	return false, nil
}

func openExportTestEngine(t *testing.T, now time.Time) (*Engine, *pgxpool.Pool, string, string) {
	t.Helper()
	dsn := os.Getenv("CONTENTKIT_TEST_URL")
	if dsn == "" {
		t.Skip("CONTENTKIT_TEST_URL is required for Postgres export/visibility integration tests")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect postgres: %v", err)
	}
	t.Cleanup(pool.Close)

	schema := "ck_it_exp_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	accountSchema := schema + "_acct"
	riverSchema := schema + "_river"
	t.Cleanup(func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		for _, s := range []string{schema, accountSchema, riverSchema} {
			if _, err := pool.Exec(cleanCtx, "DROP SCHEMA IF EXISTS "+pgx.Identifier{s}.Sanitize()+" CASCADE"); err != nil {
				t.Errorf("drop schema %s: %v", s, err)
			}
		}
	})

	fixed := false
	scope := Scope{TenantID: NewTenantID(), AppID: NewAppID()}
	cfg := Config{
		Scope:         &scope,
		GeoIPCityPath: "internal/locationpolicy/testdata/GeoIP2-City-Test.mmdb",
		Database: DatabaseConfig{
			Schema:      schema,
			RiverSchema: riverSchema,
		},
		Accounts: &AccountsConfig{Schema: accountSchema},
		Content: kinds.Config{
			Languages:    []string{"en", "ja"},
			Restrictions: []string{"no_index"},
			EntityKinds: map[string]kinds.EntityKind{
				"tag":    {Route: "tags", MembershipScopes: []kinds.MembershipScope{kinds.ContentScope, kinds.VersionScope}},
				"season": {Route: "seasons", Ordered: true, MembershipScopes: []kinds.MembershipScope{kinds.ContentScope, kinds.VersionScope}},
			},
			Kinds: map[string]kinds.Kind{
				"gallery": {
					Route:        "galleries",
					Presentation: "reader",
					Entities:     []string{"tag", "season"},
					Attributes: map[string]kinds.Attribute{
						"series_code": {Type: "string"},
					},
					Versions: kinds.VersionRules{Languages: "one"},
				},
				"video": {
					Route:        "videos",
					Presentation: "player",
					Entities:     []string{"tag", "season"},
					Versions:     kinds.VersionRules{Languages: "one"},
				},
			},
			ContentFilters: kinds.ContentFilters{
				AppliesTo: []string{"gallery", "video"},
				Domains: []kinds.Domain{
					{
						Name:  "main",
						Hosts: []string{"main.invalid"},
						Filters: []kinds.ContentFilter{
							{Entity: kinds.EntityRef{Kind: "tag", Slug: "yaoi"}, Visible: false},
							{Entity: kinds.EntityRef{Kind: "tag", Slug: "furry"}, Visible: false},
							{Entity: kinds.EntityRef{Kind: "tag", Slug: "action"}, Visible: true},
							{Entity: kinds.EntityRef{Kind: "tag", Slug: "hard-hidden"}, Visible: false, UserToggle: &fixed},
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
					{
						Name:  "missing",
						Hosts: []string{"missing.invalid"},
						Filters: []kinds.ContentFilter{
							{Entity: kinds.EntityRef{Kind: "tag", Slug: "not-created"}, Visible: false, UserToggle: &fixed},
						},
					},
				},
			},
		},
	}

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	e, err := New(ctx, cfg, Deps{
		Postgres: pool,
		Auth:     exportTestAuth{},
		Logger:   log,
		Clock:    func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("contentkit.New: %v", err)
	}
	t.Cleanup(func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := e.Close(cleanCtx); err != nil {
			t.Errorf("close engine: %v", err)
		}
	})
	return e, pool, schema, scope.AppID.String()
}

func TestExportCatalogPageAndByIDsPG(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	e, pool, schema, appID := openExportTestEngine(t, now)
	ctx := t.Context()
	admin := e.Client()

	createdTags, err := admin.PostEntities(ctx, []entities.EntityInput{
		{Kind: "tag", Slug: "yaoi", Names: []entities.Name{{Language: "en", Kind: "name", Name: "Yaoi"}, {Language: "ja", Kind: "name", Name: "やおい"}}},
		{Kind: "tag", Slug: "furry", Names: []entities.Name{{Language: "en", Kind: "name", Name: "Furry"}}},
		{Kind: "tag", Slug: "action", Names: []entities.Name{{Language: "en", Kind: "name", Name: "Action"}, {Language: "ja", Kind: "name", Name: "アクション"}, {Language: "ja", Kind: "alias", Name: "アクション別名"}}},
		{Kind: "tag", Slug: "hard-hidden", Names: []entities.Name{{Language: "en", Kind: "name", Name: "Hard Hidden"}}},
		{Kind: "tag", Slug: "restricted", Internal: true, Names: []entities.Name{{Language: "en", Kind: "name", Name: "Restricted"}, {Language: "ja", Kind: "name", Name: "制限"}}},
		{Kind: "tag", Slug: "sfw", Names: []entities.Name{{Language: "en", Kind: "name", Name: "SFW"}}},
		{Kind: "season", Slug: "season-one", Names: []entities.Name{{Language: "en", Kind: "name", Name: "Season One"}, {Language: "ja", Kind: "name", Name: "シーズン1"}}},
	})
	if err != nil {
		t.Fatalf("PostEntities: %v", err)
	}
	tagBySlug := map[string]entities.EntityID{}
	for _, tag := range createdTags {
		tagBySlug[tag.Slug] = tag.ID
	}

	qs := pgx.Identifier{schema}.Sanitize()
	publishNow := func(t *testing.T, contentID string, liveFrom time.Time, released bool) {
		t.Helper()
		if _, err := pool.Exec(ctx, `UPDATE `+qs+`.content_items SET state='published', published=true, published_at=$3 WHERE tenant_id=$1 AND id=$2`, appID, contentID, liveFrom); err != nil {
			t.Fatalf("publish item %s: %v", contentID, err)
		}
		if _, err := pool.Exec(ctx, `UPDATE `+qs+`.content_versions SET state='published', published=true, released=$3, released_access=CASE WHEN $3 THEN COALESCE(released_access, '{"level":"public"}'::jsonb) ELSE NULL END, published_at=$4 WHERE tenant_id=$1 AND content_id=$2`, appID, contentID, released, liveFrom); err != nil {
			t.Fatalf("publish versions %s: %v", contentID, err)
		}
		if _, err := pool.Exec(ctx, `UPDATE `+qs+`.content_facets SET released=$3, live_from=$4, published_at=$4, deleted=false WHERE tenant_id=$1 AND content_id=$2`, appID, contentID, released, liveFrom); err != nil {
			t.Fatalf("publish facets %s: %v", contentID, err)
		}
	}

	// 1. Multi-language gallery with attributes, restrictions, creators, internal tag on content.
	creators := []catalog.Creator{{UserID: "creator-1", Role: "artist", Position: 0}}
	g1, err := admin.PostContents(ctx, catalog.ContentInput{
		Kind:         "gallery",
		Access:       &access.Rule{Level: access.Public},
		Restrictions: []string{"no_index"},
		Attributes:   map[string]any{"series_code": "S-001"},
		Creators:     &creators,
		Versions: []catalog.VersionInput{
			{
				Languages: []string{"en"},
				Text: map[string]catalog.VersionText{
					"en": {Title: "Gallery One EN", Description: "Desc EN", Aliases: []string{"Alias EN"}},
					"ja": {Title: "ギャラリー1", Description: "説明", Aliases: []string{"別名1"}},
				},
			},
			{
				Languages: []string{"ja"},
				Text: map[string]catalog.VersionText{
					"ja": {Title: "Gallery One JP Edition", Aliases: []string{"JP Edition"}},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("create g1: %v", err)
	}
	pos2 := 2
	if _, err := admin.PutContentEntitiesShared(ctx, g1.ID, entities.ContentEntities{
		Memberships: []entities.Membership{
			{EntityID: tagBySlug["restricted"]},
			{EntityID: tagBySlug["action"]},
			{EntityID: tagBySlug["season-one"], Position: &pos2},
		},
	}, PutContentEntitiesSharedQuery{}); err != nil {
		t.Fatalf("attach content entities g1: %v", err)
	}
	publishNow(t, g1.ID, now.Add(-2*time.Hour), true)

	// 2. Gallery with internal tag on version + soft-hidden tag yaoi on content.
	g2, err := admin.PostContents(ctx, catalog.ContentInput{
		Kind: "gallery",
		Versions: []catalog.VersionInput{{
			Languages: []string{"en"},
			Text:      map[string]catalog.VersionText{"en": {Title: "Yaoi Gallery"}},
		}},
	})
	if err != nil {
		t.Fatalf("create g2: %v", err)
	}
	if _, err := admin.PutContentEntitiesShared(ctx, g2.ID, entities.ContentEntities{
		Memberships: []entities.Membership{{EntityID: tagBySlug["yaoi"]}},
	}, PutContentEntitiesSharedQuery{}); err != nil {
		t.Fatalf("attach content entities g2: %v", err)
	}
	pos3 := 3
	if _, err := admin.PutVersionEntities(ctx, g2.Versions[0].ID, entities.ContentEntities{
		Memberships: []entities.Membership{
			{EntityID: tagBySlug["restricted"]},
			{EntityID: tagBySlug["season-one"], Position: &pos3},
		},
	}, PutVersionEntitiesQuery{}); err != nil {
		t.Fatalf("attach version entities g2: %v", err)
	}
	publishNow(t, g2.ID, now.Add(-90*time.Minute), true)

	// 3. Gallery with hard-hidden tag (user_toggle: false).
	g3, err := admin.PostContents(ctx, catalog.ContentInput{
		Kind: "gallery",
		Versions: []catalog.VersionInput{{
			Languages: []string{"en"},
			Text:      map[string]catalog.VersionText{"en": {Title: "Hard Hidden Gallery"}},
		}},
	})
	if err != nil {
		t.Fatalf("create g3: %v", err)
	}
	if _, err := admin.PutContentEntitiesShared(ctx, g3.ID, entities.ContentEntities{
		Memberships: []entities.Membership{{EntityID: tagBySlug["hard-hidden"]}},
	}, PutContentEntitiesSharedQuery{}); err != nil {
		t.Fatalf("attach content entities g3: %v", err)
	}
	publishNow(t, g3.ID, now.Add(-1*time.Hour), true)

	// 4. Plain SFW gallery.
	g4, err := admin.PostContents(ctx, catalog.ContentInput{
		Kind: "gallery",
		Versions: []catalog.VersionInput{{
			Languages: []string{"en"},
			Text:      map[string]catalog.VersionText{"en": {Title: "SFW Gallery"}},
		}},
	})
	if err != nil {
		t.Fatalf("create g4: %v", err)
	}
	pos4 := 4
	if _, err := admin.PutContentEntitiesShared(ctx, g4.ID, entities.ContentEntities{
		Memberships: []entities.Membership{
			{EntityID: tagBySlug["sfw"]},
			{EntityID: tagBySlug["season-one"], Position: &pos4},
		},
	}, PutContentEntitiesSharedQuery{}); err != nil {
		t.Fatalf("attach content entities g4: %v", err)
	}
	publishNow(t, g4.ID, now.Add(-30*time.Minute), true)

	// 5. Live video.
	v1, err := admin.PostContents(ctx, catalog.ContentInput{
		Kind: "video",
		Versions: []catalog.VersionInput{{
			Languages: []string{"en"},
			Text:      map[string]catalog.VersionText{"en": {Title: "Live Video"}},
		}},
	})
	if err != nil {
		t.Fatalf("create v1: %v", err)
	}
	pos5 := 5
	if _, err := admin.PutVersionEntities(ctx, v1.Versions[0].ID, entities.ContentEntities{
		Memberships: []entities.Membership{
			{EntityID: tagBySlug["action"]},
			{EntityID: tagBySlug["season-one"], Position: &pos5},
		},
	}, PutVersionEntitiesQuery{}); err != nil {
		t.Fatalf("attach version entities v1: %v", err)
	}
	publishNow(t, v1.ID, now.Add(-15*time.Minute), true)

	// 6. Draft gallery (must be excluded from ExportCatalogPage).
	draftItem, err := admin.PostContents(ctx, catalog.ContentInput{
		Kind: "gallery",
		Versions: []catalog.VersionInput{{
			Languages: []string{"en"},
			Text:      map[string]catalog.VersionText{"en": {Title: "Draft Gallery"}},
		}},
	})
	if err != nil {
		t.Fatalf("create draft: %v", err)
	}

	// 7. Deleted gallery (must be excluded from ExportCatalogPage).
	deletedItem, err := admin.PostContents(ctx, catalog.ContentInput{
		Kind: "gallery",
		Versions: []catalog.VersionInput{{
			Languages: []string{"en"},
			Text:      map[string]catalog.VersionText{"en": {Title: "Deleted Gallery"}},
		}},
	})
	if err != nil {
		t.Fatalf("create deleted: %v", err)
	}
	publishNow(t, deletedItem.ID, now.Add(-2*time.Hour), true)
	if err := admin.DeleteVersion(ctx, deletedItem.Versions[0].ID); err != nil {
		t.Fatalf("delete item: %v", err)
	}

	// 8. Future-scheduled gallery (must be excluded from ExportCatalogPage).
	futureItem, err := admin.PostContents(ctx, catalog.ContentInput{
		Kind: "gallery",
		Versions: []catalog.VersionInput{{
			Languages: []string{"en"},
			Text:      map[string]catalog.VersionText{"en": {Title: "Future Gallery"}},
		}},
	})
	if err != nil {
		t.Fatalf("create future: %v", err)
	}
	publishNow(t, futureItem.ID, now.Add(24*time.Hour), true)

	// 9. Unreleased published gallery (must be excluded from ExportCatalogPage).
	unreleasedItem, err := admin.PostContents(ctx, catalog.ContentInput{
		Kind: "gallery",
		Versions: []catalog.VersionInput{{
			Languages: []string{"en"},
			Text:      map[string]catalog.VersionText{"en": {Title: "Unreleased Gallery"}},
		}},
	})
	if err != nil {
		t.Fatalf("create unreleased: %v", err)
	}
	publishNow(t, unreleasedItem.ID, now.Add(-10*time.Minute), false)

	// Seed content-level interaction counts (plus a version-level row on g1 that must not override parent counts).
	if _, err := pool.Exec(ctx, `INSERT INTO `+qs+`.content_interaction_counts
		(tenant_id, content_kind, content_id, content_version_id, likes, dislikes, favorites, updated_at) VALUES
		($1, 'gallery', $2, NULL, 20, 2, 15, $6),
		($1, 'gallery', $2, $3, 999, 0, 999, $6),
		($1, 'gallery', $4, NULL, 5, 0, 3, $7),
		($1, 'video',   $5, NULL, 0, 4, 1, $8)`,
		appID, g1.ID, g1.Versions[0].ID, g2.ID, v1.ID,
		now.Add(-20*time.Minute), now.Add(-10*time.Minute), now.Add(-5*time.Minute)); err != nil {
		t.Fatalf("seed interaction counts: %v", err)
	}

	// Paginate across all live items with Limit: 2.
	wantLiveIDs := []string{g1.ID, g2.ID, g3.ID, g4.ID, v1.ID}
	slices.Sort(wantLiveIDs)

	var all []catalog.Content
	var pageSizes []int
	cursor := ""
	for {
		page, err := e.ExportCatalogPage(ctx, ExportCatalogQuery{After: cursor, Limit: 2})
		if err != nil {
			t.Fatalf("ExportCatalogPage(after=%q): %v", cursor, err)
		}
		pageSizes = append(pageSizes, len(page.Items))
		all = append(all, page.Items...)
		if page.HasMore {
			if page.NextCursor == "" || page.NextCursor != page.Items[len(page.Items)-1].ID {
				t.Fatalf("unexpected cursor on intermediate page: hasMore=%v next=%q lastID=%q", page.HasMore, page.NextCursor, page.Items[len(page.Items)-1].ID)
			}
			cursor = page.NextCursor
		} else {
			if page.NextCursor != "" {
				t.Fatalf("final page should have empty NextCursor, got %q", page.NextCursor)
			}
			break
		}
	}
	if !slices.Equal(pageSizes, []int{2, 2, 1}) {
		t.Fatalf("pageSizes = %v, want [2 2 1]", pageSizes)
	}
	gotIDs := make([]string, len(all))
	byID := map[string]catalog.Content{}
	for i, item := range all {
		gotIDs[i] = item.ID
		byID[item.ID] = item
	}
	if !slices.Equal(gotIDs, wantLiveIDs) {
		t.Fatalf("exported IDs = %v, want %v", gotIDs, wantLiveIDs)
	}

	// Verify rich fields and internal entities on g1 and g2.
	expG1 := byID[g1.ID]
	if !expG1.Live || expG1.State != catalog.StatePublished {
		t.Fatalf("g1 state=%q live=%v", expG1.State, expG1.Live)
	}
	if len(expG1.Versions) != 2 {
		t.Fatalf("g1 versions = %d, want 2", len(expG1.Versions))
	}
	if expG1.Versions[0].Text["ja"].Title != "ギャラリー1" || !slices.Equal(expG1.Versions[0].Text["ja"].Aliases, []string{"別名1"}) {
		t.Fatalf("g1 ja text/aliases not preserved: %+v", expG1.Versions[0].Text["ja"])
	}
	if expG1.Attributes["series_code"] != "S-001" {
		t.Fatalf("g1 attributes = %+v", expG1.Attributes)
	}
	if !slices.Equal(expG1.Restrictions, []string{"no_index"}) {
		t.Fatalf("g1 restrictions = %v", expG1.Restrictions)
	}
	if len(expG1.Creators) != 1 || expG1.Creators[0].UserID != "creator-1" {
		t.Fatalf("g1 creators = %+v", expG1.Creators)
	}
	if expG1.PublishedAt == nil || expG1.UpdatedAt == nil {
		t.Fatalf("g1 timestamps missing: published_at=%v updated_at=%v", expG1.PublishedAt, expG1.UpdatedAt)
	}
	if !hasEntitySlug(expG1.Entities, "restricted") {
		t.Fatalf("g1 content entities missing internal tag/restricted: %+v", expG1.Entities)
	}
	assertEntityPosition(t, "ExportCatalogPage g1", expG1.Entities, "season-one", &pos2)
	assertEntityPosition(t, "ExportCatalogPage g1", expG1.Entities, "action", nil)
	assertEntityNames(t, "ExportCatalogPage g1", expG1.Entities, "action", "Action", map[string]string{"en": "Action", "ja": "アクション"})
	assertEntityNames(t, "ExportCatalogPage g1", expG1.Entities, "season-one", "Season One", map[string]string{"en": "Season One", "ja": "シーズン1"})
	assertEntityNames(t, "ExportCatalogPage g1", expG1.Entities, "restricted", "Restricted", map[string]string{"en": "Restricted", "ja": "制限"})
	assertExportCounts(t, "ExportCatalogPage g1", expG1.Counts, 20, 2, 15, 0.7218461934161422)

	expG2 := byID[g2.ID]
	if !hasEntitySlug(expG2.Entities, "yaoi") {
		t.Fatalf("g2 content entities missing tag/yaoi: %+v", expG2.Entities)
	}
	assertEntityNames(t, "ExportCatalogPage g2", expG2.Entities, "yaoi", "Yaoi", map[string]string{"en": "Yaoi", "ja": "やおい"})
	if len(expG2.Versions) != 1 || !hasEntitySlug(expG2.Versions[0].Entities, "restricted") {
		t.Fatalf("g2 version entities missing internal tag/restricted: %+v", expG2.Versions)
	}
	assertEntityPosition(t, "ExportCatalogPage g2 version", expG2.Versions[0].Entities, "season-one", &pos3)
	assertEntityPosition(t, "ExportCatalogPage g2 version", expG2.Versions[0].Entities, "restricted", nil)
	assertEntityNames(t, "ExportCatalogPage g2 version", expG2.Versions[0].Entities, "season-one", "Season One", map[string]string{"en": "Season One", "ja": "シーズン1"})
	assertEntityNames(t, "ExportCatalogPage g2 version", expG2.Versions[0].Entities, "restricted", "Restricted", map[string]string{"en": "Restricted", "ja": "制限"})
	assertExportCounts(t, "ExportCatalogPage g2", expG2.Counts, 5, 0, 3, 0.565508505247919)
	assertExportCounts(t, "ExportCatalogPage g3 (no counts row)", byID[g3.ID].Counts, 0, 0, 0, 0)
	assertExportCounts(t, "ExportCatalogPage v1 (dislikes only)", byID[v1.ID].Counts, 0, 4, 1, 0)

	// Verify GetContent (Contents path) populates EntitySummary.Position on publicly visible items
	// while leaving export-only Counts and EntitySummary.Names nil.
	gotG4, err := admin.GetContent(ctx, g4.ID, GetContentQuery{})
	if err != nil {
		t.Fatalf("GetContent g4: %v", err)
	}
	if gotG4.Counts != nil {
		t.Fatalf("GetContent g4 unexpectedly populated export-only Counts: %+v", gotG4.Counts)
	}
	for _, ent := range gotG4.Entities {
		if ent.Names != nil {
			t.Fatalf("GetContent g4 unexpectedly populated export-only Names on %s: %+v", ent.Slug, ent.Names)
		}
	}
	assertEntityPosition(t, "GetContent g4", gotG4.Entities, "season-one", &pos4)
	assertEntityPosition(t, "GetContent g4", gotG4.Entities, "sfw", nil)
	gotV1, err := admin.GetContent(ctx, v1.ID, GetContentQuery{})
	if err != nil {
		t.Fatalf("GetContent v1: %v", err)
	}
	assertEntityPosition(t, "GetContent v1 version", gotV1.Versions[0].Entities, "season-one", &pos5)
	assertEntityPosition(t, "GetContent v1 version", gotV1.Versions[0].Entities, "action", nil)

	// Verify Kinds filter.
	videos, err := e.ExportCatalogPage(ctx, ExportCatalogQuery{Kinds: []string{"video"}})
	if err != nil {
		t.Fatalf("ExportCatalogPage video: %v", err)
	}
	if len(videos.Items) != 1 || videos.Items[0].ID != v1.ID || videos.HasMore {
		t.Fatalf("video export = %+v, want only %s", videos, v1.ID)
	}
	galleries, err := e.ExportCatalogPage(ctx, ExportCatalogQuery{Kinds: []string{"gallery"}})
	if err != nil {
		t.Fatalf("ExportCatalogPage gallery: %v", err)
	}
	if len(galleries.Items) != 4 || galleries.HasMore {
		t.Fatalf("gallery export count = %d hasMore=%v, want 4/false", len(galleries.Items), galleries.HasMore)
	}

	// Verify ExportCatalogByIDs preserves order, dedupes, skips missing, preserves internal entities & deleted/draft state.
	batch, err := e.ExportCatalogByIDs(ctx, []string{g2.ID, "missing-id", g1.ID, g2.ID, deletedItem.ID, draftItem.ID})
	if err != nil {
		t.Fatalf("ExportCatalogByIDs: %v", err)
	}
	gotBatchIDs := make([]string, len(batch))
	for i, item := range batch {
		gotBatchIDs[i] = item.ID
	}
	wantBatchIDs := []string{g2.ID, g1.ID, deletedItem.ID, draftItem.ID}
	if !slices.Equal(gotBatchIDs, wantBatchIDs) {
		t.Fatalf("ExportCatalogByIDs IDs = %v, want %v", gotBatchIDs, wantBatchIDs)
	}
	if !hasEntitySlug(batch[0].Versions[0].Entities, "restricted") || !hasEntitySlug(batch[1].Entities, "restricted") {
		t.Fatalf("ExportCatalogByIDs lost internal entities")
	}
	assertEntityPosition(t, "ExportCatalogByIDs g2 version", batch[0].Versions[0].Entities, "season-one", &pos3)
	assertEntityPosition(t, "ExportCatalogByIDs g1", batch[1].Entities, "season-one", &pos2)
	assertEntityPosition(t, "ExportCatalogByIDs g1", batch[1].Entities, "action", nil)
	assertEntityNames(t, "ExportCatalogByIDs g2 version", batch[0].Versions[0].Entities, "season-one", "Season One", map[string]string{"en": "Season One", "ja": "シーズン1"})
	assertEntityNames(t, "ExportCatalogByIDs g1", batch[1].Entities, "action", "Action", map[string]string{"en": "Action", "ja": "アクション"})
	assertExportCounts(t, "ExportCatalogByIDs g2", batch[0].Counts, 5, 0, 3, 0.565508505247919)
	assertExportCounts(t, "ExportCatalogByIDs g1", batch[1].Counts, 20, 2, 15, 0.7218461934161422)
	assertExportCounts(t, "ExportCatalogByIDs draft", batch[3].Counts, 0, 0, 0, 0)
	if batch[2].State != catalog.StateDeleted || batch[2].Live {
		t.Fatalf("deleted item in ExportCatalogByIDs: state=%q live=%v", batch[2].State, batch[2].Live)
	}
	if batch[3].State != catalog.StateDraft || batch[3].Live {
		t.Fatalf("draft item in ExportCatalogByIDs: state=%q live=%v", batch[3].State, batch[3].Live)
	}

	// Empty ExportCatalogByIDs returns empty slice.
	empty, err := e.ExportCatalogByIDs(ctx, nil)
	if err != nil || len(empty) != 0 {
		t.Fatalf("ExportCatalogByIDs(nil) = (%v, %v), want ([], nil)", empty, err)
	}
}

func TestListUpdatedContentCountsSincePG(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	e, pool, schema, appID := openExportTestEngine(t, now)
	ctx := t.Context()
	qs := pgx.Identifier{schema}.Sanitize()

	t1 := now.Add(-30 * time.Minute)
	t2 := now.Add(-20 * time.Minute)
	t3 := now.Add(-10 * time.Minute)
	t4 := now.Add(-5 * time.Minute)

	// Two items share the exact same updated_at (t2) to verify (updated_at, content_id) tie-breaking.
	// Also seed a version-level row, a comment row, and a tag entity row: all three must be excluded.
	const (
		idA = "01970000-0000-7000-8000-000000000001"
		idB = "01970000-0000-7000-8000-000000000002"
		idC = "01970000-0000-7000-8000-000000000003"
		idD = "01970000-0000-7000-8000-000000000004"
		idV = "01970000-0000-7000-8000-000000000099"
	)
	if _, err := pool.Exec(ctx, `INSERT INTO `+qs+`.content_interaction_counts
		(tenant_id, content_kind, content_id, content_version_id, likes, dislikes, favorites, updated_at) VALUES
		($1, 'gallery', $2, NULL, 5, 0, 3, $6),
		($1, 'video',   $3, NULL, 20, 2, 15, $7),
		($1, 'gallery', $4, NULL, 10, 1, 4, $7),
		($1, 'video',   $5, NULL, 0, 3, 2, $8),
		($1, 'video',   $3, $9,   999, 0, 999, $8),
		($1, 'comment', $9, NULL, 50, 0, 0, $8),
		($1, 'tag',     $9, NULL, 25, 0, 0, $8)`,
		appID, idA, idB, idC, idD, t1, t2, t3, idV); err != nil {
		t.Fatalf("seed interaction counts: %v", err)
	}

	// Paginate all content count updates with Limit: 2.
	var got []catalog.UpdatedContentCount
	var since time.Time
	var afterID string
	for {
		page, err := e.ListUpdatedContentCountsSince(ctx, UpdatedContentCountsQuery{
			Since:   since,
			AfterID: afterID,
			Limit:   2,
		})
		if err != nil {
			t.Fatalf("ListUpdatedContentCountsSince: %v", err)
		}
		got = append(got, page.Items...)
		if !page.HasMore {
			if !page.NextSince.IsZero() || page.NextAfterID != "" {
				t.Fatalf("final page should have empty next cursor, got (%v, %q)", page.NextSince, page.NextAfterID)
			}
			break
		}
		since, afterID = page.NextSince, page.NextAfterID
	}
	wantIDs := []string{idA, idB, idC, idD}
	gotIDs := make([]string, len(got))
	for i, row := range got {
		gotIDs[i] = row.ContentID
	}
	if !slices.Equal(gotIDs, wantIDs) {
		t.Fatalf("delta IDs = %v, want %v", gotIDs, wantIDs)
	}
	if math.Abs(got[1].Rating-0.7218461934161422) > 1e-12 || got[1].Likes != 20 || got[1].Dislikes != 2 || got[1].Favorites != 15 {
		t.Fatalf("idB counts = %+v", got[1])
	}
	if got[3].Rating != 0 || got[3].Dislikes != 3 || got[3].Favorites != 2 {
		t.Fatalf("idD counts = %+v", got[3])
	}

	// Resume strictly mid-tie at (t2, idB): must return idC (same t2) and idD (t3).
	midTie, err := e.ListUpdatedContentCountsSince(ctx, UpdatedContentCountsQuery{
		Since:   t2,
		AfterID: idB,
		Limit:   10,
	})
	if err != nil {
		t.Fatalf("mid-tie ListUpdatedContentCountsSince: %v", err)
	}
	if len(midTie.Items) != 2 || midTie.Items[0].ContentID != idC || midTie.Items[1].ContentID != idD || midTie.HasMore {
		t.Fatalf("mid-tie page = %+v, want [idC, idD]", midTie)
	}

	// Filter by video kind only.
	videos, err := e.ListUpdatedContentCountsSince(ctx, UpdatedContentCountsQuery{
		Since: t2,
		Kinds: []string{"video"},
	})
	if err != nil {
		t.Fatalf("video ListUpdatedContentCountsSince: %v", err)
	}
	if len(videos.Items) != 2 || videos.Items[0].ContentID != idB || videos.Items[1].ContentID != idD {
		t.Fatalf("video delta = %+v, want [idB, idD]", videos.Items)
	}

	// Updating idA's updated_at to t4 makes it reappear after the saved watermark (t3, idD).
	if _, err := pool.Exec(ctx, `UPDATE `+qs+`.content_interaction_counts SET likes = 100, updated_at = $3
		WHERE tenant_id = $1 AND content_kind = 'gallery' AND content_id = $2 AND content_version_id IS NULL`,
		appID, idA, t4); err != nil {
		t.Fatalf("bump idA counts: %v", err)
	}
	next, err := e.ListUpdatedContentCountsSince(ctx, UpdatedContentCountsQuery{
		Since:   t3,
		AfterID: idD,
	})
	if err != nil {
		t.Fatalf("post-update ListUpdatedContentCountsSince: %v", err)
	}
	if len(next.Items) != 1 || next.Items[0].ContentID != idA || next.Items[0].Likes != 100 {
		t.Fatalf("post-update delta = %+v, want [idA likes=100]", next.Items)
	}
}

func TestViewerVisibilityPG(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	e, pool, schema, appID := openExportTestEngine(t, now)
	ctx := t.Context()
	admin := e.Client()

	createdTags, err := admin.PostEntities(ctx, []entities.EntityInput{
		{Kind: "tag", Slug: "yaoi"},
		{Kind: "tag", Slug: "furry"},
		{Kind: "tag", Slug: "action"},
		{Kind: "tag", Slug: "hard-hidden"},
		{Kind: "tag", Slug: "restricted", Internal: true},
		{Kind: "tag", Slug: "sfw"},
		{Kind: "tag", Slug: "geo-tag"},
	})
	if err != nil {
		t.Fatalf("PostEntities: %v", err)
	}
	tagID := map[string]string{}
	for _, tag := range createdTags {
		tagID[tag.Slug] = string(tag.ID)
	}

	// Seed two content items for location-rule content blocks.
	c1, err := admin.PostContents(ctx, catalog.ContentInput{
		Kind:     "gallery",
		Versions: []catalog.VersionInput{{Languages: []string{"en"}, Text: map[string]catalog.VersionText{"en": {Title: "Geo Item 1"}}}},
	})
	if err != nil {
		t.Fatalf("create c1: %v", err)
	}
	c2, err := admin.PostContents(ctx, catalog.ContentInput{
		Kind:     "gallery",
		Versions: []catalog.VersionInput{{Languages: []string{"en"}, Text: map[string]catalog.VersionText{"en": {Title: "Geo Item 2"}}}},
	})
	if err != nil {
		t.Fatalf("create c2: %v", err)
	}

	// Create GeoIP/network location rules:
	// 1. Whole-site block on geo-site for GB (81.2.69.142 -> GB / GB-ENG).
	if _, err := admin.PostModerationLocationRules(ctx, content.LocationRuleInput{
		Locations: []content.LocationEntry{{Country: "GB"}},
		Target:    "site",
		Domains:   []string{"geo-site"},
		Enabled:   true,
	}); err != nil {
		t.Fatalf("create site rule: %v", err)
	}
	// 2. Entity block on main for GB-ENG (blocking geo-tag and duplicating yaoi to verify dedupe).
	if _, err := admin.PostModerationLocationRules(ctx, content.LocationRuleInput{
		Locations: []content.LocationEntry{{Subdivision: "GB-ENG"}},
		Target:    "entities",
		EntityIDs: []string{tagID["geo-tag"], tagID["yaoi"]},
		Domains:   []string{"main"},
		Enabled:   true,
	}); err != nil {
		t.Fatalf("create entity rule: %v", err)
	}
	// 3. Content block on main for GB + overlapping CIDR 203.0.113.0/24.
	if _, err := admin.PostModerationLocationRules(ctx, content.LocationRuleInput{
		Locations:  []content.LocationEntry{{Country: "GB"}, {Network: "203.0.113.0/24"}},
		Target:     "content",
		ContentIDs: []string{c2.ID, c1.ID},
		Domains:    []string{"main"},
		Enabled:    true,
	}); err != nil {
		t.Fatalf("create content rule: %v", err)
	}
	if _, err := admin.PostModerationLocationRules(ctx, content.LocationRuleInput{
		Locations:  []content.LocationEntry{{Network: "203.0.113.45/32"}},
		Target:     "content",
		ContentIDs: []string{c1.ID},
		Domains:    []string{"main"},
		Enabled:    true,
	}); err != nil {
		t.Fatalf("create overlapping content rule: %v", err)
	}

	// 1. Required domain.
	vis, err := e.ViewerVisibility(ctx, ViewerVisibilityInput{Host: "required.invalid"})
	if err != nil {
		t.Fatalf("ViewerVisibility required: %v", err)
	}
	if vis.SiteBlocked || vis.Domain != "required" || !slices.Equal(vis.RequiredEntityIDs, []string{tagID["sfw"]}) || len(vis.ExcludedEntityIDs) != 0 || len(vis.ExcludedContentIDs) != 0 {
		t.Fatalf("required domain visibility = %+v", vis)
	}

	// 2. Main domain anonymous defaults.
	wantDefaultExcluded := sortedUniqueStrings([]string{tagID["yaoi"], tagID["furry"], tagID["hard-hidden"], tagID["restricted"]})
	vis, err = e.ViewerVisibility(ctx, ViewerVisibilityInput{Host: "MAIN.INVALID:443."})
	if err != nil {
		t.Fatalf("ViewerVisibility main defaults: %v", err)
	}
	if vis.SiteBlocked || vis.Domain != "main" || len(vis.RequiredEntityIDs) != 0 || !slices.Equal(vis.ExcludedEntityIDs, wantDefaultExcluded) || len(vis.ExcludedContentIDs) != 0 {
		t.Fatalf("main defaults = %+v, want excluded=%v", vis, wantDefaultExcluded)
	}

	// 3. Anonymous reader preferences header: show yaoi, hide action, try to show hard-hidden & restricted (ignored).
	headerBytes, err := json.Marshal(map[string]any{
		"filters": []map[string]any{
			{"entity_id": tagID["yaoi"], "visible": true},
			{"entity_id": tagID["action"], "visible": false},
			{"entity_id": tagID["hard-hidden"], "visible": true},
			{"entity_id": tagID["restricted"], "visible": true},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	wantGuestExcluded := sortedUniqueStrings([]string{tagID["furry"], tagID["action"], tagID["hard-hidden"], tagID["restricted"]})
	vis, err = e.ViewerVisibility(ctx, ViewerVisibilityInput{
		Host:              "main.invalid",
		PreferencesHeader: string(headerBytes),
	})
	if err != nil {
		t.Fatalf("ViewerVisibility guest header: %v", err)
	}
	if !slices.Equal(vis.ExcludedEntityIDs, wantGuestExcluded) {
		t.Fatalf("guest header excluded = %v, want %v", vis.ExcludedEntityIDs, wantGuestExcluded)
	}

	// 4. Malformed guest header fails closed.
	if _, err := e.ViewerVisibility(ctx, ViewerVisibilityInput{
		Host:              "main.invalid",
		PreferencesHeader: "{not-json",
	}); err == nil {
		t.Fatal("malformed PreferencesHeader should return error")
	}

	// 5. Signed-in user DB preferences win; PreferencesHeader is ignored for signed-in users.
	userOverrides, err := json.Marshal(map[string]string{
		"entity:" + tagID["furry"]:       "show",
		"entity:" + tagID["action"]:      "hide",
		"entity:" + tagID["hard-hidden"]: "show",
		"entity:" + tagID["restricted"]:  "show",
	})
	if err != nil {
		t.Fatal(err)
	}
	qs := pgx.Identifier{schema}.Sanitize()
	if _, err := pool.Exec(ctx, `INSERT INTO `+qs+`.content_filter_prefs (tenant_id, user_id, overrides, updated_at) VALUES ($1, $2, $3, now())`,
		appID, "user-42", userOverrides); err != nil {
		t.Fatalf("seed content_filter_prefs: %v", err)
	}
	wantUserExcluded := sortedUniqueStrings([]string{tagID["yaoi"], tagID["action"], tagID["hard-hidden"], tagID["restricted"]})
	vis, err = e.ViewerVisibility(ctx, ViewerVisibilityInput{
		Host:              "main.invalid",
		UserID:            "user-42",
		PreferencesHeader: string(headerBytes), // must be ignored for signed-in users
	})
	if err != nil {
		t.Fatalf("ViewerVisibility signed-in user: %v", err)
	}
	if !slices.Equal(vis.ExcludedEntityIDs, wantUserExcluded) {
		t.Fatalf("signed-in excluded = %v, want %v", vis.ExcludedEntityIDs, wantUserExcluded)
	}

	// 6. GeoIP whole-site block (81.2.69.142 -> GB).
	vis, err = e.ViewerVisibility(ctx, ViewerVisibilityInput{
		IP:   "81.2.69.142",
		Host: "geo-site.invalid",
	})
	if err != nil {
		t.Fatalf("ViewerVisibility site block: %v", err)
	}
	if !vis.SiteBlocked || vis.Domain != "geo-site" || vis.Country != "GB" || len(vis.ExcludedEntityIDs) != 0 || len(vis.ExcludedContentIDs) != 0 {
		t.Fatalf("site blocked visibility = %+v", vis)
	}

	// 7. GeoIP entity + content block (81.2.69.142 -> GB / GB-ENG on main).
	wantGeoExcludedEntities := sortedUniqueStrings([]string{tagID["yaoi"], tagID["furry"], tagID["hard-hidden"], tagID["restricted"], tagID["geo-tag"]})
	wantGeoExcludedContent := sortedUniqueStrings([]string{c1.ID, c2.ID})
	vis, err = e.ViewerVisibility(ctx, ViewerVisibilityInput{
		IP:   "81.2.69.142",
		Host: "main.invalid",
	})
	if err != nil {
		t.Fatalf("ViewerVisibility geo blocks: %v", err)
	}
	if vis.SiteBlocked || vis.Country != "GB" || !slices.Equal(vis.ExcludedEntityIDs, wantGeoExcludedEntities) || !slices.Equal(vis.ExcludedContentIDs, wantGeoExcludedContent) {
		t.Fatalf("geo blocks visibility = %+v, want entities=%v content=%v", vis, wantGeoExcludedEntities, wantGeoExcludedContent)
	}

	// 8. Overlapping network content rules are deduped and sorted.
	vis, err = e.ViewerVisibility(ctx, ViewerVisibilityInput{
		IP:   "203.0.113.45:54321",
		Host: "main.invalid",
	})
	if err != nil {
		t.Fatalf("ViewerVisibility CIDR blocks: %v", err)
	}
	if vis.SiteBlocked || !slices.Equal(vis.ExcludedContentIDs, wantGeoExcludedContent) {
		t.Fatalf("CIDR blocks visibility = %+v, want content=%v", vis, wantGeoExcludedContent)
	}

	// 9. Missing hard-hidden entity on domain fails closed.
	if _, err := e.ViewerVisibility(ctx, ViewerVisibilityInput{Host: "missing.invalid"}); err == nil {
		t.Fatal("missing hard-hidden entity on domain should fail closed with error")
	}
}

func hasEntitySlug(list []catalog.EntitySummary, slug string) bool {
	for _, e := range list {
		if e.Slug == slug {
			return true
		}
	}
	return false
}

func assertEntityPosition(t *testing.T, label string, list []catalog.EntitySummary, slug string, want *int) {
	t.Helper()
	for _, e := range list {
		if e.Slug != slug {
			continue
		}
		if want == nil {
			if e.Position != nil {
				t.Fatalf("%s entity %q position = %d, want nil", label, slug, *e.Position)
			}
			return
		}
		if e.Position == nil || *e.Position != *want {
			t.Fatalf("%s entity %q position = %v, want %d", label, slug, e.Position, *want)
		}
		return
	}
	t.Fatalf("%s entity %q not found in %+v", label, slug, list)
}

func assertEntityNames(t *testing.T, label string, list []catalog.EntitySummary, slug, wantName string, wantNames map[string]string) {
	t.Helper()
	for _, e := range list {
		if e.Slug != slug {
			continue
		}
		if e.Name != wantName {
			t.Fatalf("%s entity %q Name = %q, want %q", label, slug, e.Name, wantName)
		}
		if !maps.Equal(e.Names, wantNames) {
			t.Fatalf("%s entity %q Names = %+v, want %+v", label, slug, e.Names, wantNames)
		}
		return
	}
	t.Fatalf("%s entity %q not found in %+v", label, slug, list)
}

func assertExportCounts(t *testing.T, label string, got *catalog.ContentCounts, likes, dislikes, favorites int, wantRating float64) {
	t.Helper()
	if got == nil {
		t.Fatalf("%s Counts = nil, want non-nil", label)
	}
	if got.Likes != likes || got.Dislikes != dislikes || got.Favorites != favorites {
		t.Fatalf("%s Counts = %+v, want likes=%d dislikes=%d favorites=%d", label, *got, likes, dislikes, favorites)
	}
	if math.Abs(got.Rating-wantRating) > 1e-12 {
		t.Fatalf("%s Counts.Rating = %.16f, want %.16f", label, got.Rating, wantRating)
	}
}
