package entitystore

import (
	"context"
	"slices"

	"github.com/open-rails/authkit/auth"
	"github.com/open-rails/contentkit/access"
	entities "github.com/open-rails/contentkit/entities"
)

// ContentEditorEntities lists only this actor's owned or delegated content-writing
// entities. The scope directory is narrowed to this app and credential ceilings
// by heldScopes, as it is for Mine. It never enumerates catalog content.
func (s *Store) ContentEditorEntities(ctx context.Context, a auth.Authenticator, actor access.Actor) ([]entities.EntityID, error) {
	return s.contentAuthorityEntities(ctx, a, actor, access.ChannelContentWrite)
}

// ContentAuthorEntities returns channels where the current credential may read
// or edit its own posts. This does not confer authority over other authors.
func (s *Store) ContentAuthorEntities(ctx context.Context, a auth.Authenticator, actor access.Actor, editing bool) ([]entities.EntityID, error) {
	if editing {
		return s.contentAuthorityEntities(ctx, a, actor, access.ChannelContentEditOwn, access.ChannelContentWrite)
	}
	return s.contentAuthorityEntities(ctx, a, actor, access.ChannelContentEditOwn, access.ChannelContentWrite, access.ChannelContentCreate)
}

// ContentAuthorities resolves both content-writing (editor) channels and
// own-post readable (author) channels in a single scope lookup and SQL query.
func (s *Store) ContentAuthorities(ctx context.Context, a auth.Authenticator, actor access.Actor) (editors, authors []entities.EntityID, err error) {
	editors, authors = []entities.EntityID{}, []entities.EntityID{}
	if !actor.Member() {
		return editors, authors, nil
	}
	bound := s.As(a, actor)
	held, err := bound.heldScopes(ctx, actor, "channel", access.ChannelContentWrite, access.ChannelContentEditOwn, access.ChannelContentCreate)
	if err != nil || len(held) == 0 {
		return editors, authors, err
	}
	scopeIDs := make([]string, 0, len(held))
	for scope := range held {
		scopeIDs = append(scopeIDs, scope)
	}
	err = s.read(ctx, func(q Querier) error {
		rows, err := q.Query(ctx, `SELECT id, coalesce(auth_scope,'') FROM `+s.table("content_entities")+`
 WHERE tenant_id=$1 AND kind='channel' AND state='active' AND auth_scope=ANY($2::text[]) ORDER BY id`, s.tenant, scopeIDs)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id entities.EntityID
			var scope string
			if err := rows.Scan(&id, &scope); err != nil {
				return err
			}
			perms := held[scope]
			if len(perms) == 0 {
				continue
			}
			authors = append(authors, id)
			if slices.Contains(perms, access.ChannelContentWrite) {
				editors = append(editors, id)
			}
		}
		return rows.Err()
	})
	return editors, authors, err
}

func (s *Store) contentAuthorityEntities(ctx context.Context, a auth.Authenticator, actor access.Actor, permissions ...string) ([]entities.EntityID, error) {
	out := []entities.EntityID{}
	if !actor.Member() || len(permissions) == 0 {
		return out, nil
	}
	bound := s.As(a, actor)
	held, err := bound.heldScopes(ctx, actor, "channel", permissions...)
	if err != nil || len(held) == 0 {
		return out, err
	}
	scopeIDs := make([]string, 0, len(held))
	for scope := range held {
		scopeIDs = append(scopeIDs, scope)
	}
	err = s.read(ctx, func(q Querier) error {
		rows, err := q.Query(ctx, `SELECT id FROM `+s.table("content_entities")+`
 WHERE tenant_id=$1 AND kind='channel' AND state='active' AND auth_scope=ANY($2::text[]) ORDER BY id`, s.tenant, scopeIDs)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id entities.EntityID
			if err := rows.Scan(&id); err != nil {
				return err
			}
			out = append(out, id)
		}
		return rows.Err()
	})
	return out, err
}
