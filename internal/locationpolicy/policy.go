// Package locationpolicy applies request-local location exclusions. Rules are
// read from Postgres once per request; only the GeoIP file reader is retained.
package locationpolicy

import (
	"context"
	"net/netip"
	"slices"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/contentkit/content"
	"github.com/open-rails/contentkit/internal/httpapi"
)

const DefaultCacheTTL = 30 * time.Second

type rulesKey struct {
	schema string
	tenant string
	domain string
}

type cachedRule struct {
	ruleID     string
	target     string
	contentIDs []string
	entityIDs  []string
	entry      content.LocationEntry
	prefix     netip.Prefix
	hasPrefix  bool
}

type rulesEntry struct {
	rows  []cachedRule
	until time.Time
}

// Cache holds short-TTL enabled location rules keyed by (schema, tenant, domain),
// evaluating each visitor's IP/location in memory and invalidating immediately
// on local rule or target writes.
type Cache struct {
	ttl     time.Duration
	now     func() time.Time
	mu      sync.RWMutex
	entries map[rulesKey]rulesEntry
}

// NewCache returns a locationpolicy Cache with the given TTL (defaulting to DefaultCacheTTL).
func NewCache(ttl time.Duration) *Cache {
	if ttl <= 0 {
		ttl = DefaultCacheTTL
	}
	return &Cache{ttl: ttl, now: time.Now, entries: map[rulesKey]rulesEntry{}}
}

// Invalidate drops all cached rules for (schema, tenant).
func (c *Cache) Invalidate(schema, tenant string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	for k := range c.entries {
		if k.schema == schema && k.tenant == tenant {
			delete(c.entries, k)
		}
	}
	c.mu.Unlock()
}

// Prime reads the request's rules through c without marking them consulted.
func (c *Cache) Prime(ctx context.Context, q Querier, schema, tenant, domain, ip string) (Block, error) {
	return resolve(ctx, c, q, schema, tenant, domain, ip, false)
}

// Resolve reads the block for a visitor at ip on domain through c.
func (c *Cache) Resolve(ctx context.Context, q Querier, schema, tenant, domain, ip string) (Block, error) {
	return resolve(ctx, c, q, schema, tenant, domain, ip, true)
}

func DomainName(name string) string {
	if name == "" {
		return "main"
	}
	return name
}

type Querier interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

// Block is what the rules matching one visitor exclude. An entity target also
// covers the content its owner entity (a channel) holds.
type Block struct {
	Site       bool
	ContentIDs []string
	EntityIDs  []string
	Matches    []content.LocationRuleMatch
	// Ruled: the domain has enabled rules, so its answers vary by location;
	// SiteRuled: one of them covers the whole site.
	Ruled, SiteRuled bool
}

func (b Block) Empty() bool { return !b.Site && len(b.ContentIDs) == 0 && len(b.EntityIDs) == 0 }

// Allows reports whether content id, in entities and owned by owner ("" for
// none), stays visible.
func (b Block) Allows(id string, entities []string, owner string) bool {
	covered := func(id string) bool { return slices.Contains(b.EntityIDs, id) }
	return !b.Site && !slices.Contains(b.ContentIDs, id) && !slices.ContainsFunc(entities, covered) && (owner == "" || !covered(owner))
}

// SQL is Allows over the content_facets row aliased alias.
func (b Block) SQL(alias, prefix string) (string, pgx.NamedArgs) {
	if b.Site {
		return "false", pgx.NamedArgs{}
	}
	if b.Empty() {
		return "true", pgx.NamedArgs{}
	}
	contents, entities := "@"+prefix+"_content::text[]", "@"+prefix+"_entities::text[]"
	sql := "(NOT (" + alias + ".content_id = ANY(" + contents + ")) AND NOT (" + alias + ".entity_ids && " + entities + ")" +
		" AND (" + alias + ".owner_entity_id IS NULL OR NOT (" + alias + ".owner_entity_id = ANY(" + entities + "))))"
	return sql, pgx.NamedArgs{prefix + "_content": b.ContentIDs, prefix + "_entities": b.EntityIDs}
}

type requestKey struct{}

// request is one request's location state: the visitor's location and the
// rules read for it, shared by every read of the request.
type request struct {
	location content.VisitorLocation
	mu       sync.Mutex
	tenant   string
	domain   string
	block    *Block
	// consulted: a read applied the block, so the answer depends on it.
	consulted bool
}

// WithLocation starts a request's location state for a visitor at l. The
// first Resolve of a domain reads its rules; later ones reuse them.
func WithLocation(ctx context.Context, l content.VisitorLocation) context.Context {
	return context.WithValue(ctx, requestKey{}, &request{location: l})
}

func Location(ctx context.Context) content.VisitorLocation {
	if r, ok := ctx.Value(requestKey{}).(*request); ok {
		return r.location
	}
	return content.VisitorLocation{}
}

// Varies reports whether ctx's answer may depend on the visitor's location:
// the request's domain has a whole-site rule, or a read applied its rules.
func Varies(ctx context.Context) bool {
	r, ok := ctx.Value(requestKey{}).(*request)
	if !ok {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.block != nil && (r.block.SiteRuled || r.consulted && r.block.Ruled)
}

// WithBlock starts a request's location state whose rules for tenant and
// domain were already read as b.
func WithBlock(ctx context.Context, tenant, domain string, b Block) context.Context {
	return context.WithValue(ctx, requestKey{}, &request{location: Location(ctx), tenant: tenant, domain: domain, block: &b})
}

// HasRequest reports whether ctx already carries a per-request location state.
func HasRequest(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	_, ok := ctx.Value(requestKey{}).(*request)
	return ok
}

// Prime reads the request's rules without marking them consulted: the
// engine's site check before a route runs.
func Prime(ctx context.Context, q Querier, schema, tenant, domain, ip string) (Block, error) {
	return resolve(ctx, nil, q, schema, tenant, domain, ip, false)
}

// Match returns the matched entry kind; unknown locations cannot match geography.
func Match(entry content.LocationEntry, ip netip.Addr, l content.VisitorLocation) string {
	switch {
	case entry.Country != "" && l.Country != "" && entry.Country == l.Country:
		return "country"
	case entry.Subdivision != "" && l.Subdivision != "" && entry.Subdivision == l.Subdivision:
		return "subdivision"
	case entry.Network != "" && ip.IsValid():
		if p, err := netip.ParsePrefix(entry.Network); err == nil && p.Contains(ip.Unmap()) {
			return "network"
		}
	}
	return ""
}

func matchCached(r cachedRule, ip netip.Addr, l content.VisitorLocation) string {
	switch {
	case r.entry.Country != "" && l.Country != "" && r.entry.Country == l.Country:
		return "country"
	case r.entry.Subdivision != "" && l.Subdivision != "" && r.entry.Subdivision == l.Subdivision:
		return "subdivision"
	case r.hasPrefix && ip.IsValid() && r.prefix.Contains(ip.Unmap()):
		return "network"
	}
	return ""
}

// Resolve is the block for a visitor at ip on domain, read once per request.
func Resolve(ctx context.Context, q Querier, schema, tenant, domain, ip string) (Block, error) {
	return resolve(ctx, nil, q, schema, tenant, domain, ip, true)
}

func resolve(ctx context.Context, c *Cache, q Querier, schema, tenant, domain, ip string, consult bool) (Block, error) {
	r, ok := ctx.Value(requestKey{}).(*request)
	if !ok {
		return read(ctx, c, q, schema, tenant, domain, ip, content.VisitorLocation{})
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.block == nil || r.tenant != tenant || r.domain != domain {
		b, err := read(ctx, c, q, schema, tenant, domain, ip, r.location)
		if err != nil {
			return b, err
		}
		r.tenant, r.domain, r.block, r.consulted = tenant, domain, &b, false
	}
	r.consulted = r.consulted || consult
	return *r.block, nil
}

// GeoRules reports whether tenant has enabled country or subdivision rules.
func GeoRules(ctx context.Context, q Querier, schema, tenant string) (bool, error) {
	rules := pgx.Identifier{schema, "content_location_rules"}.Sanitize()
	entries := pgx.Identifier{schema, "content_location_rule_entries"}.Sanitize()
	rows, err := q.Query(ctx, `SELECT 1 FROM `+rules+` r
 JOIN `+entries+` e ON e.tenant_id=r.tenant_id AND e.rule_id=r.id
 WHERE r.tenant_id=$1 AND r.enabled AND (e.country<>'' OR e.subdivision<>'')
 LIMIT 1`, tenant)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	return rows.Next(), rows.Err()
}

func read(ctx context.Context, c *Cache, q Querier, schema, tenant, domain, ip string, l content.VisitorLocation) (Block, error) {
	cached, err := loadRules(ctx, c, q, schema, tenant, domain)
	if err != nil {
		return Block{ContentIDs: []string{}, EntityIDs: []string{}, Matches: []content.LocationRuleMatch{}}, err
	}
	if len(cached) == 0 {
		return Block{ContentIDs: []string{}, EntityIDs: []string{}, Matches: []content.LocationRuleMatch{}}, nil
	}
	var addr netip.Addr
	if rs := httpapi.RequestStateFrom(ctx); rs != nil && rs.ClientAddr.IsValid() && ip == rs.ClientIP {
		addr = rs.ClientAddr
	} else if ip != "" {
		addr, _ = netip.ParseAddr(ip)
	}
	return matchRules(cached, addr, l), nil
}

func loadRules(ctx context.Context, c *Cache, q Querier, schema, tenant, domain string) ([]cachedRule, error) {
	key := rulesKey{schema: schema, tenant: tenant, domain: domain}
	if c != nil {
		now := c.now()
		c.mu.RLock()
		e, ok := c.entries[key]
		c.mu.RUnlock()
		if ok && now.Before(e.until) {
			return e.rows, nil
		}
	}
	rules := pgx.Identifier{schema, "content_location_rules"}.Sanitize()
	entries := pgx.Identifier{schema, "content_location_rule_entries"}.Sanitize()
	domains := pgx.Identifier{schema, "content_location_rule_domains"}.Sanitize()
	contents := pgx.Identifier{schema, "content_location_rule_contents"}.Sanitize()
	entities := pgx.Identifier{schema, "content_location_rule_entities"}.Sanitize()
	// A rule whose last target was deleted remains listed but covers nothing.
	rows, err := q.Query(ctx, `SELECT r.id,r.target,coalesce(c.ids,'{}'::text[]),coalesce(t.ids,'{}'::text[]),coalesce(e.country,''),coalesce(e.subdivision,''),coalesce(e.network::text,'')
 FROM `+rules+` r
 JOIN `+domains+` d ON d.tenant_id=r.tenant_id AND d.rule_id=r.id AND d.domain=$2
 JOIN `+entries+` e ON e.tenant_id=r.tenant_id AND e.rule_id=r.id
 LEFT JOIN LATERAL (SELECT array_agg(c.content_id ORDER BY c.content_id) ids FROM `+contents+` c WHERE c.tenant_id=r.tenant_id AND c.rule_id=r.id) c ON true
 LEFT JOIN LATERAL (SELECT array_agg(t.entity_id ORDER BY t.entity_id) ids FROM `+entities+` t WHERE t.tenant_id=r.tenant_id AND t.rule_id=r.id) t ON true
 WHERE r.tenant_id=$1 AND r.enabled AND (r.target='site' OR c.ids IS NOT NULL OR t.ids IS NOT NULL)
 ORDER BY r.id,e.position`, tenant, domain)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []cachedRule
	for rows.Next() {
		var r cachedRule
		if err := rows.Scan(&r.ruleID, &r.target, &r.contentIDs, &r.entityIDs, &r.entry.Country, &r.entry.Subdivision, &r.entry.Network); err != nil {
			return nil, err
		}
		if r.entry.Network != "" {
			if p, err := netip.ParsePrefix(r.entry.Network); err == nil {
				r.prefix, r.hasPrefix = p, true
			}
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if c != nil {
		c.mu.Lock()
		if c.entries == nil {
			c.entries = map[rulesKey]rulesEntry{}
		}
		c.entries[key] = rulesEntry{rows: out, until: c.now().Add(c.ttl)}
		c.mu.Unlock()
	}
	return out, nil
}

func matchRules(rows []cachedRule, addr netip.Addr, l content.VisitorLocation) Block {
	b := Block{ContentIDs: []string{}, EntityIDs: []string{}, Matches: []content.LocationRuleMatch{}}
	var seen map[string]bool
	for _, r := range rows {
		b.Ruled = true
		b.SiteRuled = b.SiteRuled || r.target == "site"
		kind := matchCached(r, addr, l)
		if kind == "" {
			continue
		}
		if seen == nil {
			seen = make(map[string]bool, 4)
		} else if seen[r.ruleID] {
			continue
		}
		seen[r.ruleID] = true
		m := content.LocationRuleMatch{
			RuleID:     r.ruleID,
			Target:     r.target,
			Kind:       kind,
			ContentIDs: slices.Clone(r.contentIDs),
			EntityIDs:  slices.Clone(r.entityIDs),
		}
		b.Matches = append(b.Matches, m)
		switch r.target {
		case "site":
			b.Site = true
		case "content":
			b.ContentIDs = append(b.ContentIDs, r.contentIDs...)
		case "entities":
			b.EntityIDs = append(b.EntityIDs, r.entityIDs...)
		}
	}
	return b
}
