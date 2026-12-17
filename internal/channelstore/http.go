package channelstore

import (
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/open-rails/authkit/auth"
	"github.com/open-rails/contentkit/access"
	channels "github.com/open-rails/contentkit/channels"
	"github.com/open-rails/contentkit/contentref"
	"github.com/open-rails/contentkit/entities"
	entitlement "github.com/open-rails/contentkit/internal/entitlement"
	entitystore "github.com/open-rails/contentkit/internal/entitystore"
	"github.com/open-rails/contentkit/internal/gate"
	"github.com/open-rails/contentkit/internal/httpapi"
)

func (s *Store) Handler(a auth.Authenticator) (http.Handler, error) {
	if err := gate.Check(a); err != nil {
		return nil, err
	}
	log := s.storage.Logger()
	mux := http.NewServeMux()
	g := &gate.Gate{Auth: a, Log: log}
	h := handler{s: s, auth: a, log: log}
	httpapi.Mount(mux, func(spec httpapi.Spec, next http.Handler) http.Handler {
		if strings.HasPrefix(spec.Path, "/channels/{id}") || strings.HasPrefix(spec.Path, "/manage/channels/{id}") {
			nextHandler := next
			next = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if contentref.ValidateID(r.PathValue("id")) != nil {
					h.reply(w, 0, nil, entitystore.ErrNotFound)
					return
				}
				nextHandler.ServeHTTP(w, r)
			})
		}
		return g.Guard(spec, next)
	}, h, routes)
	return mux, nil
}

func init() { httpapi.Register(httpapi.Channels, routes) }

type handler struct {
	s    *Store
	auth auth.Authenticator
	log  *slog.Logger
}

func (h handler) as(r *http.Request) *Store { return h.s.As(h.auth, gate.Actor(r.Context())) }

var listQuery = []httpapi.Param{httpapi.Text("language", "display language"), httpapi.Text("slug", "canonical channel slug"), httpapi.Text("q", "substring of a channel name or slug"), httpapi.Text("cursor", "previous next_cursor"), httpapi.Int("limit", "maximum results, at most 200"), httpapi.Text("sort", "name, count or newest")}

var routes = []httpapi.Route[handler]{
	{Spec: httpapi.Spec{Method: httpapi.GET, Path: "/manage/channels", Resource: "channels", Auth: httpapi.Staff, Perm: string(access.ChannelsWrite), Management: true, Doc: "Lists channel administration records, including deleted channels during retention.", Query: append(append([]httpapi.Param{}, listQuery...), httpapi.Text("state", "active or deleted")), Responses: []httpapi.Reply{httpapi.OK(channels.Page{})}}, Serve: httpapi.H(handler.manageList)},
	{Spec: httpapi.Spec{Method: httpapi.GET, Path: "/channels", Resource: "channels", Auth: httpapi.Public, Doc: "Lists public channels independently of metadata entities.", Query: listQuery, Responses: []httpapi.Reply{httpapi.OK(channels.Page{})}}, Serve: httpapi.H(handler.list)},
	{Spec: httpapi.Spec{Method: httpapi.GET, Path: "/channels/{id}", Resource: "channels", Auth: httpapi.Public, Doc: "Reads a channel, its metadata and the viewer's membership standing.", Query: []httpapi.Param{httpapi.Text("language", "display language")}, Responses: []httpapi.Reply{httpapi.OK(channels.Channel{})}, Errors: []string{httpapi.CodeNotFound}}, Serve: httpapi.H(handler.get)},
	{Spec: httpapi.Spec{Method: httpapi.GET, Path: "/manage/channels/{id}", Resource: "channels", Auth: httpapi.Staff, Perm: string(access.ChannelsWrite), Management: true, Doc: "Reads channel administration identity, including a deleted channel during retention.", Query: []httpapi.Param{httpapi.Text("language", "display language")}, Responses: []httpapi.Reply{httpapi.OK(channels.Channel{})}, Errors: []string{httpapi.CodeNotFound}}, Serve: httpapi.H(handler.manage)},
	{Spec: httpapi.Spec{Method: httpapi.GET, Path: "/me/channels", Resource: "channels", Auth: httpapi.User, Doc: "Lists the caller's channels and their current authoring permissions.", Query: listQuery, Responses: []httpapi.Reply{httpapi.OK(channels.MyPage{})}}, Serve: httpapi.H(handler.mine)},
	{Spec: httpapi.Spec{Method: httpapi.POST, Path: "/channels", Resource: "channels", Auth: httpapi.Editor, Perm: string(access.ChannelsWrite), Doc: "Creates a channel under the configured staff or user creation policy. At most 100 names.", Request: channels.Input{}, Responses: []httpapi.Reply{httpapi.Created(channels.Channel{})}, Errors: []string{httpapi.CodeConflict, httpapi.CodeLimitReached}}, Serve: httpapi.H(handler.create)},
	{Spec: httpapi.Spec{Method: httpapi.PATCH, Path: "/channels/{id}", Resource: "channels", Auth: httpapi.Editor, Perm: string(access.ChannelsWrite), Doc: "Edits channel identity as staff or a current channel manager. At most 100 names.", Request: channels.Update{}, Responses: []httpapi.Reply{httpapi.OK(channels.Channel{})}, Errors: []string{httpapi.CodeNotFound, httpapi.CodeConflict}}, Serve: httpapi.H(handler.update)},
	{Spec: httpapi.Spec{Method: httpapi.DELETE, Path: "/channels/{id}", Resource: "channels", Auth: httpapi.Editor, Perm: string(access.ChannelsWrite), Doc: "Soft-deletes the channel and synchronously closes its media to everyone and retires its authoring group and original content; restoring reopens them, and purge erases its media after the deletion retention.", Responses: []httpapi.Reply{httpapi.NoContent}, Errors: []string{httpapi.CodeNotFound}}, Serve: httpapi.H(handler.remove)},
	{Spec: httpapi.Spec{Method: httpapi.GET, Path: "/channels/{id}/entities", Resource: "channels", Auth: httpapi.Public, Doc: "Lists descriptive channel metadata; these associations confer no access or authoring authority.", Query: []httpapi.Param{httpapi.Text("language", "display language")}, Responses: []httpapi.Reply{httpapi.OK([]entities.EntityCard{})}, Errors: []string{httpapi.CodeNotFound}}, Serve: httpapi.H(handler.metadata)},
	{Spec: httpapi.Spec{Method: httpapi.PUT, Path: "/channels/{id}/entities", Resource: "channels", Auth: httpapi.Editor, Perm: string(access.ChannelsWrite), Doc: "Replaces channel metadata with the given entity IDs, as a channel manager. At most 100 entities per channel.", Request: []string{}, Responses: []httpapi.Reply{httpapi.NoContent}, Errors: []string{httpapi.CodeNotFound, httpapi.CodeConflict}}, Serve: httpapi.H(handler.setMetadata)},
}

func opts(r *http.Request) ListOptions {
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	return ListOptions{Language: q.Get("language"), Slug: q.Get("slug"), Query: q.Get("q"), Cursor: q.Get("cursor"), Limit: limit, Sort: entities.Sort(q.Get("sort")), State: q.Get("state")}
}

func (h handler) list(w http.ResponseWriter, r *http.Request) {
	v, e := h.as(r).List(r.Context(), opts(r))
	h.reply(w, 200, v, e)
}

func (h handler) mine(w http.ResponseWriter, r *http.Request) {
	v, e := h.as(r).Mine(r.Context(), opts(r))
	h.reply(w, 200, v, e)
}

func (h handler) get(w http.ResponseWriter, r *http.Request) {
	v, e := h.as(r).Get(r.Context(), r.PathValue("id"), r.URL.Query().Get("language"))
	h.reply(w, 200, v, e)
}

func (h handler) manage(w http.ResponseWriter, r *http.Request) {
	v, e := h.as(r).ManagementGet(r.Context(), r.PathValue("id"), r.URL.Query().Get("language"))
	h.reply(w, 200, v, e)
}

func (h handler) create(w http.ResponseWriter, r *http.Request) {
	var in channels.Input
	if e := decode(w, r, &in); e != nil {
		h.reply(w, 0, nil, e)
		return
	}
	v, e := h.as(r).Create(r.Context(), in)
	h.reply(w, 201, v, e)
}

func (h handler) update(w http.ResponseWriter, r *http.Request) {
	var in channels.Update
	if e := decode(w, r, &in); e != nil {
		h.reply(w, 0, nil, e)
		return
	}
	v, e := h.as(r).Update(r.Context(), r.PathValue("id"), in)
	h.reply(w, 200, v, e)
}

func (h handler) remove(w http.ResponseWriter, r *http.Request) {
	h.reply(w, 204, nil, h.as(r).Delete(r.Context(), r.PathValue("id")))
}

func (h handler) metadata(w http.ResponseWriter, r *http.Request) {
	v, e := h.as(r).Metadata(r.Context(), r.PathValue("id"), r.URL.Query().Get("language"))
	h.reply(w, 200, v, e)
}

func (h handler) setMetadata(w http.ResponseWriter, r *http.Request) {
	var ids []string
	if e := decode(w, r, &ids); e != nil {
		h.reply(w, 0, nil, e)
		return
	}
	h.reply(w, 204, nil, h.as(r).SetMetadata(r.Context(), r.PathValue("id"), ids))
}

func decode(w http.ResponseWriter, r *http.Request, out any) error {
	if err := httpapi.DecodeJSON(w, r, 4<<20, out); err != nil {
		return errors.Join(entities.ErrInvalid, err)
	}
	return nil
}

func (h handler) reply(w http.ResponseWriter, status int, out any, err error) {
	if err != nil {
		code := httpapi.CodeInternal
		status = http.StatusInternalServerError
		switch {
		case errors.Is(err, entities.ErrInvalid):
			status, code = http.StatusBadRequest, httpapi.CodeInvalidRequest
		case errors.Is(err, entitystore.ErrNotFound):
			status, code = http.StatusNotFound, httpapi.CodeNotFound
		case errors.Is(err, entitystore.ErrForbidden):
			status, code = http.StatusForbidden, httpapi.CodeForbidden
		case errors.Is(err, entitystore.ErrConflict):
			status, code = http.StatusConflict, httpapi.CodeConflict
		case errors.Is(err, entitystore.ErrLimit):
			status, code = http.StatusConflict, httpapi.CodeLimitReached
		case errors.Is(err, auth.ErrUnavailable), errors.Is(err, entitlement.ErrUnavailable):
			status, code = http.StatusServiceUnavailable, httpapi.CodeUnavailable
		}
		if status == http.StatusInternalServerError {
			h.log.Error("channel request failed", "err", err)
		}
		httpapi.WriteError(w, status, code, httpapi.Message(code))
		return
	}
	httpapi.WriteJSON(w, status, out)
}

func (h handler) manageList(w http.ResponseWriter, r *http.Request) {
	v, e := h.as(r).ManagementList(r.Context(), opts(r))
	h.reply(w, 200, v, e)
}
