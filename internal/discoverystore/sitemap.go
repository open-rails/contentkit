package discoverystore

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/contentkit/access"
	"github.com/open-rails/contentkit/catalog"
	"github.com/open-rails/contentkit/contenturl"
	discovery "github.com/open-rails/contentkit/discovery"
	"github.com/open-rails/contentkit/internal/httpapi"
	urlstore "github.com/open-rails/contentkit/internal/urlstore"
	"github.com/open-rails/contentkit/kinds"
	"github.com/open-rails/contentkit/media"
	"github.com/open-rails/contentkit/media/versions"
)

var sitemapRoutes = []httpapi.Route[handler]{
	{Spec: httpapi.Spec{Method: httpapi.GET, Path: "/sitemap/contents", Resource: "discovery", Auth: httpapi.Open,
		Doc: "Pages through the site's public content pages of one kind, by id, for host sitemaps: live, listed and in the request's site scope, each with every language it serves.",
		Query: []httpapi.Param{httpapi.Text("kind", "the content kind; required"), httpapi.Text("cursor", "the previous page's next_cursor"),
			httpapi.Int("limit", "page size: 1000 by default, at most 10000")},
		Responses: []httpapi.Reply{httpapi.OK(discovery.SitemapPage{})}}, Serve: httpapi.H(handler.sitemapContents)},
	{Spec: httpapi.Spec{Method: httpapi.GET, Path: "/sitemap/entities", Resource: "discovery", Auth: httpapi.Open,
		Doc: "Pages through the site's public group pages of one kind, by id, for host sitemaps: active groups holding content the site lists, each with the languages that content serves.",
		Query: []httpapi.Param{httpapi.Text("kind", "the group kind; required"), httpapi.Text("cursor", "the previous page's next_cursor"),
			httpapi.Int("limit", "page size: 1000 by default, at most 10000")},
		Responses: []httpapi.Reply{httpapi.OK(discovery.SitemapPage{})}}, Serve: httpapi.H(handler.sitemapEntities)},
}

func (h handler) sitemapOptions(r *http.Request) (discovery.SitemapOptions, error) {
	limit, err := intParam(r, "limit")
	q := r.URL.Query()
	return discovery.SitemapOptions{Host: r.Host, Kind: q.Get("kind"), Cursor: q.Get("cursor"), Limit: limit}, err
}

func (h handler) sitemapContents(w http.ResponseWriter, r *http.Request) {
	o, err := h.sitemapOptions(r)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	page, err := h.s.SitemapContents(r.Context(), o)
	h.reply(w, r, page, err)
}

func (h handler) sitemapEntities(w http.ResponseWriter, r *http.Request) {
	o, err := h.sitemapOptions(r)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	page, err := h.s.SitemapEntities(r.Context(), o)
	h.reply(w, r, page, err)
}

// sitemapRow is one page as its query reads it.
type sitemapRow struct {
	id, code, slug string
	slugs          map[string]string
	lastMod        *time.Time
	languages      []string
}

// SitemapContents pages the site's public pages of a content kind.
func (s *Service) SitemapContents(ctx context.Context, o discovery.SitemapOptions) (discovery.SitemapPage, error) {
	k, ok := s.o.Kinds.Kinds[o.Kind]
	if !ok || k.Route == "" {
		return discovery.SitemapPage{Entries: []discovery.SitemapEntry{}}, fmt.Errorf("%w: kind %q is no content kind with pages", ErrInvalid, o.Kind)
	}
	page, err := s.sitemap(ctx, o, k.Route, func(pred string) string {
		return fmt.Sprintf(`SELECT c.id, coalesce(cd.code, ''), coalesce(cd.slug, ''), coalesce(cd.slugs, '{}'), c.updated_at, l.languages
FROM %[1]s c
CROSS JOIN LATERAL (SELECT array_agg(DISTINCT x ORDER BY x) AS languages FROM %[2]s f CROSS JOIN LATERAL unnest(f.languages) x
 WHERE f.tenant_id = c.tenant_id AND f.content_id = c.id AND %[4]s) l
JOIN %[3]s cd ON cd.tenant_id = c.tenant_id AND cd.content_kind = c.kind AND cd.content_id = c.id
WHERE c.tenant_id = @d_tenant AND c.kind = @d_kind AND c.id > @d_after AND l.languages IS NOT NULL
ORDER BY c.id LIMIT @d_limit`, s.t.items, s.t.facets, s.t.codes, pred)
	})
	if err != nil || s.o.Media == nil || !k.LockedView().Shows(kinds.ShowCover) {
		return page, err
	}
	var asked []versions.CoverOf
	var at []*discovery.SitemapAlias
	for i := range page.Entries {
		for j := range page.Entries[i].Languages {
			a := &page.Entries[i].Languages[j]
			asked, at = append(asked, versions.CoverOf{Kind: o.Kind, ID: page.Entries[i].ID, Language: a.Language}), append(at, a)
		}
	}
	if len(asked) == 0 {
		return page, nil
	}
	got, err := s.o.Media.Covers(ctx, asked)
	if err != nil {
		return page, err
	}
	for i, a := range at {
		if len(got[i]) > 0 {
			a.Image = media.PublicImage{Renditions: got[i]}.URL(math.MaxInt)
		}
	}
	return page, nil
}

// SitemapEntities pages the site's public pages of an entity kind: active
// entities holding content the site lists.
func (s *Service) SitemapEntities(ctx context.Context, o discovery.SitemapOptions) (discovery.SitemapPage, error) {
	k, ok := s.o.Kinds.EntityKinds[o.Kind]
	if !ok || k.Route == "" {
		return discovery.SitemapPage{Entries: []discovery.SitemapEntry{}}, fmt.Errorf("%w: kind %q is no group kind with pages", ErrInvalid, o.Kind)
	}
	return s.sitemap(ctx, o, k.Route, func(pred string) string {
		return fmt.Sprintf(`WITH entity_languages AS (
 SELECT g.id, array_agg(DISTINCT lang.language) AS languages
 FROM %[2]s f
 CROSS JOIN LATERAL unnest(f.entity_ids) AS e(entity_id)
 JOIN %[1]s g ON g.tenant_id = f.tenant_id AND g.id = e.entity_id
 CROSS JOIN LATERAL unnest(f.languages) AS lang(language)
 WHERE f.tenant_id = @d_tenant AND g.kind = @d_kind AND g.state = 'active' AND NOT g.internal AND g.id > @d_after
   AND lang.language = ANY(@d_langs::text[]) AND %[4]s
 GROUP BY g.id
)
SELECT g.id, coalesce(cd.code, ''), coalesce(cd.slug, g.slug), coalesce(cd.slugs, '{}'), g.updated_at, l.languages
FROM %[1]s g
JOIN entity_languages l ON l.id = g.id
JOIN %[3]s cd ON cd.tenant_id = g.tenant_id AND cd.content_kind = g.kind AND cd.content_id = g.id
WHERE g.tenant_id = @d_tenant AND g.kind = @d_kind AND g.state = 'active' AND NOT g.internal AND g.id > @d_after
ORDER BY g.id LIMIT @d_limit`, s.t.entities, s.t.facets, s.t.codes, pred)
	})
}

// sitemap runs one page of a feed's query, which selects sitemapRows under
// the site's indexable predicate over f, and builds each page's paths.
func (s *Service) sitemap(ctx context.Context, o discovery.SitemapOptions, route string, query func(pred string) string) (discovery.SitemapPage, error) {
	page := discovery.SitemapPage{Entries: []discovery.SitemapEntry{}}
	limit := o.Limit
	switch {
	case limit == 0:
		limit = 1000
	case limit > 10000:
		limit = 10000
	}
	after, err := decodeSitemapCursor(o.Cursor)
	if err != nil {
		return page, err
	}
	v, err := s.o.Visibility.Viewer(ctx, catalog.ViewerOptions{Actor: access.Actor{Anonymous: true}, Host: o.Host})
	if err != nil {
		return page, err
	}
	pred, args := v.Indexable("f")
	args["d_tenant"], args["d_kind"], args["d_after"], args["d_limit"], args["d_langs"] = s.o.Tenant, o.Kind, after, limit+1, s.languages()
	rows, err := s.readPool().Query(ctx, query(pred), args)
	if err != nil {
		return page, err
	}
	got, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (sitemapRow, error) {
		var x sitemapRow
		var slugs []byte
		if err := r.Scan(&x.id, &x.code, &x.slug, &slugs, &x.lastMod, &x.languages); err != nil {
			return x, err
		}
		return x, json.Unmarshal(slugs, &x.slugs)
	})
	if err != nil {
		return page, err
	}
	langs := s.languages()
	for i, x := range got {
		if i == limit {
			page.NextCursor = base64.RawURLEncoding.EncodeToString([]byte(got[limit-1].id))
			break
		}
		link := contenturl.Link{Code: contenturl.Code(x.code), Slug: x.slug, Slugs: x.slugs}
		e := discovery.SitemapEntry{ID: x.id, Code: x.code, LastMod: utc(x.lastMod), Languages: []discovery.SitemapAlias{}}
		for _, l := range langs {
			if slices.Contains(x.languages, l) {
				e.Languages = append(e.Languages, discovery.SitemapAlias{Language: l, Path: urlstore.Path(langs, l, route, link.Code, link.SlugFor(l))})
			}
		}
		if len(e.Languages) == 0 {
			continue
		}
		e.Path = e.Languages[0].Path
		page.Entries = append(page.Entries, e)
	}
	return page, nil
}

func decodeSitemapCursor(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	b, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil || len(b) == 0 || len(raw) > maxCursorBytes || !textValue(string(b)) {
		return "", fmt.Errorf("%w: cursor", ErrInvalid)
	}
	return string(b), nil
}

// utc is t in UTC; nil stays unknown.
func utc(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}
