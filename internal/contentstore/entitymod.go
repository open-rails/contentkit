package contentstore

import (
	"context"
	"errors"
	"net/http"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/contentkit/access"
	content "github.com/open-rails/contentkit/content"
	"github.com/open-rails/contentkit/contentref"
	"github.com/open-rails/contentkit/internal/gate"
	"github.com/open-rails/contentkit/internal/httpapi"
	"github.com/open-rails/contentkit/internal/resolve"
	"github.com/open-rails/contentkit/internal/versionid"
)

// groupModerator admits actor as a comment moderator of g.
func (rt *Runtime) entityModerator(ctx context.Context, actor access.Actor, g *resolve.Channel) error {
	if g == nil {
		return errForbidden
	}
	ok, err := gate.ChannelEditor(ctx, rt.guard.Auth, actor, g.Scope, access.ChannelCommentsModerate)
	switch {
	case err != nil:
		return &content.AuthError{Err: err}
	case !ok:
		return errForbidden
	}
	return nil
}

// moderates admits actor as a comment moderator of ref's owner entity.
func (rt *Runtime) moderates(ctx context.Context, actor access.Actor, ref contentref.ContentRef) error {
	res, err := resolve.One(ctx, rt.resolver, ref, actor)
	if err != nil {
		return err
	}
	return rt.entityModerator(ctx, actor, res.Channel)
}

// loadForModeration resolves a live comment for a moderator: a
// root:comments:moderate holder or its target's entity comment moderators,
// not its author as such. scope is the reference that authorized an entity
// moderator, which the write must find unchanged under its locks; nil for a
// root:comments:moderate holder.
func (c *comments) loadForModeration(ctx context.Context, actor access.Actor, cid string) (t writeTarget, scope *contentref.ContentKey, err error) {
	if actor.Anonymous || actor.ID == "" {
		return writeTarget{}, nil, errUnauthorized
	}
	t, err = c.loadComment(ctx, cid)
	if err != nil {
		return t, nil, err
	}
	err = c.rt.requirePerm(ctx, actor, access.CommentsModerate)
	if !errors.Is(err, errForbidden) {
		return t, nil, err
	}
	if err := c.rt.moderates(ctx, actor, t.ref); err != nil {
		return t, nil, err
	}
	k := t.ref.Key()
	return t, &k, nil
}

// stillOn refuses a group moderator's write once cid has moved off the
// reference that authorized it. Call it with cid's row locked.
func (c *comments) stillOn(ctx context.Context, tx pgx.Tx, cid string, scope *contentref.ContentKey) error {
	if scope == nil {
		return nil
	}
	var k contentref.ContentKey
	err := tx.QueryRow(ctx, `SELECT `+keyCols+` FROM `+c.s.t.comments+` WHERE id = $1 AND tenant_id = $2`, cid, c.s.tenant).
		Scan(&k.TenantID, &k.ContentKind, &k.ContentID, versionid.Into(&k.ContentVersionID))
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if k != *scope {
		return ErrForbidden
	}
	return nil
}

// hold takes a published comment out of its thread for review: it shows to
// its author only until released or deleted.
func (c *comments) hold(ctx context.Context, actor access.Actor, cid string) error {
	_, scope, err := c.loadForModeration(ctx, actor, cid)
	if err != nil {
		return err
	}
	tx, err := c.s.beginMutation(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := c.rt.lockErasureSubject(ctx, tx, actor.ID); err != nil {
		return err
	}
	by, err := c.rt.provenance(ctx, tx, actor.ID)
	if err != nil {
		return err
	}
	if err := c.lockThread(ctx, tx, cid); err != nil {
		return err
	}
	if err := c.stillOn(ctx, tx, cid, scope); err != nil {
		return err
	}
	var hidden bool
	var replyTo *string
	var k contentref.ContentKey
	err = tx.QueryRow(ctx, `UPDATE `+c.s.t.comments+` SET moderation = 'held', moderation_reason = 'held by a moderator',
		moderated_by = NULLIF($3, ''), moderated_at = now(), moderation_revision = moderation_revision + 1, updated_at = now()
		WHERE id = $1 AND tenant_id = $2 AND deleted_at IS NULL AND moderation = 'approved'
		RETURNING reply_to_id::text, author_hidden, `+keyCols, cid, c.s.tenant, by).Scan(&replyTo, &hidden, &k.TenantID, &k.ContentKind, &k.ContentID, versionid.Into(&k.ContentVersionID))
	if errors.Is(err, pgx.ErrNoRows) {
		return httpError{status: http.StatusConflict, msg: "only a published comment is held"}
	}
	if err != nil {
		return err
	}
	if !hidden {
		if err := c.count(ctx, tx, replyTo, k, -1); err != nil {
			return err
		}
	}
	if err := c.withdrawNotices(ctx, tx, cid); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// release publishes a held comment, as a reviewer's approval does.
func (c *comments) release(ctx context.Context, actor access.Actor, cid string) error {
	t, scope, err := c.loadForModeration(ctx, actor, cid)
	if err != nil {
		return err
	}
	return c.resolve(ctx, cid, content.ModerationApproved, content.ReviewDecision{Revision: t.revision, Decision: content.DecisionApprove, Reviewer: actor.ID}, scope)
}

const entityModeratorsDoc = " For root:comments:moderate holders and, on a user-owned group or its content, the group's comment moderators (its owner, holders of {kind}:comments:moderate in its AuthKit scope)."

var commentModerationRoutes = []httpapi.Route[*comments]{
	{Spec: httpapi.Spec{Method: httpapi.POST, Path: "/comments/{cid}/hold", Resource: "comments", Auth: httpapi.Person,
		Doc:       "Holds a published comment for review: out of its thread, shown to its author only, until released or deleted." + entityModeratorsDoc,
		Responses: []httpapi.Reply{httpapi.NoContent}, Errors: []string{content.CodeConflict, content.CodeForbidden, content.CodeNotFound}},
		Serve: httpapi.H((*comments).handleHold)},
	{Spec: httpapi.Spec{Method: httpapi.POST, Path: "/comments/{cid}/release", Resource: "comments", Auth: httpapi.Person,
		Doc:       "Publishes a held comment, as a reviewer's approval does; never the caller's own." + entityModeratorsDoc,
		Responses: []httpapi.Reply{httpapi.NoContent}, Errors: []string{content.CodeForbidden, content.CodeNotFound}},
		Serve: httpapi.H((*comments).handleRelease)},
}

func (c *comments) handleHold(w http.ResponseWriter, req *http.Request) {
	if err := c.hold(req.Context(), c.rt.actor(req.Context()), req.PathValue("cid")); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusNoContent, nil)
}

func (c *comments) handleRelease(w http.ResponseWriter, req *http.Request) {
	if err := c.release(req.Context(), c.rt.actor(req.Context()), req.PathValue("cid")); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusNoContent, nil)
}

var entityModerationRoutes = []httpapi.Route[*Runtime]{
	{Spec: httpapi.Spec{Method: httpapi.GET, Path: "/channels/{id}/held-comments", Resource: "moderation", Auth: httpapi.Person,
		Doc:       "Held comments on a user-owned group and the content it owns, oldest first: for root:moderation:review holders and the group's comment moderators.",
		Query:     []httpapi.Param{httpapi.Text("cursor", "the previous page's next"), httpapi.Int("limit", "page size: 20 by default, at most 100")},
		Responses: []httpapi.Reply{httpapi.OK(content.HeldPage{})}, Errors: []string{content.CodeForbidden, content.CodeNotFound}},
		Serve: httpapi.H((*Runtime).handleEntityHeld)},
	{Spec: httpapi.Spec{Method: httpapi.GET, Path: "/channels/{id}/comment-bans", Resource: "bans", Auth: httpapi.Editor, Perm: string(access.CommentsBan),
		Doc:   "The bans on commenting on a user-owned group and the content it owns, newest first (an unknown start last), expired ones included: for root:comments:ban holders and the group's comment moderators.",
		Query: httpapi.Page, Responses: []httpapi.Reply{httpapi.OK([]content.CommentBan{})}, Errors: []string{content.CodeForbidden, content.CodeNotFound}},
		Serve: httpapi.H((*Runtime).handleEntityBans)},
	{Spec: httpapi.Spec{Method: httpapi.PUT, Path: "/channels/{id}/comment-bans/{user}", Resource: "bans", Auth: httpapi.Editor, Perm: string(access.CommentsBan),
		Doc:     "Bans a user from commenting on a user-owned group and the content it owns, or replaces the ban: for root:comments:ban holders and the group's comment moderators. A root:import:write holder recording an imported ban keeps its start (at) or states it unknown (start_unknown).",
		Request: content.BanInput{}, Responses: []httpapi.Reply{httpapi.OK(content.CommentBan{})}, Errors: []string{content.CodeForbidden, content.CodeNotFound}},
		Serve: httpapi.H((*Runtime).handleEntityBan)},
	{Spec: httpapi.Spec{Method: httpapi.DELETE, Path: "/channels/{id}/comment-bans/{user}", Resource: "bans", Auth: httpapi.Editor, Perm: string(access.CommentsBan),
		Doc:       "Lifts a user's ban on a user-owned group and its content.",
		Responses: []httpapi.Reply{httpapi.NoContent}, Errors: []string{content.CodeForbidden, content.CodeNotFound}},
		Serve: httpapi.H((*Runtime).handleEntityUnban)},
}

// entityModeration resolves the route's channel and admits actor by
// permission: a holder of staff, or one of the channel's comment moderators.
func (rt *Runtime) entityModeration(req *http.Request, actor access.Actor, staff access.Permission) (*resolve.Channel, error) {
	ctx := req.Context()
	ref, err := rt.target(req, content.TargetChannel)
	if err != nil {
		return nil, err
	}
	res, err := resolve.One(ctx, rt.resolver, ref, actor)
	if err != nil {
		return nil, err
	}
	g := res.Channel
	if !res.Visible || g == nil {
		return nil, ErrNotFound
	}
	err = rt.requirePerm(ctx, actor, staff)
	if errors.Is(err, errForbidden) {
		err = rt.entityModerator(ctx, actor, g)
	}
	return g, err
}

func (rt *Runtime) handleEntityHeld(w http.ResponseWriter, req *http.Request) {
	actor, err := rt.requireActor(req.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	g, err := rt.entityModeration(req, actor, access.ModerationReview)
	if err != nil {
		writeErr(w, err)
		return
	}
	limit, _ := parsePage(req)
	limit = min(max(limit, 1), 100)
	after, afterID, err := parseTimeCursor(req.URL.Query().Get("cursor"))
	if err != nil {
		writeErr(w, err)
		return
	}
	page := content.HeldPage{Items: []content.HeldItem{}}
	if err := rt.heldComments(req.Context(), &page, after, afterID, limit+1, g); err != nil {
		writeErr(w, err)
		return
	}
	trimHeld(&page, limit)
	rt.enrichHeld(req.Context(), page.Items)
	writeJSON(w, http.StatusOK, page)
}

func (rt *Runtime) handleEntityBans(w http.ResponseWriter, req *http.Request) {
	g, err := rt.entityModeration(req, rt.actor(req.Context()), access.CommentsBan)
	if err != nil {
		writeErr(w, err)
		return
	}
	limit, offset := parsePage(req)
	bans, err := rt.listCommentBans(req.Context(), ChannelScope(g.ID), limit, offset)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, orEmpty(bans))
}

func (rt *Runtime) handleEntityBan(w http.ResponseWriter, req *http.Request) {
	actor := rt.actor(req.Context())
	g, err := rt.entityModeration(req, actor, access.CommentsBan)
	if err != nil {
		writeErr(w, err)
		return
	}
	var in content.BanInput
	if req.ContentLength != 0 {
		if err := decodeJSON(req, &in); err != nil {
			writeErr(w, err)
			return
		}
	}
	b, err := rt.banCommenter(req.Context(), actor, ChannelScope(g.ID), req.PathValue("user"), in)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, b)
}

func (rt *Runtime) handleEntityUnban(w http.ResponseWriter, req *http.Request) {
	actor := rt.actor(req.Context())
	g, err := rt.entityModeration(req, actor, access.CommentsBan)
	if err != nil {
		writeErr(w, err)
		return
	}
	if err := rt.liftCommentBan(req.Context(), actor, ChannelScope(g.ID), req.PathValue("user")); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusNoContent, nil)
}

// trim cuts the page to limit, setting Next when there is more.
func trimHeld(p *content.HeldPage, limit int) {
	if len(p.Items) > limit {
		p.Items = p.Items[:limit]
		last := p.Items[limit-1]
		p.Next = timeCursor(last.CreatedAt, last.ID)
	}
}
