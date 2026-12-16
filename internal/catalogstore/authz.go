package catalogstore

import (
	"context"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/authkit/auth"
	"github.com/open-rails/contentkit/access"
	catalog "github.com/open-rails/contentkit/catalog"
	"github.com/open-rails/contentkit/entities"
	"github.com/open-rails/contentkit/internal/gate"
)

// staffRights are the actor's root permissions over content.
type staffRights struct{ write, view bool }

// viewerRootRights batches staff and app-level own-content checks into a single
// gate.CanBatch round-trip.
type viewerRootRights struct {
	staff     staffRights
	ownEdit   bool
	ownCreate bool
}

func (s *Store) staffWrite(ctx context.Context, actor access.Actor) (bool, error) {
	if actor.Anonymous || actor.ID == "" {
		return false, nil
	}
	ok, err := gate.Can(ctx, s.guard.Auth, actor, string(access.ContentWrite))
	if err != nil {
		return false, &catalog.AuthError{Err: err}
	}
	return ok, nil
}

// ownAuthorSQL returns the SQL predicate matching content items authored by
// userParam with own-content authority (app-level appParam or channel-level
// channelsParam). Every branch guards nullable columns so it is always a
// non-NULL boolean in both WHERE and SELECT lists.
func ownAuthorSQL(alias, userParam, appParam, channelsParam string) string {
	return "(" + alias + ".created_by IS NOT NULL AND " + alias + ".created_by=" + userParam + " AND " + userParam + "<>'' AND ((" + alias + ".owner_entity_id IS NULL AND " + appParam + "::boolean) OR (" + alias + ".owner_entity_id IS NOT NULL AND " + alias + ".owner_entity_id=ANY(" + channelsParam + "::text[]))))"
}

// ownOrEditorSQL returns the SQL predicate matching content items editable by
// editorsParam or authored by userParam with own-content authority.
func ownOrEditorSQL(alias, userParam, appParam, channelsParam, editorsParam string) string {
	return "(" + alias + ".owner_entity_id=ANY(" + editorsParam + "::text[]) OR " + ownAuthorSQL(alias, userParam, appParam, channelsParam) + ")"
}

func (s *Store) viewerRootRights(ctx context.Context, actor access.Actor) (viewerRootRights, error) {
	if actor.Anonymous || actor.ID == "" {
		return viewerRootRights{}, nil
	}
	checks := []gate.ScopedCheck{
		{Permission: string(access.ContentWrite)},
		{Permission: string(access.ContentViewRestricted)},
	}
	if actor.Member() {
		checks = append(checks,
			gate.ScopedCheck{Permission: string(access.ContentEditOwn)},
			gate.ScopedCheck{Permission: string(access.ContentCreate)},
		)
	}
	res, err := gate.CanBatch(ctx, s.guard.Auth, actor, checks)
	if err != nil {
		return viewerRootRights{}, &catalog.AuthError{Err: err}
	}
	out := viewerRootRights{staff: staffRights{write: res[0], view: res[1]}}
	if len(res) == 4 {
		out.ownEdit, out.ownCreate = res[2], res[3]
	}
	return out, nil
}

// groupEditor reports, per owner entity, whether actor edits its content: a
// holder of access.ChannelContentWrite in its AuthKit scope.
func (s *Store) entityEditor(ctx context.Context, q Querier, actor access.Actor, entityIDs []string) (map[string]bool, error) {
	return s.entityAllowed(ctx, q, actor, entityIDs, false)
}

// entityAllowed keeps narrow creation separate from broad channel editorship,
// evaluating all candidate channels in one batched gate.CanBatch call.
func (s *Store) entityAllowed(ctx context.Context, q Querier, actor access.Actor, entityIDs []string, creating bool) (map[string]bool, error) {
	perms := []string{access.ChannelContentWrite}
	if creating {
		perms = append(perms, access.ChannelContentCreate)
	}
	return s.entityPermitted(ctx, q, actor, entityIDs, perms)
}

// entityOwnAllowed checks, per specific channel ID, whether actor holds
// own-post read or edit authority in that channel in one batched CanBatch call.
func (s *Store) entityOwnAllowed(ctx context.Context, q Querier, actor access.Actor, entityIDs []string, editing bool) (map[string]bool, error) {
	if !actor.Member() || len(entityIDs) == 0 {
		return map[string]bool{}, nil
	}
	perms := []string{access.ChannelContentEditOwn, access.ChannelContentWrite}
	if !editing {
		perms = append(perms, access.ChannelContentCreate)
	}
	return s.entityPermitted(ctx, q, actor, entityIDs, perms)
}

func (s *Store) entityPermitted(ctx context.Context, q Querier, actor access.Actor, entityIDs []string, perms []string) (map[string]bool, error) {
	out := map[string]bool{}
	if actor.Anonymous || actor.ID == "" || len(entityIDs) == 0 || len(perms) == 0 {
		return out, nil
	}
	rows, err := q.Query(ctx, `SELECT id, coalesce(auth_scope, '') FROM `+s.t.entities+`
 WHERE tenant_id = $1 AND id = ANY($2) AND kind = 'channel' AND state = 'active' AND auth_scope IS NOT NULL`, s.tenant, entityIDs)
	if err != nil {
		return nil, err
	}
	type channelScope struct{ id, scope string }
	var found []channelScope
	for rows.Next() {
		var cs channelScope
		if err := rows.Scan(&cs.id, &cs.scope); err != nil {
			rows.Close()
			return nil, err
		}
		if cs.scope != "" {
			found = append(found, cs)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(found) == 0 {
		return out, nil
	}
	checks := make([]gate.ScopedCheck, 0, len(found)*len(perms))
	for _, cs := range found {
		for _, perm := range perms {
			checks = append(checks, gate.ScopedCheck{Channel: cs.scope, Permission: perm})
		}
	}
	res, err := gate.CanBatch(ctx, s.guard.Auth, actor, checks)
	if err != nil {
		return nil, &catalog.AuthError{Err: err}
	}
	stride := len(perms)
	for i, cs := range found {
		allowed := false
		for j := range stride {
			if res[i*stride+j] {
				allowed = true
				break
			}
		}
		out[cs.id] = allowed
	}
	return out, nil
}

// readEditors is groupEditor for reads: a check that fails answers "not an
// editor", logged, so it never fails a read of what the rule shows anyway.
func (s *Store) readEditors(ctx context.Context, actor access.Actor, entityIDs []string) map[string]bool {
	editors, err := s.entityEditor(ctx, s.pool, actor, entityIDs)
	if err != nil {
		s.log.WarnContext(ctx, "catalog: owner-group editor check failed; reading as a non-editor", "groups", entityIDs, "err", err)
		return map[string]bool{}
	}
	return editors
}

// owned is what authorizing a write learned about one content item.
type owned struct {
	id, kind, state, ownerEntity string
}

// grants are the provider's answers a write needs, asked before its
// transaction: the provider may share the pool, so a transaction must never
// hold a connection and row locks while waiting on it. They last one write.
type grants struct {
	staff staffRights
	own   ownAccess
	// editors are the owner entities the rows named when asked, and whether
	// the actor edits each.
	editors map[string]bool
}

// grantsFor asks the provider what writing ids needs, before any
// transaction: staff rights, else target-first editorship and own-edit
// authority for only the owner entities the rows name now, read without
// locking. authorize rechecks them under the lock.
func (s *Store) grantsFor(ctx context.Context, actor access.Actor, ids []string) (grants, error) {
	var g grants
	root, err := s.viewerRootRights(ctx, actor)
	if err != nil {
		return g, err
	}
	g.staff = root.staff
	if g.staff.write {
		return g, nil
	}
	g.own = ownAccess{app: root.ownEdit, entities: []string{}}
	rows, err := s.pool.Query(ctx, `SELECT DISTINCT owner_entity_id FROM `+s.t.items+`
 WHERE tenant_id = $1 AND id = ANY($2) AND owner_entity_id IS NOT NULL`, s.tenant, ids)
	if err != nil {
		return g, err
	}
	ownerIDs, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return g, err
	}
	if len(ownerIDs) == 0 {
		return g, nil
	}
	// Resolve channel scopes once and batch ChannelContentWrite + ChannelContentEditOwn in 1 CanBatch call.
	scopeRows, err := s.pool.Query(ctx, `SELECT id, coalesce(auth_scope, '') FROM `+s.t.entities+`
 WHERE tenant_id = $1 AND id = ANY($2) AND kind = 'channel' AND state = 'active' AND auth_scope IS NOT NULL`, s.tenant, ownerIDs)
	if err != nil {
		return g, err
	}
	type channelScope struct{ id, scope string }
	var found []channelScope
	for scopeRows.Next() {
		var cs channelScope
		if err := scopeRows.Scan(&cs.id, &cs.scope); err != nil {
			scopeRows.Close()
			return g, err
		}
		if cs.scope != "" {
			found = append(found, cs)
		}
	}
	scopeRows.Close()
	if err := scopeRows.Err(); err != nil {
		return g, err
	}
	if len(found) == 0 {
		return g, nil
	}
	checks := make([]gate.ScopedCheck, 0, len(found)*2)
	for _, cs := range found {
		checks = append(checks,
			gate.ScopedCheck{Channel: cs.scope, Permission: access.ChannelContentWrite},
			gate.ScopedCheck{Channel: cs.scope, Permission: access.ChannelContentEditOwn},
		)
	}
	res, err := gate.CanBatch(ctx, s.guard.Auth, actor, checks)
	if err != nil {
		return g, &catalog.AuthError{Err: err}
	}
	g.editors = make(map[string]bool, len(found))
	for i, cs := range found {
		writeOK, ownOK := res[i*2], res[i*2+1]
		g.editors[cs.id] = writeOK
		if actor.Member() && (writeOK || ownOK) {
			g.own.entities = append(g.own.entities, cs.id)
		}
	}
	return g, nil
}

// authorize locks ids for the write and refuses unless actor edits each: a
// root:content:write holder, its authenticated author or an editor of its owner
// entity, by g. An owner entity that changed since g was asked is not in it,
// so refuses. A missing id is ErrNotFound.
func (s *Store) authorize(ctx context.Context, q Querier, actor access.Actor, ids []string, g grants) (map[string]owned, error) {
	ids = slices.Compact(slices.Sorted(slices.Values(ids)))
	rows, err := q.Query(ctx, `SELECT c.id, c.kind, c.state, coalesce(c.owner_entity_id, ''),
 (coalesce(c.created_by, '') = $3 AND $3 <> '')
 FROM `+s.t.items+` c WHERE c.tenant_id = $1 AND c.id = ANY($2) ORDER BY c.id FOR UPDATE`, s.tenant, ids, viewerID(actor))
	if err != nil {
		return nil, err
	}
	out := make(map[string]owned, len(ids))
	creator := map[string]bool{}
	for rows.Next() {
		var o owned
		var isCreator bool
		if err := rows.Scan(&o.id, &o.kind, &o.state, &o.ownerEntity, &isCreator); err != nil {
			rows.Close()
			return nil, err
		}
		out[o.id], creator[o.id] = o, isCreator
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, id := range ids {
		if _, ok := out[id]; !ok {
			return nil, ErrNotFound
		}
	}
	if g.staff.write {
		return out, s.recordBeforeEdit(ctx, q, ids, out)
	}
	for id, o := range out {
		if !(creator[id] && g.own.allows(o.ownerEntity)) && !g.editors[o.ownerEntity] {
			return nil, ErrForbidden
		}
	}
	return out, s.recordBeforeEdit(ctx, q, ids, out)
}

// authorizeCreate admits staff anywhere, personal creation outside channels,
// or a channel's owner/contributor/editor inside that specific channel.
func (s *Store) authorizeCreate(ctx context.Context, q Querier, actor access.Actor, ownerEntities []string) error {
	root, err := s.viewerRootRights(ctx, actor)
	if err != nil || root.staff.write {
		return err
	}
	if !actor.Member() {
		return ErrForbidden
	}
	if slices.Contains(ownerEntities, "") && !root.ownCreate {
		return ErrForbidden
	}
	allowed, err := s.entityAllowed(ctx, q, actor, ownerEntities, true)
	if err != nil {
		return err
	}
	for _, entity := range ownerEntities {
		if entity != "" && !allowed[entity] {
			return ErrForbidden
		}
	}
	return nil
}

func viewerID(a access.Actor) string {
	return a.AccountID
}

// ownAccess is evaluated once per request from current provider grants. The
// author ID is still required at each content row; it is not itself a grant.
type ownAccess struct {
	app      bool
	entities []string
}

func (a ownAccess) allows(channel string) bool {
	if channel == "" {
		return a.app
	}
	return slices.Contains(a.entities, channel)
}

// ownAppAccess checks only app-level own-content authority (unowned posts).
func (s *Store) ownAppAccess(ctx context.Context, actor access.Actor, editing bool) (bool, error) {
	if !actor.Member() {
		return false, nil
	}
	checks := []gate.ScopedCheck{{Permission: string(access.ContentEditOwn)}}
	if !editing {
		checks = append(checks, gate.ScopedCheck{Permission: string(access.ContentCreate)})
	}
	res, err := gate.CanBatch(ctx, s.guard.Auth, actor, checks)
	if err != nil {
		return false, &catalog.AuthError{Err: err}
	}
	return res[0] || (!editing && len(res) > 1 && res[1]), nil
}

// ownAccess enumerates channels where actor holds own-content authority.
// Reserved for user-first listing queries (/manage, discovery Listed); direct
// item reads and writes use target-first checks on the fetched items' channels.
func (s *Store) ownAccess(ctx context.Context, actor access.Actor, editing bool) (ownAccess, error) {
	out := ownAccess{entities: []string{}}
	if !actor.Member() {
		return out, nil
	}
	app, err := s.ownAppAccess(ctx, actor, editing)
	if err != nil {
		return out, err
	}
	out.app = app
	if source, ok := s.entities.(interface {
		ContentAuthorEntities(context.Context, auth.Authenticator, access.Actor, bool) ([]entities.EntityID, error)
	}); ok {
		ids, err := source.ContentAuthorEntities(ctx, s.guard.Auth, actor, editing)
		if err != nil {
			return out, &catalog.AuthError{Err: err}
		}
		for _, id := range ids {
			out.entities = append(out.entities, string(id))
		}
	}
	return out, nil
}
