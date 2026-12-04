# Restore

Search documents and derived counts are rebuildable. Authored content,
preferences and their revision sequence, moderation state, canonical signals
and erasure fences are durable state.

Restore a backup into a store initialized with the matching ContentKit
baseline and host schema. Preserve MigrateKit's PostgreSQL migration ledger
with the databases it tracks. The current initializer is not an upgrade tool
for snapshots taken under older feature-specific migration chains; restore
those with their matching library version before a verified host-owned import
into fresh stores.

After restoring PostgreSQL, rebuild keyword documents from the host's current
content. Entity counts and automatic covers derive from current facets on
reads.

After restoring ClickHouse, replay every subject deletion newer than the backup from the host's deletion ledger (`Engine.ReplayErasureFences`); the analytics job's daily delete then removes their rows. Reading state lives in PostgreSQL and needs no rebuild from the log.

Erasures never roll back. Replay post-backup deletions and permanent source
fences before reopening content writes; an AuthKit callback acknowledgement
means durable acceptance, not completion of downstream erasure.

## Media

The bucket is the only record of media, and it never has versioning (README "Media"): recovery inside it is the manifests' grace. A file an edit stops referencing stays in its item's folder for 7 days (a release's leftovers an hour; withdrawn, taken-down and erased files are due at once) before GC deletes it.

After restoring PostgreSQL, run `media-worker rebuild`: it refills `content_media_items` from the bucket, which wakes releases and GC. Then re-apply media erasures made after the backup (`Engine` erasure, `Jobs.Erase`) from the host's deletion ledger.

ContentKit makes no bucket copies. To restore one into a bucket, keep the gateway, the engine and the media worker stopped and:

1. **Set up a new bucket** that never had versioning: the first media write probes it and refuses every manifest and fence write otherwise (`ErrBucketVersioned`, `ErrConditionalPutRequired`). Give it ContentKit's lifecycle rules with `s3.Store.Configure` (or the equivalent server rules: abort incomplete multipart uploads after seven days, expire objects tagged `contentkit-temp=true` after seven days), upload CORS allowing `x-amz-tagging`, and the worker's tagging permissions (HOST_INTEGRATION "File retirement, deletion and erasure").
2. **Copy every object with its metadata**: user metadata (`x-amz-meta-*`), content type and cache control. A server-side copy keeps them; rclone needs `--metadata`. A gateway fence (`{kind}/{id}/public/_contentkit_erased`) that lost its `contentkit-fence: deleted` metadata reads as an erasure fence: the soft-deleted item it closes can never be restored.
3. **Replay erasures** made after the copy was taken, before anything reads the bucket. No command replays them into a restored bucket: an erased version has no catalog row left, and an erased account's lifecycle already says purged. From the host's deletion ledger, delete each erased item's folder (`{kind}/{version}/`, an account's `_accounts/{kind}/{account}/`) from the bucket.
4. **Clear the item cache**: `DELETE FROM content_media_items` in `MEDIA_CONTENT_SCHEMA` and, for the avatar primary's bucket, in `MEDIA_ACCOUNT_SCHEMA`. `rebuild` only moves a row forward by revision, so rows written after the copy was taken would stay ahead of the restored bucket: listings name files it does not hold, the next edits to those items are not recorded, and nothing rewrites the fences of items deleted after the copy.
5. **Run `media-worker rebuild`**, then start the engine, the media worker and the gateway. Each recorded item wakes its processing, release and collection; a released version the catalog says is deleted gets its fence back from its release job. Nothing re-fences other items soft-deleted after the copy was taken (an entity's avatar or cover).

Erased files remain in a copy for as long as it is kept; the privacy policy must say so.
