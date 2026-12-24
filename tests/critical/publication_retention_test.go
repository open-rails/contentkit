package critical_test

import (
	"net/http"
	"testing"

	"github.com/google/uuid"
	ck "github.com/open-rails/contentkit"
	"github.com/open-rails/contentkit/access"
	"github.com/open-rails/contentkit/catalog"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
)

// Deletion closes an edition to everyone, its buyers included, at once. The
// purchases stay, and a restore reopens the edition to the same grants with no
// new purchase.
func TestDeletedEditionClosedUntilRestore(t *testing.T) {
	w := newWorld(t, func(c *ck.Config) {
		k := c.Content.Kinds["article"]
		k.Versions.Hidden = false
		c.Content.Kinds["article"] = k
	})
	a := w.apps[0]
	b := attachBilling(t, w, a)
	startPublicationRuntime(t, a)
	admin := a.engine.Client()
	item, err := admin.PostContents(t.Context(), catalog.ContentInput{
		Kind: "article", Access: &access.Rule{Level: access.PPV},
		Versions: []catalog.VersionInput{{Languages: []string{"en"}, Text: map[string]catalog.VersionText{"en": {Title: "Bought edition", Body: "Released text"}}}, {Languages: []string{"de"}, Text: map[string]catalog.VersionText{"en": {Title: "Bought edition", Body: "Released text"}}}},
	})
	must(t, err)
	ref := versionRef{Kind: "article", ID: item.ID, Version: item.Versions[0].ID}
	_, err = admin.PostContentPublish(t.Context(), item.ID, catalog.PublishInput{})
	must(t, err)
	awaitEditionPublication(t, a, admin, ref.ID, ref.Version)
	type holder struct {
		client   *ck.Client
		customer billing.CustomerID
		key      string
	}
	grant := func(key access.Key, keyErr error) holder {
		must(t, keyErr)
		person, credential := w.person(t, 0)
		customer, err := billing.ParseCustomerID(person.ID)
		must(t, err)
		must(t, b.merchant.Customers().Ensure(t.Context(), []billing.CustomerID{customer}))
		product := b.product(t, uuid.NewString(), "Bought edition", key.String())
		_, err = b.merchant.Entitlements().Grant(t.Context(), []billing.CreateEntitlementGrantParams{{CustomerID: customer, ProductID: product.ID}}, openrails.WithIdempotencyKey(uuid.NewString()))
		must(t, err)
		return holder{a.client(credential), customer, key.String()}
	}
	exact := grant(access.VersionKey(a.cfg.Scope.AppID.String(), ref.Version))
	parent := grant(access.ParseKey(access.ContentPrefix(a.cfg.Scope.AppID.String()) + ref.ID)) // names no version
	read := func(h holder) {
		t.Helper()
		got, err := h.client.GetVersion(t.Context(), ref.Version, ck.GetVersionQuery{})
		must(t, err)
		if !got.Decision.Allowed || got.Body != "Released text" {
			t.Fatalf("buyer cannot read the live edition: %+v", got)
		}
	}
	read(exact)
	must(t, admin.DeleteVersion(t.Context(), ref.Version))
	closed := func() {
		t.Helper()
		for _, reader := range []*ck.Client{exact.client, parent.client, a.client("")} {
			_, err := reader.GetVersion(t.Context(), ref.Version, ck.GetVersionQuery{})
			requireError(t, err, 404, "not_found")
		}
	}
	closed()
	awaitPublicationJobsIdle(t, w, a)
	closed()
	// Deletion changes availability only: both purchases still hold.
	for _, h := range []holder{exact, parent} {
		rights, err := b.merchant.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: h.customer, Entitlements: []string{h.key}})
		must(t, err)
		if !rights.Entitlements[h.key] {
			t.Fatalf("deletion revoked a purchase: %s", h.key)
		}
	}
	_, err = admin.PatchVersion(t.Context(), ref.Version, catalog.VersionInput{State: "published"})
	must(t, err)
	awaitEditionPublication(t, a, admin, ref.ID, ref.Version)
	read(exact)
}

// A deleted version's HLS files stay where they are behind the fence; the
// restore reopens the same immutable segment URL.
func TestDeletedHLSClosedUntilRestore(t *testing.T) {
	f := newTinyHLSFixture(t)
	admin := f.app.engine.Client()
	checkURL := func(address string, want int) {
		t.Helper()
		response, err := http.Get(address)
		must(t, err)
		response.Body.Close()
		if response.StatusCode != want {
			t.Fatalf("HLS origin returned %d, want %d", response.StatusCode, want)
		}
	}
	checkURL(f.SegmentURL, http.StatusOK)
	must(t, admin.DeleteVersion(t.Context(), f.Ref.Version))
	checkURL(f.SegmentURL, http.StatusNotFound)
	awaitPublicationJobsIdle(t, f.world, f.app)
	checkURL(f.SegmentURL, http.StatusNotFound)
	_, err := f.Reader.GetMediaHls(t.Context(), f.Ref.Kind, f.Ref.Version, f.ChildPath, ck.GetMediaHlsQuery{})
	requireError(t, err, 404, "not_found")
	_, err = admin.PatchVersion(t.Context(), f.Ref.Version, catalog.VersionInput{State: "published"})
	must(t, err)
	checkURL(f.SegmentURL, http.StatusOK)
	awaitPublicationJobsIdle(t, f.world, f.app)
	child, err := f.Reader.GetMediaHls(t.Context(), f.Ref.Kind, f.Ref.Version, f.ChildPath, ck.GetMediaHlsQuery{})
	must(t, err)
	if restored := playlistURIForTest(t, child.Body); restored != f.SegmentURL {
		t.Fatalf("restore moved the served segment: %s, was %s", restored, f.SegmentURL)
	}
	checkURL(f.SegmentURL, http.StatusOK)
}
