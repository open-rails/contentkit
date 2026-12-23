package discoverystore

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/contentkit/access"
	"github.com/open-rails/contentkit/catalog"
	"github.com/open-rails/contentkit/contentref"
	discovery "github.com/open-rails/contentkit/discovery"
	catalogstore "github.com/open-rails/contentkit/internal/catalogstore"
	contentstore "github.com/open-rails/contentkit/internal/contentstore"
	"github.com/open-rails/contentkit/internal/edition"
	entitlement "github.com/open-rails/contentkit/internal/entitlement"
	"github.com/open-rails/contentkit/internal/readingstore"
	"github.com/open-rails/contentkit/kinds"
)

// Filter selects contents: what lists and release dates share.
type Filter struct {
	Kind string
	// IDs bounds a public hydration read; normal visibility/domain rules apply.
	IDs []string
	// Entities are all required (effective on the card's version); a position
	// sort orders by the first, which must be of an ordered entity kind. A
	// reader's content filter never hides an entity's content from a list
	// requiring that entity.
	Entities []string
	// Traits are all required on the card's version.
	Traits []string
	// Attributes are "name:value" equalities on Kind's declared filterable
	// attributes, all required.
	Attributes []string
	// ReleasedOn is a day (YYYY-MM-DD) or month (YYYY-MM) of publication in
	// TimeZone.
	ReleasedOn string
	// TimeZone is an IANA zone; UTC by default.
	TimeZone string
	// ViewStatus is unseen, in_progress or completed: the reader's own.
	ViewStatus string
	// ChannelIDs keeps content one of these channels owns (the original feed);
	// owning is not membership and opens nothing.
	ChannelIDs []string
	// includeReposts is enabled only by the public channel feed.
	includeReposts bool
	// Creators keeps content one of these users is credited on.
	Creators []string
	// Access keeps content at one of these levels: public is what anyone
	// opens now (audience releases included), the others what stays locked at that
	// level.
	Access []string
	// Tiers keeps content locked behind one of these tiers.
	Tiers []string
}

// selective reports a filter that keeps few contents: entities, a channel,
// creators or ids.
func (f Filter) selective() bool {
	return len(f.Entities) > 0 || len(f.ChannelIDs) > 0 || len(f.Creators) > 0 || f.IDs != nil
}

// sel is one compiled request: the reader's predicate over content_facets
// row f, with its args.
type sel struct {
	where         []string
	args          pgx.NamedArgs
	listedIdx     int
	listedArgKeys []string
	reader        discovery.Reader
	viewer        *catalogstore.Viewer
	display       string // the language of cards' text and paths
	loc           *time.Location
	selective     bool // entities, channel, creators, ids or keyword match
	hiddenKnown   bool
	hasHidden     bool
}

func (q *sel) and(pred string, args pgx.NamedArgs) {
	q.where = append(q.where, pred)
	for k, v := range args {
		q.args[k] = v
	}
}

func (q *sel) predicate() string { return strings.Join(q.where, " AND ") }

// with is a copy of q also requiring pred.
func (q *sel) with(pred string, args pgx.NamedArgs) *sel {
	c := *q
	c.where, c.args = slices.Clone(q.where), maps.Clone(q.args)
	c.listedArgKeys = slices.Clone(q.listedArgKeys)
	c.and(pred, args)
	return &c
}

// withViewer returns a copy of q with its catalog visibility predicate
// swapped to v, avoiding filter re-validation and redundant DB checks.
func (q *sel) withViewer(v *catalogstore.Viewer) *sel {
	c := *q
	c.where = slices.Clone(q.where)
	c.args = maps.Clone(q.args)
	for _, k := range q.listedArgKeys {
		delete(c.args, k)
	}
	listed, largs := v.Listed("f")
	c.where[c.listedIdx] = "(" + listed + ")"
	c.listedArgKeys = make([]string, 0, len(largs))
	for k, val := range largs {
		c.args[k] = val
		c.listedArgKeys = append(c.listedArgKeys, k)
	}
	c.viewer = v
	return &c
}

// compile resolves the reader once and renders the filter over f.
func (s *Service) compile(ctx context.Context, r discovery.Reader, f Filter) (*sel, error) {
	return s.compileWithViewer(ctx, r, f, nil)
}

// compileKnown preserves the normal visibility policy and also retains
// temporarily unplayable items in a bounded known-ID selection or history.
func (s *Service) compileKnown(ctx context.Context, r discovery.Reader, f Filter) (*sel, error) {
	v, err := s.o.Visibility.Viewer(ctx, catalog.ViewerOptions{Actor: r.Actor, Host: r.Host, Language: r.Language, Mode: r.Mode})
	if err != nil {
		if errors.Is(err, catalogstore.ErrInvalid) {
			return nil, fmt.Errorf("%w: %s", ErrInvalid, err)
		}
		return nil, err
	}
	return s.compileWithViewer(ctx, r, f, v)
}

// compileWithViewer reuses a resolved request viewer for a private selection
// under the same domain, entitlements and captured clock. Nil resolves normally.
func (s *Service) compileWithViewer(ctx context.Context, r discovery.Reader, f Filter, v *catalogstore.Viewer) (*sel, error) {
	return s.compileWithViewerHidden(ctx, r, f, v, nil)
}

func (s *Service) compileWithViewerHidden(ctx context.Context, r discovery.Reader, f Filter, v *catalogstore.Viewer, knownHidden *bool) (*sel, error) {
	if r.Mode == "" {
		r.Mode = access.Lock
	}
	if r.Mode != access.Lock && r.Mode != access.Hide {
		return nil, fmt.Errorf("%w: mode %q is lock or hide", ErrInvalid, r.Mode)
	}
	if r.Language != "" {
		if err := s.checkLanguage(r.Language); err != nil {
			return nil, err
		}
	}
	q := &sel{args: pgx.NamedArgs{"d_tenant": s.o.Tenant}, reader: r, loc: time.UTC, selective: f.selective()}
	var err error
	if q.display, err = s.displayLanguage(cmpOr(r.DisplayLanguage, r.Language)); err != nil {
		return nil, err
	}
	q.args["d_display"], q.args["d_langs"] = q.display, s.languages()
	if f.TimeZone != "" {
		if q.loc, err = zone(f.TimeZone); err != nil {
			return nil, fmt.Errorf("%w: tz must name an IANA time zone", ErrInvalid)
		}
	}
	owners, err := uniqueIDs("channel_id", f.ChannelIDs)
	if err != nil {
		return nil, err
	}
	required, err := uniqueIDs("groups", f.Entities)
	if err != nil {
		return nil, err
	}
	selected := append(append([]string{}, required...), owners...)
	var internalFilter bool
	if len(selected) > 0 {
		if err := s.readPool().QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM `+s.t.entities+` WHERE tenant_id = $1 AND id = ANY($2::text[]) AND internal)`, s.o.Tenant, selected).Scan(&internalFilter); err != nil {
			return nil, err
		}
	}
	// A channel's feed shows its editors the channel's drafts too.
	if v == nil {
		var editorEntities, requested []string
		if !internalFilter {
			editorEntities = owners
			requested = required
		}
		v, err = s.o.Visibility.Viewer(ctx, catalog.ViewerOptions{Actor: r.Actor, Host: r.Host, Language: r.Language, Mode: r.Mode, EditorEntities: editorEntities,
			Requested: requested})
		if err != nil {
			if errors.Is(err, catalogstore.ErrInvalid) {
				return nil, fmt.Errorf("%w: %s", ErrInvalid, err)
			}
			return nil, err
		}
	}
	q.viewer = v
	listed, args := v.Listed("f")
	q.and("f.tenant_id = @d_tenant", nil)
	q.listedIdx = len(q.where)
	q.and("("+listed+")", args)
	q.listedArgKeys = slices.Collect(maps.Keys(args))
	if internalFilter {
		// Treat internal entities like unknown IDs so public filters cannot probe them.
		q.and("false", nil)
	}
	// A video lists once it plays; its page still opens it.
	if f.IDs != nil {
		if len(f.IDs) == 0 || len(f.IDs) > 100 {
			return nil, fmt.Errorf("%w: 1-100 content ids", ErrInvalid)
		}
		ids := make([]string, 0, len(f.IDs))
		for _, id := range f.IDs {
			if err := contentref.ValidateID(id); err != nil {
				return nil, fmt.Errorf("%w: content ids", ErrInvalid)
			}
			if !slices.Contains(ids, id) {
				ids = append(ids, id)
			}
		}
		q.and("f.content_id = ANY(@d_content_ids::text[])", pgx.NamedArgs{"d_content_ids": ids})
	}
	var kind kinds.Kind
	if f.Kind != "" {
		var ok bool
		if kind, ok = s.o.Kinds.Kinds[f.Kind]; !ok {
			return nil, fmt.Errorf("%w: kind %q is not configured", ErrInvalid, f.Kind)
		}
		q.and("f.kind = @d_kind", pgx.NamedArgs{"d_kind": f.Kind})
	}
	if len(required) > 0 {
		q.and("f.entity_ids @> @d_groups::text[]", pgx.NamedArgs{"d_groups": required})
	}
	if len(owners) > 0 {
		owned := "f.owner_entity_id = ANY(@d_owners::text[])"
		if f.includeReposts {
			owned = "(" + owned + " OR EXISTS (SELECT 1 FROM " + s.t.reposts + " rp WHERE rp.tenant_id=f.tenant_id AND rp.content_id=f.content_id AND rp.channel_id=ANY(@d_owners::text[])))"
			// A public feed never exposes unpublished or deleted originals, even to staff.
			q.and("NOT f.deleted AND "+edition.Open("f", "@cv_now::timestamptz")+" AND (@cv_language = '' OR @cv_language = ANY(f.languages))", nil)
		}
		q.and(owned, pgx.NamedArgs{"d_owners": owners})
	}
	if cs, err := uniqueIDs("creators", f.Creators); err != nil {
		return nil, err
	} else if len(cs) > 0 {
		q.and(`EXISTS (SELECT 1 FROM `+s.t.creators+` cc WHERE cc.tenant_id = f.tenant_id AND cc.content_id = f.content_id
 AND cc.user_id = ANY(@d_creators::text[]))`, pgx.NamedArgs{"d_creators": cs})
	}
	if err := s.accessFilter(q, f.Access, f.Tiers); err != nil {
		return nil, err
	}
	if ts, err := uniqueIDs("traits", f.Traits); err != nil {
		return nil, err
	} else if len(ts) > 0 {
		for _, t := range ts {
			if f.Kind != "" && !slices.Contains(kind.Versions.Traits, t) {
				return nil, fmt.Errorf("%w: kind %s declares no trait %q", ErrInvalid, f.Kind, t)
			}
		}
		q.and("f.traits @> @d_traits::text[]", pgx.NamedArgs{"d_traits": ts})
	}
	if len(f.Attributes) > 0 {
		attrs, err := attributes(f.Kind, kind, f.Attributes)
		if err != nil {
			return nil, err
		}
		q.and("f.attributes @> @d_attrs::jsonb", pgx.NamedArgs{"d_attrs": attrs})
	}
	if f.ReleasedOn != "" {
		from, to, err := releasedOn(f.ReleasedOn, q.loc)
		if err != nil {
			return nil, err
		}
		q.and("f.published_at >= @d_from AND f.published_at < @d_to", pgx.NamedArgs{"d_from": from, "d_to": to})
	}
	if who, known := s.reader(r); known {
		var hasHidden bool
		if knownHidden != nil {
			hasHidden = *knownHidden
		} else {
			if err := s.readPool().QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM `+s.t.reading+` WHERE app_id = $1 AND subject = $2 AND hidden)`, s.app(), who).Scan(&hasHidden); err != nil {
				return nil, err
			}
		}
		q.hiddenKnown, q.hasHidden = true, hasHidden
		if hasHidden {
			// Hidden galleries leave every list the reader is served.
			q.and(`NOT EXISTS (SELECT 1 FROM `+s.t.reading+` h WHERE h.app_id = @d_app AND h.subject = @d_reader AND h.content_id = f.content_id::uuid AND h.hidden)`,
				pgx.NamedArgs{"d_app": s.app(), "d_reader": who})
		}
	}
	if f.ViewStatus != "" {
		if err := s.viewStatus(q, f.ViewStatus); err != nil {
			return nil, err
		}
	}
	return q, nil
}

// accessFilter keeps content anyone opens now (public), content locked at
// the other levels named, and content locked behind the tiers named.
func (s *Service) accessFilter(q *sel, levels, tiers []string) error {
	levels, err := uniqueIDs("access", levels)
	if err != nil {
		return err
	}
	if tiers, err = uniqueIDs("tiers", tiers); err != nil {
		return err
	}
	for _, l := range levels {
		if !slices.Contains([]access.Level{access.Public, access.TierLevel, access.ChannelLevel, access.PPV, access.ChannelPPV}, access.Level(l)) {
			return fmt.Errorf("%w: access %q is public, tier, group, ppv or group_ppv", ErrInvalid, l)
		}
	}
	for _, t := range tiers {
		if !slices.Contains(s.o.Kinds.Tiers, t) {
			return fmt.Errorf("%w: tier %q is not configured", ErrInvalid, t)
		}
	}
	free := entitlement.PublicSQL("f")
	if len(levels) > 0 {
		q.and("(("+free+" AND 'public' = ANY(@d_levels::text[])) OR (NOT "+free+" AND (f.access_level = ANY(@d_levels::text[]) OR (cardinality("+entitlement.ReleasedTiersSQL("f")+")>0 AND 'tier'=ANY(@d_levels::text[])))))",
			pgx.NamedArgs{"d_levels": levels})
	}
	if len(tiers) > 0 {
		q.and("(NOT "+free+" AND ((f.access_level = 'tier' AND f.access_tiers && @d_tiers::text[]) OR "+entitlement.ReleasedTiersSQL("f")+" && @d_tiers::text[]))", pgx.NamedArgs{"d_tiers": tiers})
	}
	return nil
}

// uniqueIDs trims and dedupes a filter's ids, at most 50.
func uniqueIDs(name string, in []string) ([]string, error) {
	out := []string{}
	for _, id := range in {
		if id = strings.TrimSpace(id); id != "" && !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	if len(out) > 50 {
		return nil, fmt.Errorf("%w: at most 50 %s", ErrInvalid, name)
	}
	return out, nil
}

// attributes renders declared filterable attributes as one JSON containment.
func attributes(name string, kind kinds.Kind, raw []string) (string, error) {
	if name == "" {
		return "", fmt.Errorf("%w: attribute filters need a kind", ErrInvalid)
	}
	declared := map[string]kinds.Attribute{}
	values := map[string]any{}
	for _, a := range raw {
		n, v, ok := strings.Cut(a, ":")
		attr, declaredOK := kind.Attributes[n]
		if !ok || !declaredOK || !attr.Filterable {
			return "", fmt.Errorf("%w: attribute %q is not a filterable attribute of %s", ErrInvalid, n, name)
		}
		declared[n] = attr
		var typed any = v
		switch attr.Type {
		case "bool":
			b, err := strconv.ParseBool(v)
			if err != nil {
				return "", fmt.Errorf("%w: attribute %s is a bool", ErrInvalid, n)
			}
			typed = b
		case "int":
			i, err := strconv.ParseInt(v, 10, 64)
			if err != nil {
				return "", fmt.Errorf("%w: attribute %s is an int", ErrInvalid, n)
			}
			typed = i
		}
		values[n] = typed
	}
	norm, err := kinds.ValidateAttributes(declared, values)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	b, err := json.Marshal(norm)
	return string(b), err
}

// releasedOn is a day or month in loc as a time range.
func releasedOn(v string, loc *time.Location) (time.Time, time.Time, error) {
	if d, err := time.ParseInLocation(time.DateOnly, v, loc); err == nil {
		return d, d.AddDate(0, 0, 1), nil
	}
	if m, err := time.ParseInLocation("2006-01", v, loc); err == nil {
		return m, m.AddDate(0, 1, 0), nil
	}
	return time.Time{}, time.Time{}, fmt.Errorf("%w: released_on %q is YYYY-MM-DD or YYYY-MM", ErrInvalid, v)
}

// viewStatus keeps the reader's in-progress or completed contents, or drops
// those they opened or hid ("new to you"), from their reading state; a
// signed-out reader's by its anonymous id.
func (s *Service) viewStatus(q *sel, status string) error {
	who, known := s.reader(q.reader)
	if !known {
		return fmt.Errorf("%w: view_status needs a signed-in reader or an anonymous id", ErrInvalid)
	}
	if status == discovery.Unseen {
		pred, args := readingstore.ExcludeSeen(s.o.Schema, s.app(), who, readingstore.SeenOpened, "f.content_id")
		q.and(pred, args)
		return nil
	}
	read := `SELECT 1 FROM ` + s.t.reading + ` v WHERE v.app_id = @d_app AND v.subject = @d_reader AND v.content_id = f.content_id::uuid AND v.last_seen_at IS NOT NULL`
	args := pgx.NamedArgs{"d_app": s.app(), "d_reader": who, "d_complete": readingstore.OutcomeComplete}
	switch status {
	case discovery.InProgress:
		q.and("EXISTS ("+read+" AND v.best_outcome < @d_complete)", args)
	case discovery.Completed:
		q.and("EXISTS ("+read+" AND v.best_outcome = @d_complete)", args)
	default:
		return fmt.Errorf("%w: view_status %q is unseen, in_progress or completed", ErrInvalid, status)
	}
	return nil
}

func (s *Service) kindNames() []string {
	out := make([]string, 0, len(s.o.Kinds.Kinds))
	for k := range s.o.Kinds.Kinds {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// order is one parsed sort: an expression over f constant across a content's
// versions, its direction and the type its cursor value casts to.
type order struct {
	raw  string
	expr string
	join string
	desc bool
	cast string
	args pgx.NamedArgs
	// edition keys can differ between a content's versions (version
	// memberships): a content sorts by its shown edition's.
	edition bool
	// title sorts via content_facets.(sort_key, original_sort_key, sort_keys)
	// indexes with a preferred-edition guard instead of a full-catalog lateral.
	title      bool
	titleKind  string
	origKinds  []string
	localKinds []string
	// countsDriven enables index-driven top-N scans on content_interaction_counts
	// for non-selective sort=most_favorited and sort=top_rated queries (both
	// single-kind when countsKind is set and cross-kind when countsKind is empty).
	countsDriven bool
	countsKind   string
	countsExpr   string
	countsFilter string
	countsCast   string
}

func (s *Service) parseSort(ctx context.Context, raw string, f Filter) (order, error) {
	raw = s.sortName(raw, f.Kind)
	name, _, hasPeriod := strings.Cut(raw, ":")
	o := order{raw: raw, desc: true, cast: "float8", args: pgx.NamedArgs{}}
	if hasPeriod {
		return o, fmt.Errorf("%w: sort %q takes no period; popular takes window", ErrInvalid, raw)
	}
	switch name {
	case discovery.SortNewest:
		o.expr, o.cast, o.desc = "coalesce(f.published_at, 'epoch'::timestamptz)", "timestamptz", true
	case discovery.SortOldest:
		// An unknown publication time lists last either way.
		o.expr, o.cast, o.desc = "coalesce(f.published_at, '9999-12-31 23:59:59.999999+00'::timestamptz)", "timestamptz", false
	case discovery.SortTitle:
		o.cast, o.desc, o.title, o.titleKind = "text", false, true, f.Kind
		origKinds, localKinds := []string{}, []string{}
		for kind, model := range s.o.Kinds.Kinds {
			if model.TitlePolicy == kinds.TitleOriginalAndVersion {
				origKinds = append(origKinds, kind)
			} else {
				localKinds = append(localKinds, kind)
			}
		}
		slices.Sort(origKinds)
		slices.Sort(localKinds)
		o.origKinds, o.localKinds = origKinds, localKinds
		o.args["d_sort_title_kinds"] = origKinds
		o.expr = titleDenormExpr(f.Kind, origKinds, localKinds)
	case discovery.SortPopular:
		return o, fmt.Errorf("%w: popular pages its ranking, not an order", ErrInvalid)
	case discovery.SortTopRated:
		o.expr = contentstore.RatingSQL("coalesce(counts.likes, 0)", "coalesce(counts.dislikes, 0)")
		o.join = s.countsJoin()
		o.countsDriven = true
		o.countsKind = f.Kind
		o.countsExpr = contentstore.RatingSQL("counts.likes", "counts.dislikes")
		o.countsFilter = "(counts.likes + counts.dislikes) > 0 AND (" + o.countsExpr + ") > 0"
		o.countsCast = "float8"
	case discovery.SortMostFavorited:
		o.expr, o.cast, o.join = "coalesce(counts.favorites, 0)::bigint", "bigint", s.countsJoin()
		o.countsDriven = true
		o.countsKind = f.Kind
		o.countsExpr = "counts.favorites"
		o.countsFilter = "counts.favorites > 0"
		o.countsCast = "integer"

	case discovery.SortPosition:
		if len(f.Entities) == 0 {
			return o, fmt.Errorf("%w: sort position needs groups: it orders by the first", ErrInvalid)
		}
		entity := strings.TrimSpace(f.Entities[0])
		var kind string
		err := s.readPool().QueryRow(ctx, `SELECT kind FROM `+s.t.entities+` WHERE tenant_id = $1 AND id = $2 AND NOT internal`, s.o.Tenant, entity).Scan(&kind)
		switch {
		case errors.Is(err, pgx.ErrNoRows): // lists nothing
		case err != nil:
			return o, err
		case !s.o.Kinds.EntityKinds[kind].Ordered:
			return o, fmt.Errorf("%w: sort position needs an ordered group first; %s groups have no order", ErrInvalid, kind)
		}
		o.expr = fmt.Sprintf(`coalesce((SELECT min(m.position) FROM %s m WHERE m.tenant_id = f.tenant_id AND m.entity_id = @d_pgroup
 AND m.content_id = f.content_id AND (m.version_id IS NULL OR m.version_id = f.version_id) AND m.state = 'active'), 2147483647)::bigint`, s.t.memberships)
		o.cast, o.desc, o.edition, o.args["d_pgroup"] = "bigint", false, true, entity
	case discovery.SortRandom:
		o.expr, o.cast, o.desc = "md5(f.content_id || @d_seed::text)", "text", false
	default:
		return o, fmt.Errorf("%w: unknown sort %q", ErrInvalid, raw)
	}
	return o, nil
}

// countsJoin reads the current content-level aggregate once per content,
// irrespective of how many versions match. Version reactions remain separate.
func (s *Service) countsJoin() string {
	return "LEFT JOIN " + s.t.counts + " counts ON counts.tenant_id = f.tenant_id AND counts.content_kind = f.kind AND counts.content_id = f.content_id AND counts.content_version_id IS NULL"
}

func (s *Service) sortName(raw, kind string) string {
	if raw == "" {
		raw = s.o.Kinds.Kinds[kind].Sort
	}
	if raw == "" {
		raw = discovery.SortNewest
	}
	return raw
}

// cursor continues a sorted list after the item it names.
type cursor struct {
	Sort  string `json:"s"`
	Value string `json:"v"`
	ID    string `json:"id"`
	Seed  string `json:"r,omitempty"`
}

func (c cursor) encode() string {
	b, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(b)
}

// maxCursorBytes bounds an encoded cursor: a title sort key is its longest part.
const maxCursorBytes = 4096

var (
	seedPattern  = regexp.MustCompile(`^[0-9a-f]{16}$`)
	floatPattern = regexp.MustCompile(`^(-?[0-9]+(\.[0-9]+)?(e[+-][0-9]+)?|-?Infinity|NaN)$`)
)

// decodeCursor reads a cursor of sort; a value that is not of the sort's
// type is refused, never cast by the database.
func decodeCursor(raw, sort string) (cursor, error) {
	var c cursor
	if raw == "" {
		return c, nil
	}
	if len(raw) > maxCursorBytes {
		return c, fmt.Errorf("%w: cursor", ErrInvalid)
	}
	b, err := base64.RawURLEncoding.DecodeString(raw)
	if err == nil {
		err = json.Unmarshal(b, &c)
	}
	switch {
	case err != nil, c.Sort != sort, contentref.ValidateID(c.ID) != nil, !textValue(c.Value):
		return c, fmt.Errorf("%w: cursor", ErrInvalid)
	case c.Seed != "" && (sort != discovery.SortRandom || !seedPattern.MatchString(c.Seed)):
		return c, fmt.Errorf("%w: cursor seed", ErrInvalid)
	}
	return c, nil
}

// textValue is text the database stores: valid UTF-8 without NUL.
func textValue(s string) bool { return utf8.ValidString(s) && !strings.ContainsRune(s, 0) }

// cursorValue reports whether v is a sort key of o's type, as keyText renders it.
func (o order) cursorValue(v string) bool {
	switch o.cast {
	case "bigint":
		_, err := strconv.ParseInt(v, 10, 64)
		return err == nil
	case "float8":
		if !floatPattern.MatchString(v) {
			return false
		}
		f, err := strconv.ParseFloat(v, 64)
		if err != nil {
			return false
		}
		if f == 0 {
			mantissa, _, _ := strings.Cut(v, "e")
			if strings.ContainsAny(mantissa, "123456789") {
				return false
			}
		}
		return true
	case "timestamptz":
		t, err := time.Parse(time.RFC3339Nano, v)
		return err == nil && t.Year() >= 1 && t.Year() <= 9999
	}
	return true
}

// keyText renders expr, a sort key of o's type, as a cursor value: instants
// in UTC RFC 3339, whatever the session's DateStyle and TimeZone.
func (o order) keyText(expr string) string {
	if o.cast == "timestamptz" {
		return `to_char((` + expr + `) AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"')`
	}
	return "(" + expr + ")::text"
}

// zone is an IANA time zone; "Local" names the server's, which the database
// does not know. IANA backward link aliases are canonicalized so Go's tzdata
// and Debian 13+ Postgres without tzdata-legacy agree on the zone name.
func zone(name string) (*time.Location, error) {
	if name == "Local" {
		return nil, fmt.Errorf("time zone %q is not an IANA zone", name)
	}
	if canonical, ok := ianaBackwardZones[name]; ok {
		name = canonical
	}
	return time.LoadLocation(name)
}

func newSeed() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// pick is a content item and the version its card shows.
type pick struct {
	content, version string
}

// preference orders a content's matching versions by the default-version
// rule in the display language (internal/edition).
var preference = edition.Order("f", "@d_display::text")

// page lists one sorted page of contents and the cursor after it.
func (s *Service) page(ctx context.Context, q *sel, o order, after string, limit, offset int) ([]pick, string, error) {
	cur, err := decodeCursor(after, o.raw)
	if err != nil {
		return nil, "", err
	}
	if cur.ID != "" && !o.cursorValue(cur.Value) {
		return nil, "", fmt.Errorf("%w: cursor", ErrInvalid)
	}
	args := pgx.NamedArgs{"d_limit": limit + 1, "d_offset": offset}
	for k, v := range q.args {
		args[k] = v
	}
	for k, v := range o.args {
		args[k] = v
	}
	if o.raw == discovery.SortRandom && cur.Seed == "" {
		cur.Seed = newSeed()
	}
	args["d_seed"] = cur.Seed
	dir, cmp := "ASC", ">"
	if o.desc {
		dir, cmp = "DESC", "<"
	}
	// Order the contents first, then pick each one's version. A key every
	// version shares entities in the sort's order, so an index can end the scan
	// at the page; an edition's key is read from the edition the card shows.
	if cur.ID != "" {
		args["d_cv"], args["d_cid"] = cur.Value, cur.ID
	}
	var got []pageRow
	if o.countsDriven && !q.selective {
		var ok bool
		got, ok, err = s.pageByCounts(ctx, q, o, cur, args, limit, offset)
		if err != nil {
			return nil, "", err
		}
		if ok {
			return s.finishPage(ctx, q, o, cur, got, limit)
		}
	}
	var sql string
	switch {
	case o.join != "":
		// A joined score is per content: take each content once, then score it.
		where := "true"
		if cur.ID != "" {
			where += fmt.Sprintf(" AND ((%s), f.content_id) %s (@d_cv::%s, @d_cid::text)", o.expr, cmp, o.cast)
		}
		sql = fmt.Sprintf(`SELECT f.content_id, %[7]s FROM (SELECT DISTINCT f.tenant_id, f.kind, f.content_id FROM %[2]s f WHERE %[3]s) f %[4]s
 WHERE %[5]s ORDER BY (%[1]s) %[6]s, f.content_id %[6]s LIMIT @d_limit OFFSET @d_offset`, o.expr, s.t.facets, q.predicate(), o.join, where, dir, o.keyText(o.expr))
	case o.title && !q.selective:
		args["d_scan_limit"] = limit + 1 + offset
		sql = s.titlePageSQL(q, o, cur)
	case o.edition || o.title:
		after := "true"
		if cur.ID != "" {
			after = fmt.Sprintf("(c.sk, c.content_id) %s (@d_cv::%s, @d_cid::text)", cmp, o.cast)
		}
		sql = fmt.Sprintf(`SELECT c.content_id, `+o.keyText("c.sk")+` FROM (
 SELECT DISTINCT ON (f.content_id) f.content_id, (%s) AS sk FROM %s f WHERE %s ORDER BY f.content_id, %s) c
WHERE %s ORDER BY c.sk %s, c.content_id %s LIMIT @d_limit OFFSET @d_offset`, o.expr, s.t.facets, q.predicate(), preference, after, dir, dir)
	default:
		ordered := q
		if cur.ID != "" {
			ordered = q.with(fmt.Sprintf("((%s), f.content_id) %s (@d_cv::%s, @d_cid::text)", o.expr, cmp, o.cast), nil)
		}
		sql = fmt.Sprintf(`SELECT f.content_id, %[5]s FROM %[2]s f WHERE %[3]s
 GROUP BY (%[1]s), f.content_id ORDER BY (%[1]s) %[4]s, f.content_id %[4]s LIMIT @d_limit OFFSET @d_offset`, o.expr, s.t.facets, ordered.predicate(), dir, o.keyText(o.expr))
	}
	rows, err := s.readPool().Query(ctx, sql, args)
	if err != nil {
		return nil, "", err
	}
	got, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (pageRow, error) {
		var x pageRow
		err := r.Scan(&x.content, &x.sk)
		return x, err
	})
	if err != nil {
		return nil, "", err
	}
	return s.finishPage(ctx, q, o, cur, got, limit)
}

type pageRow struct {
	content, sk string
}

func (s *Service) finishPage(ctx context.Context, q *sel, o order, cur cursor, got []pageRow, limit int) ([]pick, string, error) {
	next := ""
	if len(got) > limit {
		last := got[limit-1]
		next = cursor{Sort: o.raw, Value: last.sk, ID: last.content, Seed: cur.Seed}.encode()
		got = got[:limit]
	}
	ids := make([]string, len(got))
	for i, x := range got {
		ids[i] = x.content
	}
	out, err := s.pickAmong(ctx, q, ids)
	if err != nil {
		return nil, "", err
	}
	return out, next, nil
}

// pageByCounts drives non-selective most_favorited and top_rated pages from
// content_interaction_counts' partial content-level indexes so Postgres stops
// after limit+1 visible hits instead of scanning every comment/content count
// row and content_facets row. Returns ok=false to fall back to the full join
// when an offset page crosses past the positive-score prefix.
func (s *Service) pageByCounts(ctx context.Context, q *sel, o order, cur cursor, baseArgs pgx.NamedArgs, limit, offset int) ([]pageRow, bool, error) {
	cursorZero := false
	if cur.ID != "" {
		v, err := strconv.ParseFloat(cur.Value, 64)
		if err != nil {
			return nil, false, nil
		}
		if o.countsCast == "integer" {
			iv, ierr := strconv.ParseInt(cur.Value, 10, 64)
			if ierr != nil || iv > 2147483647 || iv < -2147483648 {
				return nil, false, nil
			}
		}
		if v <= 0 {
			cursorZero = true
		}
	}
	var got []pageRow
	if !cursorZero {
		pArgs := maps.Clone(baseArgs)
		pArgs["d_scan_limit"] = limit + 1 + offset
		var where string
		if o.countsKind != "" {
			where = fmt.Sprintf("counts.tenant_id = @d_tenant AND counts.content_kind = @d_kind AND counts.content_version_id IS NULL AND %s", o.countsFilter)
		} else {
			where = fmt.Sprintf("counts.tenant_id = @d_tenant AND counts.content_version_id IS NULL AND counts.content_kind <> 'comment' AND %s", o.countsFilter)
		}
		if cur.ID != "" {
			where += fmt.Sprintf(" AND ((%s), counts.content_id) < (@d_cv::%s, @d_cid::text)", o.countsExpr, o.countsCast)
		}
		sql := fmt.Sprintf(`SELECT counts.content_id, %[1]s FROM %[2]s counts
 WHERE %[3]s
   AND EXISTS (SELECT 1 FROM %[4]s f WHERE f.tenant_id = counts.tenant_id AND f.kind = counts.content_kind AND f.content_id = counts.content_id AND %[5]s)
 ORDER BY (%[6]s) DESC, counts.content_id DESC LIMIT @d_scan_limit`,
			o.keyText(o.countsExpr), s.t.counts, where, s.t.facets, q.predicate(), o.countsExpr)
		rows, err := s.readPool().Query(ctx, sql, pArgs)
		if err != nil {
			return nil, false, err
		}
		got, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (pageRow, error) {
			var x pageRow
			err := r.Scan(&x.content, &x.sk)
			return x, err
		})
		if err != nil {
			return nil, false, err
		}
		if len(got) >= offset+limit+1 {
			return got[offset : offset+limit+1], true, nil
		}
		if offset > 0 {
			return nil, false, nil
		}
	} else if offset > 0 {
		return nil, false, nil
	}
	// Fewer than limit+1 positive-score items remain (or cursor is already at 0);
	// append the zero-score tail in content_id DESC order.
	need := (limit + 1) - len(got)
	if need <= 0 {
		return got, true, nil
	}
	zArgs := maps.Clone(baseArgs)
	zArgs["d_zero_limit"] = need
	zeroWhere := q.predicate() + fmt.Sprintf(
		` AND NOT EXISTS (SELECT 1 FROM %s counts WHERE counts.tenant_id = f.tenant_id AND counts.content_kind = f.kind AND counts.content_id = f.content_id AND counts.content_version_id IS NULL AND %s)`,
		s.t.counts, o.countsFilter)
	if cursorZero && cur.ID != "" {
		zeroWhere += " AND f.content_id < @d_cid::text"
	}
	zeroSQL := fmt.Sprintf(`SELECT f.content_id, '0'::text FROM %s f WHERE %s GROUP BY f.content_id ORDER BY f.content_id DESC LIMIT @d_zero_limit`,
		s.t.facets, zeroWhere)
	rows, err := s.readPool().Query(ctx, zeroSQL, zArgs)
	if err != nil {
		return nil, false, err
	}
	tail, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (pageRow, error) {
		var x pageRow
		err := r.Scan(&x.content, &x.sk)
		return x, err
	})
	if err != nil {
		return nil, false, err
	}
	return append(got, tail...), true, nil
}

// pickAmong returns the matching contents among ids with their versions, in
// ids order.
func (s *Service) pickAmong(ctx context.Context, q *sel, ids []string) ([]pick, error) {
	if len(ids) == 0 {
		return []pick{}, nil
	}
	args := pgx.NamedArgs{"d_ids": ids}
	for k, v := range q.args {
		args[k] = v
	}
	rows, err := s.readPool().Query(ctx, fmt.Sprintf(`SELECT DISTINCT ON (f.content_id) f.content_id, f.version_id FROM %s f
 WHERE %s AND f.content_id = ANY(@d_ids::text[]) ORDER BY f.content_id, %s`, s.t.facets, q.predicate(), preference), args)
	if err != nil {
		return nil, err
	}
	byID, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (pick, error) {
		var p pick
		err := r.Scan(&p.content, &p.version)
		return p, err
	})
	if err != nil {
		return nil, err
	}
	found := make(map[string]pick, len(byID))
	for _, p := range byID {
		found[p.content] = p
	}
	out := make([]pick, 0, len(found))
	for _, id := range ids {
		if p, ok := found[id]; ok {
			out = append(out, p)
			delete(found, id)
		}
	}
	return out, nil
}

// titleDenormExpr resolves a content_facets row's title sort key from its
// denormalized sort_key, original_sort_key and sort_keys columns without
// joining content_versions or content_version_text. Used for selective and
// keyword-filtered queries so q.predicate() (including PGroonga matches) is
// evaluated once.
func titleDenormExpr(kind string, origKinds, localKinds []string) string {
	const (
		localExpr = `COALESCE(f.sort_keys ->> @d_display::text, f.sort_key)`
		origExpr  = `COALESCE(NULLIF(COALESCE(f.sort_keys ->> @d_display::text, f.sort_key), ''::text), f.original_sort_key)`
	)
	switch {
	case kind != "":
		if slices.Contains(origKinds, kind) {
			return origExpr
		}
		return localExpr
	case len(origKinds) == 0:
		return localExpr
	case len(localKinds) == 0:
		return origExpr
	default:
		return `CASE WHEN f.kind = ANY(@d_sort_title_kinds::text[]) THEN ` + origExpr + ` ELSE ` + localExpr + ` END`
	}
}

// titlePageSQL orders contents by their shown edition's denormalized sort key
// using content_facets B-tree sort-key indexes for the default key and a tiny
// partial-index branch for versions with multi-language text overrides.
func (s *Service) titlePageSQL(q *sel, o order, cur cursor) string {
	const (
		localKey = `f.sort_key`
		origKey  = `COALESCE(NULLIF(f.sort_key, ''::text), f.original_sort_key)`
	)
	pred := q.predicate()
	preferred := fmt.Sprintf(`_cur._vid = (SELECT f.version_id FROM %s f WHERE f.tenant_id = _cur._tid AND f.content_id = _cur._cid AND %s ORDER BY %s LIMIT 1)`,
		s.t.facets, pred, preference)
	branch := func(keyExpr, extraWhere string) string {
		where := pred + " AND " + extraWhere
		if cur.ID != "" {
			where += fmt.Sprintf(" AND ((%s), f.content_id) > (@d_cv::text, @d_cid::text)", keyExpr)
		}
		return fmt.Sprintf(`(SELECT f.content_id, (%[1]s) AS sk FROM %[2]s f
 CROSS JOIN LATERAL (SELECT f.tenant_id AS _tid, f.content_id AS _cid, f.version_id AS _vid) _cur
 WHERE %[3]s AND %[4]s ORDER BY (%[1]s) ASC, f.content_id ASC LIMIT @d_scan_limit)`,
			keyExpr, s.t.facets, where, preferred)
	}
	const (
		noOverride  = `(f.sort_keys = '{}'::jsonb OR NOT (f.sort_keys ? @d_display::text))`
		hasOverride = `f.sort_keys <> '{}'::jsonb AND f.sort_keys ? @d_display::text`
	)
	var branches []string
	switch {
	case o.titleKind != "":
		if slices.Contains(o.origKinds, o.titleKind) {
			branches = []string{
				branch(origKey, noOverride),
				branch(`COALESCE(NULLIF(f.sort_keys ->> @d_display::text, ''::text), f.original_sort_key)`, hasOverride),
			}
		} else {
			branches = []string{
				branch(localKey, noOverride),
				branch(`(f.sort_keys ->> @d_display::text)`, hasOverride),
			}
		}
	case len(o.origKinds) == 0:
		branches = []string{
			branch(localKey, noOverride),
			branch(`(f.sort_keys ->> @d_display::text)`, hasOverride),
		}
	case len(o.localKinds) == 0:
		branches = []string{
			branch(origKey, noOverride),
			branch(`COALESCE(NULLIF(f.sort_keys ->> @d_display::text, ''::text), f.original_sort_key)`, hasOverride),
		}
	default:
		branches = []string{
			branch(localKey, `NOT (f.kind = ANY(@d_sort_title_kinds::text[])) AND `+noOverride),
			branch(origKey, `f.kind = ANY(@d_sort_title_kinds::text[]) AND `+noOverride),
			branch(`CASE WHEN f.kind = ANY(@d_sort_title_kinds::text[]) THEN COALESCE(NULLIF(f.sort_keys ->> @d_display::text, ''::text), f.original_sort_key) ELSE (f.sort_keys ->> @d_display::text) END`, hasOverride),
		}
	}
	return fmt.Sprintf(`SELECT c.content_id, (c.sk)::text FROM (%s) c ORDER BY c.sk ASC, c.content_id ASC LIMIT @d_limit OFFSET @d_offset`,
		strings.Join(branches, " UNION ALL "))
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
