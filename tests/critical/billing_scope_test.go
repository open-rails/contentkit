package critical_test

import (
	"context"
	"net"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	ck "github.com/open-rails/contentkit"
	"github.com/open-rails/contentkit/access"
	ckbilling "github.com/open-rails/contentkit/adapters/openrails"
	"github.com/open-rails/contentkit/catalog"
	"github.com/open-rails/contentkit/entities"
	"github.com/open-rails/contentkit/kinds"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	orcatalog "github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/embedded"
)

// All grants go through the public OpenRails merchant client. A grant is real
// product access, including its persisted time window and revocation history.
func TestCommerceEntitlementBoundaries(t *testing.T) {
	w := newWorld(t, func(c *ck.Config) {
		c.Content.Channels.Entitled = true
		c.Content.EntityKinds["tag"] = kinds.EntityKind{Route: "tags", MembershipScopes: []kinds.MembershipScope{kinds.ContentScope}}
		kind := c.Content.Kinds["article"]
		kind.Versions.Hidden, kind.Entities = false, []string{"tag"}
		c.Content.Kinds["article"] = kind
	})
	a := w.apps[0]
	poolConfig := w.pool.Config().Copy()
	wire := newTCPCut(t, net.JoinHostPort(poolConfig.ConnConfig.Host, strconv.Itoa(int(poolConfig.ConnConfig.Port))))
	host, port, err := net.SplitHostPort(wire.listener.Addr().String())
	must(t, err)
	portNumber, err := strconv.Atoi(port)
	must(t, err)
	poolConfig.ConnConfig.Host, poolConfig.ConnConfig.Port = host, uint16(portNumber)
	poolConfig.ConnConfig.ConnectTimeout = time.Second
	billingPool, err := pgxpool.NewWithConfig(t.Context(), poolConfig)
	must(t, err)
	t.Cleanup(billingPool.Close)
	b := attachBilling(t, w, a, func(d *embedded.Deps) { d.Postgres = billingPool })
	startPublicationRuntime(t, a)
	admin := a.engine.Client()
	create := func(title string, rule access.Rule) catalog.Content {
		item, err := admin.PostContents(t.Context(), catalog.ContentInput{Kind: "article", Access: &rule,
			Versions: []catalog.VersionInput{
				{Languages: []string{"en"}, Access: &rule, Text: map[string]catalog.VersionText{"en": {Title: title + " English", Body: "Protected English manuscript"}}},
				{Languages: []string{"de"}, Access: &rule, Text: map[string]catalog.VersionText{"de": {Title: title + " German", Body: "Protected German manuscript"}}},
			}})
		must(t, err)
		item, err = admin.PostContentPublish(t.Context(), item.ID, catalog.PublishInput{})
		must(t, err)
		for _, version := range item.Versions {
			awaitEditionPublication(t, a, admin, item.ID, version.ID)
		}
		return item
	}
	one, other := create("Granted article", access.Rule{Level: access.PPV}), create("Unrelated article", access.Rule{Level: access.PPV})
	tier := create("Gold tier", access.Rule{Level: access.TierLevel, Tiers: []string{"gold"}})
	tags, err := admin.PostEntities(t.Context(), []entities.EntityInput{{Kind: "tag", Slug: "paid-collection", Names: []entities.Name{{Language: "en", Kind: "name", Name: "Paid collection"}}}})
	must(t, err)
	_, _, channel := ownedChannel(t, w, a, "Paid channel")
	channelRule := access.Rule{Level: access.ChannelLevel, ChannelID: channel.ID}
	entityItem, err := admin.PostContents(t.Context(), catalog.ContentInput{Kind: "article", ChannelID: channel.ID, Access: &channelRule,
		Versions: []catalog.VersionInput{{Languages: []string{"en"}, Text: map[string]catalog.VersionText{"en": {Title: "Channel article", Body: "Protected manuscript"}}}, {Languages: []string{"de"}, Text: map[string]catalog.VersionText{"en": {Title: "Channel article", Body: "Protected manuscript"}}}}})
	must(t, err)
	_, err = admin.PostContentPublish(t.Context(), entityItem.ID, catalog.PublishInput{})
	must(t, err)
	for _, v := range entityItem.Versions {
		awaitEditionPublication(t, a, admin, entityItem.ID, v.ID)
	}
	_, err = admin.PutContentEntitiesShared(t.Context(), one.ID, entities.ContentEntities{Memberships: []entities.Membership{{EntityID: tags[0].ID}}}, ck.PutContentEntitiesSharedQuery{})
	must(t, err)
	keyOf := func(key access.Key, err error) string { must(t, err); return key.String() }
	// The parent's id in the version keyspace names no version: it opens nothing.
	contentKey := access.ContentPrefix(a.cfg.Scope.AppID.String()) + one.ID
	versionKey := keyOf(access.VersionKey(a.cfg.Scope.AppID.String(), one.Versions[0].ID))
	entityKey := keyOf(access.ChannelKey(a.cfg.Scope.AppID.String(), channel.ID))
	metadataKey := keyOf(access.ChannelKey(a.cfg.Scope.AppID.String(), string(tags[0].ID)))
	product := func(key string) billing.Product {
		return b.product(t, "critical-"+uuid.NewString(), "Critical access", key)
	}
	products := map[string]billing.Product{"content": product(contentKey), "version": product(versionKey), "entity": product(entityKey), "tier": product("gold"), "metadata": product(metadataKey)}
	newReader := func(t *testing.T) (*ck.Client, billing.CustomerID) {
		u, credential := w.person(t, 0)
		id, err := billing.ParseCustomerID(u.ID)
		must(t, err)
		must(t, b.merchant.Customers().Ensure(t.Context(), []billing.CustomerID{id}))
		return a.client(credential), id
	}
	grant := func(t *testing.T, customer billing.CustomerID, p billing.Product, hours *int) billing.EntitlementGrant {
		rows, err := b.merchant.Entitlements().Grant(t.Context(), []billing.CreateEntitlementGrantParams{{CustomerID: customer, ProductID: p.ID, Hours: hours}}, openrails.WithIdempotencyKey(uuid.NewString()))
		must(t, err)
		if len(rows) != 1 {
			t.Fatalf("grant returned %d windows", len(rows))
		}
		return rows[0]
	}
	grantsByID := func(t *testing.T, id billing.EntitlementGrantID) []billing.EntitlementGrant {
		var rows []billing.EntitlementGrant
		for row, err := range b.merchant.Entitlements().ListGrants(t.Context(), billing.EntitlementGrantListParams{IDs: []billing.EntitlementGrantID{id}}) {
			must(t, err)
			rows = append(rows, row)
		}
		return rows
	}
	assertVersion := func(t *testing.T, reader *ck.Client, item catalog.Content, index int, allowed bool) {
		t.Helper()
		got, err := reader.GetVersion(t.Context(), item.Versions[index].ID, ck.GetVersionQuery{})
		must(t, err)
		if got.SelectedVersionID != item.Versions[index].ID || got.Decision.Allowed != allowed || (got.Body != "") != allowed {
			t.Fatalf("grant scope: item=%s version=%d allowed=%v body=%q decision=%+v", item.ID, index, allowed, got.Body, got.Decision)
		}
	}
	t.Run("CK-J06-S01_content_version_entity_and_tier_grants_are_scoped", func(t *testing.T) {
		for _, name := range []string{"content", "version", "entity", "tier", "metadata"} {
			t.Run(name, func(t *testing.T) {
				reader, id := newReader(t)
				assertVersion(t, reader, one, 0, false)
				grant(t, id, products[name], nil)
				assertVersion(t, reader, one, 0, name == "version")
				assertVersion(t, reader, one, 1, false)
				assertVersion(t, reader, other, 0, false)
				assertVersion(t, reader, tier, 0, name == "tier")
				assertVersion(t, reader, entityItem, 0, name == "entity")
			})
		}
	})
	t.Run("paywall_sells_only_the_rule's_own_right", func(t *testing.T) {
		reader, id := newReader(t)
		for _, want := range []struct {
			item catalog.Content
			sell []string
		}{{one, []string{versionKey}}, {tier, []string{"gold"}}, {entityItem, []string{entityKey}}} {
			got, err := reader.GetVersion(t.Context(), want.item.Versions[0].ID, ck.GetVersionQuery{})
			must(t, err)
			if got.Decision.Allowed || !slices.Equal(got.Decision.Sell, want.sell) {
				t.Fatalf("item %s decision=%+v, want sell %v", want.item.ID, got.Decision, want.sell)
			}
		}
		// A version key the rule does not sell still opens that version.
		grant(t, id, product(keyOf(access.VersionKey(a.cfg.Scope.AppID.String(), tier.Versions[0].ID))), nil)
		assertVersion(t, reader, tier, 0, true)
		assertVersion(t, reader, tier, 1, false)
	})
	t.Run("CK-J06-S02_future_window_cannot_open_content_early", func(t *testing.T) {
		reader, id := newReader(t)
		hours := 1
		first := grant(t, id, products["version"], &hours)
		future := grant(t, id, products["version"], &hours)
		if first.EndsAt == nil || !future.StartsAt.Equal(*first.EndsAt) {
			t.Fatal("public grants did not create consecutive access windows")
		}
		_, err := b.merchant.Entitlements().Revoke(t.Context(), first.ID, billing.RevokeEntitlementGrantParams{Reason: "Keep only the future window"})
		must(t, err)
		before := future.StartsAt.Add(-time.Microsecond)
		b.clock.Advance(before.Sub(b.clock.Now()))
		w.clock.set(before)
		assertVersion(t, reader, one, 0, false)
		b.clock.Advance(time.Microsecond)
		w.clock.set(future.StartsAt)
		assertVersion(t, reader, one, 0, true)
	})
	t.Run("CK-J06-S04_revocation_and_expiry_refuse_fresh_content_grants", func(t *testing.T) {
		for _, mode := range []string{"revoke", "expire"} {
			t.Run(mode, func(t *testing.T) {
				reader, id := newReader(t)
				hours := 1
				window := grant(t, id, products["version"], &hours)
				assertVersion(t, reader, one, 0, true)
				if mode == "revoke" {
					_, err := b.merchant.Entitlements().Revoke(t.Context(), window.ID, billing.RevokeEntitlementGrantParams{Reason: "Revoke access"})
					must(t, err)
				} else {
					b.clock.Advance(window.EndsAt.Sub(b.clock.Now()))
					w.clock.set(*window.EndsAt)
				}
				assertVersion(t, reader, one, 0, false)
				library, err := reader.GetMeLibrary(t.Context(), ck.GetMeLibraryQuery{})
				must(t, err)
				if len(library.Items) != 0 {
					t.Fatalf("ended access remained in library: %+v", library.Items)
				}
			})
		}
	})
	t.Run("CK-J06-S07_new_price_preserves_content_and_grant_identity", func(t *testing.T) {
		reader, id := newReader(t)
		window := grant(t, id, products["version"], nil)
		p := products["version"]
		first := b.price(t, p.Key, "purchase", orcatalog.ApplyFixedPrice{UnitAmount: orcatalog.Value(orcatalog.Decimal("10"))})
		second := b.price(t, p.Key, "purchase", orcatalog.ApplyFixedPrice{UnitAmount: orcatalog.Value(orcatalog.Decimal("20"))})
		if second.ID == first.ID || second.UnitAmount != orcatalog.Decimal("20") {
			t.Fatalf("new terms did not replace the price: %+v, then %+v", first, second)
		}
		current := b.read(t, billing.ProductListParams{IDs: []billing.ProductID{p.ID}})
		if !reflect.DeepEqual(current.Entitlements, []string{versionKey}) {
			t.Fatalf("price replacement changed product rights: %+v", current)
		}
		rows := grantsByID(t, window.ID)
		if len(rows) != 1 || rows[0].ID != window.ID || rows[0].ProductID != p.ID {
			t.Fatalf("price replacement changed prior grant: %+v", rows)
		}
		assertVersion(t, reader, one, 0, true)
	})
	t.Run("CK-J05-S05_unpublish_and_reschedule_preserve_purchased_rights", func(t *testing.T) {
		reader, customer := newReader(t)
		window := grant(t, customer, products["version"], nil)
		assertVersion(t, reader, one, 0, true)
		_, err := admin.PostContentUnpublish(t.Context(), one.ID)
		must(t, err)
		_, err = reader.GetContent(t.Context(), one.ID, ck.GetContentQuery{})
		requireError(t, err, 404, "not_found")
		// Let withdrawal finish before scheduling a new request so the
		// subsequent clock-only assertion has no outstanding prior release.
		awaitPublicationJobsIdle(t, w, a)
		at := b.clock.Now().Add(time.Hour)
		_, err = admin.PostContentPublish(t.Context(), one.ID, catalog.PublishInput{PublishAt: &at})
		must(t, err)
		_, err = reader.GetContent(t.Context(), one.ID, ck.GetContentQuery{})
		requireError(t, err, 404, "not_found")
		rows := grantsByID(t, window.ID)
		if len(rows) != 1 || rows[0].RevokedAt != nil || rows[0].ProductID != products["version"].ID {
			t.Fatal("unpublishing revoked or replaced the independent purchase right")
		}
		b.clock.Advance(at.Sub(b.clock.Now()))
		w.clock.set(at)
		_, err = reader.GetVersion(t.Context(), one.Versions[0].ID, ck.GetVersionQuery{})
		requireError(t, err, 404, "not_found")
		wakeDuePublicationJobs(t, a)
		awaitEditionPublication(t, a, admin, one.ID, one.Versions[0].ID)
		assertVersion(t, reader, one, 0, true)
		rows = grantsByID(t, window.ID)
		if len(rows) != 1 || rows[0].ID != window.ID {
			t.Fatal("runtime re-release replaced the customer's existing grant")
		}
	})
	t.Run("CK-J06-S06_library_respects_app_and_domain_even_when_both_are_purchased", func(t *testing.T) {
		user, credential := w.person(t, 0)
		customer, err := billing.ParseCustomerID(user.ID)
		must(t, err)
		must(t, b.merchant.Customers().Ensure(t.Context(), []billing.CustomerID{customer}))
		foreign := publishedArticle(t, w.apps[1], "Purchased sibling app item")
		foreignKey := keyOf(access.VersionKey(w.apps[1].cfg.Scope.AppID.String(), foreign.Versions[0].ID))
		otherKey := keyOf(access.VersionKey(a.cfg.Scope.AppID.String(), other.Versions[0].ID))
		for _, p := range []billing.Product{products["version"], product(otherKey), product(foreignKey)} {
			grant(t, customer, p, nil)
		}
		_, err = admin.PutContentEntitiesShared(t.Context(), one.ID, entities.ContentEntities{Memberships: []entities.Membership{{EntityID: tags[0].ID}}}, ck.PutContentEntitiesSharedQuery{})
		must(t, err)
		cfg := a.cfg
		cfg.Database.SkipMigrations = true
		cfg.Content.ContentFilters = kinds.ContentFilters{AppliesTo: []string{"article"}, Domains: []kinds.Domain{
			{Name: "main", Hosts: []string{"limited.invalid"}, RequireEntities: map[string][]kinds.EntityRef{"article": {{Kind: "tag", Slug: "paid-collection"}}}},
			{Name: "wide", Hosts: []string{"wide.invalid"}},
		}}
		engine, err := ck.New(t.Context(), cfg, a.deps)
		must(t, err)
		defer func() { must(t, engine.Close(context.Background())) }()
		server := mountEngine(t, engine)
		for _, sample := range []struct {
			host string
			want []string
		}{{"limited.invalid", []string{one.ID}}, {"wide.invalid", []string{one.ID, other.ID}}} {
			client := ck.NewClient(server.URL+"/content", &http.Client{Transport: domainTransport{test: t, auth: w.auth, host: sample.host, token: credential}})
			page, err := client.GetMeLibrary(t.Context(), ck.GetMeLibraryQuery{})
			must(t, err)
			seen := map[string]bool{}
			for _, item := range page.Items {
				seen[item.ContentID] = true
				want := one.Versions[0].ID
				if item.ContentID == other.ID {
					want = other.Versions[0].ID
				}
				if item.Whole || !slices.Equal(item.VersionIDs, []string{want}) {
					t.Fatalf("edition grant broadened to a gallery or sibling: %+v", item)
				}
			}
			if len(seen) != len(sample.want) || !page.Complete {
				t.Fatalf("%s library=%+v", sample.host, page)
			}
			for _, id := range sample.want {
				if !seen[id] {
					t.Fatalf("%s omitted purchased item %s", sample.host, id)
				}
			}
		}
		sibling := w.apps[1]
		siblingConfig, deps := sibling.cfg, sibling.deps
		siblingConfig.Database.SkipMigrations = true
		deps.Billing = ckbilling.Billing(b.merchant.Entitlements())
		siblingEngine, err := ck.New(t.Context(), siblingConfig, deps)
		must(t, err)
		defer func() { must(t, siblingEngine.Close(context.Background())) }()
		siblingServer := mountEngine(t, siblingEngine)
		client := ck.NewClient(siblingServer.URL+"/content", &http.Client{Transport: bearerTransport{test: t, auth: w.auth, token: credential, base: http.DefaultTransport}})
		page, err := client.GetMeLibrary(t.Context(), ck.GetMeLibraryQuery{})
		must(t, err)
		if len(page.Items) != 1 || page.Items[0].ContentID != foreign.ID {
			t.Fatalf("sibling library crossed app boundary: %+v", page)
		}
	})
	t.Run("CK-J06-S04_deleted_channel_closes_exact_edition_purchase_but_keeps_it", func(t *testing.T) {
		reader, customer := newReader(t)
		exact := keyOf(access.VersionKey(a.cfg.Scope.AppID.String(), entityItem.Versions[0].ID))
		grant(t, customer, product(exact), nil)
		assertVersion(t, reader, entityItem, 0, true)
		must(t, admin.DeleteChannel(t.Context(), channel.ID))
		// Deleted content is unavailable to everyone, its buyers included.
		for _, client := range []*ck.Client{reader, a.client("")} {
			for _, version := range entityItem.Versions {
				_, err := client.GetVersion(t.Context(), version.ID, ck.GetVersionQuery{})
				requireError(t, err, 404, "not_found")
			}
		}
		// The purchase itself is untouched and stays in the buyer's library.
		rights, err := b.merchant.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: customer, Entitlements: []string{exact}})
		must(t, err)
		if !rights.Entitlements[exact] {
			t.Fatal("deleting the channel revoked an exact-edition purchase")
		}
		library, err := reader.GetMeLibrary(t.Context(), ck.GetMeLibraryQuery{})
		must(t, err)
		if len(library.Items) != 1 || library.Items[0].ContentID != entityItem.ID || !library.Items[0].Deleted {
			t.Fatalf("library lost the deleted purchase: %+v", library)
		}
	})
	t.Run("CK-J06-S09_account_statistics_count_tier_access_from_billing", func(t *testing.T) {
		reader, id := newReader(t)
		stats, err := reader.GetMeStats(t.Context())
		must(t, err)
		if seconds, ok := stats.AccessSeconds["gold"]; !ok || seconds != 0 {
			t.Fatalf("tier access before any grant = %v", stats.AccessSeconds)
		}
		hours := 1
		window := grant(t, id, products["tier"], &hours)
		for _, sample := range []struct {
			at      time.Time
			seconds int64
		}{{window.StartsAt.Add(30 * time.Minute), 1800}, {window.EndsAt.Add(time.Hour), 3600}} {
			b.clock.Advance(sample.at.Sub(b.clock.Now()))
			w.clock.set(sample.at)
			stats, err := reader.GetMeStats(t.Context())
			must(t, err)
			if seconds, ok := stats.AccessSeconds["gold"]; !ok || seconds != sample.seconds {
				t.Fatalf("tier access at %s = %v; want %d seconds", sample.at, stats.AccessSeconds, sample.seconds)
			}
		}
	})
	t.Run("library_refuses_NUL_and_invalid_UTF-8_input", func(t *testing.T) {
		reader, id := newReader(t)
		grant(t, id, products["version"], nil)
		for _, q := range []ck.GetMeLibraryQuery{{Cursor: "abc\x00"}, {Cursor: "\xff"}, {Language: "\x00"}, {Language: "xx-\xff"}} {
			_, err := reader.GetMeLibrary(t.Context(), q)
			requireError(t, err, 400, "invalid_request")
		}
	})
	t.Run("CK-J06-S05_unavailable_entitlement_authority_refuses_protected_access", func(t *testing.T) {
		reader, id := newReader(t)
		grant(t, id, products["version"], nil)
		assertVersion(t, reader, one, 0, true)
		dates, err := reader.GetReleaseDates(t.Context(), ck.GetReleaseDatesQuery{Kind: "article", By: "day"})
		must(t, err)
		wire.cut()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		if _, err := b.merchant.Entitlements().Check(ctx, billing.CheckEntitlementsParams{CustomerID: id, Entitlements: []string{versionKey}}); err == nil {
			t.Fatal("fault did not disconnect the real entitlement store")
		}
		locked, err := reader.GetContent(ctx, one.ID, ck.GetContentQuery{})
		must(t, err)
		if locked.Decision.Allowed || !locked.Decision.Unknown || locked.Body != "" || len(locked.Decision.Sell) != 0 {
			t.Fatalf("entitlement outage exposed body or offered a second purchase: %+v", locked.Decision)
		}
		_, err = reader.GetMeLibrary(ctx, ck.GetMeLibraryQuery{})
		requireError(t, err, 503, "unavailable")
		// Lock mode lists without consulting holdings, so its date index is unchanged.
		during, err := reader.GetReleaseDates(ctx, ck.GetReleaseDatesQuery{Kind: "article", By: "day"})
		must(t, err)
		if len(dates.Dates) == 0 || !reflect.DeepEqual(during, dates) {
			t.Fatalf("lock-mode release dates during the outage=%+v want=%+v", during, dates)
		}
	})
}

// Await completion through the editor's actual version read. Catalog reads
// are not subject to the media HTTP read limiter.
func awaitEditionPublication(t *testing.T, app *application, client *ck.Client, content, version string) {
	t.Helper()
	deadline := time.Now().Add(45 * time.Second)
	var last catalog.Version
	var err error
	for time.Now().Before(deadline) {
		wakeDuePublicationJobs(t, app)
		last, err = getVersion(t.Context(), client, version)
		if err == nil && last.Live {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("edition publication did not complete: version=%s current=%+v error=%v", version, last, err)
}

func awaitPublicationJobsIdle(t *testing.T, w *world, app *application) {
	t.Helper()
	awaitDuePublications(t, app)
}
