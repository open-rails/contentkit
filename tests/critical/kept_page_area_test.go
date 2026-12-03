package critical_test

import (
	"bytes"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	ck "github.com/open-rails/contentkit"
	"github.com/open-rails/contentkit/access"
	"github.com/open-rails/contentkit/catalog"
	mediastore "github.com/open-rails/contentkit/internal/mediastore"
	"github.com/open-rails/contentkit/media"
	"github.com/open-rails/contentkit/media/layout"
)

// A served page whose replacement failed stays served, but in the area the
// version's access gives it now: locking a free version takes it out of
// public storage.
func TestKeptPageFollowsVersionArea(t *testing.T) {
	w := newWorld(t)
	a := w.apps[0]
	m := attachMedia(t, w, a, func(c *ck.Config) {
		c.Media.Kinds[0].Publish = &media.Publish{Pages: "pages/{name}", Renditions: []string{"reader"}}
	})
	startPublicationRuntime(t, a)
	admin := a.engine.Client()
	free := access.Rule{Level: access.Public}
	item, err := admin.PostContents(t.Context(), catalog.ContentInput{Kind: "gallery", Access: &free, Versions: []catalog.VersionInput{{Languages: []string{"en"}, Text: map[string]catalog.VersionText{"en": {Title: "Free, then locked"}}}}})
	must(t, err)
	version := item.Versions[0].ID
	ref := media.RefBody{Kind: "gallery", ID: version}
	_, err = admin.IngestMedia(t.Context(), http.DefaultClient, ref, uuid.NewString(), []ck.MediaFile{
		{Path: "pages/01.png", Type: "image/png", Body: bytes.NewReader(pageImage(t, 96, 64, 1))},
		{Path: "pages/02.png", Type: "image/png", Body: bytes.NewReader(pageImage(t, 96, 64, 2))},
	})
	must(t, err)
	awaitMediaReady(t, admin, ref)
	_, err = admin.PostContentPublish(t.Context(), item.ID, catalog.PublishInput{})
	must(t, err)
	awaitEditionPublication(t, a, admin, item.ID, version)
	config, err := a.cfg.MediaKinds()
	must(t, err)
	registry, err := mediastore.NewRegistry(config, mediastore.Hooks{})
	must(t, err)
	cache, err := mediastore.NewPGCache(w.pool, w.schema, registry, mediastore.CacheOptions{})
	must(t, err)
	manifests, err := mediastore.NewManifests(m.store, registry, mediastore.ManifestOptions{Written: cache.Record})
	must(t, err)
	target, err := registry.Ref(ref.Kind, version)
	must(t, err)
	areas := func() map[string]string {
		t.Helper()
		current, _, err := manifests.Get(t.Context(), target)
		must(t, err)
		out := map[string]string{}
		for _, path := range []string{"reader/01.webp", "reader/02.webp"} {
			f, ok := current.Get(path)
			if !ok {
				t.Fatalf("%s missing", path)
			}
			out[path] = layout.BlobArea(f.Blob)
		}
		return out
	}
	if got := areas(); got["reader/01.webp"] != layout.AreaPublic || got["reader/02.webp"] != layout.AreaPublic {
		t.Fatalf("free pages were not released publicly: %v", got)
	}
	t.Run("CK-J05-S07_locking_moves_a_kept_page_out_of_public", func(t *testing.T) {
		// The second page is replaced by bytes that cannot render: what was
		// served of it stays served.
		corrupt := pageImage(t, 96, 64, 3)[:64]
		_, err := admin.PostMediaUploadCommit(t.Context(), media.CommitBody{Ref: ref, OperationID: uuid.NewString(), Ops: []media.Op{stageFile(t, admin, ref, "pages/02.png", corrupt)}})
		must(t, err)
		waitForWithin(t, 60*time.Second, func() bool {
			current, _, err := manifests.Get(t.Context(), target)
			must(t, err)
			f, ok := current.Get("pages/02.png")
			return ok && f.Fail() != nil
		})
		if got := areas(); got["reader/02.webp"] != layout.AreaPublic {
			t.Fatalf("the failed replacement withdrew the served page: %v", got)
		}
		locked := access.Rule{Level: access.TierLevel, Tiers: []string{"gold"}}
		_, err = admin.PatchVersion(t.Context(), version, catalog.VersionInput{Access: &locked})
		must(t, err)
		awaitDuePublications(t, a)
		waitFor(t, func() bool { return areas()["reader/01.webp"] == layout.AreaPrivate })
		if got := areas(); got["reader/02.webp"] != layout.AreaPrivate {
			t.Fatalf("a kept page stayed in %s after its version locked: %v", got["reader/02.webp"], got)
		}
	})
}
