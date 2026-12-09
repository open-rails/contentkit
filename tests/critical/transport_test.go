package critical_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/authkit"
	"github.com/open-rails/authkit/authtest"
	"github.com/open-rails/authkit/iam"
	ck "github.com/open-rails/contentkit"
	"github.com/open-rails/contentkit/catalog"
	"github.com/open-rails/contentkit/channels"
	"github.com/open-rails/contentkit/content"
	"github.com/open-rails/contentkit/contentref"
	"github.com/open-rails/contentkit/entities"
	"github.com/open-rails/contentkit/kinds"
	"github.com/open-rails/contentkit/media"
	"github.com/open-rails/contentkit/server"
	"github.com/open-rails/openrails/billing"
)

// standaloneAuth is w's AuthKit configuration for the server, its HTTP
// declaring no client-IP posture: the server derives it from the engine's.
func standaloneAuth(t *testing.T, w *world) authkit.Config {
	t.Helper()
	var c authkit.Config
	authtest.Replica(t, w.auth, authtest.WithConfig(func(cfg *authkit.Config) { c = *cfg }))
	h := *c.HTTP
	h.DirectPeerIP = false
	c.HTTP = &h
	return c
}

// serveStandalone runs a's app as the standalone server on loopback until the
// test ends; it returns the server's base URL.
func serveStandalone(t *testing.T, w *world, a *application, configure func(*server.Config)) string {
	t.Helper()
	// A test that ends right after boot stops River while its run-on-start
	// passes still run; a graceful stop waits for them.
	cfg := server.Config{Engine: a.cfg, Auth: standaloneAuth(t, w), Authorization: &server.AuthorizationConfig{Issuer: authtest.Issuer, AppGroupID: a.cfg.Scope.AppID.String()},
		Prefix: "/content", DrainDelay: time.Millisecond, ShutdownTimeout: 15 * time.Second}
	cfg.Engine.Database.SkipMigrations = true
	if configure != nil {
		configure(&cfg)
	}
	standalone, err := server.New(t.Context(), cfg, server.Deps{Postgres: w.pool})
	must(t, err)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	base := "http://" + listener.Addr().String()
	run, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- standalone.Serve(run, listener) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("standalone shutdown: %v", err)
			}
		case <-time.After(30 * time.Second):
			t.Error("standalone did not stop")
		}
		must(t, standalone.Close(context.Background()))
	})
	waitFor(t, func() bool {
		res, err := http.Get(base + "/readyz")
		if err != nil {
			return false
		}
		res.Body.Close()
		return res.StatusCode == http.StatusNoContent || res.StatusCode == http.StatusOK
	})
	return base
}

func staffKey(t *testing.T, w *world, a *application) string {
	t.Helper()
	persona, err := w.auth.Persona("app")
	must(t, err)
	key, err := w.tenant[0].APIKeys().Create(t.Context(), iam.SystemIdentity(), a.group, iam.NewAPIKey{Name: "Transport staff", Role: persona.OwnerRole()})
	must(t, err)
	return key.Secret
}

// answer is a request's status and error code.
func answer(t *testing.T, method, url string, header http.Header, body []byte) (int, string, http.Header) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, url, bytes.NewReader(body))
	must(t, err)
	for k, v := range header {
		req.Header[k] = v
	}
	res, err := http.DefaultClient.Do(req)
	must(t, err)
	defer res.Body.Close()
	var reply struct{ Code string }
	_ = json.NewDecoder(res.Body).Decode(&reply)
	return res.StatusCode, reply.Code, res.Header
}

func TestStandaloneClientAddress(t *testing.T) {
	w := newWorld(t)
	a := w.apps[0]
	_, err := a.engine.Client().PostModerationLocationRules(t.Context(), content.LocationRuleInput{Locations: []content.LocationEntry{{Network: "203.0.113.0/24"}},
		Target: "site", Domains: []string{"main"}, Enabled: true, Note: "blocked network"})
	must(t, err)
	base := serveStandalone(t, w, a, func(c *server.Config) {
		c.Engine.TrustedProxies = []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8"), netip.MustParsePrefix("::1/128")}
	})
	t.Run("CK-J02-S40_a_trusted_proxy_names_the_client_and_nobody_else_can", func(t *testing.T) {
		kinds := func(t *testing.T, at string, name, value string) (int, string) {
			t.Helper()
			status, code, _ := answer(t, http.MethodGet, at+"/content/v1/kinds", http.Header{name: {value}}, nil)
			return status, code
		}
		for _, c := range []struct {
			name, header, value string
			status              int
			code                string
		}{
			{"a blocked client", "X-Forwarded-For", "203.0.113.7", http.StatusNotFound, "not_found"},
			{"another client", "X-Forwarded-For", "198.51.100.1", http.StatusOK, ""},
			{"a client's own claim is never chosen", "X-Forwarded-For", "198.51.100.1, 203.0.113.7", http.StatusNotFound, "not_found"},
			{"trusted hops are skipped", "X-Forwarded-For", "203.0.113.7, 127.0.0.5", http.StatusNotFound, "not_found"},
			{"Forwarded", "Forwarded", `for=203.0.113.7;proto=https`, http.StatusNotFound, "not_found"},
			{"Forwarded IPv6", "Forwarded", `for="[2001:db8::7]:443"`, http.StatusOK, ""},
			{"a malformed chain", "X-Forwarded-For", "203.0.113.7, not-an-address", http.StatusBadRequest, "invalid_request"},
		} {
			if status, code := kinds(t, base, c.header, c.value); status != c.status || code != c.code {
				t.Errorf("%s: %d %s, want %d %s", c.name, status, code, c.status, c.code)
			}
		}
		if status, code, _ := answer(t, http.MethodGet, base+"/content/v1/kinds", http.Header{"Forwarded": {"for=198.51.100.1"}, "X-Forwarded-For": {"198.51.100.1"}}, nil); status != http.StatusBadRequest || code != "invalid_request" {
			t.Errorf("both forwarding headers: %d %s", status, code)
		}
		// The embedded mount trusts no proxy: its peer, loopback, is the client.
		if status, code := kinds(t, a.server.URL, "X-Forwarded-For", "203.0.113.7"); status != http.StatusOK {
			t.Errorf("an untrusted peer chose its address: %d %s", status, code)
		}
	})
}

func TestAnonymousIPv6Prefix(t *testing.T) {
	w := newWorld(t, func(c *ck.Config) {
		c.TrustedProxies = loopbackProxies
		c.Interactions.Anonymous.Reactions = true
		c.Interactions.Limits.Reaction = []ck.Rate{{Count: 3, Per: time.Hour}}
		c.Interactions.Limits.AnonymousReaction = []ck.Rate{{Count: 2, Per: time.Hour}}
	})
	a := w.apps[0]
	one := publishedArticle(t, a, "IPv6 prefix one")
	two := publishedArticle(t, a, "IPv6 prefix two")
	t.Run("CK-J02-S41_an_IPv6_64_is_one_address_for_anonymous_limits", func(t *testing.T) {
		first, second, third, fourth := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
		like := func(t *testing.T, browser, ip, id string) content.ReactionCounts {
			t.Helper()
			got, err := browserAt(a, browser, ip).PostContentLike(t.Context(), id)
			must(t, err)
			return got
		}
		if got := like(t, first, "2001:db8:1:2::1", one.ID); got.Likes == nil || *got.Likes != 1 || got.Mine != 1 {
			t.Fatalf("first like: %+v", got)
		}
		// A browser's like is its own from any address.
		if got := like(t, first, "2001:db8:1:2:ffff::9", one.ID); got.Likes == nil || *got.Likes != 1 || got.Mine != 1 {
			t.Fatalf("a rotated address liked again: %+v", got)
		}
		if got := like(t, second, "2001:db8:1:2::5", one.ID); got.Likes == nil || *got.Likes != 2 {
			t.Fatalf("another browser in the /64: %+v", got)
		}
		// The reaction limit counts the /64: its fourth reaction is refused.
		if status, code, action := refusedLike(t, a, two.ID, third, "2001:db8:1:2::6"); status != http.StatusTooManyRequests || code != "rate_limited" || action != string(content.ActionReaction) {
			t.Fatalf("a fourth reaction from the /64: %d %s %s", status, code, action)
		}
		// So does the ballot limit: a third browser on one item from another
		// /64's addresses is refused, a fourth browser from IPv4 is not.
		like(t, third, "2001:db8:1:3::1", one.ID)
		like(t, fourth, "2001:db8:1:3::2", one.ID)
		if status, code, action := refusedLike(t, a, one.ID, uuid.NewString(), "2001:db8:1:3::3"); status != http.StatusTooManyRequests || code != "rate_limited" || action != string(content.ActionAnonymousReaction) {
			t.Fatalf("a third browser on one item from the /64: %d %s %s", status, code, action)
		}
		if got := like(t, uuid.NewString(), "192.0.2.1", one.ID); got.Likes == nil || *got.Likes != 5 {
			t.Fatalf("an IPv4 browser: %+v", got)
		}
	})
}

// panickingBody is a host BodySanitizer with a bug: it panics on a marked
// body.
type panickingBody struct{}

func (panickingBody) SanitizeHTML(_ context.Context, raw string) (string, error) {
	if strings.Contains(raw, "PANIC") {
		panic("host body processor bug")
	}
	return raw, nil
}

func TestFailureContainment(t *testing.T) {
	w := newWorld(t)
	a := w.apps[0]
	cfg, deps := a.cfg, a.deps
	cfg.Database.SkipMigrations = true
	deps.BodySanitizer = panickingBody{}
	engine, err := ck.New(t.Context(), cfg, deps)
	must(t, err)
	t.Cleanup(func() { must(t, engine.Close(context.Background())) })
	srv := mountEngine(t, engine)
	secret := staffKey(t, w, a)
	staff := ck.NewClient(srv.URL+"/content", &http.Client{Transport: bearerTransport{token: secret, base: http.DefaultTransport}})
	article := func(body string) catalog.ContentInput {
		return catalog.ContentInput{Kind: "article", Versions: []catalog.VersionInput{{Languages: []string{"en"}, Text: map[string]catalog.VersionText{"en": {Title: "Contained", Body: body}}}}}
	}
	t.Run("CK-J01-S11_a_panic_answers_500_over_HTTP_and_in_process_and_serving_continues", func(t *testing.T) {
		_, err := staff.PostContents(t.Context(), article("PANIC over HTTP"))
		requireError(t, err, http.StatusInternalServerError, "internal_error")
		raw, _ := json.Marshal(article("PANIC raw"))
		status, code, header := answer(t, http.MethodPost, srv.URL+"/content/v1/contents", http.Header{"Authorization": {"Bearer " + secret}, "Content-Type": {"application/json"}}, raw)
		if status != http.StatusInternalServerError || code != "internal_error" || header.Get("X-Content-Type-Options") != "nosniff" || header.Get("Content-Type") != "application/json" {
			t.Fatalf("raw panic answer: %d %s %v", status, code, header)
		}
		// The in-process client shares the host's goroutine: the panic is
		// its error, not the host's crash.
		_, err = engine.Client().PostContents(t.Context(), article("PANIC in process"))
		requireError(t, err, http.StatusInternalServerError, "internal_error")
		for _, c := range []*ck.Client{staff, engine.Client()} {
			item, err := c.PostContents(t.Context(), article("A well-formed body"))
			must(t, err)
			got, err := c.GetContent(t.Context(), item.ID, ck.GetContentQuery{})
			must(t, err)
			if got.ID != item.ID {
				t.Fatalf("serving after a panic: %+v", got)
			}
		}
	})
	t.Run("CK-J01-S11_an_empty_create_is_400", func(t *testing.T) {
		status, code, _ := answer(t, http.MethodPost, srv.URL+"/content/v1/contents", http.Header{"Authorization": {"Bearer " + secret}, "Content-Type": {"application/json"}}, nil)
		if status != http.StatusBadRequest || code != "invalid_request" {
			t.Fatalf("empty body: %d %s", status, code)
		}
		_, err := staff.PostContents(t.Context(), catalog.ContentInput{})
		requireError(t, err, http.StatusBadRequest, "invalid_request")
	})
}

func TestStartupRefusesUnsafeTransport(t *testing.T) {
	w := newWorld(t)
	a := w.apps[0]
	prepared := func() (ck.Config, ck.Deps) {
		cfg := a.cfg
		cfg.Database.SkipMigrations = true
		return cfg, a.deps
	}
	refused := func(t *testing.T, err error, want string) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("got %v, want an error naming %q", err, want)
		}
	}
	t.Run("CK-J01-S12_the_engine_refuses_shared_queues_plain_credentials_and_bad_proxies", func(t *testing.T) {
		for name, c := range map[string]struct {
			mutate func(*ck.Config)
			want   string
		}{
			"River in the catalog schema": {func(c *ck.Config) { c.Database.RiverSchema = c.Database.Schema }, "both schema"},
			"accounts in the River schema": {func(c *ck.Config) {
				c.Accounts = &ck.AccountsConfig{Schema: c.Database.Schema + "_river"}
			}, "both schema"},
			"an IPv4-mapped trusted proxy": {func(c *ck.Config) { c.TrustedProxies = []netip.Prefix{netip.MustParsePrefix("::ffff:10.0.0.0/104")} }, "IPv4-mapped"},
			"a ClickHouse CA without TLS":  {func(c *ck.Config) { c.ClickHouse.CAFile = "ca.pem" }, "needs TLS"},
		} {
			cfg, deps := prepared()
			c.mutate(&cfg)
			engine, err := ck.New(t.Context(), cfg, deps)
			if err == nil {
				must(t, engine.Close(context.Background()))
			}
			t.Run(name, func(t *testing.T) { refused(t, err, c.want) })
		}
		cfg, _ := prepared()
		cfg.Media = &ck.MediaConfig{Config: media.Config{BaseURL: "http://media.example"}}
		_, err := cfg.MediaRegistry()
		refused(t, err, "plain http")
		// A plain base off loopback sends nothing: the credential stays home.
		sent := false
		remote := ck.NewClient("http://contentkit.example/content", &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
			sent = true
			return nil, errors.New("sent")
		})})
		_, err = remote.GetKinds(t.Context())
		refused(t, err, "plain http")
		if sent {
			t.Fatal("a plain http client sent its request")
		}
	})
	authConfig := standaloneAuth(t, w)
	build := func(t *testing.T, mutate func(*server.Config)) error {
		cfg, _ := prepared()
		auth := authConfig
		h := *auth.HTTP
		auth.HTTP = &h
		sc := server.Config{Engine: cfg, Auth: auth, Authorization: &server.AuthorizationConfig{Issuer: authtest.Issuer, AppGroupID: cfg.Scope.AppID.String()}}
		mutate(&sc)
		s, err := server.New(t.Context(), sc, server.Deps{Postgres: w.pool})
		if err == nil {
			must(t, s.Close(context.Background()))
		}
		return err
	}
	t.Run("CK-J01-S12_the_server_refuses_plain_OpenRails_and_shared_schemas", func(t *testing.T) {
		refused(t, build(t, func(c *server.Config) {
			c.OpenRails = server.OpenRailsConfig{BaseURL: "http://openrails.example", APIKey: "merchant-key"}
		}), "plain http")
		refused(t, build(t, func(c *server.Config) { c.Auth.Database.Schema = c.Engine.Database.Schema }), "are both")
		refused(t, build(t, func(c *server.Config) { c.Auth.Database.RiverSchema = c.Engine.Database.Schema + "_river" }), "are both")
		refused(t, build(t, func(c *server.Config) { c.Auth.Database.RiverSchema = c.Engine.Database.Schema }), "are both")
		// AuthKit's tables and its River may share a schema: that is AuthKit's to allow.
		must(t, build(t, func(c *server.Config) { c.Auth.Database.RiverSchema = c.Auth.Database.Schema }))
		refused(t, build(t, func(c *server.Config) {
			c.OpenRails = server.OpenRailsConfig{BaseURL: "http://127.0.0.1:1", APIKey: "merchant-key"}
		}), "merchant_id")
		must(t, build(t, func(c *server.Config) {
			c.OpenRails = server.OpenRailsConfig{BaseURL: "http://127.0.0.1:1", MerchantID: billing.MerchantID(uuid.New()), APIKey: "merchant-key"}
		}))
	})
	t.Run("CK-J01-S15_the_server_gives_AuthKit_the_engine_proxies", func(t *testing.T) {
		proxies := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("173.245.48.0/20")}
		refused(t, build(t, func(c *server.Config) {
			c.Engine.TrustedProxies = proxies
			c.Auth.HTTP.DirectPeerIP = true
		}), "direct_peer_ip")
		refused(t, build(t, func(c *server.Config) { c.Auth.HTTP.TrustedProxies = []string{"10.0.0.0/8"} }), "differ")
		refused(t, build(t, func(c *server.Config) {
			c.Engine.TrustedProxies = proxies
			c.Auth.HTTP.TrustedProxies = []string{"192.168.0.0/16"}
		}), "differ")
		must(t, build(t, func(c *server.Config) { c.Engine.TrustedProxies = proxies }))
		must(t, build(t, func(c *server.Config) {
			c.Engine.TrustedProxies = proxies
			c.Auth.HTTP.TrustedProxies = []string{"10.0.0.0/8"}
			c.Auth.HTTP.CloudflareProxies = []string{"173.245.48.0/20"}
		}))
		must(t, build(t, func(c *server.Config) { c.Auth.HTTP.DirectPeerIP = true }))
	})
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestCatalogInputLimits(t *testing.T) {
	w := newWorld(t, func(cfg *ck.Config) {
		cfg.Content.EntityKinds["tag"] = kinds.EntityKind{Route: "tags", Creatable: true}
		cfg.Content.EntityKinds["series"] = kinds.EntityKind{Route: "series", Ordered: true}
		cfg.Content.Channels.Entities = []string{"tag"}
		k := cfg.Content.Kinds["gallery"]
		k.Attributes = map[string]kinds.Attribute{"note": {Type: "string"}}
		k.Entities = []string{"tag", "series"}
		cfg.Content.Kinds["gallery"] = k
	})
	a := w.apps[0]
	admin := a.engine.Client()
	creators := func(n int) *[]catalog.Creator {
		out := make([]catalog.Creator, n)
		for i := range out {
			out[i] = catalog.Creator{UserID: uuid.NewString(), Role: "author"}
		}
		return &out
	}
	versions := func(n int) []catalog.VersionInput {
		out := make([]catalog.VersionInput, n)
		for i := range out {
			out[i] = catalog.VersionInput{Languages: []string{"en"}}
		}
		return out
	}
	items := func() int {
		var n int
		must(t, w.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{w.schema, "content_items"}.Sanitize()).Scan(&n))
		return n
	}
	refused := func(t *testing.T, field string, write func(context.Context) error) {
		t.Helper()
		tx, err := w.pool.Begin(t.Context())
		must(t, err)
		defer tx.Rollback(context.Background())
		tables := []string{"content_items", "content_versions", "content_creators", "content_version_text", "content_segments",
			"content_entities", "content_entity_names", "content_entity_text", "content_memberships", "content_channel_entities"}
		for i, table := range tables {
			tables[i] = pgx.Identifier{w.schema, table}.Sanitize()
		}
		_, err = tx.Exec(t.Context(), "LOCK TABLE "+strings.Join(tables, ", ")+" IN ACCESS EXCLUSIVE MODE")
		must(t, err)
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		err = write(ctx)
		requireError(t, err, http.StatusBadRequest, "invalid_request")
		var got *ck.Error
		if !errors.As(err, &got) || !strings.Contains(got.Message, field) {
			t.Fatalf("got error %v; want message containing %q", err, field)
		}
	}
	t.Run("creators_at_most_50", func(t *testing.T) {
		ctx := t.Context()
		item, err := admin.PostContents(ctx, catalog.ContentInput{Kind: "gallery", Creators: creators(50), Versions: versions(1)})
		must(t, err)
		if len(item.Creators) != 50 {
			t.Fatalf("got %d creators; want 50", len(item.Creators))
		}
		before := items()
		refused(t, "creators", func(ctx context.Context) error {
			_, err := admin.PostContents(ctx, catalog.ContentInput{Kind: "gallery", Creators: creators(51), Versions: versions(1)})
			return err
		})
		if got := items(); got != before {
			t.Fatalf("refused create changed item count: %d -> %d", before, got)
		}
		refused(t, "creators", func(ctx context.Context) error {
			_, err := admin.PutContentCreators(ctx, item.ID, catalog.CreatorsInput{Creators: *creators(51)})
			return err
		})
		refused(t, "creators", func(ctx context.Context) error {
			_, err := admin.PatchContent(ctx, item.ID, catalog.ContentPatch{Creators: creators(51)})
			return err
		})
		item, err = admin.GetContent(ctx, item.ID, ck.GetContentQuery{})
		must(t, err)
		if len(item.Creators) != 50 {
			t.Fatalf("refused edits left %d creators; want 50", len(item.Creators))
		}
	})
	t.Run("versions_at_most_100_per_create", func(t *testing.T) {
		before := items()
		refused(t, "versions", func(ctx context.Context) error {
			_, err := admin.PostContents(ctx, catalog.ContentInput{Kind: "gallery", Versions: versions(101)})
			return err
		})
		if got := items(); got != before {
			t.Fatalf("refused create changed item count: %d -> %d", before, got)
		}
		item, err := admin.PostContents(t.Context(), catalog.ContentInput{Kind: "gallery", Versions: versions(100)})
		must(t, err)
		if len(item.Versions) != 100 {
			t.Fatalf("got %d versions; want 100", len(item.Versions))
		}
	})
	t.Run("sort_key_at_most_512", func(t *testing.T) {
		item, err := admin.PostContents(t.Context(), catalog.ContentInput{Kind: "gallery", Versions: versions(1)})
		must(t, err)
		refused(t, "sort_key", func(ctx context.Context) error {
			_, err := admin.PatchVersion(ctx, item.Versions[0].ID, catalog.VersionInput{Text: map[string]catalog.VersionText{"en": {Title: "Sorted", SortKey: strings.Repeat("s", 513)}}})
			return err
		})
		_, err = admin.PatchVersion(t.Context(), item.Versions[0].ID, catalog.VersionInput{Text: map[string]catalog.VersionText{"en": {Title: "Sorted", SortKey: strings.Repeat("s", 512)}}})
		must(t, err)
	})
	t.Run("string_attribute_at_most_10000", func(t *testing.T) {
		before := items()
		refused(t, "note", func(ctx context.Context) error {
			_, err := admin.PostContents(ctx, catalog.ContentInput{Kind: "gallery", Attributes: map[string]any{"note": strings.Repeat("n", 10001)}})
			return err
		})
		if got := items(); got != before {
			t.Fatalf("refused create changed item count: %d -> %d", before, got)
		}
		_, err := admin.PostContents(t.Context(), catalog.ContentInput{Kind: "gallery", Attributes: map[string]any{"note": strings.Repeat("n", 10000)}})
		must(t, err)
	})
	t.Run("segments_at_most_1000", func(t *testing.T) {
		item, err := admin.PostContents(t.Context(), catalog.ContentInput{Kind: "gallery", Versions: versions(1)})
		must(t, err)
		segments := make([]catalog.SegmentInput, 1001)
		for i := range segments {
			segments[i] = catalog.SegmentInput{StartPage: fmt.Sprintf("p%d.png", i)}
		}
		refused(t, "segments", func(ctx context.Context) error {
			_, err := admin.PutVersionSegments(ctx, item.Versions[0].ID, catalog.SegmentsInput{Segments: segments})
			return err
		})
	})
	names := func(n int) []entities.Name {
		out := []entities.Name{{Language: "en", Kind: entities.NameCanonical, Name: "Limited"}}
		for i := 1; i < n; i++ {
			out = append(out, entities.Name{Language: "en", Kind: entities.NameAlias, Name: fmt.Sprintf("Alias %d", i)})
		}
		return out
	}
	tags := func(prefix string, n int) []entities.EntityInput {
		out := make([]entities.EntityInput, n)
		for i := range out {
			out[i] = entities.EntityInput{Kind: "tag", Slug: fmt.Sprintf("%s-%d", prefix, i), Names: []entities.Name{{Language: "en", Kind: entities.NameCanonical, Name: fmt.Sprintf("%s %d", prefix, i)}}}
		}
		return out
	}
	memberships := func(n int) []entities.Membership {
		out := make([]entities.Membership, n)
		for i := range out {
			out[i] = entities.Membership{EntityID: entities.EntityID(contentref.NewID())}
		}
		return out
	}
	t.Run("names_at_most_100_per_entity", func(t *testing.T) {
		refused(t, "names", func(ctx context.Context) error {
			_, err := admin.PostEntities(ctx, []entities.EntityInput{{Kind: "tag", Slug: "too-many-names", Names: names(101)}})
			return err
		})
		made, err := admin.PostEntities(t.Context(), []entities.EntityInput{{Kind: "tag", Slug: "most-names", Names: names(100)}})
		must(t, err)
		id := string(made[0].ID)
		refused(t, "names", func(ctx context.Context) error {
			_, err := admin.PutEntityNames(ctx, id, names(101))
			return err
		})
		refused(t, "names", func(ctx context.Context) error {
			_, err := admin.PostEntityNames(ctx, id, names(101))
			return err
		})
		refused(t, "names", func(ctx context.Context) error {
			_, err := admin.PatchEntity(ctx, id, entities.EntityUpdate{Names: names(101)})
			return err
		})
	})
	t.Run("entities_at_most_100_per_create", func(t *testing.T) {
		refused(t, "entities", func(ctx context.Context) error {
			_, err := admin.PostEntities(ctx, tags("over", 101))
			return err
		})
		made, err := admin.PostEntities(t.Context(), tags("full", 100))
		must(t, err)
		if len(made) != 100 {
			t.Fatalf("got %d entities; want 100", len(made))
		}
	})
	t.Run("created_names_at_most_50_per_request", func(t *testing.T) {
		item, err := admin.PostContents(t.Context(), catalog.ContentInput{Kind: "gallery", Versions: versions(1)})
		must(t, err)
		create := func(n int) []entities.NewEntity {
			out := make([]entities.NewEntity, n)
			for i := range out {
				out[i] = entities.NewEntity{Kind: "tag", Name: fmt.Sprintf("Linked %d", i)}
			}
			return out
		}
		refused(t, "create", func(ctx context.Context) error {
			_, err := admin.PutContentEntities(ctx, item.ID, entities.ContentEntities{Memberships: []entities.Membership{}, Create: create(51)}, ck.PutContentEntitiesQuery{})
			return err
		})
		linked, err := admin.PutContentEntities(t.Context(), item.ID, entities.ContentEntities{Memberships: []entities.Membership{}, Create: create(50)}, ck.PutContentEntitiesQuery{})
		must(t, err)
		if len(linked.Memberships) != 50 {
			t.Fatalf("got %d memberships; want 50", len(linked.Memberships))
		}
	})
	t.Run("memberships_at_most_1000_per_request", func(t *testing.T) {
		item, err := admin.PostContents(t.Context(), catalog.ContentInput{Kind: "gallery", Versions: versions(1)})
		must(t, err)
		made, err := admin.PostEntities(t.Context(), []entities.EntityInput{{Kind: "series", Slug: "limited", Names: names(1)}})
		must(t, err)
		series := string(made[0].ID)
		refused(t, "memberships", func(ctx context.Context) error {
			_, err := admin.PutContentEntities(ctx, item.ID, entities.ContentEntities{Memberships: memberships(1001)}, ck.PutContentEntitiesQuery{})
			return err
		})
		members := make([]entities.Membership, 1001)
		refs := make([]entities.MemberRef, 1001)
		for i := range members {
			members[i] = entities.Membership{ContentID: contentref.NewID()}
			refs[i] = entities.MemberRef{ContentID: members[i].ContentID}
		}
		refused(t, "memberships", func(ctx context.Context) error {
			_, err := admin.PostEntityMembers(ctx, series, members)
			return err
		})
		refused(t, "memberships", func(ctx context.Context) error {
			_, err := admin.DeleteEntityMembers(ctx, series, members)
			return err
		})
		refused(t, "members", func(ctx context.Context) error {
			_, err := admin.PutEntityMembersOrder(ctx, series, entities.Order{Members: refs})
			return err
		})
	})
	t.Run("channel_entities_at_most_100", func(t *testing.T) {
		owner := authtest.NewUser(t, a.tenant)
		owner.TOTP = authtest.EnrollTOTP(t, a.tenant, owner)
		authtest.GrantRole(t, w.tenant[0], a.group, iam.UserSubject(owner.ID), w.contributor)
		client := a.client(authtest.SignIn(t, a.tenant, owner).AccessToken)
		channel, err := client.PostChannels(t.Context(), channels.Input{Slug: "limited", Names: names(1)})
		must(t, err)
		made, err := admin.PostEntities(t.Context(), tags("described", 100))
		must(t, err)
		ids := make([]string, 0, 101)
		for _, e := range made {
			ids = append(ids, string(e.ID))
		}
		refused(t, "", func(ctx context.Context) error {
			return client.PutChannelEntities(ctx, channel.ID, append(ids, contentref.NewID()))
		})
		must(t, client.PutChannelEntities(t.Context(), channel.ID, ids))
	})
}

func TestCatalogBadInputIsNotAServerError(t *testing.T) {
	w := newWorld(t, func(cfg *ck.Config) {
		cfg.Content.EntityKinds["tag"] = kinds.EntityKind{Route: "tags", Creatable: true}
		cfg.Content.EntityKinds["series"] = kinds.EntityKind{Route: "series", Ordered: true}
		cfg.Content.Channels.Entities = []string{"tag"}
		k := cfg.Content.Kinds["gallery"]
		k.Entities = []string{"tag", "series"}
		cfg.Content.Kinds["gallery"] = k
	})
	a := w.apps[0]
	base := a.server.URL + "/content"
	secret := staffKey(t, w, a)
	admin := a.engine.Client()
	gallery := func(title string) catalog.Content {
		item, err := admin.PostContents(t.Context(), catalog.ContentInput{Kind: "gallery", Versions: []catalog.VersionInput{{Languages: []string{"en"}, Text: map[string]catalog.VersionText{"en": {Title: title}}}}})
		must(t, err)
		return item
	}
	item, last := gallery("Boundary"), gallery("After the last position")
	version := item.Versions[0].ID
	made, err := admin.PostEntities(t.Context(), []entities.EntityInput{
		{Kind: "tag", Slug: "boundary", Names: []entities.Name{{Language: "en", Kind: entities.NameCanonical, Name: "Boundary"}}},
		{Kind: "series", Slug: "boundary", Names: []entities.Name{{Language: "en", Kind: entities.NameCanonical, Name: "Boundary"}}},
	})
	must(t, err)
	tag, series := string(made[0].ID), string(made[1].ID)
	_, err = admin.PostEntityMembers(t.Context(), series, []entities.Membership{{ContentID: item.ID, Position: new(math.MaxInt32)}})
	must(t, err)
	owner := authtest.NewUser(t, a.tenant)
	owner.TOTP = authtest.EnrollTOTP(t, a.tenant, owner)
	authtest.GrantRole(t, w.tenant[0], a.group, iam.UserSubject(owner.ID), w.contributor)
	channel, err := a.client(authtest.SignIn(t, a.tenant, owner).AccessToken).PostChannels(t.Context(), channels.Input{Slug: "boundary", Names: []entities.Name{{Language: "en", Kind: entities.NameCanonical, Name: "Boundary"}}})
	must(t, err)
	for _, c := range []struct {
		name, method, path string
		staff              bool
		body               string
		status             int
		code               string
	}{
		{"anonymous_nul_content_id", http.MethodGet, "/contents/%00", false, "", http.StatusNotFound, "not_found"},
		{"anonymous_invalid_utf8_content_id", http.MethodGet, "/contents/%FF", false, "", http.StatusNotFound, "not_found"},
		{"nul_content_id_on_edit", http.MethodPatch, "/contents/%00zz", true, `{}`, http.StatusNotFound, "not_found"},
		{"nul_version_id_on_edit", http.MethodPatch, "/versions/%00", true, `{}`, http.StatusNotFound, "not_found"},
		{"nul_manage_text", http.MethodGet, "/manage?q=%00", true, "", http.StatusBadRequest, "invalid_request"},
		{"invalid_utf8_manage_channel", http.MethodGet, "/manage?channel_id=%FF", true, "", http.StatusBadRequest, "invalid_request"},
		{"nul_manage_channel", http.MethodGet, "/manage?channel_id=%00", true, "", http.StatusBadRequest, "invalid_request"},
		{"nul_manage_count_text", http.MethodGet, "/manage/gallery/count?q=%00", true, "", http.StatusBadRequest, "invalid_request"},
		{"nul_title", http.MethodPost, "/contents", true, `{"kind":"gallery","versions":[{"languages":["en"],"text":{"en":{"title":"a\u0000b"}}}]}`, http.StatusBadRequest, "invalid_request"},
		{"nul_creator", http.MethodPost, "/contents", true, `{"kind":"gallery","creators":[{"user_id":"a\u0000b","role":"author"}]}`, http.StatusBadRequest, "invalid_request"},
		{"nul_label", http.MethodPatch, "/versions/" + version, true, `{"label":"a\u0000b"}`, http.StatusBadRequest, "invalid_request"},
		{"ordinal_above_int32", http.MethodPatch, "/versions/" + version, true, `{"ordinal":2147483648}`, http.StatusBadRequest, "invalid_request"},
		{"ordinal_below_int32", http.MethodPatch, "/versions/" + version, true, `{"ordinal":-2147483649}`, http.StatusBadRequest, "invalid_request"},
		{"ordinal_at_int32_max", http.MethodPatch, "/versions/" + version, true, `{"ordinal":2147483647}`, http.StatusOK, ""},
		{"anonymous_nul_entity_slug", http.MethodGet, "/entities?kind=tag&slug=a%00b", false, "", http.StatusBadRequest, "invalid_request"},
		{"anonymous_invalid_utf8_entity_language", http.MethodGet, "/entities?kind=tag&language=%FF", false, "", http.StatusBadRequest, "invalid_request"},
		{"anonymous_nul_entity_id", http.MethodGet, "/entities/%00", false, "", http.StatusNotFound, "not_found"},
		{"anonymous_invalid_utf8_entity_id", http.MethodGet, "/entities/%FF", false, "", http.StatusNotFound, "not_found"},
		{"nul_manage_entities_text", http.MethodGet, "/manage/entities?q=%00", true, "", http.StatusBadRequest, "invalid_request"},
		{"nul_entity_match_name", http.MethodGet, "/manage/entities/match?kind=tag&name=a%00b", true, "", http.StatusBadRequest, "invalid_request"},
		{"nul_managed_entity_id", http.MethodGet, "/manage/entities/%00", true, "", http.StatusNotFound, "not_found"},
		{"nul_entity_id_on_edit", http.MethodPatch, "/entities/%00", true, `{}`, http.StatusNotFound, "not_found"},
		{"nul_entity_slug", http.MethodPost, "/entities", true, `[{"kind":"tag","slug":"a\u0000b","names":[{"language":"en","kind":"name","name":"Slug"}]}]`, http.StatusBadRequest, "invalid_request"},
		{"nul_entity_name", http.MethodPost, "/entities", true, `[{"kind":"tag","slug":"nul-name","names":[{"language":"en","kind":"name","name":"a\u0000b"}]}]`, http.StatusBadRequest, "invalid_request"},
		{"nul_entity_language", http.MethodPost, "/entities", true, `[{"kind":"tag","slug":"nul-language","names":[{"language":"e\u0000n","kind":"name","name":"Language"}]}]`, http.StatusBadRequest, "invalid_request"},
		{"nul_entity_description", http.MethodPatch, "/entities/" + tag, true, `{"text":[{"language":"en","description":"a\u0000b"}]}`, http.StatusBadRequest, "invalid_request"},
		{"nul_entity_sort_key", http.MethodPatch, "/entities/" + tag, true, `{"text":[{"language":"en","sort_key":"a\u0000b"}]}`, http.StatusBadRequest, "invalid_request"},
		{"nul_added_entity_name", http.MethodPost, "/entities/" + tag + "/names", true, `[{"language":"en","name":"a\u0000b"}]`, http.StatusBadRequest, "invalid_request"},
		{"nul_entity_id_on_members", http.MethodPost, "/entities/%00/members", true, `[]`, http.StatusNotFound, "not_found"},
		{"position_above_int32", http.MethodPost, "/entities/" + series + "/members", true, `[{"content_id":"` + last.ID + `","position":2147483648}]`, http.StatusBadRequest, "invalid_request"},
		{"append_after_int32_max", http.MethodPost, "/entities/" + series + "/members", true, `[{"content_id":"` + last.ID + `"}]`, http.StatusBadRequest, "invalid_request"},
		{"nul_content_id_on_entities", http.MethodGet, "/contents/%00/entities", true, "", http.StatusNotFound, "not_found"},
		{"nul_content_id_on_entity_edit", http.MethodPut, "/contents/%00/entities", true, `{"memberships":[]}`, http.StatusNotFound, "not_found"},
		{"nul_version_id_on_entity_edit", http.MethodPut, "/versions/%00/entities", true, `{"memberships":[]}`, http.StatusNotFound, "not_found"},
		{"nul_created_name", http.MethodPut, "/contents/" + item.ID + "/entities", true, `{"memberships":[],"create":[{"kind":"tag","name":"a\u0000b"}]}`, http.StatusBadRequest, "invalid_request"},
		{"anonymous_nul_channel_slug", http.MethodGet, "/channels?slug=a%00b", false, "", http.StatusBadRequest, "invalid_request"},
		{"anonymous_nul_channel_text", http.MethodGet, "/channels?q=%00", false, "", http.StatusBadRequest, "invalid_request"},
		{"anonymous_nul_channel_id", http.MethodGet, "/channels/%00", false, "", http.StatusNotFound, "not_found"},
		{"anonymous_nul_channel_id_on_metadata", http.MethodGet, "/channels/%00/entities", false, "", http.StatusNotFound, "not_found"},
		{"nul_channel_id_on_edit", http.MethodPatch, "/channels/%00", true, `{}`, http.StatusNotFound, "not_found"},
		{"nul_channel_name", http.MethodPatch, "/channels/" + channel.ID, true, `{"names":[{"language":"en","kind":"name","name":"a\u0000b"}]}`, http.StatusBadRequest, "invalid_request"},
	} {
		t.Run(c.name, func(t *testing.T) {
			header := http.Header{"Content-Type": {"application/json"}}
			if c.staff {
				header.Set("Authorization", "Bearer "+secret)
			}
			status, code, _ := answer(t, c.method, base+"/v1"+c.path, header, []byte(c.body))
			if status != c.status || status >= 400 && code != c.code {
				t.Fatalf("got %d %q; want %d %q", status, code, c.status, c.code)
			}
		})
	}
}
