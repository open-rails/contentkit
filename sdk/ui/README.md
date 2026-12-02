# @openrails/contentkit-ui

ContentKit in the browser: a framework-free client, content URLs, React hooks
and styled components (uploads with cropping, video posters, galleries, HLS
playback, comments, reactions, favorites, polls and their staff screens).
UI releases share the backend's major/minor API version; UI-only patches can
advance independently (for example, UI `0.89.1` with ContentKit `v0.89.0`).

```sh
pnpm add @openrails/contentkit-ui@X.Y.Z
```

| Import | Contents | Needs |
| --- | --- | --- |
| `@openrails/contentkit-ui` | styled components, `ContentKitUiProvider`, i18n | `react`, `react-dom` |
| `@openrails/contentkit-ui/react` | `ContentKitProvider` and every hook | `react` |
| `@openrails/contentkit-ui/client` | `createContentKitClient`, `ContentKitError`, generated wire types, crop/aspect/rendition/ABR/gallery math | nothing |
| `@openrails/contentkit-ui/urls` | content codes, `[/{lang}]/{route}/{CODE}[/{slug}]` paths, `canonical` | nothing |
| `@openrails/contentkit-ui/editor` | `RichTextEditor`, `richTextEditor` (ContentManager's body editor) | the optional peers `@tiptap/core`, `@tiptap/pm`, `@tiptap/react`, `@tiptap/starter-kit`, `@tiptap/extension-image`, `@tiptap/extensions` (3.31+) |
| `@openrails/contentkit-ui/locales/{de,es,ja,ko,zh}` | message bundles (English is built in) | |
| `@openrails/contentkit-ui/styles.css` | the stylesheet, scoped under `.ckui`; import it once | |

`react` and `react-dom` are optional peers, so `/client` and `/urls` work
without React. hls.js loads on first play; the cropper, the release-date calendar and upload hashing load when first used. Admin flows bring their own English; public pages never carry it.

The components need the stylesheet, a file the browser caches apart from the JavaScript. Import it once, in the host's entry:

```ts
import "@openrails/contentkit-ui/styles.css";
```

A read the hooks share is kept 30 seconds after the last component showing it unmounts (at most 64 of them), so going back shows it at once; a change through the client drops it.

## Client and providers

```tsx
import { createContentKitClient } from "@openrails/contentkit-ui/client";
import { ContentKitProvider } from "@openrails/contentkit-ui/react";
import { ContentKitUiProvider } from "@openrails/contentkit-ui";
import { createContentURLs } from "@openrails/contentkit-ui/urls";

const contentkit = createContentKitClient({
  baseUrl: "/api/contentkit",               // the host's contentkit.Routes.Prefix
  mounts: { upload: "/api/v1/user-uploads" }, // optional: modules mounted elsewhere (a string, or (ref) => string)
  fetch: auth.authFetch,                    // an authenticating transport
  token: () => auth.getAccessToken(),       // HLS playlists on the API origin (hls.js uses XHR)
  language: () => lang,                     // Accept-Language
});
const urls = createContentURLs({ routes: { video: "watch", gallery: "g" }, languages: ["en", "es"], origin: "https://example.com" });

<ContentKitProvider
  client={contentkit}
  viewer={user?.id ?? null}                 // the signed-in user as ContentKit sees it
  language={lang}                          // same value as the client's language callback
  accessRevision={accessRevision}          // increment when permissions/entitlements change
  onSignIn={() => openSignIn()}             // asks signed-out visitors to sign in where the server refuses them
  urls={urls}
  navigate={(to, o) => navigate(to, o)}
  onChange={(change) => queryClient.invalidateQueries({ queryKey: ["media", change.ref.id] })}
  onError={(error, { operation }) => report(operation, error)}
  entityName={(name, { kind }) => (kind === "tag" ? name.charAt(0).toUpperCase() + name.slice(1) : name)} // optional; keep it stable
>
  <ContentKitUiProvider appearance={{ theme: "inherit" }} language={lang} density={[1, 3]}>
    <App />
  </ContentKitUiProvider>
</ContentKitProvider>;
```

Keep `viewer`, `language` and `accessRevision` current on the provider. A change
starts fresh media and social reads without remounting the children. Old requests
are abandoned when their last reader leaves; their results cannot fill the new
scope. `accessRevision` is optional when the host has no changing access state.
It is a cache signal, not an authorization decision. Without a provider, replace
the client when its session or request language changes. Host-supplied `read` and
`initial` data must also belong to the current viewer and language.

Writes retain the cache scope they started in. After a scope change, a late
notification refetches affected reads instead of copying its response into them;
`onChange` still runs. Use a separate client for each independent session or
request-language context, not one client across differently scoped providers.
The framework-free client exposes `setReadScope(key)` and passes that key as
the second `subscribe` / `onChange` argument, or `null` when the scope changed during the
operation. This does not change the operation's result or its authentication.

- **Mounts.** Without `mounts`, modules live under `{baseUrl}/v1`: content,
  entities and the content model at its root, `/media` (reads, HLS),
  `/media/upload`, `/codes`. A mount is a module's full base URL.
- **`client.media`**: `upload`, `put` (upload, commit, wait), `commit`, `read`,
  `waitFor`, `editorView`, `hlsBase(ref, dir)`, `discard`, and
  `hls` for players (`<VideoPlayer loader={contentkit.media.hls} />`): playlists
  load through the client's fetch, so they carry what its calls carry (an
  `authFetch` adds DPoP proofs); segments carry only cookies.
  Uploads hash in a Web Worker, send one checksum-bound PUT up to 64 MiB and
  resumable multipart above (`onState`/`resume`). The bucket must allow CORS
  `PUT` from the app's origin with `Content-Type` and `x-amz-checksum-sha256`.
- **Content modules**, one per resource, each method one route of the
  generated route table with its generated types: `contents`, `catalog`, `comments`,
  `reactions`, `favorites`, `polls`, `bans` (`"owner"` or `"global"`; `get("global", user)`),
  `moderation`, `entities`, `codes`. Lists take `limit`/`offset` (the review
  queue and entity listings a `cursor`); `contents.manage` lists what the caller
  manages (`kind`, `state` incl. `deleted`, `q`); `catalog.totals({kinds, languages})`
  counts what is open; staff lists are `polls.adminList` (`state`, `q`),
  `comments.adminList` (`contentKind`, `author`); `entities.members(id)` pages
  an entity's memberships, `entities.ofContent(id)` / `setOfContent` a content's,
  `setSharedOfContent` only the parent links and `setOfVersion(versionId, set)` only one version's
  links. These replacements are atomic and preserve other versions; their `create`
  entries also attach to that same scope.
  `entities.uploadImage(entity, "cover", file)` its cover; `client.kinds()` the content model.
  `contents.manage({kind: "gallery"})` uses `/manage/gallery`; omitting `kind`
  lists manageable content across kinds at `/manage`.
- **A version is named by its own id.** Version calls take the version's id alone, never its content's beside it: `contents.updateVersion(versionId, input)`, `removeVersion`, `setSegments`, `setCover`, `inlineImage`, `versions.download`, `versions.plan`, `versions.setReader`, `versions.pageNotices`; a version's media item is `{kind, id: versionId}`; its comments, reactions and favorite take the target `{type: "versions", id: versionId}`. `contents.getByVersion(versionId)` reads its content with only that version, `contents.version(versionId)` the version.
- **Content deletion is version deletion.** Call `contents.removeVersion(versionId)`;
  deleting the last undeleted version also soft-deletes its parent atomically.
  This includes hidden single-version kinds: use the ID in `content.versions`.
  Restore that edition with `contents.updateVersion(versionId, {state: "published"})`;
  its automatically deleted parent returns to its earlier draft or publication schedule.
  `contents.restore(id)` is for an independently hidden parent, such as moderation.
  Permanent purge follows the configured deletion retention (30 days by default).
- **Images of content and polls** go to the item's server-named upload path:
  `media.uploadNamed(ref, file)` resolves the name content routes take
  (`contents.setCover(versionId, name)`: every file of a content lives in a
  version); `media.uploadInline({kind, id: versionId}, file)` puts a body image
  in that version's private files only, and
  resolves its reference (`ref`, `contentkit:i-{uuid}`, what the body stores:
  `imageRef(name)`) and a URL that shows it now; `polls.uploadImage` and
  `polls.uploadOptionImage` do both steps. Reads resolve references: a
  content's `body` shows its images' signed URLs (the opened version's
  private files) and `images` maps each name to its URL. `folders` renames
  the poll media kind. Declared-public covers stay public regardless
  of release visibility; private body images require signed access. `useContent`
  shows an unpublished item's private images to its editors (below).
- **`client.config()`** says what the content module allows: which
  interactions signed-out visitors may make (`content.Options.Anonymous`,
  none by default) and the longest comment (`CommentMaxLength`, 2,200 by
  default; longer is `comment_too_long` with `details.max`).
- **`client.subscribe(listener)`** receives every successful mutation
  (`media.committed`, `media.processed`, `comment.created`, `reaction.changed`,
  `poll.updated`, `ban.saved`, …); `ContentKitProvider onChange` is the same
  stream, for the host's cache.
- **`ContentKitProvider`** holds the client, URL config, `navigate`,
  `onChange`, `onError` and the read store hooks share: one request per item
  and options while any hook shows it; `set()` and processed uploads update
  every reader in place.
- **`ContentKitUiProvider`**: `appearance` (`theme`
  `light`/`dark`/`auto`/`inherit`, `variables` as `--ckui-*`), `language`
  (loads its built-in bundle), `messages` (bundles over it), `t` (host
  translate hook), `density` (default `[1, 3]`), `inlinePreview` (default true).

## Hooks

Hooks read the client from `ContentKitProvider`; a `client` option overrides it.

```tsx
const q = useUploadQueue({ ref, path: "originals/{name}" });
q.add(input.files!); q.move(id, 0); await q.commit();

const one = useUpload();
await one.upload(file, { ref, path: "inline/x.png", put: {} });

const img = useSlotImage({ ref, path: "avatar", image });
const crop = useSlotCrop({ ref, path: "avatar", file: img.file, aspect: "1:1", onSaved: img.set });
```

Content hooks share one store per client: one request per item while any
hook shows it, kept per `viewer`, with every change made through the client
applied in place. Reactions, favorites and votes apply at once and roll back
if the server refuses them.

```tsx
const thread = useComments(ref, { sort: "best" });
await thread.post("Nice!", { replyTo: parentId });
await thread.react(comment, 1);
const { counts, toggle } = useReaction(ref);
const { favorited, count, toggle: fav } = useFavorite(ref);
const { poll, vote } = usePoll(null, { language }); // the newest live poll
const editor = usePollEditor(pollId);                // staff
```

A content editor puts `text.body` in its rich-text field and inserts what
`uploadImage(file)` resolves: URLs that show the images now (the file for a
fresh upload, public files, signed editor views of an unpublished item's
images, read and refreshed as needed). `saveText({ title, body })` stores each
of those URLs as the image's reference (`storedBody(html)` does the same for
a host's own save); `coverSrc` shows the cover, `imageSrc(name)` any image.

```tsx
const editor = useContent(id, "blog", "en");
<RichText value={editor.text?.body} onImage={editor.uploadImage} onSave={(html) => editor.saveText({ title, body: html })} />
<img src={editor.coverSrc} alt="" />
```

Also `useContentConfig` (`client.config()`, read once), `useCommentReplies`,
`useCanComment` (may the caller comment, may signed-out visitors, the ban
that stops it, and what it may do to others' comments), `useLatestComments`,
`usePolls`, `useManagedContents` (`kind`, `state`, `q`), `useContent` (with `publish`, `restore`), and for staff `useAdminComments`
(`contentKind`, `author`), `useModerationQueue`, `useCommentBans`, `useGlobalCommentBan` (one user's), and
`useStaffAccess`, `useAdminLocation`, `useFlowClient` and `usePaged`, which the admin flows are built from.

Also: `useCrop`, `useVideoImages`, `useFrameStrip`, `useVideoFrame`,
`useVideoPoster`, `useEncodeProgress`, `useHlsPlayer`, `useCarousel`,
`useGalleryView`, `useInlinePreview`, `useRefreshBeforeExpiry`, `usePresets`,
`useContentKitClient`, `useContentURLs`, `useErrorReporter`.

### useMediaRead

```tsx
const { read, loading, error, processing, reload, refresh, set } =
  useMediaRead(ref, { prefix: "low-res/", editor: true, window: { start: 0, end: 120 } });
```

One read per item and options, shared by every hook showing it. It reads
again shortly before the URLs expire, waits out `rate_limited`, observes SSE
while uploads process (one authenticated stream per item and account), and reloads after any
commit through the same client. `window` splits a long item into reads of
`chunk` files (default 50) merged into one result. Only the requested windows
stay active and refresh. Leaving a window releases its subscription, timer and
unused in-flight request; revisiting it obtains a fresh read. One prior result
supplies placeholder metadata while the next range loads, then is replaced.
That placeholder is discarded after an error or item, client or account-scope
change. There is no passive window cache. An explicitly requested large range
(such as an entire editor folder) still reads every window in that range.
`refresh()` joins a read in flight (a player's grant refresh);
`reload()` restarts it. `read` shows a host's read until `reload()`.

### useMediaFolder

```tsx
const folder = useMediaFolder(ref, { paths: ["images/{name}", "videos/{name}"], commit: "manual" });
folder.add(files);               // screened and queued; refusals in folder.refused
await folder.commit();           // the uploaded files, in queue order
await folder.move(path, 0); await folder.rename(path, "cover");
await folder.edit(path, edit); await folder.replace(path, file); await folder.remove([path]);
folder.discard();                // stop uploads and empty the queue
```

An item's folder for its editors: the editor read (all windows), an upload
queue, and the kind's upload rules from the editor read, which screen type,
size and file caps before anything uploads and name files around names
taken. `groups` lists each path's uploads; `commit: "auto"` commits each
upload once those before it have (a draft). Files added before the editor
read arrives wait in `waiting` and are screened when its rules do (or
refused if the read fails or states no rules). `ref` may be null until the item exists,
so a composer can create its draft on the first drop. `busy` is true while
work is in flight (files waiting, uploads queued or running, a commit or
update); `fileCount` counts the uploads and the files on their way in. A
committed file leaves the queue once the read lists it. Failures go to the provider's
`onError` with an operation (`upload`, `folder.commit`, `folder.update`,
`folder.process` for uploads the worker fails after the editor opened) and
the file's name.

### useEditorCrop

```tsx
const crop = useEditorCrop(ref, cropping); // a path, or null
// crop.status: idle | loading | cropping (source, edit) | saving | done | error
await crop.save(edit);
```

Re-crops a kept upload: while the path is set, its editor view (the
original, oriented, unedited) and current edit load; `save` commits an edit
op. Nothing is uploaded.

### usePublicImage

```tsx
const { image, rule, isDefault } = usePublicImage({ kind: "user", id: userId }, "avatar");
<SlotImage image={image} fallback={<Initials name={name} />} />
```

An item's image for a public preset: the exact renditions from a read's
`public`, or from a host listing passed as `image` (no read), else the
kind's default image when the preset has one (`rule.default_image`), else
none. Files are named by their hash, so no URL is built from a preset
template; `rule` (from `GET /media/presets`) gives the shape, widths,
narrowest edit and default.

### useCanonicalContent

```tsx
useCanonicalContent(video.link, { title: video.title, image: posterURL, location: pathname + search });
```

Once a content page's link arrives, replaces the address with its canonical
path (language prefix, the reader's when the address has none; code
spelling, merged code, current slug; the query, `?v=` included, kept) through
the provider's `navigate`, else `history.replaceState`, and keeps `<link rel=canonical>`,
`og:url`, `og:title`, `og:image` and hreflang alternates (each language's
own slug, plus `x-default`, the default language's) in the head while
mounted. As on the server, every path carries its language, the default
included, and a version's (`?v=`) canonical URL is its language page. Unmounting removes
them, server-rendered ones included, so the next page sets its own. Needs the provider's
`urls`; `/urls` also exports `hreflang()` and `canonicalURL()` (drops
tracking parameters) for server rendering.

### useNearViewport

```tsx
const [ref, near] = useNearViewport({ margin: "800px 0px", leaveMargin: "2400px 0px" });
```

Whether an element is near the viewport, to mount media as it approaches;
with `leaveMargin`, false again far away.

## Components

`AvatarUpload`, `CoverUpload` (complete form fields); `SlotEditor` with
`SlotEditMenu`, `SlotEditError` and `useSlotEditor()` (the same pick, crop,
save and re-crop flow inside a host layout); `SlotImage`; `ImageCropDialog`;
`VideoPosterPicker`, `VideoPoster`; `EncodeProgress`; `RenditionImg`;
`MediaGallery`, `VideoPlayer` and `VideoMiniPlayer` (HLS with ABR, inline
muted previews, a grant refresh before `expires`, and a reason, Retry and
support code for every failure; see below). A `PublicPreset` (`{ preset, aspect, renditions }`)
is what a slot or poster shows; a read's `public` lists `PublicImage`s. A
slot crops at its image's aspect, else its public preset's
(`GET /media/presets`), so an item without an image yet still crops a 3:1
cover at 3:1.

### Card lists: decorations and locked cards

Every card list (`ContentGrid`, `ContentListing`, `ContentRail`, `DailyReleases`,
`SearchResults`, `ContentHistory`) and `ContentCard` take `decorate(card)`:
the host's badges, drawn over the cover (place them yourself; clicks reach
the card, and click signals stay intact). Cards carry what badges need:
`access.level` and `access.tiers` (the effective rule, the same for every
reader), `version.has_audio`, `viewer.favorited` and `entities`.

Hosts can tailor the details without replacing the card. For example,
`metadata={{ languages: false, traits: ["colored"], duration: false }}` keeps
the page count and the Colored trait, and `showCounts={false}` hides reaction
totals. `entityKinds={["series"]}` selects series chips;
`filterEntity={(entity, kind) => ...}` filters them before the chip limit.
Defaults continue to show all normal metadata, entity chips and totals.

The library never reads a host's kind or tier names; the host says what it wants. `showLockBadge` takes `false` or a per-card predicate, e.g. `(card) => !card.access.tiers?.includes("premium")` when a host badge marks that tier. `compactVideo` on a list gives its cards one metadata line and text entities that fit, and a missing cover falls back to the card's `fallback_cover`. The provider's `entityName(name, entity)` formats every entity name the components show (`useEntityName()` in the host's own components).

`status={false}` suppresses the built-in status marks in every card list.
To compose them with host branding, render `CardStatusBadges` in `decorate`;
its optional `show={{ updated: false }}` hides the update mark while retaining
completed and deleted states. `dimDisliked` also passes through card lists.

For a poster-style card, set `aspectRatio="182 / 260"`,
`titlePosition="cover"` and `entityStyle="text"`. The title is a single
accessible link over the cover's bottom gradient; entities remain clickable
without chip borders. The ratio overrides `shape` and also applies to loading
placeholders. These options work through every card grid, rail and daily feed;
omitting them retains the default ratio, title below the image and chips.
Plain-text entities sit directly below the cover, followed by other metadata.

```tsx
<ContentGrid query={{ kind: "gallery" }}
  aspectRatio="182 / 260" titlePosition="cover" entityStyle="text"
  entityKinds={["series"]} showCounts={false}
  metadata={{ languages: false, traits: ["colored"], duration: false }} />
```

Card grids use **width-driven tiling**: preserve roughly the same apparent
card size as the container grows, adding or removing columns to use the
available space. The application supplies its card-width target; ContentKit
UI derives the column count. Cards may grow slightly to fill each row.

For example, `grid={{ minCardWidth: 280, mobileColumns: 2 }}` keeps two columns
on small screens and a stable 280 CSS-pixel minimum on desktop, with no column
ceiling. This shared behavior applies to card grids, daily releases, Popular
and `ContentRail` grid previews; an unconfigured rail remains horizontal.

Use a stable CSS-pixel width for ordinary listing cards. `maxColumns` is an
explicit opt-in for surfaces that intentionally cap their columns.
`minCardWidth` also accepts CSS lengths for application-specific layouts.

Custom page-thumbnail or media grids can use the same primitive: call
`cardGridLayout({ minCardWidth: 280, mobileColumns: 2 })` and apply its
`className` and `style` to a `ContentKitUiRoot`. This keeps their track widths,
gaps and responsive behavior identical to content-card lists.

`ContentGrid` and `ContentListing` take `locked`: `show` (default) marks the
cards the reader doesn't open, `hide` leaves them out, and `collapse` replaces
locked cards with a cover-sized summary tile. Opening it reveals the cached
cards in their original ranking order, with a reduced-motion-aware animation.
The locked and optional-filter tiles use the same component as daily releases.

`ContentGrid` and `SearchResults` request `summary=true` on the first page.
`useContents` and `useSearch` expose that selection's `summary` across pagination:
the distinct `filtered_count`, overlapping `filtered_entities` counts, and
`locked_count` before cursor pagination. All counts retain the query's hard
domain, language, entity, access and popularity-window eligibility. A bounded
keyword selection may report `truncated`; its tiles and contextual filter
counts then show `≥` to identify lower bounds. Clicking a filtered tile opens
the shared filter dialog with this selection's per-entity counts.

Lists page by **Load more** (the default), `infinite` scroll, or `pagination="pages"`: numbered pages between `Pagination` controls, each page with its selection's `summary.total` (a lower bound, `≥`, when `truncated`; the API pages the first 10,000 items by number). `ContentGrid`, `SearchResults`, `ContentHistory`, `ContentFavorites`, `PostList` and `EntityDirectory` take it; `page` with `onPageChange` keeps the page in the host's URL and `pageHref` links each page. A history or favorites page the reader's own removals empty steps back to the last page left. For a custom layout, `useContentsPage`, `useSearchPage`, `useHistoryPage` and `useMyFavoritesPage` read one numbered page.

Preview policy belongs to the host. Set `showFilteredSummary={false}` to omit
that tile, `lockedSummaryMinColumns={6}` to offer a locked tile only when six
grid columns fit, and `cardLimit={6}` / `mobileCardLimit={4}` to limit mounted
preview cards. `summaryLabels` supplies the host's nouns for both tile labels.

### Daily releases

```tsx
<DailyReleases query={{ kind: "gallery", days: 10 }} initialVisible={30} />
```

`DailyReleases` fetches all card metadata for the calendar window in one
`GET /releases` request. It uses the browser's IANA time zone unless
`query.time_zone` is supplied. Days appear newest first as keyboard-accessible
disclosures, with reduced-motion support. The initial card budget is shared
across days, newest first. Opening older days or choosing **Show more** reveals
already-fetched cards; it does not make another listing request.

To browse old releases, set `query.end_date` to an inclusive `YYYY-MM-DD` in
the listing's time zone. The same bounded window ends on that date; it does
not load intervening years. Omit it for the latest releases, or combine it
with `days: 1` for one exact day. Future and invalid dates return HTTP 400.
Current visibility and access rules still apply to historical windows.
`ReleaseDatePicker` opens a themed calendar popover with month/year dropdowns,
so older dates need no month-by-month paging. It selects one day, disables
future dates, and closes after selection; there is no typed input or reset
button. Keep its controlled value in your router for shared URLs and
back/forward navigation. The calendar's code loads when the picker is about to open (hover, focus or touch), not with the page. The app chooses placement and the listing window:

```tsx
<ReleaseDatePicker value={date} onValueChange={setDate} />
<DailyReleases query={{ kind: "gallery", days: date ? 1 : 10, end_date: date || undefined }} />
```

`isReleaseDate(date)` validates URL input before rendering the feed; the picker
shows an error for invalid or future dates. `localReleaseDate()` provides
today's browser-local date; supply the picker's `max` when the listing uses a
different time zone.

Only revealed cards occupy the grid, and images/previews mount when those cards
enter the viewport. Collapsing a day removes its media. The standard card
properties (`href`, `decorate`, `entityKinds`, `tiers`, and so on) remain available.
For a custom layout, `useDailyReleases(query)` exposes the same shared read and
`client.discovery.releases(query)` exposes the typed request directly.

Opt into `collapsePremium` to replace a day's locked tier previews with one
counted tile at their first original position. Opening it restores their order
within the existing card budget; **Show more** still controls the rest. This
only reveals previews and never grants access. Native layout/reveal animations
respect reduced motion, and keyboard activation focuses the first revealed
card. `summaryLabels.premium(count)` and `.filtered(count)` can supply a host's
nouns; the shared defaults use localized item labels.

Each day's `filtered_count` is a distinct-content total hidden only by the
reader's toggleable preferences. A filtered tile opens `ContentFilterDialog`
with `filtered_entities` counts for that day and the same configured controls
as `ReaderSettings`. Per-entity counts may overlap; they must not be added to
compute the total. Changing a preference refreshes the feed and counts while
the dialog remains open. Hard domain rules and internal classifications are
never controls or count labels. A day with only filtered items remains visible.
For custom interfaces, pass selection-specific `counts` to
`ContentFilterSettings` or the controlled `ContentFilterDialog`; omit `counts`
for ordinary settings without listing totals.

`<PopularContentGrid query={{ kind: "gallery" }} />` shows a tab per featured
window (this week, last 30 days, last 90 days, this year, all time, each
including today) and loads further pages as the reader scrolls. Publication age
is unrestricted, so older content can trend again. `window` and
`onWindowChange` optionally keep its state in the host's URL. For a homepage
preview, pass `popularQuery("week", { kind: "gallery", limit: 6 })` to a
`ContentRail`'s `list`.

`window` also takes a calendar month (`"month:2026-10"`), a year
(`"year:2025"`) or UTC days (`"2026-04-01..2026-04-30"`, both included); no
tab is selected for those, and selecting a tab calls `onWindowChange`.
`popularBetween(from, last, filters)` builds the same days window. The grid
shows while the site records signals (`useKinds().kinds.signals`).

### MediaFolderEditor

```tsx
<MediaFolderEditor item={post} paths={["images/{name}", "videos/{name}"]} commit="auto" ref={handle}
  toolbar={<ZipImport />} rowActions={(f) => <SetCover file={f} />} footer={note} />
handle.current.discard();

// Or the host owns the folder and renders with its state:
const folder = useMediaFolder(draft, { paths, commit: "auto" }); // draft: null until created
<MediaFolderEditor folder={folder} />
<Button disabled={folder.busy || (!title && !text && !folder.fileCount)}>Publish</Button>
```

`useMediaFolder` with its UI: a drop zone stating the rules, a queue with
progress, retry and remove, and each path's uploads as a sortable list with
thumbnail, name, edited badge, encode progress and failure; crop (with
`aspects` when the path has no preset shape), rename, replace and bulk
remove. `commit="manual"` adds the queue with "Add N"; `"auto"` commits as
files finish. `confirmRemove` replaces the browser's confirm.

### SortableList

```tsx
<SortableList items={rows} id={(r) => r.id} name={(r) => r.title} onMove={(from, to) => move(from, to)} layout="grid">
  {(row, handle) => <>{handle}<Row row={row} /></>}
</SortableList>
```

Reorders by a drag handle with a mouse, a finger or the keyboard (Space or
Enter lifts, arrows move, Space or Enter drops, Escape cancels), with
localized screen reader announcements. `onMove` fires once, on drop.

### ImageCropDialog shapes

`aspects={["", "1:1", "4:5", "16:9"]}` adds a shape chooser (`""` is the
original's, turning with the image); a preview of the result and its size
sit under the controls (`preview={false}` hides them), and Reset returns to
the starting shape and edit.

### MediaGallery item

`<MediaGallery item={post} prefix="low-res/" renderLocked={unlock} />` reads
through the client: the read (refreshed, reloaded after commits), HLS bases,
playlist auth and the grant refresh. Passing `read`, `hlsBase`, `loader`
and `refresh` yourself still works. A locked read lists only a locked
version's free preview pages, shown as slides, and the rest is uncounted:
one locked slide carries `renderLocked`;
the stage is never taller than `maxHeight` (default `80svh`).

### VideoPosterPicker frames

Frames come from the encoded video, never a server decode: the strip is the
ladder's seek sprite, and the preview and crop source are the browser's own
decode of its largest rendition up to 1080p (hls.js, so the media gateway
must allow the page's origin). Crops stay in the source's pixels; saving is
a `frame` op the worker renders from the source. Until the video has an HLS
ladder the picker says it is still processing.

`frames={{ item: otherVideo, path: "source" }}` browses another item's video
the editor may also edit; saving is a `frame` op with `from`, which the
worker grabs once. Which video to offer is the host's choice.

### HoverPreview

```tsx
<div className="card relative"><Thumbnail /><HoverPreview item={video} duration={video.duration} /></div>
```

A card's muted inline preview over the client's HLS base, fading in on hover
(or while it is the most visible card on touch screens), one page-wide, off
with reduced motion or Save-Data.

### Images: fallback, skeleton, fit and LazyMount

`RenditionImg`, `SlotImage` and `VideoPoster` take `fallback` (shown without
renditions or after a failed load, e.g. a 404), and `RenditionImg` and
`SlotImage` take `skeleton` (a pulsing fill until loaded) and `fit`
(`cover` or `contain`). `<LazyMount placeholder={box}>` mounts its children
as it nears the viewport (`useNearViewport` options).

### MediaReadinessNotice

`<MediaReadinessNotice item={post} description="Only editors see it until then." />`
renders nothing once every upload is processed; while some process, a
notice with the first video's encode progress; when uploads failed, which
ones.

## Video player

`VideoPlayer` plays a ladder's HLS folder (`client.media.hlsBase(ref, dir)`)
with its own controls: seek bar with sprite preview, volume, subtitles,
audio, quality (Auto or a fixed rung), speed, picture in picture, theater,
fullscreen and a mini player.

```tsx
<VideoPlayer
  base={contentkit.media.hlsBase(ref, "hls/")}
  loader={contentkit.media.hls}
  refresh={reload} expires={read.expires}       // re-grant before the token expires
  width={video.w} height={video.h} duration={video.dur} poster={posterPreset}
  autoPlay startAt={resumePoint}                 // resume; never a muted autoplay
  keyboard="global"                              // a watch page; default "focus"
  audioLanguage={lang} subtitleLanguage={null}   // until the viewer chooses
  onProgress={(p) => saveResume(p.time, p.played)} // interval, pause, seek, end, page hide, unload
  onEvent={(e) => analytics(e)}                  // play, pause, seek, quality, audio, subtitles, fullscreen, error…
  theater={theater} onTheaterChange={setTheater}
  onMiniPlayer={setHandoff}
  renderDownloads={({ className, container }) => <Downloads className={className} container={container} />}
  menuItems={[{ label: "Version", value, options, onChange }, { label: "Report a problem", onSelect }]}
  endScreen={{ next, countdown: 10, related, onSelect: (item) => navigate(item.href) }} // in place of Replay
/>
{handoff && <VideoMiniPlayer handoff={handoff} loader={contentkit.media.hls} onExpand={openWatchPage} onClose={() => setHandoff(null)} />}
```

- **Shortcuts:** Space/K play, ←/→ 5 s, J/L 10 s, ↑/↓ volume, M mute, C
  subtitles, F fullscreen, T theater, I mini player, 0–9 a tenth of the way,
  Home/End, `<`/`>` speed. Never while typing or in a menu.
- **Touch:** a tap shows or hides the controls; a double tap on either side
  seeks 10 s, and further taps keep seeking. A double click is fullscreen.
- **Remembered per browser:** volume and mute (`ckui.player.volume`), the
  audio and subtitle languages (`ckui.player.tracks`) and a fixed quality
  (`ckui.player.quality`); each `*Key` option renames or disables one.
- **Subtitles:** the viewer's choice (a language, or off), else
  `subtitleLanguage` (`null`: none), else the playlist's default track (a
  video upload whose meta says `default_subs`).
- **Mini player:** `onMiniPlayer` gets a `PlayerHandoff` (position, playing,
  languages, size, poster). `VideoMiniPlayer` docks it in a corner and calls
  `onExpand({ time, playing })` or `onClose({ time })`; where it lives and
  what expand opens are the host's.
- **Theming:** `appearance.variables.playerAccent` colors the played range
  and pressed toggles (default white). Menus are always dark.
- **Quality and HDR:** Auto streams the highest rung the connection sustains, capped at the player's rendered size times `devicePixelRatio` (hls.js `capLevelToPlayerSize`), so fullscreen on a high-resolution screen reaches the top rung and a small embed doesn't. An HDR upload's ladder has 10-bit AV1 rungs labelled `VIDEO-RANGE=PQ` or `HLG` and tone-mapped SDR H.264 rungs. The player plays HDR only when the screen matches `(dynamic-range: high)` and `MediaCapabilities.decodingInfo` confirms the rung's codec with its transfer; otherwise SDR. The browser renders the video; it is never drawn through a canvas. `QualityLevel.range` is the range playing. A host with its own hls.js setup applies the same choice with `otherLevels(hls.levels, hls.firstLevel)` (indices to `removeLevel`) from `@openrails/contentkit-ui/client`; Safari's native HLS chooses by `VIDEO-RANGE` itself.

## Comments, reactions and polls

`Comments` (threads with one-level replies, tombstones, held and rejected
states shown to their author, reactions, edit, delete, ban and rate-limit
notices, the server's longest comment), `ReactionButtons`, `FavoriteButton` (with the server's count)
and `Poll` (a final vote with results scaled to the leading option; `results="always"` shows results before
voting). Signed-out visitors comment under a name, react and vote where the
server allows it (`content.Options.Anonymous`, read from the comment standing
and `client.config()`); elsewhere they are asked to sign in (`onSignIn`, the
provider's or their own) or, without one, told to. On locked content they
follow its kind's locked view (`kinds.Kind.Locked`): hidden comments show an
unlock note without a count, hidden reactions render nothing, a hidden
favorite count is left out, and cards drop hidden counts, never showing 0.

Staff building blocks: `CommentBans` (paged) with `CommentBanDialog`, and
`PollEditor` (deleting asks for a typed confirmation). The complete staff screens are the admin flows below.

```tsx
<Comments item={{ kind: "video", id }} count={video.comment_count} userHref={(u) => `/u/${u.username}`} />
<Poll language={lang} />
```

Use `variant="embedded"` when the host supplies the poll's card surface.
The optional `footer` slot places host navigation alongside the poll's own
metadata, with wrapping and touch targets for small screens. Where anonymous votes
are disabled, signed-out visitors are asked to sign in when they select a voting
option; polls do not display a separate sign-in button:

```tsx
<Poll language={lang} variant="embedded" footer={<a href="/polls">Poll history</a>} />
```

### Feedback after reactions

`ReactionFeedbackPrompt` asks why after a like, favorite or dislike made through the client (`ReactionButtons`, `FavoriteButton`): "What did you like?" (the artwork, the artist's style, the story, the series or characters, a tag, something else) or "What didn't you like?" (bad art, bad story, "Not into ‹tag›" for up to three likely culprit tags, misleading, something else). The server decides whether to ask: a share of each reaction (`Config.Interactions.Feedback`), about one prompt a day per person, never twice for one item. "Not into ‹tag›" on a tag the filters can hide offers "Hide galleries tagged ‹tag›?", never preselected; signed in it writes the account's content filters, signed out the browser's, which carry over at sign-in. Override the copy through the `feedback.*` messages.

```tsx
<ReactionButtons item={{ type: "contents", id }} />
<FavoriteButton item={{ type: "contents", id }} />
<ReactionFeedbackPrompt item={{ id }} filtersHref="/settings/filters" reportHref={`/report/${id}`} onFollow={(e) => follow(e.id)} />
```

To render your own, `useReactionFeedback(item)` gives the prompt and `answer`, `hide` and `dismiss`; underneath, `client.feedback.ask`, `answer` and `hide` are the calls. Feedback is about the whole item: `item.version`, a version's id, makes reactions to that version prompt too.

## Entities

Tags, artists, series, characters and rails: the kinds the site's
content model declares. `useKinds()` reads it (`GET /v1/kinds`); until that
route is served, pass the host's model as `initial` (and `kinds` to the
components below).

```tsx
const { items, hasMore, loadMore } = useEntities({ kind: "artist", letter: "a", sort: "count" }); // parent, scope, contentKind, language
const g = useEntity(id);           // g.entity: names, text, attributes, parent, scope, children, counts
await g.update({ attributes: { artist_type: "circle" } }); // staff: create, names, merge, remove, restore
await g.uploadCover(file);         // into the entity kind's folder (cover/{name}), then selected
const members = useEntityMembers(id);       // add, remove, reorder
const content = useContentEntities(contentId); // content.set(memberships, kinds)
```

- **`EntityDirectory`**: one kind's entities with A–Z buckets (`letter` and
  `onLetterChange` to keep it in the URL), content counts, `layout` list or
  grid, paged. With `popular` the first button reads "Popular" instead of
  "All": entities rank by the sum of their contents' popularity on the site
  over `window` (the week by default); those without activity follow by
  content count. **`EntityHeader`**: an entity page's cover, names, description,
  typed attributes, parent, scope and sub-entities. Links go to each entity's
  canonical path (`href` overrides) through the provider's `navigate`.
- **`EntityEditor`** (staff): create, or edit slug, parent, scope, declared
  attributes, names and aliases per language, description and sort key per
  language, cover, related entities; `EntityMergeDialog`; delete and restore.
- **`MembershipEditor`** (staff): a content's entities per entity kind, with the
  version (`versions`), role, position and window each kind allows; one save.
  **`EntityMembers`**: an entity's members, reordered or used as cover.
- `labels` names kinds, attributes, roles and values by identifier; others
  show humanized. Covers render `cover.renditions`; `renderCover` stands in
  until entity reads carry them.

## Channels and reposts

Channels own a content item's authoring permissions across all its versions.
Metadata entities describe items or channels and never grant editing rights.
A fixed staff blog uses the same interface as creator channels; its configured
`channel: {fixed: blog}` hides the channel choice in `ContentEditor`.

```tsx
const channel = useChannel(id);
const mine = useMyChannels(); // live can_post, writer, owner and other permission flags
await client.channels.create({ slug: "studio", names: [{ language: "en", kind: "name", name: "Studio" }] });
await client.channels.repost(destinationId, contentId);
await client.channels.removeRepost(destinationId, contentId); // leaves the original intact

<ChannelBanner channel={channel.channel} onCheckout={openBilling} />
<ChannelFeed channelId={id} renderCard={(card) => <PostCard card={card} />} />
<ContentEditor kind="post" id={null} channelId={id} />
<RepostButton contentId={post.id} originalChannelId={post.channel_id} />
```

`ChannelDirectory`, `ChannelAvatar`, `ChannelCover` and `ChannelImageEditor`
provide the public channel and image UI. `ChannelPicker` chooses a channel for
an access rule; `SearchBox channels` includes channel-name suggestions.
`ChannelMembershipBox` delegates purchases to the host's OpenRails flow.
The client owns no billing catalog or entitlement-expiry worker.

`client.channels.contents()` includes originals and repost references, retaining
the original content ID, versions, comments and reactions. Every read still
checks the original's publication and access. Reposting grants no editorial or
reading authority. Destination choices come from `/me/channels`, so callers do
not need to assume that AuthKit group IDs and channel IDs are equal.

## Reference administration workbench

`ContentAdmin` is an optional library component composing the existing content,
entity, moderation, poll and statistics managers. It is not a standalone server
portal, a sign-in page or a SaaS control plane. A host can continue to compose
any individual manager in its own administration area.

```tsx
import { ContentAdmin } from "@openrails/contentkit-ui";
import { richTextEditor } from "@openrails/contentkit-ui/editor";
import "@openrails/contentkit-ui/styles.css";

<ContentAdmin
  client={contentkit}
  basePath="/admin/content"
  navigation={{ pathname, search, navigate }}
  appearance={{ theme: "inherit" }}
  sections={["contents", "entities", "moderation", "polls", "statistics"]}
  contentKinds={["article", "video"]}
  labels={{ article: "Articles", video: "Videos" }}
  content={{ renderEditor: richTextEditor }}
/>;
```

The client is an existing ContentKit client, or pass `baseUrl` and the host's
`auth` transport. `guard`, `language`, `messages` and `onError` follow the
individual managers' contracts below. Without `navigation`, the workbench uses
browser history; without `basePath` as well, navigation stays in memory.

`GET /kinds` supplies languages and configured content and entity kinds. Omit
`contentKinds` to offer all content kinds; omit `entityKinds` to offer the
site-owned entity kinds. Explicit lists restrict and order those choices, and
unknown kinds are omitted. The routes beneath `basePath` are
`contents/<kind>[/new|/<id>]`, `entities/<kind>[/new|/<id>]`, `moderation`,
`polls[/new|/<id>]` and `statistics`; each manager retains its own filters and
subviews. Unknown or excluded routes show an unavailable view and do not load
a manager. Only the selected manager mounts. Navigation entries describe
configured sections, not permission grants: a selected manager can show its
normal no-access state. Statistics uses its own read permission, independently
of content editing.

The optional `content` props are `renderEditor` and `contentHref`; `entities`
accepts `renderContent`; `moderation` accepts `itemHref`, `userHref` and
`sections`; `polls` accepts `maxOptions`. These are the existing
managers' extension points. Without `renderEditor`, body editing uses the
manager's HTML field; the rich text editor is an optional peer dependency.
Changing the client or the provider's viewer/access/language scope resets the
workbench's local navigation and unsaved forms. A URL already selected by the
host stays selected and is checked again under the new scope. When reusing
a transport across sign-ins, keep `ContentKitProvider`'s `viewer` and
`accessRevision` current, or remount the workbench. Media and
version editing remain in the content editor. Site-specific import,
review and publishing workflows can use the individual managers and media
components without adopting this workbench.

## Version-owned text

Every edition owns its title, slug, summary, body, sort key, aliases and optional
original title/language. Create an item with its initial version:

```ts
await client.contents.create({
  kind: "blog",
  versions: [{ languages: ["en"], text: { en: { title: "Hello", body: "<p>Welcome</p>" } } }],
});
```

This also applies to a kind that hides its single version. To edit text, call
`contents.updateVersion(versionId, { text })`; the map replaces that
edition's localized text. `useContent(...).saveText` updates its selected edition
and language. An added version begins empty and receives explicit uploads.

`Content.title`, `Content.body` and other display fields are read-only projections
of `selected_version_id`. Editors use `version.text`; there is no parent text
map or sibling body fallback. `useContentDetail` reads the item once with the
page's `?v=` (`GET /contents/{id}?v=`): the server selects that edition when the
reader sees it live or edits it, else the language's default, and returns its
text and image URLs beside every live version for navigation. Inline images resolve only against that edition's
media. A host using `title_policy: original_and_version` displays that version's
localized title or its own original title, never another version's title.

The forward schema migration preserves existing text in its existing editions
without moving or deleting any source images. Hosts use the normal migration
command; no additional title-copy helper or background worker is needed.

## Daily active people

`StatsDashboard` and `useActive({ days })` read `GET /stats/active`: distinct people active on the site per UTC day, by access (`anonymous`, `account`, or the tiers an account's token claimed), from the analytics job's daily rollups. People are distinct within a day only. Labels and colors per access value belong to the host:

```tsx
<StatsDashboard days={10} series={[
  { id: "anonymous", label: "Guests", color: "#3987e5" },
  { id: "account", label: "Members", color: "#e98042" },
  { id: "premium", label: "Premium", color: "#21a87e" },
]} />
```

## Admin flows

Drop-in staff screens for a host's own admin area: each makes its own reads
and writes, shows loading, empty, error (with retry) and no-access states,
confirms destructive acts and shows only what the caller's permissions allow.
The host writes no API calls. Every flow takes:

| Prop | |
| --- | --- |
| `client`, or `baseUrl` + `auth` | the ContentKit client, or where ContentKit is mounted and auth-ui's `AuthClient` (anything with `authFetch`); else the provider's client |
| `basePath`, `navigation` | multi-view flows: views are paths under `basePath`, filters and pages its query; `navigation` is the host router (`{ pathname, search, navigate(to, { replace }) }`), else the history API; without `basePath`, views stay in memory |
| `guard` | runs every write (auth-ui's `useStepUpGuard()`) |
| `appearance`, `className` | theme `"inherit"` by default: the host's shadcn variables (`--background`, `--primary`, …) and `.dark` |
| `language`, `messages` | the UI language (its bundle loads) and overrides; default the provider's |
| `onError` | every failure the flow shows, for a toast or a log |

Each has an access hook (`use…Access`) for hiding its tab: per area, whether
the caller's permission admits it. `useConfirm()` is the flows' promise-based
confirmation (`typed` for acts that cannot be undone).

```tsx
const location = useLocation();
const navigate = useNavigate();
const nav = useMemo(() => ({ pathname: location.pathname, search: location.search, navigate }), [location, navigate]);
```

- **`CommentModeration`**: every comment (deleted, held and rejected ones with
  their text) by content kind or author, to delete, restore or ban its author;
  the review queue; the site's bans; banned words (mask or refuse) and IP
  bans. Sections at `basePath`, `/queue`, `/bans`, `/words`, `/ips`; `?kind`,
  `?author`, `?page`. Props: `contentKinds`, `itemHref`, `userHref`,
  `sections`, `pageSize`. `useCommentModerationAccess()`. The rule sections
  alone: `BannedWords`, `IPBans` (`useBannedWords`, `useIPBans`).

  ```tsx
  <CommentModeration client={contentkit} basePath="/admin/comments" navigation={nav} contentKinds={["video", "blog"]} />
  ```

- **`PollManager`**: every poll by language, month or day, state (live,
  scheduled, closed, inactive) and question; create and edit through
  `PollEditor` at `basePath/new` and `basePath/{id}`; delete with a typed
  confirmation. Props: `languages`, `maxOptions`, `pageSize`.
  `usePollManagerAccess()`.

  ```tsx
  <PollManager client={contentkit} basePath="/admin/polls" navigation={nav} languages={["en", "ja"]} />
  ```

For reader content, each version has a canonical editor URL under the manager:
`<basePath>/<contentCode>/versions/<versionCode>`. An older content-only URL
opens its first version. The overall item holds shared entities and channel authority;
titles, summaries, bodies, traits, credits, files, chapters and reading metadata
edit only the selected version. Version navigation warns before discarding unsaved changes.
The host still owns navigation outside the flow, including browser Back handling.

- **`ContentManager`**: the items of one `kind` the caller manages, by
  state and text, deleted ones to restore; title, slug, summary/description,
  schedule, cover and body with inline images per language; publish or
  unpublish; the moderation state. Props: `kind`, `languages`,
  `renderEditor` (`richTextEditor` from `/editor`, or the host's; a plain
  HTML field without it), `contentHref`, `pageSize`, `noun` (the kind's
  name, localized by the host as it reads mid-sentence, e.g.
  `{ one: "gallery", other: "galleries" }`: the list heading, with its first
  letter capitalized, the New button and the empty state; generic wording
  without it), `layoutTrait` (the version trait that marks continuous
  vertical reading; with it a reader's tools offer paged or continuous
  layout). `useContentManagerAccess()`.

  Access badges and editors use the selected edition's rule, including a kind's
  hidden single edition. Existing access changes target that edition; list rows
  offer no parent-wide access toggles or bulk access mutation. A new item's
  chosen access rule becomes its first edition's creation default.

  A reader kind's editor keeps its save, undo and publish actions pinned as
  the page scrolls. A host with its own sticky header sets
  `--ckui-sticky-top` on an ancestor to that header's visible height, so the
  actions stop below it; `appearance.variables.stickyTop` sets a fixed value
  instead and takes precedence.

  Post editors label the preview text **Summary (optional)**. A supplied
  summary becomes the list excerpt; otherwise ContentKit extracts the opening
  plain text from the post body (HTML, plain text or Quill Delta), without image
  embeds or formatting metadata. The shared storage/API field remains
  `description`, also used by other kinds. The list API exposes the resolved
  `excerpt`; `PostList.excerptLength` limits its displayed length (220 characters
  by default). A locked post never exposes its body through this fallback.

  ```tsx
  import { richTextEditor } from "@openrails/contentkit-ui/editor";
  <ContentManager kind="blog" client={contentkit} basePath="/admin/blog" navigation={nav} renderEditor={richTextEditor} />
  ```

  A `reader` kind uses one gallery workspace: localized metadata, configured
  entities, access, cover, ZIP/pages, ordering and publication are available
  together. A new draft is allocated internally on the first save or upload;
  its URL change keeps the current fields and upload queue mounted. Each version
  has its own page, with a separate chapter section and optional audio/reading
  tools. A chapter selects its starting page; its end follows the next chapter.
  Page references use original source hashes, while page numbers follow manifest
  order. **Publish** saves the visible edits and any dirty tools first and
  checks every media window; failed uploads, processing or refused saves keep
  the work unpublished. **Save draft** can save metadata while files upload.

  `RichTextEditor` (`value`, `onChange`, `uploadImage`) is Tiptap: headings,
  emphasis, lists, quotes, links and images picked, pasted or dropped. Its
  HTML keeps to that schema, so bodies stay a small, predictable subset.

- **`AdminQuickSearch`**: autocomplete navigation to content and entity editors,
  including managed drafts and hidden content. Supply the permitted
  `contentKinds` / `entityKinds` and mandatory `contentHref` / `entityHref`
  callbacks. Suggestions without an editor URL are omitted; public paths are
  never a fallback. It reuses `SearchBox` geometry and arrow/Enter/Escape
  controls, with no recent-search history or free-text results submission.
  Management authorization remains enforced by the server. Set
  `presentation="header"` for the shared centered-header dropdown.

- **`PageNotices`**: quiet, collapsed notes about automatic page changes:
  pages removed as blank, duplicate or covered by a spread (one-click Restore)
  and archives put in name order (Dismiss). It renders nothing without notices
  and never blocks saving or publishing. `ContentManager` includes it for reader
  versions; `usePageNotices(versionId)` exposes the same API. Page tiles retain their
  filenames and show a separate position counter. Dragging changes order;
  renaming and removal remain local until **Save** in the
  reader workspace. Undo/Redo spans those edits and its metadata drafts.
  Uploads and cover processing can store files earlier; Undo is not a rollback
  of bytes already uploaded. The header contains the cover selector and the
  selected edition's staged release time. `access_scope: version` presents a
  direct edition access rule instead of a parent rule/inheritance toggle.
  The shared Save includes edition details, chapters and reader metadata.
  Embedded editors hide their own Save/Revert actions and do not save when
  Enter submits a field. Undo/Redo remains shared across their drafts.
  Unpublish and Delete affect the selected edition. Product and price changes
  belong to OpenRails. Standalone `VersionEditor` exposes explicit Publish/Unpublish
  actions that save staged edition fields with the state change in one write;
  the parent item's publication remains separate. Deleted editions are read-only
  and restore to Draft through an explicit Restore version action. The Trash
  links to edition management for visible-version kinds; parent deletion and
  restoration remain for hidden-version kinds. Trait toggles are omitted in the reader workspace; version
  tags use the ordinary entity picker. Reading layout lives under Reader tools
  when the host passes `layoutTrait` (its continuous-reading trait, such as
  `manhwa_style`) and the kind declares that trait; Paged / Continuous vertical
  stages it until the same Save. Kinds with an audio upload show
  an Audio section beside Chapters for cues, anchors and background tracks. The display-title field follows
  the edition's staged language, and preserves titles in other languages.

- **`ReaderManifestEditor`**: a reader version's manifest over its current
  pages and audio uploads, published or not, seeded from the stored manifest:
  scroll anchors, audio cues (matched to pages or anchors by file name in one
  step), background tracks and auto-advance. Page order is the version's media
  order. `ContentManager` shows it under each version of a `reader` kind.
  Props: `kind`, `version` (its id).

- **`MediaItemPanel`**: one video item for its editors: encode state and
  progress, failures with their reason, replace the source, subtitle
  sidecars (language, label, forced), the poster from a frame or an image,
  and regenerate (retries failed uploads). Props: `item`, `source`,
  `subtitles` (path pattern, `null` hides), `poster` (`null` hides),
  `posterPreset`, `languages`. Access is the item's: the host's `CanUpload`.

  ```tsx
  <MediaItemPanel client={contentkit} item={{ kind: "video", id }} languages={["en", "ja"]} />
  ```

- **`UploadQueue`**: many files, each into a new item from `createItem(file)`
  (the host's ref): progress, pause, retry, a leave-page guard, and resume:
  an unfinished upload is kept in `localStorage` (`storageKey`), and adding
  the same file after a reload continues it in the same item. Props:
  `createItem`, `path`, `accept`, `concurrency`, `onUploaded`, `storageKey`.

  ```tsx
  <UploadQueue client={contentkit} accept="video/*" createItem={(f) => api.createVideo(f.name)} onUploaded={(ref) => open(ref)} />
  ```

  The per-item queue engine behind `useUploadQueue` is `ItemUploadQueue` in
  `/client`. The hook disposes its queue on unmount or a new ref, so uploads and processing polls stop and the files are released; a processing poll backs off to 15 s while nothing changes and stops on a refusal.

- **`EntityManager`**: entities per kind (tabs at `basePath/{kind}`): by
  letter, order and language; a new entity at `basePath/{kind}/new`; an entity
  at `basePath/{kind}/{id}` with `EntityEditor` and `EntityMembers`. Props:
  `entityKinds` (default the model's site-owned ones), `kinds`, `labels`,
  `contentKind`, `renderContent`, `pageSize`. `useEntityManagerAccess()`.
  Its staff listing includes internal entities, with an “Internal use only”
  setting in the editor. Public directories and search never include those
  entities. Use `management` on a standalone `EntityEditor` or `EntityPicker`
  to opt into the same staff API; ordinary user-owned editors stay public.

  ```tsx
  <EntityManager client={contentkit} basePath="/admin/entities" navigation={nav} labels={{ artist: "Artists" }} />
  ```

- **`UserCommentStanding`**: for a user page, the person's site-wide comment
  ban (ban, replace, lift) and their recent comments (delete, restore). Props:
  `user` (their id), `name`, `itemHref`, `pageSize`.
  `useUserCommentStandingAccess()`.

  ```tsx
  <UserCommentStanding client={contentkit} user={u.id} name={u.username} />
  ```

## Errors

Every call rejects with `ContentKitError`: `code` (the server's, or `network`,
`server_unavailable`, `storage`, `aborted`, `resume_mismatch`, `decode`,
`render_timeout`), `status`, `retryAfter`, `details` (image and video limits),
`blobs` (`not_uploaded`), `ban` (`comment_banned`), `action` (`rate_limited`)
and `unknownCode` (a code this client doesn't know; the message is the
server's), plus `refusal`, `isLimit`, `isCeiling`, `blocksQueue` and
`transient`. Every code has a message in every bundle (`useMessages().error(e)`).

Failures are classified like auth-ui's and billing-ui's (`transportFailure`):
no server reached is `network`; a 502, 503, 504 or 520–524 without an API
error body, or a timeout, is `server_unavailable`.

## Migrating from the two old packages

| Before | Now |
| --- | --- |
| `@openrails/contentkit-upload` | `@openrails/contentkit-ui/client` |
| `@openrails/contentkit-upload/react` | `@openrails/contentkit-ui/react` |
| `@openrails/contentkit-upload/ui` | `@openrails/contentkit-ui` |
| `@openrails/contentkit-upload/locales/*`, `/styles.css` | `@openrails/contentkit-ui/locales/*`, `/styles.css` |
| `@openrails/contentkit-urls` | `@openrails/contentkit-ui/urls` |
| `createUploadClient({ endpoint, readEndpoint })` | `createContentKitClient({ baseUrl, mounts: { upload, media } }).media` |
| `UploadClient`, `UploadApi` | `MediaClient`, `MediaApi` |
| `UploadUiProvider client onError …` | `ContentKitProvider client onError` + `ContentKitUiProvider appearance messages t density inlinePreview` |
| `UploadError`, `UploadErrorCode` | `ContentKitError`, `ContentKitErrorCode` |
| `useUploadQueue(client, o)`, `useUpload(client)` | `useUploadQueue(o)`, `useUpload()` |
| `useRead(client, ref, o)` | `useMediaRead(ref, o)` |
| `useSlotImage(client, o)`, `useSlotCrop(client, o)` | `useSlotImage(o)`, `useSlotCrop(o)` |
| `useVideoImages`, `useFrameStrip`, `useVideoFrame`, `useVideoPoster` `(client, o)` | the same `(o)` |
| `PublicImage` (preset at an item) | `PublicPreset` |
| `SlotImage`, `VideoPoster` `placeholder` | `fallback` |
| `UploadUi*` types, `UploadUiRoot` | `ContentKitUi*`, `ContentKitUiRoot` |

## Development

```sh
pnpm check                # typecheck, lint and built package
pnpm exec vite build --config ../../tests/critical/browser/vite.config.mjs
pnpm test:browser         # actual built SDK and React against the critical real-service fixture
pnpm test                # full reviewed critical contract; fails while replacement remains incomplete
pnpm demo                # separately retained seeded demo stack
```

The browser cases use the services and credentials configured for
[the critical suite](../../tests/critical/README.md). Missing dependencies and
selected skips fail. They run the built package against real scoped ContentKit
and AuthKit; held responses are network fault fixtures. The old unit/integration
entrypoints have been removed. Demo and benchmark support remain separate from
qualification.

The wire types, route table and error codes in `src/client/generated/` are
generated from ContentKit's route catalog (`pnpm contract`; CI runs
`pnpm contract:check`). UI primitives come from
`pnpm dlx shadcn@4.21.0 add …` (`components.json`); local edits are marked
`// Local:`. The `release` workflow publishes the package to npm for every
published `v*` release. For a UI-only patch, publish an `sdk/ui/vX.Y.Z` release;
this uses the same checks and trusted npm publication without tagging the Go modules.


## Account notifications

User Intelligence owns the user inbox and provides `NotificationInbox` and `NotificationBell` from `@openrails/user-intelligence-ui`, over the host's authenticating `fetch`. ContentKit exports no notification components, hooks, client or transport adapter; its backend takes the inbox's publisher for comment notifications. Billing-specific messages and actions are available from `@openrails/billing-ui`; hosts may supply them through the inbox's optional `renderItem` callback. See [the notification guide](../../docs/notifications.md).

### Reader header controls

`SearchDialog` is a controlled search modal with a visible title, a separate
close control, and suggestions that contribute to its height rather than being
clipped by its container. The field and close control stay visible while long
result lists scroll. It closes when a query or navigable suggestion is chosen,
and returns focus to the opener. Hosts supply `open`, `onOpenChange`, and
`onSearch`; title, description, placeholder, appearance and `returnFocus` can
be customized. Use `SearchBox presentation="dialog"` when a host already owns
the dialog shell and only needs the in-flow search layout.

```tsx
<SearchDialog open={searchOpen} onOpenChange={setSearchOpen}
  onSearch={(query) => navigate(`/search?q=${encodeURIComponent(query)}`)} />
```

`SearchBox` is an inline input with a downward suggestions/recent-search panel,
including loading and empty states. Set `presentation="header"` for a portal
panel directly below the input, matching its width and following it on resize
or scroll: a dimmed backdrop, text rows with colored type icons, and no
thumbnails. Recent searches omit dates. The panel
slides downward when opened and honors reduced motion. Its mobile/desktop
scroll limit is 70vh/60vh. The default inline
presentation is unchanged. Both presentations show matching recent queries
first, with prefixes before interior matches and newest first within each tier,
then matching entities, then content titles. A
recent query remains selectable while network suggestions debounce or load.
Guest history persists in localStorage across tabs; account history comes from
the server, fetched on opening rather than on every keystroke. `recent={false}`
omits history. Only completed searches are recorded.

`GET /v1/typeahead` matches literal substrings of a title, entity name or direct
alias, preferring exact names and prefixes. Case, Latin accents and whitespace
are normalized, and complete English filler words `the`, `a` and `an` are
ignored in both autocomplete/history matching and full search. Filler-only
queries return no matches. Identity and slug normalization stay unchanged.
Autocomplete does not expand associated entities, contextual keywords or typos:
Inazuma can suggest that artist, but not Business Question merely because
Inazuma created it. Full `GET /v1/search` retains broader keyword and typo
matching. Visibility, tenant, language and version eligibility still apply.
The host owns search-page navigation and suggestion links.

Search documents store their normalized terms. Native query-plan tests verify the indexed Latin/CJK paths against a
50,000-document catalog.
`ReaderSettings` combines language selection and content filters in one dialog:

```tsx
<SearchBox presentation="header" onSearch={(query) => navigate(`/search?q=${encodeURIComponent(query)}`)} />
<ReaderSettings
  kinds={["gallery"]}
  languages={[{ value: "en", label: "English" }, { value: "es", label: "Español" }]}
  language={language}
  onLanguageChange={changeLanguage}
/>
```

Render these under `ContentKitProvider` with `viewer={null}` for guests. Guest
language choices and filter overrides are stored per app in localStorage and
shared across tabs. Account filter choices come from ContentKit's database;
account languages use the provider's `languagePreference` adapter. Each domain
only offers its configured, user-toggleable entities; internal classifications
and required or locked rules never appear in reader settings. Labels use the
entities' localized names. Saving this domain's settings preserves choices for
entities offered by other domains. The configured `applies_to` content kinds
share one preference per entity, so a tag toggle can affect galleries and blog
posts together. `kinds` selects a listing context and displays controls when it
intersects `applies_to`; it never creates a second per-kind preference. Rows use
entity names and have no duplicate type headings.

The HTTP shape is flat and updates only the submitted entities:

```json
{"filters":[{"entity_id":"tag-id","visible":false}]}
```

`PATCH /me/content-filters` preserves omitted entities.
`setVisible(entityId, visible)` performs that one-entity update. Reset a choice
with `{entity_id, default: true}`; the reset follows current domain defaults and
suppresses old legacy choices. Independent account updates merge atomically.

Guest storage migrates v1 choices and pending registration snapshots into v2,
keeping the original v1 bytes. Conflicting old per-kind choices resolve to
hidden; explicit scoped resets suppress the older unscoped fallback. New shared
choices override all old values. Registration initialization uses the flat
`filters` array and never overwrites an existing account's settings.

```tsx
<ContentKitProvider
  client={contentkit}
  viewer={user?.id ?? null}
  language={routeLanguage}
  languagePreference={{
    load: (accountId) => loadAccountLanguage(accountId),
    save: (language, accountId) => saveAccountLanguage(accountId, language),
  }}
>
  {children}
</ContentKitProvider>
```

The adapter must check the expected account before reading or writing. Return
null from `load` when no language is saved. A localized URL does not change a
stored preference: only an explicit language selection does. The language
callback still belongs to the host's router.

Every sign-in carries the browser's guest filter choices into the account once
(`preferences.carryGuestFilters()`, run by `configure`): the server fills what
the account has not set, and a hide wins. The browser keeps them as its
signed-out choices. On a confirmed **new registration**, call
`contentkit.preferences.inheritAfterRegistration(userId)` to save the guest
language over the account's initial default; retries preserve a later language
choice and failed transfers remain pending in localStorage. Never call it for an
ordinary sign-in. `useReaderPreferences()` exposes the preferred language,
pending/error state and a retry action, which also retries a failed carry-over.

### Reading activity

Requests carry `ContentKit-UTC-Offset` and, signed out, `ContentKit-Anonymous-Id`: a random id the browser keeps in local storage (`anonymousId()`). The server keeps a signed-out reader's reading state, hidden items, recent searches and likes and dislikes under it. Allow both headers in the host's CORS policy. When the provider's viewer becomes an account, the client posts `POST /me/anonymous-link` once with the anonymous id it used, so that reading folds into the account, then starts a fresh one; signing out also starts a fresh one.

`useReadingProgress(contentId, { length, source })` reports one reading: an open when it mounts, then progress (active time on a visible tab with input in the last 60 seconds or playback, the furthest and current page or second, the length) every five active minutes and when the reader leaves (unmount, hidden tab, `pagehide` with keepalive), skipping unchanged reports. Keep it above the reader's mode switch. Attach `reading.page(index)` to each page's image (zero-based; the most visible page is the current one) or call `reading.setPage(n)` (1-based) in a paged reader; pass `reading` to `VideoPlayer`/`VideoMiniPlayer` (`reading={reading}`), or `reading.video(element)`; posts use `usePostReading`. Pass `enabled: false` to honor consent.

Cards report an open when clicked, with the list's surface, the 1-based position and, for search results, the page's `request_id`; the reader page's own open is then skipped. `useOpen()` reports one for a custom card. `ActivityReporter` (`reporterFor(client)`) batches events into `POST /activity` and stops while the content model's `signals` is false; `ProgressTracker` is the framework-free tracker.

The server turns these into reading state about 15 minutes later: each card's `viewer` carries `seen`, `completed`, `outcome`, `progress`/`progress_max`/`percent` and `position`, for signed-out readers too. `useContinue()` lists what the reader started and did not finish (`GET /me/continue`); `view_status: "unseen"` lists only what is new to them. `useHistory` is the signed-in reader's history (`useHistoryPage` by numbered page); only what their listing shows takes a place, so its pages are full and match `summary.total`.

`useHide(contentId, { hidden: card.viewer?.hidden })` hides an item from every list the reader is served, optimistically, with `undo()`; `client.discovery.hide(id)`/`unhide(id)` are the plain calls.

## Billing boundary

ContentKit stores content and the entitlement keys required to access it.
OpenRails owns products, prices, purchases and entitlement grants. The access
and version editors change content rules; they do not edit a second billing
catalog. Use OpenRails or billing-ui directly for product and price management.

Where the host passes `Deps.Products` (`kinds().products`), the version editor adds `SoldInPanel`: the products whose keys include the version's, with prices and other keys, and adding the version to a product or taking it out (`client.products`, `useVersionProducts`; root:products:write). For a host's own product screens, `useKeyLabels(keys)` with `EntitlementKey` shows keys as "Premium (tier)", "{title} (content)" or "{name} (membership)", and `ContentKeyPicker` adds a version by title search instead of a pasted key.

`Paywall` and `ChannelMembershipBox` call the host's `onCheckout({ key })` with an
entitlement key. The host resolves it through OpenRails and opens its billing
flow. These components never create free grants or infer a price. The purchased
content library remains available as `client.discovery.library()`.

## Upload and publication

Create the content and version first, then use the normal media upload API:
`client.media.upload(file, { ref, path })` presigns and transfers bytes, and
`client.media.commit(ref, ops)` attaches them and queues media processing.
ZIP extraction, thumbnails and other renditions run in the normal media
workers; their existing media progress remains available.

Uploading never publishes the content. Edit its metadata and call
`client.contents.publish(id, publishAt)` separately to accept durable publication.
The response may still have `live: false`: the server finishes processing and
storage publication in the background. Editor `version.publication` records
pending, waiting, running or failed work independently of an existing live
release. Reopening the editor reads that durable state. `useContent` observes
accepted publication until it completes or reports failure; it never unlocks
content by advancing the browser clock.

`publishWhenReady` submits once and observes due publication work for a bounded
time, including amendments whose previous release remains live. It returns the
latest content on failure, timeout or a future schedule; it never retries the
publication POST while processing continues.
The bulk uploader creates private drafts and follows the same upload/commit
flow. It has no publish-on-completion setting or publication status polling.

Chapters use start markers naming virtual manifest files:

```ts
await client.contents.setSegments(versionId, [
  { title: "Chapter 1", start_page: "pages/001.jpg" },
  { title: "Chapter 2", start_page: "pages/020.jpg", release_at: "2026-11-01T12:00:00Z" },
]);
```

Manifest order determines each chapter's files up to the next marker or the
end. Inserting `017c.jpg` or `019b.jpg` before `020.jpg` includes those files in
chapter 1 automatically. Hashes and original names remain file metadata; they
are not chapter membership lists. Preserve a returned chapter `id` when editing
its marker or title. Reordering files moves chapters with their markers; titles
and schedules follow the marker. Missing or duplicate markers require correction
instead of silently selecting another file.

Every chapter shares its version's access policy. Publication moves the selected
files from that version's `internal` area into `public` or `private`; one item
token opens its private folder and never a sibling version. Reader plans expose
completed chapters and an optional `next_release_at` observation hint, without
revealing future file paths.

A gallery page reads its plan beside its detail: `useReaderPlan(code or id, { version, language })` reads `GET /contents/{id}/reader`, which opens the version `useContentDetail` with the same `?v=` and language shows, and signs the first page window itself (`plan.read`: every rendition of the first open pages, at most 64 files). `usePlanRead(plan, { paths })` answers like `useMediaRead` but reads only the paths the plan did not sign, so the first images need no request after the plan; `useSegmentPages(plan, segment, rendition)` uses it. Opening a gallery from its code takes one round trip before the first page image, not four. A due hint triggers another read, not local access;
while it stays overdue, `useReaderPlan` backs off (2.5 s doubling to a minute) and stops after about two and a half minutes. A pending plan, or one whose pages or previews have no `id` yet, is read again at the same back-off until it settles, and this client's own `media.committed` / `media.processed` changes for the version re-read it at once: hosts need no poll of their own. A failed read is retried at 5 s doubling to 5 minutes, never sooner than `Retry-After`, about a quarter of an hour in all. Nothing is read while the tab is hidden or offline; showing it again resumes.

The bulk upload queue retains the exact commit batch until the server confirms
it. A retry reuses that batch ID and ordered operations. Browser persistence
is scoped to the API mount and the provider's explicit viewer ID; without a
known viewer, retries remain in memory only. Switching accounts aborts and
clears the visible queue, without resuming the other account's work.

`MediaReadinessNotice` uses shared `useMediaRead` SSE observation with an
editor-only status read, without signing image URLs. It shows ZIP extraction,
per-preset completion counts, encoding progress and failures. Observation stops
when the item is ready or storage capacity blocks progress. Reopening the
editor reads current server state; browser upload records are not processing
state. Account or item changes and unmount cancel the stream. A disconnect
reconnects up to three times with its cursor; retention expiry explicitly sends
a fresh `resync` snapshot. Exhausted reconnects show a retry action. There is no
processing poll option; signed URL expiry refresh remains independent. It waits while the tab is hidden or offline and compares expiries with the server's clock as estimated from its `Date` headers (`client.now()`).

`client.media.watch(ref, receive, signal, after?)` uses the client's normal
fetch, headers, token and credentials. It delivers `snapshot`, `progress`,
`resync` and `heartbeat` events; the latter carries only a cursor. It makes one
connection, leaving reconnect ownership with its caller. Upload `waitFor` and
`editorView` also use these updates, with their existing timeout and retry limits.

### ZIP upload at an admin entrypoint

`ContentUpload` is the same model-driven upload form used by the content
manager's bulk uploader. A host supplies its content kind, labels, defaults and
navigation; ContentKit creates drafts and chooses upload paths from that kind's
rules. It does not publish on completion.

```tsx
<ContentUpload
  client={contentkit}
  kind={galleryKind}
  labels={labels}
  defaults={{ language: currentLanguage, format: preferredFormat }}
  onOpen={(draft) => navigate(galleryEditorURL(draft))}
/>
```

The transfer stage shows actual callback bytes, such as `5 MB / 30 MB`.
After durable commit, retained processing snapshots supply ZIP extraction and
separately labelled rendition counts; unrelated presets are never summed into
an overall image count. Completed thumbnail derivatives appear while remaining
sources show placeholders. A bounded preview requests URLs for at most twelve
sources.

`MediaProcessingPanel` can also be mounted for an existing version's media item (`{kind, id: versionId}`):

```tsx
<MediaProcessingPanel client={contentkit} item={versionRef} />
```

This panel and the reader/gallery editor recover their counts and thumbnails
from the server after reopening. Browser storage is used only to resume an
unfinished transfer or retry its exact commit, not as processing state. The
host's regular editor retains the explicit Publish action.
