package catalogstore

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/authkit/auth"
	"github.com/open-rails/contentkit/access"
	catalog "github.com/open-rails/contentkit/catalog"
	"github.com/open-rails/contentkit/entities"
	entitystore "github.com/open-rails/contentkit/internal/entitystore"
	"github.com/open-rails/contentkit/internal/gate"
	"github.com/open-rails/contentkit/internal/normalize"
	"github.com/open-rails/contentkit/internal/search"
	"github.com/open-rails/contentkit/kinds"
)

// ManagementSearch uses current operator text, not public approved snapshots.
// Staff, creator and owner-entity eligibility runs inside every indexed SQL query
// before its limit; entity names require the same authority as /manage/entities.
func (s *Store) ManagementSearch(ctx context.Context, actor access.Actor, q catalog.ManagementSearchQuery) (catalog.ManagementNames, error) {
	out := catalog.ManagementNames{Contents: []catalog.ManagementName{}, Entities: []entities.EntityCard{}}
	if actor.Anonymous || actor.ID == "" {
		return out, ErrForbidden
	}
	if !q.IncludeContents && !q.IncludeEntities {
		return out, invalid("select include_contents or include_entities")
	}
	if q.Limit == 0 {
		q.Limit = 8
	}
	if q.Limit < 1 || q.Limit > 20 {
		return out, invalid("limit must be between 1 and 20")
	}
	if q.Language == "" {
		q.Language = s.defaultLanguage()
	}
	if err := s.checkLanguage(q.Language); err != nil {
		return out, err
	}
	validateKinds := func(names []string, entity bool) ([]string, error) {
		names = slices.Clone(names)
		if len(names) == 0 {
			if entity {
				for name := range s.cfg.EntityKinds {
					names = append(names, name)
				}
			} else {
				for name := range s.cfg.Kinds {
					names = append(names, name)
				}
			}
		}
		for i, name := range names {
			name = strings.TrimSpace(name)
			if entity {
				if _, ok := s.cfg.EntityKinds[name]; !ok {
					return nil, invalid("entity kind %q is not configured", name)
				}
			} else if _, ok := s.cfg.Kinds[name]; !ok {
				return nil, invalid("content kind %q is not configured", name)
			}
			names[i] = name
		}
		slices.Sort(names)
		return slices.Compact(names), nil
	}
	var err error
	if q.IncludeContents {
		if q.ContentKinds, err = validateKinds(q.ContentKinds, false); err != nil {
			return out, err
		}
	}
	if q.IncludeEntities {
		if q.EntityKinds, err = validateKinds(q.EntityKinds, true); err != nil {
			return out, err
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var seesAll, canEntities bool
	if !actor.Anonymous && actor.ID != "" {
		checks := []gate.ScopedCheck{{Permission: string(access.ContentWrite)}, {Permission: string(access.ContentViewRestricted)}}
		if q.IncludeEntities {
			checks = append(checks, gate.ScopedCheck{Permission: string(access.EntitiesWrite)})
		}
		res, err := gate.CanBatch(ctx, s.guard.Auth, actor, checks)
		if err != nil {
			return out, &catalog.AuthError{Err: err}
		}
		seesAll = res[0] || res[1]
		if len(res) > 2 {
			canEntities = res[2]
		}
	}
	canContents := q.IncludeContents && (seesAll || actor.Member())
	if !canContents && !canEntities {
		return out, ErrForbidden
	}
	query := strings.TrimSpace(q.Query)
	if query == "" || !normalize.HasAnyLetterOrNumber(query) {
		return out, nil
	}
	if canContents && len(q.ContentKinds) > 0 {
		editorEntities := []string{}
		own := ownAccess{entities: []string{}}
		if !seesAll {
			if app, err := s.ownAppAccess(ctx, actor, false); err != nil {
				return out, err
			} else {
				own.app = app
			}
			if source, ok := s.entities.(interface {
				ContentAuthorities(context.Context, auth.Authenticator, access.Actor) ([]entities.EntityID, []entities.EntityID, error)
			}); ok {
				edIDs, auIDs, err := source.ContentAuthorities(ctx, s.guard.Auth, actor)
				if err != nil {
					return out, &catalog.AuthError{Err: err}
				}
				for _, id := range edIDs {
					editorEntities = append(editorEntities, string(id))
				}
				for _, id := range auIDs {
					own.entities = append(own.entities, string(id))
				}
			}
		}
		args := pgx.NamedArgs{"ms_staff": seesAll, "ms_account": actor.AccountID, "ms_groups": editorEntities, "ms_own_app": own.app, "ms_own_channels": own.entities}
		allowed := `(@ms_staff OR ` + ownOrEditorSQL("c", "@ms_account", "@ms_own_app", "@ms_own_channels", "@ms_groups") + `)`
		eligible := &search.Eligibility{SQL: `SELECT 0 AS priority WHERE EXISTS (SELECT 1 FROM ` + s.t.items + ` c
 WHERE c.tenant_id=sd.tenant_id AND c.id=sd.content_id AND c.kind=sd.content_kind AND c.state<>'deleted' AND ` + allowed + `)`, Args: args}
		hits, err := s.managementNameHits(ctx, query, q.Language, q.ContentKinds, q.Limit, eligible, search.CurrentContentNames)
		if err != nil {
			return out, err
		}
		ids := make([]string, 0, len(hits))
		for _, hit := range hits {
			ids = append(ids, hit.ContentID)
		}
		if len(ids) > 0 {
			args["ms_ids"], args["ms_tenant"], args["ms_language"], args["ms_default"] = ids, s.tenant, q.Language, s.defaultLanguage()
			titleKinds := []string{}
			for kind, spec := range s.cfg.Kinds {
				if spec.TitlePolicy == kinds.TitleOriginalAndVersion {
					titleKinds = append(titleKinds, kind)
				}
			}
			args["ms_title_kinds"] = titleKinds
			rows, err := s.pool.Query(ctx, `SELECT c.id,c.kind,coalesce(cd.code,''),coalesce(vt.title,''),coalesce(vt.language,''),coalesce(vt.label,''),CASE WHEN c.state='published' AND coalesce(vt.released,false) THEN c.published_at END,coalesce(c.attributes,'{}'::jsonb) FROM `+s.t.items+` c
 LEFT JOIN `+s.qs+`.content_codes cd ON cd.tenant_id=c.tenant_id AND cd.content_kind=c.kind AND cd.content_id=c.id
 LEFT JOIN LATERAL (SELECT coalesce(nullif(t.title,''),CASE WHEN c.kind=ANY(@ms_title_kinds::text[]) THEN nullif(v.original_title,'') END,'') title,
 coalesce(t.language,v.languages[1],'') language,coalesce(v.label,'') label,v.released FROM `+s.t.versions+` v LEFT JOIN `+s.t.versionText+` t ON t.tenant_id=v.tenant_id AND t.version_id=v.id
 WHERE v.tenant_id=c.tenant_id AND v.content_id=c.id AND v.state<>'deleted'
 ORDER BY coalesce(@ms_language=ANY(v.languages),false) DESC,v.released DESC,v.position,t.language=@ms_language DESC,t.language LIMIT 1) vt ON true
 WHERE c.tenant_id=@ms_tenant AND c.id=ANY(@ms_ids::text[]) AND c.state<>'deleted' AND `+allowed+`
 ORDER BY array_position(@ms_ids::text[],c.id)`, args)
			if err != nil {
				return out, err
			}
			for rows.Next() {
				var name catalog.ManagementName
				var rawAttrs []byte
				if err = rows.Scan(&name.ID, &name.Kind, &name.Code, &name.Title, &name.Language, &name.VersionLabel, &name.PublishedAt, &rawAttrs); err != nil {
					rows.Close()
					return out, err
				}
				if len(rawAttrs) > 0 {
					_ = json.Unmarshal(rawAttrs, &name.Attributes)
				}
				out.Contents = append(out.Contents, name)
			}
			rows.Close()
			if err = rows.Err(); err != nil {
				return out, err
			}
		}
	}
	if canEntities && len(q.EntityKinds) > 0 {
		eligible := &search.Eligibility{SQL: `SELECT 0 AS priority WHERE EXISTS (SELECT 1 FROM ` + s.t.entities + ` g WHERE g.tenant_id=sd.tenant_id AND g.id=sd.content_id AND g.kind=sd.content_kind AND g.state='active')`}
		hits, err := s.managementNameHits(ctx, query, q.Language, q.EntityKinds, q.Limit, eligible, search.CurrentEntityNames)
		if err != nil {
			return out, err
		}
		ids := make([]entities.EntityID, 0, len(hits))
		rank := map[entities.EntityID]int{}
		for i, hit := range hits {
			id := entities.EntityID(hit.ContentID)
			ids = append(ids, id)
			rank[id] = i
		}
		if len(ids) > 0 {
			if s.entities == nil {
				return out, fmt.Errorf("catalog: entity management is not configured")
			}
			out.Entities, err = s.entities.Cards(ctx, ids, entitystore.CardOptions{Language: q.Language, IncludeInternal: true, NamesOnly: true})
			if err != nil {
				return out, err
			}
			slices.SortFunc(out.Entities, func(a, b entities.EntityCard) int { return rank[a.ID] - rank[b.ID] })
		}
	}
	return out, nil
}

func (s *Store) managementNameHits(ctx context.Context, query, language string, targetKinds []string, limit int, eligible *search.Eligibility, source search.NameSource) ([]search.Hit, error) {
	result, err := search.NameSearchFrom(ctx, s.pool, query, search.Options{
		Schema: s.schema, Tenant: s.tenant, Language: language, ContentKinds: targetKinds, Limit: limit * 2, Eligibility: eligible,
	}, source)
	if err != nil {
		return nil, err
	}
	type itemKey struct{ kind, id string }
	seen := make(map[itemKey]struct{}, len(result.Hits))
	hits := make([]search.Hit, 0, min(limit, len(result.Hits)))
	for _, h := range result.Hits {
		k := itemKey{h.ContentKind, h.ContentID}
		if _, ok := seen[k]; ok {
			continue
		}
		seen[k] = struct{}{}
		hits = append(hits, h)
		if len(hits) == limit {
			break
		}
	}
	return hits, nil
}
