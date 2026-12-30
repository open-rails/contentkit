package entitystore

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/contentkit/contentref"
	entities "github.com/open-rails/contentkit/entities"
	"github.com/open-rails/contentkit/kinds"
)

type memberKey struct{ entity, content, version, role string }

type memberRow struct {
	EntityID  string  `json:"entity_id"`
	ContentID string  `json:"content_id"`
	VersionID *string `json:"version_id"`
	Role      string  `json:"role"`
	Position  *int    `json:"position"`
	State     string  `json:"state"`
}

func (r memberRow) key() memberKey {
	v := ""
	if r.VersionID != nil {
		v = *r.VersionID
	}
	return memberKey{r.EntityID, r.ContentID, v, r.Role}
}

// facts are what validation reads about the entities, contents and versions a
// batch names.
type facts struct {
	entities map[string]entities.Entity
	contents map[string]string // content id -> content kind
	versions map[string]string // version id -> content id
}

func (s *Store) facts(ctx context.Context, q Querier, entityIDs, contentIDs, versionIDs []string) (facts, error) {
	f := facts{entities: map[string]entities.Entity{}, contents: map[string]string{}, versions: map[string]string{}}
	if len(entityIDs) > 0 {
		// A share lock keeps a concurrent merge or delete from moving the entities.
		rows, err := q.Query(ctx, fmt.Sprintf(`SELECT %s FROM %s g WHERE g.tenant_id = $1 AND g.id = ANY($2::text[]) AND %s ORDER BY g.id FOR SHARE`,
			entityColumns, s.table("content_entities"), s.domainPredicate("g")), s.tenant, entityIDs)
		if err != nil {
			return f, err
		}
		found, err := scanEntities(rows)
		if err != nil {
			return f, err
		}
		for _, g := range found {
			f.entities[string(g.ID)] = g
		}
	}
	read := func(sql string, ids []string, into map[string]string) error {
		if len(ids) == 0 {
			return nil
		}
		rows, err := q.Query(ctx, sql, s.tenant, ids)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var k, v string
			if err := rows.Scan(&k, &v); err != nil {
				return err
			}
			into[k] = v
		}
		return rows.Err()
	}
	if err := read(fmt.Sprintf(`SELECT id, kind FROM %s WHERE tenant_id = $1 AND id = ANY($2::text[])`, s.table("content_items")), contentIDs, f.contents); err != nil {
		return f, err
	}
	err := read(fmt.Sprintf(`SELECT id, content_id FROM %s WHERE tenant_id = $1 AND id = ANY($2::text[])`, s.table("content_versions")), versionIDs, f.versions)
	return f, err
}

// prepare validates memberships against the kinds config and the stored
// entities, contents and versions, and resolves omitted positions: an existing
// membership keeps its own, a new one in an ordered entity is appended.
func (s *Store) prepare(ctx context.Context, q Querier, ms []entities.Membership) ([]memberRow, facts, error) {
	return s.prepareWithContents(ctx, q, ms, nil)
}

func (s *Store) prepareWithContents(ctx context.Context, q Querier, ms []entities.Membership, knownContents map[string]string) ([]memberRow, facts, error) {
	ms, err := s.versionMembers(ctx, q, ms, false)
	if err != nil {
		return nil, facts{}, err
	}
	var entityIDs, contentIDs, versionIDs []string
	for _, m := range ms {
		if err := validateID(m.EntityID); err != nil {
			return nil, facts{}, err
		}
		if err := contentref.ValidateID(m.ContentID); err != nil {
			return nil, facts{}, fmt.Errorf("%w: content id: %w", entities.ErrInvalid, err)
		}
		entityIDs = append(entityIDs, string(m.EntityID))
		if knownContents == nil {
			contentIDs = append(contentIDs, m.ContentID)
		}
		if m.VersionID != "" {
			versionIDs = append(versionIDs, m.VersionID)
		}
	}
	f, err := s.facts(ctx, q, entityIDs, contentIDs, versionIDs)
	if err != nil {
		return nil, f, err
	}
	if knownContents != nil {
		f.contents = knownContents
	}
	rows := make([]memberRow, 0, len(ms))
	index := map[memberKey]int{}
	for _, m := range ms {
		g, ok := f.entities[string(m.EntityID)]
		if !ok || g.State != entities.StateActive {
			return nil, f, fmt.Errorf("%w: group %s is not an active group", ErrNotFound, m.EntityID)
		}
		gk := s.cfg.EntityKinds[g.Kind]
		contentKind, ok := f.contents[m.ContentID]
		if !ok {
			return nil, f, fmt.Errorf("%w: content %s", ErrNotFound, m.ContentID)
		}
		if k, ok := s.cfg.Kinds[contentKind]; !ok || !slices.Contains(k.Entities, g.Kind) {
			return nil, f, fmt.Errorf("%w: %s content does not join %s groups", entities.ErrInvalid, contentKind, g.Kind)
		}
		row := memberRow{EntityID: string(m.EntityID), ContentID: m.ContentID, Role: strings.TrimSpace(m.Role), Position: m.Position, State: string(m.State)}
		if m.VersionID == "" && len(gk.MembershipScopes) > 0 && !gk.AllowsMembership(kinds.ContentScope) {
			return nil, f, fmt.Errorf("%w: %s memberships are version-level", entities.ErrInvalid, g.Kind)
		}
		if m.VersionID != "" {
			if !gk.AllowsMembership(kinds.VersionScope) {
				return nil, f, fmt.Errorf("%w: %s memberships are content-level", entities.ErrInvalid, g.Kind)
			}
			if f.versions[m.VersionID] != m.ContentID {
				return nil, f, fmt.Errorf("%w: version %s of content %s", ErrNotFound, m.VersionID, m.ContentID)
			}
			v := m.VersionID
			row.VersionID = &v
		}
		if err := checkRole(g.Kind, gk, row.Role); err != nil {
			return nil, f, err
		}
		if row.Position != nil && (!gk.Ordered || *row.Position < 0 || *row.Position > math.MaxInt32) {
			return nil, f, fmt.Errorf("%w: positions belong to ordered groups and are between 0 and %d", entities.ErrInvalid, math.MaxInt32)
		}
		switch entities.MembershipState(row.State) {
		case "":
			row.State = string(entities.MembershipActive)
		case entities.MembershipActive, entities.MembershipProposed:
		default:
			return nil, f, fmt.Errorf("%w: membership state %q", entities.ErrInvalid, row.State)
		}
		if i, dup := index[row.key()]; dup {
			rows[i] = row
			continue
		}
		index[row.key()] = len(rows)
		rows = append(rows, row)
	}
	return rows, f, s.positions(ctx, q, rows, f)
}

// checkRole refuses a role kind does not take: one it does not declare, or, on
// a free-text kind, one that is not a line of at most maxFreeTextRole
// characters. Empty is no role.
func checkRole(kind string, gk kinds.EntityKind, role string) error {
	switch {
	case role == "":
	case !gk.FreeTextRoles:
		if !slices.Contains(gk.Roles, role) {
			return fmt.Errorf("%w: %s groups have no role %q", entities.ErrInvalid, kind, role)
		}
	case !utf8.ValidString(role) || strings.ContainsFunc(role, func(r rune) bool { return unicode.IsControl(r) || unicode.In(r, unicode.Zl, unicode.Zp) }):
		return fmt.Errorf("%w: a %s role is valid UTF-8 on one line, without control characters", entities.ErrInvalid, kind)
	case utf8.RuneCountInString(role) > maxFreeTextRole:
		return fmt.Errorf("%w: a %s role is at most %d characters", entities.ErrInvalid, kind, maxFreeTextRole)
	}
	return nil
}

const lockMembershipContents = `SELECT pg_advisory_xact_lock(hashtextextended('contentkit:groups:' || $1 || ':' || id, 0)) FROM unnest($2::text[]) AS id ORDER BY id`

const lockPositions = `SELECT pg_advisory_xact_lock(hashtextextended('contentkit:groups:positions:' || $1 || ':' || id, 0)) FROM unnest($2::text[]) AS id ORDER BY id`

// positions fills omitted positions of ordered entities.
func (s *Store) positions(ctx context.Context, q Querier, rows []memberRow, f facts) error {
	var ordered []string
	for _, r := range rows {
		if r.Position == nil && s.cfg.EntityKinds[f.entities[r.EntityID].Kind].Ordered && !slices.Contains(ordered, r.EntityID) {
			ordered = append(ordered, r.EntityID)
		}
	}
	if len(ordered) == 0 {
		return nil
	}
	if _, err := q.Exec(ctx, lockPositions, s.tenant, ordered); err != nil {
		return err
	}
	res, err := q.Query(ctx, fmt.Sprintf(`SELECT entity_id, content_id, coalesce(version_id, ''), role, coalesce(position, -1) FROM %s
 WHERE tenant_id = $1 AND entity_id = ANY($2::text[])`, s.table("content_memberships")), s.tenant, ordered)
	if err != nil {
		return err
	}
	defer res.Close()
	// Every role of one member shares its position.
	existing := map[memberKey]int{}
	next := map[string]int{}
	for res.Next() {
		var k memberKey
		var p int
		if err := res.Scan(&k.entity, &k.content, &k.version, &k.role, &p); err != nil {
			return err
		}
		if k.role = ""; p >= 0 {
			existing[k] = p
		}
		next[k.entity] = max(next[k.entity], p+1)
	}
	if err := res.Err(); err != nil {
		return err
	}
	for i := range rows {
		r := &rows[i]
		if r.Position != nil || !slices.Contains(ordered, r.EntityID) {
			continue
		}
		k := r.key()
		k.role = ""
		p, ok := existing[k]
		if !ok {
			p = max(next[r.EntityID], 1)
			if p > math.MaxInt32 {
				return fmt.Errorf("%w: position exceeds %d", entities.ErrInvalid, math.MaxInt32)
			}
			next[r.EntityID], existing[k] = p+1, p
		}
		r.Position = &p
	}
	return nil
}

func (s *Store) upsert(ctx context.Context, q Querier, rows []memberRow) error {
	if len(rows) == 0 {
		return nil
	}
	data, err := json.Marshal(rows)
	if err != nil {
		return err
	}
	_, err = q.Exec(ctx, fmt.Sprintf(`INSERT INTO %s AS m (tenant_id, entity_id, content_id, version_id, role, position, state)
 SELECT $1, r.entity_id, r.content_id, r.version_id, r.role, r.position, r.state
 FROM jsonb_to_recordset($2::jsonb) AS r(entity_id text, content_id text, version_id text, role text, position int, state text)
 ON CONFLICT (tenant_id, entity_id, content_id, version_id, role) DO UPDATE
 SET position = EXCLUDED.position, state = EXCLUDED.state`,
		s.table("content_memberships")), s.tenant, data)
	return err
}

func contentIDsOf(rows []memberRow) []string {
	var out []string
	for _, r := range rows {
		if !slices.Contains(out, r.ContentID) {
			out = append(out, r.ContentID)
		}
	}
	return out
}

// AddMemberships adds memberships, or updates the position and state
// of existing ones (same entity, content, version and role).
func (s *Store) AddMemberships(ctx context.Context, ms []entities.Membership) error {
	if len(ms) > maxMemberships {
		return fmt.Errorf("%w: memberships: at most %d per request", entities.ErrInvalid, maxMemberships)
	}
	if len(ms) == 0 {
		return nil
	}
	return s.run(ctx, func(q Querier) error {
		if err := s.LockHierarchyShared(ctx, q); err != nil {
			return err
		}
		rows, _, err := s.prepare(ctx, q, ms)
		if err != nil {
			return err
		}
		if err := s.upsert(ctx, q, rows); err != nil {
			return err
		}
		return s.refreshFacets(ctx, q, contentIDsOf(rows))
	})
}

// RemoveMemberships deletes matching memberships and returns the number removed.
// Unknown memberships are ignored.
func (s *Store) RemoveMemberships(ctx context.Context, id entities.EntityID, ms []entities.Membership) (int, error) {
	if len(ms) > maxMemberships {
		return 0, fmt.Errorf("%w: memberships: at most %d per request", entities.ErrInvalid, maxMemberships)
	}
	if err := validateID(id); err != nil {
		return 0, err
	}
	var removed int
	err := s.run(ctx, func(q Querier) error {
		if err := s.LockHierarchyShared(ctx, q); err != nil {
			return err
		}
		var otherDomain bool
		if err := q.QueryRow(ctx, fmt.Sprintf(`SELECT EXISTS (SELECT 1 FROM %s g WHERE g.tenant_id = $1 AND g.id = $2 AND NOT (%s))`,
			s.table("content_entities"), s.domainPredicate("g")), s.tenant, string(id)).Scan(&otherDomain); err != nil {
			return err
		}
		if otherDomain {
			return ErrNotFound
		}
		ms, err := s.versionMembers(ctx, q, ms, true)
		if err != nil {
			return err
		}
		rows := make([]memberRow, 0, len(ms))
		for _, m := range ms {
			if !textValue(m.Role) {
				return fmt.Errorf("%w: role must be valid UTF-8 without NUL", entities.ErrInvalid)
			}
			if err := contentref.ValidateID(m.ContentID); err != nil {
				return fmt.Errorf("%w: content id: %w", entities.ErrInvalid, err)
			}
			r := memberRow{EntityID: string(id), ContentID: m.ContentID, Role: strings.TrimSpace(m.Role)}
			if m.VersionID != "" {
				v := m.VersionID
				r.VersionID = &v
			}
			rows = append(rows, r)
		}
		if len(rows) == 0 {
			return nil
		}
		contentIDs := contentIDsOf(rows)
		if _, err := q.Exec(ctx, lockMembershipContents,
			s.tenant, contentIDs); err != nil {
			return err
		}
		data, err := json.Marshal(rows)
		if err != nil {
			return err
		}
		tag, err := q.Exec(ctx, fmt.Sprintf(`DELETE FROM %s m USING jsonb_to_recordset($2::jsonb) AS r(entity_id text, content_id text, version_id text, role text)
 WHERE m.tenant_id = $1 AND m.entity_id = r.entity_id AND m.content_id = r.content_id AND m.version_id IS NOT DISTINCT FROM r.version_id AND m.role = r.role`,
			s.table("content_memberships")), s.tenant, data)
		if err != nil {
			return err
		}
		removed = int(tag.RowsAffected())
		return s.refreshFacets(ctx, q, contentIDs)
	})
	if err != nil {
		return 0, err
	}
	return removed, nil
}

func validateContentEntitySets(sets []entities.ContentEntities) ([]entities.ContentEntities, []string, error) {
	cloned := slices.Clone(sets)
	contentIDs := make([]string, 0, len(cloned))
	for i, set := range cloned {
		if len(set.Create) > maxLinkedNames {
			return nil, nil, fmt.Errorf("%w: create: at most %d names per request", entities.ErrInvalid, maxLinkedNames)
		}
		if len(set.Memberships) > maxMemberships {
			return nil, nil, fmt.Errorf("%w: memberships: at most %d per request", entities.ErrInvalid, maxMemberships)
		}
		if err := contentref.ValidateID(set.ContentID); err != nil {
			return nil, nil, fmt.Errorf("%w: content id: %w", entities.ErrInvalid, err)
		}
		if slices.Contains(contentIDs, set.ContentID) {
			return nil, nil, fmt.Errorf("%w: content %s is set twice", entities.ErrInvalid, set.ContentID)
		}
		contentIDs = append(contentIDs, set.ContentID)
		if set.VersionScope != nil {
			version := *set.VersionScope
			cloned[i].VersionScope = &version
			if version != "" {
				if err := contentref.ValidateID(version); err != nil {
					return nil, nil, fmt.Errorf("%w: version id: %w", entities.ErrInvalid, err)
				}
			}
		}
		cloned[i].Memberships = slices.Clone(set.Memberships)
		for j, m := range cloned[i].Memberships {
			if m.ContentID != "" && m.ContentID != set.ContentID {
				return nil, nil, fmt.Errorf("%w: a membership of %s names content %s", entities.ErrInvalid, set.ContentID, m.ContentID)
			}
			cloned[i].Memberships[j].ContentID = set.ContentID
			if set.VersionScope != nil {
				if m.VersionID != "" && m.VersionID != *set.VersionScope {
					return nil, nil, fmt.Errorf("%w: membership version is outside the replacement scope", entities.ErrInvalid)
				}
				cloned[i].Memberships[j].VersionID = *set.VersionScope
			}
		}
	}
	return cloned, contentIDs, nil
}

// SetContentEntities replaces, per content, its content- and version-level
// memberships in the entity kinds the set names; memberships in other kinds
// are untouched. Positions omitted for existing memberships are kept.
func (s *Store) SetContentEntities(ctx context.Context, sets []entities.ContentEntities) error {
	if len(sets) == 0 {
		return nil
	}
	sets, contentIDs, err := validateContentEntitySets(sets)
	if err != nil {
		return err
	}
	type scope struct {
		ContentID    string  `json:"content_id"`
		Kind         string  `json:"kind"`
		VersionScope *string `json:"version_scope"`
	}
	return s.run(ctx, func(q Querier) error {
		if err := s.LockHierarchyShared(ctx, q); err != nil {
			return err
		}
		// Concurrent sets of one content serialize, so neither merges into the other.
		if _, err := q.Exec(ctx, lockMembershipContents,
			s.tenant, contentIDs); err != nil {
			return err
		}
		// Load every target content item's kind once for the entire transaction.
		known, err := s.facts(ctx, q, nil, contentIDs, nil)
		if err != nil {
			return err
		}
		var all []entities.Membership
		for i := range sets {
			contentKind, ok := known.contents[sets[i].ContentID]
			if !ok {
				return fmt.Errorf("%w: content %s", ErrNotFound, sets[i].ContentID)
			}
			if err := s.scopeContentEntities(ctx, q, contentKind, &sets[i]); err != nil {
				return err
			}
			if len(sets[i].Create) > 0 {
				if err := s.linkNames(ctx, q.(pgx.Tx), contentKind, &sets[i]); err != nil {
					return err
				}
			}
			all = append(all, sets[i].Memberships...)
		}
		rows, f, err := s.prepareWithContents(ctx, q, all, known.contents)
		if err != nil {
			return err
		}
		scopes := []scope{}
		for _, set := range sets {
			contentKind := known.contents[set.ContentID]
			declared := s.cfg.Kinds[contentKind].Entities
			kinds := set.Kinds
			if len(kinds) == 0 && set.VersionScope == nil {
				kinds = declared
			}
			for _, k := range kinds {
				if !slices.Contains(declared, k) {
					return fmt.Errorf("%w: %s content does not join %s groups", entities.ErrInvalid, contentKind, k)
				}
				scopes = append(scopes, scope{set.ContentID, k, set.VersionScope})
			}
			for _, r := range rows {
				if r.ContentID == set.ContentID && !slices.Contains(kinds, f.entities[r.EntityID].Kind) {
					return fmt.Errorf("%w: a %s membership is outside the kinds written", entities.ErrInvalid, f.entities[r.EntityID].Kind)
				}
			}
		}
		if err := s.upsert(ctx, q, rows); err != nil {
			return err
		}
		keep, err := json.Marshal(rows)
		if err != nil {
			return err
		}
		scoped, err := json.Marshal(scopes)
		if err != nil {
			return err
		}
		if _, err := q.Exec(ctx, fmt.Sprintf(`DELETE FROM %s m USING %s g, jsonb_to_recordset($2::jsonb) AS sc(content_id text, kind text, version_scope text)
 WHERE m.tenant_id = $1 AND m.content_id = sc.content_id AND g.tenant_id = $1 AND g.id = m.entity_id AND g.kind = sc.kind
   AND (sc.version_scope IS NULL OR coalesce(m.version_id, '') = sc.version_scope)
   AND NOT EXISTS (SELECT 1 FROM jsonb_to_recordset($3::jsonb) AS r(entity_id text, content_id text, version_id text, role text)
     WHERE r.entity_id = m.entity_id AND r.content_id = m.content_id AND r.version_id IS NOT DISTINCT FROM m.version_id AND r.role = m.role)`,
			s.table("content_memberships"), s.table("content_entities")), s.tenant, scoped, keep); err != nil {
			return err
		}
		return s.refreshFacets(ctx, q, contentIDs)
	})
}

// scopeContentEntities validates a scoped replacement even when it clears every
// membership. Its caller holds the same content advisory lock as legacy sets.
func (s *Store) scopeContentEntities(ctx context.Context, q Querier, contentKind string, set *entities.ContentEntities) error {
	if set.VersionScope == nil {
		return nil
	}
	versionScope := *set.VersionScope
	if versionScope != "" {
		var exists bool
		if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM `+s.table("content_versions")+` WHERE tenant_id=$1 AND id=$2 AND content_id=$3 AND state <> 'deleted')`, s.tenant, versionScope, set.ContentID).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return fmt.Errorf("%w: version %s of content %s", ErrNotFound, versionScope, set.ContentID)
		}
	}
	declared := s.cfg.Kinds[contentKind].Entities
	allowed := func(kind string) bool {
		scope := kinds.ContentScope
		if versionScope != "" {
			scope = kinds.VersionScope
		}
		return s.cfg.EntityKinds[kind].AllowsMembership(scope)
	}
	if len(set.Kinds) == 0 {
		set.Kinds = []string{}
		for _, kind := range declared {
			if allowed(kind) {
				set.Kinds = append(set.Kinds, kind)
			}
		}
	}
	for _, kind := range set.Kinds {
		if !slices.Contains(declared, kind) || !allowed(kind) {
			return fmt.Errorf("%w: %s entities are outside the replacement scope", entities.ErrInvalid, kind)
		}
	}
	for _, entity := range set.Create {
		if !slices.Contains(set.Kinds, entity.Kind) {
			return fmt.Errorf("%w: %s entities are outside the replacement scope", entities.ErrInvalid, entity.Kind)
		}
	}
	return nil
}

// MembershipsOf returns every membership of each content and its
// versions, by content id, ordered by entity and version (content first).
func (s *Store) MembershipsOf(ctx context.Context, contentIDs []string) (map[string][]entities.Membership, error) {
	out := map[string][]entities.Membership{}
	if len(contentIDs) == 0 {
		return out, nil
	}
	for _, id := range contentIDs {
		if err := contentref.ValidateID(id); err != nil {
			return nil, fmt.Errorf("%w: content id: %w", entities.ErrInvalid, err)
		}
	}
	err := s.read(ctx, func(q Querier) error {
		rows, err := q.Query(ctx, fmt.Sprintf(`SELECT %s FROM %s m WHERE m.tenant_id = $1 AND m.content_id = ANY($2::text[]) AND EXISTS(SELECT 1 FROM `+s.table("content_entities")+` g WHERE g.tenant_id=m.tenant_id AND g.id=m.entity_id AND g.kind<>'channel')
 ORDER BY m.content_id, m.entity_id, m.version_id NULLS FIRST, m.role`, membershipColumns, s.table("content_memberships")), s.tenant, contentIDs)
		if err != nil {
			return err
		}
		ms, err := scanMemberships(rows)
		for _, m := range ms {
			out[m.ContentID] = append(out[m.ContentID], m)
		}
		return err
	})
	return out, err
}

const membershipColumns = `m.entity_id, m.content_id, coalesce(m.version_id, ''), m.role, m.position, m.state`

func scanMemberships(rows interface {
	Next() bool
	Scan(...any) error
	Err() error
	Close()
}) ([]entities.Membership, error) {
	defer rows.Close()
	out := []entities.Membership{}
	for rows.Next() {
		var m entities.Membership
		if err := rows.Scan(&m.EntityID, &m.ContentID, &m.VersionID, &m.Role, &m.Position, &m.State); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

type memberCursor struct {
	Position *int   `json:"p,omitempty"`
	Content  string `json:"c"`
	Version  string `json:"v"`
	Role     string `json:"r"`
}

// Members pages an entity's memberships in member order: by position (an
// ordered entity), then content, version (content first) and role.
// ErrNotFound for an entity the tenant lacks.
func (s *Store) Members(ctx context.Context, id entities.EntityID, opts entities.MemberOptions) (entities.MemberPage, error) {
	page := entities.MemberPage{Members: []entities.Membership{}}
	if err := validateID(id); err != nil {
		return page, err
	}
	limit := opts.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 500 {
		limit = 500
	}
	var after *memberCursor
	if opts.Cursor != "" {
		var c memberCursor
		b, err := base64.RawURLEncoding.DecodeString(opts.Cursor)
		if err == nil {
			err = json.Unmarshal(b, &c)
		}
		if err != nil {
			return page, fmt.Errorf("%w: cursor", entities.ErrInvalid)
		}
		after = &c
	}
	const orderBy = `m.position ASC NULLS LAST, m.content_id ASC, coalesce(m.version_id, '') ASC, m.role ASC`
	err := s.read(ctx, func(q Querier) error {
		var exists bool
		if err := q.QueryRow(ctx, fmt.Sprintf(`SELECT EXISTS (SELECT 1 FROM %s g WHERE g.tenant_id = $1 AND g.id = $2 AND %s)`,
			s.table("content_entities"), s.domainPredicate("g")), s.tenant, string(id)).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return ErrNotFound
		}
		args := []any{s.tenant, string(id), limit + 1}
		where := ""
		if after != nil {
			if after.Position == nil {
				args = append(args, after.Content, after.Version, after.Role)
				where = " AND m.position IS NULL AND (m.content_id, coalesce(m.version_id, ''), m.role) > ($4, $5, $6)"
			} else {
				args = append(args, *after.Position, after.Content, after.Version, after.Role)
				where = " AND (m.position IS NULL OR m.position > $4 OR (m.position = $4 AND (m.content_id, coalesce(m.version_id, ''), m.role) > ($5, $6, $7)))"
			}
		}
		rows, err := q.Query(ctx, fmt.Sprintf(`SELECT %s FROM %s m WHERE m.tenant_id = $1 AND m.entity_id = $2%s ORDER BY %s LIMIT $3`,
			membershipColumns, s.table("content_memberships"), where, orderBy), args...)
		if err != nil {
			return err
		}
		page.Members, err = scanMemberships(rows)
		return err
	})
	if err != nil {
		return entities.MemberPage{Members: []entities.Membership{}}, err
	}
	if len(page.Members) > limit {
		page.Members = page.Members[:limit]
		last := page.Members[limit-1]
		c := memberCursor{Position: last.Position, Content: last.ContentID, Version: last.VersionID, Role: last.Role}
		b, _ := json.Marshal(c)
		page.NextCursor = base64.RawURLEncoding.EncodeToString(b)
	}
	return page, nil
}

// Reorder sets the member order of ordered entities: the listed members take
// positions 1..n in list order (every role of a member moves together), the
// others follow in their current order. A listed member the entity lacks is
// ErrNotFound.
// memberOf is a member's identity: a version by its id alone, else its content.
func memberOf(content, version string) entities.MemberRef {
	if version != "" {
		return entities.MemberRef{VersionID: version}
	}
	return entities.MemberRef{ContentID: content}
}

// versionMembers fills each version membership's ContentID from its version:
// a version is named by its id alone. An explicit ContentID must be its
// parent. An unknown or deleted version is ErrNotFound; with skipUnknown an
// unknown one is dropped and a deleted one kept, so its links can be removed.
func (s *Store) versionMembers(ctx context.Context, q Querier, ms []entities.Membership, skipUnknown bool) ([]entities.Membership, error) {
	var vids []string
	for _, m := range ms {
		if m.VersionID != "" {
			if !textValue(m.VersionID) {
				return nil, fmt.Errorf("%w: version id must be valid UTF-8 without NUL", entities.ErrInvalid)
			}
			vids = append(vids, m.VersionID)
		}
	}
	if len(vids) == 0 {
		return ms, nil
	}
	parents := map[string]string{}
	rows, err := q.Query(ctx, fmt.Sprintf(`SELECT id, content_id FROM %s WHERE tenant_id = $1 AND id = ANY($2::text[]) AND ($3 OR state <> 'deleted')`, s.table("content_versions")), s.tenant, vids, skipUnknown)
	if err != nil {
		return nil, err
	}
	var id, content string
	if _, err := pgx.ForEachRow(rows, []any{&id, &content}, func() error { parents[id] = content; return nil }); err != nil {
		return nil, err
	}
	out := make([]entities.Membership, 0, len(ms))
	for _, m := range ms {
		if m.VersionID != "" {
			parent, ok := parents[m.VersionID]
			if !ok && skipUnknown {
				continue
			}
			if !ok || m.ContentID != "" && m.ContentID != parent {
				return nil, fmt.Errorf("%w: version %s", ErrNotFound, m.VersionID)
			}
			m.ContentID = parent
		}
		out = append(out, m)
	}
	return out, nil
}

func (s *Store) Reorder(ctx context.Context, orders []entities.Order) error {
	for _, o := range orders {
		if len(o.Members) > maxMemberships {
			return fmt.Errorf("%w: members: at most %d per order", entities.ErrInvalid, maxMemberships)
		}
	}
	if len(orders) == 0 {
		return nil
	}
	ids := make([]entities.EntityID, len(orders))
	for i, o := range orders {
		ids[i] = o.EntityID
	}
	list, err := uniqueIDs(ids)
	if err != nil {
		return err
	}
	if len(list) != len(orders) {
		return fmt.Errorf("%w: a group is ordered twice", entities.ErrInvalid)
	}
	return s.run(ctx, func(q Querier) error {
		locked, err := s.lock(ctx, q, list)
		if err != nil {
			return err
		}
		for _, g := range locked {
			if !s.cfg.EntityKinds[g.Kind].Ordered {
				return fmt.Errorf("%w: %s groups are not ordered", entities.ErrInvalid, g.Kind)
			}
		}
		var rows []memberRow
		for _, o := range orders {
			res, err := q.Query(ctx, fmt.Sprintf(`SELECT %s FROM %s m WHERE m.tenant_id = $1 AND m.entity_id = $2
 ORDER BY m.position ASC NULLS LAST, m.content_id ASC, coalesce(m.version_id, '') ASC, m.role ASC`, membershipColumns, s.table("content_memberships")), s.tenant, string(o.EntityID))
			if err != nil {
				return err
			}
			current, err := scanMemberships(res)
			if err != nil {
				return err
			}
			rank := map[entities.MemberRef]int{}
			for i, ref := range o.Members {
				if _, dup := rank[memberOf(ref.ContentID, ref.VersionID)]; !dup {
					rank[memberOf(ref.ContentID, ref.VersionID)] = i
				}
			}
			seen := map[entities.MemberRef]bool{}
			for _, m := range current {
				seen[memberOf(m.ContentID, m.VersionID)] = true
			}
			for ref := range rank {
				if !seen[ref] {
					return fmt.Errorf("%w: %s is not a member of %s", ErrNotFound, ref.ContentID+ref.VersionID, o.EntityID)
				}
			}
			sort.SliceStable(current, func(i, j int) bool {
				ri, iok := rank[memberOf(current[i].ContentID, current[i].VersionID)]
				rj, jok := rank[memberOf(current[j].ContentID, current[j].VersionID)]
				switch {
				case iok && jok:
					return ri < rj
				case iok != jok:
					return iok
				}
				return false
			})
			pos := map[entities.MemberRef]int{}
			for _, m := range current {
				ref := memberOf(m.ContentID, m.VersionID)
				p, ok := pos[ref]
				if !ok {
					p = len(pos) + 1
					pos[ref] = p
				}
				r := memberRow{EntityID: string(o.EntityID), ContentID: m.ContentID, Role: m.Role, Position: &p}
				if m.VersionID != "" {
					v := m.VersionID
					r.VersionID = &v
				}
				rows = append(rows, r)
			}
		}
		if len(rows) == 0 {
			return nil
		}
		data, err := json.Marshal(rows)
		if err != nil {
			return err
		}
		_, err = q.Exec(ctx, fmt.Sprintf(`UPDATE %s m SET position = r.position
 FROM jsonb_to_recordset($2::jsonb) AS r(entity_id text, content_id text, version_id text, role text, position int)
 WHERE m.tenant_id = $1 AND m.entity_id = r.entity_id AND m.content_id = r.content_id AND m.version_id IS NOT DISTINCT FROM r.version_id AND m.role = r.role`,
			s.table("content_memberships")), s.tenant, data)
		return err
	})
}
