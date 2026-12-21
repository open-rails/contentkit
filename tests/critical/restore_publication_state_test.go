package critical_test

import (
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	ck "github.com/open-rails/contentkit"
	"github.com/open-rails/contentkit/catalog"
	"github.com/open-rails/contentkit/channels"
	"github.com/open-rails/contentkit/entities"
)

// A restore brings an item back in the state it was deleted from: one
// unpublished before its deletion comes back a draft, though it was once
// published, and a published one comes back published.
func TestRestoreKeepsPublicationState(t *testing.T) {
	w := newWorld(t)
	a := w.apps[0]
	startPublicationRuntime(t, a)
	admin, reader := a.engine.Client(), a.client("")
	article := func(t *testing.T, channel, title string) catalog.Content {
		t.Helper()
		item, err := admin.PostContents(t.Context(), catalog.ContentInput{Kind: "article", ChannelID: channel,
			Versions: []catalog.VersionInput{{Languages: []string{"en"}, Text: map[string]catalog.VersionText{"en": {Title: title, Body: "Body of " + title}}}}})
		must(t, err)
		_, err = admin.PostContentPublish(t.Context(), item.ID, catalog.PublishInput{})
		must(t, err)
		awaitEditionPublication(t, a, admin, item.ID, item.Versions[0].ID)
		return item
	}
	unpublish := func(t *testing.T, id string) {
		t.Helper()
		_, err := admin.PostContentUnpublish(t.Context(), id)
		must(t, err)
		awaitDuePublications(t, a)
	}
	state := func(t *testing.T, id string) string {
		t.Helper()
		got, err := admin.GetManage(t.Context(), ck.GetManageQuery{Ids: []string{id}})
		must(t, err)
		if len(got) != 1 {
			t.Fatalf("management read of %s: %+v", id, got)
		}
		return got[0].State
	}
	hidden := func(t *testing.T, id string) {
		t.Helper()
		_, err := reader.GetContent(t.Context(), id, ck.GetContentQuery{})
		requireError(t, err, 404, "not_found")
	}

	t.Run("CK-J08-S14_restoring_its_version_keeps_an_unpublished_item_a_draft", func(t *testing.T) {
		item := article(t, "", "Unpublished, then its last edition deleted")
		version := item.Versions[0].ID
		unpublish(t, item.ID)
		must(t, admin.DeleteVersion(t.Context(), version))
		if got := state(t, item.ID); got != catalog.StateDeleted {
			t.Fatalf("deleting the last edition left its parent %s", got)
		}
		_, err := admin.PatchVersion(t.Context(), version, catalog.VersionInput{State: catalog.StatePublished})
		must(t, err)
		awaitDuePublications(t, a)
		if got := state(t, item.ID); got != catalog.StateDraft {
			t.Fatalf("restored as %s; it was deleted a draft", got)
		}
		hidden(t, item.ID)
	})
	t.Run("CK-J08-S14_restoring_its_channel_brings_each_item_back_as_it_was_deleted", func(t *testing.T) {
		_, _, channel := ownedChannel(t, w, a, "Restored channel")
		id := string(channel.ID)
		draft, live := article(t, id, "Unpublished channel post"), article(t, id, "Published channel post")
		unpublish(t, draft.ID)
		must(t, admin.DeleteChannel(t.Context(), id))
		for _, item := range []catalog.Content{draft, live} {
			if got := state(t, item.ID); got != catalog.StateDeleted {
				t.Fatalf("deleting the channel left %s %s", item.ID, got)
			}
		}
		active := entities.StateActive
		_, err := admin.PatchChannel(t.Context(), id, channels.Update{State: &active})
		must(t, err)
		awaitDuePublications(t, a)
		if got := state(t, draft.ID); got != catalog.StateDraft {
			t.Fatalf("unpublished post restored as %s; it was deleted a draft", got)
		}
		hidden(t, draft.ID)
		if got := state(t, live.ID); got != catalog.StatePublished {
			t.Fatalf("published post restored as %s", got)
		}
		waitForWithin(t, 45*time.Second, func() bool {
			wakeDuePublicationJobs(t, a)
			got, err := reader.GetContent(t.Context(), live.ID, ck.GetContentQuery{})
			return err == nil && got.Live
		})
	})
}

func TestChannelRestoreSkipsClaimedPost(t *testing.T) {
	w := newWorld(t)
	a := w.apps[0]
	attachMedia(t, w, a)
	admin := a.engine.Client()
	_, _, channel := ownedChannel(t, w, a, "Channel with a claimed post")
	id := string(channel.ID)
	var posts []catalog.Content
	for _, title := range []string{"Claimed post", "Restorable post one", "Restorable post two"} {
		item, err := admin.PostContents(t.Context(), catalog.ContentInput{Kind: "article", ChannelID: id,
			Versions: []catalog.VersionInput{{Languages: []string{"en"}, Text: map[string]catalog.VersionText{"en": {Title: title, Body: "Body of " + title}}}}})
		must(t, err)
		posts = append(posts, item)
	}
	state := func(t *testing.T, id string) string {
		t.Helper()
		got, err := admin.GetManage(t.Context(), ck.GetManageQuery{Ids: []string{id}})
		must(t, err)
		if len(got) != 1 {
			t.Fatalf("management read of %s: %+v", id, got)
		}
		return got[0].State
	}
	must(t, admin.DeleteChannel(t.Context(), id))
	for _, item := range posts {
		if got := state(t, item.ID); got != catalog.StateDeleted {
			t.Fatalf("deleting the channel left %s %s", item.ID, got)
		}
	}
	_, err := w.pool.Exec(t.Context(), `UPDATE `+pgx.Identifier{w.schema, "content_versions"}.Sanitize()+` SET purge_claimed_at = now() WHERE id = $1`, posts[0].Versions[0].ID)
	must(t, err)
	active := entities.StateActive
	for attempt := range 2 {
		_, err := admin.PatchChannel(t.Context(), id, channels.Update{State: &active})
		requireError(t, err, 409, "conflict")
		if got := state(t, posts[0].ID); got != catalog.StateDeleted {
			t.Fatalf("attempt %d: claimed post is %s; want deleted", attempt, got)
		}
		for _, item := range posts[1:] {
			if got := state(t, item.ID); got != catalog.StateDraft {
				t.Fatalf("attempt %d: post %s restored as %s; it was deleted a draft", attempt, item.ID, got)
			}
		}
	}
}

func TestCatalogSlugsFollowReleasedVersions(t *testing.T) {
	w := newWorld(t)
	a := w.apps[0]
	startPublicationRuntime(t, a)
	ctx := t.Context()
	admin, reader := a.engine.Client(), a.client("")
	version := func(language, title string) catalog.VersionInput {
		return catalog.VersionInput{Languages: []string{language}, Text: map[string]catalog.VersionText{
			language: {Title: title, Body: "Body"},
		}}
	}
	item, err := admin.PostContents(ctx, catalog.ContentInput{Kind: "gallery", Versions: []catalog.VersionInput{version("en", "First edition")}})
	must(t, err)
	first := item.Versions[0].ID
	preview, err := admin.GetCode(ctx, item.Code, ck.GetCodeQuery{})
	must(t, err)
	if preview.ContentID != item.ID || preview.Path != "/en/galleries/"+item.Code || preview.Slug != "" || len(preview.Slugs) != 0 {
		t.Errorf("draft preview by code = %+v, want the draft with no title slug", preview)
	}
	_, err = reader.GetCode(ctx, item.Code, ck.GetCodeQuery{})
	requireError(t, err, 404, "not_found")
	_, err = admin.PostContentPublish(ctx, item.ID, catalog.PublishInput{})
	must(t, err)
	awaitEditionPublication(t, a, admin, item.ID, first)
	check := func(stage, english, german string) {
		t.Helper()
		link, err := reader.GetCode(ctx, item.Code, ck.GetCodeQuery{Lang: "de"})
		must(t, err)
		detail, err := reader.GetContent(ctx, item.ID, ck.GetContentQuery{})
		must(t, err)
		wantPath := "/de/galleries/" + item.Code + "/" + english
		if german != "" {
			wantPath = "/de/galleries/" + item.Code + "/" + german
		}
		if link.ContentID != item.ID || link.Path != wantPath || link.Slug != english || link.Slugs["en"] != english || link.Slugs["de"] != german ||
			detail.Code != item.Code || detail.Slug != english || detail.Slugs["en"] != english || detail.Slugs["de"] != german {
			t.Errorf("%s: code path %q with slugs %q %v, detail slug %q %v, want path %q and en=%q de=%q",
				stage, link.Path, link.Slug, link.Slugs, detail.Slug, detail.Slugs, wantPath, english, german)
		}
	}
	check("first publication", "first-edition", "")
	draft, err := admin.PostContentVersions(ctx, item.ID, version("de", "Secret title"))
	must(t, err)
	check("draft language", "first-edition", "")
	edited, err := admin.GetContent(ctx, item.ID, ck.GetContentQuery{V: draft.Code})
	must(t, err)
	if edited.SelectedVersionID != draft.ID || edited.Title != "Secret title" {
		t.Errorf("editor selected %s (%q), want draft %s", edited.SelectedVersionID, edited.Title, draft.ID)
	}
	_, err = admin.PatchVersion(ctx, draft.ID, catalog.VersionInput{State: catalog.StatePublished})
	must(t, err)
	awaitEditionPublication(t, a, admin, item.ID, draft.ID)
	check("second language released", "first-edition", "secret-title")
	_, err = admin.PatchVersion(ctx, draft.ID, catalog.VersionInput{State: catalog.StateDraft})
	must(t, err)
	awaitDuePublications(t, a)
	check("second language withdrawn", "first-edition", "")

	next := version("en", "Second edition")
	next.State = catalog.StatePublished
	second, err := admin.PostContentVersions(ctx, item.ID, next)
	must(t, err)
	awaitEditionPublication(t, a, admin, item.ID, second.ID)
	_, err = admin.PutContentVersionsOrder(ctx, item.ID, catalog.OrderInput{IDs: []string{second.ID, first, draft.ID}})
	must(t, err)
	check("reordered", "second-edition", "")
	_, err = admin.PutContentVersionsOrder(ctx, item.ID, catalog.OrderInput{IDs: []string{first, second.ID, draft.ID}})
	must(t, err)
	check("original order restored", "first-edition", "")
	must(t, admin.DeleteVersion(ctx, first))
	awaitDuePublications(t, a)
	check("first in order deleted", "second-edition", "")
	_, err = admin.PatchVersion(ctx, first, catalog.VersionInput{State: catalog.StatePublished})
	must(t, err)
	awaitEditionPublication(t, a, admin, item.ID, first)
	check("first in order restored", "first-edition", "")
}
