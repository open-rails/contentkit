// Package authkit binds ContentKit channels to AuthKit permission groups.
// Host-defined roles use access.ChannelPermissions; current group authority
// controls authoring independently of descriptive metadata and paid readership.
package authkit

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/open-rails/authkit"
	"github.com/open-rails/authkit/auth"
	"github.com/open-rails/authkit/iam"

	"github.com/open-rails/contentkit"
	"github.com/open-rails/contentkit/access"
	"github.com/open-rails/contentkit/entities"
)

// Client is what AppScopes needs of AuthKit: *authkit.Client.
type Client interface {
	Persona(name string) (iam.Persona, error)
	Groups() *authkit.GroupsClient
	Permission(text string) (iam.Perm, error)
	EffectivePermissions(ctx context.Context, who auth.Identity, refs []iam.GroupRef) (map[string][]iam.Perm, error)
}

var _ Client = (*authkit.Client)(nil)

// AppScopes isolates provider authorization groups even when two apps reuse a
// content group ID. Existing content references remain unchanged.
func AppScopes(c Client, scope contentkit.Scope) (entities.Scopes, error) {
	if err := scope.Validate(); err != nil {
		return nil, err
	}
	if c == nil {
		return nil, errors.New("contentkit/authkit: scope client is required")
	}
	if _, ok := c.(effectiveScopeClient); !ok {
		return nil, errors.New("contentkit/authkit: app scopes require effective Can")
	}
	return scopes{c: c, app: scope}, nil
}

type scopes struct {
	c   Client
	app contentkit.Scope
}

// ContentKitScope identifies the app binding of this provider.
func (s scopes) ContentKitScope() (string, string) {
	return s.app.TenantID.String(), s.app.AppID.String()
}

type effectiveScopeClient interface {
	Can(context.Context, auth.Identity, iam.GroupRef, iam.Perm) (bool, error)
}

func (s scopes) providerID(id string) (string, error) {
	return ChannelScopeID(s.app, id)
}

// Provision creates each scope as a group of its kind's persona, its owner
// seeded with the persona's owner role; one that exists live is kept as it
// is. A scope retired before is refused unless Restore is explicit; restoring
// a group starts a new team with its owner.
func (s scopes) Provision(ctx context.Context, list []entities.Scope) error {
	for _, sc := range list {
		if sc.Kind != "channel" {
			return errors.New("contentkit/authkit: authorization groups are only for channels")
		}
		id, err := s.providerID(sc.ID)
		if err != nil {
			return err
		}
		persona, err := s.c.Persona(sc.Kind)
		if err != nil {
			return fmt.Errorf("authkit: persona of group kind %s: %w", sc.Kind, err)
		}
		g := iam.NewGroup{ID: id, Persona: persona}
		if g.TenantID, err = iam.ParseTenantID(s.app.TenantID.String()); err != nil {
			return err
		}
		if sc.Owner != "" {
			owner := iam.UserSubject(sc.Owner)
			g.Owner = &owner
		}
		_, err = s.c.Groups().Create(ctx, g)
		if errors.Is(err, iam.ErrGroupConflict) {
			ref := iam.GroupByID(id)
			old, gerr := s.c.Groups().Get(ctx, ref)
			if !sc.Restore || gerr != nil || old.DeletedAt == nil || old.Persona != persona || old.TenantID != g.TenantID {
				return errors.Join(fmt.Errorf("authkit: scope %s is another group", sc.ID), err, gerr)
			}
			if err = s.c.Groups().Purge(ctx, ref); err == nil {
				_, err = s.c.Groups().Create(ctx, g)
			}
		}
		if err != nil {
			return fmt.Errorf("authkit: provision scope %s: %w", sc.ID, err)
		}
	}
	return nil
}

// Retire soft-deletes each scope: it stops resolving and granting at once.
func (s scopes) Retire(ctx context.Context, ids []string) error {
	for _, id := range ids {
		id, err := s.providerID(id)
		if err != nil {
			return err
		}
		group, err := s.c.Groups().Get(ctx, iam.GroupByID(id))
		if errors.Is(err, iam.ErrGroupNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		if group.TenantID.String() != s.app.TenantID.String() {
			return auth.ErrForbidden
		}
		if err := s.c.Groups().Delete(ctx, iam.GroupByID(id)); err != nil && !errors.Is(err, iam.ErrGroupNotFound) {
			return fmt.Errorf("authkit: retire scope %s: %w", id, err)
		}
	}
	return nil
}

func (s scopes) HoldingScopes(ctx context.Context, user string, kinds, ids []string) (map[string][]string, error) {
	out := map[string][]string{}
	if len(ids) == 0 || !slices.Contains(kinds, "channel") {
		return out, nil
	}
	// Pre-resolve the 6 channel permissions once instead of re-parsing inside each group loop.
	type channelPerm struct {
		name string
		perm iam.Perm
	}
	rawNames := access.ChannelPermissions()
	channelPerms := make([]channelPerm, len(rawNames))
	for i, name := range rawNames {
		perm, err := s.c.Permission(name)
		if err != nil {
			return nil, err
		}
		channelPerms[i] = channelPerm{name: name, perm: perm}
	}

	tenantStr := s.app.TenantID.String()
	// Query current effective grants in bounded batches. Visiting every local
	// channel with Can once per capability makes an ordinary member's reads
	// proportional to every channel in the app, even when they hold no grants.
	// EffectivePermissions includes inherited authority; membership-only filtering
	// would incorrectly lose those grants. The entity store still intersects
	// these user candidates with the request's original verified credential.
	const batchSize = 1000
	for len(ids) > 0 {
		n := min(len(ids), batchSize)
		refs := make([]iam.GroupRef, 0, n)
		localIDs := make(map[string]string, n)
		for _, id := range ids[:n] {
			providerID, err := s.providerID(id)
			if err != nil {
				return nil, err
			}
			if _, duplicate := localIDs[providerID]; !duplicate {
				refs = append(refs, iam.GroupByID(providerID))
				localIDs[providerID] = id
			}
		}
		grants, err := s.c.EffectivePermissions(ctx, iam.UserIdentity(user), refs)
		if err != nil {
			return nil, err
		}
		matchedIDs := make([]string, 0, len(grants))
		for providerID, permissions := range grants {
			if _, asked := localIDs[providerID]; asked && len(permissions) > 0 {
				matchedIDs = append(matchedIDs, providerID)
			}
		}
		if len(matchedIDs) > 0 {
			groups, err := s.c.Groups().GetMany(ctx, matchedIDs)
			if err != nil {
				return nil, err
			}
			for _, providerID := range matchedIDs {
				group, ok := groups[providerID]
				if !ok || group.DeletedAt != nil || group.Persona.String() != "channel" || group.TenantID.String() != tenantStr {
					continue
				}
				id := localIDs[providerID]
				permissions := grants[providerID]
				for _, cp := range channelPerms {
					if slices.ContainsFunc(permissions, func(g iam.Perm) bool { return g.Covers(cp.perm) }) {
						out[id] = append(out[id], cp.name)
					}
				}
			}
		}
		ids = ids[n:]
	}
	return out, nil
}
