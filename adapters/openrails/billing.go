// Package openrails adapts OpenRails to ContentKit: it is the one place that
// imports both. Billing implements access.Billing and access.TenureReader
// over a merchant's Access operations, embedded or remote alike.
package openrails

import (
	"context"
	"fmt"
	"time"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"

	"github.com/open-rails/contentkit/access"
)

// Access is the OpenRails capability ContentKit needs: a merchant's
// entitlement check, Client.Entitlements(). Products, prices and purchases are
// managed directly through OpenRails.
type Access interface {
	Check(context.Context, billing.CheckEntitlementsParams) (*billing.EntitlementCheck, error)
}

var _ Access = openrails.Entitlements{}

// Billing is access.Billing over a. Held is one Check: exact keys are chunked
// by billing.MaxEntitlementChecks (each further chunk is one more call) and
// the prefixes ride the first chunk. Tenure is Check with Tenure set.
func Billing(a Access) access.Billing { return adapter{a} }

type adapter struct{ a Access }

var _ access.TenureReader = adapter{}

func (a adapter) Held(ctx context.Context, subject string, q access.Query) (access.Answer, error) {
	ans := access.Answer{Keys: make(map[string]bool, len(q.Keys)), Held: make(map[string]access.HeldKeys, len(q.Prefixes))}
	customer, err := billing.ParseCustomerID(subject)
	if err != nil {
		for _, p := range q.Prefixes {
			ans.Held[p] = access.HeldKeys{}
		}
		return ans, nil
	}
	limit := q.Limit
	if limit == 0 {
		limit = access.HeldLimit
	}
	keys := q.Keys
	for first := true; first || len(keys) > 0; first = false {
		n := min(len(keys), billing.MaxEntitlementChecks)
		params := billing.CheckEntitlementsParams{CustomerID: customer, Entitlements: keys[:n]}
		if first {
			params.Prefixes, params.PrefixLimit = q.Prefixes, limit
		}
		keys = keys[n:]
		if len(params.Entitlements) == 0 && len(params.Prefixes) == 0 {
			break
		}
		res, err := a.a.Check(ctx, params)
		if err != nil {
			return access.Answer{}, err
		}
		for _, k := range params.Entitlements {
			ans.Keys[k] = res.Entitlements[k]
		}
		for _, p := range params.Prefixes {
			if h, ok := res.Held[p]; ok {
				ans.Held[p] = access.HeldKeys{Keys: h.Keys, Truncated: h.Truncated}
			}
		}
	}
	return ans, nil
}

// Tenure reads OpenRails' elapsed access per key as of at; the adapter
// neither loads windows nor computes durations.
func (a adapter) Tenure(ctx context.Context, subject string, keys []string, at time.Time) (map[string]int64, error) {
	customer, err := billing.ParseCustomerID(subject)
	if err != nil {
		return nil, fmt.Errorf("access tenure: %w", err)
	}
	out := make(map[string]int64, len(keys))
	for len(keys) > 0 {
		n := min(len(keys), billing.MaxEntitlementChecks)
		res, err := a.a.Check(ctx, billing.CheckEntitlementsParams{CustomerID: customer, Entitlements: keys[:n], At: at, Tenure: true})
		if err != nil {
			return nil, err
		}
		for _, key := range keys[:n] {
			seconds, present := res.Tenure[key]
			if !present {
				return nil, fmt.Errorf("billing omitted access tenure for %q", key)
			}
			out[key] = seconds
		}
		keys = keys[n:]
	}
	return out, nil
}
