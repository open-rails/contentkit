package critical_test

import (
	"net/netip"
	"slices"
	"strings"
	"testing"

	ck "github.com/open-rails/contentkit"
	"github.com/open-rails/contentkit/catalog"
	"github.com/open-rails/contentkit/content"
)

// A rule's soft-deleted target is listed, so an edit saving the listed
// targets keeps it, and restoring the item leaves it covered.
func TestLocationRuleKeepsDeletedTargets(t *testing.T) {
	w := newWorld(t)
	a := w.apps[0]
	admin := a.engine.Client()
	gone, kept := publishedArticle(t, a, "Deleted target"), publishedArticle(t, a, "Live target")
	rule, err := admin.PostModerationLocationRules(t.Context(), content.LocationRuleInput{Locations: []content.LocationEntry{{Network: "203.0.113.0/24"}}, Target: "content", ContentIDs: []string{gone.ID, kept.ID}, Domains: []string{"main"}, Enabled: true})
	must(t, err)
	t.Run("CK-J07-S68_edit_keeps_deleted_target_covered", func(t *testing.T) {
		version := gone.Versions[0].ID
		must(t, admin.DeleteVersion(t.Context(), version))
		rules, err := admin.GetModerationLocationRules(t.Context(), ck.GetModerationLocationRulesQuery{})
		must(t, err)
		i := slices.IndexFunc(rules.Items, func(r content.LocationRule) bool { return r.ID == rule.ID })
		if i < 0 {
			t.Fatal("rule missing")
		}
		listed := rules.Items[i].Targets
		want := []content.LocationRuleTarget{{ID: gone.ID, Kind: "article", Title: "Deleted target", Deleted: true}, {ID: kept.ID, Kind: "article", Title: "Live target"}}
		slices.SortFunc(want, func(x, y content.LocationRuleTarget) int { return strings.Compare(x.ID, y.ID) })
		if !slices.Equal(listed, want) {
			t.Fatalf("targets = %+v, want %+v", listed, want)
		}
		// The admin dialog saves the targets it lists with an edited note.
		ids := []string{}
		for _, target := range listed {
			ids = append(ids, target.ID)
		}
		note := "note only"
		_, err = admin.PatchModerationLocationRule(t.Context(), rule.ID, content.LocationRuleUpdate{Note: &note, ContentIDs: &ids})
		must(t, err)
		_, err = admin.PatchVersion(t.Context(), version, catalog.VersionInput{State: "published"})
		must(t, err)
		awaitEditionPublication(t, a, admin, gone.ID, version)
		_, err = a.engine.VisitorClient(netip.MustParseAddr("203.0.113.45"), "").GetContent(t.Context(), gone.ID, ck.GetContentQuery{})
		requireError(t, err, 404, "not_found")
		_, err = a.engine.VisitorClient(netip.MustParseAddr("203.0.114.45"), "").GetContent(t.Context(), gone.ID, ck.GetContentQuery{})
		must(t, err)
	})
	must(t, admin.DeleteModerationLocationRule(t.Context(), rule.ID))
}

func TestLocationRulePathIDs(t *testing.T) {
	w := newWorld(t)
	admin, ctx := w.apps[0].engine.Client(), t.Context()
	rule, err := admin.PostModerationLocationRules(ctx, content.LocationRuleInput{
		Locations: []content.LocationEntry{{Country: "GB"}}, Target: "site", Domains: []string{"main"},
	})
	must(t, err)
	note := "valid update"
	for _, op := range []struct {
		name string
		call func(string) error
	}{
		{"patch", func(id string) error {
			_, err := admin.PatchModerationLocationRule(ctx, id, content.LocationRuleUpdate{Note: &note})
			return err
		}},
		{"history", func(id string) error {
			_, err := admin.GetModerationLocationRuleHistory(ctx, id, ck.GetModerationLocationRuleHistoryQuery{})
			return err
		}},
		{"delete", func(id string) error { return admin.DeleteModerationLocationRule(ctx, id) }},
	} {
		t.Run(op.name, func(t *testing.T) {
			must(t, op.call(rule.ID))
			requireError(t, op.call("not-a-rule-id"), 400, ck.CodeInvalidRequest)
		})
	}
}
