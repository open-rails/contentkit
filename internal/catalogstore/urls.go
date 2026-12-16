package catalogstore

import (
	"context"
	"net/http"
	"slices"
	"time"

	"github.com/open-rails/contentkit/access"
	"github.com/open-rails/contentkit/contenturl"
	"github.com/open-rails/contentkit/internal/gate"
	"github.com/open-rails/contentkit/internal/locationpolicy"
	"github.com/open-rails/contentkit/internal/resolve"
)

// Visibility is contenturl.RouterOptions.Visibility for content kinds: a
// page shows while its item is live for an anonymous visitor of the
// request's site, is Gone once a live item was deleted (or erased), is a
// Preview for a signed-in editor of an item not live yet (staff, authenticated authors),
// and is Hidden otherwise. Codes of other kinds are Hidden: the engine
// decides its entity kinds, and a code of a removed kind resolves nothing.
func (s *Store) Visibility(r *http.Request, links []contenturl.Link) ([]contenturl.Visibility, error) {
	return s.VisibilityFor(r.Context(), r.Host, gate.Actor(r.Context()), links)
}

// VisibilityFor evaluates Visibility without requiring an *http.Request.
// It resolves liveness and editor preview visibility in a single SQL pass
// without running entitlement Filter/Decide evaluations.
func (s *Store) VisibilityFor(ctx context.Context, host string, actor access.Actor, links []contenturl.Link) ([]contenturl.Visibility, error) {
	out := make([]contenturl.Visibility, len(links))
	var at map[string][]int
	var ids, kinds []string
	for i, l := range links {
		if _, ok := s.cfg.Kinds[l.ContentKind]; !ok || l.TenantID != s.tenant {
			continue
		}
		out[i] = contenturl.Gone
		if at == nil {
			at = make(map[string][]int, len(links))
		}
		if _, seen := at[l.ContentID]; !seen {
			ids, kinds = append(ids, l.ContentID), append(kinds, l.ContentKind)
		}
		at[l.ContentID] = append(at[l.ContentID], i)
	}
	if len(ids) == 0 {
		return out, nil
	}
	domain, _ := s.cfg.DomainFor(host)
	policies, err := s.domainCache.Resolve(ctx, s.reader(ctx), s.t.entities, s.tenant, domain, s.cfg.ContentFilters.AppliesTo)
	if err != nil {
		return nil, err
	}
	locations, err := s.locationCache.Resolve(ctx, s.reader(ctx), s.schema, s.tenant, locationpolicy.DomainName(domain.Name), actor.IP)
	if err != nil {
		return nil, err
	}
	now := s.now()
	management := resolve.EditorRead(ctx)

	type urlItem struct {
		owner           string
		creator         bool
		live            bool
		hasReadyInScope bool
		hasAnyFacet     bool
	}
	items := make(map[string]*urlItem, len(ids))
	rows, err := s.reader(ctx).Query(ctx, `SELECT c.id, c.state = 'deleted', c.published, coalesce(c.owner_entity_id, ''),
 (coalesce(c.created_by, '') = $4 AND $4 <> ''),
 f.version_id, coalesce(f.kind, ''), coalesce(f.released, false), f.live_from, coalesce(ver.state = 'deleted', false), f.entity_ids,
 (f.version_id IS NOT NULL AND (f.owner_entity_id IS NULL OR EXISTS(SELECT 1 FROM `+s.t.entities+` sc
  WHERE sc.tenant_id = f.tenant_id AND sc.id = f.owner_entity_id AND sc.kind = 'channel'
   AND ((sc.state = 'active' AND sc.auth_scope IS NOT NULL) OR (sc.state = 'deleted' AND f.deleted)))))
 FROM unnest($2::text[], $3::text[]) AS l(id, kind)
 JOIN `+s.t.items+` c ON c.tenant_id = $1 AND c.id = l.id AND c.kind = l.kind
 LEFT JOIN `+s.t.facets+` f ON f.tenant_id = c.tenant_id AND f.content_id = c.id
 LEFT JOIN `+s.t.versions+` ver ON ver.tenant_id = f.tenant_id AND ver.id = f.version_id`,
		s.tenant, ids, kinds, viewerID(actor))
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id, owner, fKind string
		var contentDeleted, published, isCreator, released, verDeleted, channelReady bool
		var versionID *string
		var liveFrom *time.Time
		var entityIDs []string
		if err := rows.Scan(&id, &contentDeleted, &published, &owner, &isCreator,
			&versionID, &fKind, &released, &liveFrom, &verDeleted, &entityIDs, &channelReady); err != nil {
			rows.Close()
			return nil, err
		}
		if contentDeleted && published {
			continue
		}
		it := items[id]
		if it == nil {
			it = &urlItem{owner: owner, creator: isCreator}
			items[id] = it
		}
		if versionID == nil {
			continue
		}
		it.hasAnyFacet = true
		inScope := locations.Allows(id, entityIDs, owner) && policies.Allows(fKind, entityIDs)
		if channelReady {
			if management || inScope {
				it.hasReadyInScope = true
			}
			if !contentDeleted && !verDeleted && released && (liveFrom == nil || !liveFrom.After(now)) && inScope {
				it.live = true
			}
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	set := func(id string, vis contenturl.Visibility) {
		for _, i := range at[id] {
			out[i] = vis
		}
	}
	var hidden []string
	for id, it := range items {
		if it.live {
			set(id, contenturl.Visible)
		} else {
			set(id, contenturl.Hidden)
			hidden = append(hidden, id)
		}
	}
	if len(hidden) == 0 || actor.Anonymous {
		return out, nil
	}

	root, err := s.viewerRootRights(ctx, actor)
	if err != nil {
		s.log.WarnContext(ctx, "catalog: staff check failed; reading as a non-staff viewer", "err", err)
		root = viewerRootRights{}
	}
	staff := root.staff.view || root.staff.write
	var editors, ownWriteCh map[string]bool
	if !root.staff.write {
		var editorChannels, authoredChannels []string
		for _, id := range hidden {
			it := items[id]
			if !it.hasReadyInScope && !(management && staff && it.hasAnyFacet) {
				continue
			}
			if it.owner != "" {
				if !slices.Contains(editorChannels, it.owner) {
					editorChannels = append(editorChannels, it.owner)
				}
				if it.creator && actor.Member() && !slices.Contains(authoredChannels, it.owner) {
					authoredChannels = append(authoredChannels, it.owner)
				}
			}
		}
		if len(editorChannels) > 0 {
			editors = s.readEditors(ctx, actor, editorChannels)
		}
		if len(authoredChannels) > 0 {
			var ownErr error
			if ownWriteCh, ownErr = s.entityOwnAllowed(ctx, s.pool, actor, authoredChannels, true); ownErr != nil {
				s.log.WarnContext(ctx, "catalog: own-edit channel authority unavailable", "err", ownErr)
			}
		}
	}
	for _, id := range hidden {
		it := items[id]
		hasVisibleFacet := it.hasReadyInScope || (management && staff && it.hasAnyFacet)
		if !hasVisibleFacet {
			continue
		}
		personalWrite := it.creator && ((it.owner == "" && root.ownEdit) || (it.owner != "" && ownWriteCh[it.owner]))
		if root.staff.write || personalWrite || editors[it.owner] {
			set(id, contenturl.Preview)
		}
	}
	return out, nil
}
