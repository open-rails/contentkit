package urlstore

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"

	contenturl "github.com/open-rails/contentkit/contenturl"
	"github.com/open-rails/contentkit/internal/httpapi"
)

// Router maps content kinds to the host's routes over a Store.
type Router struct {
	store *Store
	opts  contenturl.RouterOptions
	log   *slog.Logger
}

// NewRouter validates the options and returns the router.
func NewRouter(store *Store, opts contenturl.RouterOptions) (*Router, error) {
	if store == nil {
		return nil, fmt.Errorf("%w: Store is required", contenturl.ErrInvalid)
	}
	if len(opts.Languages) == 0 {
		return nil, fmt.Errorf("%w: Languages is required", contenturl.ErrInvalid)
	}
	if err := opts.Routes.Validate(opts.Languages); err != nil {
		return nil, err
	}
	opts.BaseURL = strings.TrimSuffix(opts.BaseURL, "/")
	if opts.BaseURL != "" && !strings.HasPrefix(opts.BaseURL, "https://") && !strings.HasPrefix(opts.BaseURL, "http://") {
		return nil, fmt.Errorf("%w: BaseURL %q must be an http(s) origin", contenturl.ErrInvalid, opts.BaseURL)
	}
	log := opts.Logger
	if log == nil {
		log = slog.Default()
	}
	return &Router{store: store, opts: opts, log: log}, nil
}

// Path returns link's canonical path in language (the default when ""), with
// its slug there; false when its kind has no route.
func (r *Router) Path(link contenturl.Link, language string) (string, bool) {
	return Canonical(r.opts.Routes, r.opts.Languages, language, link)
}

// visibility is the host's verdict on each link.
func (r *Router) visibility(req *http.Request, links []contenturl.Link) ([]contenturl.Visibility, error) {
	if r.opts.Visibility == nil || len(links) == 0 {
		out := make([]contenturl.Visibility, len(links))
		for i := range out {
			out[i] = contenturl.Visible
		}
		return out, nil
	}
	v, err := r.opts.Visibility(req, links)
	if err == nil && len(v) != len(links) {
		err = fmt.Errorf("contenturl: Visibility answered %d verdicts for %d links", len(v), len(links))
	}
	return v, err
}

// resolveAliases resolves legacy identifiers for req's visitor, as the
// codes route resolves a code: hidden content is not_found, removed content
// gone. language picks the paths' prefix and slug.
func (r *Router) resolveAliases(req *http.Request, keys []contenturl.AliasKey, language string) (contenturl.AliasResults, error) {
	matches, err := r.store.ResolveAliases(req.Context(), keys)
	if err != nil {
		return contenturl.AliasResults{}, err
	}
	var links []contenturl.Link
	for _, m := range matches {
		if m != nil {
			links = append(links, m.Link)
		}
	}
	verdicts, err := r.visibility(req, links)
	if err != nil {
		return contenturl.AliasResults{}, err
	}
	out := contenturl.AliasResults{Aliases: make([]contenturl.AliasResult, len(keys))}
	n := 0
	for i, m := range matches {
		res := contenturl.AliasResult{AliasKey: keys[i], Status: contenturl.AliasNotFound}
		if m != nil {
			switch verdicts[n] {
			case contenturl.Visible:
				path, _ := r.Path(m.Link, language)
				res.Status, res.Resolved, res.Locator = contenturl.AliasFound, &contenturl.Resolved{Link: m.Link, Path: path}, m.Locator
			case contenturl.Gone:
				res.Status = contenturl.AliasGone
			}
			n++
		}
		out.Aliases[i] = res
	}
	return out, nil
}

// Handler serves GET /{code}[?lang=xx]: the code's link and canonical path,
// for clients that hold only a code. Any Crockford spelling resolves; the
// response carries the canonical code. Unknown and hidden codes are 404
// not_found, Gone content 410 gone, malformed codes 400 invalid_request.
// POST /aliases resolves legacy identifiers the same way, in batches. The
// engine serves them as the codes route group (/v1/codes).
//
// guard binds each request's actor (the code lookup is public; an editor's
// draft resolves only for them).
func (r *Router) Handler(guard httpapi.Guard) http.Handler {
	mux := http.NewServeMux()
	httpapi.Mount(mux, guard, r, codeRoutes)
	return mux
}

func init() { httpapi.Register(httpapi.Codes, codeRoutes) }

var codeRoutes = []httpapi.Route[*Router]{
	{Spec: httpapi.Spec{Method: httpapi.GET, Path: "/{code}", Resource: "codes", Auth: httpapi.Public,
		Doc: "A content code's link and canonical path; any spelling of the code resolves. With v, the live version that code names, if any. An editor of content not live yet gets it privately (no-store, noindex).",
		Query: []httpapi.Param{httpapi.Text("lang", "the language of the path's prefix and slug; the site's default by default"),
			httpapi.Text("v", "a version code (the page's ?v=)")},
		Responses: []httpapi.Reply{httpapi.OK(contenturl.Resolved{})}, Errors: []string{"gone", httpapi.CodeNotFound}},
		Serve: httpapi.H((*Router).resolve)},
	{Spec: httpapi.Spec{Method: httpapi.POST, Path: "/aliases", Resource: "codes", Auth: httpapi.Open,
		Doc: "Resolves legacy identifiers (the import's aliases) to their content's link, canonical path and locator, in order, following merges: " +
			"found, not_found (unknown or hidden) or gone; at most 100.",
		Query:   []httpapi.Param{httpapi.Text("lang", "the language of the paths' prefix and slug; the site's default by default")},
		Request: contenturl.AliasLookup{}, Responses: []httpapi.Reply{httpapi.OK(contenturl.AliasResults{})}},
		Serve: httpapi.H((*Router).aliases)},
}

// ResolveDirect resolves rawCode without an *http.Request. It returns
// contenturl.ErrInvalid for malformed codes or unknown languages, and the
// resolved link + visibility verdict otherwise.
func (r *Router) ResolveDirect(ctx context.Context, rawCode, lang, versionCode string, visibility func(context.Context, []contenturl.Link) ([]contenturl.Visibility, error)) (contenturl.Resolved, contenturl.Visibility, error) {
	code, err := contenturl.ParseCode(rawCode)
	if err != nil {
		return contenturl.Resolved{}, contenturl.Hidden, fmt.Errorf("%w: not a content code", contenturl.ErrInvalid)
	}
	if lang != "" && !slices.Contains(r.opts.Languages, lang) {
		return contenturl.Resolved{}, contenturl.Hidden, fmt.Errorf("%w: unknown language", contenturl.ErrInvalid)
	}
	links, err := r.store.Resolve(ctx, []contenturl.Code{code})
	if err != nil {
		return contenturl.Resolved{}, contenturl.Hidden, err
	}
	link, found := links[code]
	if !found {
		return contenturl.Resolved{}, contenturl.Hidden, nil
	}
	v := contenturl.Visible
	if visibility != nil {
		vs, err := visibility(ctx, []contenturl.Link{link})
		if err != nil {
			return contenturl.Resolved{}, contenturl.Hidden, err
		}
		if len(vs) != 1 {
			return contenturl.Resolved{}, contenturl.Hidden, fmt.Errorf("contenturl: Visibility answered %d verdicts for 1 link", len(vs))
		}
		v = vs[0]
	}
	if v != contenturl.Visible && v != contenturl.Preview {
		return contenturl.Resolved{}, v, nil
	}
	path, _ := r.Path(link, lang)
	out := contenturl.Resolved{Link: link, Path: path}
	if versionCode != "" {
		if vc, err := ParseVersionCode(versionCode); err == nil {
			key := contenturl.VersionKey{ContentID: link.ContentID, Code: vc}
			ids, err := r.store.Versions(ctx, []contenturl.VersionKey{key})
			if err != nil {
				return contenturl.Resolved{}, v, err
			}
			out.VersionID = ids[key]
		}
	}
	return out, v, nil
}

func (r *Router) resolve(w http.ResponseWriter, req *http.Request) {
	code, err := contenturl.ParseCode(req.PathValue("code"))
	if err != nil {
		httpapi.WriteError(w, http.StatusBadRequest, httpapi.CodeInvalidRequest, "not a content code")
		return
	}
	var query url.Values
	if req.URL.RawQuery != "" {
		query = req.URL.Query()
	}
	lang := query.Get("lang")
	if lang != "" && !slices.Contains(r.opts.Languages, lang) {
		httpapi.WriteError(w, http.StatusBadRequest, httpapi.CodeInvalidRequest, "unknown language")
		return
	}
	links, err := r.store.Resolve(req.Context(), []contenturl.Code{code})
	link, found := links[code]
	v := contenturl.Hidden
	if err == nil && found {
		var vs []contenturl.Visibility
		if vs, err = r.visibility(req, []contenturl.Link{link}); err == nil {
			v = vs[0]
		}
	}
	switch {
	case err == nil && v != contenturl.Visible && v != contenturl.Gone && v != contenturl.Preview:
		httpapi.WriteError(w, http.StatusNotFound, httpapi.CodeNotFound, "no content has this code")
	case err != nil:
		r.log.ErrorContext(req.Context(), "contenturl: resolve", "code", code, "err", err)
		httpapi.WriteError(w, http.StatusInternalServerError, httpapi.CodeInternal, "internal error")
	case v == contenturl.Gone:
		httpapi.WriteError(w, http.StatusGone, "gone", "this content was removed")
	default:
		if v == contenturl.Preview {
			private(w)
		}
		path, _ := r.Path(link, lang)
		out := contenturl.Resolved{Link: link, Path: path}
		if v, err := ParseVersionCode(query.Get(contenturl.VersionParam)); err == nil {
			key := contenturl.VersionKey{ContentID: link.ContentID, Code: v}
			ids, err := r.store.Versions(req.Context(), []contenturl.VersionKey{key})
			if err != nil {
				r.log.ErrorContext(req.Context(), "contenturl: resolve version", "code", code, "version", v, "err", err)
				httpapi.WriteError(w, http.StatusInternalServerError, httpapi.CodeInternal, "internal error")
				return
			}
			out.VersionID = ids[key]
		}
		httpapi.WriteJSON(w, http.StatusOK, out)
	}
}

func (r *Router) aliases(w http.ResponseWriter, req *http.Request) {
	lang := req.URL.Query().Get("lang")
	if lang != "" && !slices.Contains(r.opts.Languages, lang) {
		httpapi.WriteError(w, http.StatusBadRequest, httpapi.CodeInvalidRequest, "unknown language")
		return
	}
	var in contenturl.AliasLookup
	if err := httpapi.DecodeJSON(w, req, 1<<20, &in); err != nil {
		httpapi.WriteError(w, http.StatusBadRequest, httpapi.CodeInvalidRequest, err.Error())
		return
	}
	if len(in.Aliases) > contenturl.MaxAliases {
		httpapi.WriteError(w, http.StatusBadRequest, httpapi.CodeInvalidRequest, fmt.Sprintf("at most %d aliases", contenturl.MaxAliases))
		return
	}
	out, err := r.resolveAliases(req, in.Aliases, lang)
	switch {
	case errors.Is(err, contenturl.ErrInvalid):
		httpapi.WriteError(w, http.StatusBadRequest, httpapi.CodeInvalidRequest, httpapi.Rule(err, httpapi.CodeInvalidRequest))
	case err != nil:
		r.log.ErrorContext(req.Context(), "contenturl: resolve aliases", "err", err)
		httpapi.WriteError(w, http.StatusInternalServerError, httpapi.CodeInternal, "internal error")
	default:
		httpapi.WriteJSON(w, http.StatusOK, out)
	}
}

// private marks a response only its viewer may see: no shared caching, no indexing.
func private(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Robots-Tag", "noindex")
}
