package mediastore

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/open-rails/authkit/auth"
	"github.com/open-rails/contentkit/access"
	"github.com/open-rails/contentkit/internal/gate"
	"github.com/open-rails/contentkit/media"
)

func TestProgressLimiterPerActorAndGlobalCaps(t *testing.T) {
	lim := newProgressLimiter(maxProgressStreamsPerActor, maxProgressStreamsGlobal)

	// One actor can open up to maxProgressStreamsPerActor concurrent streams.
	releases := make([]func(), 0, maxProgressStreamsPerActor)
	for i := range maxProgressStreamsPerActor {
		rel, ok := lim.acquire("a:actor-1")
		if !ok {
			t.Fatalf("acquire %d for actor-1 failed", i)
		}
		releases = append(releases, rel)
	}
	if _, ok := lim.acquire("a:actor-1"); ok {
		t.Fatal("expected actor-1 past per-actor cap to be rejected")
	}

	// Another actor can still acquire.
	relOther, ok := lim.acquire("a:actor-2")
	if !ok {
		t.Fatal("expected actor-2 to acquire while actor-1 is at cap")
	}
	relOther()

	// Releasing one slot for actor-1 frees capacity (and double-release is a no-op).
	releases[0]()
	releases[0]()
	relAgain, ok := lim.acquire("a:actor-1")
	if !ok {
		t.Fatal("expected actor-1 to acquire after releasing a slot")
	}
	relAgain()
	for _, rel := range releases[1:] {
		rel()
	}

	// Global cap across many actors.
	small := newProgressLimiter(2, 5)
	var all []func()
	for i := range 5 {
		rel, ok := small.acquire(fmt.Sprintf("a:u-%d", i))
		if !ok {
			t.Fatalf("global acquire %d failed", i)
		}
		all = append(all, rel)
	}
	if _, ok := small.acquire("a:u-overflow"); ok {
		t.Fatal("expected global cap overflow to be rejected")
	}
	all[0]()
	rel, ok := small.acquire("a:u-overflow")
	if !ok {
		t.Fatal("expected acquire after global release to succeed")
	}
	rel()
	for _, r := range all[1:] {
		r()
	}
}

type readLimitAuth struct {
	kind         auth.SubjectKind
	credential   auth.CredentialKind
	avatarWriter bool
}

func (a readLimitAuth) Authenticate(*http.Request) (auth.Verified, error) { return a, nil }

func (a readLimitAuth) Identity() auth.Identity {
	return auth.Identity{Issuer: "https://auth.example", Subject: "viewer", SubjectKind: a.kind, Credential: auth.Credential{Kind: a.credential}}
}

func (a readLimitAuth) ResolveScopedActor(_ context.Context, v auth.Verified) (gate.ScopedActor, error) {
	sub := v.Identity().Subject
	var acct string
	if v.Identity().SubjectKind == auth.SubjectUser {
		acct = sub
	}
	return gate.ScopedActor{ActorID: sub, AccountID: acct}, nil
}

func (a readLimitAuth) Authorize(_ context.Context, _ auth.Verified, _, perm string) (bool, error) {
	return a.avatarWriter && perm == access.AvatarsWrite.String(), nil
}

func TestReadLimiterAvatarForwarder(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	r := &Reader{reg: &Registry{cfg: media.Config{Avatars: media.Avatars{Kind: "user"}}}}
	for _, tc := range []struct {
		name, path string
		auth       readLimitAuth
		second     int
	}{
		{"forwarder", "/user/id", readLimitAuth{auth.SubjectApplication, auth.CredentialAPIKey, true}, http.StatusNotFound},
		{"forwarder reading other media", "/article/id", readLimitAuth{auth.SubjectApplication, auth.CredentialAPIKey, true}, http.StatusTooManyRequests},
		{"API key without avatar permission", "/user/id", readLimitAuth{auth.SubjectApplication, auth.CredentialAPIKey, false}, http.StatusTooManyRequests},
		{"application token with avatar permission", "/user/id", readLimitAuth{auth.SubjectApplication, auth.CredentialAccessToken, true}, http.StatusTooManyRequests},
		{"staff avatar writer", "/user/id", readLimitAuth{auth.SubjectUser, auth.CredentialSession, true}, http.StatusTooManyRequests},
		{"viewer", "/user/id", readLimitAuth{auth.SubjectUser, auth.CredentialSession, false}, http.StatusTooManyRequests},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := r.Handler(HandlerOptions{Auth: tc.auth, Logger: log, Limit: RateLimit{Burst: 1, PerSecond: 0.01}})
			for _, want := range []int{http.StatusNotFound, tc.second} {
				w := httptest.NewRecorder()
				h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, tc.path, nil))
				if w.Code != want {
					t.Fatalf("status = %d, want %d (body: %s)", w.Code, want, w.Body.String())
				}
			}
		})
	}
}
