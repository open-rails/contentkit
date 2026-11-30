package catalogstore

import (
	"context"
	"net/http"

	catalog "github.com/open-rails/contentkit/catalog"
	"github.com/open-rails/contentkit/contentref"
	"github.com/open-rails/contentkit/contenturl"
	"github.com/open-rails/contentkit/media/versions"
)

// Edition is the version content (its id or code) opens for r's viewer, as
// GET /contents/{id} with the same v and language selects it: version (an id
// or code) when they see it live, edit or inspect it, else the language's
// default.
// found is false for content they do not see.
func (s *Store) Edition(r *http.Request, content, version string) (versions.Target, bool, error) {
	ctx := r.Context()
	id := content
	if contentref.ValidateID(content) != nil {
		code, err := contenturl.ParseCode(content)
		if err != nil {
			return versions.Target{}, false, nil
		}
		links, err := s.codes.Resolve(ctx, []contenturl.Code{code})
		if err != nil {
			return versions.Target{}, false, err
		}
		link, ok := links[code]
		if !ok {
			return versions.Target{}, false, nil
		}
		id = link.ContentID
	}
	v, err := s.viewer(r, catalog.ViewerOptions{})
	if err != nil {
		return versions.Target{}, false, err
	}
	views, err := v.decide(ctx, []string{id}, true)
	if err != nil {
		return versions.Target{}, false, err
	}
	iv := views[id]
	if iv == nil || !iv.visible || len(iv.versions) == 0 {
		return versions.Target{}, false, nil
	}
	codes, err := s.versionCodes(ctx, id, version)
	if err != nil {
		return versions.Target{}, false, err
	}
	vs := make([]catalog.Version, len(iv.versions))
	for i, row := range iv.versions {
		vs[i] = catalog.Version{ID: row.versionID, Code: codes[row.versionID], Languages: row.languages, Live: v.live(row) && !row.deleted && !row.contentDeleted}
		if row.deleted {
			vs[i].State = "deleted"
		}
	}
	picked, _ := pickVersion(vs, v.language, version, iv.editor || iv.readRestricted)
	return versions.Target{Content: id, Version: picked.ID}, true, nil
}

// versionCodes are content's version codes by id, read only when a version
// was asked for.
func (s *Store) versionCodes(ctx context.Context, content, version string) (map[string]string, error) {
	out := map[string]string{}
	if version == "" {
		return out, nil
	}
	rows, err := s.pool.Query(ctx, "SELECT id, code FROM "+s.t.versions+" WHERE tenant_id = $1 AND content_id = $2", s.tenant, content)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, code string
		if err := rows.Scan(&id, &code); err != nil {
			return nil, err
		}
		out[id] = code
	}
	return out, rows.Err()
}
