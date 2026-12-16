package contentkit

import (
	"context"

	"github.com/open-rails/contentkit/access"
	"github.com/open-rails/contentkit/contenturl"
	"github.com/open-rails/contentkit/entities"
	entitystore "github.com/open-rails/contentkit/internal/entitystore"
)

// codeVisibility composes the catalog's content policy with the entity
// store's ordinary public reads in a single partition pass. Management-only
// entities never acquire a public identity or slug through the shared code
// resolver.
func (e *Engine) codeVisibility(ctx context.Context, host string, actor access.Actor, links []contenturl.Link) ([]contenturl.Visibility, error) {
	visible, err := e.catalog.VisibilityFor(ctx, host, actor, links)
	if err != nil {
		return nil, err
	}
	tenant := e.cfg.Scope.AppID.String()
	var (
		channelIndices map[string][]int
		channelIDs     []string
		entityIndices  map[entities.EntityID][]int
		entityIDs      []entities.EntityID
	)
	for i, link := range links {
		if link.ContentKind == "channel" {
			visible[i] = contenturl.Hidden
			if e.cfg.Content.Channels == nil || link.TenantID != tenant {
				continue
			}
			if channelIndices == nil {
				channelIndices = map[string][]int{}
			}
			if _, ok := channelIndices[link.ContentID]; !ok {
				channelIDs = append(channelIDs, link.ContentID)
			}
			channelIndices[link.ContentID] = append(channelIndices[link.ContentID], i)
			continue
		}
		if _, content := e.cfg.Content.Kinds[link.ContentKind]; content {
			continue
		}
		if _, entity := e.cfg.Content.EntityKinds[link.ContentKind]; !entity {
			continue
		}
		visible[i] = contenturl.Hidden
		if link.TenantID != tenant {
			continue
		}
		if entityIndices == nil {
			entityIndices = map[entities.EntityID][]int{}
		}
		id := entities.EntityID(link.ContentID)
		if _, seen := entityIndices[id]; !seen {
			entityIDs = append(entityIDs, id)
		}
		entityIndices[id] = append(entityIndices[id], i)
	}
	if len(channelIDs) > 0 {
		cards, err := e.channels.As(e.auth, actor).Cards(ctx, channelIDs, "")
		if err != nil {
			return nil, err
		}
		for _, card := range cards {
			for _, i := range channelIndices[card.ID] {
				visible[i] = contenturl.Visible
			}
		}
	}
	if len(entityIDs) > 0 {
		cards, err := e.entities.As(e.auth, actor).Cards(ctx, entityIDs, entitystore.CardOptions{Visible: true})
		if err != nil {
			return nil, err
		}
		for _, card := range cards {
			for _, i := range entityIndices[card.ID] {
				if links[i].ContentKind == card.Kind {
					visible[i] = contenturl.Visible
				}
			}
		}
	}
	return visible, nil
}
