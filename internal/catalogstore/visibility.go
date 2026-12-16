package catalogstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/contentkit/access"
	catalog "github.com/open-rails/contentkit/catalog"
	"github.com/open-rails/contentkit/contentref"
	"github.com/open-rails/contentkit/internal/domainpolicy"
	"github.com/open-rails/contentkit/internal/edition"
	entitlement "github.com/open-rails/contentkit/internal/entitlement"
	"github.com/open-rails/contentkit/internal/gate"
	"github.com/open-rails/contentkit/internal/locationpolicy"
	"github.com/open-rails/contentkit/internal/readerprefs"
	"github.com/open-rails/contentkit/internal/resolve"
	"github.com/open-rails/contentkit/kinds"
)

// Viewer is the one visibility rule (ContentKit #117 spec §4) for one
// request: live content and versions, the site scope, the
// viewer's content filters and entitlements, and the staff, authenticated authors and
// owner-entity editors who see everything. Listed renders it as SQL over
// content_facets for lists and searches; Store.Contents and Resolver decide
// items with it.
type Viewer struct {
	s              *Store
	actor          access.Actor
	domain         kinds.Domain
	language       string
	mode           access.Mode
	now            time.Time
	staff          bool
	staffWrite     bool
	ownRead        ownAccess
	ownReadScoped  bool // true when ownRead.entities was populated via user-first enumeration
	ownWrite       ownAccess
	ownWriteLoaded bool
	management     bool
	export         bool
	meta           bool
	filter         *entitlement.Filter
	policies       domainpolicy.Policies
	locations      locationpolicy.Block
	hidden         map[string][]string
	editorEntities []string
	// prefer is the version a detail read asked for (its ?v=), by id or code.
	prefer string
	// asked are owner entities whose editorship this request already checked.
	asked map[string]bool
}

// Viewer resolves o once per request: the site, staff rights, entitlements
// (one billing read, fail-closed when unavailable), the site's required entities
// and the viewer's content filters (config defaults merged with their own).
func (s *Store) Viewer(ctx context.Context, o catalog.ViewerOptions) (*Viewer, error) {
	return s.newViewer(ctx, o, true)
}

// directViewer resolves a Viewer for direct content reads where optional
// content filters do not apply.
func (s *Store) directViewer(ctx context.Context, o catalog.ViewerOptions) (*Viewer, error) {
	return s.newViewer(ctx, o, false)
}

func (s *Store) newViewer(ctx context.Context, o catalog.ViewerOptions, loadFilters bool) (*Viewer, error) {
	v := &Viewer{s: s, actor: o.Actor, language: o.Language, mode: o.Mode, now: s.now(), management: resolve.EditorRead(ctx)}
	if v.mode == "" {
		v.mode = access.Lock
	}
	if v.mode != access.Lock && v.mode != access.Hide {
		return nil, invalid("mode %q must be lock or hide", o.Mode)
	}
	if v.language != "" {
		if err := s.checkLanguage(v.language); err != nil {
			return nil, err
		}
	}
	v.domain, _ = s.cfg.DomainFor(o.Host)
	root, err := s.viewerRootRights(ctx, o.Actor)
	if err != nil {
		// A read shows what the rule shows anyone; staff extras wait.
		s.log.WarnContext(ctx, "catalog: staff check failed; reading as a non-staff viewer", "err", err)
	}
	v.staff = root.staff.view || root.staff.write
	v.staffWrite = root.staff.write
	if !v.staff {
		if loadFilters {
			v.ownRead, err = s.ownAccess(ctx, o.Actor, false)
			if err != nil {
				s.log.WarnContext(ctx, "catalog: own-read authority unavailable", "err", err)
				v.ownRead = ownAccess{}
			}
			v.ownReadScoped = true
		} else {
			// Direct reads use target-first channel checks in decide() instead of
			// enumerating every channel in the tenant up front.
			v.ownRead = ownAccess{app: root.ownEdit || root.ownCreate}
			v.ownWrite = ownAccess{app: root.ownEdit}
		}
		f, err := s.accessG.Filter(ctx, o.Actor)
		if err != nil && !errors.Is(err, entitlement.ErrUnavailable) {
			return nil, err
		}
		v.filter = f
	} else if !v.staffWrite && !loadFilters {
		v.ownWrite = ownAccess{app: root.ownEdit}
	}
	v.policies, err = s.domainCache.Resolve(ctx, s.reader(ctx), s.t.entities, s.tenant, v.domain, s.cfg.ContentFilters.AppliesTo)
	if err != nil {
		return nil, err
	}
	// Management lifts location rules only for the item's editors, so every
	// viewer's rules are read.
	v.locations, err = s.locationCache.Resolve(ctx, s.reader(ctx), s.schema, s.tenant, locationpolicy.DomainName(v.domain.Name), o.Actor.IP)
	if err != nil {
		return nil, err
	}
	if loadFilters {
		if v.hidden, err = s.hiddenFilters(ctx, o.Actor, v.policies, o.Requested); err != nil {
			return nil, err
		}
	} else {
		v.hidden = map[string][]string{}
	}
	v.editorEntities = []string{}
	if len(o.EditorEntities) > 0 && !v.staff {
		got := s.readEditors(ctx, o.Actor, o.EditorEntities)
		v.asked = map[string]bool{}
		for _, g := range o.EditorEntities {
			if v.asked[g] = got[g]; got[g] {
				v.editorEntities = append(v.editorEntities, g)
			}
		}
		slices.Sort(v.editorEntities)
	}
	return v, nil
}

func (v *Viewer) loadOwnWrite(ctx context.Context) ownAccess {
	if v.staffWrite || v.ownWriteLoaded {
		return v.ownWrite
	}
	v.ownWriteLoaded = true
	own, err := v.s.ownAccess(ctx, v.actor, true)
	if err != nil {
		v.s.log.WarnContext(ctx, "catalog: own-edit authority unavailable", "err", err)
		return ownAccess{}
	}
	v.ownWrite = own
	return own
}

// hiddenFilters are the optional entity filters a viewer hides, by content
// kind: each toggle's default merged with the account's overrides, or a
// signed-out visitor's browser choices. Requested entities are never hidden.
func (s *Store) hiddenFilters(ctx context.Context, actor access.Actor, policies domainpolicy.Policies, requested []string) (map[string][]string, error) {
	allowed := map[string]bool{}
	for _, p := range policies {
		for id := range p.Toggles {
			allowed[id] = true
		}
	}
	values := map[string]string{}
	if actor.Member() {
		if len(allowed) > 0 {
			var raw []byte
			err := s.reader(ctx).QueryRow(ctx, `SELECT overrides FROM `+s.t.prefs+` WHERE tenant_id=$1 AND user_id=$2`, s.tenant, actor.AccountID).Scan(&raw)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return nil, err
			}
			if len(raw) > 0 {
				if err := json.Unmarshal(raw, &values); err != nil {
					return nil, err
				}
			}
		}
	} else if actor.Anonymous {
		choices, err := readerprefs.Overrides(ctx, allowed)
		if err != nil {
			return nil, invalid("%s", err)
		}
		for key, value := range choices {
			values[key] = value
		}
	}
	hidden := map[string][]string{}
	for kind, p := range policies {
		for id, defaultVisible := range p.Toggles {
			visible, overridden := readerprefs.Stored(values, id)
			if !overridden {
				visible = defaultVisible
			}
			if !visible && !slices.Contains(requested, id) {
				hidden[kind] = append(hidden[kind], id)
			}
		}
	}
	return hidden, nil
}

// HiddenEntities are the entities a request's content filters hide on its
// host: what public entity listings leave out.
func (s *Store) HiddenEntities(ctx context.Context, actor access.Actor, host string) ([]string, error) {
	domain, _ := s.cfg.DomainFor(host)
	policies, err := s.domainCache.Resolve(ctx, s.reader(ctx), s.t.entities, s.tenant, domain, s.cfg.ContentFilters.AppliesTo)
	if err != nil {
		return nil, err
	}
	hidden, err := s.hiddenFilters(ctx, actor, policies, nil)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, ids := range hidden {
		for _, id := range ids {
			if !slices.Contains(out, id) {
				out = append(out, id)
			}
		}
	}
	slices.Sort(out)
	return out, nil
}

// DomainVisibility is the domain and reader-preference entity policy resolved
// for one viewer on one host, without location rules.
type DomainVisibility struct {
	Domain            string
	RequiredEntityIDs []string
	ExcludedEntityIDs []string
}

// DomainVisibility resolves a domain's required entities, fixed/internal hides,
// and optional reader toggle hides for actor on host. Missing required or fixed
// exclusion entities fail closed with an error.
func (s *Store) DomainVisibility(ctx context.Context, actor access.Actor, host string) (DomainVisibility, error) {
	domain, _ := s.cfg.DomainFor(host)
	domainName := locationpolicy.DomainName(domain.Name)
	policies, err := s.domainCache.Resolve(ctx, s.reader(ctx), s.t.entities, s.tenant, domain, s.cfg.ContentFilters.AppliesTo)
	if err != nil {
		return DomainVisibility{}, err
	}
	var required, excluded []string
	for kind, p := range policies {
		if p.MissingRequired || p.MissingHard {
			return DomainVisibility{}, fmt.Errorf("catalog: domain %q policy for kind %q has unresolved required or fixed exclusion entity", domainName, kind)
		}
		required = append(required, p.Required...)
		excluded = append(excluded, p.Blocked...)
	}
	hidden, err := s.hiddenFilters(ctx, actor, policies, nil)
	if err != nil {
		return DomainVisibility{}, err
	}
	for _, ids := range hidden {
		excluded = append(excluded, ids...)
	}
	return DomainVisibility{
		Domain:            domainName,
		RequiredEntityIDs: sortedUnique(required),
		ExcludedEntityIDs: sortedUnique(excluded),
	}, nil
}

// editable reports an owner entity the request already knows the viewer
// edits (ViewerOptions.EditorEntities).
func (v *Viewer) editable(entity string) bool { return slices.Contains(v.editorEntities, entity) }

// Editors reports, per owner entity, whether the viewer edits its content and
// so opens it: staff edit every entity's; anyone else is asked once per entity
// per request, and a failed check reads as not an editor.
func (v *Viewer) Editors(ctx context.Context, entities []string) map[string]bool {
	out := map[string]bool{}
	var ask []string
	for _, g := range entities {
		switch {
		case g == "":
		case v.staffWrite || v.editable(g):
			out[g] = true
		case v.asked != nil && v.asked[g]:
			out[g] = true
		case v.asked != nil && hasKey(v.asked, g):
		case !slices.Contains(ask, g):
			ask = append(ask, g)
		}
	}
	if len(ask) == 0 || v.actor.Anonymous || v.actor.ID == "" {
		return out
	}
	got := v.s.readEditors(ctx, v.actor, ask)
	if v.asked == nil {
		v.asked = map[string]bool{}
	}
	for _, g := range ask {
		v.asked[g], out[g] = got[g], got[g]
	}
	return out
}

func hasKey(m map[string]bool, k string) bool {
	_, ok := m[k]
	return ok
}

// CanPostToChannel checks current destination posting authority. It grants no
// authority over an original referenced by a repost.
func (v *Viewer) CanPostToChannel(ctx context.Context, id string) (bool, error) {
	if v.staffWrite {
		return true, nil
	}
	got, err := v.s.entityAllowed(ctx, v.s.pool, v.actor, []string{id}, true)
	return got[id], err
}

// Staff reports a viewer holding root:content:view-restricted or
// root:content:write: they see everything inside the domain boundary.
func (v *Viewer) Staff() bool { return v.staff }

// OwnRead returns the viewer's own-content read authority (app-level and
// channel-level), matching the rule used by Listed and decide.
func (v *Viewer) OwnRead() (app bool, channels []string) {
	if v.ownRead.entities == nil {
		return v.ownRead.app, []string{}
	}
	return v.ownRead.app, slices.Clone(v.ownRead.entities)
}

// OwnAuthorSQL returns the SQL predicate matching content_items rows aliased
// alias that were created by userParam with own-content read authority.
func (v *Viewer) OwnAuthorSQL(alias, userParam, appParam, channelsParam string) string {
	return ownAuthorSQL(alias, userParam, appParam, channelsParam)
}

// SettledItem describes one version whose access verdict Settle computes.
type SettledItem struct {
	VersionID   string
	Rule        access.Rule
	OwnerEntity string
	OwnRead     bool
}

// SettledAccess is the settled and internal-entity-redacted public access
// verdict for one SettledItem.
type SettledAccess struct {
	Decision catalog.Decision
	Level    access.Level
	Tiers    []string
}

// Settle computes access decisions for items using the same authority rules
// and internal-entity redaction as catalog direct reads. Staff, own-read
// authors, and already-known channel editors short-circuit without firing
// entitlement Gate RPCs.
func (v *Viewer) Settle(ctx context.Context, items []SettledItem) ([]SettledAccess, error) {
	out := make([]SettledAccess, len(items))
	if len(items) == 0 {
		return out, nil
	}
	now := v.now
	var toDecide []access.Item
	var decideIdx []int
	for i, it := range items {
		out[i].Level = access.Public
		if !it.Rule.Free(now) {
			out[i].Level, out[i].Tiers = it.Rule.Level, it.Rule.AudienceTiers(now)
		}
		if v.staff || it.OwnRead || v.editable(it.OwnerEntity) {
			out[i].Decision = catalog.Decision{Allowed: true}
			continue
		}
		toDecide = append(toDecide, access.Item{Version: it.VersionID, Rule: it.Rule})
		decideIdx = append(decideIdx, i)
	}
	if len(toDecide) > 0 {
		ds, err := v.gateDecide(ctx, toDecide)
		if err != nil {
			return nil, err
		}
		var lockedOwners []string
		for j, d := range ds {
			i := decideIdx[j]
			out[i].Decision = decision(d)
			if !d.Allowed {
				if owner := items[i].OwnerEntity; owner != "" && !slices.Contains(lockedOwners, owner) {
					lockedOwners = append(lockedOwners, owner)
				}
			}
		}
		if len(lockedOwners) > 0 {
			editors := v.Editors(ctx, lockedOwners)
			for _, i := range decideIdx {
				if !out[i].Decision.Allowed && editors[items[i].OwnerEntity] {
					out[i].Decision = catalog.Decision{Allowed: true}
				}
			}
		}
	}
	var ids []string
	add := func(id string) {
		if id != "" {
			ids = append(ids, id)
		}
	}
	for i, it := range items {
		if it.Rule.ChannelID != "" && (out[i].Level == access.ChannelLevel || out[i].Level == access.ChannelPPV) {
			add(it.Rule.ChannelID)
		}
		if !out[i].Decision.Allowed {
			collectDecisionEntityIDs(out[i].Decision, add)
		}
	}
	internal, err := v.s.internalEntities(ctx, ids)
	if err != nil {
		return nil, err
	}
	if len(internal) > 0 {
		for i, it := range items {
			if internal[it.Rule.ChannelID] && (out[i].Level == access.ChannelLevel || out[i].Level == access.ChannelPPV) {
				out[i].Level = access.PPV
			}
			if !out[i].Decision.Allowed {
				redactDecision(&out[i].Decision, internal)
			}
		}
	}
	return out, nil
}

// KnownEditors returns the sorted owner entity IDs this request already knows
// the viewer edits (without issuing any external check).
func (v *Viewer) KnownEditors() []string {
	out := slices.Clone(v.editorEntities)
	for g, ok := range v.asked {
		if ok && !slices.Contains(out, g) {
			out = append(out, g)
		}
	}
	slices.Sort(out)
	if out == nil {
		return []string{}
	}
	return out
}

// HiddenContentFilters copies the optional, public entity filters currently
// hidden by this viewer, by content kind. Required, fixed and internal rules
// are domain policy, never optional filters.
func (v *Viewer) HiddenContentFilters() map[string][]string {
	out := make(map[string][]string, len(v.hidden))
	for kind, ids := range v.hidden {
		out[kind] = slices.Clone(ids)
		slices.Sort(out[kind])
	}
	return out
}

// WithoutContentFilters returns a request-local viewer with only optional
// entity preferences relaxed. The domain, entitlements, language, access mode
// and captured clock remain the original request's. It never relaxes required,
// fixed or internal domain policy.
func (v *Viewer) WithoutContentFilters() *Viewer {
	out := *v
	out.hidden = nil
	out.asked = maps.Clone(v.asked)
	return &out
}

// Listed is a boolean SQL predicate over the content_facets row aliased
// alias: the versions the viewer's listing shows. A list shows one card per
// content item among its rows. In Hide mode,
// rows a truncated keyspace may unlock are admitted as candidates: decide
// them with Contents before showing. Args are pgx
// named args prefixed cv_ and access_.
func (v *Viewer) Listed(alias string) (string, pgx.NamedArgs) { return v.listed(alias, true) }

// Shown is Listed in every language: the versions a content's page offers
// the viewer, among which its language's default edition opens. Its args are
// Listed's.
func (v *Viewer) Shown(alias string) (string, pgx.NamedArgs) { return v.listed(alias, false) }

func (v *Viewer) listed(alias string, language bool) (string, pgx.NamedArgs) {
	f := func(col string) string { return alias + "." + col }
	args := pgx.NamedArgs{"cv_now": v.now, "cv_language": v.language, "cv_user": viewerID(v.actor), "cv_editors": v.editorEntities,
		"cv_own_app": v.ownRead.app, "cv_own_channels": v.ownRead.entities}
	live := edition.Open(alias, "@cv_now::timestamptz")
	scope, scopeArgs := v.policies.SQL(alias, "cv_domain")
	location, locationArgs := v.locations.SQL(alias, "cv_location")
	for k, a := range locationArgs {
		args[k] = a
	}
	for k, a := range scopeArgs {
		args[k] = a
	}
	soft, softArgs := domainpolicy.HiddenSQL(v.hidden, alias, "cv_hidden")
	for k, a := range softArgs {
		args[k] = a
	}
	// Public lists (Listed) leave deleted versions out for everyone; staff find
	// them in management, and a content page (Shown) still offers them to its
	// editors.
	kept := ""
	if language {
		kept = "NOT " + f("deleted")
	}
	if v.staff {
		if v.management {
			return scope, args
		}
		return joinAnd(scope, location, soft, v.channelReady(alias), kept), args
	}
	langPred := ""
	if language && v.language != "" {
		langPred = "@cv_language = ANY(" + f("languages") + ")"
	}
	opensPred := ""
	if v.mode == access.Hide {
		opens, accessArgs, err := v.filter.SQL(alias, access.Hide)
		if err != nil {
			// alias is the caller's constant; a bad one lists nothing.
			opens, accessArgs = "false", nil
		}
		for k, a := range accessArgs {
			args[k] = a
		}
		opensPred = opens
	}
	// When the viewer has no channel-editor or own-content read authority,
	// privileged is statically false. Omitting it exposes top-level
	// NOT f.deleted AND f.released so Postgres matches live partial indexes
	// even under generic plans.
	if !v.hasPrivileged() {
		return joinAnd("NOT "+f("deleted"), live, scope, location, soft, opensPred, langPred, v.channelReady(alias)), args
	}
	publicDeleted := ""
	if !language {
		publicDeleted = "NOT " + f("deleted")
	}
	publicLoc := ""
	outerLoc := location
	if v.management {
		publicLoc = location
		outerLoc = ""
	}
	public := joinAnd(publicDeleted, live, publicLoc, soft, opensPred, langPred)
	privileged := v.privileged(alias)
	return joinAnd(scope, outerLoc, v.channelReady(alias), kept, "("+public+" OR "+privileged+")"), args
}

func joinAnd(parts ...string) string {
	var out []string
	for _, p := range parts {
		if p == "" || p == "true" {
			continue
		}
		out = append(out, p)
	}
	if len(out) == 0 {
		return "true"
	}
	if len(out) == 1 {
		return out[0]
	}
	return "(" + strings.Join(out, " AND ") + ")"
}

// hasPrivileged reports whether privileged(alias) can match any row for this viewer.
func (v *Viewer) hasPrivileged() bool {
	if len(v.editorEntities) > 0 {
		return true
	}
	return viewerID(v.actor) != "" && (v.ownRead.app || len(v.ownRead.entities) > 0)
}

// channelReady keeps incomplete or withdrawn authoring homes out of public
// readers and discovery. A deleted channel's deleted rows still reach their
// editors; this predicate alone never grants access. Explicit staff management
// still inspects pending records.
func (v *Viewer) channelReady(alias string) string {
	return "(" + alias + ".owner_entity_id IS NULL OR EXISTS(SELECT 1 FROM " + v.s.t.entities + " source_channel WHERE source_channel.tenant_id=" + alias + ".tenant_id AND source_channel.id=" + alias + ".owner_entity_id AND source_channel.kind='channel' AND ((source_channel.state='active' AND source_channel.auth_scope IS NOT NULL) OR (source_channel.state='deleted' AND " + alias + ".deleted))))"
}

// privileged is the SQL test, over Listed's args, of a row whose channel the
// viewer edits or whose content they created.
func (v *Viewer) privileged(alias string) string {
	return "(" + alias + ".owner_entity_id = ANY(@cv_editors::text[]) OR (@cv_user <> '' AND EXISTS (SELECT 1 FROM " + v.s.t.items +
		" authored WHERE authored.tenant_id = " + alias + ".tenant_id AND authored.id = " + alias + ".content_id AND " +
		ownAuthorSQL("authored", "@cv_user", "@cv_own_app", "@cv_own_channels") + ")))"
}

// Indexable is a boolean SQL predicate over the content_facets row aliased
// alias: the versions a site lists to anyone, as its sitemaps name them:
// live, not deleted, playable and in the viewer's site scope.
// Access, the language and a reader's content filters do not apply. Args are
// pgx named args prefixed ci_.
func (v *Viewer) Indexable(alias string) (string, pgx.NamedArgs) {
	scope, args := v.policies.SQL(alias, "ci_domain")
	location, locationArgs := v.locations.SQL(alias, "ci_location")
	scope = "(" + scope + " AND " + location + ")"
	for k, a := range locationArgs {
		args[k] = a
	}
	args["ci_now"] = v.now
	return "(NOT " + alias + ".deleted AND " + edition.Open(alias, "@ci_now::timestamptz") + " AND " + scope + " AND " + v.channelReady(alias) + ")", args
}

// facetRow is one version as the visibility rule reads it.
type facetRow struct {
	contentID, versionID, kind string
	released                   bool
	liveFrom                   *time.Time
	// deleted is the version's own deletion; contentDeleted its content's.
	deleted, contentDeleted bool
	languages               []string
	rule                    access.Rule
	restrictions, entityIDs []string
	ownerEntity             string
	position                int
}

// live: released, from live_from or since an unknown time.
func (v *Viewer) live(r facetRow) bool {
	return r.released && (r.liveFrom == nil || !r.liveFrom.After(v.now))
}

// inScope: the site's domain policy and location rules admit r. Only an
// editor's management read looks past it.
func (v *Viewer) inScope(r facetRow) bool {
	return v.locations.Allows(r.contentID, r.entityIDs, r.ownerEntity) && v.policies.Allows(r.kind, r.entityIDs)
}

// itemView is the rule's verdict on one content item for the viewer.
type itemView struct {
	found, visible, editor, readRestricted bool
	// versions are the visible versions in position order, each with its
	// access decision.
	versions  []facetRow
	decisions map[string]catalog.Decision
}

// decide applies the rule to content items for direct reads: an editor (staff,
// creator, owner-entity editor) sees everything; anyone else, a buyer
// included, sees only the live, undeleted versions of live content in the
// site's scope. Optional content filters do not apply to direct reads. With
// every, each item's owner entity is asked for editorship (a detail page);
// else only those of items the rule does not show whole or open.
func (v *Viewer) decide(ctx context.Context, ids []string, every bool) (map[string]*itemView, error) {
	s := v.s
	out := map[string]*itemView{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := s.reader(ctx).Query(ctx, `SELECT f.content_id, f.version_id, f.kind, f.released, f.live_from, c.state = 'deleted', ver.state = 'deleted',
 f.languages, c.access, CASE WHEN ver.released THEN ver.released_access ELSE ver.access END, f.restrictions, f.entity_ids, coalesce(f.owner_entity_id, ''), f.position,
 (coalesce(c.created_by, '') = $3 AND $3 <> '')
 FROM `+s.t.facets+` f JOIN `+s.t.items+` c ON c.tenant_id = f.tenant_id AND c.id = f.content_id
 JOIN `+s.t.versions+` ver ON ver.tenant_id = f.tenant_id AND ver.id = f.version_id
 WHERE f.tenant_id = $1 AND f.content_id = ANY($2) AND ($4 OR `+v.channelReady("f")+`)
 ORDER BY f.content_id, f.position, f.version_id`, s.tenant, ids, viewerID(v.actor), v.management && v.staff)
	if err != nil {
		return nil, err
	}
	byID := map[string][]facetRow{}
	creator := map[string]bool{}
	for rows.Next() {
		var r facetRow
		var isCreator bool
		var crule, vrule []byte
		if err := rows.Scan(&r.contentID, &r.versionID, &r.kind, &r.released, &r.liveFrom, &r.contentDeleted, &r.deleted, &r.languages,
			&crule, &vrule, &r.restrictions, &r.entityIDs, &r.ownerEntity, &r.position, &isCreator); err != nil {
			rows.Close()
			return nil, err
		}
		if r.rule, err = effectiveRule(crule, vrule); err != nil {
			rows.Close()
			return nil, fmt.Errorf("catalog: version %s: %w", r.versionID, err)
		}
		if !v.management && !v.locations.Allows(r.contentID, r.entityIDs, r.ownerEntity) {
			continue
		}
		r.rule = r.rule.Previewed(s.cfg.Kinds[r.kind])
		byID[r.contentID] = append(byID[r.contentID], r)
		creator[r.contentID] = creator[r.contentID] || isCreator
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Target-first own-content channel checks for direct reads: only check
	// channels of items the viewer actually authored instead of scanning every
	// channel in the tenant.
	var ownReadCh, ownWriteCh map[string]bool
	if !v.staffWrite && !v.ownReadScoped && v.actor.Member() {
		var authoredChannels []string
		for id, rs := range byID {
			if creator[id] && rs[0].ownerEntity != "" && !slices.Contains(authoredChannels, rs[0].ownerEntity) {
				authoredChannels = append(authoredChannels, rs[0].ownerEntity)
			}
		}
		if len(authoredChannels) > 0 {
			var err error
			if ownReadCh, err = s.entityOwnAllowed(ctx, s.pool, v.actor, authoredChannels, false); err != nil {
				s.log.WarnContext(ctx, "catalog: own-read channel authority unavailable", "err", err)
				ownReadCh = nil
			}
			if ownWriteCh, err = s.entityOwnAllowed(ctx, s.pool, v.actor, authoredChannels, true); err != nil {
				s.log.WarnContext(ctx, "catalog: own-edit channel authority unavailable", "err", err)
				ownWriteCh = nil
			}
		}
	}
	// Live versions are decided by their rule.
	personal := func(id string, write bool) bool {
		if !creator[id] {
			return false
		}
		ch := byID[id][0].ownerEntity
		if !v.ownReadScoped {
			if ch == "" {
				if write {
					return v.ownWrite.app
				}
				return v.ownRead.app
			}
			if write {
				return ownWriteCh[ch]
			}
			return ownReadCh[ch]
		}
		if write {
			return v.loadOwnWrite(ctx).allows(ch)
		}
		return v.ownRead.allows(ch)
	}
	known := func(id string) bool { return v.staff || personal(id, false) || v.editable(byID[id][0].ownerEntity) }
	var live []facetRow
	for id, rs := range byID {
		if known(id) {
			continue
		}
		for _, r := range rs {
			if v.live(r) && v.inScope(r) && !r.deleted && !r.contentDeleted {
				live = append(live, r)
			}
		}
	}
	items := make([]access.Item, 0, len(live))
	for _, r := range live {
		items = append(items, access.Item{Version: r.versionID, Rule: r.rule})
	}
	ds, err := v.gateDecide(ctx, items)
	if err != nil {
		return nil, err
	}
	shown := map[string][]facetRow{}
	decisions := map[string]catalog.Decision{}
	locked := map[string]bool{}
	for i, r := range live {
		if !ds[i].Allowed {
			locked[r.contentID] = true
		}
		shown[r.contentID] = append(shown[r.contentID], r)
		decisions[r.versionID] = decision(ds[i])
	}
	// Owner-entity editorship is asked once per owner entity: unless every,
	// only of items the rule does not show whole (drafts, scheduled, deleted,
	// held, out of the site's scope) or leaves a version locked, so an editor
	// is never offered a version of their entity's.
	var entities []string
	for id, rs := range byID {
		g := rs[0].ownerEntity
		if g == "" || known(id) || slices.Contains(entities, g) {
			continue
		}
		if every || locked[id] || len(shown[id]) == 0 || slices.ContainsFunc(rs, func(r facetRow) bool { return !v.live(r) || !v.inScope(r) || r.deleted || r.contentDeleted }) {
			entities = append(entities, g)
		}
	}
	editors := v.Editors(ctx, entities)
	for id, rs := range byID {
		iv := &itemView{found: true, decisions: map[string]catalog.Decision{}}
		out[id] = iv
		iv.editor = v.staffWrite || personal(id, true) || v.editable(rs[0].ownerEntity) || editors[rs[0].ownerEntity]
		iv.readRestricted = known(id) || editors[rs[0].ownerEntity]
		if iv.readRestricted {
			for _, r := range rs {
				if !v.management && !v.inScope(r) {
					continue
				}
				iv.versions = append(iv.versions, r)
				iv.decisions[r.versionID] = catalog.Decision{Allowed: true}
			}
			continue
		}
		iv.versions = shown[id]
		for _, r := range iv.versions {
			iv.decisions[r.versionID] = decisions[r.versionID]
		}
	}
	for _, iv := range out {
		iv.visible = len(iv.versions) > 0
		slices.SortFunc(iv.versions, func(a, b facetRow) int {
			if a.position != b.position {
				return a.position - b.position
			}
			return strings.Compare(a.versionID, b.versionID)
		})
	}
	return out, nil
}

// gateDecide decides items through the Gate. A failed billing read denies
// (Unknown) without failing the read.
func (v *Viewer) gateDecide(ctx context.Context, items []access.Item) ([]entitlement.Decision, error) {
	if len(items) == 0 {
		return nil, nil
	}
	ds, err := v.s.accessG.Decide(ctx, v.actor, items)
	if err != nil && ds != nil && errors.Is(err, entitlement.ErrUnavailable) {
		return ds, nil
	}
	return ds, err
}

func decision(d entitlement.Decision) catalog.Decision {
	out := catalog.Decision{Allowed: d.Allowed, Unknown: d.Unknown, Preview: d.Preview, Releases: d.Releases}
	for _, k := range d.Sell {
		out.Sell = append(out.Sell, k.String())
	}
	if d.Requires != nil {
		out.Requires = d.Requires.String()
	}
	return out
}

// directViews decides content items for actor on the request's site (the
// host the route gate bound to ctx; the first site outside a request).
func (s *Store) directViews(ctx context.Context, actor access.Actor, ids []string) (map[string]*itemView, error) {
	if len(ids) == 0 {
		return map[string]*itemView{}, nil
	}
	v, err := s.directViewer(ctx, catalog.ViewerOptions{Actor: actor, Host: gate.Domain(ctx)})
	if err != nil {
		return nil, err
	}
	v.management = resolve.EditorRead(ctx)
	return v.decide(ctx, ids, false)
}

// Resolver is the resolve.Resolver of content items for media
// (media/versions) and interactions: a content reference (kind, content) or
// one of its versions is visible by the rule for direct reads (live and not
// deleted, or edited by the viewer), accessible when the
// viewer opens it (a content reference: any of its visible versions), with
// staff, authenticated authors and owner-entity editors as Editor and the author as
// Owner. A reference it omits is unseen.
func (s *Store) Resolver() resolve.Resolver { return resolver{s} }

type resolver struct{ s *Store }

func (r resolver) Resolve(ctx context.Context, refs []contentref.ContentRef, actor access.Actor) (map[contentref.ContentKey]resolve.Resolution, error) {
	s := r.s
	out := map[contentref.ContentKey]resolve.Resolution{}
	var ids []string
	for _, ref := range refs {
		if _, ok := s.cfg.Kinds[ref.ContentKind]; ok && ref.TenantID == s.tenant && !slices.Contains(ids, ref.ContentID) {
			ids = append(ids, ref.ContentID)
		}
	}
	views, err := s.directViews(ctx, actor, ids)
	if err != nil || len(views) == 0 {
		return out, err
	}
	owners, err := s.owners(ctx, ids)
	if err != nil {
		return nil, err
	}
	for _, ref := range refs {
		iv := views[ref.ContentID]
		if ref.TenantID != s.tenant || iv == nil || !iv.visible || len(iv.versions) == 0 || iv.versions[0].kind != ref.ContentKind {
			continue
		}
		o := owners[ref.ContentID]
		res := resolve.Resolution{Ref: ref, Editor: iv.editor, ReadRestricted: iv.readRestricted, Owner: o.creator, Comments: o.comments, Channel: o.entity}
		for _, ver := range iv.versions {
			if want := ref.Version(); want == "" || ver.versionID == want {
				res.Visible = true
				res.Accessible = res.Accessible || iv.decisions[ver.versionID].Allowed
			}
		}
		if res.Visible {
			out[ref.Key()] = res
		}
	}
	return out, nil
}

// ownership is a content item's authenticated author, comments setting and active
// user-owned owner entity.
type ownership struct {
	creator, comments string
	entity            *resolve.Channel
}

func (s *Store) owners(ctx context.Context, ids []string) (map[string]ownership, error) {
	rows, err := s.reader(ctx).Query(ctx, `SELECT c.id, c.comments, CASE WHEN c.owner_entity_id IS NULL THEN coalesce(c.created_by, '') ELSE '' END, coalesce(g.id, ''), coalesce(g.kind, ''), coalesce(g.owner_user_id, ''), coalesce(g.auth_scope, '')
 FROM `+s.t.items+` c LEFT JOIN `+s.t.entities+` g ON g.tenant_id = c.tenant_id AND g.id = c.owner_entity_id AND g.state = 'active'
 WHERE c.tenant_id = $1 AND c.id = ANY($2)`, s.tenant, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]ownership{}
	for rows.Next() {
		var id string
		var o ownership
		var g resolve.Channel
		if err := rows.Scan(&id, &o.comments, &o.creator, &g.ID, &g.Kind, &g.Owner, &g.Scope); err != nil {
			return nil, err
		}
		if g.ID != "" && g.Kind == "channel" {
			if g.Scope == "" {
				// Keep the channel ban boundary while refusing the owner fallback.
				g.Owner = ""
			}
			o.entity = &g
		}
		out[id] = o
	}
	return out, rows.Err()
}
