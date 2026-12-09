package authkit

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/open-rails/authkit"
	"github.com/open-rails/authkit/iam"
	"github.com/open-rails/contentkit"
	"github.com/open-rails/contentkit/entities"
)

// ParseScope parses and validates persisted deployment identity without
// generating or provisioning new IDs. Empty, malformed, zero, or identical
// tenant and app UUIDs are refused.
func ParseScope(tenantID, appID string) (contentkit.Scope, error) {
	tenant, err := contentkit.ParseTenantID(tenantID)
	if err != nil {
		return contentkit.Scope{}, fmt.Errorf("contentkit/authkit: tenant_id: %w", err)
	}
	app, err := contentkit.ParseAppID(appID)
	if err != nil {
		return contentkit.Scope{}, fmt.Errorf("contentkit/authkit: app_id: %w", err)
	}
	if tenant.String() == app.String() {
		return contentkit.Scope{}, errors.New("contentkit/authkit: tenant_id and app_id must differ")
	}
	return contentkit.Scope{TenantID: tenant, AppID: app}, nil
}

// NewAppAuthorization binds a ContentKit app to its pre-provisioned AuthKit
// app and tenant groups and returns both the Authorization policy and the
// app-isolated channel scope provider. It never creates groups and never
// promotes root permissions implicitly.
func NewAppAuthorization(ctx context.Context, client *authkit.Client, scope contentkit.Scope) (contentkit.Authorization, entities.Scopes, error) {
	if ctx == nil {
		return nil, nil, errors.New("contentkit/authkit: context is required")
	}
	if err := scope.Validate(); err != nil {
		return nil, nil, err
	}
	if scope.TenantID.String() == scope.AppID.String() {
		return nil, nil, errors.New("contentkit/authkit: tenant_id and app_id must differ")
	}
	if client == nil {
		return nil, nil, errors.New("contentkit/authkit: authkit client is required")
	}
	app, err := client.Scope(ctx, iam.GroupByID(scope.AppID.String()))
	if err != nil {
		return nil, nil, fmt.Errorf("contentkit/authkit: content app group must be provisioned before startup: %w", err)
	}
	tenant, err := client.Scope(ctx, iam.GroupByID(scope.TenantID.String()))
	if err != nil {
		return nil, nil, fmt.Errorf("contentkit/authkit: content tenant group must be provisioned before startup: %w", err)
	}
	policy, err := NewAuthorization(ctx, client, AuthorizationConfig{
		Scope:            scope,
		Issuer:           app.Authority,
		AppScope:         app,
		TenantAdminScope: tenant,
		TenantActors:     client,
	})
	if err != nil {
		return nil, nil, err
	}
	scopes, err := AppScopes(client, scope)
	if err != nil {
		return nil, nil, err
	}
	return policy, scopes, nil
}

// ResolveChannelGroup resolves the app-isolated AuthKit channel group for a
// single configured, unowned channel identified by slug. It never creates
// channels or groups.
func ResolveChannelGroup(ctx context.Context, ckClient *contentkit.Client, akClient *authkit.Client, scope contentkit.Scope, slug string) (iam.Group, error) {
	if ctx == nil {
		return iam.Group{}, errors.New("contentkit/authkit: context is required")
	}
	if ckClient == nil {
		return iam.Group{}, errors.New("contentkit/authkit: contentkit client is required")
	}
	if akClient == nil {
		return iam.Group{}, errors.New("contentkit/authkit: authkit client is required")
	}
	if err := scope.Validate(); err != nil {
		return iam.Group{}, err
	}
	if scope.TenantID.String() == scope.AppID.String() {
		return iam.Group{}, errors.New("contentkit/authkit: tenant_id and app_id must differ")
	}
	if slug == "" || strings.TrimSpace(slug) != slug {
		return iam.Group{}, errors.New("contentkit/authkit: channel slug is required")
	}

	page, err := ckClient.GetManageChannels(ctx, contentkit.GetManageChannelsQuery{Slug: slug, Limit: 2})
	if err != nil {
		return iam.Group{}, err
	}
	if len(page.Channels) != 1 {
		return iam.Group{}, fmt.Errorf("contentkit/authkit: channel %q must resolve to exactly one migrated channel (found %d)", slug, len(page.Channels))
	}
	ch, err := ckClient.GetManageChannel(ctx, string(page.Channels[0].ID), contentkit.GetManageChannelQuery{})
	if err != nil {
		return iam.Group{}, err
	}
	if ch.OwnerUserID != "" || ch.AuthScope == "" {
		return iam.Group{}, fmt.Errorf("contentkit/authkit: channel %q authorization scope must be migrated first", slug)
	}
	id, err := ChannelScopeID(scope, string(ch.ID))
	if err != nil {
		return iam.Group{}, err
	}
	group, err := akClient.Groups().Get(ctx, iam.GroupByID(id))
	if err != nil {
		return iam.Group{}, err
	}
	if group.DeletedAt != nil || group.Persona.String() != "channel" || group.TenantID.String() != scope.TenantID.String() {
		return iam.Group{}, fmt.Errorf("contentkit/authkit: channel %q group has a different authorization scope", slug)
	}
	return group, nil
}
