package critical_test

import (
	"net/http"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/open-rails/authkit/authtest"
	"github.com/open-rails/authkit/iam"
	ck "github.com/open-rails/contentkit"
	"github.com/open-rails/contentkit/access"
	"github.com/open-rails/contentkit/catalog"
	"github.com/open-rails/contentkit/channels"
	"github.com/open-rails/contentkit/entities"
	"github.com/open-rails/openrails/billing"
)

// The editor's "Sold in" panel edits real OpenRails products through
// Deps.Products: a version's own key goes into a product and comes out of it,
// the product's other keys stay, and the product's holder opens the version
// exactly while its key is there (keys are read live).
func TestSoldInPanel(t *testing.T) {
	w := newWorld(t)
	a := w.apps[0]
	b := attachBilling(t, w, a)
	startPublicationRuntime(t, a)
	item, err := a.engine.Client().PostContents(t.Context(), catalog.ContentInput{Kind: "article", Access: &access.Rule{Level: access.PPV},
		Versions: []catalog.VersionInput{{Languages: []string{"en"}, Text: map[string]catalog.VersionText{"en": {Title: "Sold edition", Body: "Sold edition body"}}}}})
	must(t, err)
	_, err = a.engine.Client().PostContentPublish(t.Context(), item.ID, catalog.PublishInput{})
	must(t, err)
	version := item.Versions[0].ID
	awaitEditionPublication(t, a, a.engine.Client(), item.ID, version)
	app := a.cfg.Scope.AppID.String()
	k, err := access.VersionKey(app, version)
	must(t, err)
	key := k.String()

	staff, token := w.person(t, 0)
	authtest.GrantRole(t, w.tenant[0], a.group, iam.UserSubject(staff.ID), w.seller)
	seller := a.client(token)
	writerUser, writerToken := w.person(t, 0)
	authtest.GrantRole(t, w.tenant[0], a.group, iam.UserSubject(writerUser.ID), w.writer)
	writer := a.client(writerToken)

	bundle, err := b.merchant.CreateProduct(t.Context(), billing.CreateProductParams{Key: "bundle-" + uuid.NewString(), DisplayName: "Bundle", Entitlements: []string{"bundle-bonus"}})
	must(t, err)
	month := 30 * 24
	_, err = b.merchant.CreatePrice(t.Context(), billing.CreatePriceParams{ProductID: bundle.ID, Key: "bundle-month", UnitAmount: 12_500_000, Currency: "USD", BillingIntervalHours: &month, AccessDurationHours: &month})
	must(t, err)
	holderUser, holderToken := w.person(t, 0)
	customer, err := billing.ParseCustomerID(holderUser.ID)
	must(t, err)
	_, err = b.merchant.UpdateCustomer(t.Context(), customer, billing.UpdateCustomerParams{})
	must(t, err)
	_, err = b.merchant.CreateProductAccess(t.Context(), uuid.NewString(), []billing.CreateProductAccessParams{{CustomerID: customer, ProductID: bundle.ID}})
	must(t, err)
	holder := a.client(holderToken)
	opens := func(t *testing.T, want bool) {
		t.Helper()
		got, err := holder.GetVersion(t.Context(), version, ck.GetVersionQuery{})
		must(t, err)
		if got.Decision.Allowed != want || (got.Body != "") != want {
			t.Fatalf("bundle holder opens the version: %v (body %q), want %v", got.Decision.Allowed, got.Body, want)
		}
	}
	keys := func(t *testing.T) []string {
		t.Helper()
		p, err := b.merchant.Uncached().GetProduct(t.Context(), bundle.ID)
		must(t, err)
		return sorted(p.Entitlements)
	}
	selling := func(t *testing.T) []string {
		t.Helper()
		page, err := seller.GetProducts(t.Context(), ck.GetProductsQuery{Version: version})
		must(t, err)
		var ids []string
		for _, p := range page.Data {
			ids = append(ids, p.ID)
		}
		return ids
	}

	t.Run("CK-J44-S01_adding_a_version_to_a_product_grants_its_key_to_every_holder", func(t *testing.T) {
		opens(t, false)
		if got := selling(t); len(got) != 0 {
			t.Fatalf("an unsold version is sold in %v", got)
		}
		p, err := seller.PutVersionProduct(t.Context(), version, bundle.ID.String())
		must(t, err)
		if p.ID != bundle.ID.String() || p.Name != "Bundle" || p.Archived || !slices.Equal(sorted(p.Entitlements), sorted([]string{"bundle-bonus", key})) {
			t.Fatalf("answered product %+v", p)
		}
		// Micros of USD reach the panel as major units.
		if !slices.Equal(p.Prices, []access.Price{{Amount: "12.50", Currency: "USD", IntervalHours: 720}}) {
			t.Fatalf("answered prices %+v", p.Prices)
		}
		if got := keys(t); !slices.Equal(got, sorted([]string{"bundle-bonus", key})) {
			t.Fatalf("OpenRails product keys %v, want the bonus and %s", got, key)
		}
		if got := selling(t); !slices.Equal(got, []string{bundle.ID.String()}) {
			t.Fatalf("sold in %v, want the bundle", got)
		}
		opens(t, true)
		_, err = seller.PutVersionProduct(t.Context(), version, bundle.ID.String())
		must(t, err)
		if got := keys(t); !slices.Equal(got, sorted([]string{"bundle-bonus", key})) {
			t.Fatalf("a repeated add changed the keys: %v", got)
		}
	})

	t.Run("CK-J44-S02_removing_a_version_from_a_product_takes_it_from_every_holder", func(t *testing.T) {
		must(t, seller.DeleteVersionProduct(t.Context(), version, bundle.ID.String()))
		if got := keys(t); !slices.Equal(got, []string{"bundle-bonus"}) {
			t.Fatalf("OpenRails product keys %v, want the bonus alone", got)
		}
		if got := selling(t); len(got) != 0 {
			t.Fatalf("a removed version is still sold in %v", got)
		}
		opens(t, false)
		must(t, seller.DeleteVersionProduct(t.Context(), version, bundle.ID.String()))
	})

	t.Run("CK-J44-S03_only_product_editors_on_a_site_with_products", func(t *testing.T) {
		_, err := writer.PutVersionProduct(t.Context(), version, bundle.ID.String())
		requireError(t, err, http.StatusForbidden, "forbidden")
		_, err = writer.GetProducts(t.Context(), ck.GetProductsQuery{})
		requireError(t, err, http.StatusForbidden, "forbidden")
		if got := keys(t); !slices.Equal(got, []string{"bundle-bonus"}) {
			t.Fatalf("a refused add changed the keys: %v", got)
		}
		_, err = seller.PutVersionProduct(t.Context(), uuid.NewString(), bundle.ID.String())
		requireError(t, err, http.StatusNotFound, "not_found")
		_, err = seller.PutVersionProduct(t.Context(), version, "prod_"+uuid.NewString())
		requireError(t, err, http.StatusNotFound, "not_found")
		model, err := seller.GetKinds(t.Context())
		must(t, err)
		if !model.Products {
			t.Fatal("a site with Deps.Products does not offer the panel")
		}
		// A sibling app without the port: the panel is off and its routes refuse.
		other := w.apps[1]
		model, err = other.client("").GetKinds(t.Context())
		must(t, err)
		if model.Products {
			t.Fatal("a site without Deps.Products offers the panel")
		}
		otherStaff, otherToken := w.person(t, 0)
		authtest.GrantRole(t, w.tenant[0], other.group, iam.UserSubject(otherStaff.ID), w.seller)
		_, err = other.client(otherToken).GetProducts(t.Context(), ck.GetProductsQuery{})
		requireError(t, err, http.StatusNotImplemented, "not_configured")
	})

	t.Run("CK-J44-S04_keys_read_as_labels", func(t *testing.T) {
		channel, err := a.engine.Client().PostChannels(t.Context(), channels.Input{Slug: "sold-in-" + uuid.NewString()[:8], Names: []entities.Name{{Language: "en", Kind: "name", Name: "Sold channel"}}})
		must(t, err)
		chKey, err := access.ChannelKey(app, channel.ID)
		must(t, err)
		foreign, err := access.VersionKey(w.apps[1].cfg.Scope.AppID.String(), version)
		must(t, err)
		labels, err := seller.GetEntitlements(t.Context(), ck.GetEntitlementsQuery{Key: []string{key, "gold", chKey.String(), foreign.String(), "silver", "not a key"}, Version: []string{version, uuid.NewString()}})
		must(t, err)
		want := []access.KeyLabel{
			{Key: key, Kind: access.LabelContent, ID: version, Name: "Sold edition"},
			{Key: "gold", Kind: access.LabelTier, ID: "gold", Name: "gold"},
			{Key: chKey.String(), Kind: access.LabelChannel, ID: channel.ID, Name: "Sold channel"},
			{Key: foreign.String()},
			{Key: "silver"},
			{Key: "not a key"},
			{Key: key, Kind: access.LabelContent, ID: version, Name: "Sold edition"},
		}
		if !slices.Equal(labels, want) {
			t.Fatalf("labels\n got %+v\nwant %+v", labels, want)
		}
		_, err = writer.GetEntitlements(t.Context(), ck.GetEntitlementsQuery{Key: []string{key}})
		requireError(t, err, http.StatusForbidden, "forbidden")
		_, err = seller.GetEntitlements(t.Context(), ck.GetEntitlementsQuery{})
		requireError(t, err, http.StatusBadRequest, "invalid_request")
	})
	if len(b.stripe.Unexpected()) != 0 {
		t.Fatalf("unmodeled external Stripe requests: %v", b.stripe.Unexpected())
	}
}

func sorted(s []string) []string {
	out := slices.Clone(s)
	slices.Sort(out)
	return out
}
