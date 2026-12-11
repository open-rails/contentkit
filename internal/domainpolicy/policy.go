// Package domainpolicy resolves and applies per-content-kind domain rules.
package domainpolicy

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/contentkit/kinds"
)

const DefaultCacheTTL = 30 * time.Second

type policyEntity struct {
	id       string
	internal bool
	active   bool
}

type cacheKey struct {
	table  string
	tenant string
	refs   string
}

type cacheEntry struct {
	found            map[kinds.EntityRef]policyEntity
	inactiveInternal map[kinds.EntityRef]bool
	until            time.Time
}

type cacheCtxKey struct{}

// Cache holds short-TTL resolved entity lookups for domainpolicy.Resolve,
// keyed by (table, tenant, entity refs) with immediate write invalidation.
type Cache struct {
	ttl     time.Duration
	now     func() time.Time
	mu      sync.RWMutex
	entries map[cacheKey]cacheEntry
}

// NewCache returns a domainpolicy Cache with the given TTL (defaulting to DefaultCacheTTL).
func NewCache(ttl time.Duration) *Cache {
	if ttl <= 0 {
		ttl = DefaultCacheTTL
	}
	return &Cache{ttl: ttl, now: time.Now, entries: map[cacheKey]cacheEntry{}}
}

// WithCache binds c to ctx so domainpolicy.Resolve uses it.
func WithCache(ctx context.Context, c *Cache) context.Context {
	if c == nil {
		return ctx
	}
	return context.WithValue(ctx, cacheCtxKey{}, c)
}

func cacheFrom(ctx context.Context) *Cache {
	if ctx == nil {
		return nil
	}
	c, _ := ctx.Value(cacheCtxKey{}).(*Cache)
	return c
}

// Invalidate drops all cached entries for (table, tenant).
func (c *Cache) Invalidate(table, tenant string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	for k := range c.entries {
		if k.table == table && k.tenant == tenant {
			delete(c.entries, k)
		}
	}
	c.mu.Unlock()
}

type Querier interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

type Policy struct {
	Required        []string
	Blocked         []string
	Toggles         map[string]bool // entity ID to default visibility
	ToggleRefs      map[kinds.EntityRef]string
	MissingRequired bool
	MissingHard     bool
}
type Policies map[string]Policy

// Resolve includes internal entities for policy evaluation, but never puts
// them in Toggles. Missing fixed exclusions fail only their content kind closed.
func Resolve(ctx context.Context, q Querier, table, tenant string, d kinds.Domain, appliesTo []string) (Policies, error) {
	return cacheFrom(ctx).Resolve(ctx, q, table, tenant, d, appliesTo)
}

// Resolve evaluates domain policies using c when non-nil, falling back to a
// direct query when c is nil.
func (c *Cache) Resolve(ctx context.Context, q Querier, table, tenant string, d kinds.Domain, appliesTo []string) (Policies, error) {
	refs := map[kinds.EntityRef]bool{}
	targets := map[string]bool{}
	for _, kind := range appliesTo {
		targets[kind] = true
	}
	for kind, required := range d.RequireEntities {
		targets[kind] = true
		for _, ref := range required {
			refs[ref] = true
		}
	}
	for _, filter := range d.Filters {
		refs[filter.Entity] = true
	}
	var found map[kinds.EntityRef]policyEntity
	var inactiveInternal map[kinds.EntityRef]bool
	if len(refs) > 0 {
		var err error
		found, inactiveInternal, err = c.lookupRefs(ctx, q, table, tenant, refs)
		if err != nil {
			return nil, err
		}
	}
	out := Policies{}
	for kind := range targets {
		p := Policy{Required: []string{}, Blocked: []string{}, Toggles: map[string]bool{}, ToggleRefs: map[kinds.EntityRef]string{}}
		for _, r := range d.RequireEntities[kind] {
			if e, ok := found[r]; ok && e.active {
				p.Required = append(p.Required, e.id)
			} else {
				p.MissingRequired = true
			}
		}
		for _, f := range d.Filters {
			if !slices.Contains(appliesTo, kind) {
				break
			}
			if !f.Visible && inactiveInternal[f.Entity] {
				p.MissingHard = true
				continue
			}
			e, ok := found[f.Entity]
			if !ok || !e.active {
				if !f.Visible && (!f.Toggleable() || e.internal) {
					p.MissingHard = true
				}
				continue
			}
			if f.Toggleable() && !e.internal && !d.Requires(f.Entity) {
				p.Toggles[e.id] = f.Visible
				p.ToggleRefs[f.Entity] = e.id
			} else if !f.Visible {
				p.Blocked = append(p.Blocked, e.id)
			}
		}
		out[kind] = p
	}
	return out, nil
}

func (c *Cache) lookupRefs(ctx context.Context, q Querier, table, tenant string, refs map[kinds.EntityRef]bool) (map[kinds.EntityRef]policyEntity, map[kinds.EntityRef]bool, error) {
	sorted := make([]kinds.EntityRef, 0, len(refs))
	for r := range refs {
		sorted = append(sorted, r)
	}
	slices.SortFunc(sorted, func(a, b kinds.EntityRef) int {
		if a.Kind != b.Kind {
			return strings.Compare(a.Kind, b.Kind)
		}
		return strings.Compare(a.Slug, b.Slug)
	})
	var key cacheKey
	if c != nil {
		var sb strings.Builder
		for i, r := range sorted {
			if i > 0 {
				sb.WriteByte('\x01')
			}
			sb.WriteString(r.Kind)
			sb.WriteByte('\x00')
			sb.WriteString(r.Slug)
		}
		key = cacheKey{table: table, tenant: tenant, refs: sb.String()}
		now := c.now()
		c.mu.RLock()
		e, ok := c.entries[key]
		c.mu.RUnlock()
		if ok && now.Before(e.until) {
			return e.found, e.inactiveInternal, nil
		}
	}
	ks, ss := make([]string, len(sorted)), make([]string, len(sorted))
	for i, r := range sorted {
		ks[i], ss[i] = r.Kind, r.Slug
	}
	rows, err := q.Query(ctx, `SELECT g.kind,g.slug,g.id,g.internal,g.state='active' FROM `+table+` g JOIN unnest($2::text[],$3::text[]) r(kind,slug) ON g.kind=r.kind AND g.slug=r.slug WHERE g.tenant_id=$1 AND g.scope_id='' ORDER BY (g.state='active') DESC,g.internal DESC`, tenant, ks, ss)
	if err != nil {
		return nil, nil, err
	}
	found := map[kinds.EntityRef]policyEntity{}
	inactiveInternal := map[kinds.EntityRef]bool{}
	for rows.Next() {
		var r kinds.EntityRef
		var e policyEntity
		if err := rows.Scan(&r.Kind, &r.Slug, &e.id, &e.internal, &e.active); err != nil {
			rows.Close()
			return nil, nil, err
		}
		if !e.active && e.internal {
			inactiveInternal[r] = true
		}
		if old, ok := found[r]; !ok || !old.active && e.active {
			found[r] = e
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, nil, err
	}
	if c != nil {
		c.mu.Lock()
		if c.entries == nil {
			c.entries = map[cacheKey]cacheEntry{}
		}
		c.entries[key] = cacheEntry{found: found, inactiveInternal: inactiveInternal, until: c.now().Add(c.ttl)}
		c.mu.Unlock()
	}
	return found, inactiveInternal, nil
}

func (p Policies) Allows(kind string, entities []string) bool {
	r, ok := p[kind]
	if !ok {
		return true
	}
	if r.MissingHard || r.MissingRequired {
		return false
	}
	for _, id := range r.Required {
		if !slices.Contains(entities, id) {
			return false
		}
	}
	for _, id := range r.Blocked {
		if slices.Contains(entities, id) {
			return false
		}
	}
	return true
}

// SQL is the hard boundary over a content facet alias. Unconfigured kinds pass.
func (p Policies) SQL(alias, prefix string) (string, pgx.NamedArgs) {
	args := pgx.NamedArgs{}
	if len(p) == 0 {
		return "true", args
	}
	names := make([]string, 0, len(p))
	for kind, rule := range p {
		if rule.MissingHard || rule.MissingRequired || len(rule.Required) > 0 || len(rule.Blocked) > 0 {
			names = append(names, kind)
		}
	}
	if len(names) == 0 {
		return "true", args
	}
	sort.Strings(names)
	args[prefix+"_kinds"] = names
	parts := []string{"NOT (" + alias + ".kind = ANY(@" + prefix + "_kinds::text[]))"}
	for i, kind := range names {
		rule := p[kind]
		key := fmt.Sprintf("%s_%d", prefix, i)
		args[key+"_kind"] = kind
		pred := "false"
		if !rule.MissingHard && !rule.MissingRequired {
			var checks []string
			if len(rule.Required) > 0 {
				args[key+"_required"] = rule.Required
				checks = append(checks, alias+".entity_ids @> @"+key+"_required::text[]")
			}
			if len(rule.Blocked) > 0 {
				args[key+"_blocked"] = rule.Blocked
				checks = append(checks, "NOT ("+alias+".entity_ids && @"+key+"_blocked::text[])")
			}
			pred = strings.Join(checks, " AND ")
		}
		parts = append(parts, "("+alias+".kind = @"+key+"_kind AND ("+pred+"))")
	}
	return "(" + strings.Join(parts, " OR ") + ")", args
}

// HiddenSQL applies optional preferences to the same kind that owns them.
func HiddenSQL(hidden map[string][]string, alias, prefix string) (string, pgx.NamedArgs) {
	args := pgx.NamedArgs{}
	parts := []string{}
	names := make([]string, 0, len(hidden))
	for kind, ids := range hidden {
		if len(ids) > 0 {
			names = append(names, kind)
		}
	}
	sort.Strings(names)
	for i, kind := range names {
		key := fmt.Sprintf("%s_%d", prefix, i)
		args[key+"_kind"], args[key+"_ids"] = kind, hidden[kind]
		parts = append(parts, "("+alias+".kind <> @"+key+"_kind OR NOT ("+alias+".entity_ids && @"+key+"_ids::text[]))")
	}
	if len(parts) == 0 {
		return "true", args
	}
	return "(" + strings.Join(parts, " AND ") + ")", args
}
