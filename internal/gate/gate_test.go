package gate

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/open-rails/authkit/auth"
	"github.com/open-rails/contentkit/access"
	"github.com/open-rails/contentkit/internal/httpapi"
)

type spyGateAuth struct {
	withReqCalls   atomic.Int32
	resolveCalls   atomic.Int32
	batchCalls     atomic.Int32
	batchItemCount atomic.Int32
	headerCalls    atomic.Int32
	allowed        map[ScopedCheck]bool
}

func (s *spyGateAuth) AllowedHeaders() []string {
	s.headerCalls.Add(1)
	return []string{"Authorization"}
}

func (s *spyGateAuth) ExposedHeaders() []string { return []string{"WWW-Authenticate"} }

func (s *spyGateAuth) Authenticate(r *http.Request) (auth.Verified, error) {
	if r.Header.Get("Authorization") == "" {
		return nil, auth.ErrUnauthenticated
	}
	return spyVerified{sub: "u-1"}, nil
}

func (s *spyGateAuth) WithRequest(ctx context.Context) context.Context {
	s.withReqCalls.Add(1)
	return ctx
}

func (s *spyGateAuth) ResolveScopedActor(_ context.Context, v auth.Verified) (ScopedActor, error) {
	s.resolveCalls.Add(1)
	sub := v.Identity().Subject
	return ScopedActor{ActorID: sub, AccountID: sub}, nil
}

func (s *spyGateAuth) Authorize(ctx context.Context, v auth.Verified, ch, perm string) (bool, error) {
	res, err := s.AuthorizeBatch(ctx, v, []ScopedCheck{{Channel: ch, Permission: perm}})
	if err != nil {
		return false, err
	}
	return res[0], nil
}

func (s *spyGateAuth) AuthorizeBatch(_ context.Context, _ auth.Verified, checks []ScopedCheck) ([]bool, error) {
	s.batchCalls.Add(1)
	s.batchItemCount.Add(int32(len(checks)))
	out := make([]bool, len(checks))
	for i, c := range checks {
		out[i] = s.allowed[c]
	}
	return out, nil
}

type spyVerified struct{ sub string }

func (v spyVerified) Identity() auth.Identity {
	return auth.Identity{Issuer: "https://auth.example", Subject: v.sub, SubjectKind: auth.SubjectUser}
}

func (v spyVerified) Can(context.Context, auth.Scope, string) (bool, error) { return false, nil }

func TestCanBatchDeduplicatesAndMemoizes(t *testing.T) {
	a := &spyGateAuth{
		allowed: map[ScopedCheck]bool{
			{Permission: string(access.ContentWrite)}:                   true,
			{Channel: "ch-1", Permission: access.ChannelContentWrite}:   true,
			{Channel: "ch-2", Permission: access.ChannelContentEditOwn}: false,
		},
	}
	actor := access.Actor{ID: "u-1", AccountID: "u-1", Kind: auth.SubjectUser, Verified: &memo{v: spyVerified{sub: "u-1"}}}
	checks := []ScopedCheck{
		{Permission: string(access.ContentWrite)},
		{Channel: "ch-1", Permission: access.ChannelContentWrite},
		{Permission: string(access.ContentWrite)}, // duplicate in same batch
		{Channel: "ch-2", Permission: access.ChannelContentEditOwn},
	}
	res, err := CanBatch(t.Context(), a, actor, checks)
	if err != nil {
		t.Fatal(err)
	}
	want := []bool{true, true, true, false}
	for i := range want {
		if res[i] != want[i] {
			t.Fatalf("res[%d] = %v, want %v", i, res[i], want[i])
		}
	}
	if a.batchCalls.Load() != 1 || a.batchItemCount.Load() != 3 {
		t.Fatalf("first CanBatch: calls=%d items=%d, want calls=1 items=3", a.batchCalls.Load(), a.batchItemCount.Load())
	}

	// Second call hits memo.scoped with 0 provider calls.
	res2, err := CanBatch(t.Context(), a, actor, checks)
	if err != nil {
		t.Fatal(err)
	}
	for i := range want {
		if res2[i] != want[i] {
			t.Fatalf("cached res2[%d] = %v, want %v", i, res2[i], want[i])
		}
	}
	if a.batchCalls.Load() != 1 {
		t.Fatalf("cached CanBatch called provider again: calls=%d", a.batchCalls.Load())
	}
}

func TestGuardSkipsWithRequestOnOpenAndCachesHeaders(t *testing.T) {
	a := &spyGateAuth{}
	g := &Gate{Auth: a}
	openHandler := g.Guard(httpapi.Spec{Method: http.MethodGet, Path: "/kinds", Auth: httpapi.Open, Cache: httpapi.Cache{MaxAge: time.Minute}}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	for range 3 {
		w := httptest.NewRecorder()
		openHandler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/kinds", nil))
		if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "public, max-age=60" {
			t.Fatalf("open response: %d %v", w.Code, w.Header())
		}
	}
	if a.withReqCalls.Load() != 0 {
		t.Fatalf("WithRequest called %d times on Open route, want 0", a.withReqCalls.Load())
	}
	if a.headerCalls.Load() != 1 {
		t.Fatalf("AllowedHeaders called %d times, want 1 (cached on Gate)", a.headerCalls.Load())
	}
}

func TestLiveActorPopulatesMemo(t *testing.T) {
	a := &spyGateAuth{allowed: map[ScopedCheck]bool{}}
	initial := access.Actor{ID: "u-1", Kind: auth.SubjectUser, Verified: spyVerified{sub: "u-1"}}
	live, err := LiveActor(t.Context(), a, initial)
	if err != nil {
		t.Fatal(err)
	}
	if live.AccountID != "u-1" {
		t.Fatalf("LiveActor AccountID = %q, want u-1", live.AccountID)
	}
	m, ok := live.Verified.(*memo)
	if !ok || !m.actorOK || m.actor.AccountID != "u-1" {
		t.Fatalf("LiveActor did not populate memo: %+v", m)
	}
	// Subsequent ResolveScopedActor through memo must hit cache without calling provider again.
	before := a.resolveCalls.Load()
	resolved, err := resolveScopedActor(t.Context(), a, m)
	if err != nil || resolved.AccountID != "u-1" || a.resolveCalls.Load() != before {
		t.Fatalf("memoized ResolveScopedActor failed: resolved=%+v err=%v calls=%d->%d", resolved, err, before, a.resolveCalls.Load())
	}
}
