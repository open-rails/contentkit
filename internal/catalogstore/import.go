package catalogstore

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/contentkit/access"
	catalog "github.com/open-rails/contentkit/catalog"
	"github.com/open-rails/contentkit/contentref"
	"github.com/open-rails/contentkit/internal/codes"
	urlstore "github.com/open-rails/contentkit/internal/urlstore"
	"github.com/open-rails/contentkit/kinds"
	"github.com/open-rails/contentkit/media"
)

// stamped is a stored item's or version's state and times.
type stamped struct {
	kind, contentID, state string
	access                 json.RawMessage
	published              bool
	publishAt, publishedAt *time.Time
	deletedAt, createdAt   *time.Time
}

type importItemRow struct {
	ID          string     `json:"id"`
	Kind        string     `json:"kind"`
	State       string     `json:"state"`
	Published   bool       `json:"published"`
	PublishAt   *time.Time `json:"publish_at"`
	PublishedAt *time.Time `json:"published_at"`
	DeletedAt   *time.Time `json:"deleted_at"`
	// StateBeforeDeletion is a new tombstone's: published when the record
	// carries a publication, else draft.
	StateBeforeDeletion *string         `json:"state_before_deletion"`
	Comments            string          `json:"comments"`
	Access              json.RawMessage `json:"access"`
	Restrictions        []string        `json:"restrictions"`
	Attributes          map[string]any  `json:"attributes"`
	ChannelID           *string         `json:"owner_entity_id"`
	CreatedAt           *time.Time      `json:"created_at"`
	UpdatedAt           *time.Time      `json:"updated_at"`
}

type importVersionRow struct {
	ID               string          `json:"id"`
	ContentID        string          `json:"content_id"`
	Code             *string         `json:"code"`
	Position         int             `json:"position"`
	Languages        []string        `json:"languages"`
	Traits           []string        `json:"traits"`
	Label            string          `json:"label"`
	State            string          `json:"state"`
	Published        bool            `json:"published"`
	PublishAt        *time.Time      `json:"publish_at"`
	PublishedAt      *time.Time      `json:"published_at"`
	DeletedAt        *time.Time      `json:"deleted_at"`
	Access           json.RawMessage `json:"access"`
	Attributes       map[string]any  `json:"attributes"`
	Ordinal          *int            `json:"ordinal"`
	Cover            *catalog.Cover  `json:"cover"`
	CreatedAt        *time.Time      `json:"created_at"`
	UpdatedAt        *time.Time      `json:"updated_at"`
	OriginalTitle    *string         `json:"original_title"`
	OriginalLanguage *string         `json:"original_language"`
}

type importCreatorRow struct {
	ContentID string `json:"content_id"`
	catalog.Creator
}

type importVersionTextRow struct {
	VersionID string `json:"version_id"`
	Language  string `json:"language"`
	catalog.VersionText
}

// importBatch is one Import's rows.
type importBatch struct {
	items     []importItemRow
	versions  []importVersionRow
	creators  []importCreatorRow
	vtexts    []importVersionTextRow
	creatorID []string // items whose creators are replaced
	vtextIDs  []string // versions whose text is replaced
	fresh     map[string]bool
	keep      map[codes.Key]string
}

// Import writes content items in tx: new ones are inserted, stored ones
// updated where the import changes them. Then what depends on them follows,
// as after every write: codes, facets, search documents, events, media
// exposure and publications. A version of another
// content item or a kind change is ErrInvalid. Items in createOnly must be new.
func (s *Store) Import(ctx context.Context, tx pgx.Tx, in []catalog.ImportContent, createOnly []string) error {
	if len(in) == 0 {
		return nil
	}
	now := s.now()
	var ids, vids []string
	for i := range in {
		if err := s.checkImport(ctx, &in[i]); err != nil {
			return err
		}
		owner, err := s.fixedOwner(ctx, tx, in[i].Kind, in[i].ChannelID)
		if err != nil {
			return err
		}
		in[i].ChannelID = owner
		for _, v := range in[i].Versions {
			if owner != "" && v.Access != nil {
				return invalid("channel versions use parent access")
			}
			if owner == "" {
				if err := s.checkChannelRule("", v.Access); err != nil {
					return err
				}
			}
		}
		if err := s.checkChannelRule(owner, in[i].Access); err != nil {
			return err
		}
		if slices.Contains(ids, in[i].ID) {
			return invalid("content %s is imported twice", in[i].ID)
		}
		ids = append(ids, in[i].ID)
		for _, v := range in[i].Versions {
			if slices.Contains(vids, v.ID) {
				return invalid("version %s is imported twice", v.ID)
			}
			vids = append(vids, v.ID)
		}
	}
	if err := s.refuseSharedIDs(ctx, tx, ids, vids); err != nil {
		return err
	}
	var accounts []string
	for _, c := range in {
		for _, cr := range c.Creators {
			accounts = append(accounts, cr.UserID)
		}
	}
	if err := s.fenceAccounts(ctx, tx, accounts...); err != nil {
		return err
	}
	items, err := s.lockStamped(ctx, tx, `SELECT id, kind, '', state, published, publish_at, published_at, deleted_at, created_at, access FROM `+s.t.items+`
 WHERE tenant_id = $1 AND id = ANY($2) ORDER BY id FOR UPDATE`, ids)
	if err != nil {
		return err
	}
	// The primary channel is immutable once the original exists. Import replay
	// can update content, but cannot silently transfer editorial ownership.
	for _, record := range in {
		if _, exists := items[record.ID]; !exists {
			continue
		}
		if slices.Contains(createOnly, record.ID) {
			return fmt.Errorf("%w: content %s already exists without this import mapping", ErrConflict, record.ID)
		}
		var owner string
		if err := tx.QueryRow(ctx, `SELECT coalesce(owner_entity_id,'') FROM `+s.t.items+` WHERE tenant_id=$1 AND id=$2`, s.tenant, record.ID).Scan(&owner); err != nil {
			return err
		}
		if owner != record.ChannelID {
			return invalid("content %s cannot change its primary channel", record.ID)
		}
	}
	hidden, err := s.hiddenVersions(ctx, tx, in)
	if err != nil {
		return err
	}
	for _, v := range hidden {
		vids = append(vids, v)
	}
	stored, err := s.lockStamped(ctx, tx, `SELECT v.id, c.kind, v.content_id, v.state, v.published, v.publish_at, v.published_at, v.deleted_at, v.created_at, v.access
 FROM `+s.t.versions+` v JOIN `+s.t.items+` c ON c.tenant_id = v.tenant_id AND c.id = v.content_id
 WHERE v.tenant_id = $1 AND v.id = ANY($2) ORDER BY v.id FOR UPDATE OF v`, vids)
	if err != nil {
		return err
	}
	b, rules, owners, err := s.importRows(in, items, stored, hidden, now)
	if err != nil {
		return err
	}
	if err := s.checkRuleEntities(ctx, tx, rules...); err != nil {
		return err
	}
	if err := s.checkOwners(ctx, tx, owners); err != nil {
		return err
	}
	if err := s.checkVersionCodes(ctx, tx, b.versions); err != nil {
		return err
	}
	if _, err := s.recordReleases(ctx, tx, ids); err != nil {
		return err
	}
	changed, err := s.writeImport(ctx, tx, b, createOnly)
	if err != nil {
		return err
	}
	// Channel audience intent belongs to the parent, including versions omitted
	// from this import batch. Reader release snapshots remain unchanged until
	// the normal publication operation completes.
	channelRows, err := tx.Query(ctx, `UPDATE `+s.t.versions+` v SET access=c.access,revision=v.revision+1 FROM `+s.t.items+` c WHERE c.tenant_id=$1 AND c.id=ANY($2::text[]) AND c.owner_entity_id IS NOT NULL AND v.tenant_id=c.tenant_id AND v.content_id=c.id AND v.state<>'deleted' AND v.access IS DISTINCT FROM c.access RETURNING v.content_id`, s.tenant, ids)
	if err != nil {
		return err
	}
	channelChanged, err := pgx.CollectRows(channelRows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	for _, id := range channelChanged {
		changed[id] = true
	}
	var versionParents []string
	for _, version := range b.versions {
		if !slices.Contains(versionParents, version.ContentID) {
			versionParents = append(versionParents, version.ContentID)
		}
	}
	emptyEvents, err := s.deleteEmptyParents(ctx, tx, versionParents)
	if err != nil {
		return err
	}
	for _, event := range emptyEvents {
		changed[event.ContentID] = true
	}
	if err := codes.Reserve(ctx, codes.Pgx(tx), s.qs, s.tenant, b.keep); err != nil {
		return codeError(err)
	}
	var events []catalog.Event
	var written, updated []string
	for _, c := range in {
		switch {
		case b.fresh[c.ID]:
			events = append(events, catalog.Event{Type: catalog.EventContentCreated, Kind: c.Kind, ContentID: c.ID})
		case changed[c.ID]:
			updated = append(updated, c.ID)
			events = append(events, catalog.Event{Type: catalog.EventContentUpdated, Kind: c.Kind, ContentID: c.ID})
		default:
			continue
		}
		written = append(written, c.ID)
	}
	events = append(events, emptyEvents...)
	if len(written) == 0 {
		return nil
	}
	if len(updated) > 0 {
		data, _ := json.Marshal(b.items)
		if _, err := tx.Exec(ctx, `UPDATE `+s.t.items+` c SET revision = c.revision + 1, updated_at = r.updated_at
 FROM jsonb_to_recordset($3::jsonb) AS r(id text, updated_at timestamptz) WHERE c.tenant_id = $1 AND c.id = ANY($2) AND c.id = r.id`,
			s.tenant, updated, string(data)); err != nil {
			return err
		}
	}
	if err := s.putCodes(ctx, tx, written); err != nil {
		return codeError(err)
	}
	if err := s.emit(ctx, tx, events...); err != nil {
		return err
	}
	if err := s.RefreshFacets(ctx, tx, written); err != nil {
		return err
	}
	if err := s.schedulePublicationTx(ctx, tx, contentTargets(written)); err != nil {
		return err
	}
	return nil
}

// importRows turns the checked items into rows, with the rules and owner
// entities to check.
func (s *Store) importRows(in []catalog.ImportContent, items, stored map[string]stamped, hidden map[string]string, now time.Time) (importBatch, []*access.Rule, []string, error) {
	b := importBatch{fresh: map[string]bool{}, keep: map[codes.Key]string{}}
	var rules []*access.Rule
	var owners []string
	for _, c := range in {
		old, existed := items[c.ID]
		if existed && old.kind != c.Kind {
			return b, nil, nil, invalid("content %s is a %s, not a %s", c.ID, old.kind, c.Kind)
		}
		var oldp *stamped
		if existed {
			oldp = &old
		} else {
			b.fresh[c.ID] = true
		}
		row := importItemRow{ID: c.ID, Kind: c.Kind, State: c.State, Comments: c.Comments,
			Restrictions: c.Restrictions, Attributes: c.Attributes}
		row.PublishAt, row.PublishedAt, row.DeletedAt, row.Published = importTimes(c.State, c.PublishAt, c.PublishedAt, c.DeletedAt, oldp, now)
		if c.State == catalog.StateDeleted {
			before := catalog.StateDraft
			if row.Published || row.PublishAt != nil {
				before = catalog.StatePublished
			}
			row.StateBeforeDeletion = &before
		}
		row.Access, _ = json.Marshal(c.Access)
		rules = append(rules, c.Access)
		if c.ChannelID != "" {
			row.ChannelID = &c.ChannelID
			owners = append(owners, c.ChannelID)
		}
		row.CreatedAt, row.UpdatedAt = importStamps(c.CreatedAt, c.UpdatedAt, oldp)
		b.items = append(b.items, row)
		if c.Code != "" {
			b.keep[codes.Key{Kind: c.Kind, ID: c.ID}] = c.Code
		}
		if c.Creators != nil {
			b.creatorID = append(b.creatorID, c.ID)
			for _, cr := range c.Creators {
				b.creators = append(b.creators, importCreatorRow{ContentID: c.ID, Creator: cr})
			}
		}
		k := s.cfg.Kinds[c.Kind]
		vs := c.Versions
		if k.Versions.Hidden && len(vs) == 0 {
			id, ok := hidden[c.ID]
			if !ok {
				id = contentref.IDAt(cmp.Or(row.CreatedAt, &now).UTC())
			}
			vs = []catalog.ImportVersion{{ID: id, State: catalog.StatePublished, Traits: []string{}, Attributes: map[string]any{}}}
		}
		for pos, v := range vs {
			o, had := stored[v.ID]
			if had && o.contentID != c.ID {
				return b, nil, nil, invalid("version %s belongs to content %s", v.ID, o.contentID)
			}
			var op *stamped
			if had {
				op = &o
			}
			vr := importVersionRow{ID: v.ID, ContentID: c.ID, Position: pos, Languages: v.Languages, Traits: v.Traits, Label: v.Label,
				State: v.State, Attributes: v.Attributes, Ordinal: v.Ordinal, OriginalTitle: v.OriginalTitle, OriginalLanguage: v.OriginalLanguage}
			if v.Code != "" {
				vr.Code = &v.Code
			}
			if v.Cover != "" {
				vr.Cover = &catalog.Cover{Image: v.Cover}
			}
			if len(vr.Languages) == 0 {
				if had {
					vr.Languages = nil
				} else {
					vr.Languages = []string{s.defaultLanguage()}
				}
			}
			vr.PublishAt, vr.PublishedAt, vr.DeletedAt, vr.Published = importTimes(v.State, v.PublishAt, v.PublishedAt, v.DeletedAt, op, now)
			if c.ChannelID != "" {
				vr.Access, _ = json.Marshal(c.Access)
			} else if v.Access != nil {
				vr.Access, _ = json.Marshal(v.Access)
				rules = append(rules, v.Access)
			} else if had && len(op.access) > 0 {
				vr.Access = op.access
			} else {
				vr.Access, _ = json.Marshal(c.Access)
			}
			vr.CreatedAt, vr.UpdatedAt = importStamps(v.CreatedAt, v.UpdatedAt, op)
			b.versions = append(b.versions, vr)
			if v.Text != nil {
				b.vtextIDs = append(b.vtextIDs, v.ID)
				for l, t := range v.Text {
					b.vtexts = append(b.vtexts, importVersionTextRow{VersionID: v.ID, Language: l, VersionText: t})
				}
			}
		}
	}
	return b, rules, owners, nil
}

// writeImport upserts the rows, changing only what differs, and answers the
// content items it changed and those whose text changed.
func (s *Store) writeImport(ctx context.Context, tx pgx.Tx, b importBatch, createOnly []string) (changed map[string]bool, err error) {
	changed = map[string]bool{}
	run := func(sql string, args ...any) error {
		rows, err := tx.Query(ctx, sql, args...)
		if err != nil {
			return err
		}
		got, err := pgx.CollectRows(rows, pgx.RowTo[string])
		for _, id := range got {
			changed[id] = true
		}
		return err
	}
	data := func(v any) string { b, _ := json.Marshal(v); return string(b) }
	// An existing item an import deletes keeps the state it is deleted from.
	if err := run(`INSERT INTO `+s.t.items+` AS c (tenant_id, id, kind, state, state_before_deletion, published, publish_at, published_at, deleted_at, comments,
 access, restrictions, attributes, owner_entity_id, created_at, updated_at)
 SELECT $1, r.id, r.kind, r.state, r.state_before_deletion, r.published, r.publish_at, r.published_at, r.deleted_at, r.comments, r.access, r.restrictions,
  r.attributes, r.owner_entity_id, r.created_at, r.updated_at
 FROM jsonb_to_recordset($2::jsonb) AS r(id text, kind text, state text, state_before_deletion text, published boolean, publish_at timestamptz, published_at timestamptz,
  deleted_at timestamptz, comments text, access jsonb, restrictions text[], attributes jsonb, owner_entity_id text,
  created_at timestamptz, updated_at timestamptz)
 ON CONFLICT (tenant_id, id) DO UPDATE SET state = EXCLUDED.state,
  state_before_deletion = CASE WHEN EXCLUDED.state <> 'deleted' THEN NULL WHEN c.state = 'deleted' THEN c.state_before_deletion ELSE c.state END,
  published = EXCLUDED.published, publish_at = EXCLUDED.publish_at,
  published_at = EXCLUDED.published_at, deleted_at = EXCLUDED.deleted_at, deleted_without_versions=false, comments = EXCLUDED.comments,
  access = EXCLUDED.access, restrictions = EXCLUDED.restrictions, attributes = EXCLUDED.attributes, owner_entity_id = EXCLUDED.owner_entity_id,
  created_at = EXCLUDED.created_at
 WHERE c.id <> ALL(coalesce($3::text[], '{}')) AND ((c.state, c.published, c.publish_at, c.published_at, c.deleted_at, c.comments, c.access, c.restrictions, c.attributes,
  c.owner_entity_id, c.created_at)
  IS DISTINCT FROM (EXCLUDED.state, EXCLUDED.published, EXCLUDED.publish_at, EXCLUDED.published_at, EXCLUDED.deleted_at, EXCLUDED.comments, EXCLUDED.access, EXCLUDED.restrictions, EXCLUDED.attributes, EXCLUDED.owner_entity_id, EXCLUDED.created_at) OR c.deleted_without_versions)
 RETURNING c.id`, s.tenant, data(b.items), createOnly); err != nil {
		return nil, err
	}
	// A concurrent create can win after lockStamped found no row.
	for _, id := range createOnly {
		if !changed[id] {
			return nil, fmt.Errorf("%w: content %s already exists without this import mapping", ErrConflict, id)
		}
	}
	if len(b.creatorID) > 0 {
		if err := run(`DELETE FROM `+s.t.creators+` c WHERE c.tenant_id = $1 AND c.content_id = ANY($2) AND NOT EXISTS (
 SELECT 1 FROM jsonb_to_recordset($3::jsonb) AS r(content_id text, user_id text, role text)
 WHERE r.content_id = c.content_id AND r.user_id = c.user_id AND r.role = c.role) RETURNING c.content_id`, s.tenant, b.creatorID, data(b.creators)); err != nil {
			return nil, err
		}
		if err := run(`INSERT INTO `+s.t.creators+` AS c (tenant_id, content_id, user_id, role, position)
 SELECT $1, r.content_id, r.user_id, r.role, r.position FROM jsonb_to_recordset($2::jsonb) AS r(content_id text, user_id text, role text, position int)
 ON CONFLICT (tenant_id, content_id, user_id, role) DO UPDATE SET position = EXCLUDED.position WHERE c.position <> EXCLUDED.position
 RETURNING c.content_id`, s.tenant, data(b.creators)); err != nil {
			return nil, err
		}
	}
	if err := run(`INSERT INTO `+s.t.versions+` AS v (tenant_id, id, content_id, code, position, languages, traits, label, state, published, publish_at,
 published_at, deleted_at, access, attributes, ordinal, cover, created_at, updated_at,original_title,original_language)
 SELECT $1, r.id, r.content_id, r.code, r.position, r.languages, r.traits, r.label, r.state, r.published, r.publish_at, r.published_at, r.deleted_at,
  r.access, r.attributes, r.ordinal, r.cover, r.created_at, r.updated_at,r.original_title,r.original_language
 FROM jsonb_to_recordset($2::jsonb) AS r(id text, content_id text, code text, position int, languages text[], traits text[], label text, state text,
  published boolean, publish_at timestamptz, published_at timestamptz, deleted_at timestamptz, access jsonb, attributes jsonb, ordinal int, cover jsonb,
  created_at timestamptz, updated_at timestamptz,original_title text,original_language text)
 ON CONFLICT (tenant_id, id) DO UPDATE SET position = EXCLUDED.position, languages = coalesce(EXCLUDED.languages, v.languages), traits = EXCLUDED.traits,
  label = EXCLUDED.label, state = EXCLUDED.state, published = EXCLUDED.published, publish_at = EXCLUDED.publish_at, published_at = EXCLUDED.published_at,
  deleted_at = EXCLUDED.deleted_at,
  access = EXCLUDED.access, attributes = EXCLUDED.attributes, ordinal = EXCLUDED.ordinal, cover = coalesce(EXCLUDED.cover, v.cover), created_at = EXCLUDED.created_at,
  updated_at = EXCLUDED.updated_at, revision = v.revision + 1, original_title=coalesce(EXCLUDED.original_title,v.original_title),original_language=coalesce(EXCLUDED.original_language,v.original_language)
 WHERE (v.position, v.languages, v.traits, v.label, v.state, v.published, v.publish_at, v.published_at, v.deleted_at, v.access, v.attributes, v.ordinal, v.cover,
  v.created_at,v.original_title,v.original_language)
  IS DISTINCT FROM (EXCLUDED.position, coalesce(EXCLUDED.languages, v.languages), EXCLUDED.traits, EXCLUDED.label, EXCLUDED.state, EXCLUDED.published, EXCLUDED.publish_at,
  EXCLUDED.published_at, EXCLUDED.deleted_at, EXCLUDED.access, EXCLUDED.attributes, EXCLUDED.ordinal, coalesce(EXCLUDED.cover, v.cover), EXCLUDED.created_at,coalesce(EXCLUDED.original_title,v.original_title),coalesce(EXCLUDED.original_language,v.original_language))
 RETURNING v.content_id`, s.tenant, data(b.versions)); err != nil {
		return nil, err
	}
	// Version rows answer their content item.
	content := func(sql string) string {
		return `WITH x AS (` + sql + ` RETURNING version_id) SELECT v.content_id FROM x JOIN ` + s.t.versions + ` v ON v.tenant_id = $1 AND v.id = x.version_id`
	}
	if len(b.vtextIDs) > 0 {
		if err := run(content(`DELETE FROM `+s.t.versionText+` t WHERE t.tenant_id = $1 AND t.version_id = ANY($2) AND NOT EXISTS (
 SELECT 1 FROM jsonb_to_recordset($3::jsonb) AS r(version_id text, language text) WHERE r.version_id = t.version_id AND r.language = t.language)`),
			s.tenant, b.vtextIDs, data(b.vtexts)); err != nil {
			return nil, err
		}
		if err := run(content(`INSERT INTO `+s.t.versionText+` AS t (tenant_id, version_id, language, title, description,slug,body,sort_key,aliases)
 SELECT $1, r.version_id, r.language, coalesce(r.title, ''), coalesce(r.description, ''),coalesce(r.slug,''),coalesce(r.body,''),coalesce(r.sort_key,''),coalesce(r.aliases,'{}') FROM jsonb_to_recordset($2::jsonb) AS r(version_id text, language text, title text, description text,slug text,body text,sort_key text,aliases text[])
 ON CONFLICT (tenant_id, version_id, language) DO UPDATE SET title=EXCLUDED.title,description=EXCLUDED.description,slug=EXCLUDED.slug,body=EXCLUDED.body,sort_key=EXCLUDED.sort_key,aliases=EXCLUDED.aliases,updated_at=clock_timestamp()
 WHERE (t.title,t.description,t.slug,t.body,t.sort_key,t.aliases) IS DISTINCT FROM (EXCLUDED.title,EXCLUDED.description,EXCLUDED.slug,EXCLUDED.body,EXCLUDED.sort_key,EXCLUDED.aliases)`), s.tenant, data(b.vtexts)); err != nil {
			return nil, err
		}
	}
	return changed, nil
}

// checkVersionCodes refuses codes the import can't keep: one a stored version
// holds under another, or another version of its content holds.
func (s *Store) checkVersionCodes(ctx context.Context, tx pgx.Tx, rows []importVersionRow) error {
	seen := map[[2]string]string{}
	for _, r := range rows {
		if r.Code == nil {
			continue
		}
		k := [2]string{r.ContentID, *r.Code}
		if id, ok := seen[k]; ok && id != r.ID {
			return invalid("versions %s and %s share code %s", id, r.ID, *r.Code)
		}
		seen[k] = r.ID
	}
	if len(seen) == 0 {
		return nil
	}
	data, _ := json.Marshal(rows)
	var id, code string
	err := tx.QueryRow(ctx, `SELECT r.id, r.code FROM jsonb_to_recordset($2::jsonb) AS r(id text, content_id text, code text)
 JOIN `+s.t.versions+` v ON v.tenant_id = $1 AND ((v.id = r.id AND v.code <> r.code) OR (v.content_id = r.content_id AND v.code = r.code AND v.id <> r.id))
 WHERE r.code IS NOT NULL LIMIT 1`, s.tenant, string(data)).Scan(&id, &code)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return nil
	case err != nil:
		return err
	}
	return fmt.Errorf("%w: version %s cannot take code %s: it has another, or another version of its content has it", ErrConflict, id, code)
}

// importTimes are a record's publication times and whether it has been
// published. A published one opens at publish_at and went live at
// published_at; giving neither, it went live at an unknown time. A deleted one
// keeps the times it gives. A missing time keeps the stored one, else stays
// unknown: an import never dates a record by its own clock.
func importTimes(state string, publishAt, publishedAt, deletedAt *time.Time, old *stamped, now time.Time) (pa, pd, da *time.Time, published bool) {
	switch state {
	case catalog.StatePublished:
		pa = firstTime(publishAt, publishedAt)
		if pa == nil && old != nil && old.state == catalog.StatePublished {
			pa, pd, published = old.publishAt, old.publishedAt, old.published
		}
		published = published || pa == nil
	case catalog.StateDeleted:
		pa = firstTime(publishAt, publishedAt)
		if da = deletedAt; da == nil && old != nil {
			da = old.deletedAt
		}
	default:
		return nil, nil, nil, false
	}
	switch {
	case publishedAt != nil:
		pd = publishedAt
	case pd == nil && pa != nil && !pa.After(now):
		pd = pa
	}
	return pa, pd, da, published || pd != nil
}

func firstTime(ts ...*time.Time) *time.Time {
	for _, t := range ts {
		if t != nil {
			return t
		}
	}
	return nil
}

// importStamps are a record's created_at (the stored one when omitted) and
// updated_at; a missing one is unknown.
func importStamps(created, updated *time.Time, old *stamped) (*time.Time, *time.Time) {
	if created == nil && old != nil {
		created = old.createdAt
	}
	return created, updated
}

func codeError(err error) error {
	switch {
	case errors.Is(err, codes.ErrConflict):
		return errors.Join(ErrConflict, err)
	case errors.Is(err, codes.ErrInvalid):
		return errors.Join(ErrInvalid, err)
	}
	return err
}

// checkImport validates and normalizes one item and its versions.
func (s *Store) checkImport(ctx context.Context, c *catalog.ImportContent) error {
	if err := contentref.ValidateID(c.ID); err != nil {
		return invalid("content id: %v", err)
	}
	k, err := s.kind(c.Kind)
	if err != nil {
		return err
	}
	switch c.State {
	case catalog.StateDraft, catalog.StatePublished, catalog.StateDeleted:
	default:
		return invalid("state %q must be draft, published or deleted", c.State)
	}
	if c.Comments == "" {
		c.Comments = s.defaultComments(c.Kind)
	}
	if err := checkComments(c.Comments); err != nil {
		return err
	}
	// Deleted records preserve historical settings. Restore applies the
	// current policy before the retained item can become live again.
	if c.State != catalog.StateDeleted {
		if err := s.checkKindComments(c.Kind, c.Comments); err != nil {
			return err
		}
	}

	// The record is the whole truth: access is never defaulted.
	if c.Access == nil {
		return invalid("content %s needs its access", c.ID)
	}
	rule, err := s.checkRule(*c.Access)
	if err != nil {
		return err
	}
	if c.State != catalog.StateDeleted {
		if err := s.checkKindRule(c.Kind, rule); err != nil {
			return err
		}
	}
	c.Access = &rule
	if c.Restrictions, err = s.checkRestrictions(c.Restrictions); err != nil {
		return err
	}
	if c.Attributes, err = checkAttributes(k.Attributes, c.Attributes); err != nil {
		return err
	}
	if c.State == catalog.StatePublished {
		if err := kinds.ValidateRequiredAttributes(k.Attributes, c.Attributes); err != nil {
			return invalid("%v", err)
		}
	}
	if c.ChannelID != "" {
		if err := contentref.ValidateID(c.ChannelID); err != nil {
			return invalid("owner group: %v", err)
		}
	}
	if c.Code != "" && !codes.ValidCode(c.Code) {
		return invalid("code %q is not a content code", c.Code)
	}
	if c.Creators != nil {
		if c.Creators, err = s.checkCreators(c.Creators); err != nil {
			return err
		}
	}
	switch {
	case k.Versions.Hidden && len(c.Versions) > 1:
		return invalid("kind %s has one hidden version", c.Kind)
	case !k.Versions.Hidden && len(c.Versions) == 0:
		return invalid("a content item needs at least one version")
	}
	for i := range c.Versions {
		if err := s.checkImportVersion(ctx, c.Kind, c.State == catalog.StateDeleted, &c.Versions[i]); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) checkImportVersion(ctx context.Context, kind string, parentDeleted bool, v *catalog.ImportVersion) error {
	k := s.cfg.Kinds[kind]

	if err := contentref.ValidateID(v.ID); err != nil {
		return invalid("version id: %v", err)
	}
	if v.Cover != "" && !media.ValidNamed(v.Cover) {
		return invalid("cover must be an image name (i-{uuid})")
	}
	if v.Code != "" {
		code, err := urlstore.ParseVersionCode(v.Code)
		if err != nil {
			return invalid("code %q is not a version code", v.Code)
		}
		v.Code = string(code)
	}
	switch v.State {
	case "":
		return invalid("version %s needs its state", v.ID)
	case catalog.StateDraft, catalog.StatePublished, catalog.StateDeleted:
	default:
		return invalid("version state %q must be draft, published or deleted", v.State)
	}
	var err error
	if !k.Versions.Hidden {
		if v.Languages, err = s.checkVersionLanguages(k, v.Languages); err != nil {
			return err
		}
	}
	if v.Traits, err = s.checkTraits(k, kind, v.Traits); err != nil {
		return err
	}
	if !textValue(v.Label) {
		return invalid("label must be valid UTF-8 without NUL")
	}
	if v.Label = strings.TrimSpace(v.Label); utf8.RuneCountInString(v.Label) > maxLabel {
		return invalid("label too long")
	}
	if v.Ordinal != nil && (*v.Ordinal < math.MinInt32 || *v.Ordinal > math.MaxInt32) {
		return invalid("ordinal must be between %d and %d", math.MinInt32, math.MaxInt32)
	}
	if v.Access != nil {
		r, err := s.checkRule(*v.Access)
		if err != nil {
			return err
		}
		// Deleted imports preserve historical access, including versions whose
		// parent is deleted while their own state remains published. Restoring
		// either the item or version applies the current kind policy.
		if !parentDeleted && v.State != catalog.StateDeleted {
			if err := s.checkKindRule(kind, r); err != nil {
				return err
			}
		}
		v.Access = &r
	}
	if v.Attributes, err = checkAttributes(k.Attributes, v.Attributes); err != nil {
		return err
	}
	prepared, err := s.prepareVersionText(ctx, catalog.VersionInput{Text: v.Text, OriginalTitle: v.OriginalTitle, OriginalLanguage: v.OriginalLanguage})
	if err != nil {
		return err
	}
	v.Text, v.OriginalTitle, v.OriginalLanguage = prepared.Text, prepared.OriginalTitle, prepared.OriginalLanguage
	return nil
}

// lockStamped locks the rows sql reads (id, kind, content_id, state,
// published, publish_at, published_at, deleted_at, created_at, access for
// $2's ids), by id.
func (s *Store) lockStamped(ctx context.Context, tx pgx.Tx, sql string, ids []string) (map[string]stamped, error) {
	out := map[string]stamped{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := tx.Query(ctx, sql, s.tenant, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var r stamped
		if err := rows.Scan(&id, &r.kind, &r.contentID, &r.state, &r.published, &r.publishAt, &r.publishedAt, &r.deletedAt, &r.createdAt, &r.access); err != nil {
			return nil, err
		}
		out[id] = r
	}
	return out, rows.Err()
}

// hiddenVersions are the stored versions of the hidden-kind items an import
// gives no version.
func (s *Store) hiddenVersions(ctx context.Context, tx pgx.Tx, in []catalog.ImportContent) (map[string]string, error) {
	var ids []string
	for _, c := range in {
		if s.cfg.Kinds[c.Kind].Versions.Hidden && len(c.Versions) == 0 {
			ids = append(ids, c.ID)
		}
	}
	out := map[string]string{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := tx.Query(ctx, `SELECT DISTINCT ON (content_id) content_id, id FROM `+s.t.versions+` WHERE tenant_id = $1 AND content_id = ANY($2)
 ORDER BY content_id, position, id`, s.tenant, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var c, v string
		if err := rows.Scan(&c, &v); err != nil {
			return nil, err
		}
		out[c] = v
	}
	return out, rows.Err()
}

func (s *Store) checkOwners(ctx context.Context, q Querier, ids []string) error {
	ids = slices.Compact(slices.Sorted(slices.Values(ids)))
	if len(ids) == 0 {
		return nil
	}
	var missing string
	if err := q.QueryRow(ctx, `SELECT coalesce(min(u.id), '') FROM unnest($2::text[]) AS u(id)
 WHERE NOT EXISTS (SELECT 1 FROM `+s.t.entities+` g WHERE g.tenant_id = $1 AND g.id = u.id AND g.state = 'active' AND g.kind='channel' AND g.auth_scope IS NOT NULL)`, s.tenant, ids).Scan(&missing); err != nil {
		return err
	}
	if missing != "" {
		return fmt.Errorf("%w: owner group %s", ErrNotFound, missing)
	}
	return nil
}

// ImportDeletes preserves the source's independent content tombstones and
// follows version deletion, including hidden versions, with automatic
// empty-parent deletion. All soft-deleted content follows the deletion retention.
func (s *Store) ImportDeletes(ctx context.Context, tx pgx.Tx, contents, versions []string) error {
	if len(contents) == 0 && len(versions) == 0 {
		return nil
	}
	var events []catalog.Event
	touched := map[string]bool{}
	locked, err := tx.Query(ctx, `SELECT c.id FROM `+s.t.items+` c WHERE c.tenant_id=$1 AND
 c.id = ANY(ARRAY(SELECT unnest($2::text[]) UNION SELECT v.content_id FROM `+s.t.versions+` v WHERE v.tenant_id=$1 AND v.id=ANY($3))) ORDER BY c.id FOR UPDATE`, s.tenant, contents, versions)
	if err != nil {
		return err
	}
	var releaseIDs []string
	for locked.Next() {
		var id string
		if err := locked.Scan(&id); err != nil {
			locked.Close()
			return err
		}
		releaseIDs = append(releaseIDs, id)
	}
	err = locked.Err()
	locked.Close()
	if err != nil {
		return err
	}
	if _, err := s.recordReleases(ctx, tx, releaseIDs); err != nil {
		return err
	}
	if len(contents) > 0 {
		rows, err := tx.Query(ctx, `UPDATE `+s.t.items+` SET state = 'deleted', deleted_at = clock_timestamp(),deleted_without_versions=false,
 state_before_deletion = CASE WHEN state = 'deleted' THEN state_before_deletion ELSE state END
 WHERE tenant_id = $1 AND id = ANY($2) AND (state <> 'deleted' OR deleted_without_versions) RETURNING id, kind`, s.tenant, contents)
		if err != nil {
			return err
		}
		for rows.Next() {
			var e catalog.Event
			if err := rows.Scan(&e.ContentID, &e.Kind); err != nil {
				rows.Close()
				return err
			}
			e.Type, touched[e.ContentID] = catalog.EventContentDeleted, true
			events = append(events, e)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
	}
	if len(versions) > 0 {
		rows, err := tx.Query(ctx, `UPDATE `+s.t.versions+` v SET state = 'deleted', deleted_at = clock_timestamp(), updated_at = clock_timestamp(), revision = v.revision + 1
 FROM `+s.t.items+` c WHERE v.tenant_id = $1 AND v.id = ANY($2) AND v.state <> 'deleted' AND c.tenant_id = v.tenant_id AND c.id = v.content_id
 RETURNING v.content_id, v.id, c.kind`, s.tenant, versions)
		if err != nil {
			return err
		}
		for rows.Next() {
			e := catalog.Event{Type: catalog.EventVersionDeleted}
			if err := rows.Scan(&e.ContentID, &e.VersionID, &e.Kind); err != nil {
				rows.Close()
				return err
			}
			touched[e.ContentID] = true
			events = append(events, e)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
	}
	if len(touched) == 0 {
		return nil
	}
	ids := slices.Sorted(maps.Keys(touched))
	deleted, err := s.deleteEmptyParents(ctx, tx, ids)
	if err != nil {
		return err
	}
	events = append(events, deleted...)
	return s.apply(ctx, tx, ids, effects{events: events})
}
