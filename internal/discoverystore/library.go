package discoverystore

import (
	"context"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/contentkit/access"
	discovery "github.com/open-rails/contentkit/discovery"
	"github.com/open-rails/contentkit/internal/domainpolicy"
	"github.com/open-rails/contentkit/internal/edition"
	"github.com/open-rails/contentkit/internal/gate"
	"github.com/open-rails/contentkit/internal/locationpolicy"
	"github.com/open-rails/contentkit/kinds"
)

// Library lists the editions actor holds an exact version key of: the
// keys under the tenant's content prefix, from the request's one billing
// read. Deleted content is listed too, as purchase history, within the
// current domain's hard visibility boundary; it is not readable.
func (s *Service) Library(ctx context.Context, actor access.Actor, q discovery.LibraryQuery) (discovery.LibraryPage, error) {
	if q.Limit <= 0 {
		q.Limit = 20
	}
	q.Limit = min(q.Limit, 100)
	f, err := s.o.Gate.Filter(ctx, actor)
	if err != nil {
		return discovery.LibraryPage{}, err
	}
	versions := map[string][]string{}
	for v, c := range f.Versions() {
		versions[c] = append(versions[c], v)
	}
	ids := make([]string, 0, len(versions))
	for c := range versions {
		ids = append(ids, c)
	}
	page := discovery.LibraryPage{Items: []discovery.LibraryItem{}, Complete: f.Complete()}
	if len(ids) == 0 {
		return page, nil
	}
	policies, err := s.libraryDomain(ctx)
	if err != nil {
		return discovery.LibraryPage{}, err
	}
	hard := domainpolicy.Policies{}
	for kind, p := range policies {
		if p.MissingHard || p.MissingRequired || len(p.Required) > 0 || len(p.Blocked) > 0 {
			hard[kind] = p
		}
	}
	scope, args := hard.SQL("f", "library_domain")
	d, _ := s.o.Kinds.DomainFor(gate.Domain(ctx))
	block, err := locationpolicy.Resolve(ctx, s.o.Pool, s.o.Schema, s.o.Tenant, locationpolicy.DomainName(d.Name), actor.IP)
	if err != nil {
		return page, err
	}
	location, more := block.SQL("f", "library_location")
	scope = "(" + scope + " AND " + location + ")"
	for k, v := range more {
		args[k] = v
	}
	versionIDs := []string{}
	versionParents := []string{}
	for parent, ids := range versions {
		versionIDs = append(versionIDs, ids...)
		for range ids {
			versionParents = append(versionParents, parent)
		}
	}
	editionTitles := []string{}
	for name, kind := range s.o.Kinds.Kinds {
		if kind.TitlePolicy == kinds.TitleOriginalAndVersion {
			editionTitles = append(editionTitles, name)
		}
	}
	args["tenant"], args["ids"], args["language"], args["languages"], args["cursor"], args["limit"] = s.o.Tenant, ids, q.Language, s.o.Kinds.Languages, q.Cursor, q.Limit+1
	args["versions"], args["version_parents"], args["edition_titles"] = versionIDs, versionParents, editionTitles
	args["now"] = s.o.Now()
	// Eligibility is evaluated for each granted version. An unowned sibling
	// may never qualify the parent and reveal a blocked purchased edition.
	// As in catalog direct reads, only a matured live_from permits disclosure;
	// a grant never publishes an unreleased edition. Deleted purchased editions
	// retain live_from and can still appear.
	rows, err := s.o.Pool.Query(ctx, `SELECT c.id,c.kind,c.state='deleted' OR c.deleted_at IS NOT NULL,
 coalesce(ed.title,''),coalesce(ed.language,''),
 ed.ids
 FROM `+s.t.items+` c
 JOIN LATERAL (
  SELECT array_agg(v.id ORDER BY v.position,v.id) AS ids,
   (array_agg(vt.title ORDER BY coalesce(@language=ANY(v.languages),false) DESC,v.position,v.id) FILTER(WHERE coalesce(vt.title,'')<>''))[1] AS title,
   (array_agg(vt.language ORDER BY coalesce(@language=ANY(v.languages),false) DESC,v.position,v.id) FILTER(WHERE coalesce(vt.title,'')<>''))[1] AS language
  FROM `+s.t.versions+` v
  LEFT JOIN `+s.t.facets+` f ON f.tenant_id=v.tenant_id AND f.version_id=v.id
  LEFT JOIN LATERAL (SELECT coalesce(nullif(title,''),CASE WHEN c.kind=ANY(@edition_titles::text[]) THEN nullif(v.original_title,'') END,'') title,language FROM `+s.t.versionText+` x WHERE x.tenant_id=v.tenant_id AND x.version_id=v.id
   ORDER BY x.language=@language DESC,array_position(v.languages,x.language),array_position(@languages::text[],x.language),x.language LIMIT 1) vt ON true
  WHERE v.tenant_id=c.tenant_id AND v.content_id=c.id
   AND EXISTS (SELECT 1 FROM unnest(@versions::text[], @version_parents::text[]) held(version_id, content_id)
    WHERE held.version_id=v.id AND held.content_id=c.id)
   AND `+edition.Open("f", "@now::timestamptz")+`
   AND `+scope+`
  HAVING count(*)>0
 ) ed ON true

 WHERE c.tenant_id=@tenant AND c.id=ANY(@ids::text[]) AND (@cursor='' OR c.id<@cursor)
 ORDER BY c.id DESC LIMIT @limit`, args)
	if err != nil {
		return discovery.LibraryPage{}, err
	}
	items, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (discovery.LibraryItem, error) {
		var it discovery.LibraryItem
		err := r.Scan(&it.ContentID, &it.Kind, &it.Deleted, &it.Title, &it.Language, &it.VersionIDs)
		if it.VersionIDs == nil {
			it.VersionIDs = []string{}
		}
		slices.Sort(it.VersionIDs)
		return it, err
	})
	if err != nil {
		return discovery.LibraryPage{}, err
	}
	if len(items) > q.Limit {
		items = items[:q.Limit]
		page.NextCursor = items[q.Limit-1].ContentID
	}
	page.Items = items
	return page, nil
}

// libraryDomain resolves hard content boundaries for the current request.
func (s *Service) libraryDomain(ctx context.Context) (domainpolicy.Policies, error) {
	d, _ := s.o.Kinds.DomainFor(gate.Domain(ctx))
	return domainpolicy.Resolve(ctx, s.o.Pool, s.t.entities, s.o.Tenant, d, s.o.Kinds.ContentFilters.AppliesTo)
}
