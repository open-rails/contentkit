package mediastore

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/open-rails/authkit/auth"
	"github.com/open-rails/contentkit/access"
	"github.com/open-rails/contentkit/internal/gate"
	media "github.com/open-rails/contentkit/media"
	"github.com/open-rails/contentkit/media/layout"
	"github.com/open-rails/contentkit/media/token"
)

func TestHostMatchesCookieDomain(t *testing.T) {
	cases := []struct {
		reqHost      string
		cookieDomain string
		want         bool
	}{
		{"", ".hanime.media", true},
		{"hanime.media", "hanime.media", true},
		{"hanime.media", ".hanime.media", true},
		{"hanime.media:443", ".hanime.media", true},
		{"www.hanime.media", ".hanime.media", true},
		{"WWW.HANIME.MEDIA.", "hanime.media", true},
		{"zerohentai.com", ".hanime.media", false},
		{"www.zerohentai.com", ".hanime.media", false},
		{"hmovie-moe.us", ".hanime.media", false},
		{"evilhanime.media", ".hanime.media", false},
		{"hanime.media.evil.com", ".hanime.media", false},
		{"localhost:2053", "localhost", true},
	}
	for _, tc := range cases {
		if got := hostMatchesCookieDomain(tc.reqHost, tc.cookieDomain); got != tc.want {
			t.Errorf("hostMatchesCookieDomain(%q, %q) = %v, want %v", tc.reqHost, tc.cookieDomain, got, tc.want)
		}
	}
}

func TestGrantCookieFallbackForForeignHost(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	key, err := token.ParseKey("k1:MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=")
	if err != nil {
		t.Fatalf("parse key: %v", err)
	}
	ring, err := token.NewRing(key, nil)
	if err != nil {
		t.Fatalf("NewRing: %v", err)
	}
	const (
		tenantID = "00000000-0000-4000-8000-000000000001"
		appID    = "00000000-0000-4000-8000-000000000002"
	)
	reg, err := NewRegistry(media.Config{
		Scope:   layout.Scope{TenantID: tenantID, AppID: appID},
		BaseURL: "https://media.hanime.media",
		Kinds: []media.Kind{{
			Name: "video",
			Uploads: []media.Upload{{
				Path:     "page",
				Types:    []string{"image/png"},
				MaxBytes: 1 << 20,
			}},
			Private: []media.Private{{
				Name:  "hls",
				From:  "page",
				To:    "hls/page.webp",
				Image: &media.Image{Width: 800, Quality: 80},
			}},
		}},
	}, Hooks{})
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	ref, err := reg.Ref("video", "01900000-0000-7000-8000-000000000001")
	if err != nil {
		t.Fatalf("reg.Ref: %v", err)
	}
	item, err := reg.Item(ref)
	if err != nil {
		t.Fatalf("reg.Item: %v", err)
	}
	r := &Reader{
		o: ReaderOptions{
			Delivery: media.Delivery{
				Mode:         media.DeliverCookie,
				CookieDomain: ".hanime.media",
				Keys:         ring,
			},
			Now: func() time.Time { return now },
		},
		reg:    reg,
		ring:   ring,
		bucket: "media",
		base:   "https://media.hanime.media",
	}
	file := media.File{
		Path:   "hls/page.webp",
		Preset: "hls",
		From:   "page.png",
		Blob:   layout.AreaPrivate + "/" + strings.Repeat("a", 64),
	}
	upload := media.File{
		Path: "page.png",
		Blob: layout.AreaInternal + "/" + strings.Repeat("b", 64),
	}
	manifest := &Manifest{Files: []media.File{upload, file}}
	makeGrant := func(host string) *Grant {
		actor := access.Actor{ID: "u1", Kind: auth.SubjectUser}
		ctx := context.Background()
		if host != "" {
			ctx = gate.WithDirectRequest(ctx, host, actor)
		}
		return &Grant{
			Item:     item,
			Manifest: manifest,
			Expires:  now.Add(time.Hour),
			item:     "signed-item-token",
			actor:    actor,
			ctx:      ctx,
			r:        r,
		}
	}

	t.Run("same cookie domain uses cookie and omits query token", func(t *testing.T) {
		g := makeGrant("www.hanime.media")
		if c := g.Cookie(); c == nil {
			t.Fatalf("expected item cookie on matching host")
		}
		u, err := g.URL(file, false)
		if err != nil {
			t.Fatalf("URL: %v", err)
		}
		if strings.Contains(u, "t=") {
			t.Fatalf("expected plain URL in cookie mode, got %q", u)
		}
	})

	t.Run("alternate brand host falls back to signed token URL with no cookie", func(t *testing.T) {
		g := makeGrant("zerohentai.com")
		if c := g.Cookie(); c != nil {
			t.Fatalf("expected nil cookie on foreign host, got %+v", c)
		}
		u, err := g.URL(file, false)
		if err != nil {
			t.Fatalf("URL: %v", err)
		}
		if !strings.Contains(u, "t=signed-item-token") {
			t.Fatalf("expected signed token URL on foreign host, got %q", u)
		}
	})

	t.Run("in-process call without request host keeps cookie mode", func(t *testing.T) {
		g := makeGrant("")
		if c := g.Cookie(); c == nil {
			t.Fatalf("expected item cookie when request host is empty")
		}
	})
}
