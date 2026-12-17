package authkit

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/authkit/auth"
	"github.com/open-rails/authkit/iam"
	"github.com/open-rails/contentkit"
	"github.com/open-rails/contentkit/access"
)

type spyTenantActors struct {
	calls atomic.Int32
	actor iam.TenantActor
}

func (s *spyTenantActors) ResolveTenantActor(context.Context, auth.Verified) (iam.TenantActor, error) {
	s.calls.Add(1)
	return s.actor, nil
}

type testVerified struct {
	id   auth.Identity
	cans atomic.Int32
}

func (v *testVerified) Identity() auth.Identity { return v.id }
func (v *testVerified) Can(context.Context, auth.Scope, string) (bool, error) {
	v.cans.Add(1)
	return false, nil
}

func TestRequestMemoAndAppGroupTTLCache(t *testing.T) {
	tenantID := contentkit.TenantID(uuid.MustParse("01970000-0000-7000-8000-000000000010"))
	appID := contentkit.AppID(uuid.MustParse("01970000-0000-7000-8000-000000000020"))
	scope := contentkit.Scope{TenantID: tenantID, AppID: appID}

	var appPersona iam.Persona
	if err := appPersona.UnmarshalText([]byte("app")); err != nil {
		t.Fatal(err)
	}
	var groupGets atomic.Int32
	actors := &spyTenantActors{
		actor: iam.TenantActor{AccountID: "user-1", TenantID: iam.TenantID(tenantID)},
	}
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	appCache := newAppGroupCache(30 * time.Second)
	appCache.now = func() time.Time { return now }

	a := authorization{
		cfg: AuthorizationConfig{
			Scope:               scope,
			Issuer:              "https://auth.example",
			PermissionAuthority: "https://auth.example",
			AppScope:            auth.Scope{ID: appID.String(), Authority: "https://auth.example"},
			TenantActors:        actors,
		},
		root:     auth.Scope{ID: "root", Authority: "https://auth.example"},
		appCache: appCache,
		getGroup: func(context.Context, iam.GroupRef) (iam.Group, error) {
			groupGets.Add(1)
			return iam.Group{
				ID:       appID.String(),
				TenantID: iam.TenantID(tenantID),
				Persona:  appPersona,
			}, nil
		},
	}

	v := &testVerified{id: auth.Identity{Issuer: "https://auth.example", Subject: "user-1", SubjectKind: auth.SubjectUser}}

	// Within a single request context, ResolveScopedActor + AuthorizeBatch(3 perms)
	// hits Groups().Get(AppScope) once and ResolveTenantActor once.
	reqCtx := a.WithRequest(context.Background())
	got, err := a.ResolveScopedActor(reqCtx, scope, v)
	if err != nil || got.ActorID != "user-1" || got.AccountID != "user-1" {
		t.Fatalf("ResolveScopedActor = (%+v, %v)", got, err)
	}
	if _, err := a.AuthorizeBatch(reqCtx, scope, v, []contentkit.PermissionTarget{
		{Permission: string(access.ContentWrite)},
		{Permission: string(access.ContentViewRestricted)},
		{Permission: string(access.ContentEditOwn)},
	}); err != nil {
		t.Fatalf("AuthorizeBatch: %v", err)
	}
	if got := groupGets.Load(); got != 1 {
		t.Fatalf("Groups().Get(AppScope) called %d times in one request, want 1", got)
	}
	if got := actors.calls.Load(); got != 1 {
		t.Fatalf("ResolveTenantActor called %d times in one request, want 1", got)
	}

	// A second request within the 30s TTL reuses AppScope from appGroupCache
	// (0 extra Groups().Get calls) while still reading ResolveTenantActor live.
	now = now.Add(10 * time.Second)
	reqCtx2 := a.WithRequest(context.Background())
	if _, err := a.ResolveScopedActor(reqCtx2, scope, v); err != nil {
		t.Fatalf("second request ResolveScopedActor: %v", err)
	}
	if got := groupGets.Load(); got != 1 {
		t.Fatalf("second request within 30s TTL hit Groups().Get: gets=%d, want 1", got)
	}
	if got := actors.calls.Load(); got != 2 {
		t.Fatalf("second request did not read live tenant actor: calls=%d, want 2", got)
	}

	// After the 30s TTL expires, AppScope is refreshed live.
	now = now.Add(25 * time.Second)
	reqCtx3 := a.WithRequest(context.Background())
	if _, err := a.ResolveScopedActor(reqCtx3, scope, v); err != nil {
		t.Fatalf("third request ResolveScopedActor: %v", err)
	}
	if got := groupGets.Load(); got != 2 {
		t.Fatalf("third request past 30s TTL did not refresh AppScope: gets=%d, want 2", got)
	}
}

type testBatchVerified struct {
	testVerified
	batchCalls atomic.Int32
	lastChecks []auth.PermissionCheck
}

func (v *testBatchVerified) CanBatch(_ context.Context, checks []auth.PermissionCheck) ([]bool, error) {
	v.batchCalls.Add(1)
	v.lastChecks = append([]auth.PermissionCheck(nil), checks...)
	out := make([]bool, len(checks))
	for i, c := range checks {
		out[i] = c.Permission == AppPermission(access.ContentViewRestricted)
	}
	return out, nil
}

func TestAuthorizeBatchUsesAuthKitCanBatch(t *testing.T) {
	tenantID := contentkit.TenantID(uuid.MustParse("01970000-0000-7000-8000-000000000010"))
	appID := contentkit.AppID(uuid.MustParse("01970000-0000-7000-8000-000000000020"))
	scope := contentkit.Scope{TenantID: tenantID, AppID: appID}

	appCache := newAppGroupCache(30 * time.Second)
	appCache.markValid()
	a := authorization{
		cfg: AuthorizationConfig{
			Scope:               scope,
			Issuer:              "https://auth.example",
			PermissionAuthority: "https://auth.example",
			AppScope:            auth.Scope{ID: appID.String(), Authority: "https://auth.example"},
			TenantActors: &spyTenantActors{
				actor: iam.TenantActor{AccountID: "user-1", TenantID: iam.TenantID(tenantID)},
			},
		},
		root:     auth.Scope{ID: "root", Authority: "https://auth.example"},
		appCache: appCache,
	}

	v := &testBatchVerified{
		testVerified: testVerified{
			id: auth.Identity{Issuer: "https://auth.example", Subject: "user-1", SubjectKind: auth.SubjectUser},
		},
	}

	got, err := a.AuthorizeBatch(a.WithRequest(context.Background()), scope, v, []contentkit.PermissionTarget{
		{Permission: string(access.ContentWrite)},
		{Permission: "unknown:perm"},
		{Permission: string(access.ContentViewRestricted)},
		{Permission: string(access.ContentEditOwn)},
	})
	if err != nil {
		t.Fatalf("AuthorizeBatch: %v", err)
	}
	if v.batchCalls.Load() != 1 {
		t.Fatalf("CanBatch called %d times, want 1", v.batchCalls.Load())
	}
	if v.cans.Load() != 0 {
		t.Fatalf("Can called %d times when BatchPermissionChecker is supported, want 0", v.cans.Load())
	}
	want := []bool{false, false, true, false}
	if len(got) != len(want) {
		t.Fatalf("len(got)=%d want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got[%d]=%v want %v (full=%v)", i, got[i], want[i], got)
		}
	}
}
