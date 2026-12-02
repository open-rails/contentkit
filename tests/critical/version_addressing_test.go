package critical_test

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	ck "github.com/open-rails/contentkit"
	"github.com/open-rails/contentkit/access"
	"github.com/open-rails/contentkit/catalog"
	"github.com/open-rails/contentkit/content"
	"github.com/open-rails/contentkit/contentref"
	"github.com/open-rails/contentkit/importer"
	"github.com/open-rails/contentkit/media"
	"github.com/open-rails/contentkit/media/versions"
	"github.com/open-rails/openrails/billing"
)

// A version stands alone: entitlement keys, routes, media and interactions
// name it by its own id, and its parent, which links it to its siblings, is
// read from the catalog and never supplied to find it.
func TestVersionAddressedByItsOwnID(t *testing.T) {
	w := newWorld(t)
	a := w.apps[0]
	b := attachBilling(t, w, a)
	storage := attachMedia(t, w, a, func(c *ck.Config) {
		c.Media.Kinds[0].Publish = &media.Publish{Pages: "pages/{name}", Renditions: []string{"reader"}}
	})
	admin, anonymous := a.engine.Client(), a.client("")
	app := a.cfg.Scope.AppID.String()
	// A free work with a paid English edition and a free German one.
	item, err := admin.PostContents(t.Context(), catalog.ContentInput{Kind: "gallery", Versions: []catalog.VersionInput{
		{Languages: []string{"en"}, Access: &access.Rule{Level: access.PPV}, Text: map[string]catalog.VersionText{"en": {Title: "Addressed edition"}}},
		{Languages: []string{"de"}, Text: map[string]catalog.VersionText{"de": {Title: "Adressierte Ausgabe"}}},
	}})
	must(t, err)
	en, de := item.Versions[0], item.Versions[1]
	for _, v := range []catalog.Version{en, de} {
		ref := media.RefBody{Kind: "gallery", ID: v.ID}
		_, err = admin.IngestMedia(t.Context(), http.DefaultClient, ref, uuid.NewString(), []ck.MediaFile{{Path: "pages/01.png", Type: "image/png", Body: bytes.NewReader(imageBytes(t))}})
		must(t, err)
		awaitMediaReady(t, admin, ref)
	}
	_, err = admin.PostContentPublish(t.Context(), item.ID, catalog.PublishInput{})
	must(t, err)
	for _, v := range []catalog.Version{en, de} {
		awaitEditionPublication(t, a, admin, item.ID, v.ID)
	}
	reader := func(t *testing.T, entitlement string) *ck.Client {
		t.Helper()
		person, credential := w.person(t, 0)
		customer, err := billing.ParseCustomerID(person.ID)
		must(t, err)
		_, err = b.merchant.UpdateCustomer(t.Context(), customer, billing.UpdateCustomerParams{})
		must(t, err)
		product, err := b.merchant.CreateProduct(t.Context(), billing.CreateProductParams{Key: "edition-" + uuid.NewString(), DisplayName: "Edition", Entitlements: []string{entitlement}})
		must(t, err)
		_, err = b.merchant.CreateProductAccess(t.Context(), uuid.NewString(), []billing.CreateProductAccessParams{{CustomerID: customer, ProductID: product.ID}})
		must(t, err)
		return a.client(credential)
	}

	t.Run("CK-J43-S01_a_key_names_one_version_by_its_id_alone", func(t *testing.T) {
		key, err := access.VersionKey(app, en.ID)
		must(t, err)
		if key.String() != app+":content:"+en.ID {
			t.Fatalf("version key %q, want %q", key, app+":content:"+en.ID)
		}
		if _, err := access.ParseKey(app + ":content:" + item.ID + "/" + en.ID); !errors.Is(err, access.ErrNotContentKey) {
			t.Fatalf("the retired two-part key parsed: %v", err)
		}
		locked, err := anonymous.GetVersion(t.Context(), en.ID, ck.GetVersionQuery{})
		must(t, err)
		if locked.Decision.Allowed || !slices.Equal(locked.Decision.Sell, []string{key.String()}) {
			t.Fatalf("the paywall sells %v, want the version's own key %q", locked.Decision.Sell, key)
		}
		for _, tc := range []struct {
			name, key string
			opens     bool
		}{
			{"version", key.String(), true},
			{"parent", access.ContentPrefix(app) + item.ID, false},
			{"two_part", access.ContentPrefix(app) + item.ID + "/" + en.ID, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				client := reader(t, tc.key)
				got, err := client.GetVersion(t.Context(), en.ID, ck.GetVersionQuery{})
				must(t, err)
				if got.Decision.Allowed != tc.opens {
					t.Fatalf("%s key %q: decision %+v, want allowed=%v", tc.name, tc.key, got.Decision, tc.opens)
				}
				library, err := client.GetMeLibrary(t.Context(), ck.GetMeLibraryQuery{})
				must(t, err)
				var owned []string
				for _, it := range library.Items {
					if it.ContentID != item.ID {
						t.Fatalf("library groups a version under %s, want its parent %s", it.ContentID, item.ID)
					}
					owned = append(owned, it.VersionIDs...)
				}
				if want := []string{en.ID}; tc.opens != slices.Equal(owned, want) || !tc.opens && len(owned) != 0 {
					t.Fatalf("%s key: library holds %v", tc.name, owned)
				}
			})
		}
	})

	t.Run("CK-J43-S02_version_routes_name_the_version_alone", func(t *testing.T) {
		label := "Second printing"
		edited, err := admin.PatchVersion(t.Context(), de.ID, catalog.VersionInput{Label: &label})
		must(t, err)
		if edited.ID != de.ID || edited.Label != label {
			t.Fatalf("PATCH /v1/versions/{id} edited %+v", edited)
		}
		got, err := anonymous.GetVersion(t.Context(), de.ID, ck.GetVersionQuery{})
		must(t, err)
		if got.ID != item.ID || got.SelectedVersionID != de.ID || len(got.Versions) != 1 || got.Versions[0].Label != label {
			t.Fatalf("GET /v1/versions/{id}: content %s selected %s versions %+v", got.ID, got.SelectedVersionID, got.Versions)
		}
		// No route nests a version under its parent any more.
		for _, probe := range []struct{ method, path string }{
			{http.MethodGet, "/contents/" + item.ID + "/versions/" + de.ID},
			{http.MethodPatch, "/contents/" + item.ID + "/versions/" + de.ID},
			{http.MethodDelete, "/contents/" + item.ID + "/versions/" + de.ID},
			{http.MethodGet, "/contents/" + item.ID + "/versions/" + de.ID + "/download"},
			{http.MethodGet, "/media/gallery/" + item.ID + "/versions/" + de.ID},
		} {
			request, err := http.NewRequestWithContext(t.Context(), probe.method, a.server.URL+"/content/v1"+probe.path, nil)
			must(t, err)
			response, err := http.DefaultClient.Do(request)
			must(t, err)
			response.Body.Close()
			if response.StatusCode != http.StatusNotFound {
				t.Fatalf("%s %s answers %d, want 404", probe.method, probe.path, response.StatusCode)
			}
		}
		// A version deleted and restored by its id.
		must(t, admin.DeleteVersion(t.Context(), de.ID))
		_, err = anonymous.GetVersion(t.Context(), de.ID, ck.GetVersionQuery{})
		requireError(t, err, 404, "not_found")
		_, err = admin.PatchVersion(t.Context(), de.ID, catalog.VersionInput{State: catalog.StatePublished})
		must(t, err)
		awaitEditionPublication(t, a, admin, item.ID, de.ID)
	})

	t.Run("CK-J43-S03_media_names_a_version_item_by_its_id", func(t *testing.T) {
		read, err := admin.GetMedia(t.Context(), "gallery", de.ID, ck.GetMediaQuery{Editor: true})
		must(t, err)
		if !slices.ContainsFunc(read.Files, func(f media.FileInfo) bool { return f.Path == "pages/01.png" }) {
			t.Fatalf("GET /v1/media/gallery/{version id} misses the version's page: %+v", read.Files)
		}
		// The parent has no media item: its id names no folder.
		_, err = admin.PostMediaUploadCommit(t.Context(), media.CommitBody{Ref: media.RefBody{Kind: "gallery", ID: item.ID}, OperationID: uuid.NewString(),
			Ops: []media.Op{{Op: media.OpRemove, Path: "pages/01.png"}}})
		if err == nil {
			t.Fatal("a commit to the parent's id was accepted")
		}
		// A copy source is a version alone; a draft sibling takes the copy.
		draft, err := admin.PostContentVersions(t.Context(), item.ID, catalog.VersionInput{Languages: []string{"de"}})
		must(t, err)
		_, err = admin.PostMediaUploadCommit(t.Context(), media.CommitBody{Ref: media.RefBody{Kind: "gallery", ID: draft.ID}, OperationID: uuid.NewString(),
			Ops: []media.Op{{Op: media.OpCopy, From: &media.CopyFrom{ID: en.ID, Path: "pages/01.png"}, To: "pages/01.png"}}})
		must(t, err)
		awaitMediaReady(t, admin, media.RefBody{Kind: "gallery", ID: draft.ID})
		// The folder names its item; the manifest names no parent.
		key := galleryManifestKey(t, a, media.RefBody{Kind: "gallery", ID: draft.ID})
		body, _, err := storage.store.Get(t.Context(), key, media.GetOptions{})
		must(t, err)
		raw, err := io.ReadAll(body)
		body.Close()
		must(t, err)
		if z, err := gzip.NewReader(bytes.NewReader(raw)); err == nil {
			raw, err = io.ReadAll(z)
			must(t, err)
		}
		var manifest map[string]json.RawMessage
		must(t, json.Unmarshal(raw, &manifest))
		if _, ok := manifest["item"]; ok || bytes.Contains(raw, []byte(item.ID)) {
			t.Fatalf("manifest %s names an item or the version's parent: %s", key, raw)
		}
	})

	t.Run("CK-J43-S04_a_versions_interactions_name_it_alone", func(t *testing.T) {
		_, credential := w.person(t, 0)
		person := a.client(credential)
		comment, err := person.PostVersionComments(t.Context(), de.ID, content.CommentInput{Body: "On the German edition"})
		must(t, err)
		_, err = person.PostVersionLike(t.Context(), de.ID)
		must(t, err)
		_, err = person.PostVersionFavorite(t.Context(), de.ID)
		must(t, err)
		onVersion, err := anonymous.GetVersionComments(t.Context(), de.ID, ck.GetVersionCommentsQuery{})
		must(t, err)
		if !slices.ContainsFunc(onVersion, func(c content.Comment) bool { return c.ID == comment.ID }) {
			t.Fatal("the version's thread misses its comment")
		}
		onWork, err := anonymous.GetContentComments(t.Context(), item.ID, ck.GetContentCommentsQuery{})
		must(t, err)
		if slices.ContainsFunc(onWork, func(c content.Comment) bool { return c.ID == comment.ID }) {
			t.Fatal("a version's comment joined the work's thread")
		}
		version, err := person.GetVersionReaction(t.Context(), de.ID)
		must(t, err)
		work, err := person.GetContentReaction(t.Context(), item.ID)
		must(t, err)
		if version.Mine != 1 || version.Likes == nil || *version.Likes != 1 || work.Mine != 0 {
			t.Fatalf("reactions: version %+v, work %+v", version, work)
		}
		favorite, err := person.GetVersionFavorite(t.Context(), de.ID)
		must(t, err)
		if !favorite.Favorited {
			t.Fatal("the version's favorite was not kept")
		}
		standing, err := person.GetVersionCanComment(t.Context(), de.ID, ck.GetVersionCanCommentQuery{})
		must(t, err)
		if !standing.CanComment || standing.Count == nil || *standing.Count != 1 {
			t.Fatalf("the version's comment standing %+v, want open with its one comment", standing)
		}
		disliked, err := person.PostVersionDislike(t.Context(), de.ID)
		must(t, err)
		if disliked.Mine != -1 {
			t.Fatalf("dislike by version id: %+v", disliked)
		}
		cleared, err := person.DeleteVersionReaction(t.Context(), de.ID)
		must(t, err)
		if cleared.Mine != 0 {
			t.Fatalf("clearing the version's reaction: %+v", cleared)
		}
		unfavorited, err := person.DeleteVersionFavorite(t.Context(), de.ID)
		must(t, err)
		if unfavorited.Favorited {
			t.Fatal("the version's favorite survived its removal")
		}
		// A client from before versions had routes of their own is refused,
		// never filed on the work.
		for _, probe := range []struct{ method, path string }{
			{http.MethodPost, "/contents/" + item.ID + "/like?version=" + de.ID},
			{http.MethodPost, "/contents/" + item.ID + "/favorite?version=" + de.ID},
			{http.MethodGet, "/contents/" + item.ID + "/comments?version=" + de.ID},
		} {
			request, err := http.NewRequestWithContext(t.Context(), probe.method, a.server.URL+"/content/v1"+probe.path, nil)
			must(t, err)
			presentToken(t, w.auth, request, credential)
			response, err := http.DefaultClient.Do(request)
			must(t, err)
			response.Body.Close()
			if response.StatusCode != http.StatusBadRequest {
				t.Fatalf("%s %s answers %d, want 400", probe.method, probe.path, response.StatusCode)
			}
		}
		work, err = person.GetContentReaction(t.Context(), item.ID)
		must(t, err)
		if work.Mine != 0 {
			t.Fatalf("a refused version query reached the work: %+v", work)
		}
		// A version id is no content id: the work's routes do not find it.
		_, err = anonymous.GetContentComments(t.Context(), de.ID, ck.GetContentCommentsQuery{})
		requireError(t, err, 404, "not_found")
	})

	t.Run("CK-J43-S05_a_versions_reader_plan_by_its_id", func(t *testing.T) {
		byID, err := anonymous.GetVersionReader(t.Context(), de.ID)
		must(t, err)
		byPage, err := anonymous.GetContentReader(t.Context(), item.ID, ck.GetContentReaderQuery{V: de.Code})
		must(t, err)
		if byID.Status != http.StatusOK || byPage.Status != http.StatusOK {
			t.Fatalf("reader plans: by id %d, by page %d", byID.Status, byPage.Status)
		}
		var one, other versions.ReaderPlan
		must(t, byID.Decode(&one))
		must(t, byPage.Decode(&other))
		if one.Version != de.ID || one.Content != item.ID || other.Version != de.ID || one.Publication != other.Publication {
			t.Fatalf("plan by id %s/%s (%s), by page %s (%s)", one.Content, one.Version, one.Publication, other.Version, other.Publication)
		}
		_, err = anonymous.GetVersionReader(t.Context(), item.ID)
		requireError(t, err, 404, "not_found")
	})

	t.Run("CK-J43-S07_a_version_never_shares_a_contents_id", func(t *testing.T) {
		refused := func(name string, batch importer.Batch) {
			t.Helper()
			res, err := admin.PostImport(t.Context(), batch)
			reason := ""
			if err != nil {
				reason = err.Error()
			} else if len(res.Failed) == 1 {
				reason = res.Failed[0].Error
			}
			if !strings.Contains(reason, "id") || !strings.Contains(reason, "content") {
				t.Fatalf("%s: %+v, %v; want it refused for sharing an id", name, res, err)
			}
		}
		record := func(external, id, vid string) importer.ContentRecord {
			return importer.ContentRecord{ExternalID: external, ID: id, Kind: "gallery", State: catalog.StateDraft, Access: &access.Rule{Level: access.Public},
				Versions: []importer.VersionRecord{{ExternalID: external + "/version", ID: vid, Languages: []string{"en"}, State: catalog.StateDraft,
					Text: map[string]catalog.VersionText{"en": {Title: "Shared id"}}}}}
		}
		res, err := admin.PostImport(t.Context(), importer.Batch{Source: "shared-ids", Contents: []importer.ContentRecord{record("distinct", contentref.NewID(), contentref.NewID())}})
		must(t, err)
		if len(res.Failed) != 0 {
			t.Fatalf("a content and version of distinct ids failed to import: %+v", res.Failed)
		}
		own := contentref.NewID()
		refused("a version with its own content's id", importer.Batch{Source: "shared-ids", Contents: []importer.ContentRecord{record("own", own, own)}})
		refused("a version with another content's id", importer.Batch{Source: "shared-ids", Contents: []importer.ContentRecord{record("other", contentref.NewID(), item.ID)}})
		refused("a content with a version's id", importer.Batch{Source: "shared-ids", Contents: []importer.ContentRecord{record("taken", en.ID, contentref.NewID())}})
	})
}
