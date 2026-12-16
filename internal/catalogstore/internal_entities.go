package catalogstore

import (
	"context"
	"slices"

	"github.com/open-rails/contentkit/access"
	catalog "github.com/open-rails/contentkit/catalog"
)

func (s *Store) internalEntities(ctx context.Context, ids []string) (map[string]bool, error) {
	internal := map[string]bool{}
	if len(ids) == 0 {
		return internal, nil
	}
	rows, err := s.reader(ctx).Query(ctx, `SELECT id FROM `+s.t.entities+` WHERE tenant_id=$1 AND id=ANY($2::text[]) AND internal`, s.tenant, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		internal[id] = true
	}
	return internal, rows.Err()
}

func collectDecisionEntityIDs(d catalog.Decision, add func(string)) {
	for _, release := range d.Releases {
		add(release.ChannelID)
	}
	for _, raw := range d.Sell {
		if key, err := access.ParseKey(raw); err == nil && key.Kind() == access.KeyChannel {
			add(key.Channel())
		}
	}
	if d.Requires != "" {
		if key, err := access.ParseKey(d.Requires); err == nil && key.Kind() == access.KeyChannel {
			add(key.Channel())
		}
	}
}

func collectRuleEntityIDs(r *access.Rule, add func(string)) {
	if r == nil {
		return
	}
	add(r.ChannelID)
	for _, release := range r.Releases {
		add(release.ChannelID)
	}
}

func redactDecision(d *catalog.Decision, internal map[string]bool) {
	if len(internal) == 0 {
		return
	}
	privateKey := func(raw string) bool {
		key, err := access.ParseKey(raw)
		return err == nil && key.Kind() == access.KeyChannel && internal[key.Channel()]
	}
	d.Releases = slices.DeleteFunc(slices.Clone(d.Releases), func(r access.Release) bool { return internal[r.ChannelID] })
	if privateKey(d.Requires) {
		// No offered purchase may skip this required membership.
		d.Sell, d.Requires = nil, ""
		return
	}
	d.Sell = slices.DeleteFunc(slices.Clone(d.Sell), privateKey)
}

func redactRule(r *access.Rule, internal map[string]bool) {
	if r == nil || len(internal) == 0 {
		return
	}
	r.Releases = slices.DeleteFunc(slices.Clone(r.Releases), func(r access.Release) bool { return internal[r.ChannelID] })
	if !internal[r.ChannelID] {
		return
	}
	// The public shape says only that access is locked. The original entity
	// rule remains stored and was already evaluated by the access gate.
	*r = access.Rule{Level: access.PPV, Preview: r.Preview, Releases: r.Releases}
}

// redactInternalEntities removes operator-only classification and offer keys
// from public DTOs after access has been decided. It never changes Allowed.
func (s *Store) redactInternalEntities(ctx context.Context, items map[string]*catalog.Content) error {
	var ids []string
	add := func(id string) {
		if id != "" {
			ids = append(ids, id)
		}
	}
	for _, c := range items {
		add(c.ChannelID)
		collectRuleEntityIDs(&c.Access, add)
		collectDecisionEntityIDs(c.Decision, add)
		for _, v := range c.Versions {
			collectRuleEntityIDs(v.Access, add)
			collectDecisionEntityIDs(v.Decision, add)
		}
	}
	internal, err := s.internalEntities(ctx, ids)
	if err != nil || len(internal) == 0 {
		return err
	}
	for _, c := range items {
		if internal[c.ChannelID] {
			c.ChannelID, c.Channel = "", nil
		}
		redactRule(&c.Access, internal)
		redactDecision(&c.Decision, internal)
		for i := range c.Versions {
			v := &c.Versions[i]
			redactRule(v.Access, internal)
			redactDecision(&v.Decision, internal)
		}
	}
	return nil
}
