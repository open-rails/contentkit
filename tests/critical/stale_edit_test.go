package critical_test

import (
	"slices"
	"testing"
	"time"

	ck "github.com/open-rails/contentkit"
	"github.com/open-rails/contentkit/catalog"
	"github.com/open-rails/contentkit/entities"
	"github.com/open-rails/contentkit/kinds"
)

// An edit naming the revision it was made against is refused (409) once
// another editor changed the record, and changes nothing.
func TestStaleEditsAreRefused(t *testing.T) {
	w := newWorld(t, func(cfg *ck.Config) { cfg.Content.EntityKinds["tag"] = kinds.EntityKind{Route: "tags"} })
	a := w.apps[0]
	admin := a.engine.Client()
	t.Run("CK-J03-S75_stale_entity_and_version_edits_are_refused", func(t *testing.T) {
		made, err := admin.PostEntities(t.Context(), []entities.EntityInput{{Kind: "tag", Slug: "stale-edit", Names: []entities.Name{{Language: "en", Kind: "name", Name: "Stale edit"}}}})
		must(t, err)
		id := string(made[0].ID)
		read, err := admin.GetManageEntity(t.Context(), id, ck.GetManageEntityQuery{})
		must(t, err)
		base := read.Revision
		other := append(slices.Clone(read.Names), entities.Name{Language: "en", Kind: "alias", Name: "Other editor"})
		_, err = admin.PatchEntity(t.Context(), id, entities.EntityUpdate{Names: other, Revision: &base})
		must(t, err)
		mine := append(slices.Clone(read.Names), entities.Name{Language: "en", Kind: "alias", Name: "Stale editor"})
		_, err = admin.PatchEntity(t.Context(), id, entities.EntityUpdate{Names: mine, Revision: &base})
		requireError(t, err, 409, "conflict")
		after, err := admin.GetManageEntity(t.Context(), id, ck.GetManageEntityQuery{})
		must(t, err)
		if !slices.ContainsFunc(after.Names, func(n entities.Name) bool { return n.Name == "Other editor" }) || slices.ContainsFunc(after.Names, func(n entities.Name) bool { return n.Name == "Stale editor" }) {
			t.Fatalf("a stale entity edit changed names: %+v", after.Names)
		}

		item := publishedArticle(t, a, "Stale version text")
		vid := item.Versions[0].ID
		version, err := getVersion(t.Context(), admin, vid)
		must(t, err)
		if version.Revision == 0 {
			t.Fatal("editors receive no version revision")
		}
		start := version.Revision
		text := func(title string) map[string]catalog.VersionText {
			return map[string]catalog.VersionText{"en": {Title: title, Body: "Published body: Stale version text"}}
		}
		saved, err := admin.PatchVersion(t.Context(), vid, catalog.VersionInput{Text: text("Other editor's title"), Revision: &start})
		must(t, err)
		if saved.Revision <= start {
			t.Fatalf("an edit did not advance the version revision: %d after %d", saved.Revision, start)
		}
		_, err = admin.PatchVersion(t.Context(), vid, catalog.VersionInput{Text: text("Stale title"), Revision: &start})
		requireError(t, err, 409, "conflict")
		current, err := getVersion(t.Context(), admin, vid)
		must(t, err)
		if current.Text["en"].Title != "Other editor's title" {
			t.Fatalf("a stale version edit changed the text: %+v", current.Text)
		}
	})
	t.Run("CK-J03-S76_release_bookkeeping_is_not_an_edit", func(t *testing.T) {
		startPublicationRuntime(t, a)
		item, err := admin.PostContents(t.Context(), catalog.ContentInput{Kind: "article", Versions: []catalog.VersionInput{{Languages: []string{"en"}, Text: map[string]catalog.VersionText{"en": {Title: "Edited while released", Body: "Body"}}}}})
		must(t, err)
		vid := item.Versions[0].ID
		// The editor's view as the publish answers it, before its release runs.
		published, err := admin.PostContentPublish(t.Context(), item.ID, catalog.PublishInput{})
		must(t, err)
		itemRevision, versionRevision := published.Revision, published.Versions[0].Revision
		awaitEditionPublication(t, a, admin, item.ID, vid)
		// The content edit goes first: a version edit advances its content's
		// revision too.
		comments := "closed"
		_, err = admin.PatchContent(t.Context(), item.ID, catalog.ContentPatch{Comments: &comments, Revision: &itemRevision})
		must(t, err)
		_, err = admin.PatchVersion(t.Context(), vid, catalog.VersionInput{Text: map[string]catalog.VersionText{"en": {Title: "Edited after release", Body: "Body"}}, Revision: &versionRevision})
		must(t, err)
		// Withdrawing the release is bookkeeping too.
		unpublished, err := admin.PostContentUnpublish(t.Context(), item.ID)
		must(t, err)
		versionRevision = unpublished.Versions[0].Revision
		waitForWithin(t, 45*time.Second, func() bool {
			wakeDuePublicationJobs(t, a)
			v, err := getVersion(t.Context(), admin, vid)
			must(t, err)
			return !v.Live
		})
		_, err = admin.PatchVersion(t.Context(), vid, catalog.VersionInput{Text: map[string]catalog.VersionText{"en": {Title: "Edited after withdrawal", Body: "Body"}}, Revision: &versionRevision})
		must(t, err)
	})
}
