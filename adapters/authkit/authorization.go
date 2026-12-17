package authkit

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/authkit"
	"github.com/open-rails/authkit/auth"
	"github.com/open-rails/authkit/iam"
	"github.com/open-rails/contentkit"
	"github.com/open-rails/contentkit/access"
)

// TenantActorResolver returns live source-account ownership from a verified
// credential. AuthKit's Client implements it; it never grants target access.
type TenantActorResolver interface {
	ResolveTenantActor(context.Context, auth.Verified) (iam.TenantActor, error)
}

// ErrScopeMigrationRequired means persisted authorization groups still use
// the retired library-specific personas. Migrate them explicitly through
// AuthKit before adopting this adapter; startup never rewrites grants or keys.
var ErrScopeMigrationRequired = errors.New("contentkit/authkit: explicit authorization-scope migration required")

const defaultAppGroupCacheTTL = 30 * time.Second

// AuthorizationConfig binds one ContentKit app to its identity directory and
// AuthKit permission group. These values come from trusted provisioning, never
// request headers. It creates no groups, accounts or role assignments.
type AuthorizationConfig struct {
	Scope contentkit.Scope
	// Issuer identifies the trusted tenant account directory. For a resource
	// server it can differ from the authority that owns the permission entities:
	// that foreign directory's users must carry a verified tenant_id equal to
	// Scope.TenantID, and are the subject they name.
	Issuer string
	// PermissionAuthority owns AppScope, TenantAdminScope and content group
	// scopes. Empty preserves the same-issuer behavior by using Issuer.
	PermissionAuthority string
	AppScope            auth.Scope
	// TenantAdminScope is optional, explicit tenant administration. Native
	// effective root authority also applies, within the credential's limits.
	TenantAdminScope auth.Scope
	// TenantActors resolves live account ownership. For the permission
	// authority's own directory it defaults to groups when that implements
	// TenantActorResolver, and is required.
	TenantActors TenantActorResolver
}

// appGroupCache holds a short-TTL (30s) process cache for the engine's own
// AppScope liveness check, saving one primary PG round-trip per signed-in
// request. Channel and tenant admin groups remain live-checked per request.
type appGroupCache struct {
	mu    sync.Mutex
	until time.Time
	ttl   time.Duration
	now   func() time.Time
}

func newAppGroupCache(ttl time.Duration) *appGroupCache {
	if ttl <= 0 {
		ttl = defaultAppGroupCacheTTL
	}
	return &appGroupCache{ttl: ttl, now: time.Now}
}

func (c *appGroupCache) valid() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	ok := c.now().Before(c.until)
	c.mu.Unlock()
	return ok
}

func (c *appGroupCache) markValid() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.until = c.now().Add(c.ttl)
	c.mu.Unlock()
}

type authorization struct {
	cfg      AuthorizationConfig
	root     auth.Scope
	groups   AuthorizationGroups
	appCache *appGroupCache
	getGroup func(context.Context, iam.GroupRef) (iam.Group, error)
}

var (
	_ contentkit.Authorization        = authorization{}
	_ contentkit.BatchAuthorization   = authorization{}
	_ contentkit.RequestAuthorization = authorization{}
)

type requestMemoKey struct{}

type groupMemoKey struct {
	scope   auth.Scope
	persona string
}

type actorMemoKey struct {
	issuer   string
	subject  string
	kind     auth.SubjectKind
	tenantID string
}

type requestMemo struct {
	mu       sync.Mutex
	groups   map[groupMemoKey]bool
	actors   map[actorMemoKey]iam.TenantActor
	resolved map[actorMemoKey]contentkit.ScopedActor
}

func (a authorization) WithRequest(ctx context.Context) context.Context {
	// AuthKit v1.74.0's checkingVerified preserves its own request-scoped memo
	// across Can/CanBatch/AssignedScopes (and verify.WithRequestMemo shares it
	// across HTTP middleware); attach ContentKit's adapter memo here.
	return context.WithValue(ctx, requestMemoKey{}, &requestMemo{})
}

func memoFrom(ctx context.Context) *requestMemo {
	if ctx == nil {
		return nil
	}
	m, _ := ctx.Value(requestMemoKey{}).(*requestMemo)
	return m
}

// AuthorizationGroups reads the AuthKit groups used by the binding. A
// *authkit.Client satisfies it; no credential or role mutation is needed.
type AuthorizationGroups interface {
	Groups() *authkit.GroupsClient
	Scope(context.Context, iam.GroupRef) (auth.Scope, error)
}

var _ AuthorizationGroups = (*authkit.Client)(nil)

// NewAuthorization returns an app-bound ContentKit policy. The authenticator
// must produce PermissionChecker credentials. AuthKit's native effective Can
// preserves global root grants, live membership and credential restrictions.
func NewAuthorization(ctx context.Context, groups AuthorizationGroups, cfg AuthorizationConfig) (contentkit.Authorization, error) {
	if err := cfg.Scope.Validate(); err != nil {
		return nil, err
	}
	if cfg.PermissionAuthority == "" {
		cfg.PermissionAuthority = cfg.Issuer
	}
	if cfg.Issuer == "" || strings.TrimSpace(cfg.Issuer) != cfg.Issuer || cfg.PermissionAuthority == "" || strings.TrimSpace(cfg.PermissionAuthority) != cfg.PermissionAuthority || cfg.AppScope.Authority != cfg.PermissionAuthority || cfg.AppScope.ID == "" {
		return nil, errors.New("contentkit/authkit: identity issuer and matching app permission authority are required")
	}
	native := cfg.Issuer == cfg.PermissionAuthority
	if native && cfg.TenantActors == nil {
		cfg.TenantActors, _ = groups.(TenantActorResolver)
	}
	if native && cfg.TenantActors == nil {
		return nil, errors.New("contentkit/authkit: verified tenant account resolver is required")
	}
	if cfg.TenantAdminScope != (auth.Scope{}) && (cfg.TenantAdminScope.Authority != cfg.PermissionAuthority || cfg.TenantAdminScope.ID == "" || cfg.TenantAdminScope == cfg.AppScope) {
		return nil, errors.New("contentkit/authkit: tenant administration requires a distinct scope of the configured permission authority")
	}
	if groups == nil {
		return nil, errors.New("contentkit/authkit: authorization group reader is required")
	}
	if cfg.AppScope.ID != cfg.Scope.AppID.String() {
		return nil, errors.New("contentkit/authkit: app group ID must equal the canonical ContentKit app ID")
	}
	if err := validateAuthorizationGroup(ctx, groups, cfg.AppScope, "app", cfg.Scope.TenantID); err != nil {
		return nil, err
	}
	if cfg.TenantAdminScope != (auth.Scope{}) {
		if cfg.TenantAdminScope.ID != cfg.Scope.TenantID.String() {
			return nil, errors.New("contentkit/authkit: tenant group ID must equal the canonical ContentKit tenant ID")
		}
		if err := validateAuthorizationGroup(ctx, groups, cfg.TenantAdminScope, "tenant", cfg.Scope.TenantID); err != nil {
			return nil, err
		}
	}
	root, err := groups.Scope(ctx, iam.RootGroup())
	if err != nil {
		return nil, err
	}
	if root.ID == "" || root.Authority != cfg.PermissionAuthority {
		return nil, errors.New("contentkit/authkit: root scope belongs to another permission authority")
	}
	appCache := newAppGroupCache(defaultAppGroupCacheTTL)
	appCache.markValid()
	return authorization{cfg: cfg, root: root, groups: groups, appCache: appCache}, nil
}

// currentGroup prevents a deleted/purged UUID reused by another tenant from
// retargeting a running ContentKit engine. AppScope uses a 30s TTL process
// cache; channel and tenant groups are read live and memoized per request.
func (a authorization) currentGroup(ctx context.Context, scope auth.Scope, persona string) error {
	isApp := persona == "app" && scope == a.cfg.AppScope
	if isApp && a.appCache.valid() {
		return nil
	}
	m := memoFrom(ctx)
	key := groupMemoKey{scope: scope, persona: persona}
	if m != nil {
		m.mu.Lock()
		ok := m.groups[key]
		m.mu.Unlock()
		if ok {
			return nil
		}
	}
	getGroup := a.getGroup
	if getGroup == nil {
		getGroup = a.groups.Groups().Get
	}
	g, err := getGroup(ctx, iam.GroupByID(scope.ID))
	if errors.Is(err, iam.ErrGroupNotFound) {
		return auth.ErrForbidden
	}
	if err != nil {
		return errors.Join(auth.ErrUnavailable, err)
	}
	if g.ID != scope.ID || g.DeletedAt != nil || g.TenantID.String() != a.cfg.Scope.TenantID.String() || persona != "" && g.Persona.String() != persona {
		return auth.ErrForbidden
	}
	if isApp {
		a.appCache.markValid()
	}
	if m != nil {
		m.mu.Lock()
		if m.groups == nil {
			m.groups = map[groupMemoKey]bool{}
		}
		m.groups[key] = true
		m.mu.Unlock()
	}
	return nil
}

// currentChannelGroups validates a batch of channel group scopes in one
// Groups().GetMany round-trip (caching live results on the request memo).
func (a authorization) currentChannelGroups(ctx context.Context, scopes []auth.Scope) error {
	if len(scopes) == 0 {
		return nil
	}
	m := memoFrom(ctx)
	var missing []auth.Scope
	var seen map[string]bool
	for _, sc := range scopes {
		if seen[sc.ID] {
			continue
		}
		if m != nil {
			m.mu.Lock()
			ok := m.groups[groupMemoKey{scope: sc, persona: "channel"}]
			m.mu.Unlock()
			if ok {
				continue
			}
		}
		if seen == nil {
			seen = make(map[string]bool, len(scopes))
		}
		seen[sc.ID] = true
		missing = append(missing, sc)
	}
	if len(missing) == 0 {
		return nil
	}
	if a.getGroup != nil || len(missing) == 1 {
		for _, sc := range missing {
			if err := a.currentGroup(ctx, sc, "channel"); err != nil {
				return err
			}
		}
		return nil
	}
	ids := make([]string, len(missing))
	for i, sc := range missing {
		ids[i] = sc.ID
	}
	found, err := a.groups.Groups().GetMany(ctx, ids)
	if err != nil {
		return errors.Join(auth.ErrUnavailable, err)
	}
	tenantStr := a.cfg.Scope.TenantID.String()
	for _, sc := range missing {
		g, ok := found[sc.ID]
		if !ok || g.ID != sc.ID || g.DeletedAt != nil || g.TenantID.String() != tenantStr || g.Persona.String() != "channel" {
			return auth.ErrForbidden
		}
	}
	if m != nil {
		m.mu.Lock()
		if m.groups == nil {
			m.groups = make(map[groupMemoKey]bool, len(missing))
		}
		for _, sc := range missing {
			m.groups[groupMemoKey{scope: sc, persona: "channel"}] = true
		}
		m.mu.Unlock()
	}
	return nil
}

func validateAuthorizationGroup(ctx context.Context, groups AuthorizationGroups, scope auth.Scope, persona string, tenant contentkit.TenantID) error {
	ref := iam.GroupByID(scope.ID)
	g, err := groups.Groups().Get(ctx, ref)
	if err != nil {
		return err
	}
	if g.Persona.String() == "contentkit" || g.Persona.String() == "contentkit-tenant" {
		return fmt.Errorf("%w: migrate group %s from persona %s before startup", ErrScopeMigrationRequired, g.ID, g.Persona)
	}
	resolved, err := groups.Scope(ctx, ref)
	if err != nil {
		return err
	}
	if g.ID != scope.ID || g.DeletedAt != nil || g.Persona.String() != persona || resolved != scope || g.TenantID.String() != tenant.String() {
		return errors.New("contentkit/authkit: authorization group does not match the expected live persona and issuer")
	}
	return nil
}

var (
	appPermissionMap = func() map[string]string {
		perms := access.Permissions()
		m := make(map[string]string, len(perms))
		for _, p := range perms {
			s := p.String()
			m[s] = "app:" + strings.TrimPrefix(s, "root:")
		}
		return m
	}()
	tenantAvatarPermission = "tenant:" + strings.TrimPrefix(access.AvatarsWrite.String(), "root:")
)

// AppPermission is the AuthKit app permission for a ContentKit staff operation.
// A limited tenant role may include that same permission; AuthKit scopes its
// inheritance to the tenant's apps.
func AppPermission(p access.Permission) string { return appPermissionMap[p.String()] }

// TenantPermission names shared account operations. It is empty for app-only
// operations: tenant roles include AppPermission grants instead of defining a
// duplicate tenant permission. Currently only avatar administration is shared.
func TenantPermission(p access.Permission) string {
	if p != access.AvatarsWrite {
		return ""
	}
	return tenantAvatarPermission
}

// ResolveScopedActor admits v for scope and returns its source ActorID along
// with its target-tenant audience AccountID (empty for applications and
// cross-tenant operators without an account in scope.TenantID).
func (a authorization) ResolveScopedActor(ctx context.Context, scope contentkit.Scope, v auth.Verified) (contentkit.ScopedActor, error) {
	if scope != a.cfg.Scope || v == nil {
		return contentkit.ScopedActor{}, auth.ErrForbidden
	}
	id := v.Identity()
	m := memoFrom(ctx)
	key := actorMemoKey{issuer: id.Issuer, subject: id.Subject, kind: id.SubjectKind, tenantID: id.TenantID}
	if m != nil {
		m.mu.Lock()
		cached, hit := m.resolved[key]
		m.mu.Unlock()
		if hit {
			return cached, nil
		}
	}
	if err := a.admit(scope, v); err != nil {
		return contentkit.ScopedActor{}, err
	}
	if err := a.currentGroup(ctx, a.cfg.AppScope, "app"); err != nil {
		return contentkit.ScopedActor{}, err
	}
	var out contentkit.ScopedActor
	switch {
	case id.SubjectKind == auth.SubjectApplication:
		out = contentkit.ScopedActor{ActorID: id.Subject}
	case a.cfg.TenantActors != nil:
		actor, err := a.tenantActor(ctx, v)
		if err != nil {
			return contentkit.ScopedActor{}, err
		}
		out.ActorID = actor.AccountID
		if actor.TenantID.String() == scope.TenantID.String() {
			out.AccountID = actor.AccountID
		}
	default:
		// A foreign directory's user: admit verified its tenant claim.
		out = contentkit.ScopedActor{ActorID: id.Subject, AccountID: id.Subject}
	}
	if m != nil {
		m.mu.Lock()
		if m.resolved == nil {
			m.resolved = map[actorMemoKey]contentkit.ScopedActor{}
		}
		m.resolved[key] = out
		m.mu.Unlock()
	}
	return out, nil
}

func (a authorization) tenantActor(ctx context.Context, v auth.Verified) (iam.TenantActor, error) {
	id := v.Identity()
	m := memoFrom(ctx)
	key := actorMemoKey{issuer: id.Issuer, subject: id.Subject, kind: id.SubjectKind, tenantID: id.TenantID}
	if m != nil {
		m.mu.Lock()
		actor, hit := m.actors[key]
		m.mu.Unlock()
		if hit {
			return actor, nil
		}
	}
	actor, err := a.cfg.TenantActors.ResolveTenantActor(ctx, v)
	if err != nil {
		if errors.Is(err, auth.ErrForbidden) || errors.Is(err, auth.ErrUnauthenticated) || errors.Is(err, auth.ErrUnavailable) {
			return actor, err
		}
		return actor, errors.Join(auth.ErrUnavailable, err)
	}
	if actor.AccountID == "" || actor.AccountID != id.Subject || actor.TenantID.IsZero() || id.TenantID != "" && id.TenantID != actor.TenantID.String() {
		return iam.TenantActor{}, auth.ErrForbidden
	}
	if m != nil {
		m.mu.Lock()
		if m.actors == nil {
			m.actors = map[actorMemoKey]iam.TenantActor{}
		}
		m.actors[key] = actor
		m.mu.Unlock()
	}
	return actor, nil
}

func (a authorization) admit(scope contentkit.Scope, v auth.Verified) error {
	if scope != a.cfg.Scope || v == nil {
		return auth.ErrForbidden
	}
	id := v.Identity()
	if id.Issuer != a.cfg.Issuer || id.Subject == "" {
		return auth.ErrForbidden
	}
	// A foreign directory's user belongs to the tenant its verified claim
	// names; one without that claim, or of another tenant, is refused. Native
	// cross-tenant operators resolve through the live TenantActors.
	if a.cfg.Issuer != a.cfg.PermissionAuthority && id.SubjectKind == auth.SubjectUser && (id.TenantID == "" || id.TenantID != scope.TenantID.String()) {
		return auth.ErrForbidden
	}
	bound := auth.Scope{}
	if b, ok := v.(auth.Bound); ok {
		bound = b.BoundScope()
	}
	if bound != (auth.Scope{}) && bound != a.cfg.AppScope && bound != a.cfg.TenantAdminScope && bound != a.root {
		return auth.ErrForbidden
	}
	if id.SubjectKind == auth.SubjectApplication && bound == (auth.Scope{}) {
		return auth.ErrForbidden
	}
	if id.SubjectKind != auth.SubjectUser && id.SubjectKind != auth.SubjectApplication {
		return auth.ErrForbidden
	}
	return nil
}

func (a authorization) Authorize(ctx context.Context, scope contentkit.Scope, v auth.Verified, target contentkit.PermissionTarget) (bool, error) {
	res, err := a.AuthorizeBatch(ctx, scope, v, []contentkit.PermissionTarget{target})
	if err != nil {
		return false, err
	}
	return res[0], nil
}

func (a authorization) AuthorizeBatch(ctx context.Context, scope contentkit.Scope, v auth.Verified, targets []contentkit.PermissionTarget) ([]bool, error) {
	out := make([]bool, len(targets))
	if len(targets) == 0 {
		return out, nil
	}
	if _, err := a.ResolveScopedActor(ctx, scope, v); err != nil {
		return nil, err
	}
	checker, ok := v.(auth.PermissionChecker)
	if !ok {
		return out, nil
	}

	type resolvedTarget struct {
		scope auth.Scope
		perm  string
		valid bool
	}
	resolved := make([]resolvedTarget, len(targets))
	var channelScopes []auth.Scope
	var needTenantAdmin bool
	for i, target := range targets {
		if target.ChannelID != "" {
			id, err := ChannelScopeID(scope, target.ChannelID)
			if err != nil {
				return nil, err
			}
			sc := auth.Scope{ID: id, Authority: a.cfg.PermissionAuthority}
			channelScopes = append(channelScopes, sc)
			resolved[i] = resolvedTarget{scope: sc, perm: target.Permission, valid: true}
			continue
		}
		// Avatars belong to the tenant account directory. App moderation grants
		// must not become permission to edit shared profiles in every app.
		if target.Permission == access.AvatarsWrite.String() {
			if a.cfg.TenantAdminScope == (auth.Scope{}) {
				continue
			}
			needTenantAdmin = true
			resolved[i] = resolvedTarget{scope: a.cfg.TenantAdminScope, perm: tenantAvatarPermission, valid: true}
			continue
		}
		permission := appPermissionMap[target.Permission]
		if permission == "" {
			continue
		}
		resolved[i] = resolvedTarget{scope: a.cfg.AppScope, perm: permission, valid: true}
	}
	if err := a.currentChannelGroups(ctx, channelScopes); err != nil {
		return nil, err
	}
	if needTenantAdmin {
		if err := a.currentGroup(ctx, a.cfg.TenantAdminScope, "tenant"); err != nil {
			return nil, err
		}
	}
	if batcher, ok := v.(auth.BatchPermissionChecker); ok {
		checks := make([]auth.PermissionCheck, 0, len(resolved))
		indices := make([]int, 0, len(resolved))
		for i, rt := range resolved {
			if !rt.valid {
				continue
			}
			checks = append(checks, auth.PermissionCheck{Scope: rt.scope, Permission: rt.perm})
			indices = append(indices, i)
		}
		if len(checks) == 0 {
			return out, nil
		}
		allowed, err := batcher.CanBatch(ctx, checks)
		if err != nil {
			return nil, err
		}
		if len(allowed) != len(indices) {
			return nil, auth.ErrUnavailable
		}
		for j, idx := range indices {
			out[idx] = allowed[j]
		}
		return out, nil
	}
	for i, rt := range resolved {
		if !rt.valid {
			continue
		}
		allowed, err := checker.Can(ctx, rt.scope, rt.perm)
		if err != nil {
			return nil, err
		}
		out[i] = allowed
	}
	return out, nil
}

// ChannelScopeID is a deterministic AuthKit group identity for a ContentKit
// channel in one tenant and app. Existing content IDs and stored auth_scope
// references stay unchanged; only the provider's authorization ID is derived.
func ChannelScopeID(scope contentkit.Scope, groupID string) (string, error) {
	if err := scope.Validate(); err != nil {
		return "", err
	}
	if groupID == "" || strings.TrimSpace(groupID) != groupID {
		return "", errors.New("contentkit/authkit: group ID is required")
	}
	return uuid.NewSHA1(uuid.NameSpaceURL, []byte("contentkit:group:"+scope.TenantID.String()+":"+scope.AppID.String()+":"+groupID)).String(), nil
}
