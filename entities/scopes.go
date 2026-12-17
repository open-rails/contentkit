package entities

import (
	"context"
)

// ScopeProvisioner ensures the declared authorization groups exist for a fixed
// tenant/app binding. It is the only provider capability needed by explicit
// fixed-owner migrations.
type ScopeProvisioner interface {
	Provision(ctx context.Context, scopes []Scope) error
	// ContentKitScope identifies the tenant/app this authorization scope
	// provider serves.
	ContentKitScope() (tenantID, appID string)
}

// Scopes keeps the AuthKit groups of auth_scope entity kinds. Provision and
// Retire are idempotent; runtime adds read/revocation behavior to provisioning.
type Scopes interface {
	ScopeProvisioner
	// Retire stops each scope resolving and granting.
	Retire(ctx context.Context, ids []string) error
	// HoldingScopes answers, per live scope in scopeIDs of kinds' personas
	// user holds authority over, the kind's access.ChannelPermissions.
	HoldingScopes(ctx context.Context, user string, kinds, scopeIDs []string) (map[string][]string, error)
}

// Scope is one entity's AuthKit scope: ContentKit keys it by the entity's id.
type Scope struct {
	// Restore permits deliberately restoring a previously retired group. Normal
	// provisioning (including configured fixed owners) preserves live groups
	// and refuses deleted groups rather than silently removing their grants.
	Restore bool
	ID      string
	Kind    string
	Owner   string
}

// Ref names one entity with its kind.
type Ref struct {
	Kind string
	ID   EntityID
}
