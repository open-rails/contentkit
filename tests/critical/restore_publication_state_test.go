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
