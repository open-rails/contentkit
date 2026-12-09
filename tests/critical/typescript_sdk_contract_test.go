package critical_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/open-rails/authkit/authtest"
	"github.com/open-rails/authkit/iam"
	ck "github.com/open-rails/contentkit"
	"github.com/open-rails/contentkit/access"
	"github.com/open-rails/contentkit/catalog"
	"github.com/open-rails/contentkit/entities"
	"github.com/open-rails/contentkit/importer"
	"github.com/open-rails/contentkit/kinds"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
)

func runTypeScriptContract(t *testing.T, group string, fixture map[string]any, want []string) {
	t.Helper()
	input, err := json.Marshal(fixture)
	must(t, err)
	command := exec.CommandContext(t.Context(), "node", "typescript_contracts/driver.mjs", group)
	command.Env = append(os.Environ(), "CONTENTKIT_TYPESCRIPT_FIXTURE="+string(input))
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("built TypeScript %s: %v\n%s", group, err, output)
	}
	var report struct {
		Group    string
		Bindings []string
		Passed   bool
	}
	must(t, json.Unmarshal([]byte(strings.TrimSpace(string(output))), &report))
	sort.Strings(want)
	sort.Strings(report.Bindings)
	if report.Group != group || !report.Passed || !reflect.DeepEqual(report.Bindings, want) {
		t.Fatalf("required semantic binding cases omitted or changed: %+v want%v", report, want)
	}
}

func TestTypeScriptPublicContracts(t *testing.T) {
	t.Run("catalog_publication", func(t *testing.T) {
		w := newWorld(t)
		a := w.apps[0]
		startPublicationRuntime(t, a)
		owner, token := w.person(t, 0)
		_, readerToken := w.person(t, 0)
		persona, err := w.auth.Persona("app")
		must(t, err)
		authtest.GrantRole(t, w.tenant[0], a.group, iam.UserSubject(owner.ID), persona.OwnerRole())
		prior := w.clock.now().Add(-time.Hour)
		imported, err := a.engine.Client().PostImport(t.Context(), importer.Batch{Source: "typescript-critical", Contents: []importer.ContentRecord{importer.ContentRecord{ExternalID: "historically-deleted", Kind: "article", State: "deleted", Access: &access.Rule{Level: access.Public}, PublishedAt: &prior, PublishAt: &prior, DeletedAt: &prior, Versions: []importer.VersionRecord{{Languages: []string{"en"}, ExternalID: "historically-deleted" + "/version", State: catalog.StatePublished, Text: map[string]catalog.VersionText{"en": {Title: "Restorable imported item", Body: "Retained historical body"}}}}}}})
		must(t, err)
		if len(imported.Failed) != 0 || imported.Written["contents"] != 1 {
			t.Fatalf("public import fixture did not preserve independently deleted content: %+v", imported)
		}
		legacy := imported.IDs["content"]["historically-deleted"]
		if legacy == "" {
			t.Fatal("import fixture omitted content identity")
		}
		runTypeScriptContract(t, "catalog_publication", map[string]any{"base": a.server.URL + "/content", "owner": token, "reader": readerToken, "legacy": legacy, "app": a.cfg.Scope.AppID.String()}, []string{
			"CatalogClient.listEvents", "CatalogClient.totals", "ContentsClient.publish", "ContentsClient.publishWhenReady", "ContentsClient.unpublish", "ContentsClient.restore", "ContentsClient.removeVersion", "ContentKitClient.config", "ContentKitClient.kinds", "ContentKitClient.url",
		})
	})
	t.Run("moderation_bans", func(t *testing.T) {
		w := newWorld(t, func(c *ck.Config) { c.Interactions.Limits.Disabled = true })
		a := w.apps[0]
		owner, token := w.person(t, 0)
		reader, readerToken := w.person(t, 0)
		persona, err := w.auth.Persona("app")
		must(t, err)
		authtest.GrantRole(t, w.tenant[0], a.group, iam.UserSubject(owner.ID), persona.OwnerRole())
		other := publishedArticle(t, a, "A thread with a different owner")
		runTypeScriptContract(t, "moderation_bans", map[string]any{"base": a.server.URL + "/content", "owner": token, "reader": readerToken, "ownerID": owner.ID, "readerID": reader.ID, "other": other.ID}, []string{
			"BansClient.list", "BansClient.get", "BansClient.ban", "BansClient.lift", "ModerationClient.held", "ModerationClient.resolve", "ModerationClient.bannedWords", "ModerationClient.banWords", "ModerationClient.unbanWords", "ModerationClient.ipBans", "ModerationClient.banIPs", "ModerationClient.liftIPBans",
		})
	})

	t.Run("guest_filter_carryover", func(t *testing.T) {
		w := newWorld(t, func(c *ck.Config) {
			c.Content.EntityKinds["tag"] = kinds.EntityKind{Route: "tags", MembershipScopes: []kinds.MembershipScope{kinds.ContentScope}}
			kind := c.Content.Kinds["article"]
			kind.Entities = []string{"tag"}
			c.Content.Kinds["article"] = kind
		})
		a := w.apps[0]
		tags, err := a.engine.Client().PostEntities(t.Context(), []entities.EntityInput{
			{Kind: "tag", Slug: "furry", Names: []entities.Name{{Language: "en", Kind: "name", Name: "Furry"}}},
		})
		must(t, err)
		a.server.Close()
		must(t, a.engine.Close(t.Context()))
		a.cfg.Content.ContentFilters = kinds.ContentFilters{AppliesTo: []string{"article"}, Domains: []kinds.Domain{
			{Name: "main", Filters: []kinds.ContentFilter{{Entity: kinds.EntityRef{Kind: "tag", Slug: "furry"}, Visible: true}}},
		}}
		a.cfg.Database.SkipMigrations = true
		a.engine, err = ck.New(t.Context(), a.cfg, a.deps)
		must(t, err)
		a.server = mountEngine(t, a.engine)
		signer, signerToken := w.person(t, 0)
		runTypeScriptContract(t, "guest_filter_carryover", map[string]any{"base": a.server.URL + "/content", "signer": signerToken, "signerID": signer.ID, "furry": string(tags[0].ID)}, []string{
			"ReaderPreferencesClient.carryGuestFilters",
		})
	})

	t.Run("discovery_entities", func(t *testing.T) {
		w := newWorld(t, func(c *ck.Config) {
			c.Content.EntityKinds["tag"] = kinds.EntityKind{Route: "tags", MembershipScopes: []kinds.MembershipScope{kinds.ContentScope}}
			c.Content.Channels.Entities = []string{"tag"}
			kind := c.Content.Kinds["article"]
			kind.Entities = []string{"tag"}
			c.Content.Kinds["article"] = kind
		})
		a := w.apps[0]
		commerce := attachBilling(t, w, a)
		startPublicationRuntime(t, a)
		owner, token, channel := ownedChannel(t, w, a, "TypeScript owned channel")
		reader, readerToken := w.person(t, 0)
		persona, err := w.auth.Persona("app")
		must(t, err)
		authtest.GrantRole(t, w.tenant[0], a.group, iam.UserSubject(owner.ID), persona.OwnerRole())
		paid, err := a.engine.Client().PostContents(t.Context(), catalog.ContentInput{Kind: "article", Access: &access.Rule{Level: access.PPV}, Versions: []catalog.VersionInput{{Languages: []string{"en"}, Text: map[string]catalog.VersionText{"en": {Title: "Purchased TypeScript library", Body: "Granted body"}}}}})
		must(t, err)
		_, err = a.engine.Client().PostContentPublish(t.Context(), paid.ID, catalog.PublishInput{})
		must(t, err)
		awaitEditionPublication(t, a, a.engine.Client(), paid.ID, paid.Versions[0].ID)
		key, err := access.VersionKey(a.cfg.Scope.AppID.String(), paid.Versions[0].ID)
		must(t, err)
		product := commerce.product(t, "typescript-library", "Library", key.String())
		customer, err := billing.ParseCustomerID(reader.ID)
		must(t, err)
		must(t, commerce.merchant.Customers().Ensure(t.Context(), []billing.CustomerID{customer}))
		grants, err := commerce.merchant.Entitlements().Grant(t.Context(), []billing.CreateEntitlementGrantParams{{CustomerID: customer, ProductID: product.ID}}, openrails.WithIdempotencyKey("typescript-access"))
		must(t, err)
		if len(grants) != 1 {
			t.Fatal("real purchased library grant absent")
		}
		foreign := publishedArticle(t, w.apps[1], "TypeScriptNeedle foreign app")
		runTypeScriptContract(t, "discovery_entities", map[string]any{"base": a.server.URL + "/content", "owner": token, "reader": readerToken, "ownerID": owner.ID, "channel": string(channel.ID), "foreign": foreign.ID, "paid": paid.ID, "paidVersion": paid.Versions[0].ID}, []string{
			"EntitiesClient.create", "EntitiesClient.update", "EntitiesClient.remove", "ChannelsClient.mine", "ChannelsClient.create", "ChannelsClient.get", "ChannelsClient.list", "ChannelsClient.update", "ChannelsClient.entities", "ChannelsClient.setEntities", "ChannelsClient.repost", "ChannelsClient.removeRepost", "ChannelsClient.contents", "ChannelsClient.remove", "DiscoveryClient.library", "DiscoveryClient.list", "DiscoveryClient.knownCards", "DiscoveryClient.search", "DiscoveryClient.typeahead", "DiscoveryClient.adminSuggestions", "DiscoveryClient.similar", "DiscoveryClient.putRanking", "DiscoveryClient.releaseDates", "DiscoveryClient.releases",
		})
	})

}
