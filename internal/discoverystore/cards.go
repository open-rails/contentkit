package discoverystore

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/contentkit/access"
	"github.com/open-rails/contentkit/catalog"
	"github.com/open-rails/contentkit/contentref"
	"github.com/open-rails/contentkit/contenturl"
	discovery "github.com/open-rails/contentkit/discovery"
	"github.com/open-rails/contentkit/entities"
	"github.com/open-rails/contentkit/internal/edition"
	entitlement "github.com/open-rails/contentkit/internal/entitlement"
	entitystore "github.com/open-rails/contentkit/internal/entitystore"
	"github.com/open-rails/contentkit/internal/readingstore"
	"github.com/open-rails/contentkit/internal/subject"
	urlstore "github.com/open-rails/contentkit/internal/urlstore"
	"github.com/open-rails/contentkit/kinds"
	"github.com/open-rails/contentkit/media"
	"github.com/open-rails/contentkit/media/versions"
)

// cardOptions shape hydration.
type cardOptions struct {
	// chips are the entity kinds cards name; nil is every kind with a page.
	chips []string
	// lean leaves out entities and the reader's state (typeahead).
	lean bool
}

type cardRow struct {
	discovery.Card
	contentRule access.Rule
	override    *access.Rule
	entityIDs   []string
	owner       string
	creator     bool
	slug        string
	description string
	bodyExcerpt string
	counts      struct {
		likes, dislikes, favorites int
	}
}

// shows reports whether the reader sees property p of the card: all of what
// they open, of the rest what its kind's locked view shows.
func (s *Service) shows(c *cardRow, p string) bool {
	return c.Access.Allowed || s.o.Kinds.Kinds[c.Kind].LockedView().Shows(p)
}

// lock withholds from the cards the reader does not open what their kinds'
// locked views hide; counts show only where shown.
func (s *Service) lock(rows []cardRow) {
	for i := range rows {
		c := &rows[i]
		n := c.counts
		if s.shows(c, kinds.ShowReactions) {
			c.Counts.Likes, c.Counts.Dislikes = &n.likes, &n.dislikes
		}
		if s.shows(c, kinds.ShowFavorites) {
			c.Counts.Favorites = &n.favorites
		}
		if !s.shows(c, kinds.ShowAttributes) {
			c.Attributes = map[string]any{}
		}
		if !s.shows(c, kinds.ShowLength) {
			c.Version.Pages, c.Version.DurationMS = nil, nil
		}
		if !s.shows(c, kinds.ShowEntities) {
			c.entityIDs = nil
		}
		if s.o.Kinds.Kinds[c.Kind].Presentation == "post" {
			text := c.description
			if !s.shows(c, kinds.ShowDescription) {
				text = ""
			}
			if text == "" && c.Access.Allowed {
				text = c.bodyExcerpt
			}
			c.Excerpt = excerpt(text, excerptChars)
		}
	}
}

// excerptChars bounds a card excerpt; clients trim further.
const excerptChars = 300

// excerpt cuts text to at most n characters at a word boundary, with an ellipsis.
func excerpt(text string, n int) string {
	text = strings.Join(strings.Fields(text), " ")
	r := []rune(text)
	if len(r) <= n {
		return text
	}
	cut := string(r[:n])
	if i := strings.LastIndexByte(cut, ' '); i > len(cut)*3/5 {
		cut = cut[:i]
	}
	return strings.TrimRight(cut, " .,;:!?-") + "…"
}

// cardRows hydrates and settles picks in order, applying locked-property
// redaction before a caller can use entity memberships. In hide mode a card
// the reader does not open is dropped. It does not fetch covers or names.
func (s *Service) cardRows(ctx context.Context, q *sel, picks []pick) ([]cardRow, error) {
	out := []cardRow{}
	if len(picks) == 0 {
		return out, nil
	}
	vids := make([]string, len(picks))
	for i, p := range picks {
		vids[i] = p.version
	}
	// The page opens the version its language does by default among those
	// the reader may see; another one needs ?v=.
	listed, largs := q.viewer.Shown("g")
	titleKinds := []string{}
	for kind, spec := range s.o.Kinds.Kinds {
		if spec.TitlePolicy == kinds.TitleOriginalAndVersion {
			titleKinds = append(titleKinds, kind)
		}
	}
	args := pgx.NamedArgs{"d_title_kinds": titleKinds, "d_vids": vids, "d_tenant": s.o.Tenant, "d_display": q.display, "d_langs": s.languages(), "d_user": person(q.reader.Actor)}
	for k, v := range largs {
		args[k] = v
	}
	rows, err := s.readPool().Query(ctx, fmt.Sprintf(`SELECT c.id, c.kind, c.access, CASE WHEN v.released THEN v.released_access ELSE v.access END, f.languages, f.traits, f.entity_ids, coalesce(counts.likes, 0), coalesce(counts.dislikes, 0), coalesce(counts.favorites, 0),
 f.published_at, f.attributes, v.id, v.code, v.label, v.pages, v.duration_ms, v.has_audio,
 coalesce(cd.code, ''), coalesce(cd.slugs->>@d_display, cd.slug, ''), coalesce(nullif(vt.title, ''), CASE WHEN c.kind=ANY(@d_title_kinds::text[]) THEN nullif(v.original_title,'') END, ''),
 coalesce(vt.language,v.languages[1],''),
 coalesce(vt.description,''),coalesce(vt.body_excerpt,''),
 coalesce(f.owner_entity_id, ''), @d_user <> '' AND EXISTS (SELECT 1 FROM %[7]s cc WHERE cc.tenant_id = c.tenant_id AND cc.content_id = c.id AND cc.user_id = @d_user),
 coalesce((SELECT g.version_id FROM %[1]s g WHERE g.tenant_id = f.tenant_id AND g.content_id = f.content_id AND %[8]s
  ORDER BY %[9]s LIMIT 1) = f.version_id, true)
FROM unnest(@d_vids::text[]) WITH ORDINALITY AS p(vid, ord)
JOIN %[1]s f ON f.tenant_id = @d_tenant AND f.version_id = p.vid
JOIN %[2]s c ON c.tenant_id = f.tenant_id AND c.id = f.content_id
JOIN %[3]s v ON v.tenant_id = f.tenant_id AND v.id = f.version_id
LEFT JOIN %[10]s counts ON counts.tenant_id = f.tenant_id AND counts.content_kind = f.kind AND counts.content_id = f.content_id AND counts.content_version_id IS NULL
LEFT JOIN %[4]s cd ON cd.tenant_id = c.tenant_id AND cd.content_kind = c.kind AND cd.content_id = c.id
LEFT JOIN LATERAL (SELECT x.title,left(x.description,600) description,x.language,x.body_excerpt FROM %[5]s x
 WHERE x.tenant_id=v.tenant_id AND x.version_id=v.id
 ORDER BY x.language=@d_display DESC,array_position(v.languages,x.language),x.language LIMIT 1) vt ON true
ORDER BY p.ord`, s.t.facets, s.t.items, s.t.versions, s.t.codes, s.t.versionText, s.t.versionText, s.t.creators, listed, edition.Order("g", "@d_display::text"), s.t.counts),
		args)
	if err != nil {
		return nil, err
	}
	got, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (cardRow, error) {
		var c cardRow
		var code string
		var isDefault bool
		err := r.Scan(&c.ID, &c.Kind, &c.contentRule, &c.override, &c.Version.Languages, &c.Version.Traits, &c.entityIDs, &c.counts.likes,
			&c.counts.dislikes, &c.counts.favorites, &c.PublishedAt, &c.Attributes, &c.Version.ID, &c.Version.Code, &c.Version.Label, &c.Version.Pages, &c.Version.DurationMS,
			&c.Version.HasAudio, &code, &c.slug, &c.Title, &c.Language, &c.description, &c.bodyExcerpt, &c.owner, &c.creator, &isDefault)
		if err != nil {
			return c, err
		}
		c.Code = code
		if route := s.o.Kinds.Kinds[c.Kind].Route; route != "" && code != "" {
			c.Path = urlstore.Path(s.o.Kinds.Languages, q.display, route, contenturl.Code(code), c.slug)
			if !isDefault {
				c.Path = urlstore.Versioned(c.Path, contenturl.VersionCode(c.Version.Code))
			}
		}
		if c.Attributes == nil {
			c.Attributes = map[string]any{}
		}
		c.Cover, c.Entities = []media.PublicRendition{}, map[string][]discovery.Chip{}
		return c, nil
	})
	if err != nil {
		return nil, err
	}
	if err := s.settle(ctx, q, got); err != nil {
		return nil, err
	}
	// Hide mode needs the exact verdict after an
	// incomplete entitlement keyspace admitted them as SQL candidates.
	got = slices.DeleteFunc(got, func(c cardRow) bool {
		return !c.Access.Allowed && q.reader.Mode == access.Hide
	})
	s.lock(got)
	return got, nil
}

// cards fills the settled rows' public media, names and viewer state.
func (s *Service) cards(ctx context.Context, q *sel, picks []pick, o cardOptions) ([]discovery.Card, error) {
	got, err := s.cardRows(ctx, q, picks)
	if err != nil {
		return nil, err
	}
	if err := s.cardMedia(ctx, got); err != nil {
		return nil, err
	}
	if !o.lean {
		if err := s.chips(ctx, q, got, o.chips); err != nil {
			return nil, err
		}
		if err := s.fallbackCovers(ctx, q, got); err != nil {
			return nil, err
		}
		if err := s.owners(ctx, q, got); err != nil {
			return nil, err
		}
		if err := s.viewerState(ctx, q.reader, got); err != nil {
			return nil, err
		}
		if err := s.cardStatus(ctx, got, q.viewer.Staff()); err != nil {
			return nil, err
		}
	}
	out := make([]discovery.Card, 0, len(got))
	for _, c := range got {
		out = append(out, c.Card)
	}
	return out, nil
}

// settle asks the Gate for every card's version in one call. Editors open
// what they edit (staff, its creators, its owner entity's editors):
// owner-entity editorship is asked only of cards the rule leaves locked, once
// per owner entity.
func (s *Service) settle(ctx context.Context, q *sel, rows []cardRow) error {
	items := make([]access.Item, len(rows))
	for i, c := range rows {
		items[i] = access.Item{Version: c.Version.ID, Rule: entitlement.Effective(c.contentRule, c.override).Previewed(s.o.Kinds.Kinds[c.Kind])}
	}
	ds, err := s.o.Gate.Decide(ctx, q.reader.Actor, items)
	if err != nil && (ds == nil || !errors.Is(err, entitlement.ErrUnavailable)) {
		return err
	}
	internal, err := s.internalAccessEntities(ctx, items, ds)
	if err != nil {
		return err
	}
	now := s.o.Now()
	for i, d := range ds {
		a := discovery.CardAccess{Allowed: d.Allowed, Unknown: d.Unknown, Preview: d.Preview, Releases: d.Releases, Level: access.Public}
		a.Releases = slices.DeleteFunc(slices.Clone(a.Releases), func(r access.Release) bool { return internal[r.ChannelID] })
		if r := items[i].Rule; !r.Free(now) {
			a.Level, a.Tiers = r.Level, r.AudienceTiers(now)
		}
		for _, k := range d.Sell {
			if k.Kind() != access.KeyChannel || !internal[k.Channel()] {
				a.Sell = append(a.Sell, k.String())
			}
		}
		if d.Requires != nil {
			if d.Requires.Kind() == access.KeyChannel && internal[d.Requires.Channel()] {
				a.Sell = nil
			} else {
				a.Requires = d.Requires.String()
			}
		}
		if internal[items[i].Rule.ChannelID] && (a.Level == access.ChannelLevel || a.Level == access.ChannelPPV) {
			a.Level = access.PPV
		}
		rows[i].Access = a
	}
	var locked []string
	for _, c := range rows {
		if !c.Access.Allowed && !c.creator && c.owner != "" {
			locked = append(locked, c.owner)
		}
	}
	editors := q.viewer.Editors(ctx, locked)
	for i := range rows {
		c := &rows[i]
		if !c.Access.Allowed && (q.viewer.Staff() || c.creator || editors[c.owner]) {
			c.Access = discovery.CardAccess{Allowed: true, Level: c.Access.Level, Tiers: c.Access.Tiers}
		}
	}
	return nil
}

// cardMedia fills the cards' covers, and the ladders of the videos their
// readers open.
func (s *Service) cardMedia(ctx context.Context, rows []cardRow) error {
	if s.o.Media == nil || len(rows) == 0 {
		return nil
	}
	var asked []versions.CoverOf
	var at []int
	for i := range rows {
		if c := &rows[i]; c.Access.Allowed && c.Version.DurationMS != nil {
			c.Version.HLS = s.o.Media.Ladder(c.Kind)
		}
		if s.shows(&rows[i], kinds.ShowCover) {
			asked, at = append(asked, versions.CoverOf{Kind: rows[i].Kind, ID: rows[i].ID, Version: rows[i].Version.ID}), append(at, i)
		}
	}
	if len(asked) == 0 {
		return nil
	}
	got, err := s.o.Media.Covers(ctx, asked)
	if err != nil {
		return err
	}
	for j, i := range at {
		if got[j] != nil {
			rows[i].Cover = got[j]
		}
	}
	return nil
}

// fallbackCovers gives each video card without a cover its series' cover:
// the first by name of its entities of its kind's path entity, else the
// parent of one of a kind under that kind (a season's series). Two entity
// reads per page, only when such a card is on it.
func (s *Service) fallbackCovers(ctx context.Context, q *sel, rows []cardRow) error {
	if s.o.Media == nil {
		return nil
	}
	var ids []entities.EntityID
	seen := map[string]bool{}
	for i := range rows {
		if !s.wantsFallback(&rows[i]) {
			continue
		}
		for _, g := range rows[i].entityIDs {
			if !seen[g] {
				seen[g] = true
				ids = append(ids, entities.EntityID(g))
			}
		}
	}
	if len(ids) == 0 {
		return nil
	}
	named, err := s.o.Entities.Cards(ctx, ids, entitystore.CardOptions{Language: q.display, NamesOnly: true})
	if err != nil {
		return err
	}
	byID := make(map[string]entities.EntityCard, len(named))
	for _, g := range named {
		byID[string(g.ID)] = g
	}
	series := make([]string, len(rows))
	var want []entities.EntityID
	for i := range rows {
		if !s.wantsFallback(&rows[i]) {
			continue
		}
		top := s.o.Kinds.Kinds[rows[i].Kind].PathEntity
		var direct, under []entities.EntityCard
		for _, id := range rows[i].entityIDs {
			switch g, ok := byID[id]; {
			case !ok:
			case g.Kind == top:
				direct = append(direct, g)
			case g.ParentID != "" && s.o.Kinds.EntityKinds[g.Kind].Parent == top:
				under = append(under, g)
			}
		}
		byName := func(a, b entities.EntityCard) int {
			return strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
		}
		slices.SortFunc(direct, byName)
		slices.SortFunc(under, byName)
		switch {
		case len(direct) > 0:
			series[i] = string(direct[0].ID)
		case len(under) > 0:
			series[i] = string(under[0].ParentID)
		default:
			continue
		}
		want = append(want, entities.EntityID(series[i]))
	}
	if len(want) == 0 {
		return nil
	}
	covered, err := s.o.Entities.Cards(ctx, want, entitystore.CardOptions{Language: q.display, Covers: true})
	if err != nil {
		return err
	}
	covers := map[string][]media.PublicRendition{}
	for _, g := range covered {
		if g.Cover == nil || len(g.Cover.Renditions) == 0 {
			continue
		}
		out := make([]media.PublicRendition, len(g.Cover.Renditions))
		for j, r := range g.Cover.Renditions {
			out[j] = media.PublicRendition{URL: r.URL, W: r.W, H: r.H}
		}
		covers[string(g.ID)] = out
	}
	for i, id := range series {
		if id != "" {
			rows[i].FallbackCover = covers[id]
		}
	}
	return nil
}

// wantsFallback is a video card the reader sees the cover of, without one.
func (s *Service) wantsFallback(c *cardRow) bool {
	k := s.o.Kinds.Kinds[c.Kind]
	return len(c.Cover) == 0 && k.Presentation == "player" && k.PathEntity != "" && s.shows(c, kinds.ShowCover)
}

// chips names the cards' entities of the kinds asked, by name.
func (s *Service) chips(ctx context.Context, q *sel, rows []cardRow, kinds []string) error {
	var ids []entities.EntityID
	seen := map[string]bool{}
	for _, c := range rows {
		for _, g := range c.entityIDs {
			if !seen[g] {
				seen[g] = true
				ids = append(ids, entities.EntityID(g))
			}
		}
	}
	if len(ids) == 0 {
		return nil
	}
	cards, err := s.o.Entities.Cards(ctx, ids, entitystore.CardOptions{Language: q.display, NamesOnly: true})
	if err != nil {
		return err
	}
	byID := make(map[string]entities.EntityCard, len(cards))
	for _, g := range cards {
		shown := slices.Contains(kinds, g.Kind)
		if kinds == nil {
			shown = s.o.Kinds.EntityKinds[g.Kind].Route != ""
		}
		if shown {
			byID[string(g.ID)] = g
		}
	}
	positions, err := s.positions(ctx, rows, byID)
	if err != nil {
		return err
	}
	for i := range rows {
		for _, id := range rows[i].entityIDs {
			if g, ok := byID[id]; ok {
				chip := discovery.Chip{ID: id, Slug: g.Slug, Name: g.Name, Path: g.Path}
				if p, ok := positions[[2]string{rows[i].ID, id}]; ok {
					chip.Position = &p
				}
				rows[i].Entities[g.Kind] = append(rows[i].Entities[g.Kind], chip)
			}
		}
		for _, cs := range rows[i].Entities {
			slices.SortFunc(cs, func(a, b discovery.Chip) int {
				return strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
			})
		}
	}
	return nil
}

// positions reads each card's place in the ordered entities it shows, keyed by
// content and entity: the membership of its content or of its shown version
// that is active now, as the card's own entities count it.
func (s *Service) positions(ctx context.Context, rows []cardRow, shown map[string]entities.EntityCard) (map[[2]string]int, error) {
	var ordered []string
	for id, g := range shown {
		if s.o.Kinds.EntityKinds[g.Kind].Ordered {
			ordered = append(ordered, id)
		}
	}
	out := map[[2]string]int{}
	if len(ordered) == 0 {
		return out, nil
	}
	contents, versions := make([]string, len(rows)), make([]string, len(rows))
	for i, c := range rows {
		contents[i], versions[i] = c.ID, c.Version.ID
	}
	r, err := s.readPool().Query(ctx, `SELECT m.content_id, m.entity_id, min(m.position)
 FROM unnest($3::text[], $4::text[]) AS v(content_id, version_id)
 JOIN `+s.t.memberships+` m ON m.tenant_id = $1 AND m.content_id = v.content_id AND (m.version_id IS NULL OR m.version_id = v.version_id)
 WHERE m.entity_id = ANY($2) AND m.state = 'active' AND m.position IS NOT NULL
 GROUP BY m.content_id, m.entity_id`, s.o.Tenant, ordered, contents, versions)
	if err != nil {
		return nil, err
	}
	var content, entity string
	var position int
	_, err = pgx.ForEachRow(r, []any{&content, &entity, &position}, func() error {
		out[[2]string{content, entity}] = position
		return nil
	})
	return out, err
}

// owners fills the cards' owner entities, avatars and covers resolved, in one
// call.
func (s *Service) owners(ctx context.Context, q *sel, rows []cardRow) error {
	if s.o.Channels == nil {
		return nil
	}
	var ids []string
	for _, c := range rows {
		if c.owner != "" && !slices.Contains(ids, c.owner) {
			ids = append(ids, c.owner)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	cards, err := s.o.Channels.Cards(ctx, ids, q.display)
	if err != nil {
		return err
	}
	for i := range rows {
		for j := range cards {
			if cards[j].ID == rows[i].owner {
				rows[i].Channel = &cards[j]
			}
		}
	}
	return nil
}

// person is a signed-in person's id, else "".
func person(a access.Actor) string {
	if a.Member() {
		return a.AccountID()
	}
	return ""
}

// favorited marks the refs account favorited. Favorites are keyed by uuids:
// an account or ref with another id has none.
func (s *Service) favorited(ctx context.Context, account string, refs []contentref.ContentRef, out []catalog.ViewerState) error {
	if !isUUID(account) {
		return nil
	}
	var kinds, ids, versions []string
	var at []int
	for i, r := range refs {
		if isUUID(r.ContentID) && (r.Version() == "" || isUUID(r.Version())) {
			kinds, ids, versions, at = append(kinds, r.ContentKind), append(ids, r.ContentID), append(versions, r.Version()), append(at, i)
		}
	}
	if len(at) == 0 {
		return nil
	}
	rows, err := s.readPool().Query(ctx, `SELECT r.n FROM unnest($3::text[], $4::text[], $5::text[]) WITH ORDINALITY AS r(kind, id, version, n)
 WHERE EXISTS (SELECT 1 FROM `+s.t.favorites+` f WHERE f.app_id = $1::uuid AND f.user_id = $2::uuid AND f.content_kind = r.kind AND f.content_id = r.id::uuid
  AND f.content_version_id IS NOT DISTINCT FROM nullif(r.version, '')::uuid AND f.value = 1)`, s.o.Tenant, account, kinds, ids, versions)
	if err != nil {
		return err
	}
	favorited, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return err
	}
	for _, n := range favorited {
		out[at[n-1]].Favorited = true
	}
	return nil
}

// isUUID reports whether s is a UUID in its 36-character form, as Postgres
// reads one.
func isUUID(s string) bool {
	_, err := uuid.Parse(s)
	return err == nil && len(s) == 36
}

// viewerState fills the reader's standing with the cards' items in one batch
// per page: a signed-in reader's favorites, reactions and reading state, a
// signed-out one's reading state by its anonymous id.
func (s *Service) viewerState(ctx context.Context, reader discovery.Reader, rows []cardRow) error {
	who, known := s.reader(reader)
	if !known || len(rows) == 0 {
		return nil
	}
	refs := make([]contentref.ContentRef, len(rows))
	versions := make([]contentref.ContentRef, len(rows))
	for i, c := range rows {
		refs[i] = contentref.New(s.o.Tenant, c.Kind, c.ID)
		versions[i] = contentref.NewVersion(s.o.Tenant, c.Kind, c.ID, c.Version.ID)
	}
	got := make([]catalog.ViewerState, len(refs))
	if reader.Actor.Member() {
		if err := s.interactions(ctx, reader.Actor, refs, got); err != nil {
			return err
		}
	}
	// Progress against the card's own version's length.
	if err := s.readingStanding(ctx, who, versions, got); err != nil {
		return err
	}
	for i := range rows {
		rows[i].Viewer = &got[i]
	}
	return nil
}

// Standing is a signed-in person's standing with content items and versions,
// per ref in order: their favorites, reactions and reading state.
func (s *Service) Standing(ctx context.Context, actor access.Actor, refs []contentref.ContentRef) ([]catalog.ViewerState, error) {
	out := make([]catalog.ViewerState, len(refs))
	if !actor.Member() || len(refs) == 0 {
		return out, nil
	}
	if err := s.interactions(ctx, actor, refs, out); err != nil {
		return nil, err
	}
	if who, ok := subject.Account(actor.AccountID()); ok {
		if err := s.readingStanding(ctx, who, refs, out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// interactions fills out (per ref) with the member's favorites and reactions.
func (s *Service) interactions(ctx context.Context, actor access.Actor, refs []contentref.ContentRef, out []catalog.ViewerState) error {
	kinds, ids, versions := make([]string, len(refs)), make([]string, len(refs)), make([]string, len(refs))
	for i, r := range refs {
		kinds[i], ids[i], versions[i] = r.ContentKind, r.ContentID, r.Version()
	}
	if err := s.favorited(ctx, actor.AccountID(), refs, out); err != nil {
		return err
	}
	// A version's own reaction wins over one on the whole item.
	reacted, err := s.readPool().Query(ctx, `SELECT r.n, x.value FROM unnest($3::text[], $4::text[], $5::text[]) WITH ORDINALITY AS r(kind, id, version, n)
 JOIN LATERAL (SELECT a.value FROM `+s.t.reactions+` a WHERE a.tenant_id = $1 AND a.user_id = $2 AND a.content_kind = r.kind AND a.content_id = r.id
  AND a.value <> 0 AND (a.content_version_id IS NULL OR a.content_version_id = nullif(r.version, ''))
  ORDER BY a.content_version_id IS NULL, a.updated_at DESC NULLS LAST LIMIT 1) x ON true`, s.o.Tenant, actor.AccountID(), kinds, ids, versions)
	if err != nil {
		return err
	}
	reactions, err := pgx.CollectRows(reacted, func(row pgx.CollectableRow) (struct{ n, value int64 }, error) {
		var v struct{ n, value int64 }
		err := row.Scan(&v.n, &v.value)
		return v, err
	})
	if err != nil {
		return err
	}
	for _, r := range reactions {
		out[r.n-1].Reaction = int(r.value)
	}
	return nil
}

// readingStanding fills out (per ref) with who's reading state: the work's,
// against the length of the card's version.
func (s *Service) readingStanding(ctx context.Context, who uuid.UUID, refs []contentref.ContentRef, out []catalog.ViewerState) error {
	kinds, ids, versions := make([]string, len(refs)), make([]string, len(refs)), make([]string, len(refs))
	for i, r := range refs {
		kinds[i], ids[i], versions[i] = r.ContentKind, r.ContentID, r.Version()
	}
	read, err := s.readPool().Query(ctx, `SELECT r.n, st.last_seen_at, st.best_outcome, st.furthest, st."position", st.hidden,
 coalesce(CASE WHEN r.kind = ANY($7) THEN v.duration_ms / 1000 ELSE v.pages END, 0)
FROM unnest($2::text[], $3::text[], $4::text[]) WITH ORDINALITY AS r(kind, id, version, n)
JOIN `+s.t.reading+` st ON st.app_id = $5 AND st.subject = $6 AND st.content_id = r.id::uuid
LEFT JOIN `+s.t.versions+` v ON v.tenant_id = $1 AND v.content_id = r.id AND v.id = nullif(r.version, '')`, s.o.Tenant, kinds, ids, versions, s.app(), who, s.playerKinds())
	if err != nil {
		return err
	}
	defer read.Close()
	for read.Next() {
		var n int64
		var seen *time.Time
		var outcome int16
		var furthest int32
		var position *int32
		var hidden bool
		var length int64
		if err := read.Scan(&n, &seen, &outcome, &furthest, &position, &hidden, &length); err != nil {
			return err
		}
		v := &out[n-1]
		v.Seen, v.Completed, v.Hidden = seen != nil, outcome == readingstore.OutcomeComplete, hidden
		v.Outcome, v.Progress, v.ProgressMax = outcomeName(outcome), uint32(furthest), uint32(max(length, 0))
		if length > 0 {
			v.Percent = uint8(min(100, int64(furthest)*100/length))
		}
		if position != nil {
			p := uint32(*position)
			v.Position = &p
		}
		if seen != nil {
			t := seen.UTC()
			v.LastReadAt = &t
		}
	}
	return read.Err()
}

// playerKinds are the kinds whose points are seconds of video.
func (s *Service) playerKinds() []string {
	out := []string{}
	for name, k := range s.o.Kinds.Kinds {
		if k.Presentation == "player" {
			out = append(out, name)
		}
	}
	return out
}

// outcomeName is a reading_state outcome as the API names it.
func outcomeName(outcome int16) string {
	switch outcome {
	case readingstore.OutcomeBounce:
		return "bounce"
	case readingstore.OutcomeNeutral:
		return "neutral"
	case readingstore.OutcomeGood:
		return "good"
	case readingstore.OutcomeComplete:
		return "complete"
	}
	return ""
}
