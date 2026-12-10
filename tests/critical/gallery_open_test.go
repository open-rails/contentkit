package critical_test

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	ck "github.com/open-rails/contentkit"
	"github.com/open-rails/contentkit/catalog"
	"github.com/open-rails/contentkit/discovery"
	"github.com/open-rails/contentkit/entities"
	"github.com/open-rails/contentkit/kinds"
	"github.com/open-rails/contentkit/media"
	"github.com/open-rails/contentkit/media/versions"
)

// TestGalleryOpensInOneRead follows a gallery page as a host opens it: the
// reader plan, keyed by the content's code or id, picks the version the
// detail shows and signs its first page window itself, and the detail
// answers ?v= in one read.
func TestGalleryOpensInOneRead(t *testing.T) {
	w := newWorld(t)
	a := w.apps[0]
	attachMedia(t, w, a, func(c *ck.Config) {
		k := &c.Media.Kinds[0]
		k.Uploads[0].Max = 8
		k.Publish = &media.Publish{Pages: "pages/{name}", Renditions: []string{"reader"}}
	})
	admin, anonymous := a.engine.Client(), a.client("")
	pages := func(ref versionRef, n int, seed uint8) {
		t.Helper()
		var files []ck.MediaFile
		for i := range n {
			files = append(files, ck.MediaFile{Path: fmt.Sprintf("pages/%02d.png", i+1), Type: "image/png", Body: bytes.NewReader(chapterImage(t, seed+uint8(i*13)))})
		}
		_, err := admin.IngestMedia(t.Context(), http.DefaultClient, ref.Media(), uuid.NewString(), files)
		must(t, err)
		awaitMediaReady(t, admin, ref.Media())
	}
	english := galleryRef(t, admin, "Gallery in English")
	pages(english, 3, 40)
	_, err := admin.PostContentPublish(t.Context(), english.ID, catalog.PublishInput{})
	must(t, err)
	awaitEditionPublication(t, a, admin, english.ID, english.Version)
	german, err := admin.PostContentVersions(t.Context(), english.ID, catalog.VersionInput{Languages: []string{"de"}, Text: map[string]catalog.VersionText{"de": {Title: "Galerie auf Deutsch"}}})
	must(t, err)
	deRef := versionRef{Kind: english.Kind, ID: english.ID, Version: german.ID}
	pages(deRef, 2, 90)
	_, err = admin.PatchVersion(t.Context(), german.ID, catalog.VersionInput{State: "published"})
	must(t, err)
	awaitEditionPublication(t, a, admin, english.ID, german.ID)
	draft, err := admin.PostContentVersions(t.Context(), english.ID, catalog.VersionInput{Languages: []string{"en"}, Text: map[string]catalog.VersionText{"en": {Title: "Unpublished edition"}}})
	must(t, err)
	content, err := anonymous.GetContent(t.Context(), english.ID, ck.GetContentQuery{})
	must(t, err)

	plan := func(client *ck.Client, id string, q ck.GetContentReaderQuery) versions.ReaderPlan {
		t.Helper()
		reply, err := client.GetContentReader(t.Context(), id, q)
		must(t, err)
		if reply.Status != http.StatusOK {
			t.Fatalf("reader plan of %s %+v: HTTP %d: %s", id, q, reply.Status, reply.Body)
		}
		var out versions.ReaderPlan
		must(t, reply.Decode(&out))
		return out
	}

	t.Run("CK-J09-S69_the_reader_plan_by_code_picks_the_detail_version_and_signs_its_first_pages", func(t *testing.T) {
		byCode := plan(anonymous, content.Code, ck.GetContentReaderQuery{})
		byID := plan(anonymous, english.ID, ck.GetContentReaderQuery{})
		if byCode.Content != english.ID || byCode.Version != english.Version || byID.Version != english.Version {
			t.Fatalf("default plan opened %s/%s by code and %s by id, want the detail's %s", byCode.Content, byCode.Version, byID.Version, content.SelectedVersionID)
		}
		var want []string
		for _, segment := range byCode.Segments {
			for _, page := range segment.Pages {
				want = append(want, page.Files["reader"])
			}
		}
		read := byCode.Read
		if read == nil || len(want) != 3 {
			t.Fatalf("plan carries no first window: pages %v, read %+v", want, read)
		}
		got := []string{}
		for _, f := range read.Files {
			got = append(got, f.Path)
			if f.URL == "" {
				t.Fatalf("first window file %s is not signed", f.Path)
			}
			response, err := http.Get(f.URL)
			must(t, err)
			body, _ := io.ReadAll(response.Body)
			response.Body.Close()
			if response.StatusCode != http.StatusOK || len(body) == 0 {
				t.Fatalf("first window URL of %s: HTTP %d", f.Path, response.StatusCode)
			}
		}
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) || read.Expires == 0 || read.Access != media.AccessFull {
			t.Fatalf("first window signed %v (access %s, expires %d), want every page's rendition %v", got, read.Access, read.Expires, want)
		}
		for _, q := range []ck.GetContentReaderQuery{{V: german.Code}, {V: german.ID}, {Language: "de"}} {
			if p := plan(anonymous, content.Code, q); p.Version != german.ID || p.Read == nil || len(p.Read.Files) != 2 {
				t.Fatalf("plan %+v opened %s with %+v, want the German edition's two signed pages", q, p.Version, p.Read)
			}
		}
		for _, q := range []ck.GetContentReaderQuery{{V: "ZZZZ"}, {V: draft.ID}} {
			if p := plan(anonymous, english.ID, q); p.Version != english.Version {
				t.Fatalf("plan %+v opened %s for a reader, want the default %s", q, p.Version, english.Version)
			}
		}
		reply, err := admin.GetContentReader(t.Context(), english.ID, ck.GetContentReaderQuery{V: draft.ID})
		must(t, err)
		if reply.Status != http.StatusAccepted {
			t.Fatalf("an editor's plan of the unpublished edition: HTTP %d, want 202 pending: %s", reply.Status, reply.Body)
		}
		_, err = anonymous.GetContentReader(t.Context(), "ZZZZZZ", ck.GetContentReaderQuery{})
		requireError(t, err, 404, "not_found")
		_, err = anonymous.GetContentReader(t.Context(), uuid.Must(uuid.NewV7()).String(), ck.GetContentReaderQuery{})
		requireError(t, err, 404, "not_found")
		old, err := http.Get(a.server.URL + "/content/v1/contents/" + english.ID + "/versions/" + english.Version + "/reader")
		must(t, err)
		old.Body.Close()
		// A version is addressed by its own id: no route nests it under its parent.
		if old.StatusCode != http.StatusNotFound {
			t.Fatalf("the reader route under its parent answers %d, want 404", old.StatusCode)
		}
	})

	t.Run("CK-J07-S64_a_detail_read_with_v_returns_that_edition_beside_every_version", func(t *testing.T) {
		for _, v := range []string{german.Code, german.ID} {
			got, err := anonymous.GetContent(t.Context(), english.ID, ck.GetContentQuery{V: v})
			must(t, err)
			ids := []string{}
			for _, ver := range got.Versions {
				ids = append(ids, ver.ID)
			}
			if got.SelectedVersionID != german.ID || got.Title != "Galerie auf Deutsch" || !slices.Contains(ids, english.Version) || !slices.Contains(ids, german.ID) {
				t.Fatalf("?v=%s selected %s (%q) among %v, want the German edition beside both live versions", v, got.SelectedVersionID, got.Title, ids)
			}
			p := plan(anonymous, content.Code, ck.GetContentReaderQuery{V: v})
			if p.Version != got.SelectedVersionID {
				t.Fatalf("plan and detail disagree on ?v=%s: %s and %s", v, p.Version, got.SelectedVersionID)
			}
		}
		for _, v := range []string{"ZZZZ", draft.ID} {
			got, err := anonymous.GetContent(t.Context(), english.ID, ck.GetContentQuery{V: v})
			must(t, err)
			if got.SelectedVersionID != english.Version || got.Title != "Gallery in English" {
				t.Fatalf("a reader's ?v=%s selected %s, want the default %s", v, got.SelectedVersionID, english.Version)
			}
		}
		edited, err := admin.GetContent(t.Context(), english.ID, ck.GetContentQuery{V: draft.Code})
		must(t, err)
		if edited.SelectedVersionID != draft.ID || edited.Title != "Unpublished edition" {
			t.Fatalf("an editor's ?v= of the draft selected %s (%q)", edited.SelectedVersionID, edited.Title)
		}
	})
}

// TestVideoCardsCarrySeriesCovers lists videos without covers of their own:
// each card carries its series' cover, so the list needs no read per series.
func TestVideoCardsCarrySeriesCovers(t *testing.T) {
	w := newWorld(t, func(c *ck.Config) {
		c.Content.EntityKinds["series"] = kinds.EntityKind{Route: "series"}
		c.Content.EntityKinds["season"] = kinds.EntityKind{Route: "seasons", Parent: "series", Ordered: true}
		k := c.Content.Kinds["gallery"]
		k.Presentation, k.PathEntity, k.Entities = "player", "series", []string{"series", "season"}
		k.Locked = &kinds.Locked{}
		c.Content.Kinds["gallery"] = k
	})
	a := w.apps[0]
	m := attachMedia(t, w, a)
	admin, anonymous := a.engine.Client(), a.client("")
	made, err := admin.PostEntities(t.Context(), []entities.EntityInput{{Kind: "series", Slug: "saga", Names: []entities.Name{{Language: "en", Kind: "name", Name: "Saga"}}}})
	must(t, err)
	series := made[0]
	made, err = admin.PostEntities(t.Context(), []entities.EntityInput{{Kind: "season", Slug: "saga-one", ParentID: series.ID, Names: []entities.Name{{Language: "en", Kind: "name", Name: "Saga One"}}}})
	must(t, err)
	season := made[0]
	video := func(title string, cover bool, in ...entities.EntityID) versionRef {
		t.Helper()
		ref := galleryRef(t, admin, title)
		if cover {
			_, err := admin.IngestMedia(t.Context(), http.DefaultClient, ref.Media(), uuid.NewString(), []ck.MediaFile{{Path: "cover", Type: "image/png", Body: bytes.NewReader(imageBytes(t))}})
			must(t, err)
			awaitMediaReady(t, admin, ref.Media())
		}
		links := []entities.Membership{}
		for _, id := range in {
			links = append(links, entities.Membership{EntityID: id})
		}
		_, err := admin.PutContentEntitiesShared(t.Context(), ref.ID, entities.ContentEntities{Memberships: links}, ck.PutContentEntitiesSharedQuery{})
		must(t, err)
		_, err = admin.PostContentPublish(t.Context(), ref.ID, catalog.PublishInput{})
		must(t, err)
		awaitEditionPublication(t, a, admin, ref.ID, ref.Version)
		return ref
	}
	pilot := video("Pilot", true, series.ID)
	episode := video("Episode two", false, season.ID)
	alone := video("Standalone", false)

	t.Run("CK-J07-S65_a_video_card_without_a_cover_carries_its_series_cover", func(t *testing.T) {
		var cards map[string]discovery.Card
		waitForWithin(t, 45*time.Second, func() bool {
			page, err := anonymous.GetContents(t.Context(), ck.GetContentsQuery{Kind: "gallery", CardEntities: []string{"season"}})
			must(t, err)
			cards = map[string]discovery.Card{}
			for _, c := range page.Contents {
				cards[c.ID] = c
			}
			return len(cards[pilot.ID].Cover) > 0 && len(cards[episode.ID].FallbackCover) > 0
		})
		if len(cards[pilot.ID].FallbackCover) != 0 || len(cards[alone.ID].FallbackCover) != 0 {
			t.Fatalf("a card with its own cover, or without a series, carries a fallback: %+v %+v", cards[pilot.ID], cards[alone.ID])
		}
		detail, err := anonymous.GetEntity(t.Context(), string(series.ID), ck.GetEntityQuery{Language: "en"})
		must(t, err)
		var want, got []string
		if detail.Cover != nil {
			for _, r := range detail.Cover.Renditions {
				want = append(want, r.URL)
			}
		}
		for _, r := range cards[episode.ID].FallbackCover {
			got = append(got, r.URL)
		}
		if len(want) == 0 || !slices.Equal(want, got) {
			t.Fatalf("the season's video carries %+v, want its series' cover %+v", cards[episode.ID].FallbackCover, detail.Cover)
		}
		for _, r := range cards[episode.ID].FallbackCover {
			response, err := http.Get(r.URL)
			must(t, err)
			response.Body.Close()
			if response.StatusCode != http.StatusOK {
				t.Fatalf("fallback cover %s: HTTP %d", r.URL, response.StatusCode)
			}
		}
	})

	t.Run("CK-J16-S18_manual_content_cover_requires_a_live_public_item", func(t *testing.T) {
		ctx := t.Context()
		check := func(state, id string, wantRenditions bool) {
			t.Helper()
			_, err := admin.PatchEntity(ctx, string(series.ID), entities.EntityUpdate{Cover: &entities.Cover{ContentID: id}})
			must(t, err)
			detail, err := anonymous.GetEntity(ctx, string(series.ID), ck.GetEntityQuery{})
			must(t, err)
			if detail.Cover == nil || detail.Cover.ContentID != id || (len(detail.Cover.Renditions) > 0) != wantRenditions {
				t.Errorf("manual cover of %s item = %+v; want renditions: %t", state, detail.Cover, wantRenditions)
			}
		}
		check("live public", pilot.ID, true)

		draft := galleryRef(t, admin, "Draft with a cover")
		_, err := admin.IngestMedia(ctx, http.DefaultClient, draft.Media(), uuid.NewString(), []ck.MediaFile{{Path: "cover", Type: "image/png", Body: bytes.NewReader(imageBytes(t))}})
		must(t, err)
		awaitMediaReady(t, admin, draft.Media())
		check("draft", draft.ID, false)

		// Leave stale media in the cache so the catalog deletion must suppress the cover.
		table := pgx.Identifier{w.schema, "content_media_items"}.Sanitize()
		const item = ` WHERE tenant_id=$1 AND content_kind=$2 AND content_id=$3`
		partition := m.workerConfig.Kinds.Scope.Partition()
		var images []byte
		must(t, w.pool.QueryRow(ctx, `SELECT images FROM `+table+item, partition, pilot.Kind, pilot.Version).Scan(&images))
		must(t, admin.DeleteVersion(ctx, pilot.Version))
		result, err := w.pool.Exec(ctx, `UPDATE `+table+` SET deleted=false, images=$4`+item, partition, pilot.Kind, pilot.Version, images)
		must(t, err)
		if result.RowsAffected() != 1 {
			t.Fatal("deleted item's media cache row is missing")
		}
		check("deleted", pilot.ID, false)
	})
}
