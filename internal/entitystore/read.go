package entitystore

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/contentkit/contenturl"
	entities "github.com/open-rails/contentkit/entities"
	entitlement "github.com/open-rails/contentkit/internal/entitlement"
	"github.com/open-rails/contentkit/internal/gate"
	urlstore "github.com/open-rails/contentkit/internal/urlstore"
)

// ListOptions filters, orders and pages List. Only active entities are listed.
type ListOptions struct {
	Kind string
	// Query matches a name, alias or slug for management selectors.
	Query string
	// IncludeInternal is a trusted management read; As stores require staff.
	IncludeInternal bool
	// Deleted lists deleted entities instead of active ones; with IncludeInternal only.
	Deleted bool
	// IDs lists these entities (at most MaxListIDs) in every state, merged
	// tombstones included; with IncludeInternal only and without Deleted.
	IDs []entities.EntityID
	// Parent keeps the children of one entity (sub-series of a series).
	Parent entities.EntityID
	// Scope keeps the entities scoped by one entity (characters of a series).
	Scope entities.EntityID
	Slug  string
	// Letter keeps entities whose sort name starts with it (a-z), or with
	// anything else ("#").
	Letter string
	// Language resolves names, sort keys and slugs, scopes counts and
	// prefixes paths. Empty: names and paths in DisplayLanguage (or the first
	// configured language), counts over every language.
	Language string
	// DisplayLanguage resolves names, sort keys, slugs and path prefixes
	// without filtering counts or eligibility. Empty defaults to Language.
	DisplayLanguage string
	// ContentKind scopes counts to one content kind; empty sums them. A
	// public listing then keeps only entities with that kind's content
	// (in Language when set), so a directory never leads to an empty page.
	ContentKind string
	// Sort defaults to popular for a public listing of one kind, else name.
	Sort entities.Sort
	// Window is the popular sort's ranking window (rankings.ParseWindow);
	// this week by default.
	Window string
	// SiteLanguage picks the popular sort's site when Language is empty:
	// the request's Accept-Language.
	SiteLanguage string
	// Cursor is the previous page's NextCursor under the same Sort.
	Cursor string
	// Page numbers pages from 1 instead of Cursor; the page then carries Total.
	Page int
	// Limit defaults to 50 and is capped at 200.
	Limit int
	// namesOnly leaves out counts and automatic covers.
	namesOnly bool
	// visible keeps, under a bounded scope, only entities with content
	// inside it: directories and pages never lead to an empty page.
	visible bool
	// hidden are entities the viewer's content filters hide: a public
	// listing leaves them out.
	hidden []string
	// chunk lifts the page cap: a ranked page reads its chunks by ids.
	chunk bool
	// countOnly compiles only the count SQL (skips covers and card projection).
	countOnly bool
}

// maxPageOffset bounds numbered pages; deeper reading pages by cursor.
const maxPageOffset = 10_000

// listCursor resumes a listing after an entity; a newest listing's Time is
// absent after one of unknown creation time.
type listCursor struct {
	Name  string     `json:"s,omitempty"`
	Count int        `json:"n,omitempty"`
	Time  *time.Time `json:"t,omitempty"`
	ID    string     `json:"id"`
}

var letterRE = regexp.MustCompile(`^([a-z]|#)$`)

// cardQuery is a compiled listing.
type cardQuery struct {
	sql        string
	count      string
	args       pgx.NamedArgs
	sort       entities.Sort
	limit      int
	pathLang   string
	usesRollup bool
	withTotal  bool
}

const (
	sortName      = `coalesce(nullif(lower(t.sort_key), ''), nm.normalized, '')`
	outerSortName = `coalesce(nullif(lower(g._t_sort_key), ''), g._nm_normalized, '')`
)

type compiledListOpts struct {
	opts             ListOptions
	ids              []string
	bound            readScope
	sort             entities.Sort
	limit            int
	offset           int
	lang             string
	countLang        string
	pathLang         string
	ck               string
	kind             string
	query            string
	slug             string
	letter           string
	useCountRollup   bool
	useCoverRollup   bool
	innerRollupCount bool
	cursor           *listCursor
}

func (s *Store) nameSortKey(query, sortExpr string) string {
	if query == "" {
		return sortExpr
	}
	return fmt.Sprintf(`(CASE WHEN %[1]s.contentkit_keyword_normalize(g.slug) = %[1]s.contentkit_keyword_normalize(@query)
 OR EXISTS (SELECT 1 FROM %[2]s exact_name WHERE exact_name.tenant_id = g.tenant_id AND exact_name.entity_id = g.id
 AND exact_name.normalized = %[1]s.contentkit_keyword_normalize(@query)) THEN '0' ELSE '1' END || %[3]s)`, s.qs, s.table("content_entity_names"), sortExpr)
}

func (s *Store) usesRollupFor(opts ListOptions, bound readScope) bool {
	if opts.namesOnly {
		return false
	}
	ck := strings.TrimSpace(opts.ContentKind)
	effectiveBound := bound
	if opts.IncludeInternal {
		effectiveBound = readScope{}
	}
	return !effectiveBound.boundsKind(ck) || !effectiveBound.bounded()
}

func (s *Store) validateListOptions(opts ListOptions, ids []string, bound readScope, futureLive bool) (compiledListOpts, error) {
	var p compiledListOpts
	for _, value := range []string{opts.Kind, opts.Query, opts.Slug, opts.Letter, opts.Language, opts.DisplayLanguage, opts.ContentKind, string(opts.Sort), opts.Window, opts.SiteLanguage, opts.Cursor} {
		if !textValue(value) {
			return p, fmt.Errorf("%w: list parameters must be valid UTF-8 without NUL", entities.ErrInvalid)
		}
	}
	p.opts = opts
	p.sort = opts.Sort
	if p.sort == "" {
		p.sort = entities.SortName
	}
	switch p.sort {
	case entities.SortName, entities.SortCount, entities.SortNewest:
	default:
		return p, fmt.Errorf("%w: sort %q", entities.ErrInvalid, opts.Sort)
	}
	p.ck = strings.TrimSpace(opts.ContentKind)
	p.bound = bound
	if opts.IncludeInternal {
		p.bound = readScope{}
	}
	p.useCountRollup = !opts.namesOnly && !futureLive && !p.bound.boundsKind(p.ck)
	p.useCoverRollup = !opts.namesOnly && !futureLive && !p.bound.bounded()
	p.innerRollupCount = p.useCountRollup && p.ck != "" && !opts.IncludeInternal

	p.limit = opts.Limit
	if p.limit <= 0 {
		p.limit = 50
	}
	if !opts.chunk {
		p.limit = min(p.limit, 200)
	}
	switch {
	case opts.Page < 0:
		return p, fmt.Errorf("%w: page", entities.ErrInvalid)
	case opts.Page > 0 && opts.Cursor != "":
		return p, fmt.Errorf("%w: page and cursor are exclusive", entities.ErrInvalid)
	case opts.Page > maxPageOffset/p.limit: // Page*limit could overflow
		return p, fmt.Errorf("%w: page × limit is at most %d", entities.ErrInvalid, maxPageOffset)
	case opts.Page > 0:
		p.offset = (opts.Page - 1) * p.limit
	}
	if l := strings.TrimSpace(opts.Language); l != "" {
		var err error
		if p.countLang, err = normalizeLanguage(l); err != nil {
			return p, err
		}
	}
	p.lang = s.cfg.Languages[0]
	if l := strings.TrimSpace(opts.DisplayLanguage); l != "" {
		var err error
		if p.lang, err = normalizeLanguage(l); err != nil {
			return p, err
		}
		p.pathLang = p.lang
	} else if p.countLang != "" {
		p.lang = p.countLang
		p.pathLang = p.countLang
	}
	if opts.Deleted && !opts.IncludeInternal {
		return p, fmt.Errorf("%w: deleted groups are listed for management only", ErrForbidden)
	}
	p.ids = ids
	if opts.IDs != nil {
		switch {
		case !opts.IncludeInternal:
			return p, fmt.Errorf("%w: groups are resolved by id for management only", ErrForbidden)
		case opts.Deleted:
			return p, fmt.Errorf("%w: ids lists every state; omit state", entities.ErrInvalid)
		case ids != nil, opts.Page > 0, opts.Cursor != "":
			return p, fmt.Errorf("%w: ids lists one page; omit page and cursor", entities.ErrInvalid)
		case len(opts.IDs) > entities.MaxListIDs:
			return p, fmt.Errorf("%w: ids lists at most %d entities", entities.ErrInvalid, entities.MaxListIDs)
		}
		list, err := uniqueIDs(opts.IDs)
		if err != nil {
			return p, err
		}
		p.ids, p.limit = list, max(len(list), 1)
	}
	if k := strings.TrimSpace(opts.Kind); k != "" {
		if _, err := s.entityKind(k); err != nil {
			return p, err
		}
		p.kind = k
	}
	for _, id := range []entities.EntityID{opts.Parent, opts.Scope} {
		if id != "" {
			if err := validateID(id); err != nil {
				return p, err
			}
		}
	}
	p.query = strings.TrimSpace(opts.Query)
	p.slug = strings.TrimSpace(opts.Slug)
	if l := strings.ToLower(strings.TrimSpace(opts.Letter)); l != "" {
		if !letterRE.MatchString(l) {
			return p, fmt.Errorf("%w: letter %q is one of a-z or #", entities.ErrInvalid, opts.Letter)
		}
		p.letter = l
	}
	if opts.Cursor != "" {
		var cur listCursor
		b, err := base64.RawURLEncoding.DecodeString(opts.Cursor)
		if err == nil {
			err = json.Unmarshal(b, &cur)
		}
		if err != nil || cur.ID == "" {
			return p, fmt.Errorf("%w: cursor", entities.ErrInvalid)
		}
		p.cursor = &cur
	}
	return p, nil
}

type builtWhere struct {
	where      []string
	args       pgx.NamedArgs
	innerOrder string
	outerOrder string
	outerKey   string
	innerDisp  bool
}

func (s *Store) buildWhereAndCursor(p compiledListOpts) builtWhere {
	args := pgx.NamedArgs{
		"tenant":         s.tenant,
		"fallback":       s.cfg.Languages,
		"offset":         p.offset,
		"language":       p.lang,
		"count_language": p.countLang,
		"limit":          p.limit + 1,
	}
	statePred := "g.state = 'active'"
	switch {
	case p.opts.IDs != nil:
		statePred = "true"
	case p.opts.Deleted:
		statePred = "g.state = 'deleted'"
	}
	where := []string{"g.tenant_id = @tenant", statePred, s.domainPredicate("g")}
	if !p.opts.IncludeInternal {
		where = append(where, "NOT g.internal")
		if len(p.opts.hidden) > 0 {
			where, args["hidden"] = append(where, "NOT (g.id = ANY(@hidden::text[]))"), p.opts.hidden
		}
	}
	if p.query != "" {
		args["query"] = p.query
		where = append(where, fmt.Sprintf(`(strpos(%[1]s.contentkit_keyword_normalize(g.slug), %[1]s.contentkit_keyword_normalize(@query)) > 0
 OR EXISTS (SELECT 1 FROM %[2]s query_name WHERE query_name.tenant_id = g.tenant_id AND query_name.entity_id = g.id
 AND strpos(query_name.normalized, %[1]s.contentkit_keyword_normalize(@query)) > 0))`, s.qs, s.table("content_entity_names")))
	}
	if p.ids != nil {
		where, args["ids"] = append(where, "g.id = ANY(@ids::text[])"), p.ids
	}
	if p.kind != "" {
		where, args["kind"] = append(where, "g.kind = @kind"), p.kind
	}
	if p.opts.Parent != "" {
		where, args["parent_id"] = append(where, "g.parent_id = @parent_id"), string(p.opts.Parent)
	}
	if p.opts.Scope != "" {
		where, args["scope_id"] = append(where, "g.scope_id = @scope_id"), string(p.opts.Scope)
	}
	if p.slug != "" {
		where, args["slug"] = append(where, "g.slug = @slug"), p.slug
	}
	if p.letter == "#" {
		where = append(where, sortName+" !~ '^[a-z]'")
	} else if p.letter != "" {
		where, args["letter"] = append(where, "left("+sortName+", 1) = @letter"), p.letter
	}
	if p.ck != "" {
		args["content_kind"] = p.ck
	}

	innerDisp := p.sort == entities.SortName || p.letter != ""
	innerKey := s.nameSortKey(p.query, sortName)
	outerKey := innerKey
	if innerDisp {
		outerKey = s.nameSortKey(p.query, outerSortName)
	}
	var innerOrder, outerOrder string
	switch p.sort {
	case entities.SortName:
		innerOrder, outerOrder = innerKey+", g.id", outerKey+", g.id"
	case entities.SortCount:
		if p.innerRollupCount {
			innerOrder = "cc.content_count DESC, cc.entity_id"
		} else {
			innerOrder = "coalesce(cc.content_count, 0) DESC, g.id"
		}
		outerOrder = "g.content_count DESC, g.id"
	case entities.SortNewest:
		innerOrder, outerOrder = "g.created_at DESC NULLS LAST, g.id DESC", "g.created_at DESC NULLS LAST, g.id DESC"
	}

	if cur := p.cursor; cur != nil {
		args["cid"] = cur.ID
		switch p.sort {
		case entities.SortName:
			where, args["cs"] = append(where, "("+innerKey+", g.id) > (@cs, @cid)"), cur.Name
		case entities.SortCount:
			if p.innerRollupCount {
				where, args["cn"] = append(where, "(cc.content_count < @cn OR (cc.content_count = @cn AND cc.entity_id > @cid))"), cur.Count
			} else {
				where, args["cn"] = append(where, "(coalesce(cc.content_count, 0) < @cn OR (coalesce(cc.content_count, 0) = @cn AND g.id > @cid))"), cur.Count
			}
		case entities.SortNewest:
			// Unknown creation times follow every known one.
			where, args["ct"] = append(where, "CASE WHEN @ct::timestamptz IS NULL THEN g.created_at IS NULL AND g.id < @cid ELSE g.created_at IS NULL OR (g.created_at, g.id) < (@ct, @cid) END"), cur.Time
		}
	}
	return builtWhere{where: where, args: args, innerOrder: innerOrder, outerOrder: outerOrder, outerKey: outerKey, innerDisp: innerDisp}
}

func (s *Store) compile(opts ListOptions, ids []string, bound readScope, futureLive bool) (cardQuery, error) {
	p, err := s.validateListOptions(opts, ids, bound, futureLive)
	if err != nil {
		return cardQuery{}, err
	}
	return s.compileValidated(p), nil
}

func (s *Store) compileValidated(p compiledListOpts) cardQuery {
	bw := s.buildWhereAndCursor(p)
	c := cardQuery{
		args:       bw.args,
		sort:       p.sort,
		limit:      p.limit,
		pathLang:   p.pathLang,
		usesRollup: p.useCountRollup || p.useCoverRollup,
	}
	scope, parent := "coalesce(g.scope_id, '')", "coalesce(g.parent_id, '')"
	if !p.opts.IncludeInternal {
		visibleLink := func(column, nonEmpty string) string {
			return fmt.Sprintf("CASE WHEN %s AND EXISTS (SELECT 1 FROM %s link WHERE link.tenant_id=g.tenant_id AND link.id=g.%s AND NOT link.internal) THEN coalesce(g.%s, '') ELSE '' END", nonEmpty, s.table("content_entities"), column, column)
		}
		scope = visibleLink("scope_id", "g.scope_id <> ''")
		parent = visibleLink("parent_id", "g.parent_id IS NOT NULL")
	}
	displayJoins := fmt.Sprintf(`LEFT JOIN LATERAL (SELECT nn.name,nn.language,nn.normalized FROM %s nn
 WHERE nn.tenant_id=g.tenant_id AND nn.entity_id=g.id AND nn.kind='name'
 ORDER BY CASE WHEN nn.language=@language THEN 0 WHEN nn.language='en' THEN 1 ELSE 2+coalesce(array_position(@fallback::text[],nn.language),1000) END,nn.language LIMIT 1) nm ON true
 LEFT JOIN %s t ON t.tenant_id=g.tenant_id AND t.entity_id=g.id AND t.language=@language`, s.table("content_entity_names"), s.table("content_entity_text"))

	selectJoins, innerDisplayCols, outerDisplayJoins := "", "", displayJoins
	nameCol, langCol := "nm.name", "nm.language"
	if bw.innerDisp {
		selectJoins = displayJoins
		innerDisplayCols = ", nm.name AS _nm_name, nm.language AS _nm_language, nm.normalized AS _nm_normalized, t.sort_key AS _t_sort_key"
		outerDisplayJoins = ""
		nameCol, langCol = "g._nm_name", "g._nm_language"
	}
	predicate := "WHERE " + strings.Join(bw.where, " AND ")
	const paging = " LIMIT @limit OFFSET @offset"

	render := func(ctePrefix, from, totalCol, countExpr, countsJoin, coversJoin, autoCover, outerOrder string) string {
		return fmt.Sprintf(`%[1]sSELECT %[2]sg.id, coalesce(g.kind, ''), coalesce(g.slug, ''), %[3]s, %[4]s, coalesce(%[5]s, ''), coalesce(%[6]s, ''),
 coalesce(cd.code, ''), coalesce(cd.slugs->>@language, cd.slug, ''), CASE WHEN g.cover IS NULL OR g.cover ? 'auto' THEN %[7]s ELSE g.cover END, coalesce(g.avatar, ''), %[8]s, g.attributes, g.created_at, %[9]s, coalesce(g.internal, false), coalesce(g.state, ''), coalesce(g.merged_into, '')
FROM %[10]s
%[11]s
%[12]s
LEFT JOIN %[13]s cd ON cd.tenant_id = g.tenant_id AND cd.content_kind = g.kind AND cd.content_id = g.id
%[14]s ORDER BY %[15]s`,
			ctePrefix, totalCol, scope, parent, nameCol, langCol, autoCover, countExpr, bw.outerKey, from, outerDisplayJoins, coversJoin, s.table("content_codes"), countsJoin, outerOrder)
	}

	// Plan 1: namesOnly skips counts, rollups, and auto-cover subqueries completely.
	if p.opts.namesOnly {
		from := "(SELECT g.*" + innerDisplayCols + " FROM " + s.table("content_entities") + " g " + selectJoins + " " + predicate + " ORDER BY " + bw.innerOrder + paging + ") g"
		c.sql = render("", from, "", "0", "", "", "NULL::jsonb", bw.outerOrder)
		if p.opts.Page > 0 {
			countFrom := s.table("content_entities") + " g"
			if p.letter != "" {
				countFrom += " " + displayJoins
			}
			c.count = "SELECT count(*) FROM " + countFrom + " " + predicate
		}
		return c
	}

	listed := LiveListed
	if p.bound.bounded() {
		boundary, bargs := p.bound.sql("f", "entity_domain")
		listed += " AND " + boundary
		maps.Copy(c.args, bargs)
	}
	countKind := ""
	if p.ck != "" {
		countKind = " AND f.kind = @content_kind"
	}
	countExpr, countsJoin, eligible, eligibilityJoin := s.compileCounts(p, listed, countKind, c.args)
	baseFrom := s.table("content_entities") + " g" + eligibilityJoin
	if p.opts.countOnly {
		countFrom := baseFrom
		if p.letter != "" {
			countFrom += " " + displayJoins
		}
		c.count = eligible + "SELECT count(*) FROM " + countFrom + " " + predicate
		return c
	}
	coversJoin := s.compileCovers(p, listed, c.args)
	outerOrder := bw.outerOrder

	// Plan 2: filteredOrRanked carries eligibility/count into the inner page query.
	if eligible != "" && p.opts.Page > 0 {
		// On bounded fallback numbered pages, materialize matched once so we
		// compute both the page slice and exact total without running eligible twice.
		c.withTotal = true
		ctePrefix := strings.TrimRight(eligible, "\n") + fmt.Sprintf(`,
matched AS MATERIALIZED (SELECT g.*, %s AS content_count%s FROM %s %s %s ORDER BY %s),
paged AS (SELECT * FROM matched%s)
`, countExpr, innerDisplayCols, baseFrom, selectJoins, predicate, bw.innerOrder, paging)
		from := "(SELECT count(*)::int AS total FROM matched) _t LEFT JOIN paged g ON true"
		if p.sort == entities.SortCount {
			outerOrder = "coalesce(g.content_count, 0) DESC, g.id"
		}
		c.sql = render(ctePrefix, from, "_t.total, ", "coalesce(g.content_count, 0)", "", coversJoin, "ac.cover", outerOrder)
		return c
	}
	if p.sort == entities.SortCount || eligibilityJoin != "" {
		from := "(SELECT g.*, " + countExpr + " AS content_count" + innerDisplayCols + " FROM " + baseFrom + " " + countsJoin + " " + selectJoins + " " + predicate + " ORDER BY " + bw.innerOrder + paging + ") g"
		c.sql = render(eligible, from, "", "g.content_count", "", coversJoin, "ac.cover", outerOrder)
	} else {
		// Plan 3: simplePaged selects the page first, then joins counts/covers only for its rows.
		from := "(SELECT g.*" + innerDisplayCols + " FROM " + baseFrom + " " + selectJoins + " " + predicate + " ORDER BY " + bw.innerOrder + paging + ") g"
		c.sql = render(eligible, from, "", countExpr, countsJoin, coversJoin, "ac.cover", outerOrder)
	}
	if p.opts.Page > 0 {
		countFrom := baseFrom
		if p.letter != "" {
			countFrom += " " + displayJoins
		}
		c.count = eligible + "SELECT count(*) FROM " + countFrom + " " + predicate
	}
	return c
}

func (s *Store) compileCounts(p compiledListOpts, listed, countKind string, args pgx.NamedArgs) (countExpr, countsJoin, eligible, eligibilityJoin string) {
	countExpr = "coalesce(cc.content_count, 0)"
	if p.useCountRollup {
		args["rollup_kind"] = p.ck
		if p.innerRollupCount {
			return "cc.content_count", "", "", fmt.Sprintf(` JOIN %s cc ON cc.tenant_id = g.tenant_id AND cc.entity_id = g.id AND cc.content_kind = @rollup_kind AND cc.language = @count_language AND cc.content_count > 0`, s.table("content_entity_counts"))
		}
		return countExpr, fmt.Sprintf(`LEFT JOIN %s cc ON cc.tenant_id = g.tenant_id AND cc.entity_id = g.id AND cc.content_kind = @rollup_kind AND cc.language = @count_language AND g.state = 'active'`, s.table("content_entity_counts")), "", ""
	}
	if (countKind != "" || p.opts.visible && p.bound.bounded()) && !p.opts.IncludeInternal {
		members := ""
		if p.ids != nil {
			members = " AND (f.entity_ids && @ids::text[] OR f.owner_entity_id = ANY(@ids::text[]))"
		}
		eligible = fmt.Sprintf(`WITH eligible AS MATERIALIZED (
 SELECT membership.entity_id, count(DISTINCT f.content_id)::int AS content_count
 FROM %s f CROSS JOIN LATERAL unnest(array_append(f.entity_ids,f.owner_entity_id)) membership(entity_id)
 WHERE f.tenant_id=@tenant AND membership.entity_id IS NOT NULL AND %s
 AND (@count_language='' OR @count_language::text=ANY(f.languages))%s%s
 GROUP BY membership.entity_id)
`, s.table("content_facets"), listed, countKind, members)
		return countExpr, "", eligible, " JOIN eligible cc ON cc.entity_id=g.id"
	}
	if p.sort == entities.SortCount && p.ids == nil {
		countsJoin = fmt.Sprintf(`LEFT JOIN (SELECT members.entity_id, count(*)::int AS content_count FROM (
 SELECT membership.entity_id,f.content_id
 FROM %s f CROSS JOIN LATERAL unnest(array_append(f.entity_ids,f.owner_entity_id)) membership(entity_id)
 WHERE f.tenant_id=@tenant AND membership.entity_id IS NOT NULL AND %s
 AND (@count_language='' OR @count_language::text=ANY(f.languages))%s
 GROUP BY membership.entity_id,f.content_id) members
 GROUP BY members.entity_id) cc ON cc.entity_id=g.id AND g.state='active'`, s.table("content_facets"), listed, countKind)
		return countExpr, countsJoin, "", ""
	}
	countsJoin = fmt.Sprintf(`LEFT JOIN LATERAL (SELECT count(DISTINCT f.content_id)::int AS content_count FROM %s f
 WHERE f.tenant_id=g.tenant_id AND (f.entity_ids @> ARRAY[g.id] OR f.owner_entity_id=g.id)
 AND g.state='active' AND %s AND (@count_language='' OR @count_language::text=ANY(f.languages))%s) cc ON true`,
		s.table("content_facets"), listed, countKind)
	return countExpr, countsJoin, "", ""
}

func (s *Store) compileCovers(p compiledListOpts, listed string, args pgx.NamedArgs) string {
	coveredKinds := CoveredKinds(s.cfg)
	args["covered_kinds"] = coveredKinds
	if p.useCoverRollup {
		coverPred := "(cec.public_cover OR (cec.public_cover_at IS NOT NULL AND cec.public_cover_at <= now()))"
		if len(coveredKinds) > 0 {
			coverPred = "(cec.public_cover OR (cec.public_cover_at IS NOT NULL AND cec.public_cover_at <= now()) OR cec.kind = ANY(@covered_kinds::text[]))"
		}
		return fmt.Sprintf(`LEFT JOIN LATERAL (SELECT jsonb_build_object('content_id', cec.content_id, 'auto', true) AS cover
 FROM %s cec
 WHERE cec.tenant_id = g.tenant_id AND cec.entity_id = g.id
 AND g.state = 'active' AND (g.cover IS NULL OR g.cover ? 'auto')
 AND %s
 ORDER BY cec.favorites DESC, cec.published_at DESC NULLS LAST, cec.content_id ASC LIMIT 1) ac ON true`,
			s.table("content_entity_contents"), coverPred)
	}
	return fmt.Sprintf(`LEFT JOIN LATERAL (SELECT jsonb_build_object('content_id',f.content_id,'auto',true) AS cover
 FROM %s f LEFT JOIN %s ic ON ic.tenant_id=f.tenant_id AND ic.content_kind=f.kind
  AND ic.content_id=f.content_id AND ic.content_version_id IS NULL
 WHERE f.tenant_id=g.tenant_id AND (f.entity_ids @> ARRAY[g.id] OR f.owner_entity_id=g.id)
 AND g.state='active' AND (g.cover IS NULL OR g.cover ? 'auto') AND %s
 AND (%s OR f.kind=ANY(@covered_kinds::text[]))
 ORDER BY coalesce(ic.favorites,0) DESC,f.published_at DESC NULLS LAST,f.content_id LIMIT 1) ac ON true`,
		s.table("content_facets"), s.table("content_interaction_counts"), listed, entitlement.PublicSQL("f"))
}

func (s *Store) cards(ctx context.Context, q Querier, c cardQuery) (entities.EntityPage, error) {
	page := entities.EntityPage{Entities: []entities.EntityCard{}}
	rows, err := q.Query(ctx, c.sql, c.args)
	if err != nil {
		return page, err
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var g entities.EntityCard
		var id *string
		var code, slug, avatar, name string
		if c.withTotal {
			var total int
			if err := rows.Scan(&total, &id, &g.Kind, &g.Slug, &g.ScopeID, &g.ParentID, &g.Name, &g.NameLanguage, &code, &slug, &g.Cover, &avatar, &g.Count,
				&g.Attributes, &g.CreatedAt, &name, &g.Internal, &g.State, &g.MergedInto); err != nil {
				return page, err
			}
			page.Total = &total
			if id == nil {
				continue
			}
			g.ID = entities.EntityID(*id)
		} else {
			if err := rows.Scan(&g.ID, &g.Kind, &g.Slug, &g.ScopeID, &g.ParentID, &g.Name, &g.NameLanguage, &code, &slug, &g.Cover, &avatar, &g.Count,
				&g.Attributes, &g.CreatedAt, &name, &g.Internal, &g.State, &g.MergedInto); err != nil {
				return page, err
			}
		}
		if g.Attributes == nil {
			g.Attributes = map[string]any{}
		}
		if avatar != "" {
			g.Avatar = &entities.Avatar{Image: avatar}
		}
		g.Code, g.Path = code, s.path(g.Kind, code, slug, c.pathLang)
		page.Entities, names = append(page.Entities, g), append(names, name)
	}
	if err := rows.Err(); err != nil {
		return page, err
	}
	if len(page.Entities) > c.limit {
		page.Entities = page.Entities[:c.limit]
		last := page.Entities[c.limit-1]
		cur := listCursor{ID: string(last.ID)}
		switch c.sort {
		case entities.SortName:
			cur.Name = names[c.limit-1]
		case entities.SortCount:
			cur.Count = last.Count
		case entities.SortNewest:
			cur.Time = last.CreatedAt
		}
		b, _ := json.Marshal(cur)
		page.NextCursor = base64.RawURLEncoding.EncodeToString(b)
	}
	return page, nil
}

// path is the entity page's canonical path, "" when its kind has no route.
func (s *Store) path(kind, code, slug, language string) string {
	route := s.cfg.EntityKinds[kind].Route
	if route == "" || code == "" {
		return ""
	}
	return urlstore.Path(s.cfg.Languages, language, route, contenturl.Code(code), slug)
}

// compileForRead checks hasFutureLive at most once (only when rollups would be
// used) and compiles the query once with the final rollup decision.
func (s *Store) compileForRead(ctx context.Context, q Querier, p compiledListOpts) (cardQuery, error) {
	if p.useCountRollup || p.useCoverRollup {
		futureLive, err := s.hasFutureLive(ctx, q)
		if err != nil {
			return cardQuery{}, err
		}
		if futureLive {
			p.useCountRollup, p.useCoverRollup, p.innerRollupCount = false, false, false
		}
	}
	return s.compileValidated(p), nil
}

// hasChildKinds reports whether any configured EntityKind declares parent as its Parent.
func (s *Store) hasChildKinds(parent string) bool {
	for _, gk := range s.cfg.EntityKinds {
		if gk.Parent == parent {
			return true
		}
	}
	return false
}

// List pages active entities with their display name, code, path, cover,
// avatar, count and, for an entitlement-backed kind, the store viewer's membership
// (As).
func (s *Store) List(ctx context.Context, opts ListOptions) (entities.EntityPage, error) {
	if err := s.requireInternalRead(ctx, opts.IncludeInternal); err != nil {
		return entities.EntityPage{}, err
	}
	if opts.Sort == "" && s.rankings != nil && !s.channels && strings.TrimSpace(opts.Kind) != "" && !opts.IncludeInternal && strings.TrimSpace(opts.Query) == "" && opts.IDs == nil {
		opts.Sort = entities.SortPopular
	}
	var scope readScope
	if !opts.IncludeInternal {
		var err error
		if scope, err = s.publicScope(ctx); err != nil {
			return entities.EntityPage{Entities: []entities.EntityCard{}}, err
		}
		opts.visible = !s.channels
		if s.hidden != nil && gate.InRequest(ctx) {
			if opts.hidden, err = s.hidden(ctx); err != nil {
				return entities.EntityPage{Entities: []entities.EntityCard{}}, err
			}
		}
	}
	if opts.Sort == entities.SortPopular {
		if !textValue(opts.Language) || !textValue(opts.DisplayLanguage) || !textValue(opts.SiteLanguage) {
			return entities.EntityPage{}, fmt.Errorf("%w: language must be valid UTF-8 without NUL", entities.ErrInvalid)
		}
		return s.popular(ctx, opts, scope)
	}
	validated, err := s.validateListOptions(opts, nil, scope, false)
	if err != nil {
		return entities.EntityPage{Entities: []entities.EntityCard{}}, err
	}
	var page entities.EntityPage
	err = s.read(ctx, func(q Querier) error {
		qCompiled, err := s.compileForRead(ctx, q, validated)
		if err != nil {
			return err
		}
		if page, err = s.cards(ctx, q, qCompiled); err != nil || qCompiled.count == "" || qCompiled.withTotal {
			return err
		}
		var total int
		if err := q.QueryRow(ctx, qCompiled.count, qCompiled.args).Scan(&total); err != nil {
			return err
		}
		page.Total = &total
		return nil
	})
	if err != nil {
		return page, err
	}
	shows := make([]shown, len(page.Entities))
	for i := range page.Entities {
		shows[i] = cardShown(&page.Entities[i])
	}
	return page, s.fill(ctx, shows, cmp.Or(strings.TrimSpace(opts.DisplayLanguage), strings.TrimSpace(opts.Language)))
}

// CardOptions resolve Cards.
type CardOptions struct {
	// IncludeInternal is a trusted management read; As stores require staff.
	IncludeInternal bool
	// Language resolves names and paths as ListOptions.Language does.
	Language string
	// Covers fills covers' and avatars' renditions in one call; chips leave
	// them out.
	Covers bool
	// NamesOnly reads names and paths without counts or automatic covers,
	// which are derived from every content of each entity.
	NamesOnly bool
	// Visible keeps only entities with content inside the request's
	// boundary, as List does. Counts and automatic covers always stay inside it.
	Visible bool
}

// Cards returns the active entities among ids as cards, resolved as List
// resolves them, in no particular order.
func (s *Store) Cards(ctx context.Context, ids []entities.EntityID, o CardOptions) ([]entities.EntityCard, error) {
	if err := s.requireInternalRead(ctx, o.IncludeInternal); err != nil {
		return nil, err
	}
	want, err := uniqueIDs(ids)
	if err != nil || len(want) == 0 {
		return []entities.EntityCard{}, err
	}
	var scope readScope
	if !o.IncludeInternal && !o.NamesOnly {
		if scope, err = s.publicScope(ctx); err != nil {
			return nil, err
		}
	}
	cardOpts := ListOptions{Language: o.Language, IncludeInternal: o.IncludeInternal, namesOnly: o.NamesOnly, visible: o.Visible}
	validated, err := s.validateListOptions(cardOpts, want, scope, false)
	if err != nil {
		return nil, err
	}
	var page entities.EntityPage
	if err := s.read(ctx, func(q Querier) error {
		qCompiled, err := s.compileForRead(ctx, q, validated)
		if err != nil {
			return err
		}
		qCompiled.limit, qCompiled.args["limit"] = len(want), len(want)+1
		page, err = s.cards(ctx, q, qCompiled)
		return err
	}); err != nil {
		return nil, err
	}
	if o.Covers {
		shows := make([]shown, len(page.Entities))
		for i := range page.Entities {
			g := &page.Entities[i]
			shows[i] = shown{kind: g.Kind, id: g.ID, cover: g.Cover, avatar: &g.Avatar}
		}
		if err := s.fill(ctx, shows, o.Language); err != nil {
			return nil, err
		}
	}
	return page.Entities, nil
}

const maxMergeHops = 8

// Detail returns an active entity with its names, text, parent, scope,
// children, counts and membership standing, resolved for language as List does. A merged
// entity answers with its survivor; a deleted one is ErrNotFound.
func (s *Store) Detail(ctx context.Context, id entities.EntityID, language string) (entities.EntityDetail, error) {
	return s.detail(ctx, id, language, "", false)
}

// DetailDisplay returns an active entity resolving names, text and paths in
// displayLanguage (defaulting to language) while scoping child/link eligibility
// and counts by language only when language is non-empty.
func (s *Store) DetailDisplay(ctx context.Context, id entities.EntityID, language, displayLanguage string) (entities.EntityDetail, error) {
	return s.detail(ctx, id, language, displayLanguage, false)
}

// ManagementDetail includes internal classifications and requires staff on an
// As-bound store. Public Detail remains public even for an administrator.
func (s *Store) ManagementDetail(ctx context.Context, id entities.EntityID, language string) (entities.EntityDetail, error) {
	if err := s.requireInternalRead(ctx, true); err != nil {
		return entities.EntityDetail{}, err
	}
	return s.detail(ctx, id, language, "", true)
}

// ManagementDetailDisplay is ManagementDetail with separate displayLanguage.
func (s *Store) ManagementDetailDisplay(ctx context.Context, id entities.EntityID, language, displayLanguage string) (entities.EntityDetail, error) {
	if err := s.requireInternalRead(ctx, true); err != nil {
		return entities.EntityDetail{}, err
	}
	return s.detail(ctx, id, language, displayLanguage, true)
}

func (s *Store) requireInternalRead(ctx context.Context, include bool) error {
	if !include {
		return nil
	}
	staff, err := s.staff(ctx)
	if err != nil {
		return err
	}
	if !staff {
		return ErrForbidden
	}
	return nil
}

func (s *Store) detail(ctx context.Context, id entities.EntityID, language, displayLanguage string, includeInternal bool) (entities.EntityDetail, error) {
	var d entities.EntityDetail
	if err := validateID(id); err != nil {
		return d, err
	}
	var scope readScope
	if !includeInternal {
		var err error
		if scope, err = s.publicScope(ctx); err != nil {
			return d, err
		}
	}
	visible := !includeInternal && !s.channels
	err := s.read(ctx, func(q Querier) error {
		for hop := 0; ; hop++ {
			found, err := s.byIDs(ctx, q, []string{string(id)})
			if err != nil {
				return err
			}
			g, ok := found[id]
			if !ok || (g.State == entities.StateDeleted && !includeInternal) || (!includeInternal && g.Internal) || hop == maxMergeHops {
				return ErrNotFound
			}
			if g.State == entities.StateMerged {
				id = g.MergedInto
				continue
			}
			d.Entity = g
			break
		}
		futureLive := false
		if includeInternal || !scope.bounded() {
			var err error
			if futureLive, err = s.hasFutureLive(ctx, q); err != nil {
				return err
			}
		}
		// Batch self + ParentID + ScopeID in one cards query when self is active.
		batchIDs := []string{string(id)}
		if d.State == entities.StateActive {
			for _, l := range []entities.EntityID{d.ParentID, d.ScopeID} {
				if l != "" && string(l) != string(id) && (len(batchIDs) < 2 || batchIDs[1] != string(l)) {
					batchIDs = append(batchIDs, string(l))
				}
			}
		}
		c, err := s.compile(ListOptions{Language: language, DisplayLanguage: displayLanguage, IncludeInternal: includeInternal, Deleted: d.State == entities.StateDeleted, visible: visible}, batchIDs, scope, futureLive)
		if err != nil {
			return err
		}
		fetched, err := s.cards(ctx, q, c)
		if err != nil {
			return err
		}
		byID := make(map[entities.EntityID]entities.EntityCard, len(fetched.Entities))
		for _, g := range fetched.Entities {
			byID[g.ID] = g
		}
		card, ok := byID[id]
		if !ok {
			return ErrNotFound
		}
		d.ParentID, d.ScopeID, d.Cover = card.ParentID, card.ScopeID, card.Cover
		d.Name, d.NameLanguage, d.Code, d.Path = card.Name, card.NameLanguage, card.Code, card.Path
		names, err := s.names(ctx, q, []string{string(id)})
		if err != nil {
			return err
		}
		if d.Names = names[id]; d.Names == nil {
			d.Names = []entities.Name{}
		}
		if d.Text, err = s.text(ctx, q, string(id)); err != nil {
			return err
		}
		if d.State == entities.StateActive {
			if d.ParentID != "" {
				if p, ok := byID[d.ParentID]; ok {
					d.Parent = &p
				}
			}
			if d.ScopeID != "" {
				if sc, ok := byID[d.ScopeID]; ok {
					d.Scope = &sc
				}
			}
		} else {
			var links []string
			for _, l := range []entities.EntityID{d.ParentID, d.ScopeID} {
				if l != "" {
					links = append(links, string(l))
				}
			}
			if len(links) > 0 {
				if c, err = s.compile(ListOptions{Language: language, DisplayLanguage: displayLanguage, IncludeInternal: includeInternal, visible: visible}, links, scope, futureLive); err != nil {
					return err
				}
				linked, err := s.cards(ctx, q, c)
				if err != nil {
					return err
				}
				for i := range linked.Entities {
					switch g := &linked.Entities[i]; g.ID {
					case d.ParentID:
						d.Parent = g
					case d.ScopeID:
						d.Scope = g
					}
				}
			}
		}
		d.Children = []entities.EntityCard{}
		if s.hasChildKinds(d.Kind) {
			if c, err = s.compile(ListOptions{Parent: id, Language: language, DisplayLanguage: displayLanguage, Limit: 200, IncludeInternal: includeInternal, visible: visible}, nil, scope, futureLive); err != nil {
				return err
			}
			children, err := s.cards(ctx, q, c)
			if err != nil {
				return err
			}
			d.Children = children.Entities
		}
		counts, err := s.counts(ctx, q, []string{string(id)}, scope, futureLive)
		if d.Counts = counts[id]; d.Counts == nil {
			d.Counts = []entities.Count{}
		}
		return err
	})
	if err != nil {
		return d, err
	}
	self := shown{kind: d.Kind, id: d.ID, cover: d.Cover, avatar: &d.Avatar}
	if !d.Internal {
		self.access = &d.Access
	}
	shows := []shown{self}
	for _, g := range append([]*entities.EntityCard{d.Parent, d.Scope}, pointers(d.Children)...) {
		if g != nil {
			shows = append(shows, cardShown(g))
		}
	}
	if err := s.fill(ctx, shows, cmp.Or(strings.TrimSpace(displayLanguage), strings.TrimSpace(language))); err != nil {
		return d, err
	}
	return d, nil
}

func pointers(cards []entities.EntityCard) []*entities.EntityCard {
	out := make([]*entities.EntityCard, len(cards))
	for i := range cards {
		out[i] = &cards[i]
	}
	return out
}

func (s *Store) text(ctx context.Context, q Querier, id string) ([]entities.Text, error) {
	rows, err := q.Query(ctx, fmt.Sprintf(`SELECT language, description, sort_key FROM %s WHERE tenant_id = $1 AND entity_id = $2 ORDER BY language`,
		s.table("content_entity_text")), s.tenant, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []entities.Text{}
	for rows.Next() {
		var t entities.Text
		if err := rows.Scan(&t.Language, &t.Description, &t.SortKey); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}
