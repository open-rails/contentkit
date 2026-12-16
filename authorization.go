package contentkit

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"sync"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/authkit/auth"
	"github.com/open-rails/contentkit/entities"
	"github.com/open-rails/contentkit/internal/gate"
)

// PermissionTarget identifies an operation in an engine's fixed tenant/app.
// An empty ChannelID addresses app staff authority; a nonempty ChannelID addresses
// a channel's stored authorization scope. It is not an app selector.
type PermissionTarget struct {
	Permission string
	ChannelID  string
}

// ScopedActor is the resolved source identity and target-tenant audience
// account for a verified credential. AccountID is empty for applications and
// cross-tenant operators who have no account in scope.TenantID.
type ScopedActor struct {
	ActorID   string
	AccountID string
}

func (e *Engine) validateEntityScopes(provider entities.Scopes) error {
	if e.cfg.Content.Channels != nil && provider == nil {
		return errors.New("contentkit: channels require Deps.Scopes")
	}
	if e.cfg.Content.Channels != nil {
		return e.validateScopeBinding(provider)
	}
	return nil
}

// validateScopeBinding is shared by runtime and explicit provisioning; neither
// may use another app's authorization-group identities.
func (e *Engine) validateScopeBinding(provider entities.ScopeProvisioner) error {
	tenant, app := provider.ContentKitScope()
	if tenant != e.scope.TenantID.String() || app != e.scope.AppID.String() {
		return errors.New("contentkit: Scopes provider belongs to another tenant or app")
	}
	return nil
}

// Authorization binds a verified credential to one tenant and app. AuthKit
// (or the host's identity provider) remains responsible for credentials and
// live sessions. This interface never receives an unverified request identity.
//
// Implementations must reject foreign issuers and credentials bound to another
// app. ResolveScopedActor returns the stable source actor for audit alongside
// the actor's target-tenant audience AccountID (empty for applications and
// cross-tenant operators without an account in scope.TenantID).
//
// Authorize checks effective authority for the explicit target tenant/app,
// including the provider's registered root grants. A channel grant must belong
// to this app. Preserve credential ceilings, revocation and binding.
// Errors never authorize an operation. Implementations must be concurrent-safe.
type Authorization interface {
	ResolveScopedActor(ctx context.Context, scope Scope, verified auth.Verified) (ScopedActor, error)
	Authorize(ctx context.Context, scope Scope, verified auth.Verified, target PermissionTarget) (bool, error)
}

// BatchAuthorization is optionally implemented by an Authorization policy to
// evaluate multiple permission targets in a single batched round-trip.
type BatchAuthorization interface {
	AuthorizeBatch(ctx context.Context, scope Scope, verified auth.Verified, targets []PermissionTarget) ([]bool, error)
}

// RequestAuthorization is optionally implemented by an Authorization policy to
// attach per-request memoization state to ctx. The route gate calls it once
// per HTTP request so repeated checks within one request reuse live reads
// without caching across requests.
type RequestAuthorization interface {
	WithRequest(context.Context) context.Context
}

type channelMemoKey struct{}

// channelLocalMemo caches per-request active-channel membership checks in
// content_entities so repeated channel authorization checks avoid duplicate
// Postgres SELECT EXISTS round-trips.
type channelLocalMemo struct {
	mu    sync.Mutex
	local map[string]bool
}

// scopeAuthenticator installs app policy without changing the original
// verified identity or losing its permission, sender or session capabilities.
// The gate keeps the mapped account ID separately from Verified.Identity.
type scopeAuthenticator struct {
	auth.Authenticator
	scope  Scope
	policy Authorization
	engine *Engine
}

var (
	_ gate.ScopedAuthorization      = scopeAuthenticator{}
	_ gate.BatchScopedAuthorization = scopeAuthenticator{}
	_ gate.RequestScoper            = scopeAuthenticator{}
)

func (e *Engine) authorization(a auth.Authenticator, policy Authorization) (auth.Authenticator, error) {
	if err := gate.Check(a); err != nil {
		return nil, err
	}
	if nilAuthorization(policy) {
		return nil, errors.New("contentkit: Config.Scope requires Deps.Authorization")
	}
	return scopeAuthenticator{Authenticator: a, scope: *e.scope, policy: policy, engine: e}, nil
}

func nilAuthorization(v Authorization) bool {
	if v == nil {
		return true
	}
	r := reflect.ValueOf(v)
	switch r.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return r.IsNil()
	}
	return false
}

func (a scopeAuthenticator) WithRequest(ctx context.Context) context.Context {
	ctx = context.WithValue(ctx, channelMemoKey{}, &channelLocalMemo{})
	if ra, ok := a.policy.(RequestAuthorization); ok {
		return ra.WithRequest(ctx)
	}
	return ctx
}

func (a scopeAuthenticator) ResolveScopedActor(ctx context.Context, v auth.Verified) (gate.ScopedActor, error) {
	resolved, err := a.policy.ResolveScopedActor(ctx, a.scope, v)
	if err != nil {
		return gate.ScopedActor{}, err
	}
	return gate.ScopedActor{ActorID: resolved.ActorID, AccountID: resolved.AccountID}, nil
}

func (a scopeAuthenticator) Authorize(ctx context.Context, v auth.Verified, entity, permission string) (bool, error) {
	out, err := a.AuthorizeBatch(ctx, v, []gate.ScopedCheck{{Channel: entity, Permission: permission}})
	if err != nil {
		return false, err
	}
	return out[0], nil
}

func (a scopeAuthenticator) AuthorizeBatch(ctx context.Context, v auth.Verified, checks []gate.ScopedCheck) ([]bool, error) {
	out := make([]bool, len(checks))
	if len(checks) == 0 {
		return out, nil
	}
	// Resolve active local channel membership in one batched query, memoized per request.
	localChannels, err := a.resolveLocalChannels(ctx, checks)
	if err != nil {
		return nil, err
	}
	targets := make([]PermissionTarget, 0, len(checks))
	indices := make([]int, 0, len(checks))
	for i, c := range checks {
		if c.Channel != "" && !localChannels[c.Channel] {
			continue
		}
		targets = append(targets, PermissionTarget{Permission: c.Permission, ChannelID: c.Channel})
		indices = append(indices, i)
	}
	if len(targets) == 0 {
		return out, nil
	}
	if ba, ok := a.policy.(BatchAuthorization); ok {
		res, err := ba.AuthorizeBatch(ctx, a.scope, v, targets)
		if err != nil {
			return nil, err
		}
		for i, allowed := range res {
			out[indices[i]] = allowed
		}
		return out, nil
	}
	for i, target := range targets {
		allowed, err := a.policy.Authorize(ctx, a.scope, v, target)
		if err != nil {
			return nil, err
		}
		out[indices[i]] = allowed
	}
	return out, nil
}

func (a scopeAuthenticator) resolveLocalChannels(ctx context.Context, checks []gate.ScopedCheck) (map[string]bool, error) {
	var missing []string
	var seenMissing map[string]bool
	var out map[string]bool
	memo, _ := ctx.Value(channelMemoKey{}).(*channelLocalMemo)

	for _, c := range checks {
		if c.Channel == "" {
			continue
		}
		if out == nil {
			out = make(map[string]bool)
		}
		if _, already := out[c.Channel]; already {
			continue
		}
		if memo != nil {
			memo.mu.Lock()
			v, hit := memo.local[c.Channel]
			memo.mu.Unlock()
			if hit {
				out[c.Channel] = v
				continue
			}
		}
		if !seenMissing[c.Channel] {
			if seenMissing == nil {
				seenMissing = map[string]bool{}
			}
			seenMissing[c.Channel] = true
			missing = append(missing, c.Channel)
		}
	}
	if len(missing) == 0 {
		return out, nil
	}
	if a.engine == nil || a.engine.pool == nil {
		return nil, auth.ErrUnavailable
	}
	rows, err := a.engine.pool.Query(ctx,
		`SELECT auth_scope FROM `+pgx.Identifier{a.engine.schema, "content_entities"}.Sanitize()+
			` WHERE tenant_id=$1 AND kind='channel' AND auth_scope=ANY($2::text[]) AND state='active'`,
		a.engine.cfg.Scope.AppID.String(), missing)
	if err != nil {
		return nil, err
	}
	found := make(map[string]bool, len(missing))
	for rows.Next() {
		var scope string
		if err := rows.Scan(&scope); err != nil {
			rows.Close()
			return nil, err
		}
		found[scope] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if memo != nil {
		memo.mu.Lock()
		if memo.local == nil {
			memo.local = make(map[string]bool, len(missing))
		}
		for _, ch := range missing {
			v := found[ch]
			memo.local[ch] = v
			out[ch] = v
		}
		memo.mu.Unlock()
	} else {
		for _, ch := range missing {
			out[ch] = found[ch]
		}
	}
	return out, nil
}

// Headers preserve the underlying provider's sender-proof and challenge
// contract. Providers without this optional capability use Authorization.
func (a scopeAuthenticator) AllowedHeaders() []string {
	if h, ok := a.Authenticator.(auth.Headers); ok {
		return h.AllowedHeaders()
	}
	return []string{"Authorization"}
}

func (a scopeAuthenticator) ExposedHeaders() []string {
	if h, ok := a.Authenticator.(auth.Headers); ok {
		return h.ExposedHeaders()
	}
	return []string{"WWW-Authenticate"}
}

// Authenticate deliberately delegates once. App admission happens in the
// gate after it has validated the provider's identity and caught its faults.
func (a scopeAuthenticator) Authenticate(r *http.Request) (auth.Verified, error) {
	return a.Authenticator.Authenticate(r)
}
