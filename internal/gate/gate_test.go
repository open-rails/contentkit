package gate

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/open-rails/authkit/auth"
	"github.com/open-rails/contentkit/access"
)

type spyGateAuth struct {
	batchCalls     atomic.Int32
	batchItemCount atomic.Int32
	allowed        map[ScopedCheck]bool
}

func (s *spyGateAuth) AllowedHeaders() []string { return []string{"Authorization"} }

func (s *spyGateAuth) ExposedHeaders() []string { return []string{"WWW-Authenticate"} }

func (s *spyGateAuth) Authenticate(r *http.Request) (auth.Verified, error) {
	if r.Header.Get("Authorization") == "" {
		return nil, auth.ErrUnauthenticated
	}
	return spyVerified{sub: "u-1"}, nil
}

func (s *spyGateAuth) WithRequest(ctx context.Context) context.Context {
	return ctx
}

func (s *spyGateAuth) ResolveScopedActor(_ context.Context, v auth.Verified) (ScopedActor, error) {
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
