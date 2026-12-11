package authkit

import (
	"context"
	"sync/atomic"
	"testing"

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

func TestRequestMemoDeduplicatesAuthKitCalls(t *testing.T) {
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
	a := authorization{
		cfg: AuthorizationConfig{
			Scope:               scope,
			Issuer:              "https://auth.example",
			PermissionAuthority: "https://auth.example",
			AppScope:            auth.Scope{ID: appID.String(), Authority: "https://auth.example"},
			TenantActors:        actors,
		},
		root: auth.Scope{ID: "root", Authority: "https://auth.example"},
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

	// Within a single request context, ResolveActor + ResolveTenantAccount + 3 Authorize checks
	// must hit Groups().Get(AppScope) once and ResolveTenantActor once.
	reqCtx := a.WithRequest(context.Background())
	if got, err := a.ResolveActor(reqCtx, scope, v); err != nil || got != "user-1" {
		t.Fatalf("ResolveActor = (%q, %v)", got, err)
	}
	if got, member, err := a.ResolveTenantAccount(reqCtx, scope, v); err != nil || got != "user-1" || !member {
		t.Fatalf("ResolveTenantAccount = (%q, %v, %v)", got, member, err)
	}
	for _, perm := range []access.Permission{access.ContentWrite, access.ContentViewRestricted, access.ContentEditOwn} {
		if _, err := a.Authorize(reqCtx, scope, v, contentkit.PermissionTarget{Permission: string(perm)}); err != nil {
			t.Fatalf("Authorize(%s): %v", perm, err)
		}
	}
	if got := groupGets.Load(); got != 1 {
		t.Fatalf("Groups().Get(AppScope) called %d times in one request, want 1", got)
	}
	if got := actors.calls.Load(); got != 1 {
		t.Fatalf("ResolveTenantActor called %d times in one request, want 1", got)
	}

	// A second request starts fresh and reads live (no cross-request caching).
	reqCtx2 := a.WithRequest(context.Background())
	if _, err := a.ResolveActor(reqCtx2, scope, v); err != nil {
		t.Fatalf("second request ResolveActor: %v", err)
	}
	if got := groupGets.Load(); got != 2 {
		t.Fatalf("second request did not read live group: gets=%d, want 2", got)
	}
	if got := actors.calls.Load(); got != 2 {
		t.Fatalf("second request did not read live tenant actor: calls=%d, want 2", got)
	}
}
