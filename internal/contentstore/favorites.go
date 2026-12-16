package contentstore

import (
	"context"
	"errors"
	"net/http"
	"strconv"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/contentkit/access"
	content "github.com/open-rails/contentkit/content"
	"github.com/open-rails/contentkit/contentref"
	"github.com/open-rails/contentkit/internal/httpapi"
	"github.com/open-rails/contentkit/internal/resolve"
	"github.com/open-rails/contentkit/kinds"
)

// favorites is the user-only bookmark (wishlist) over a content key: value 1
// favorited, 0 unfavorited (the row is kept so the change exports). A
// favorite requires the target be VISIBLE only, not accessible: premium
// content can be wishlisted before it is owned. No anonymous favorites. Rows
// are keyed by uuids: the app, the account, the content and its version, so
// only an account with a UUID id holds favorites.
type favorites struct {
	rt *Runtime
	s  *store
}

func newFavorites(rt *Runtime) *favorites {
	return &favorites{rt: rt, s: rt.store}
}

// add gates on visibility only, then favorites under the canonical
// reference. Re-favoriting is a no-op success. Locked content is favorited
// whatever its kind's locked view shows: a bookmark is the caller's own, and
// a wishlist holds what they don't own yet.
func (f *favorites) add(ctx context.Context, actor access.Actor, target contentref.ContentRef) (contentref.ContentRef, resolve.Resolution, error) {
	ref, res, err := f.rt.resolveTarget(ctx, target, actor, false)
	if err != nil {
		return ref, res, err
	}
	return ref, res, f.set(ctx, actor, ref, 1)
}

// remove unfavorites (idempotent), keeping the row at value 0. For a target
// no longer visible, removing succeeds only when the caller already has a
// favorite row; otherwise 404 prevents existence probing.
func (f *favorites) remove(ctx context.Context, actor access.Actor, target contentref.ContentRef) (contentref.ContentRef, resolve.Resolution, error) {
	if !actor.Member() || !isUUID(actor.AccountID) {
		return contentref.ContentRef{}, resolve.Resolution{}, errForbidden
	}
	ref, res, err := f.rt.resolveTarget(ctx, target, actor, false)
	if errors.Is(err, ErrNotFound) || errors.Is(err, ErrNotVisible) {
		ref, res = f.rt.canonical(ctx, target, actor)
		exists, checkErr := f.hasRow(ctx, actor.AccountID, ref.Key())
		if checkErr != nil {
			return ref, res, checkErr
		}
		if !exists {
			return ref, res, ErrNotFound
		}
		err = nil
	}
	if err != nil {
		return ref, res, err
	}
	return ref, res, f.set(ctx, actor, ref, 0)
}

func (f *favorites) hasRow(ctx context.Context, userID string, key contentref.ContentKey) (bool, error) {
	where, args, _, ok := favoriteWhere(key, userID, 1)
	if !ok {
		return false, nil
	}
	var exists bool
	err := f.s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM `+f.s.t.favorites+` WHERE `+where+`)`, args...).Scan(&exists)
	return exists, err
}

func (f *favorites) set(ctx context.Context, actor access.Actor, ref contentref.ContentRef, value int16) error {
	if !actor.Member() || !isUUID(actor.AccountID) {
		return errForbidden
	}
	if _, ok := favoriteArgs(ref.Key(), actor.AccountID); !ok {
		if value == 1 {
			return ErrNotFound
		}
		return nil
	}
	tx, err := f.s.beginMutation(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := f.rt.guardErasedSubject(ctx, tx, viewerID(actor)); err != nil {
		return err
	}
	changed, err := f.setTx(ctx, tx, actor.AccountID, ref.Key(), value, true)
	if err != nil {
		return err
	}
	if changed {
		if err := bumpCounts(ctx, tx, f.s, ref.Key(), 0, 0, int(2*value-1), 0); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// setTx moves the caller's row to value under its row lock; a lost insert
// race re-locks the winner's row once.
func (f *favorites) setTx(ctx context.Context, tx pgx.Tx, userID string, key contentref.ContentKey, value int16, retry bool) (bool, error) {
	where, fargs, next, _ := favoriteWhere(key, userID, 1)
	var prev int16
	err := tx.QueryRow(ctx, `SELECT value FROM `+f.s.t.favorites+` WHERE `+where+` FOR UPDATE`, fargs...).Scan(&prev)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		if value == 0 {
			return false, nil
		}
		insertArgs, _ := favoriteArgs(key, userID)
		tag, err := tx.Exec(ctx, `INSERT INTO `+f.s.t.favorites+` (app_id, content_kind, content_id, content_version_id, user_id, value, import_source)
			VALUES ($1, $2, $3, $4, $5, 1, '')
			ON CONFLICT (app_id, user_id, content_kind, content_id, content_version_id) WHERE user_id IS NOT NULL DO NOTHING`, insertArgs...)
		if err != nil || tag.RowsAffected() == 1 || !retry {
			return err == nil && tag.RowsAffected() == 1, err
		}
		return f.setTx(ctx, tx, userID, key, value, false)
	case err != nil:
		return false, err
	case prev == value:
		_, err = tx.Exec(ctx, `UPDATE `+f.s.t.favorites+` SET import_source = '' WHERE `+where+` AND import_source IS DISTINCT FROM ''`, fargs...)
		return false, err
	}
	// Re-favoriting restarts the bookmark's age, which orders the wishlist.
	valPh := "$" + strconv.Itoa(next) + "::smallint"
	_, err = tx.Exec(ctx, `UPDATE `+f.s.t.favorites+` SET import_source = '', value = `+valPh+`, updated_at = now(),
		created_at = CASE WHEN `+valPh+` = 1 THEN now() ELSE created_at END WHERE `+where, append(fargs[:len(fargs):len(fargs)], value)...)
	return err == nil, err
}

// favoriteWhere renders a sargable WHERE predicate for a user's favorite row
// starting at placeholder $n, avoiding IS NOT DISTINCT FROM on content_version_id.
func favoriteWhere(key contentref.ContentKey, userID string, n int) (string, []any, int, bool) {
	if !isUUID(key.ContentID) || key.ContentVersionID != "" && !isUUID(key.ContentVersionID) || !isUUID(userID) {
		return "", nil, 0, false
	}
	base := "app_id = $" + strconv.Itoa(n) + "::uuid AND content_kind = $" + strconv.Itoa(n+1) +
		" AND content_id = $" + strconv.Itoa(n+2) + "::uuid"
	if key.ContentVersionID == "" {
		return base + " AND content_version_id IS NULL AND user_id = $" + strconv.Itoa(n+3),
			[]any{key.TenantID, key.ContentKind, key.ContentID, userID}, n + 4, true
	}
	return base + " AND content_version_id = $" + strconv.Itoa(n+3) + "::uuid AND user_id = $" + strconv.Itoa(n+4),
		[]any{key.TenantID, key.ContentKind, key.ContentID, key.ContentVersionID, userID}, n + 5, true
}

// favoriteArgs binds keyCols and then userID for INSERT, or reports that the
// key or the account cannot hold a favorite: an id that is not a UUID.
func favoriteArgs(key contentref.ContentKey, userID string) ([]any, bool) {
	if !isUUID(key.ContentID) || key.ContentVersionID != "" && !isUUID(key.ContentVersionID) || !isUUID(userID) {
		return nil, false
	}
	return append(keyArgs(key), userID), true
}

// isUUID reports whether s is a UUID in its 36-character form, as Postgres
// reads one.
func isUUID(s string) bool {
	_, err := uuid.Parse(s)
	return err == nil && len(s) == 36
}

func favoriteRoutes() []httpapi.Route[*favorites] {
	var out []httpapi.Route[*favorites]
	for _, typ := range commentFavoriteTargets {
		noun := targetNoun(typ)
		out = append(out,
			httpapi.Route[*favorites]{Spec: httpapi.Spec{Method: httpapi.POST, Path: "/" + string(typ) + "/{id}/favorite", Resource: "favorites", Auth: httpapi.User,
				Doc:       "Favorites " + noun + " the caller sees; favoriting again is a no-op. Answers the state with its favorite count.",
				Responses: []httpapi.Reply{httpapi.OK(content.FavoriteState{})}, Errors: []string{content.CodeForbidden, content.CodeNotFound, content.CodeRateLimited}},
				Serve: func(f *favorites) http.HandlerFunc { return f.handleSet(typ, true) }},
			httpapi.Route[*favorites]{Spec: httpapi.Spec{Method: httpapi.DELETE, Path: "/" + string(typ) + "/{id}/favorite", Resource: "favorites", Auth: httpapi.User,
				Doc:       "Unfavorites " + noun + ", also one no longer visible. Answers the state with its favorite count.",
				Responses: []httpapi.Reply{httpapi.OK(content.FavoriteState{})}, Errors: []string{content.CodeForbidden, content.CodeInvalidRequest, content.CodeNotFound, content.CodeRateLimited}},
				Serve: func(f *favorites) http.HandlerFunc { return f.handleSet(typ, false) }},
			httpapi.Route[*favorites]{Spec: httpapi.Spec{Method: httpapi.GET, Path: "/" + string(typ) + "/{id}/favorite", Resource: "favorites", Auth: httpapi.Public,
				Doc:       "The favorite count of " + noun + lockedNote(typ, "it") + " and whether the caller favorited it (never, signed out: then it must be visible).",
				Responses: []httpapi.Reply{httpapi.OK(content.FavoriteState{})}, Errors: []string{content.CodeInvalidRequest, content.CodeNotFound}},
				Serve: func(f *favorites) http.HandlerFunc { return f.rt.targetHandler(typ, f.handleStatus) }})
	}
	return out
}

func (f *favorites) count(ctx context.Context, q querier, ref contentref.ContentRef) (int, error) {
	var n int
	where, kargs, _ := keyWhere(ref.Key(), 1)
	err := q.QueryRow(ctx, `SELECT coalesce((SELECT favorites FROM `+f.s.t.counts+` WHERE `+where+`), 0)`, kargs...).Scan(&n)
	return n, err
}

// state reads userID's bookmark of ref ("" for none) and, when count, ref's
// favorite count.
func (f *favorites) state(ctx context.Context, q querier, userID string, ref contentref.ContentRef, count bool) (content.FavoriteState, error) {
	var out content.FavoriteState
	if count {
		n, err := f.count(ctx, q, ref)
		if err != nil {
			return out, err
		}
		out.Count = &n
	}
	if fwhere, fargs, _, ok := favoriteWhere(ref.Key(), userID, 1); ok {
		if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM `+f.s.t.favorites+` WHERE `+fwhere+` AND value = 1)`, fargs...).Scan(&out.Favorited); err != nil {
			return out, err
		}
	}
	return out, nil
}

func (f *favorites) handleSet(typ content.TargetType, on bool) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		actor := f.rt.actor(req.Context())
		err := f.rt.limit(req.Context(), content.ActionFavorite, actor)
		var ref contentref.ContentRef
		var res resolve.Resolution
		if err == nil {
			ref, err = f.rt.target(req, typ)
		}
		if err == nil && on {
			ref, res, err = f.add(req.Context(), actor, ref)
		} else if err == nil {
			ref, res, err = f.remove(req.Context(), actor, ref)
		}
		if err != nil {
			writeErr(w, err)
			return
		}
		st := content.FavoriteState{Favorited: on}
		if f.rt.shows(ref, res, kinds.ShowFavorites) {
			n, err := f.count(req.Context(), f.s.pool, ref)
			if err != nil {
				writeErr(w, err)
				return
			}
			st.Count = &n
		}
		writeJSON(w, http.StatusOK, st)
	}
}

// writeState answers the state of ref as res resolved it (err its failure).
func (f *favorites) writeState(w http.ResponseWriter, req *http.Request, q querier, userID string, ref contentref.ContentRef, res resolve.Resolution, err error) {
	var st content.FavoriteState
	if err == nil {
		st, err = f.state(req.Context(), q, userID, ref, f.rt.shows(ref, res, kinds.ShowFavorites))
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

// handleStatus answers the count and the caller's bookmark. A signed-in
// caller reads a target no longer visible only if they already hold a favorite
// row for it (so they can unfavorite it without probing invisible targets);
// everyone else must see the target.
func (f *favorites) handleStatus(w http.ResponseWriter, req *http.Request, target contentref.ContentRef) {
	ctx := req.Context()
	actor := f.rt.actor(ctx)
	userID := viewerID(actor)
	ref, res, err := f.rt.resolveTarget(ctx, target, actor, false)
	if userID != "" && (errors.Is(err, ErrNotFound) || errors.Is(err, ErrNotVisible)) {
		ref, res = f.rt.canonical(ctx, target, actor)
		exists, checkErr := f.hasRow(ctx, userID, ref.Key())
		if checkErr != nil {
			err = checkErr
		} else if exists {
			err = nil
		}
	}
	f.writeState(w, req, f.s.readPool, userID, ref, res, err)
}
