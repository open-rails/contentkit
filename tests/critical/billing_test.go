package critical_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"
	"github.com/open-rails/authkit/authtest"
	ck "github.com/open-rails/contentkit"
	"github.com/open-rails/contentkit/access"
	ckbilling "github.com/open-rails/contentkit/adapters/openrails"
	"github.com/open-rails/contentkit/catalog"
	"github.com/open-rails/openrails"
	openrailshttp "github.com/open-rails/openrails/adapters/http"
	"github.com/open-rails/openrails/billing"
	billingops "github.com/open-rails/openrails/billing/ops"
	orcatalog "github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/embedded"
	"github.com/open-rails/openrails/openrailstest/stripemock"
)

// realBilling wires the real commerce authority into ContentKit. Only the
// external Stripe and FX protocols are local fixtures; no billing service,
// product repository, entitlement reader or application auth is replaced.
type realBilling struct {
	engine   *embedded.Engine
	merchant *openrails.Client
	clock    *clockwork.FakeClock
	stripe   *stripemock.Mock
	server   *httptest.Server
	// catalog is the merchant's catalog file, applied whole.
	catalogMu sync.Mutex
	catalog   map[string]orcatalog.ApplyProduct
}

func attachBilling(t *testing.T, w *world, a *application, configure ...func(*embedded.Deps)) *realBilling {
	t.Helper()
	b := &realBilling{clock: clockwork.NewFakeClockAt(w.clock.now())}
	b.stripe = stripemock.New(stripemock.Options{Clock: b.clock.Now})
	t.Cleanup(b.stripe.Close)
	schema := "ckb_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:20]
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		// OpenRails' River queue is the schema beside its own.
		_, err := w.pool.Exec(ctx, "DROP SCHEMA IF EXISTS "+pgx.Identifier{schema}.Sanitize()+", "+pgx.Identifier{schema + "_river"}.Sanitize()+" CASCADE")
		must(t, err)
	})
	cfg := embedded.Config{Database: billing.DatabaseConfig{Schema: schema},
		Merchants: []billing.MerchantDeclaration{{Issuer: authtest.Issuer, MerchantDocument: billing.MerchantDocument{Slug: "reader", DisplayName: "Reader",
			PSPs: billing.PSPs{
				"stripe": embedded.StripePSP{AccountID: "acct_ckcritical", Environment: billing.EnvironmentTest, SecretKey: "sk_test_critical", WebhookSigningSecret: "whsec_critical", PublishableKey: "pk_test_critical"}.PSPConfig(),
			}}}}}
	var err error
	deps := embedded.Deps{Postgres: w.pool, Clock: b.clock, FXTransport: fixedFXWire(t), StripeTransport: b.stripe.Transport(), UserInfo: w.tenant[0].UserInfo()}
	for _, apply := range configure {
		apply(&deps)
	}
	b.engine, err = embedded.New(t.Context(), cfg, deps)
	must(t, err)
	t.Cleanup(func() { must(t, b.engine.Close(context.Background())) })
	id, err := b.engine.DeclaredMerchant("reader")
	must(t, err)
	b.merchant, err = b.engine.Merchant(id)
	must(t, err)
	// A merchant is created readonly; this one charges its customers' cards.
	_, err = b.merchant.Merchant().UpdateControls(t.Context(), billingops.UpdateMerchantControlsParams{
		Writes: orcatalog.Value(billingops.ProviderWritesFull), Reason: "ContentKit critical fixture"})
	must(t, err)
	mux := http.NewServeMux()
	must(t, openrailshttp.Mount(mux, b.engine, embedded.Routes{Prefix: "/billing", Auth: w.auth.Authenticator()}))
	b.server = httptest.NewServer(mux)
	t.Cleanup(b.server.Close)
	// Replace this fixture's HTTP server and engine only; the database and
	// real identity directory remain the same borrowed dependencies.
	a.server.Close()
	must(t, a.engine.Close(t.Context()))
	a.deps.Billing = ckbilling.Billing(b.merchant.Entitlements())
	a.cfg.Database.SkipMigrations = true
	a.engine, err = ck.New(t.Context(), a.cfg, a.deps)
	must(t, err)
	routes, err := a.engine.Routes(ck.Routes{Prefix: "/content", Groups: a.engine.RouteGroups()})
	must(t, err)
	mux = http.NewServeMux()
	for _, route := range routes {
		mux.Handle(route.Path, route.Handler)
	}
	a.server = httptest.NewServer(withSessionProofs(t, mux))
	return b
}

// product declares a product granting keys in the merchant's catalog file
// and reads it back.
func (b *realBilling) product(t *testing.T, key, name string, keys ...string) billing.Product {
	t.Helper()
	return b.declare(t, key, func(p *orcatalog.ApplyProduct) {
		p.DisplayName, p.Entitlements = orcatalog.Value(name), orcatalog.Value(keys)
	})
}

// price declares USD terms at a declared product's price key, and reads the
// price back; new terms at a key write its next version.
func (b *realBilling) price(t *testing.T, product, key string, terms orcatalog.ApplyFixedPrice) billing.Price {
	t.Helper()
	price, ok := priceAt(b.declare(t, product, func(p *orcatalog.ApplyProduct) {
		if p.Prices == nil {
			p.Prices = map[string]orcatalog.ApplyPrice{}
		}
		p.Prices[key] = orcatalog.ApplyPrice{Kind: orcatalog.PriceFixed, Currency: orcatalog.Value(orcatalog.Currency("USD")), ApplyFixedPrice: &terms}
	}), key)
	if !ok {
		t.Fatalf("product %s has no current price %s", product, key)
	}
	return price
}

func priceAt(p billing.Product, key string) (billing.Price, bool) {
	for _, price := range p.Prices {
		if price.Key == key {
			return price, true
		}
	}
	return billing.Price{}, false
}

// declare edits one product of the merchant's catalog file, applies the file
// whole as an operator does (a product it leaves out is archived), and reads
// the product back.
func (b *realBilling) declare(t *testing.T, key string, edit func(*orcatalog.ApplyProduct)) billing.Product {
	t.Helper()
	b.catalogMu.Lock()
	defer b.catalogMu.Unlock()
	if b.catalog == nil {
		b.catalog = map[string]orcatalog.ApplyProduct{}
	}
	p := b.catalog[key]
	edit(&p)
	b.catalog[key] = p
	_, err := b.merchant.Catalog().Apply(t.Context(), &orcatalog.Application{SchemaVersion: orcatalog.ApplicationSchemaVersion, Products: b.catalog})
	must(t, err)
	return b.read(t, billing.ProductListParams{Keys: []string{key}})
}

// read is the one product params names.
func (b *realBilling) read(t *testing.T, params billing.ProductListParams) billing.Product {
	t.Helper()
	var found []billing.Product
	for p, err := range b.merchant.Catalog().ListProducts(t.Context(), params) {
		must(t, err)
		found = append(found, p)
	}
	if len(found) != 1 {
		t.Fatalf("%+v read %d products", params, len(found))
	}
	return found[0]
}

// buy is the signed-in customer's own purchase of price, paid with a new
// Stripe card in the same request, and the paid invoice it issued.
func (b *realBilling) buy(t *testing.T, w *world, credential string, price billing.PriceID, total orcatalog.Decimal, key string) billing.Invoice {
	t.Helper()
	reusable := true
	body, err := json.Marshal(billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price}}, ExpectedTotal: &total, Reusable: &reusable,
		Payment: &billing.PaymentParams{Token: b.stripe.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})}})
	must(t, err)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, b.server.URL+"/billing/v1/me/checkout-sessions", bytes.NewReader(body))
	must(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", key)
	authtest.Authorize(t, w.tenant[0], req, credential)
	res, err := b.server.Client().Do(req)
	must(t, err)
	data, err := io.ReadAll(res.Body)
	res.Body.Close()
	must(t, err)
	if res.StatusCode != http.StatusCreated {
		t.Fatalf("customer purchase returned %d: %s", res.StatusCode, data)
	}
	var session billing.CheckoutSession
	must(t, json.Unmarshal(data, &session))
	if session.Status != billing.CheckoutSessionComplete || session.InvoiceID == nil {
		t.Fatalf("purchase did not complete: %s", data)
	}
	invoice, err := b.merchant.Invoices().Get(t.Context(), *session.InvoiceID)
	must(t, err)
	if invoice.Status != billing.InvoicePaid || invoice.Payment.PaymentID == nil {
		t.Fatalf("purchase did not settle: %+v", invoice)
	}
	return *invoice
}

type localFX struct {
	target    *url.URL
	transport http.RoundTripper
}

func (p localFX) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.URL.Scheme, r.URL.Host, r.Host = p.target.Scheme, p.target.Host, p.target.Host
	return p.transport.RoundTrip(r)
}
func fixedFXWire(t *testing.T) http.RoundTripper {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		base := strings.TrimSuffix(r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:], ".json")
		rates := map[string]int{}
		for _, currency := range orcatalog.Currencies() {
			rates[strings.ToLower(string(currency.Code))] = 1
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"date": time.Now().UTC().Format(time.DateOnly), base: rates})
	}))
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	must(t, err)
	return localFX{target: u, transport: http.DefaultTransport}
}

func TestCommerceControlsContentAccess(t *testing.T) {
	w := newWorld(t)
	a := w.apps[0]
	b := attachBilling(t, w, a)
	startPublicationRuntime(t, a)
	user, credential := w.person(t, 0)
	viewer := a.client(credential)
	item, err := a.engine.Client().PostContents(t.Context(), catalog.ContentInput{Kind: "article", Access: &access.Rule{Level: access.TierLevel, Tiers: []string{"gold"}}, Versions: []catalog.VersionInput{{Languages: []string{"en"}, Text: map[string]catalog.VersionText{"en": {Title: "Purchased article", Body: "Purchased body"}}}}})
	must(t, err)
	_, err = a.engine.Client().PostContentPublish(t.Context(), item.ID, catalog.PublishInput{})
	must(t, err)
	awaitEditionPublication(t, a, a.engine.Client(), item.ID, item.Versions[0].ID)
	b.product(t, "gold", "Gold access", "gold")
	t.Run("CK-J06-S03_paid_through_cancellation_preserves_access_until_expiry", func(t *testing.T) {
		locked, err := viewer.GetContent(t.Context(), item.ID, ck.GetContentQuery{})
		must(t, err)
		if locked.Decision.Allowed || locked.Body != "" {
			t.Fatal("unpurchased content was already open")
		}
		price := b.price(t, "gold", "gold-day", orcatalog.ApplyFixedPrice{UnitAmount: orcatalog.Value(orcatalog.Decimal("10")), BillingIntervalHours: orcatalog.Value(24), AccessDurationHours: orcatalog.Value(24)})
		invoice := b.buy(t, w, credential, price.ID, orcatalog.Decimal("10"), "ck-paid-membership")
		if len(invoice.Lines) != 1 || invoice.Lines[0].SubscriptionID == nil {
			t.Fatalf("purchase did not settle an actual subscription: %+v", invoice)
		}
		payment, err := b.merchant.Payments().Get(t.Context(), *invoice.Payment.PaymentID)
		must(t, err)
		if payment.Status != billing.PaymentSucceeded || payment.Amount != orcatalog.Decimal("10") {
			t.Fatalf("unexpected settled payment: %+v", payment)
		}
		sub, err := b.merchant.Subscriptions().Cancel(t.Context(), *invoice.Lines[0].SubscriptionID, billing.CancelSubscriptionParams{Reason: "Stop renewal; keep paid access", RevokeAccess: false})
		must(t, err)
		if sub.CurrentPeriodEndsAt == nil {
			t.Fatal("cancel lost the purchased access deadline")
		}
		for _, sample := range []struct {
			name    string
			at      time.Time
			allowed bool
		}{
			{"paid period", b.clock.Now(), true}, {"before expiry", sub.CurrentPeriodEndsAt.Add(-time.Microsecond), true}, {"at expiry", *sub.CurrentPeriodEndsAt, false},
		} {
			t.Run(sample.name, func(t *testing.T) {
				b.clock.Advance(sample.at.Sub(b.clock.Now()))
				w.clock.set(sample.at)
				got, err := viewer.GetContent(t.Context(), item.ID, ck.GetContentQuery{})
				must(t, err)
				if got.Decision.Allowed != sample.allowed || (got.Body != "") != sample.allowed {
					t.Fatalf("content access at %s = %+v", sample.name, got.Decision)
				}
			})
		}
		if len(b.stripe.Unexpected()) != 0 {
			t.Fatalf("unmodeled external Stripe requests: %v", b.stripe.Unexpected())
		}
		_ = user // the access is derived from this actual AuthKit account's credential.
	})
}
