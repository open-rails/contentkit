package critical_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"testing"
	"time"

	ck "github.com/open-rails/contentkit"
	"github.com/open-rails/contentkit/access"
	"github.com/open-rails/contentkit/catalog"
	"github.com/open-rails/contentkit/entities"
	"github.com/open-rails/contentkit/kinds"
)

// The shipped cards never read a host's kind or tier names: a premium "video"
// card with host badges keeps its lock and a list labelled "home" keeps the
// default layout until the host's props ask otherwise.
func TestHostNeutralCardBrowser(t *testing.T) {
	if _, err := os.Stat(".browser-dist/card-layout.html"); err != nil {
		t.Fatal("build the shipped UI and critical browser harness before this selected test: pnpm --dir ../../sdk/ui build; pnpm --dir ../../sdk/ui exec vite build --config ../../tests/critical/browser/vite.config.mjs")
	}
	const kind, tier, tag = "video", "premium", "lower tag"
	w := newWorld(t, func(c *ck.Config) {
		c.Content.Tiers = append(c.Content.Tiers, tier)
		c.Content.EntityKinds["tag"] = kinds.EntityKind{Route: "tags", MembershipScopes: []kinds.MembershipScope{kinds.ContentScope}}
		c.Content.Kinds[kind] = kinds.Kind{Route: "videos", Presentation: "post", Versions: kinds.VersionRules{Languages: "one", Hidden: true}, Entities: []string{"tag"}}
	})
	a := w.apps[0]
	attachMedia(t, w, a)
	startPublicationRuntime(t, a)
	admin := a.engine.Client()
	publish := func(title string, rule access.Rule) catalog.Content {
		t.Helper()
		item, err := admin.PostContents(t.Context(), catalog.ContentInput{Kind: kind, Access: &rule,
			Versions: []catalog.VersionInput{{Languages: []string{"en"}, Text: map[string]catalog.VersionText{"en": {Title: title, Body: title}}}}})
		must(t, err)
		_, err = admin.PostContentPublish(t.Context(), item.ID, catalog.PublishInput{})
		must(t, err)
		awaitEditionPublication(t, a, admin, item.ID, item.Versions[0].ID)
		return item
	}
	open := publish("Open video", access.Rule{Level: access.Public})
	premium := publish("Premium video", access.Rule{Level: access.TierLevel, Tiers: []string{tier}})
	tags, err := admin.PostEntities(t.Context(), []entities.EntityInput{{Kind: "tag", Slug: "lower-tag", Names: []entities.Name{{Language: "en", Kind: "name", Name: tag}}}})
	must(t, err)
	_, err = admin.PutContentEntitiesShared(t.Context(), open.ID, entities.ContentEntities{Memberships: []entities.Membership{{EntityID: tags[0].ID}}}, ck.PutContentEntitiesSharedQuery{})
	must(t, err)
	listed, err := a.client("").GetContents(t.Context(), ck.GetContentsQuery{Kind: kind})
	must(t, err)
	assertCards(t, listed, open.ID, premium.ID)

	base, err := url.Parse(a.server.URL)
	must(t, err)
	mux := http.NewServeMux()
	mux.Handle("/content/", httputil.NewSingleHostReverseProxy(base))
	mux.Handle("/", http.FileServer(http.Dir(".browser-dist")))
	server := httptest.NewServer(mux)
	defer server.Close()
	fixture, err := json.Marshal(map[string]string{"url": server.URL, "kind": kind, "tier": tier, "tag": tag, "open": open.ID, "premium": premium.ID})
	must(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	command := exec.CommandContext(ctx, "node", "browser/card-layout.mjs")
	command.Env = append(os.Environ(), "CONTENTKIT_CARD_FIXTURE="+string(fixture))
	command.Cancel = func() error { return command.Process.Signal(os.Interrupt) }
	command.WaitDelay = 5 * time.Second
	var output bytes.Buffer
	command.Stdout, command.Stderr = &output, &output
	if err := command.Run(); err != nil {
		t.Fatalf("host-neutral cards: %v\n%s", err, output.String())
	}
	var receipt struct {
		Status string `json:"status"`
	}
	must(t, json.Unmarshal(bytes.TrimSpace(output.Bytes()), &receipt))
	if receipt.Status != "passed" {
		t.Fatalf("browser did not complete the card journey: %s", output.String())
	}
}
