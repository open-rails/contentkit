package entitlement

import (
	"context"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/open-rails/authkit/auth"
	"github.com/open-rails/contentkit/access"
	"github.com/open-rails/contentkit/kinds"
)

type spyBilling struct {
	calls   atomic.Int32
	lastQ   access.Query
	answer  access.Answer
	lastErr error
}

func (b *spyBilling) Held(_ context.Context, _ string, q access.Query) (access.Answer, error) {
	b.calls.Add(1)
	b.lastQ = q
	return b.answer, b.lastErr
}

type claimedVerified struct {
	sub    string
	claims []string
}

func (v claimedVerified) Identity() auth.Identity {
	return auth.Identity{Subject: v.sub, SubjectKind: auth.SubjectUser}
}

func (v claimedVerified) Entitlements() []string { return v.claims }

func TestGateSkipsBillingWhenPrefixesOmittedAndTiersClaimed(t *testing.T) {
	billing := &spyBilling{}
	g, err := NewGate(GateConfig{
		Tenant: "app_1",
		Kinds: kinds.Config{
			Tiers:       []string{"premium"},
			TokenClaims: []string{"premium"},
			Kinds: map[string]kinds.Kind{
				"gallery": {AccessLevels: []string{string(access.Public), string(access.TierLevel)}},
			},
		},
		Billing: billing,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(g.prefixes) != 0 {
		t.Fatalf("expected no prefixes for [public, tier] kinds, got %v", g.prefixes)
	}

	ctx := WithMemo(context.Background())
	premiumActor := access.Actor{
		ID:        "user-1",
		AccountID: "user-1",
		Verified:  claimedVerified{sub: "user-1", claims: []string{"premium"}},
	}
	f, err := g.Filter(ctx, premiumActor)
	if err != nil {
		t.Fatalf("Filter: %v", err)
	}
	if !f.Tier("premium") || !f.Complete() {
		t.Fatalf("expected complete filter with premium tier, got tier=%v complete=%v", f.Tier("premium"), f.Complete())
	}
	if got := billing.calls.Load(); got != 0 {
		t.Fatalf("billing.Held called %d times for claimed tier on [public, tier] site, want 0", got)
	}

	const versionID = "01970000-0000-7000-8000-000000000001"
	ds, err := g.Decide(ctx, premiumActor, []access.Item{{
		Version: versionID,
		Rule:    access.Rule{Level: access.TierLevel, Tiers: []string{"premium"}},
	}})
	if err != nil {
		t.Fatalf("Decide: %v", err)
	}
	if len(ds) != 1 || !ds[0].Allowed {
		t.Fatalf("expected allowed decision, got %+v", ds)
	}
	if got := billing.calls.Load(); got != 0 {
		t.Fatalf("billing.Held called %d times after Decide, want 0", got)
	}

	// A signed-in viewer without the token claim queries only the unclaimed tier key, with no prefixes.
	freeCtx := WithMemo(context.Background())
	freeActor := access.Actor{
		ID:        "user-2",
		AccountID: "user-2",
		Verified:  claimedVerified{sub: "user-2"},
	}
	billing.answer = access.Answer{Keys: map[string]bool{"premium": false}}
	f2, err := g.Filter(freeCtx, freeActor)
	if err != nil {
		t.Fatalf("free Filter: %v", err)
	}
	if f2.Tier("premium") || !f2.Complete() {
		t.Fatalf("expected complete filter without premium tier, got tier=%v complete=%v", f2.Tier("premium"), f2.Complete())
	}
	if got := billing.calls.Load(); got != 1 {
		t.Fatalf("billing.Held called %d times for unclaimed tier, want 1", got)
	}
	if len(billing.lastQ.Prefixes) != 0 || !slices.Equal(billing.lastQ.Keys, []string{"premium"}) {
		t.Fatalf("unexpected billing query: keys=%v prefixes=%v", billing.lastQ.Keys, billing.lastQ.Prefixes)
	}
	ds2, err := g.Decide(freeCtx, freeActor, []access.Item{{
		Version: versionID,
		Rule:    access.Rule{Level: access.TierLevel, Tiers: []string{"premium"}},
	}})
	if err != nil || len(ds2) != 1 || ds2[0].Allowed {
		t.Fatalf("expected locked decision without extra billing read, got %+v, %v", ds2, err)
	}
	if got := billing.calls.Load(); got != 1 {
		t.Fatalf("Decide triggered extra billing read: calls=%d, want 1", got)
	}
}

func TestGatePrefixesDerivedFromKindAccessLevels(t *testing.T) {
	ppvOnly, err := NewGate(GateConfig{
		Tenant: "app_1",
		Kinds: kinds.Config{
			Kinds: map[string]kinds.Kind{
				"gallery": {AccessLevels: []string{string(access.Public), string(access.PPV)}},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(ppvOnly.prefixes, []string{access.ContentPrefix("app_1")}) {
		t.Fatalf("ppv-only prefixes = %v, want [%s]", ppvOnly.prefixes, access.ContentPrefix("app_1"))
	}

	channelOnly, err := NewGate(GateConfig{
		Tenant: "app_1",
		Kinds: kinds.Config{
			Kinds: map[string]kinds.Kind{
				"gallery": {AccessLevels: []string{string(access.Public), string(access.ChannelLevel)}},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(channelOnly.prefixes, []string{access.ChannelPrefix("app_1")}) {
		t.Fatalf("channel-only prefixes = %v, want [%s]", channelOnly.prefixes, access.ChannelPrefix("app_1"))
	}
}
