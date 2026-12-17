package entitystore

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/open-rails/authkit/auth"
	"github.com/open-rails/contentkit/access"
	"github.com/open-rails/contentkit/contentref"
	"github.com/open-rails/contentkit/contenturl"
	entities "github.com/open-rails/contentkit/entities"
	entitlement "github.com/open-rails/contentkit/internal/entitlement"
	"github.com/open-rails/contentkit/internal/gate"
	"github.com/open-rails/contentkit/internal/httpapi"
)

// Handler serves the entities API (routes): listings and entity pages, each
// with the viewer's standing with entitlement-backed entities; creator writes of
// user-owned entities (As); and staff writes for holders of
// access.EntitiesWrite in a's root scope. Errors are JSON {"error", "code"}:
// 400 for ErrInvalid, 403 for ErrForbidden, 404 for ErrNotFound, 409 for
// ErrConflict and ErrLimit (limit_reached), 503 when auth or billing is
// down and a sanitized 500 otherwise; the cause always reaches
// Options.Logger.
func (s *Store) Handler(a auth.Authenticator) (http.Handler, error) {
	if err := gate.Check(a); err != nil {
		return nil, fmt.Errorf("entities: Handler: %w", err)
	}
	mux := http.NewServeMux()
	g := &gate.Gate{Auth: a, Log: s.log}
	httpapi.Mount(mux, func(spec httpapi.Spec, next http.Handler) http.Handler {
		if strings.HasPrefix(spec.Path, "/entities/{id}") || strings.HasPrefix(spec.Path, "/manage/entities/{id}") || strings.HasPrefix(spec.Path, "/contents/{id}") || strings.HasPrefix(spec.Path, "/versions/{id}") {
			handler := next
			next = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if contentref.ValidateID(r.PathValue("id")) != nil {
					fail(w, ErrNotFound)
					return
				}
				handler.ServeHTTP(w, r)
			})
		}
		return g.Guard(spec, next)
	}, handler{s: s, auth: a}, routes)
	return httpapi.AccessLog(s.log, "groups", mux), nil
}

func init() { httpapi.Register(httpapi.Entities, routes) }

var (
	language        = httpapi.Text("language", "the language names, text and slugs resolve in, counts are scoped to and paths are prefixed with")
	displayLanguage = httpapi.Text("display_language", "the language names, text, sort keys and paths resolve in without filtering counts; language by default")
)

var (
	notFound = []string{httpapi.CodeNotFound}
)

var (
	writes = []string{httpapi.CodeConflict, httpapi.CodeNotFound}
)

var (
	creates = []string{httpapi.CodeConflict, httpapi.CodeNotFound, httpapi.CodeLimitReached}
)

const editors = " Staff holding root:entities:write write any entity; a signed-in person creates entities of user-owned kinds, as their owner and within the kind's max_per_owner, and the owner and holders of {kind}:settings:manage in its AuthKit scope edit names, text, attributes, cover, avatar and state."

var routes = []httpapi.Route[handler]{
	{Spec: httpapi.Spec{Method: httpapi.GET, Path: "/entities", Resource: "entities", Auth: httpapi.Public,
		Doc: "Lists active entities with name, code, path, cover, avatar, count and the viewer's entitlement membership, filtered, ordered and cursor-paged.",
		Query: []httpapi.Param{httpapi.Text("kind", "only entities of this kind"), httpapi.Text("parent", "only children of this entity"),
			httpapi.Text("scope", "only entities scoped by this entity"), httpapi.Text("slug", "only the entity with this slug"),
			httpapi.Text("q", "match a canonical name, alias or slug; sorted by name, the exact matches come first"),
			httpapi.Text("letter", "only sort names starting with this letter (a-z), or with anything else (#)"), language, displayLanguage,
			httpapi.Text("content_kind", "count contents of this kind; every kind by default"),
			httpapi.Text("sort", "popular (the default with kind: its popularity on this site over window, then the entities without activity by count), name (the default without kind), count or newest"),
			httpapi.Text("window", "the popular sort's window: week (the default), 30d, 90d, year, all, month:YYYY-MM, year:YYYY or YYYY-MM-DD..YYYY-MM-DD"),
			httpapi.Text("cursor", "the previous page's next_cursor"),
			httpapi.Int("page", "a numbered page from 1 instead of cursor, with the total; page × limit is at most 10,000"),
			httpapi.Int("limit", "page size: 50 by default, at most 200")},
		Responses: []httpapi.Reply{httpapi.OK(entities.EntityPage{})}}, Serve: httpapi.H(handler.list)},
	{Spec: httpapi.Spec{Method: httpapi.GET, Path: "/entities/{id}", Resource: "entities", Auth: httpapi.Public,
		Doc:   "An active entity with its names, text, attributes, parent, scope, children, cover, avatar, counts and membership standing; a merged entity answers with its survivor.",
		Query: []httpapi.Param{language, displayLanguage}, Responses: []httpapi.Reply{httpapi.OK(entities.EntityDetail{})}, Errors: notFound}, Serve: httpapi.H(handler.detail)},
	staffManage(httpapi.GET, "/manage/entities", "Lists active (or deleted) entities for administration, including internal classifications that are never exposed by public reads. With ids it resolves those entities in every state, deleted and merged ones included, each with its state and a merged one's final survivor (merged_into); unknown ids are absent.", nil, httpapi.OK(entities.EntityPage{}), httpapi.H(handler.manageList), nil,
		httpapi.List("ids", "only these entity ids (at most 100), in every state; one page, without state, cursor or page"),
		httpapi.Text("state", "active (the default) or deleted, the restorable ones"), httpapi.Text("kind", "only entities of this kind"), httpapi.Text("parent", "only children of this entity"), httpapi.Text("scope", "only entities scoped by this entity"),
		httpapi.Text("slug", "only the entity with this slug"), httpapi.Text("q", "match a canonical name, alias or slug; sorted by name, the exact matches come first"), httpapi.Text("letter", "only sort names starting with this letter"), language, displayLanguage,
		httpapi.Text("content_kind", "count contents of this kind"), httpapi.Text("sort", "name (the default), count, newest or popular"),
		httpapi.Text("window", "the popular sort's window, as for the public listing"), httpapi.Text("cursor", "the previous page's next_cursor"),
		httpapi.Int("page", "a numbered page from 1 instead of cursor, with the total; page × limit is at most 10,000"), httpapi.Int("limit", "page size: at most 200")),
	staffManage(httpapi.GET, "/manage/entities/match", "Resolves names to active, public entities of one kind within one scope whose canonical name or alias equals each name, literally or normalized: one result per name in order, each with at most two ids, two meaning ambiguous. Merged and deleted entities never match; nothing is created or reserved.",
		nil, httpapi.OK([]entities.NameMatch{}), httpapi.H(handler.match), nil,
		httpapi.Text("kind", "required: the entity kind"), httpapi.Text("scope", "the entity the names are unique within; unscoped entities by default"),
		httpapi.Text("language", "match names in this language only; every language by default"),
		httpapi.Bool("normalized", "compare ContentKit's normalized forms, folding case, accents and whitespace; exact text by default"),
		httpapi.Repeated("name", "required: 1-100 whole names; repeat for each")),
	staffManage(httpapi.GET, "/manage/entities/{id}", "An entity's administration view, including internal classifications and their relationships.", nil, httpapi.OK(entities.EntityDetail{}), httpapi.H(handler.manageDetail), notFound, language, displayLanguage),

	editor(httpapi.POST, "/entities", "Creates entities with their names and text; an auth_scope kind's gets its AuthKit scope. At most 100 entities per create and 100 names per entity."+editors, []entities.EntityInput{}, httpapi.Created([]entities.Entity{}),
		httpapi.H(handler.create), creates),
	editor(httpapi.PATCH, "/entities/{id}", "Updates a entity's given fields; state restores or deletes it. At most 100 names."+editors, entities.EntityUpdate{}, httpapi.OK(entities.Entity{}), httpapi.H(handler.update), creates),
	editor(httpapi.DELETE, "/entities/{id}", "Marks an entity deleted and retires its AuthKit scope; a user-owned entity's content is deleted with it, and restoring the entity (PATCH state active) brings that content back within retention. Its media is unavailable to everyone until restored; purge erases it after the deletion retention. A failure after the deletion commits is reported, and retrying completes it."+editors, nil, httpapi.OK(entities.Entity{}), httpapi.H(handler.remove), notFound),
	staff(httpapi.PUT, "/entities/{id}/names", "Replaces a entity's names and aliases. At most 100 names.", []entities.Name{}, httpapi.OK([]entities.Name{}),
		func(h handler) http.HandlerFunc { return h.names(h.s.SetNames) }, writes),
	staff(httpapi.POST, "/entities/{id}/names", "Adds names and aliases to a entity; a new canonical name demotes the old one to an alias. At most 100 names.", []entities.Name{}, httpapi.OK([]entities.Name{}),
		func(h handler) http.HandlerFunc { return h.names(h.s.AddNames) }, writes),
	staff(httpapi.DELETE, "/entities/{id}/names", "Removes names and aliases from a entity. At most 100 names.", []entities.Name{}, httpapi.OK([]entities.Name{}),
		func(h handler) http.HandlerFunc { return h.names(h.s.RemoveNames) }, writes),
	staff(httpapi.POST, "/entities/{id}/merge", "Merges a entity into another of its kind: memberships, names and children move, and its code redirects.",
		entities.MergeInput{}, httpapi.OK(entities.MergeReport{}), httpapi.H(handler.merge), writes),
	staff(httpapi.GET, "/entities/{id}/members", "A entity's memberships in member order, paged.", nil, httpapi.OK(entities.MemberPage{}), httpapi.H(handler.members), notFound,
		httpapi.Text("cursor", "the previous page's next_cursor"), httpapi.Int("limit", "page size: 50 by default, at most 500")),
	staff(httpapi.POST, "/entities/{id}/members", "Adds contents or versions to a entity, or updates their position and state. At most 1,000 memberships per request.", []entities.Membership{}, httpapi.OK(entities.Written{}),
		httpapi.H(handler.addMembers), writes),
	staff(httpapi.DELETE, "/entities/{id}/members", "Removes contents or versions from a entity. At most 1,000 memberships per request.", []entities.Membership{}, httpapi.OK(entities.Written{}), httpapi.H(handler.removeMembers), notFound),
	staff(httpapi.PUT, "/entities/{id}/members/order", "Orders an ordered entity: the listed members first, in list order. At most 1,000 members per order.", entities.Order{}, httpapi.OK(entities.Written{}),
		httpapi.H(handler.reorder), notFound),
	staff(httpapi.GET, "/contents/{id}/entities", "A content's memberships, its versions' included, with the entities they name.", nil, httpapi.OK(entities.ContentMemberships{}),
		httpapi.H(handler.contentEntities), nil, language),
	staff(httpapi.PUT, "/contents/{id}/entities", "Replaces a content's memberships, its versions' included, in the entity kinds named (every kind its kind joins by default). At most 1,000 memberships per request; at most 50 names in create.",
		entities.ContentEntities{}, httpapi.OK(entities.ContentMemberships{}), httpapi.H(handler.setContentEntities), writes, language),
	staff(httpapi.PUT, "/contents/{id}/entities/shared", "Replaces only shared content memberships in the named entity kinds, preserving every version's memberships. Entity kinds must allow the content membership scope; omitted kinds select all such kinds. New names attach to the shared content. At most 1,000 memberships per request; at most 50 names in create.",
		entities.ContentEntities{}, httpapi.OK(entities.ContentMemberships{}), httpapi.H(handler.setSharedContentEntities), writes, language),
	staff(httpapi.PUT, "/versions/{id}/entities", "Replaces only this version's memberships in the named entity kinds, preserving shared and sibling-version memberships, and answers its content's memberships. Entity kinds must allow the version membership scope; omitted kinds select all such kinds. New names attach to this version. The version must not be deleted. At most 1,000 memberships per request; at most 50 names in create.",
		entities.ContentEntities{}, httpapi.OK(entities.ContentMemberships{}), httpapi.H(handler.setVersionContentEntities), writes, language),
}

func editor(method, path, doc string, request any, reply httpapi.Reply, serve func(handler) http.HandlerFunc, errs []string) httpapi.Route[handler] {
	return httpapi.Route[handler]{Spec: httpapi.Spec{Method: method, Path: path, Resource: "entities", Doc: doc, Auth: httpapi.Editor,
		Perm: string(access.EntitiesWrite), Request: request, Responses: []httpapi.Reply{reply}, Errors: errs}, Serve: serve}
}

func staff(method, path, doc string, request any, reply httpapi.Reply, serve func(handler) http.HandlerFunc, errs []string, query ...httpapi.Param) httpapi.Route[handler] {
	return httpapi.Route[handler]{Spec: httpapi.Spec{Method: method, Path: path, Resource: "entities", Doc: doc, Auth: httpapi.Staff,
		Perm: string(access.EntitiesWrite), Query: query, Request: request, Responses: []httpapi.Reply{reply}, Errors: errs}, Serve: serve}
}

func staffManage(method, path, doc string, request any, reply httpapi.Reply, serve func(handler) http.HandlerFunc, errs []string, query ...httpapi.Param) httpapi.Route[handler] {
	r := staff(method, path, doc, request, reply, serve, errs, query...)
	r.Management = true
	return r
}

type handler struct {
	s    *Store
	auth auth.Authenticator
}

// as is the store acting as the request's actor.
func (h handler) as(r *http.Request) *Store { return h.s.As(h.auth, gate.Actor(r.Context())) }

const maxBody = 4 << 20

func decode(r *http.Request, v any) error {
	if err := httpapi.DecodeJSON(nil, r, maxBody, v); err != nil {
		return fmt.Errorf("%w: %s", entities.ErrInvalid, err)
	}
	return nil
}

// fail answers the mapped status and stable code with a message that carries
// nothing internal; the full cause goes to httpapi.AccessLog.
func fail(w http.ResponseWriter, err error) {
	status, code := http.StatusInternalServerError, httpapi.CodeInternal
	switch {
	case errors.Is(err, entities.ErrInvalid):
		status, code = http.StatusBadRequest, httpapi.CodeInvalidRequest
	case errors.Is(err, ErrNotFound):
		status, code = http.StatusNotFound, httpapi.CodeNotFound
	case errors.Is(err, ErrConflict):
		status, code = http.StatusConflict, httpapi.CodeConflict
	case errors.Is(err, ErrLimit):
		status, code = http.StatusConflict, httpapi.CodeLimitReached
	case errors.Is(err, ErrForbidden):
		status, code = http.StatusForbidden, httpapi.CodeForbidden
	case errors.Is(err, auth.ErrUnauthenticated):
		status, code = http.StatusUnauthorized, httpapi.CodeUnauthorized
	case errors.Is(err, auth.ErrUnavailable), errors.Is(err, entitlement.ErrUnavailable):
		status, code = http.StatusServiceUnavailable, httpapi.CodeUnavailable
	}
	msg := httpapi.Message(code)
	var binding *policyBindingError
	if errors.As(err, &binding) {
		msg = binding.Error()
	}
	var slugConflict mergeSlugConflict
	if errors.As(err, &slugConflict) {
		msg = slugConflict.Error()
	}
	var ce constraintError
	if code == httpapi.CodeInvalidRequest && !errors.As(err, &ce) {
		msg = httpapi.Rule(err, code)
	}
	httpapi.SetCause(w, err)
	httpapi.WriteError(w, status, code, msg)
}

func reply(w http.ResponseWriter, status int, v any, err error) {
	if err != nil {
		fail(w, err)
		return
	}
	httpapi.WriteJSON(w, status, v)
}

func pathID(r *http.Request) entities.EntityID { return entities.EntityID(r.PathValue("id")) }

func (h handler) list(w http.ResponseWriter, r *http.Request) {
	h.listEntities(w, r, false)
}

func (h handler) manageList(w http.ResponseWriter, r *http.Request) {
	h.listEntities(w, r, true)
}

func (h handler) listEntities(w http.ResponseWriter, r *http.Request, management bool) {
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	page := 0
	if v := q.Get("page"); v != "" {
		var err error
		if page, err = strconv.Atoi(v); err != nil || page < 1 {
			reply(w, http.StatusOK, entities.EntityPage{}, fmt.Errorf("%w: page", entities.ErrInvalid))
			return
		}
	}
	opts := ListOptions{Kind: q.Get("kind"), Parent: entities.EntityID(q.Get("parent")), Scope: entities.EntityID(q.Get("scope")),
		Slug: q.Get("slug"), Letter: q.Get("letter"), Language: q.Get("language"), DisplayLanguage: q.Get("display_language"), ContentKind: q.Get("content_kind"),
		Sort: entities.Sort(q.Get("sort")), Window: q.Get("window"), Cursor: q.Get("cursor"), Page: page, Limit: limit, IncludeInternal: management}
	if strings.TrimSpace(opts.Language) == "" && strings.TrimSpace(opts.DisplayLanguage) == "" {
		opts.SiteLanguage = contenturl.AcceptLanguage(h.s.cfg.Languages, r.Header.Get("Accept-Language"))
	}
	opts.Query = q.Get("q")
	if management {
		for _, id := range strings.Split(strings.Join(q["ids"], ","), ",") {
			if id = strings.TrimSpace(id); id != "" {
				opts.IDs = append(opts.IDs, entities.EntityID(id))
			}
		}
		switch q.Get("state") {
		case "", string(entities.StateActive):
		case string(entities.StateDeleted):
			opts.Deleted = true
		default:
			reply(w, http.StatusOK, entities.EntityPage{}, fmt.Errorf("%w: state is active or deleted", entities.ErrInvalid))
			return
		}
	}
	out, err := h.as(r).List(r.Context(), opts)
	reply(w, http.StatusOK, out, err)
}

func (h handler) match(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	m := entities.MatchQuery{Kind: q.Get("kind"), Scope: entities.EntityID(q.Get("scope")), Language: q.Get("language"), Names: q["name"]}
	if v := q.Get("normalized"); v != "" {
		var err error
		if m.Normalized, err = strconv.ParseBool(v); err != nil {
			fail(w, fmt.Errorf("%w: normalized is true or false", entities.ErrInvalid))
			return
		}
	}
	out, err := h.s.MatchNames(r.Context(), m)
	reply(w, http.StatusOK, out, err)
}

func (h handler) detail(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	d, err := h.as(r).DetailDisplay(r.Context(), pathID(r), q.Get("language"), q.Get("display_language"))
	reply(w, http.StatusOK, d, err)
}

func (h handler) manageDetail(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	d, err := h.as(r).ManagementDetailDisplay(r.Context(), pathID(r), q.Get("language"), q.Get("display_language"))
	reply(w, http.StatusOK, d, err)
}

func (h handler) create(w http.ResponseWriter, r *http.Request) {
	var in []entities.EntityInput
	if err := decode(r, &in); err != nil {
		fail(w, err)
		return
	}
	out, err := h.as(r).CreateEntities(r.Context(), in)
	reply(w, http.StatusCreated, out, err)
}

func (h handler) update(w http.ResponseWriter, r *http.Request) {
	var u entities.EntityUpdate
	if err := decode(r, &u); err != nil {
		fail(w, err)
		return
	}
	u.ID = pathID(r)
	h.one(w, func() ([]entities.Entity, error) {
		return h.as(r).UpdateEntities(r.Context(), []entities.EntityUpdate{u})
	})
}

func (h handler) remove(w http.ResponseWriter, r *http.Request) {
	h.one(w, func() ([]entities.Entity, error) {
		return h.as(r).DeleteEntities(r.Context(), []entities.EntityID{pathID(r)})
	})
}

func (h handler) one(w http.ResponseWriter, fn func() ([]entities.Entity, error)) {
	out, err := fn()
	if err == nil && len(out) != 1 {
		err = ErrNotFound
	}
	if err != nil {
		fail(w, err)
		return
	}
	httpapi.WriteJSON(w, http.StatusOK, out[0])
}

func (h handler) names(op func(context.Context, []entities.EntityNames) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var names []entities.Name
		if err := decode(r, &names); err != nil {
			fail(w, err)
			return
		}
		id := pathID(r)
		if err := op(r.Context(), []entities.EntityNames{{ID: id, Names: names}}); err != nil {
			fail(w, err)
			return
		}
		var out []entities.Name
		err := h.s.read(r.Context(), func(q Querier) error {
			all, err := h.s.names(r.Context(), q, []string{string(id)})
			out = all[id]
			return err
		})
		if out == nil {
			out = []entities.Name{}
		}
		reply(w, http.StatusOK, out, err)
	}
}

func (h handler) merge(w http.ResponseWriter, r *http.Request) {
	var in entities.MergeInput
	if err := decode(r, &in); err != nil {
		fail(w, err)
		return
	}
	reports, err := h.s.Merge(r.Context(), []entities.Merge{{From: pathID(r), Into: in.Into}})
	if err != nil {
		fail(w, err)
		return
	}
	httpapi.WriteJSON(w, http.StatusOK, reports[0])
}

func (h handler) members(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	page, err := h.s.Members(r.Context(), pathID(r), entities.MemberOptions{Cursor: r.URL.Query().Get("cursor"), Limit: limit})
	reply(w, http.StatusOK, page, err)
}

// groupMembers decodes memberships of the path's entity.
func entityMembers(r *http.Request) ([]entities.Membership, error) {
	var ms []entities.Membership
	if err := decode(r, &ms); err != nil {
		return nil, err
	}
	id := pathID(r)
	for i := range ms {
		if ms[i].EntityID != "" && ms[i].EntityID != id {
			return nil, fmt.Errorf("%w: a membership names group %s", entities.ErrInvalid, ms[i].EntityID)
		}
		ms[i].EntityID = id
	}
	return ms, nil
}

func (h handler) addMembers(w http.ResponseWriter, r *http.Request) {
	ms, err := entityMembers(r)
	if err == nil {
		err = h.s.AddMemberships(r.Context(), ms)
	}
	reply(w, http.StatusOK, entities.Written{Count: len(ms)}, err)
}

func (h handler) removeMembers(w http.ResponseWriter, r *http.Request) {
	ms, err := entityMembers(r)
	var count int
	if err == nil {
		count, err = h.s.RemoveMemberships(r.Context(), pathID(r), ms)
	}
	reply(w, http.StatusOK, entities.Written{Count: count}, err)
}

func (h handler) reorder(w http.ResponseWriter, r *http.Request) {
	var o entities.Order
	if err := decode(r, &o); err != nil {
		fail(w, err)
		return
	}
	o.EntityID = pathID(r)
	reply(w, http.StatusOK, entities.Written{Count: len(o.Members)}, h.s.Reorder(r.Context(), []entities.Order{o}))
}

func (h handler) contentEntities(w http.ResponseWriter, r *http.Request) {
	out, err := h.s.contentMemberships(r.Context(), r.PathValue("id"), r.URL.Query().Get("language"))
	reply(w, http.StatusOK, out, err)
}

func (h handler) setContentEntities(w http.ResponseWriter, r *http.Request) {
	h.setContentEntitiesScoped(w, r, nil)
}

func (h handler) setSharedContentEntities(w http.ResponseWriter, r *http.Request) {
	shared := ""
	h.setContentEntitiesScoped(w, r, &shared)
}

func (h handler) setVersionContentEntities(w http.ResponseWriter, r *http.Request) {
	version := r.PathValue("id")
	ms, err := h.s.versionMembers(r.Context(), h.s.pool, []entities.Membership{{VersionID: version}}, false)
	if err != nil {
		fail(w, err)
		return
	}
	h.setScoped(w, r, ms[0].ContentID, &version)
}

func (h handler) setContentEntitiesScoped(w http.ResponseWriter, r *http.Request, versionScope *string) {
	h.setScoped(w, r, r.PathValue("id"), versionScope)
}

func (h handler) setScoped(w http.ResponseWriter, r *http.Request, contentID string, versionScope *string) {
	var set entities.ContentEntities
	if err := decode(r, &set); err != nil {
		fail(w, err)
		return
	}
	set.ContentID = contentID
	set.VersionScope = versionScope
	if err := h.s.SetContentEntities(r.Context(), []entities.ContentEntities{set}); err != nil {
		fail(w, err)
		return
	}
	out, err := h.s.contentMemberships(r.Context(), contentID, r.URL.Query().Get("language"))
	reply(w, http.StatusOK, out, err)
}

// contentMemberships is one content's memberships with their entities' cards.
func (s *Store) contentMemberships(ctx context.Context, contentID, language string) (entities.ContentMemberships, error) {
	out := entities.ContentMemberships{ContentID: contentID, Memberships: []entities.Membership{}, Entities: []entities.EntityCard{}}
	all, err := s.MembershipsOf(ctx, []string{contentID})
	if err != nil {
		return out, err
	}
	if ms := all[contentID]; ms != nil {
		out.Memberships = ms
	}
	ids := []string{}
	for _, m := range out.Memberships {
		ids = append(ids, string(m.EntityID))
	}
	if len(ids) == 0 {
		return out, s.read(ctx, func(q Querier) error {
			var exists bool
			if err := q.QueryRow(ctx, fmt.Sprintf(`SELECT EXISTS (SELECT 1 FROM %s WHERE tenant_id = $1 AND id = $2)`, s.table("content_items")), s.tenant, contentID).Scan(&exists); err != nil {
				return err
			}
			if !exists {
				return fmt.Errorf("%w: content %s", ErrNotFound, contentID)
			}
			return nil
		})
	}
	cardOpts := ListOptions{Language: language, Limit: 200, IncludeInternal: true}
	validated, err := s.validateListOptions(cardOpts, ids, readScope{}, false)
	if err != nil {
		return out, err
	}
	err = s.read(ctx, func(q Querier) error {
		qCompiled, err := s.compileForRead(ctx, q, validated)
		if err != nil {
			return err
		}
		qCompiled.limit, qCompiled.args["limit"] = len(ids), len(ids)+1
		page, err := s.cards(ctx, q, qCompiled)
		out.Entities = page.Entities
		return err
	})
	return out, err
}
