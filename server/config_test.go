package server

import (
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-rails/authkit"

	contentkit "github.com/open-rails/contentkit"
)

func TestLoadTransport(t *testing.T) {
	c, err := Load([]byte(`
engine:
  trusted_proxies: [10.0.0.0/8, "fd00::/8"]
read_timeout: 30s
idle_timeout: 2m
`), func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	want := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("fd00::/8")}
	if !slices.Equal(c.Engine.TrustedProxies, want) ||
		c.ReadTimeout != 30*time.Second || c.IdleTimeout != 2*time.Minute {
		t.Fatalf("loaded %+v", c)
	}
	if _, err := Load([]byte("engine: {trusted_proxies: [not-a-prefix]}"), func(string) string { return "" }); err == nil {
		t.Fatal("a malformed prefix loaded")
	}
}

func TestLoadRefusesRetiredConfigAndEnv(t *testing.T) {
	for _, tc := range []struct {
		name string
		yaml string
		want string
	}{
		{"engine.clickhouse", "engine:\n  clickhouse: {addr: clickhouse:9000}\n", "user-intelligence"},
		{"top-level clickhouse", "clickhouse: {addr: clickhouse:9000}\n", "user-intelligence"},
		{"engine.anonymous_retention", "engine:\n  anonymous_retention: 24h\n", "user-intelligence"},
		{"engine.interactions.feedback", "engine:\n  interactions:\n    feedback: {}\n", "user-intelligence"},
		{"engine.interactions.anonymous.reactions", "engine:\n  interactions:\n    anonymous: {reactions: true}\n", "user-intelligence"},
		{"engine.interactions.anonymous.votes", "engine:\n  interactions:\n    anonymous: {votes: true}\n", "user-intelligence"},
		{"engine.interactions.limits.poll_vote", "engine:\n  interactions:\n    limits: {poll_vote: []}\n", "user-intelligence"},
		{"engine.interactions.limits.anonymous_reaction", "engine:\n  interactions:\n    limits: {anonymous_reaction: []}\n", "user-intelligence"},
		{"users_issuer", "users_issuer: https://accounts.example.test\n", "authorization.issuer"},
		{"authorization.app_group_id", "authorization:\n  issuer: https://accounts.example.test\n  app_group_id: 22222222-2222-4222-8222-222222222222\n", "engine.scope.app_id"},
		{"authorization.tenant_group_id", "authorization:\n  issuer: https://accounts.example.test\n  tenant_group_id: 11111111-1111-4111-8111-111111111111\n", "engine.scope.tenant_id"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Load([]byte(tc.yaml), func(string) string { return "" })
			if err == nil {
				t.Fatalf("retired config %s was silently accepted", tc.name)
			}
			if !strings.Contains(err.Error(), "retired key") || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("retired config %s error = %q, want retired key referencing %q", tc.name, err.Error(), tc.want)
			}
		})
	}
	_, err := Load([]byte("engine: {}\n"), func(k string) string {
		if k == "CONTENTKIT_CLICKHOUSE_PASSWORD" {
			return "secret"
		}
		return ""
	})
	if err == nil || !strings.Contains(err.Error(), "CONTENTKIT_CLICKHOUSE_PASSWORD") || !strings.Contains(err.Error(), "user-intelligence") {
		t.Fatalf("retired env var error = %v, want explicit refusal pointing to user-intelligence", err)
	}
}

func TestLoadAuthAndBilling(t *testing.T) {
	const merchant = "0195f0c4-7a3e-7d2b-9c1a-3f4e5d6c7b8a"
	c, err := Load([]byte(`
auth:
  issuer: https://contentkit.example.test
  resource: {id: https://contentkit.example.test}
auth_keys: /vault/auth
openrails: {base_url: https://openrails.example, merchant_id: `+merchant+`}
`), func(v string) string {
		if v == "CONTENTKIT_OPENRAILS_API_KEY" {
			return "merchant-key"
		}
		return ""
	})
	if err != nil {
		t.Fatal(err)
	}
	if c.Auth.Issuer != "https://contentkit.example.test" || c.Auth.Resource.ID != "https://contentkit.example.test" || c.AuthKeys != "/vault/auth" ||
		c.OpenRails.MerchantID.String() != merchant || c.OpenRails.APIKey != "merchant-key" {
		t.Fatalf("loaded %+v", c)
	}
	for _, removed := range []string{"auth: {token: {issuer: https://contentkit.example.test}}", "auth: {keys: {path: /vault/auth}}",
		"openrails: {merchant_id: not-a-uuid}"} {
		if _, err := Load([]byte(removed), func(string) string { return "" }); err == nil {
			t.Errorf("%s loaded", removed)
		}
	}
}

func TestSecureEndpoint(t *testing.T) {
	for raw, ok := range map[string]bool{"https://openrails.example": true, "http://127.0.0.1:8080": true, "http://localhost": true, "http://[::1]:1": true,
		"http://openrails.example": false, "ftp://openrails.example": false, "openrails.example": false} {
		if err := contentkit.SecureEndpoint(raw); (err == nil) != ok {
			t.Errorf("SecureEndpoint(%q) = %v", raw, err)
		}
	}
}

func TestAuthClientIP(t *testing.T) {
	proxies := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("173.245.48.0/20")}
	var h authkit.HTTPConfig
	if err := authClientIP(&h, nil); err != nil || !h.DirectPeerIP || len(h.TrustedProxies) != 0 {
		t.Fatalf("no proxy is the direct peer: %+v, %v", h, err)
	}
	h = authkit.HTTPConfig{}
	if err := authClientIP(&h, proxies); err != nil || h.DirectPeerIP || !slices.Equal(h.TrustedProxies, []string{"10.0.0.0/8", "173.245.48.0/20"}) {
		t.Fatalf("the engine's proxies are AuthKit's: %+v, %v", h, err)
	}
	h = authkit.HTTPConfig{TrustedProxies: []string{"10.0.0.0/8"}, CloudflareProxies: []string{"173.245.48.0/20"}}
	if err := authClientIP(&h, proxies); err != nil {
		t.Fatalf("a Cloudflare split of the same proxies is one posture: %v", err)
	}
	for name, c := range map[string]struct {
		h       authkit.HTTPConfig
		trusted []netip.Prefix
	}{
		"direct peer beside engine proxies":  {authkit.HTTPConfig{DirectPeerIP: true}, proxies},
		"direct peer beside its own proxies": {authkit.HTTPConfig{DirectPeerIP: true, TrustedProxies: []string{"10.0.0.0/8"}}, nil},
		"proxies the engine lacks":           {authkit.HTTPConfig{TrustedProxies: []string{"10.0.0.0/8"}}, nil},
		"other proxies":                      {authkit.HTTPConfig{TrustedProxies: []string{"192.168.0.0/16"}}, proxies},
		"a malformed proxy":                  {authkit.HTTPConfig{TrustedProxies: []string{"10.0.0.0"}}, proxies},
	} {
		if err := authClientIP(&c.h, c.trusted); err == nil {
			t.Errorf("%s: want refused", name)
		}
	}
}

func TestDistinctSchemas(t *testing.T) {
	engine := contentkit.Config{Scope: &contentkit.Scope{TenantID: contentkit.NewTenantID(), AppID: contentkit.NewAppID()}, Database: contentkit.DatabaseConfig{Schema: "site"}}
	for _, ok := range []authkit.DatabaseConfig{{Schema: "auth", RiverSchema: "auth_river"}, {Schema: "auth", RiverSchema: "auth"}} {
		if err := distinctSchemas(engine, ok); err != nil {
			t.Errorf("%+v: %v", ok, err)
		}
	}
	for _, bad := range []authkit.DatabaseConfig{{Schema: "site", RiverSchema: "auth_river"}, {Schema: "auth", RiverSchema: "site_river"},
		{Schema: "auth", RiverSchema: "site"}, {Schema: "contentkit_accounts", RiverSchema: "auth"}} {
		if err := distinctSchemas(engine, bad); err == nil {
			t.Errorf("%+v accepted", bad)
		}
	}
}

func TestLoadAvatarsKey(t *testing.T) {
	c, err := Load([]byte(`
engine:
  accounts:
    avatars:
      primary: https://primary.example/api
`), func(v string) string {
		if v == "CONTENTKIT_AVATARS_KEY" {
			return "avatars-primary-secret"
		}
		return ""
	})
	if err != nil {
		t.Fatal(err)
	}
	if c.Engine.Accounts == nil || c.Engine.Accounts.Avatars == nil || c.Engine.Accounts.Avatars.Key != "avatars-primary-secret" {
		t.Fatalf("CONTENTKIT_AVATARS_KEY did not populate Accounts.Avatars.Key: %+v", c.Engine.Accounts)
	}
	// When avatars are not configured, CONTENTKIT_AVATARS_KEY is safely ignored.
	c, err = Load([]byte("engine: {}"), func(v string) string {
		if v == "CONTENTKIT_AVATARS_KEY" {
			return "avatars-primary-secret"
		}
		return ""
	})
	if err != nil || c.Engine.Accounts != nil {
		t.Fatalf("unexpected accounts created: %+v, %v", c.Engine.Accounts, err)
	}
}
