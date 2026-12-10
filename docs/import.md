# Bulk import

Legacy importers write through `POST /v1/import` (route group `import`, staff
permission `root:import:write`; Go: `Client.PostImport`), never into
ContentKit's tables. The body is an `importer.Batch`; its wire types are in
[`api/openapi.json`](../api/openapi.json).

## Identity and convergence

- Every record with an identity carries `external_id`, scoped by the batch's
  `source` and its entity (`content`, `version`, `group`, `channel`, `comment`, `poll`,
  `poll_option`) in `content_external_ids`. Re-sending a record updates what
  changed and writes nothing when nothing did; it is never duplicated.
- `id` (a UUIDv7) is kept when the external id is new; derive it with
  `contentref.LegacyID` so media folders survive a re-import into a fresh
  store. An external id already imported under another id is a `conflict`.
- References name a record by `id` or `external_id`
  (`{"external_id": "folder:123"}`); `target` names a `content`, `version`,
  `group`, `channel` or `comment`, as the section allows.
- Collections given replace what is stored (creators, version text,
  names, group text, poll options); omitted ones stay.
  Versions not listed stay. `memberships` replace a content item's
  memberships in the group `kinds` they name.
- Content `code` and group `code` keep an existing content code; a version's
  `code` keeps its version code (`?v=`). Without one, a stored record keeps
  its code and a new one is assigned one; a code another record holds is a
  conflict.
- `aliases` record the old site's identifiers; hosts 301 old URLs through
  `POST /v1/codes/aliases` (`Client.PostCodesAliases`), which answers each
  `(source, kind, key)` with `found` (link, canonical path, locator),
  `not_found` (unknown or hidden) or `gone` (removed), following merges.
- Raw opens and legacy aggregate counters are not importable. Preserve existing
  bookmarks in `legacy_reading`: target a content item or version, name the
  account, and send the source's first and last read times and progress (of
  `progress_max`). They merge into the account's reading state by maximum and
  latest; progress reaching `progress_max`, or `completed`, is a finished read.
  Without `first_read_at` the first day is unknown, never the last read's, and
  stays unknown as later reads merge. They never count toward popularity.
- A record is the whole truth: a content record's `access` and each version's `state` are required, and a record without them is refused (`invalid`), never defaulted, so a replay cannot drop a paywall. `comments` defaults to the kind's.
- Times are the source's. One a record leaves out is unknown and stays unknown, never the import's instant; a re-sent record that leaves one out keeps the stored time. A published content item or version with neither `publish_at` nor `published_at` was published at an unknown time: once released it is live (`released` with no `live_from`), it lists after every dated item, newest or oldest first, and it falls in no dated window (release days, date filters, the releases feed; trending treats it as live for the whole window). Its first publication is the source's, so its release emits no `content.published` or `version.published`. A deleted record without `deleted_at` is deleted all the same and keeps no deletion time; its retention counts from when ContentKit recorded the deletion.
- Imported content is trusted: not screened, approved. Its bodies are not trusted HTML: version bodies run through `Deps.BodySanitizer` (default: every tag stripped) and comment bodies through `Deps.TextProcessor`, as authored ones do. 
- Account ids (`user_id`, `owner_user_id`, creators) are stored as an authenticated subject carries them: trimmed, a UUID in its canonical lowercase form. A favorite's `user_id` must be a UUID; another is `invalid`. A vote's `ip` is stored as a live anonymous vote keys it, so a live vote from that address finds it: its IPv4 address (an IPv4-mapped one unmapped) or its IPv6 /64; one that is not an address is `invalid`. A signed-out reaction carries `anonymous_key`, the source's stable key for that reactor (at most 256 bytes; a keyed hash of its address, not the address): only its hash is stored, as the reaction's `anonymous_actor_id`, so a record re-sent with the same key updates the same reaction. Live signed-out reactions are keyed by the browser's anonymous id, so an imported one never merges with one.
- Import authoring channels through `channels`, separately from descriptive `entities`. A channel's AuthKit group is always its own id: an import never names or moves it. After committing channel identity, ContentKit provisions the group synchronously, or verifies the live one; a provider failure is reported for that record. Retry the same external ID to finish without creating another channel or group.
- Records naming an erased person (an interaction's author, a content creator, a channel owner) fail (`erased`).
- A record gone from the source is deleted only by a `deletes` record (`entity`: content, version, group, channel, comment or poll; `external_id`), never by its absence from a batch. It deletes as the delete route does; one already deleted (or since erased) stays as it is, so re-sending converges. An external id this source never imported deletes nothing: the result's `unmapped` lists it (`index`, `entity`, `external_id`), and `written` does not count it.
- A persistent sync finds those deletes with `POST /v1/import/external-ids`
  (`{source, lists: [{entity, cursor, limit}]}`): per entity, the external ids
  the source's imports hold with their ids and `deleted`, in external id
  order, up to 10,000 a page. Send a delete for each one not deleted that the
  source no longer has.
- A version's id never equals a content's id, its own or another's: the import refuses one that does (`invalid`), since an entitlement key names one id.

## Order and failures

Sections are written in order: entities, channels, contents, memberships,
aliases, comments, reactions, favorites, polls, votes, legacy reading,
deletes; a
record may name what an earlier section or call wrote. Each section runs in
transactions of up to 1000 records. Comments, reactions, favorites and votes
that fail on their own (an invalid value, no user, an erased person, an
option of another poll) are refused first. The rest are written all at once,
else in halves, each in its own savepoint and halved again until a record
that fails is alone, so the result lists only the records that failed
(`section`, `index`, `external_id`, `code`, `error`) and the rest commit.
Fix the cause and send them, or the whole batch, again. A batch holds at
most 20,000 records.

Re-sent
records of merged entities are accepted without writing and counted in
`merged`, not `skipped`. References resolve to the survivor; a delete of a
merged entity deletes nothing and is counted in `merged`. `ids` still
reports only written records. Products and prices are managed through
OpenRails, not the ContentKit import.

## After an import

Imports update content facets and interaction counts in their writing
transactions, and queue search-document updates. Entity counts and automatic
covers derive from current facets on reads; there is no periodic recount.

A recount reads every row of each target a chunk touched, so a long import
that touches the same popular targets in batch after batch can set
`defer_recounts`. Its comments, reactions, favorites, votes and comment
deletes then queue their targets (counts, reply counts, poll option counts)
instead of recounting them, and those counts lag until the importer drains the
queue: nothing drains it on its own. At the end, send batches with `recount`
(up to 1000 each, records optional) until `recounts_queued` is 0. Each
recounts the oldest queued targets and takes them off the queue (`recounted`),
and the counts then include every row, live writes made meanwhile among them.
A target an import holds or queues again during a recount stays queued for
the next one. A target whose recount fails stays queued too and is counted in
`recounts_failed`; the recount moves on to the targets after it, and the
batch's records are unaffected. One drain at a time is enough: drains in parallel take the
same oldest targets.
Channel lifecycle changes finish through direct idempotent AuthKit calls. There
is no channel-sync worker. Incomplete channels remain unavailable for authoring.

## Media

Media is not part of the batch. Fill each imported version's folder, named by the version's id alone, through
the upload routes, as the host (`Engine.Client()`) or an application holding
`root:content:write`:

```go
out, err := client.IngestMedia(ctx, nil, media.RefBody{Kind: "gallery", ID: versionID},
	operationID, []contentkit.MediaFile{{Path: "originals/0001.png", Type: "image/png", Body: f}})
```

`IngestMedia` presigns each file, uploads it (one PUT or multipart parts) and
commits the folder in one operation; sending the files again (a new
`operationID`) uploads nothing the folder already holds. A file whose `From`
names a key of the media bucket outside ContentKit's namespaces (a legacy
export staged there) is copied server-side instead (`POST
/v1/media/upload/copy`, `root:import:write`), so no byte passes through the
importer. Derivative processing follows upload commit. Publication is separate intent and
waits for required media before making the completed version reader-visible.

A legacy gallery's sub-folders become the version's directories in the same commit: pass them to `IngestMedia` and name each page's directory. A directory's id is the importer's to derive, so a re-import finds it again:

```go
bonus := media.Directory{ID: contentref.LegacyID("legacy", "folder", folderID, createdAt), Name: "Bonus"}
out, err := client.IngestMedia(ctx, nil, ref, operationID, []contentkit.MediaFile{
	{Path: "originals/01.png", Type: "image/png", Body: top},
	{Path: "originals/01.png", Type: "image/png", Body: extra, Dir: bonus.ID},
}, bonus)
```

The directories are created, or renamed and moved to match, before the files go in. A page is named by its directory and name, so the same name in two directories is two pages, and re-sending the import (a new operation id) replaces each page with itself. The download lays the pages out as `01.png` and `Bonus/01.png`.

Import content and source media first, then write chapter start markers with
`PUT /v1/versions/{id}/segments` (`Client.PutVersionSegments`).
Each `start_page` is the source file's virtual manifest path; the chapter runs
until the next marker in manifest order. Chapters are not part of bulk
imports: the chapter route holds the source and recovered manifest locks through
the catalog commit, while an import's caller-owned transaction cannot safely
acquire them.

Every file lives in a version; versions share none. A legacy record's one
cover is ingested into each version's folder (a `Named` cover upload) and
each `VersionRecord.cover` names that version's copy, sent once the files are
in. Body images go into each version's folder too (its `Body` upload),
named as the body references them.

## Version-owned text

The parent record has shared identity, creators, channel and metadata. Titles,
summaries, bodies, aliases and original-language titles belong to each version.
An import specifies them under `versions[].text[language]`, along with that
version's explicit `external_id`. Existing editions retain their IDs on replay.
New editions start empty unless the import explicitly supplies content; no sibling
text or files are copied automatically. A reader response may expose convenient
selected-version fields, but those are read-only projections.

An English gallery and Chinese gallery edition can have wholly different image
bytes. Shared memberships omit `version`; edition-specific memberships name it.
Each edition's body resolves inline images only from that edition's uploads.

## Record shapes

| Section | Record | Keys |
|---|---|---|
| `entities` | `EntityRecord` | `external_id`, `kind`, `slug`, `scope`, `parent`, `state`, `names`, `text`, `attributes`, `cover_image` / `cover_content`, `avatar`, `code`, times |
| `channels` | `ChannelRecord` | `external_id`, `slug`, `state`, `names`, `text`, `cover_image` / `cover_content`, `avatar`, `owner_user_id`, `code`, times |
| `contents` | `ContentRecord` | `external_id`, `kind`, `state` (draft, published, deleted), `publish_at`, `published_at`, `deleted_at`, `comments` (open, closed, hidden), `access` (required), `restrictions`, `attributes`, `channel`, `creators`, `versions`, `code`, times |
| | `VersionRecord` | `external_id`, `languages`, `traits`, `label`, `state` (required), times, `access`, `attributes`, `ordinal`, `cover`, `original_title`, `original_language`, `text` |
| `memberships` | `MembershipSet` | `content`, `kinds`, `memberships` (`group`, `version`, `role`, `position`, `state`) |
| `aliases` | `AliasRecord` | `kind`, `key`, `locator`, `target` (content, group) |
| `comments` | `CommentRecord` | `external_id`, `target` (content, version), `language`, `reply_to`, `user_id` / `anon_name`, `body`, `deleted_at`, times |
| `reactions` | `ReactionRecord` | `target` (content, version, comment, group), `user_id` / `anonymous_key`, `value` |
| `favorites` | `FavoriteRecord` | `target` (content, version), `user_id`, `removed` |
| `polls` | `PollRecord` | `external_id`, `kind`, `question`, `language`, `image`, `active`, `live_at`, `closes_at`, `deleted_at`, `options` |
| `votes` | `VoteRecord` | `poll`, `option`, `user_id` / `ip`, or `key` with an optional `ip` |
| `legacy_reading` | `LegacyReadingRecord` | `target` (content, version), `user_id`, `first_read_at`, `last_read_at` (required), `progress`, `progress_max`, `completed`, `removed` |
| `deletes` | `DeleteRecord` | `entity` (content, version, group, comment, poll), `external_id` |

Poll imports support `multiple_choice` only. Import options with the poll,
and import votes through the `votes` section.

A vote without a `key` is one person's (`user_id`) or one address's (`ip`) per poll; the last one sent wins. A source that counted every vote sends each with its own `key` (its id for that vote, at most 256 bytes, unique within the poll): a keyed vote is stored once per poll and key, so every one counts, and a record re-sent with its key updates that vote (a re-sent one without `created_at` keeps the stored time). Keyed votes may share an address, and may have none. A keyed vote names no account (one with a `user_id` is `invalid`): an account's vote is already one per poll. Its address is kept so that a live signed-out vote from it on that poll has already voted: it adds nothing, and the poll answers that address's own vote, else its latest keyed one, as its choice.

Options replace the stored set,
even after voting: a kept option ID retains its votes when its label, position
or image changes; removing an option deletes its votes; new IDs start at zero.
Counts are recomputed in the same transaction, even with `defer_recounts`.
Staff choice mutations remain refused after voting starts. A deleted poll
keeps no votes: deleting it by route, `deletes` record or `deleted_at` deletes
them, and votes imported for it are dropped.

`PollRecord.image` and each `PollOptionRecord.image` accept the inline image
name (`i-{uuid}`) returned by media ingestion in that poll's folder. Omit to
preserve, send `""` to clear. Upload through `Client.IngestMedia` first, then
send the full poll/options record with the selected image names through
`PostImport`. The staff `PutPollOptionImage` route still refuses voted choices;
removing a host-side vote-count check alone does not change that route.

To withdraw a named user's imported favorite, send its target and `user_id`
with `removed: true`; to neutralize an imported reaction, send `value: 0`.
Both keep a zero-valued row. They use the existing immediate/deferred count recount paths.
Hosts must clear only preferences they imported, using the named user, target
and original `Batch.Source`. Favorite/reaction provenance has three states:
`NULL` means unknown (written before provenance existed), an empty string is the
native marker, and a nonempty string is the owning import source. Native writes,
including repeating the same value after an import, set the native marker.
A named-user import clear under a source can clear a row owned by that source
or a pre-provenance `NULL` row; a cleared row records that source. Native-marked
and other-source rows stay protected. Non-clear imports update only rows already
owned by their source. Hosts are responsible for selecting their own historical
imports when clearing unknown rows; no timestamp or user-ID heuristic infers
ownership. Native writes record their marker.

For legacy reading, send the same target and account with `removed: true` to
clear that reading; a later record with progress restores it.

Comment, reaction, favorite, poll, vote, entity and channel times follow the same rule as content: one a record omits is unknown and stays empty, never the import's instant. Lists put an unknown time after every dated record, newest or oldest first (replies, the review queue), on every cursor page. A poll without `live_at` is live since an unknown time: listed and votable, never scheduled and in no date archive. An entity imported `deleted` keeps an unknown deletion time, and its retention counts from when ContentKit recorded the deletion; a `deletes` record is a deletion ContentKit performs and dates.

A `legacy_reading` record without `last_read_at` is refused (`invalid`): reading state has no read of unknown time.

Comment bans are not import records: a sync sets them through the ban routes (`PUT /v1/global-comment-bans/{user}`), giving the source's start as `at`, or `start_unknown: true` when it has none, so the ban never begins at the import.
