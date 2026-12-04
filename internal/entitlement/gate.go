package entitlement

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"time"

	access "github.com/open-rails/contentkit/access"
	"github.com/open-rails/contentkit/kinds"
)

// ErrUnavailable wraps a failed billing read. The result it comes with is the
// fail-closed one: only free rules and claimed tiers open, nothing is offered.
var ErrUnavailable = errors.New("access: entitlements unavailable")

// GateConfig configures a Gate from the engine's config.
type GateConfig struct {
	// Tenant is the tenant of every key: [a-z0-9_-]{1,64}.
	Tenant string
	// Kinds supplies the configured tiers, the only bare keys ContentKit
	// interprets, and the token claims answering them without a billing read.
	Kinds kinds.Config
	// Billing answers held keys; nil holds none for anyone, so only free
	// rules and claimed tiers open.
	Billing access.Billing
	Logger  *slog.Logger
	// Now is the application clock used for audience-release decisions.
	// Nil uses time.Now, matching ordinary production behavior.
	Now func() time.Time
}

// Gate decides access to versions from one billing read per viewer and
// request (see WithMemo).
type Gate struct {
	billing   access.Billing
	tenant    string
	tiers     []string
	tierSet   map[string]bool
	claimable map[string]bool
	prefixes  []string
	log       *slog.Logger
	anon      *Filter
	now       func() time.Time
}

// NewGate validates c.
func NewGate(c GateConfig) (*Gate, error) {
	if !access.ValidTenant(c.Tenant) {
		return nil, fmt.Errorf("access: GateConfig.Tenant %q must match [a-z0-9_-]{1,64}", c.Tenant)
	}
	g := &Gate{billing: c.Billing, tenant: c.Tenant, tierSet: map[string]bool{}, claimable: map[string]bool{},
		prefixes: []string{access.ContentPrefix(c.Tenant), access.ChannelPrefix(c.Tenant)}, log: c.Logger, now: c.Now}
	if g.now == nil {
		g.now = time.Now
	}
	if g.log == nil {
		g.log = slog.Default()
	}
	for _, t := range c.Kinds.Tiers {
		if !validTier(t) || g.tierSet[t] {
			return nil, fmt.Errorf("access: tier %q is invalid or repeated", t)
		}
		g.tierSet[t] = true
		g.tiers = append(g.tiers, t)
	}
	slices.Sort(g.tiers)
	for _, t := range c.Kinds.TokenClaims {
		if !g.tierSet[t] {
			return nil, fmt.Errorf("access: token claim %q is not a tier", t)
		}
		g.claimable[t] = true
	}
	g.anon = &Filter{g: g, anonymous: true, contentsComplete: true, entitiesComplete: true}
	return g, nil
}

// Tenant is the gate's tenant.
func (g *Gate) Tenant() string { return g.tenant }

// Tiers returns the configured tiers, sorted.
func (g *Gate) Tiers() []string { return slices.Clone(g.tiers) }

// Decision is one item's verdict.
type Decision struct {
	Allowed bool
	// Unknown: the billing read failed, so the item is denied and nothing is
	// offered (the viewer may already hold it).
	Unknown bool
	// Sell are the keys whose purchase opens it, the rule's own first (its
	// tiers or entity), then the version's;
	// The host resolves these keys through its billing provider.
	Sell []access.Key
	// Requires is the key a buyer must hold first (ChannelPPV), nil when held.
	Requires *access.Key
	// Preview is the part a viewer may read while it is locked.
	Preview *access.Preview
	// Releases describe upcoming additional audiences.
	Releases []access.Release
}

// Filter reads the viewer's access in one billing read: the configured tiers
// a token claim does not answer and the tenant's content and entity
// keyspaces. Within WithMemo it is read once per request. An anonymous viewer
// costs no read. A failed read is final for the request and returns the
// fail-closed filter (Unknown) and an error wrapping ErrUnavailable: serve
// that filter or answer 503.
func (g *Gate) Filter(ctx context.Context, actor access.Actor) (*Filter, error) {
	if anonymous(actor) {
		return g.anon, nil
	}
	e := memoFor(ctx, g, accountSubject(actor))
	if f := e.loadFilter(); f != nil {
		return f, f.err
	}
	f := g.read(ctx, actor)
	e.storeFilter(f)
	return f, f.err
}

func (g *Gate) read(ctx context.Context, actor access.Actor) *Filter {
	claimed := g.claimed(actor)
	f := &Filter{g: g, tiers: map[string]bool{}, versions: map[string]bool{}, entities: map[string]bool{},
		contentsComplete: true, entitiesComplete: true}
	q := access.Query{Prefixes: g.prefixes, Limit: access.HeldLimit}
	for _, t := range g.tiers {
		if claimed[t] {
			f.tiers[t] = true
		} else {
			q.Keys = append(q.Keys, t)
		}
	}
	if g.billing == nil {
		for _, t := range q.Keys {
			f.tiers[t] = false
		}
		return f
	}
	ans, err := g.billing.Held(ctx, accountSubject(actor), q)
	if err == nil {
		err = f.load(ans, q)
	}
	if err != nil {
		g.log.ErrorContext(ctx, "access: entitlements read failed; failing closed", "subject", actor.ID, "err", err)
		return g.unavailable(claimed, err)
	}
	return f
}

func (g *Gate) unavailable(claimed map[string]bool, err error) *Filter {
	f := &Filter{g: g, unknown: true, err: fmt.Errorf("%w: %w", ErrUnavailable, err), tiers: map[string]bool{},
		contentsComplete: true, entitiesComplete: true}
	for t := range claimed {
		f.tiers[t] = true
	}
	return f
}

// claimed is the claimable tiers among the actor's token claims.
func (g *Gate) claimed(actor access.Actor) map[string]bool {
	out := map[string]bool{}
	for _, c := range claims(actor) {
		if g.claimable[c] {
			out[c] = true
		}
	}
	return out
}

// Decide decides items for actor in order. It answers from the request's
// memoized Filter and keys where they suffice and reads every other key in
// one billing read. A failed read is final for the request, denies what it
// would have decided (Unknown) and returns an error wrapping ErrUnavailable.
// An item with an invalid id or rule is denied with nothing offered and logged.
func (g *Gate) Decide(ctx context.Context, actor access.Actor, items []access.Item) ([]Decision, error) {
	return g.decide(ctx, actor, nil, g.plan(ctx, items))
}

// Holds reports, per key in order, whether actor holds it: from the
// request's memoized Filter and keys where they suffice, the rest in one
// billing read. An anonymous actor holds nothing and costs no read. A failed
// read is final for the request, answers false for what it would have
// decided and returns an error wrapping ErrUnavailable.
// Non-tier keys outside this gate's tenant are refused without a billing read.
func (g *Gate) Holds(ctx context.Context, actor access.Actor, keys []access.Key) ([]bool, error) {
	out := make([]bool, len(keys))
	if anonymous(actor) {
		return out, nil
	}
	kn := &knowledge{claimed: g.claimed(actor), memo: memoFor(ctx, g, accountSubject(actor))}
	kn.filter = kn.memo.loadFilter()
	need := map[string]bool{}
	for i, k := range keys {
		if k.Kind() != access.KeyTier && k.Tenant() != g.tenant {
			continue
		}
		held, known := kn.lookup(k)
		out[i] = held
		if !known {
			need[k.String()] = true
		}
	}
	if len(need) == 0 {
		return out, nil
	}
	if kn.filter != nil && kn.filter.unknown {
		return out, kn.filter.err
	}
	ask := slices.Sorted(maps.Keys(need))
	var ans access.Answer
	var err error
	if g.billing != nil {
		ans, err = g.billing.Held(ctx, accountSubject(actor), access.Query{Keys: ask})
	}
	if err != nil {
		g.log.ErrorContext(ctx, "access: entitlements read failed; failing closed", "subject", actor.ID, "err", err)
		failed := g.unavailable(kn.claimed, err)
		kn.memo.storeFilter(failed)
		return out, failed.err
	}
	read := make(map[string]bool, len(ask))
	for _, k := range ask {
		read[k] = ans.Keys[k]
	}
	kn.memo.storeKeys(read)
	for i, k := range keys {
		if h, ok := read[k.String()]; ok {
			out[i] = h
		}
	}
	return out, nil
}

// Settle completes f's verdicts for a hide-mode page: items f decides keep
// its answer, the rest (candidates of a truncated keyspace) are decided in
// one exact read. keep[i] reports items[i] open; short reports a dropped
// item, so the page may hold fewer rows than asked. It costs no read when f
// decides every item. A failed read drops the undecided items and returns an
// error wrapping ErrUnavailable.
func (g *Gate) Settle(ctx context.Context, actor access.Actor, f *Filter, items []access.Item) (keep []bool, short bool, err error) {
	if f == nil || f.g != g {
		return nil, false, errors.New("access: Settle needs a Filter of this gate")
	}
	plans := g.plan(ctx, items)
	keep = make([]bool, len(items))
	var pending []itemPlan
	var at []int
	now := g.now()
	for i, p := range plans {
		d, unknown := verdict(p, &knowledge{filter: f}, now, false)
		if len(unknown) == 0 {
			keep[i] = d.Allowed
		} else {
			pending, at = append(pending, p), append(at, i)
		}
	}
	if len(pending) > 0 {
		var ds []Decision
		ds, err = g.decide(ctx, actor, f, pending)
		for j, d := range ds {
			keep[at[j]] = d.Allowed
		}
	}
	return keep, slices.Contains(keep, false), err
}

type releasePlan struct {
	at   time.Time
	keys []access.Key
}

type itemPlan struct {
	invalid  bool
	rule     access.Rule
	version  access.Key
	channels []access.Key // Only the explicitly named channel in a ChannelLevel rule.
	tiers    []access.Key // TierLevel: the configured ones among the rule's
	requires *access.Key  // ChannelPPV
	releases []releasePlan
}

func (g *Gate) plan(ctx context.Context, items []access.Item) []itemPlan {
	out := make([]itemPlan, len(items))
	for i, it := range items {
		p, err := g.planOne(it)
		if err != nil {
			g.log.ErrorContext(ctx, "access: denying an invalid item", "version", it.Version, "err", err)
			p = itemPlan{invalid: true}
		}
		out[i] = p
	}
	return out
}

func (g *Gate) planOne(it access.Item) (itemPlan, error) {
	p := itemPlan{rule: it.Rule}
	if err := it.Rule.ValidateReleases(kinds.Config{Tiers: g.tiers}); err != nil {
		return p, err
	}
	var err error
	if p.version, err = access.VersionKey(g.tenant, it.Version); err != nil {
		return p, err
	}
	switch it.Rule.Level {
	case access.Public, access.PPV:
	case access.TierLevel:
		for _, t := range it.Rule.Tiers {
			if g.tierSet[t] {
				k, err := access.TierKey(t)
				if err != nil {
					return p, err
				}
				p.tiers = append(p.tiers, k)
			}
		}
	case access.ChannelLevel, access.ChannelPPV:
		k, err := access.ChannelKey(g.tenant, it.Rule.ChannelID)
		if err != nil {
			return p, fmt.Errorf("%w: %w", access.ErrRule, err)
		}
		if it.Rule.Level == access.ChannelLevel {
			p.channels = append(p.channels, k)
		} else {
			p.requires = &k
		}
	default:
		return p, fmt.Errorf("%w: unknown level %q", access.ErrRule, it.Rule.Level)
	}
	for _, release := range it.Rule.Releases {
		rp := releasePlan{at: release.At}
		switch release.Level {
		case access.Public:
		case access.TierLevel:
			for _, tier := range release.Tiers {
				if !g.tierSet[tier] {
					return p, access.ErrRule
				}
				k, err := access.TierKey(tier)
				if err != nil {
					return p, err
				}
				rp.keys = append(rp.keys, k)
			}
		case access.ChannelLevel:
			key, err := access.ChannelKey(g.tenant, release.ChannelID)
			if err != nil {
				return p, err
			}
			rp.keys = append(rp.keys, key)
		default:
			return p, access.ErrRule
		}
		p.releases = append(p.releases, rp)
	}
	return p, nil
}

// knowledge answers keys from what a request already knows.
type knowledge struct {
	anonymous bool
	claimed   map[string]bool
	filter    *Filter
	memo      *memoEntry
	read      map[string]bool
}

func (kn *knowledge) lookup(k access.Key) (held, known bool) {
	if kn.anonymous {
		return false, true
	}
	if k.Kind() == access.KeyTier && kn.claimed[k.Tier()] {
		return true, true
	}
	if kn.filter != nil {
		if h, ok := kn.filter.lookup(k); ok {
			return h, true
		}
	}
	s := k.String()
	if h, ok := kn.read[s]; ok {
		return h, true
	}
	return kn.memo.key(s)
}

func (g *Gate) decide(ctx context.Context, actor access.Actor, f *Filter, plans []itemPlan) ([]Decision, error) {
	kn := &knowledge{anonymous: anonymous(actor)}
	if !kn.anonymous {
		kn.claimed = g.claimed(actor)
		kn.memo = memoFor(ctx, g, accountSubject(actor))
		kn.filter = f
		if kn.filter == nil {
			kn.filter = kn.memo.loadFilter()
		}
	}
	now := g.now()
	out := make([]Decision, len(plans))
	need := map[string]bool{}
	for i, p := range plans {
		var unknown []access.Key
		out[i], unknown = verdict(p, kn, now, true)
		for _, k := range unknown {
			need[k.String()] = true
		}
	}
	if len(need) == 0 {
		return out, nil
	}
	if kn.filter != nil && kn.filter.unknown {
		return out, kn.filter.err
	}
	keys := make([]string, 0, len(need))
	for k := range need {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	var ans access.Answer
	var err error
	if g.billing != nil {
		ans, err = g.billing.Held(ctx, accountSubject(actor), access.Query{Keys: keys})
	}
	if err != nil {
		g.log.ErrorContext(ctx, "access: entitlements read failed; failing closed", "subject", actor.ID, "err", err)
		failed := g.unavailable(kn.claimed, err)
		kn.memo.storeFilter(failed)
		return out, failed.err
	}
	kn.read = make(map[string]bool, len(keys))
	for _, k := range keys {
		kn.read[k] = ans.Keys[k]
	}
	kn.memo.storeKeys(kn.read)
	for i, p := range plans {
		out[i], _ = verdict(p, kn, now, true)
	}
	return out, nil
}

// verdict decides p from what kn knows; an undecided item is Unknown and
// lists the keys that would decide it. Without paywall a denied item's
// Requires is not asked.
func verdict(p itemPlan, kn *knowledge, now time.Time, paywall bool) (Decision, []access.Key) {
	if p.invalid {
		return Decision{}, nil
	}
	if p.rule.Free(now) {
		return Decision{Allowed: true}, nil
	}
	var unknown []access.Key
	ask := func(k access.Key) bool {
		h, ok := kn.lookup(k)
		if !ok {
			unknown = append(unknown, k)
		}
		return h
	}
	opens := slices.Concat(p.tiers, p.channels, []access.Key{p.version})
	for _, release := range p.releases {
		if !now.Before(release.at) {
			opens = append(opens, release.keys...)
		}
	}
	for _, k := range opens {
		if ask(k) {
			return Decision{Allowed: true}, nil
		}
	}
	if len(unknown) > 0 {
		return Decision{Unknown: true}, unknown
	}
	requiresHeld := p.requires == nil || !paywall || ask(*p.requires)
	if len(unknown) > 0 {
		return Decision{Unknown: true}, unknown
	}
	d := Decision{Preview: p.rule.Preview}
	switch p.rule.Level {
	case access.TierLevel:
		d.Sell = slices.Clone(p.tiers)
	case access.ChannelLevel:
		d.Sell = []access.Key{p.channels[len(p.channels)-1]}
	case access.PPV, access.ChannelPPV:
		// Only a per-version rule sells its version; a held version key still
		// opens any rule.
		d.Sell = []access.Key{p.version}
	}
	if !requiresHeld {
		d.Requires = p.requires
	}
	d.Releases = slices.Clone(p.rule.Releases)
	return d, nil
}

func anonymous(a access.Actor) bool {
	return a.Anonymous || a.ID == "" || a.Account != nil && a.Account.ID == ""
}

// accountSubject retains legacy application behavior while using the verified
// tenant membership for scoped audience entitlements.
func accountSubject(a access.Actor) string {
	if a.Account != nil {
		return a.Account.ID
	}
	return a.ID
}

// claims are the actor's credential entitlements (Entitled), none when
// anonymous.
func claims(a access.Actor) []string {
	if e, ok := a.Verified.(access.Entitled); ok && !a.Anonymous {
		return e.Entitlements()
	}
	return nil
}

// ClaimedTiers are the configured tiers the actor's token claims, sorted:
// what it holds without a billing read.
func (g *Gate) ClaimedTiers(actor access.Actor) []string {
	if anonymous(actor) {
		return nil
	}
	claimed := g.claimed(actor)
	out := make([]string, 0, len(claimed))
	for _, t := range g.tiers {
		if claimed[t] {
			out = append(out, t)
		}
	}
	return out
}
