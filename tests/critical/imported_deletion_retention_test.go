package critical_test

import (
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/authkit/authtest"
	"github.com/open-rails/contentkit/access"
	"github.com/open-rails/contentkit/catalog"
	"github.com/open-rails/contentkit/contentref"
	"github.com/open-rails/contentkit/entities"
	"github.com/open-rails/contentkit/importer"
)

// A deletion an import brings without its time keeps no deletion time, and
// its retention still ends: it counts from when ContentKit recorded the
// deletion, never from a time the import would have to invent.
func TestImportedDeletionRetention(t *testing.T) {
	w := newWorld(t)
	a := w.apps[0]
	attachMedia(t, w, a)
	startPublicationRuntime(t, a)
	admin, ctx := a.engine.Client(), t.Context()
	app := a.cfg.Scope.AppID.String()
	qs := pgx.Identifier{w.schema}.Sanitize()
	imported := func(t *testing.T, b importer.Batch) importer.Result {
		t.Helper()
		res, err := admin.PostImport(ctx, b)
		must(t, err)
		if len(res.Failed) != 0 {
			t.Fatalf("import refused records: %+v", res)
		}
		return res
	}
	row := func(t *testing.T, table, id, cond string) bool {
		t.Helper()
		var ok bool
		must(t, w.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM `+qs+`.`+table+` WHERE tenant_id = $1 AND id = $2 AND `+cond+`)`, app, id).Scan(&ok))
		return ok
	}
	version := func(external, language, state string) importer.VersionRecord {
		return importer.VersionRecord{ExternalID: external, Languages: []string{language}, State: state,
			Text: map[string]catalog.VersionText{language: {Title: external}}}
	}

	t.Run("CK-J27-S18_channel_deleted_by_an_import_loses_its_media_after_retention", func(t *testing.T) {
		owner := authtest.NewUser(t, a.tenant)
		owner.TOTP = authtest.EnrollTOTP(t, a.tenant, owner)
		channel := contentref.NewID()
		record := importer.ChannelRecord{ExternalID: "channel", ID: channel, Slug: "deleted-" + channel[len(channel)-12:], OwnerUserID: owner.ID,
			State: string(entities.StateActive)}
		imported(t, importer.Batch{Source: "unknown-deletion-times", Channels: []importer.ChannelRecord{record}})
		record.State = string(entities.StateDeleted)
		imported(t, importer.Batch{Source: "unknown-deletion-times", Channels: []importer.ChannelRecord{record}})
		if !row(t, "content_entities", channel, "state = 'deleted' AND deleted_at IS NULL") {
			t.Fatal("a channel deleted by an import was dated or not deleted")
		}
		runContentPurge(t, w, a)
		if !row(t, "content_entities", channel, "media_purged_at IS NULL") {
			t.Fatal("a channel deleted by an import lost its media before its retention")
		}
		// Entity retention runs on the wall clock: the deletion was recorded a
		// day past its retention ago.
		_, err := w.pool.Exec(ctx, `UPDATE `+qs+`.content_entities SET deletion_recorded_at = $3 WHERE tenant_id = $1 AND id = $2`,
			app, channel, time.Now().Add(-entities.DefaultDeletedRetention-24*time.Hour))
		must(t, err)
		runContentPurge(t, w, a)
		if !row(t, "content_entities", channel, "media_purged_at IS NOT NULL AND deleted_at IS NULL") {
			t.Fatal("a channel deleted by an import at an unknown time kept its media past retention")
		}
	})

	t.Run("CK-J27-S18_content_and_version_deletions_of_unknown_time_are_purged_after_retention", func(t *testing.T) {
		recorded := time.Now()
		public := &access.Rule{Level: access.Public}
		res := imported(t, importer.Batch{Source: "unknown-deletion-times", Contents: []importer.ContentRecord{
			{ExternalID: "deleted", Kind: "article", State: catalog.StateDeleted, Access: public,
				Versions: []importer.VersionRecord{version("deleted/version", "en", catalog.StatePublished)}},
			{ExternalID: "kept", Kind: "gallery", State: catalog.StateDraft, Access: public,
				Versions: []importer.VersionRecord{version("kept/en", "en", catalog.StatePublished), version("kept/de", "de", catalog.StateDeleted)}},
		}})
		deleted, kept, deletedVersion := res.IDs[importer.RecordContent]["deleted"], res.IDs[importer.RecordContent]["kept"], res.IDs[importer.RecordVersion]["kept/de"]
		if !row(t, "content_items", deleted, "state = 'deleted' AND deleted_at IS NULL") || !row(t, "content_versions", deletedVersion, "state = 'deleted' AND deleted_at IS NULL") {
			t.Fatal("an imported deletion of unknown time was dated or not deleted")
		}
		// Within retention of when the deletion was recorded, both are kept.
		w.clock.set(recorded.Add(catalog.DefaultDeletedRetention - time.Hour))
		runContentPurge(t, w, a)
		if !row(t, "content_items", deleted, "true") || !row(t, "content_versions", deletedVersion, "true") {
			t.Fatal("an imported deletion of unknown time was purged before its retention")
		}
		// Once retention since the record has passed, both are erased. The
		// channel subtest runs first: this moves the application clock on.
		w.clock.set(time.Now().Add(catalog.DefaultDeletedRetention + time.Minute))
		runContentPurge(t, w, a)
		if row(t, "content_items", deleted, "true") || row(t, "content_versions", deletedVersion, "true") {
			t.Fatal("an imported deletion of unknown time outlived its retention")
		}
		if !row(t, "content_items", kept, "state = 'draft'") {
			t.Fatal("the purge took content that is not deleted")
		}
	})
}
