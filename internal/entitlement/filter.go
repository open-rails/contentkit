package entitlement

import (
	"fmt"
	"slices"
	"strings"

	access "github.com/open-rails/contentkit/access"
)

// Filter is one viewer's access as one billing read left it: the configured
// tiers they hold and their keys in the tenant's content and group
// keyspaces. It does no I/O: listings push it into SQL (Filter.SQL), loops
// call Allows. A Filter is immutable and safe for concurrent use.
type Filter struct {
	g         *Gate
	anonymous bool
	unknown   bool
	err       error
	tiers     map[string]bool // configured tiers whose answer is known: claimed or read
	versions  map[string]bool // version ids of held version keys
	entities  map[string]bool // group ids of held group keys
	// contentsComplete and entitiesComplete: the keyspace was read in full.
	contentsComplete, entitiesComplete bool
}

// Anonymous reports a filter of an anonymous viewer: it holds nothing.
func (f *Filter) Anonymous() bool { return f.anonymous }

// Unknown reports a failed billing read: only free rules and claimed tiers
// open, and nothing is for sale.
func (f *Filter) Unknown() bool { return f.unknown }

// Tier reports whether the viewer holds the configured tier name.
func (f *Filter) Tier(name string) bool { return f.tiers[name] }

// Versions returns the ids of the versions whose key the viewer holds, sorted.
func (f *Filter) Versions() []string { return sortedKeys(f.versions) }

// Channels returns the channel ids whose membership key the viewer holds, sorted.
func (f *Filter) Channels() []string { return sortedKeys(f.entities) }

// Complete reports whether Versions and Channels are the viewer's
// whole holdings. An anonymous filter is complete; an unknown one is not.
func (f *Filter) Complete() bool {
	return !f.unknown && f.contentsComplete && f.entitiesComplete
}

// Allows decides it from the filter alone. known is false when the answer
// needs a key the filter did not read in full (a truncated keyspace, a failed
// read); Gate.Settle and Gate.Decide resolve those. Allows and SQL(Hide)
// agree: the SQL admits exactly the rows Allows allows or does not know, and
// on an Unknown filter only the allowed ones.
func (f *Filter) Allows(it access.Item) (allowed, known bool) {
	p, err := f.g.planOne(it)
	if err != nil {
		return false, true
	}
	d, unknown := verdict(p, &knowledge{filter: f}, f.g.now(), false)
	return d.Allowed, len(unknown) == 0
}

// lookup answers one key from the keyspace it falls in.
func (f *Filter) lookup(k access.Key) (held, known bool) {
	if f.anonymous || k.Kind() != access.KeyTier && k.Tenant() != f.g.tenant {
		return false, true
	}
	switch k.Kind() {
	case access.KeyTier:
		if h, ok := f.tiers[k.Tier()]; ok {
			return h, true
		}
		return false, !f.g.tierSet[k.Tier()]
	case access.KeyVersion:
		return f.versions[k.Version()], f.versions[k.Version()] || f.contentsComplete && !f.unknown
	case access.KeyChannel:
		return f.entities[k.Channel()], f.entities[k.Channel()] || f.entitiesComplete && !f.unknown
	}
	return false, true
}

// load fills f from an answer to q: every requested key and prefix must be
// answered. Keys under a prefix outside the grammar or of another tenant are
// ignored.
func (f *Filter) load(ans access.Answer, q access.Query) error {
	for _, k := range q.Keys {
		f.tiers[k] = ans.Keys[k]
	}
	for _, p := range q.Prefixes {
		h, ok := ans.Held[p]
		if !ok {
			return fmt.Errorf("entitlements answer lacks prefix %q", p)
		}
		for _, s := range h.Keys {
			k, err := access.ParseKey(s)
			if err != nil || !strings.HasPrefix(s, p) || k.Tenant() != f.g.tenant {
				continue
			}
			switch k.Kind() {
			case access.KeyVersion:
				f.versions[k.Version()] = true
			case access.KeyChannel:
				f.entities[k.Channel()] = true
			}
		}
		if p == access.ContentPrefix(f.g.tenant) {
			f.contentsComplete = !h.Truncated
		} else {
			f.entitiesComplete = !h.Truncated
		}
	}
	return nil
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}
