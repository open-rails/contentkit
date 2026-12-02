package contentstore

import (
	"errors"
	"net/http"
	"slices"

	"github.com/jackc/pgx/v5"
	content "github.com/open-rails/contentkit/content"
	"github.com/open-rails/contentkit/contentref"
	"github.com/open-rails/contentkit/internal/httpapi"
	"github.com/open-rails/contentkit/internal/resolve"
	"github.com/open-rails/contentkit/kinds"
)

// shows reports whether the actor sees property p (kinds.Show*) of a visible
// target: all of content they open (for a version's, the version) or edit,
// of the rest what its kind's locked view shows; all of an entity.
func (rt *Runtime) shows(ref contentref.ContentRef, res resolve.Resolution, p string) bool {
	k, cnt := rt.cfg.Kinds[ref.ContentKind]
	return res.Visible && (!cnt || res.Accessible || res.Editor || k.LockedView().Shows(p))
}

// commentsLocked refuses comment writes where the actor doesn't see the
// target's comments.
func (rt *Runtime) commentsLocked(ref contentref.ContentRef, res resolve.Resolution) error {
	if !rt.shows(ref, res, kinds.ShowComments) {
		return ErrCommentsLocked
	}
	return nil
}

// commentsOpen refuses comment writes where comments are closed or hidden.
func commentsOpen(res resolve.Resolution) error {
	if res.Comments == content.CommentsClosed || res.Comments == content.CommentsHidden {
		return ErrCommentsClosed
	}
	return nil
}

// TargetTypes are the route families interactions are served under.
var TargetTypes = []content.TargetType{content.TargetContent, content.TargetVersion, content.TargetEntity, content.TargetChannel}

// commentFavoriteTargets take comments and favorites; entities take reactions only.
var commentFavoriteTargets = []content.TargetType{content.TargetContent, content.TargetVersion, content.TargetChannel}

// isContent reports a content item's or a version's target type.
func isContent(typ content.TargetType) bool {
	return typ == content.TargetContent || typ == content.TargetVersion
}

// targetQuery is a target route's query parameters besides its own.
func targetQuery(_ content.TargetType, params ...httpapi.Param) []httpapi.Param { return params }

// targetErrors are a target route's error codes: a content route also refuses
// the retired version query (invalid_request).
func targetErrors(typ content.TargetType, codes ...string) []string {
	if typ == content.TargetContent && !slices.Contains(codes, content.CodeInvalidRequest) {
		codes = append(codes, content.CodeInvalidRequest)
		slices.Sort(codes)
	}
	return codes
}

// target reads a route's target: the content item, version, entity or channel
// its id names, under its kind; a version with its content, read from the
// catalog. An unknown id is ErrNotFound.
func (rt *Runtime) target(req *http.Request, typ content.TargetType) (contentref.ContentRef, error) {
	id := req.PathValue("id")
	if typ == content.TargetContent && req.URL.Query().Has("version") {
		// A guard for clients from before versions had routes of their own.
		return contentref.ContentRef{}, badRequest("a version is addressed by its own id: /versions/{id}/…")
	}
	if contentref.ValidateID(id) != nil {
		return contentref.ContentRef{}, ErrNotFound
	}
	query := `SELECT kind, '' FROM ` + rt.store.t.items + ` WHERE tenant_id = $1 AND id = $2`
	switch typ {
	case content.TargetVersion:
		query = `SELECT c.kind, c.id FROM ` + rt.store.t.versions + ` v JOIN ` + rt.store.t.items + ` c ON c.tenant_id = v.tenant_id AND c.id = v.content_id
 WHERE v.tenant_id = $1 AND v.id = $2`
	case content.TargetEntity, content.TargetChannel:
		query = `SELECT kind, '' FROM ` + rt.store.t.entities + ` WHERE tenant_id = $1 AND id = $2`
	}
	var kind, parent string
	err := rt.store.pool.QueryRow(req.Context(), query, rt.tenant, id).Scan(&kind, &parent)
	if errors.Is(err, pgx.ErrNoRows) {
		return contentref.ContentRef{}, ErrNotFound
	}
	if err != nil {
		return contentref.ContentRef{}, err
	}
	t, ok := rt.targetType(kind)
	if !ok || t != typ && !(t == content.TargetContent && typ == content.TargetVersion) {
		return contentref.ContentRef{}, ErrNotFound
	}
	if typ == content.TargetVersion {
		return contentref.NewVersion(rt.tenant, kind, parent, id), nil
	}
	return contentref.New(rt.tenant, kind, id), nil
}

// targetType is the type of targets of kind.
func (rt *Runtime) targetType(kind string) (content.TargetType, bool) {
	if _, ok := rt.cfg.Kinds[kind]; ok {
		return content.TargetContent, true
	}
	if kind == "channel" {
		return content.TargetChannel, rt.cfg.Channels != nil
	}
	if _, ok := rt.cfg.EntityKinds[kind]; ok {
		return content.TargetEntity, true
	}
	return "", false
}

// targetHandler adapts a handler of a resolved target to a route.
func (rt *Runtime) targetHandler(typ content.TargetType, h func(http.ResponseWriter, *http.Request, contentref.ContentRef)) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		ref, err := rt.target(req, typ)
		if err != nil {
			writeErr(w, err)
			return
		}
		h(w, req, ref)
	}
}
