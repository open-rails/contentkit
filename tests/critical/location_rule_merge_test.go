package critical_test

import (
	"encoding/json"
	"net/netip"
	"slices"
	"testing"

	ck "github.com/open-rails/contentkit"
	"github.com/open-rails/contentkit/catalog"
	"github.com/open-rails/contentkit/content"
	"github.com/open-rails/contentkit/entities"
	"github.com/open-rails/contentkit/kinds"
)

// A tag's location rule follows the tag into a merge: the survivor carries
// the merged tag's content, so the rule covers the survivor.
func TestLocationRulesFollowEntityMerges(t *testing.T) {
	w := newWorld(t, func(cfg *ck.Config) {
		cfg.Content.EntityKinds["tag"] = kinds.EntityKind{Route: "tags"}
		article := cfg.Content.Kinds["article"]
		article.Entities = []string{"tag"}
		cfg.Content.Kinds["article"] = article
	})
	a := w.apps[0]
	admin := a.engine.Client()
	tags, err := admin.PostEntities(t.Context(), []entities.EntityInput{
		{Kind: "tag", Slug: "merged-away", Names: []entities.Name{{Language: "en", Kind: "name", Name: "Merged away"}}},
		{Kind: "tag", Slug: "survivor", Names: []entities.Name{{Language: "en", Kind: "name", Name: "Survivor"}}},
	})
	must(t, err)
	from, into := tags[0].ID, tags[1].ID
	tagged := func(title string, tag entities.EntityID) catalog.Content {
		item := publishedArticle(t, a, title)
		_, err := admin.PutContentEntitiesShared(t.Context(), item.ID, entities.ContentEntities{Memberships: []entities.Membership{{EntityID: tag}}}, ck.PutContentEntitiesSharedQuery{})
		must(t, err)
		return item
	}
	merged, survivor := tagged("Tagged with the merged tag", from), tagged("Tagged with the survivor", into)
	blocked := a.engine.VisitorClient(netip.MustParseAddr("203.0.113.45"), "")
	visible := func(item catalog.Content) bool {
		t.Helper()
		_, err := blocked.GetContent(t.Context(), item.ID, ck.GetContentQuery{})
		if err == nil {
			return true
		}
		requireError(t, err, 404, "not_found")
		return false
	}
	rule, err := admin.PostModerationLocationRules(t.Context(), content.LocationRuleInput{Locations: []content.LocationEntry{{Network: "203.0.113.0/24"}}, Target: "entities", EntityIDs: []string{string(from)}, Domains: []string{"main"}, Enabled: true})
	must(t, err)
	if visible(merged) || !visible(survivor) {
		t.Fatal("tag rule did not cover only the tagged article")
	}
	t.Run("CK-J07-S67_tag_rule_follows_merge", func(t *testing.T) {
		_, err := admin.PostEntityMerge(t.Context(), string(from), entities.MergeInput{Into: into})
		must(t, err)
		if visible(merged) || visible(survivor) {
			t.Fatal("tag rule stopped covering the merged tag's content, or missed the survivor's")
		}
		rules, err := admin.GetModerationLocationRules(t.Context(), ck.GetModerationLocationRulesQuery{})
		must(t, err)
		i := slices.IndexFunc(rules.Items, func(r content.LocationRule) bool { return r.ID == rule.ID })
		if i < 0 || !slices.Equal(rules.Items[i].EntityIDs, []string{string(into)}) || len(rules.Items[i].Targets) != 1 || rules.Items[i].Targets[0].ID != string(into) {
			t.Fatalf("rule still targets the merged tag: %+v", rules.Items)
		}
		history, err := admin.GetModerationLocationRuleHistory(t.Context(), rule.ID, ck.GetModerationLocationRuleHistoryQuery{Limit: 10})
		must(t, err)
		var merged content.LocationRule
		if len(history.Items) != 2 || history.Items[0].Action != "update" {
			t.Fatalf("the merge's target change has no history: %+v", history.Items)
		}
		must(t, json.Unmarshal(history.Items[0].Snapshot, &merged))
		if !slices.Equal(merged.EntityIDs, []string{string(into)}) {
			t.Fatalf("the merge's history snapshot names %v", merged.EntityIDs)
		}
		for _, h := range history.Items {
			if len(h.Targets) != 1 || h.Targets[0].Name != "Survivor" {
				t.Fatalf("the history does not name the rule's target: %+v", h.Targets)
			}
		}
		// A form saved from before the merge names the merged tag: it targets the survivor.
		stale := []string{string(from)}
		updated, err := admin.PatchModerationLocationRule(t.Context(), rule.ID, content.LocationRuleUpdate{EntityIDs: &stale})
		must(t, err)
		if !slices.Equal(updated.EntityIDs, []string{string(into)}) {
			t.Fatalf("stale save targeted the merged tag: %+v", updated)
		}
	})
	must(t, admin.DeleteModerationLocationRule(t.Context(), rule.ID))
	if !visible(merged) || !visible(survivor) {
		t.Fatal("deleting the rule did not restore both articles")
	}
}
