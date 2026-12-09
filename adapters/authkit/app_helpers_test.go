package authkit

import (
	"context"
	"strings"
	"testing"

	"github.com/open-rails/authkit"
	"github.com/open-rails/contentkit"
)

const (
	testTenantUUID = "0195f000-0000-7000-8000-000000000001"
	testAppUUID    = "0195f000-0000-7000-8000-000000000002"
	testZeroUUID   = "00000000-0000-0000-0000-000000000000"
)

func TestParseScope(t *testing.T) {
	t.Run("valid distinct canonical UUIDs", func(t *testing.T) {
		scope, err := ParseScope(testTenantUUID, testAppUUID)
		if err != nil {
			t.Fatalf("ParseScope() unexpected error: %v", err)
		}
		if scope.TenantID.String() != testTenantUUID {
			t.Fatalf("TenantID = %q, want %q", scope.TenantID.String(), testTenantUUID)
		}
		if scope.AppID.String() != testAppUUID {
			t.Fatalf("AppID = %q, want %q", scope.AppID.String(), testAppUUID)
		}
	})

	cases := []struct {
		name     string
		tenantID string
		appID    string
		wantSub  string
	}{
		{name: "empty tenant", tenantID: "", appID: testAppUUID, wantSub: "tenant_id"},
		{name: "empty app", tenantID: testTenantUUID, appID: "", wantSub: "app_id"},
		{name: "both empty", tenantID: "", appID: "", wantSub: "tenant_id"},
		{name: "zero tenant", tenantID: testZeroUUID, appID: testAppUUID, wantSub: "tenant_id"},
		{name: "zero app", tenantID: testTenantUUID, appID: testZeroUUID, wantSub: "app_id"},
		{name: "uppercase tenant", tenantID: strings.ToUpper(testTenantUUID), appID: testAppUUID, wantSub: "tenant_id"},
		{name: "uppercase app", tenantID: testTenantUUID, appID: strings.ToUpper(testAppUUID), wantSub: "app_id"},
		{name: "malformed tenant", tenantID: "not-a-uuid", appID: testAppUUID, wantSub: "tenant_id"},
		{name: "malformed app", tenantID: testTenantUUID, appID: "not-a-uuid", wantSub: "app_id"},
		{name: "identical tenant and app", tenantID: testTenantUUID, appID: testTenantUUID, wantSub: "must differ"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseScope(tc.tenantID, tc.appID)
			if err == nil {
				t.Fatalf("ParseScope(%q, %q) expected error, got nil", tc.tenantID, tc.appID)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantSub)
			}
		})
	}
}

func TestNewAppAuthorizationGuards(t *testing.T) {
	validScope, err := ParseScope(testTenantUUID, testAppUUID)
	if err != nil {
		t.Fatalf("ParseScope: %v", err)
	}
	sameScope := contentkit.Scope{
		TenantID: validScope.TenantID,
		AppID:    contentkit.AppID(validScope.TenantID),
	}

	t.Run("nil context", func(t *testing.T) {
		var nilCtx context.Context
		if _, _, err := NewAppAuthorization(nilCtx, &authkit.Client{}, validScope); err == nil {
			t.Fatal("expected error for nil context")
		}
	})

	t.Run("zero scope", func(t *testing.T) {
		if _, _, err := NewAppAuthorization(context.Background(), &authkit.Client{}, contentkit.Scope{}); err == nil {
			t.Fatal("expected error for zero scope")
		}
	})

	t.Run("identical tenant and app in scope", func(t *testing.T) {
		_, _, err := NewAppAuthorization(context.Background(), &authkit.Client{}, sameScope)
		if err == nil || !strings.Contains(err.Error(), "must differ") {
			t.Fatalf("expected must differ error, got %v", err)
		}
	})

	t.Run("nil authkit client", func(t *testing.T) {
		_, _, err := NewAppAuthorization(context.Background(), nil, validScope)
		if err == nil || !strings.Contains(err.Error(), "authkit client") {
			t.Fatalf("expected authkit client error, got %v", err)
		}
	})
}

func TestResolveChannelGroupGuards(t *testing.T) {
	validScope, err := ParseScope(testTenantUUID, testAppUUID)
	if err != nil {
		t.Fatalf("ParseScope: %v", err)
	}
	sameScope := contentkit.Scope{
		TenantID: validScope.TenantID,
		AppID:    contentkit.AppID(validScope.TenantID),
	}

	t.Run("nil context", func(t *testing.T) {
		var nilCtx context.Context
		if _, err := ResolveChannelGroup(nilCtx, &contentkit.Client{}, &authkit.Client{}, validScope, "blog"); err == nil {
			t.Fatal("expected error for nil context")
		}
	})

	t.Run("nil contentkit client", func(t *testing.T) {
		_, err := ResolveChannelGroup(context.Background(), nil, &authkit.Client{}, validScope, "blog")
		if err == nil || !strings.Contains(err.Error(), "contentkit client") {
			t.Fatalf("expected contentkit client error, got %v", err)
		}
	})

	t.Run("nil authkit client", func(t *testing.T) {
		_, err := ResolveChannelGroup(context.Background(), &contentkit.Client{}, nil, validScope, "blog")
		if err == nil || !strings.Contains(err.Error(), "authkit client") {
			t.Fatalf("expected authkit client error, got %v", err)
		}
	})

	t.Run("zero scope", func(t *testing.T) {
		if _, err := ResolveChannelGroup(context.Background(), &contentkit.Client{}, &authkit.Client{}, contentkit.Scope{}, "blog"); err == nil {
			t.Fatal("expected error for zero scope")
		}
	})

	t.Run("identical tenant and app", func(t *testing.T) {
		_, err := ResolveChannelGroup(context.Background(), &contentkit.Client{}, &authkit.Client{}, sameScope, "blog")
		if err == nil || !strings.Contains(err.Error(), "must differ") {
			t.Fatalf("expected must differ error, got %v", err)
		}
	})

	t.Run("empty slug", func(t *testing.T) {
		_, err := ResolveChannelGroup(context.Background(), &contentkit.Client{}, &authkit.Client{}, validScope, "")
		if err == nil || !strings.Contains(err.Error(), "channel slug") {
			t.Fatalf("expected channel slug error, got %v", err)
		}
	})

	t.Run("untrimmed slug", func(t *testing.T) {
		_, err := ResolveChannelGroup(context.Background(), &contentkit.Client{}, &authkit.Client{}, validScope, " blog ")
		if err == nil || !strings.Contains(err.Error(), "channel slug") {
			t.Fatalf("expected channel slug error, got %v", err)
		}
	})
}
