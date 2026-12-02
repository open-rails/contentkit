package catalogstore

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"

	"github.com/open-rails/contentkit/access"
	"github.com/open-rails/contentkit/contentref"
	"github.com/open-rails/contentkit/internal/httpapi"
)

var (
	errProductsNotConfigured = errors.New("catalog: no billing products are configured (Deps.Products)")
	errProductsUnavailable   = errors.New("catalog: billing products are unavailable")
)

const productsDoc = " The key is the version's own, `{app}:content:{version id}`; holders of the product gain or lose the version at once."

var productRoutes = []httpapi.Route[*Store]{
	{Spec: httpapi.Spec{Method: httpapi.GET, Path: "/products", Resource: "products", Auth: httpapi.Staff, Perm: access.ProductsWrite.String(),
		Doc: "Billing products newest first, archived ones included, with their names, keys and current prices; version narrows them to the products selling that version's key.",
		Query: []httpapi.Param{httpapi.Text("version", "only products whose entitlements include this version's key"),
			httpapi.Text("cursor", "opaque continuation from the previous page"), httpapi.Int("limit", "page size: 100 by default, at most 100")},
		Responses: []httpapi.Reply{httpapi.OK(access.ProductPage{})}, Errors: []string{httpapi.CodeNotFound, "not_configured", httpapi.CodeUnavailable}},
		Serve: httpapi.H((*Store).handleProducts)},
	{Spec: httpapi.Spec{Method: httpapi.PUT, Path: "/versions/{id}/products/{product}", Resource: "products", Auth: httpapi.Staff, Perm: access.ProductsWrite.String(),
		Doc:       "Adds the version's key to a billing product's entitlements, keeping its other keys; idempotent." + productsDoc,
		Responses: []httpapi.Reply{httpapi.OK(access.Product{})}, Errors: []string{httpapi.CodeNotFound, "not_configured", httpapi.CodeUnavailable}},
		Serve: httpapi.H((*Store).handleAddProductKey)},
	{Spec: httpapi.Spec{Method: httpapi.DELETE, Path: "/versions/{id}/products/{product}", Resource: "products", Auth: httpapi.Staff, Perm: access.ProductsWrite.String(),
		Doc:       "Takes the version's key out of a billing product's entitlements, keeping its other keys; idempotent." + productsDoc,
		Responses: []httpapi.Reply{httpapi.NoContent}, Errors: []string{httpapi.CodeNotFound, "not_configured", httpapi.CodeUnavailable}},
		Serve: httpapi.H((*Store).handleRemoveProductKey)},
	{Spec: httpapi.Spec{Method: httpapi.GET, Path: "/entitlements", Resource: "products", Auth: httpapi.Staff, Perm: access.ProductsWrite.String(),
		Doc:       "Names entitlement keys for product screens: each key in order as a configured tier, one of this catalog's versions (its title) or channels (its name), or unknown; then each existing version named by version, with its key.",
		Query:     []httpapi.Param{httpapi.Repeated("key", "entitlement keys to name"), httpapi.Repeated("version", "version ids whose keys to name"), languageParam},
		Responses: []httpapi.Reply{httpapi.OK([]access.KeyLabel{})}, Errors: []string{httpapi.CodeInvalidRequest}},
		Serve: httpapi.H((*Store).handleKeyLabels)},
}

func (s *Store) handleProducts(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	in := access.ProductQuery{Cursor: q.Get("cursor")}
	var err error
	if v := q.Get("limit"); v != "" {
		if in.Limit, err = strconv.Atoi(v); err != nil || in.Limit < 1 || in.Limit > access.MaxProducts {
			writeErr(w, invalid("limit is 1 to %d", access.MaxProducts))
			return
		}
	}
	if s.products == nil {
		writeErr(w, errProductsNotConfigured)
		return
	}
	if v := q.Get("version"); v != "" {
		if in.Key, err = s.versionKey(r.Context(), v); err != nil {
			writeErr(w, err)
			return
		}
	}
	page, err := s.products.List(r.Context(), in)
	if err != nil {
		writeErr(w, fmt.Errorf("%w: %w", errProductsUnavailable, err))
		return
	}
	if page.Data == nil {
		page.Data = []access.Product{}
	}
	writeJSON(w, http.StatusOK, page)
}

func (s *Store) handleAddProductKey(w http.ResponseWriter, r *http.Request) {
	p, err := s.editProductKey(r, true)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

func (s *Store) handleRemoveProductKey(w http.ResponseWriter, r *http.Request) {
	if _, err := s.editProductKey(r, false); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusNoContent, nil)
}

func (s *Store) editProductKey(r *http.Request, add bool) (access.Product, error) {
	if s.products == nil {
		return access.Product{}, errProductsNotConfigured
	}
	key, err := s.versionKey(r.Context(), r.PathValue("id"))
	if err != nil {
		return access.Product{}, err
	}
	edit := s.products.RemoveKey
	if add {
		edit = s.products.AddKey
	}
	p, err := edit(r.Context(), r.PathValue("product"), key)
	switch {
	case errors.Is(err, access.ErrNoProduct):
		return access.Product{}, ErrNotFound
	case err != nil:
		return access.Product{}, fmt.Errorf("%w: %w", errProductsUnavailable, err)
	}
	return p, nil
}

// versionKey is the key of one of this catalog's versions, in any state.
func (s *Store) versionKey(ctx context.Context, id string) (string, error) {
	if contentref.ValidateID(id) != nil {
		return "", ErrNotFound
	}
	var found bool
	if err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM `+s.t.versions+` WHERE tenant_id = $1 AND id = $2)`, s.tenant, id).Scan(&found); err != nil {
		return "", err
	}
	if !found {
		return "", ErrNotFound
	}
	k, err := access.VersionKey(s.tenant, id)
	return k.String(), err
}

func (s *Store) handleKeyLabels(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	keys, versions := q["key"], q["version"]
	if n := len(keys) + len(versions); n == 0 || n > access.MaxKeyLabels {
		writeErr(w, invalid("name 1 to %d keys and versions", access.MaxKeyLabels))
		return
	}
	out, err := s.KeyLabels(r.Context(), keys, versions, q.Get("language"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// KeyLabels names keys, then the existing versions among versions.
func (s *Store) KeyLabels(ctx context.Context, keys, versions []string, language string) ([]access.KeyLabel, error) {
	if language == "" && len(s.cfg.Languages) > 0 {
		language = s.cfg.Languages[0]
	}
	out := make([]access.KeyLabel, 0, len(keys)+len(versions))
	var versionIDs, channelIDs []string
	for _, raw := range keys {
		l := access.KeyLabel{Key: raw}
		if k, err := access.ParseKey(raw); err == nil {
			switch {
			case k.Kind() == access.KeyTier && slices.Contains(s.cfg.Tiers, k.Tier()):
				l.Kind, l.ID, l.Name = access.LabelTier, k.Tier(), k.Tier()
			case k.Tenant() != s.tenant:
			case k.Kind() == access.KeyVersion:
				l.Kind, l.ID = access.LabelContent, k.Version()
				versionIDs = append(versionIDs, l.ID)
			case k.Kind() == access.KeyChannel:
				l.Kind, l.ID = access.LabelChannel, k.Channel()
				channelIDs = append(channelIDs, l.ID)
			}
		}
		out = append(out, l)
	}
	for _, id := range versions {
		if contentref.ValidateID(id) == nil {
			versionIDs = append(versionIDs, id)
		}
	}
	titles, err := s.versionTitles(ctx, versionIDs, language)
	if err != nil {
		return nil, err
	}
	names := map[string]string{}
	if s.channels != nil && len(channelIDs) > 0 {
		cards, err := s.channels.Cards(ctx, channelIDs, language)
		if err != nil {
			return nil, err
		}
		for _, c := range cards {
			names[c.ID] = c.Name
		}
	}
	for i := range out {
		switch out[i].Kind {
		case access.LabelContent:
			out[i].Name = titles[out[i].ID]
		case access.LabelChannel:
			out[i].Name = names[out[i].ID]
		}
	}
	for _, id := range versions {
		title, ok := titles[id]
		if !ok {
			continue
		}
		k, err := access.VersionKey(s.tenant, id)
		if err != nil {
			return nil, err
		}
		out = append(out, access.KeyLabel{Key: k.String(), Kind: access.LabelContent, ID: id, Name: title})
	}
	return out, nil
}

// versionTitles is each existing version's title in language, else in its
// first language, else any, with its label after a middle dot ("" for none).
func (s *Store) versionTitles(ctx context.Context, ids []string, language string) (map[string]string, error) {
	out := map[string]string{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := s.pool.Query(ctx, `SELECT v.id, v.label, coalesce((SELECT t.title FROM `+s.t.versionText+` t
 WHERE t.tenant_id = v.tenant_id AND t.version_id = v.id AND t.title <> ''
 ORDER BY t.language = $3 DESC, array_position(v.languages, t.language) NULLS LAST, t.language LIMIT 1), '')
 FROM `+s.t.versions+` v WHERE v.tenant_id = $1 AND v.id = ANY($2)`, s.tenant, ids, language)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, label, title string
		if err := rows.Scan(&id, &label, &title); err != nil {
			return nil, err
		}
		switch {
		case title == "":
			title = label
		case label != "":
			title += " · " + label
		}
		out[id] = title
	}
	return out, rows.Err()
}
