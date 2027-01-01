# ContentKit Host Integration Guide

ContentKit runs in the host's process as an engine (or standalone, `server/`)
for one tenant. The host configures it, mounts its routes and passes
providers; it never reads or writes ContentKit's storage
([Host references](#host-references)).

## Contract

One `New`, one `Start`, the routes mounted under one prefix, each route group
at its sub-path under `/v1` ([docs/api/routes.md](docs/api/routes.md)), and
`StartJobs` in the process that works jobs:

```go
ck, _ := contentkit.New(ctx, cfg, contentkit.Deps{
	Postgres: pool, ClickHouse: ch, Redis: rdb,
	Auth:  ak.Authenticator(), // who a request is (authkit/auth)
	Users: ak.UserInfo(),      // authors' names (authkit/userinfo)
	Store: bucket, Moderator: moderator, BodySanitizer: sanitizer,
})
_ = ck.Start(ctx) // serve: requests enqueue jobs
routes, _ := ck.Routes(contentkit.Routes{Prefix: "/api/contentkit", Groups: contentkit.AllRoutes})
for _, r := range routes {
	mux.Handle(r.Path, r.Handler)
}
```

Behind PgBouncer in transaction mode, `Deps.Postgres` is the PgBouncer pool and `Deps.PostgresSession` the direct configuration ([docs/pgbouncer.md](docs/pgbouncer.md)).

### Jobs

ContentKit runs its background work (search indexing, the analytics job and
its ranking precompute, publication, retention and release work) on its own River
client, on `Deps.Postgres` in `Config.Database.RiverSchema` (default
`{schema}_river`), never in a host's fleet or schema. `Start` builds that
client so requests enqueue; it works nothing. The process that works jobs
calls `StartJobs` (it starts the engine first if needed); `Close` stops them:

```go
// API process
_ = ck.Start(ctx)
// worker command (`run-worker`)
_ = ck.StartJobs(ctx)
defer ck.Close(ctx)
```

Which process works jobs is code, never configuration. The standalone
`server/` calls `StartJobs` itself.

Each River queue schema is its own: `New` refuses a `Database.RiverSchema`, `Media.WorkerSchema` or account media queue equal to another of them or to the catalog or account schema, since queues sharing a schema share a leader and each other's jobs. `Config.Schemas()` lists what an engine owns, defaults included, so a host sharing the database can check its own River schema and AuthKit's against them. Media processing is the stock
`contentkit-media-worker` image's ([Media worker schema](#media-worker-schema)).
`Engine.Reconcile` repairs derived catalog state (facets, access snapshots,
search marks and content paths) after a model change; the server CLI runs it as
`contentkit reconcile`. It also queues the withdrawal of live releases whose
`Required` upload is missing or, for a kind without `Publish`, failed; run it
after adding one, and once after the upgrade to v0.174.17.

## Host references

ContentKit can run embedded or as a remote service with its own database on
another machine. Hosts use only its client (`Engine.Client()` or
`contentkit.NewClient`), its routes and its event log: no SQL on ContentKit
tables, no shared transactions, no host callbacks inside ContentKit
transactions and no ContentKit table or schema names in host code.

A host keeps its own links to entities and editions, such as a translation's
artists and tags or its finished edition. ContentKit neither tracks nor
protects them: deleting or merging a linked entity and purging an edition are
allowed, and the host repairs its links.

| Need | Route (Go client) |
| --- | --- |
| Entities by id, in every state | `GET /v1/manage/entities?ids=` (`GetManageEntities`), at most 100: each with `state`, a merged one with its final survivor `merged_into`; unknown ids are absent. |
| Names to entities | `GET /v1/manage/entities/match?kind=&scope=&language=&normalized=&name=` (`GetManageEntitiesMatch`), at most 100 repeated `name`s: one result per name with at most two active, public ids (two is ambiguous). Literal by default; `normalized=true` folds case, accents and whitespace. An empty `scope` matches unscoped entities. |
| Edition status | `GET /v1/versions?ids=` (`GetVersions`), at most 100: `version_id`, `content_id`, `kind`, `languages`, `deleted`, `live`, `released`, `live_from`; a purged edition is absent. |
| Changes | `GET /v1/events` (`EventReader`): `entity.created`, `entity.updated`, `entity.deleted`, `entity.restored` and `entity.merged` beside the content and version events ([docs/events.md](docs/events.md)). |

The host reads the log with its own cursor and repairs what an event names:
links to a merged entity move to its `merged_into`, links to a deleted entity
or a purged edition are the host's to drop or keep. An edition is published
now when it is `released` and its `live_from` has passed or is absent (an
import that did not know it); no event fires when it passes. Queries that joined ContentKit tables read statuses in batches and
join in the host.

## Public surface

Hosts import the root package (`New`, `Config`/`Deps`, `Start`/`StartJobs`/
`Close`/`Ready`/`Probes`/`Reconcile`, `Routes`, `Client`/`NewClient`,
`EventReader`, account lifecycle, `MigratePostgres`/`MigrateClickHouse`),
`kinds`, `contentref`, `access` (permissions, keys, rules, `Actor`, the
`Billing` port), the wire and data types in `catalog`, `entities`, `channels`,
`content`, `contenturl`, `discovery`, `importer`, `signal`, `media` and
`media/versions`, and the stock `media/s3`, `media/avatar` and
`media/gateway` (with `media/token` and `media/layout`). Every store,
constructor, job and SQL helper is under `internal/`, which the compiler
keeps from hosts; `internal/boundaries` enforces the rest. The same code works
against an embedded engine (`Engine.Client()`) and a remote one (`NewClient`).

`NewClient`'s base is https, or plain http to a loopback host: a call through a plain http base elsewhere fails without sending anything, since the `hc` transport may add a credential. An in-process transport over the routes takes an `https://` base (its scheme is never dialed). The client follows no redirect: a 3xx is an `*Error`, so a credential never leaves its base. The same rule covers every URL ContentKit itself sends a credential or token to: `Config.Accounts.Avatars.Primary`, the media `BaseURL` and the standalone server's `openrails.base_url`. S3 endpoints may stay plain http on a private network: their requests carry SigV4 signatures bound to one method, path and checksum, never the key.

| Before | Now |
| --- | --- |
| `catalog.New`, `entities.New`, `channels.New`, `discovery.New`, `importer.New`, `contenturl.New`/`NewRouter`, their `Store`/`Options`/`Querier` | the routes, through the client |
| the blog group's `channels.New(...).List`/`Get` | `GetManageChannels(ctx, GetManageChannelsQuery{Slug: "blog", Limit: 2})`, then `GetManageChannel`: `auth_scope`, `owner_user_id` |
| `catalog.NewTotalsClient(base, hc).Totals` | `contentkit.NewClient(base, hc).GetCatalogTotals` |
| `catalog.RefreshPaths`, `Engine.ReconcileFacets` | `Engine.Reconcile` (`contentkit reconcile`) |
| `Engine.RiverJobs`, `WithRiverClient` | `Start` in API processes, `StartJobs` in the worker process ([Jobs](#jobs)) |
| `Engine.SetAccountDeleted`/`AnonymizeAccount` from a remote host | `PutAccountDeleted`, `PostAccountAnonymize` |
| `media.NewRegistry`, `media.Hooks`, `media/worker`, `media/workqueue`, `media/image`, `media/video` | the stock `contentkit-media-worker` image, `MEDIA_KINDS_FILE` from `Config.MediaRegistry()`; with master hooks, a worker binary of the host's own over `media/worker.Main` ([Masters](#masters-mediakindmaster)) |
| `workqueue.Migrate`, `migrations.Postgres` | `MigratePostgres` |
| `access.WithMemo`, `access.NewGate` | none: the engine memoizes each request |
| `catalog.ErrNotFound`, `entities.ErrConflict`, … | `*contentkit.Error` `Code` (`contentkit.CodeNotFound`, …) |
| `kindsroute.ContentModel` | `contentkit.ContentModel` |

## Auth

ContentKit has no auth of its own and no auth middleware goes in front of
it. The host implements two standard-library-only contracts from AuthKit's
module (`github.com/open-rails/authkit/auth` and
`github.com/open-rails/authkit/userinfo`), or passes AuthKit's implementations.
ContentKit links neither AuthKit's server nor its database runtime:

- `Deps.Auth` (`auth.Authenticator`, `ak.Authenticator()`): who a
  request is. Each route's gate asks it at most once per request and builds
  the `access.Actor` from the `Verified`'s `Identity`: `ID` is the subject,
  `Kind` a person (`auth.SubjectUser`) or an application, `Invoker` who acts
  on the subject's behalf when someone does, `Verified` the credential.
- `Deps.Users` (`userinfo.Lookup`, `ak.UserInfo()`): authors'
  names and usernames (Authors below).

ContentKit names its staff permissions, always the full
`root:<resource>:<action>`, as typed constants (`access.Permission`,
`access.Permissions()`); the host names none and spells none out:

| Constant | Permission | Holders may |
|---|---|---|
| `access.ContentCreate` | `root:content:create` | create and read their own content outside channels |
| `access.ContentEditOwn` | `root:content:edit-own` | read, edit, publish and manage media of content they created outside channels |
| `access.ContentWrite` | `root:content:write` | write and publish content, delete and restore its versions, and manage its images |
| `access.ContentViewRestricted` | `root:content:view-restricted` | see every content item in any state, listing, site or filter |
| `access.PollsWrite` | `root:polls:write` | write and delete polls, options and images; see scheduled ones |
| `access.CommentsModerate` | `root:comments:moderate` | edit, delete and restore anyone's comments; list every comment |
| `access.CommentsBan` | `root:comments:ban` | ban users from commenting anywhere in the app |
| `access.ModerationReview` | `root:moderation:review` | list and resolve held comments and content |
| `access.EntitiesWrite` | `root:entities:write` | create, edit, merge and delete entities, and set memberships |
| `access.AccountsLifecycle` | `root:accounts:lifecycle` | deliver AuthKit's account lifecycle over HTTP (a host service) |

Channels have their own AuthKit group in the `channel` persona. Declare
`access.ChannelPermissions()` and compose host-defined contributor, editor and
moderator roles from those capabilities. `channel:content:create` permits own
submissions, `channel:content:edit-own` manages own posts, and
`channel:content:write` manages all content/versions in that channel. Settings,
channel media and comment moderation have separate capabilities. Current grants
determine authority; metadata associations and owner attribution grant nothing.
See [Posts and channels](docs/posts-and-channels.md) for the complete configuration,
normal migration call and fixed-blog/creator-channel examples.

Declare them in the auth's roles from the constants, so a rename breaks the
build instead of drifting:

```go
rbac := authkit.NewRoles()
perm := map[access.Permission]iam.Perm{}
for _, p := range access.Permissions() {
	perm[p] = rbac.Root.Declare(p.String())[0]
}
rbac.Root.Role("moderator", perm[access.CommentsModerate], perm[access.ModerationReview], perm[access.CommentsBan])
rbac.Root.Role("editor", perm[access.ContentWrite], perm[access.PollsWrite])
```

The app's `Deps.Authorization` decides them, live, per check ([app authorization](docs/architecture/app-authorization.md)); an error is 503, never a grant. Per-item rights are the resolver's (`Owner`, `Editor`).

| Tier | Admits | Refuses |
|---|---|---|
| `open` (`/config`, `/media/presets`, `/codes/{code}`) | anyone; never authenticates | |
| `public` | anonymous without a credential, else the subject it proves | a credential that fails: 401 `unauthorized` |
| `user` | a signed-in person | anonymous: 401; an application: 403 `forbidden` |
| `staff` | a person or an application holding the route's permission in the root scope | anonymous: 401; without it: 403 |

Personal interactions (comments, reactions, votes, favorites, answers, own
bans) are a person's: an application gets 403 on public routes too. No staff
action asks for a recent sign-in: they are moderation and editing, all
reversible. Every refusal has `auth.Refuse`'s status and `WWW-Authenticate`
(a DPoP challenge stays the provider's) and ContentKit's body; an auth
outage, a panic in the auth provider or a `Can` error is 503 `unavailable`, and a credential that
ended between `Authenticate` and `Can` is 401. Hooks get the actor:
`access.Actor.Can(ctx, scope, perm)` asks its `Verified`, and `Person()`
tells a person from an application.

Any other panic while serving is 500 `internal_error`, its stack logged at ERROR; once an answer has started the connection is aborted instead (`http.ErrAbortHandler`). Through `ck.Client()` and `ck.VisitorClient` a panic is the call's error, never the host's crash. A host's own in-process transport over the routes should recover the same way. Every answer carries `X-Content-Type-Options: nosniff`.

A host mounting a module alone passes the same Auth: `content.Options.Auth`
(and `UserInfo`), `media.HandlerOptions.Auth`,
`media.UploadHandlerOptions.Auth`, `entities.Store.Handler(auth)`;
`contenturl.Router.Handler` needs none.

Hosts use the routes and `ck.Client()` (the same surface in process).
Search, typeahead, activity and discovery run inside the engine.

Ordinary content deletion always addresses versions, each by its own id:
`Client.DeleteVersion` (in process through `Engine.Client()`, or remote), that
is `DELETE /v1/versions/{id}`. Hidden single-version kinds expose their
sole version in `Content.Versions` and use the same operation. Deleting the final
undeleted version soft-deletes its parent in the same transaction. Restoring an
edition with `Client.PatchVersion` (`PATCH /v1/versions/{id}`) and `state: "published"`
restores only a parent automatically deleted for having no versions, preserving
its earlier draft or publication schedule. Moderation and owner deletion remain
separate embedded lifecycle operations and cannot be bypassed this way. There
is no ordinary parent-content DELETE route or Go method.

### Client address

The client's address is what location rules match and what anonymous votes and limits are keyed by. It is the request's peer, `Request.RemoteAddr`, unless the peer is one of `Config.TrustedProxies` (`trusted_proxies`, CIDR prefixes such as an ingress's `10.0.0.0/8`). From a trusted peer, ContentKit reads `Forwarded` or `X-Forwarded-For` right to left, skips every hop in a trusted prefix and takes the first other address; if every hop is trusted, the left-most. What a client sends ahead of the proxy's own entry is never read, so it cannot choose its address. A trusted proxy must write exactly one of the two headers: a request carrying both, or a hop that is not an address where one is read (`unknown`, an obfuscated `Forwarded` node), is 400 `invalid_request`. Write IPv4 proxies as IPv4 prefixes; an IPv4-mapped prefix is refused at `New`.

Leave `TrustedProxies` empty when the host rewrites `RemoteAddr` itself, as `net/http` hosts behind their own trusted-proxy step do: the peer is then the client. Behind a proxy with neither, every visitor is the proxy: location rules match nobody and all anonymous visitors share one key. `ck.VisitorClient(ip, host)` takes the client's address directly; pass the resolved one, never an unverified header. Give the host's AuthKit the same posture (its `HTTPConfig.TrustedProxies`, or `DirectPeerIP` when there are none), so both name the same client.

Anonymous keys count an IPv6 address by its /64, the least a subscriber is handed, so rotating addresses within it is one visitor; an IPv4 address counts alone.

## HTTP caching

Each route declares its caching in the route catalog (`httpapi.Spec.Cache`) and the gate writes it on every answer: `Cache-Control: private, no-store` unless the route is marked **Cached** in [docs/api/routes.md](docs/api/routes.md) (`GET /v1/kinds`, `GET /v1/catalog/totals`, `GET /v1/media/presets`). A cached route answers `public, max-age=N` only to an anonymous request without a credential, with a success, when the visitor's location rules did not shape the answer; otherwise it answers `private, no-store`. A domain with a whole-site location rule therefore caches nothing shared, since a cached answer would reach the visitors the rule covers. A CDN "cache everything" rule must honour these directives for `/v1/*` JSON; nothing else is safe to share, because reads embed signed media URLs and depend on the viewer, the domain and the visitor's location.

## Content ids

`content_id` is a canonical lowercase UUIDv7 (`contentref.ValidateID`), never
reused. Every boundary refuses anything else with `contentref.ErrInvalidID`:
`ContentRef.Validate`, media refs and routes, jobs and the upload SDK.
`content` routes take a host route id (an id, alias or `{id}:en`) and key rows
by the resolver's `Ref`, or by the route id itself when `Ref` is zero, which is
then 400 `invalid_request` unless lower case: one spelling, one key. Comment
and poll ids are UUIDs in any letter case and key rows by their stored form,
so one actor has one reaction per comment however its id is spelled. The
interaction tables refuse upper case (`CHECK content_id = lower(content_id)`).
Mint ids with Postgres 18 `uuidv7()` or `contentref.NewID()`;
`contentref.Parse` validates untrusted input. A content id names the media
folder `{tenant}/{kind}/{id}/`, so a reused id (an integer sequence restarted
after a reset) would hand a new item another's files.
Entity ids follow the same rule: an entity is a search document keyed by its
id (`CreateEntities` mints one when omitted).

Media never adopts leftovers:

- A folder's first manifest edit (a commit) is refused with
  `media.ErrFolderNotEmpty` (`*FolderNotEmptyError`) over a previous item's
  blobs.
- `Jobs.Purge(ctx, media.Deletion{Ref, Owner})` deletes a folder now, the
  explicit reset for deliberate reuse. Content owners commit `RetireItemsTx`; their existing purge executes it.
- `Jobs.SweepOrphans(ctx, media.OrphanSweep{Tenant, Kind, Exists, Grace, Delete})`
  lists a kind's folders and reports (or deletes) those the host's `Exists`
  check omits and whose newest object is older than `Grace`. Folders whose id
  is not a content id are always orphans. Run it from a host command or job.

### Migrating legacy integer ids

Give each legacy item a UUIDv7 derived from its original `created_at`,
preserving order, and keep the old integer in a host `legacy_id` column for
redirects and references only. Use `contentref.LegacyID(namespace, kind,
legacyID, createdAt)` when an import is re-run or ids are derived in more than
one place (same inputs, same id; rows without `created_at` get 2010-01-01 plus
the id in milliseconds). `namespace` is the host's own constant (`"doujins"`,
`"hentai0"`; lowercase letters, digits, `_`, `-`) and is hashed with the kind
and id, so hosts importing the same kind and id get different ids; never change
it after an import; `contentref.IDAt(createdAt)` (random low bits) only when the id
is generated once and stored. Import its media
from the old system straight into ContentKit under the UUID `content_id`,
idempotently (skip items whose manifest already exists). No integer content ids
in storage; legacy URLs resolve through content-code aliases
([Content URLs](#content-urls-contenturl)).

## Content URLs (`contenturl`)

Every content page is `/{lang}/{route}/{CODE}[/{slug}]`, e.g.
`/en/watch/G4VRQ3ZQ5/night-before-the-counteroffensive`. Every page is under
its language, the default included. The server reads only the code; sub-pages
are query parameters (`/en/g/{CODE}/{slug}?p=12`), so the slug can always be
omitted. The host chooses each kind's route; ContentKit owns the language
prefix, the code, resolution and canonicalization.

- **Codes** are 9 uppercase Crockford base32 characters (no `I L O U`), with at
  least one letter, random, unique per tenant across every kind, assigned once,
  never changed or reused. `ParseCode` accepts any case, `O`→`0`, `I`/`L`→`1`
  and hyphens. A request with another spelling of the code is redirected to the
  canonical one.
- **Registration.** Entities and content items register themselves (entity
  slugs come from canonical names, one per language; content slugs from each
  language's slug or title). The bulk import keeps a record's code (`code`).
- **Versions.** A gallery's editions share its page; the language prefix picks
  the default edition (the first live version serving the language). A
  specific version is `?v={version code}` (`contenturl.VersionParam`), never a
  path segment, so a version's canonical URL is its language page. Version
  codes are 4 Crockford characters with a letter (`ParseVersionCode`), unique
  within their content, fixed for the version's life; every version wire type
  carries `code`, and the import keeps a version's `code`. A `v` naming no live
  version shows the default edition. Hosts drop their own parameters
  (Doujins `?ver=`, Hentai0 `?v=<uuid>`).

Cards and content reads carry each item's `code` and language-prefixed `path`.

- **Canonical redirects.** `GET /v1/codes/{code}?lang=&v=` (`Client.GetCode`)
  answers `contenturl.Resolved`; the host parses its own paths
  (`contenturl.ParsePath`, `AcceptLanguage`) and redirects to `resolved.path`. A missing language
  prefix, a missing or stale slug, a wrong route, a merged code or a trailing
  slash gets a 301 to the canonical path, with the query (`?v=` included)
  kept. An unprefixed request (an old link) goes to the language
  Accept-Language names, else the default (the first of `Languages`, which
  the router requires). Every path ContentKit answers (content, cards, entities,
  the codes and alias lookups, sitemap feeds) carries its language prefix and
  that language's slug. `Visibility` returns `Visible`, `Hidden` or `Gone`.
  `Hidden` behaves like an unknown code and serves the host's 404 without
  leaking the slug. `Gone` answers 410. The engine's codes route group answers
  content items' and entities' visibility itself: a deleted entity is `Gone`,
  and merged entities resolve to their survivor. `kinds.Config.Routes()` maps
  every content and entity kind to its route. A code of a kind the
  configuration no longer has is `Hidden`.

- **Legacy aliases.** The bulk import (`POST /v1/import`, `aliases`; see
  [docs/import.md](docs/import.md)) records the old site's identifiers. Each
  alias is `(source, legacy_kind, key)`, for example
  `("hentai0-legacy", "video", "346791971")` or
  `("doujins-legacy", "tag-name", "netorare")`. An alias is written once:
  repeating it is a no-op and re-pointing it is a conflict. The host keeps
  its legacy URL-shape rules. It calls `POST /v1/codes/aliases?lang=`
  (`Client.PostCodesAliases`, up to 100 per call) and answers a 301 to
  `resolved.path` (`found`, with `locator` for a position such as a page),
  a 410 (`gone`) or a 404 (`not_found`), in one hop and before language
  negotiation.
- **Routes are reserved.** A content route serves only content pages: under
  it, any 9-character segment with a letter is read as a code, and a third
  segment as a slug. So `/watch/{CODE}/comments` redirects to the page. Put
  sub-pages in the query string, and keep other host pages off content routes.
- **Browser.** `@openrails/contentkit-ui/urls` (no dependencies) parses codes and
  builds paths from API links (`{content_kind, code, slug, slugs}`):
  `path(link, {language, query, version})` and `url()` always prefix the
  language (`languagePrefix`), `version` adds `?v=`; `hreflang()` lists every
  language plus `x-default`, the default language's prefixed URL, never a
  `?v=`. Its `canonical` result drives a client-side `history.replaceState`.
  It never computes slugs; those come from the server. `useContentDetail`,
  `VersionPicker` and `useVersionMenuItems` read and write `?v=` themselves
  (through the provider's `navigate`, else the browser history).

## Locked content (`kinds.Kind.Locked`)

What a viewer who doesn't open content (or a version) sees of it is each
kind's policy:

```yaml
content_kinds:
  gallery:
    locked:
      show: [cover, entities] # of description, cover, entities, attributes, length, reactions, favorites, views, comments
      preview: {pages: 3}   # optional: none unless set
```

Its id, code, path, title, languages, traits, owner, creators and paywall
(`decision`) always show; its body and private media never do. A kind
without `locked` shows `description, cover, entities, attributes, length`: no
preview, counts or comments. With it, exactly what it names.

| `show` | Withheld otherwise |
|---|---|
| `description`, `attributes` | the content's and locked versions' (empty) |
| `cover` | detail and cards (none); nor is it an entity's automatic cover |
| `entities` | detail and cards (none) |
| `length` | versions' and cards' `pages` and `duration_ms`, versions' `segments`; the reader plan's `pages`, locked segments and `directories` |
| `reactions` | like and dislike counts (cards, `GET .../reaction`); liking and disliking answer `403 forbidden` |
| `favorites` | favorite counts (cards, `.../favorite`); favoriting needs only visibility: a wishlist is the reader's own |
| `views` | view counts (cards, detail) |
| `comments` | comments, as below |

Hidden counts are absent, never zero. `preview` is the free leading pages
when the access rule names none; a rule's own `preview` wins. Release copies
those released pages' reading renditions to the version's public area, and the
reader plan lists them as unsigned public URLs to every reader who does not
open the version.
Detail, cards (lists, search, typeahead, rails, similar, recommendations,
entity pages, `me` favorites and history), the reader plan and interactions
apply it; the media read API lists a locked item's public files alone (its
cover, and a version's free preview pages), never its private files or their
count.
Staff, creators and primary-channel editors see everything. Sitemaps,
codes and notifications carry only ids, codes and paths; stats and import
are staff's. `GET /v1/kinds` spells out each kind's effective `locked`.

## Downloads (`kinds.Kind.Download`, `Deps.Downloads`)

`GET /v1/versions/{id}/download` serves what the version's kind
serves to viewers who open the version (editors and staff always), as
the host's policy allows, each granted download charged once to
`media.downloads`. A pages ZIP holds the pages released so far: a chapter
still scheduled is left out, not waited for.

```yaml
content:
  content_kinds:
    video:
      download: {serve: original}   # default of players: the video as uploaded; {off: true} for none
    gallery: {}                     # readers serve pages: a ZIP of the released pages
media:
  downloads:
    anonymous: [{limit: 5, per: 1h}]   # by address
    user: [{limit: 20, per: 1h}]
    tiers: [{tier: premium, quotas: [{limit: 50, per: 1h}]}]   # the first tier held replaces user
    ttl: 5m                            # a download URL's life
```

- **Policy** is the host's `Deps.Downloads` (`versions.DownloadPolicy`):
  `Decide(ctx, DownloadRequest) (DownloadDecision, error)` runs after the
  access check, before the quota, for files and zips. The request carries
  the actor, the tiers it holds, `Editor`, the version (`Version`, by its id, and its parent `Content`), its kind, its
  `Language` and `Title` (in that language when it has one there), its
  entities (`{kind, slug, name, attributes}`, its own and its content's, named in its
  language), its effective `access.Rule`, `Released` (when it went live) and
  `Pages` (0 for a file). The decision allows it, or refuses with the host's
  `Reason` and `AvailableAt` (403 `download_unavailable`, nothing charged),
  names pages (from 1) to `Mark` (files ignore marks) and may `Name` the
  file (no extension; ContentKit cleans and bounds it and adds the
  extension). `Mark(ctx, actor, version, page, bytes)` marks them. Nil
  allows everything and marks nothing.
- The route answers `200` JSON `FileDownload{url, name, type, size,
  expires_at}`; navigate to `url` (contentkit-ui's `useVersionDownload` and
  `VersionDownloadButton` do). It is `archive?for=&mark=&name=&ticket=`
  (`&file=true` for an original), relative to the download route:
  `GET /v1/versions/{id}/archive` streams the masters where they are stored
  (the originals under the identity recipe): a ZIP of the released pages, or
  the video's master. Unmarked, the same revision is byte-identical on every
  request (exact `Content-Length`, `ETag`, ranges), cached privately. A ZIP
  with marked pages is marked and zipped anew for every request, never
  cached (`Cache-Control: private, no-store`, `CDN-Cache-Control: no-store`,
  no length, validator or ranges). Files are named by the policy's `Name`,
  else the title, plus the file's extension.
- Once the request is read, `archive` clears the connection's read and write deadlines, so a host server's `ReadTimeout` and `WriteTimeout` never cut a download; the progress stream bounds each write instead. Middleware that wraps the `http.ResponseWriter` must implement `Unwrap`, or the host server's timeouts still apply.
- `202 Pending` while the file is placed or produced, `403` locked or
  `download_unavailable`, `404` no download for the kind, `409 no_download`
  when the version has nothing to serve, `429 rate_limited` with
  `retry_after`.

## Interactions (`content`)

The content module owns comments, reactions, favorites and polls in
ContentKit's `content_*` interaction tables. They target ContentKit's own
content items, their versions (each by its own id) and entities, stored under
the target's kind from `kinds.Config` and its id: `(tenant_id, content_kind,
content_id, content_version_id)`, a version's with its parent read from the
catalog. A work's interactions and each version's stay apart. Routes are
`/v1/contents/{id}/comments|like|dislike|reaction|favorite|can-comment`, the
same under `/v1/versions/{id}/` for one version (a content route refuses a
`version` query with 400 `invalid_request`),
`/v1/entities/{id}/like|dislike|reaction` (entities take reactions only), then `/comments/{cid}/...`,
`/comments/latest`, `/comments/admin?content_kind=&author=`, `/polls...`,
`/moderation/...`, `/comment-bans...` and `/global-comment-bans...`. A merged
entity answers as its survivor; a deleted one, or content the request's site
excludes, is `404`.

Comments carry a `language` (one of the site's, or none): `?language=`
narrows a list or the latest feed to one thread, and a reply joins its
comment's. A content item's `comments` setting (`PATCH /v1/contents/{id}`,
its editors) is `open`, `closed` (existing comments show; new ones and edits
answer `403 comments_closed`) or `hidden` (none show). Comments on content
a viewer can't open (or a version-level comment's version) and doesn't edit
follow its kind's locked view (Locked content below): unless it shows
`comments`, lists, replies and the latest feed withhold them, the standing
(`GET .../can-comment`) says `locked`, and posting, replying, editing and
reacting answer `403 comments_locked`; moderation queues keep them. The reader's favorites,
as cards, are `GET /v1/me/favorites`; reaction and favorite counts reach `content_facets` (`likes`, `dislikes`,
`favorites`, `rating`) through the catalog's counts job.

Ports (in `content` unless qualified):

| Port | Required | Contract |
|---|---|---|
| `Auth` | yes | `auth.Authenticator` (Auth above); the engine fills it from `Deps.Auth` |
| `UserInfo` | no | `userinfo.Lookup`: authors' names (Authors below); the engine fills it from `Deps.Users` |
| `Media` | no | poll images and avatars in ContentKit media (see below); absent = image routes answer 501 |
| `TextProcessor` | no | `ProcessText`: comment bodies are plain text (default trims whitespace); render them as text, never as HTML |
| `ContentModerator` | no | `Screen(ModerationInput) → Verdict{Decision, Reason, Model, PromptVersion, Confidence}` before a comment publishes; absent = publish (see Moderation) |

**Authors.** Comments, replies, the latest-comments feed, held items and
bans show each author as `{id, name, username, avatar, avatar_srcset}`:
`name` and `username` from `UserInfo.Get` (never the email), with one `Get`
per response, never per author, and the avatar's current image, read from
the item cache in one query per response (`Config.Accounts.Avatars`, Avatars
below), else the kind's default. An id the directory does not
hold (a deleted account) has no author; a directory failure is logged and
leaves bare ids, never failing the response. Without `UserInfo` authors are
bare ids.

**Publishing waits for media.** Publishing or scheduling an item, or
publishing a version of a published item, answers `409 not_ready` while a
version that would go live still has pages or video producing, a failed file,
or a publication not yet current for its files; `error` says which. Scheduled
items go live at their time without another check, so they need ready media
when scheduled. Uploads a client has not committed are not visible to the
server: editors keep Publish disabled until their uploads commit. The SDK's
`contents.publishWhenReady` waits out the seconds between files finishing and
their publication going current; headless publishing already waits.

**Content and poll images.** Every file of a content lives in a version,
whose item is `{kind}/{version id}/`, named by the version's id alone: there
is no content-level item, and versions share no files. A version's cover is one of its uploads with a
public preset (shown while locked). Its body images are its
`Body` uploads (`Named`, with a private image preset and no public one, of a
kind that publishes nothing): private files behind the version's item token,
so a locked version's body images reach nobody else, and its openers, free or
paid, are signed them as they are pages. A body image taken by `POST
/versions/{id}/images` belongs only to that version. New versions begin
empty and receive explicit uploads; no sibling text or images are copied. Poll images
live in `poll/{poll_id}/`. Each is a `Named` upload (the server
names it `i-{uuid}`).

**One default-version rule.** A language opens the first live version by
position serving it, else the first live version (`position` is creation
order until staff reorder; contentkit-ui `defaultVersion`, Go
`catalog.DefaultVersion`). Cards show that version and its cover and link to
the language page; a card a filter narrows to another version links with
`?v=`. Detail carries every version's `cover`; `Content.cover` is the default
edition's (meta tags). Entity covers and sitemap `image`s follow the same rule
per language.

Nothing stores an image URL: a public file's name carries a generation that
changes on every republish. Covers and poll images store the name; a body
stores a reference, `contentkit:i-{uuid}` (the SDK's `imageRef`), which
`Deps.BodySanitizer` (`catalog.HTMLSanitizer`, `SanitizeHTML`) must keep. Bodies are HTML: every write, the bulk import included, runs them through it, and the default strips every tag. Reads resolve a body's references to signed
URLs of the opened version's private images, a cover to its current public
file; one not rendered yet stays as it is.

| Route | Body | Result |
|---|---|---|
| `POST /v1/versions/{id}/images` | `{"image": "i-…"}` | `{"ref", "url"}`: the reference for the body; a URL that shows it now (null until rendered) |
| `PATCH /v1/versions/{id}` | `{"cover": "i-…"}` (`""` returns to its first) | the version, `cover.url` null until it has a public file |
| `PUT /v1/polls/{id}/image` | same | `{"image_url"}` (same) |
| `PUT /v1/polls/{id}/options/{oid}/image` | same | `{"image_url"}` (same) |

Public files exist only while the item is live; its editors see an
unpublished item's images through an editor read (the SDK's `useContent`).

There is no `Recorder` and no `Moderation` port: the server logs reactions and
favorites to the activity log as it writes them, and the `ContentModerator`
decides comment publication.

The tenant is pinned at construction and stamped on every row; a `ContentRef`
of another tenant passed to any read is `content.ErrTenant`, never remapped.
The host imports existing data with explicit tenant and content references
after initializing fresh stores ([docs/migration.md](docs/migration.md)).

## Moderation (comments)

Every comment create/edit is screened through `Options.Moderator` after
sanitizing; the moderator sees the tenant, the opaque actor, the commented
content's reference, the kind, the comment id on an edit, and the text.
Content items are not moderated: their editors are authorized staff and
owners. The verdict sets the comment's `moderation` state:

- `approve` publishes (`201`/`200`).
- `reject` stores nothing and answers `422 {"error": reason}`
  (`content.RejectedError` in Go).
- `review` stores the item `held` (`202` on create): it is not counted, not
  indexed, cannot be replied to or reacted to, and is invisible to every reader
  except its author, who sees it with `moderation: "held"` and
  `moderation_reason`. An edit re-screens: a published one is withdrawn on
  review (`202`). Its author can't edit a held or rejected comment
  (`403 comment_moderated`), so only a reviewer's approval or a release
  publishes it; a moderator's edit of a held one publishes on approval.
- A moderator error or an unknown decision **fails closed to `review`** with
  the reason "awaiting review"; the error is kept for the reviewer. Nothing is
  ever published unscreened and no submission is lost.
- No moderator: everything publishes.

Review queue: `GET /v1/moderation/held?kind=comment&cursor=&limit=` pages
held comments oldest-first (each carries the body, the content
reference, the reason, model, prompt version, confidence, any moderator error
and `revision`); `POST /v1/moderation/{kind}/{id}/resolve
{"revision","decision","reason"}` (the actor id is the reviewer) writes the
final state: `approve` publishes (counts and the keyword index follow),
`reject` keeps the comment author-visible as `rejected` with the reason. Both
need `root:moderation:review`.
`GET /comments/admin` shows every state with real bodies and authors, by content kind or `author`, including `author_hidden` for accounts hidden during a ban. The review queue also keeps hidden authors’ held comments.

Screening is revision-fenced. A decision must echo the held `revision`, so it
cannot publish an intervening edit. Edits are screened outside SQL
transactions, then a short source-revision CAS transaction commits the verdict;
a concurrent edit returns `409` for retry. Provider waits never hold row or
subject locks.

Banned words and IP bans are data staff edit (`root:comments:moderate`) for one
app; like global comment bans, sibling apps in a tenant do not share them:
`GET|POST|DELETE /v1/moderation/banned-words` (`{"word", "action"}`: `mask`,
the default, replaces each word containing it with asterisks; `reject`
refuses the text) and `GET|POST|DELETE /v1/moderation/ip-bans`
(`{"network", "reason", "until"}`: an address or CIDR network; a bare IPv6
address bans that one address, so ban its `/64` to cover a subscriber). They apply to
every comment body and anonymous name before the moderator; an IP-banned write
answers `403 comment_banned` with ban scope `ip`, and moderators are exempt.
Imported comments get the mask words too, but a reject word never refuses
imported history. A banned-word change applies at once on the replica that made
it and within 30 seconds on the others. An app holds at most 10,000 banned
words, and a write past that answers `400 invalid_request`.

Doujins adapter (`moderator{svc}` on the old `Moderation` port): implement
`Screen` instead of `Check`; return `Verdict{Decision: DecisionReject, Reason}`
where it returned `RejectModeration(reason)`, `DecisionApprove` where it
returned nil; grant `root:moderation:review` and point the admin review page at
`/moderation/held` and `/moderation/{kind}/{id}/resolve`.

Each `Screen` is bounded by `Options.ModeratorTimeout` (5s); a failure holds
the write. After 3 consecutive failures the moderator is skipped (writes held
at once) for `Options.ModeratorCooldown` (30s); then one trial call reaches
it while other writes are still held, and its result closes or reopens the
breaker. The engine's `contentkit_moderator` probe fails while it is tripped.

## Anonymous participation

Signed-out visitors only read unless `content.Options.Anonymous` says
otherwise: `Comments` (under an `anon_name`), `Reactions` (likes and
dislikes of content and comments, one per browser: keyed by the anonymous id
the SDK sends as `ContentKit-Anonymous-Id`, without which a signed-out
reaction is `400 invalid_request`; no address is stored, and signing in moves
them to the account) and `Votes`
(multiple-choice polls, keyed by IP and counted separately from signed-in
votes, so one person can vote once each way and a changing address votes
again). Favorites always need a signed-in actor. A refused anonymous attempt is `401 unauthorized`.
`GET /config` answers the setting (`{"anonymous": {"comments", "reactions",
"votes"}, "comment_max_length"}`) and `GET /{kind}/{id}/can-comment` carries
`anonymous`, so a client shows a sign-in prompt or an anonymous form from the
server's answer. `content.Options.CommentMaxLength` (default 2,200 characters)
bounds comments and edits: longer is `422 comment_too_long` with
`details.max`; the standing carries it as `max_length`. An anonymous name is trimmed
and limited to 60 Unicode characters (`400 invalid_request` beyond that).
Banned-word rules mask the stored name or reject it with `422 moderation_rejected`.

## Interaction limits

ContentKit limits each actor's interactions itself: the user id, or the IP
for an anonymous actor (an actor with neither, and `Engine.Client`, is not
limited here; a credential, even a staff key, always is). Hosts
keep no limiter around these routes; the edge (Traefik) keeps the generic
per-IP ceiling. Every attempt spends one, so undoing (unfavorite,
`DELETE .../reaction`) costs the same as doing. Each rate is "at most `Count`
in any `Per`"; an action with two must pass both.

| Action | Routes | Default |
|---|---|---|
| `comment` | `POST /{contents\|channels}/{id}/comments` (top-level and replies), `PATCH /comments/{cid}` | 5 per 5 minutes and 20 per hour |
| `comment_reaction` | `POST /comments/{cid}/like\|dislike`, `DELETE /comments/{cid}/reaction` | 30 per minute |
| `reaction` | `POST /{contents\|entities}/{id}/like\|dislike`, `DELETE …/reaction` | 30 per minute |
| `favorite` | `POST` and `DELETE /{contents\|channels}/{id}/favorite` | 20 per minute |
| `poll_vote` | `POST /polls/{id}/vote` | 30 per minute |
| `anonymous_reaction` | the reaction routes, signed out | 10 per day |

`anonymous_reaction` counts the signed-out browsers that react to one target from one address (an IPv6 /64), the bound on ballot stuffing now that each browser has its own reaction: a browser changing its own reaction spends nothing more, and accounts are not counted. Override any of them in `content.Options.Limits` (`Comment`, `CommentReaction`,
`Reaction`, `Favorite`, `PollVote`, `AnonymousReaction`, each `[]content.Rate{{Count, Per}}`).
`Limits.Redis` (a Redis or Garnet client) shares the counts across replicas
under `Limits.KeyPrefix` (default `contentkit:content:rl:`) plus the tenant;
without it each process counts alone (logged at start). A Redis error falls
back to the per-process count for a second and adds to the expvar
`contentkit_content_ratelimit_redis_errors`. The limiter gives Redis 100 ms per
check, which holds only if the client honours the context: give it short dial,
read and write timeouts, as helpers' `deps.NewRedis` does. A refusal is `429 rate_limited`
with `Retry-After` and `{"action", "retry_after"}` in the body
(`*content.RateLimitError`, `errors.Is(err, content.ErrRateLimited)`).

`content.Options.DuplicateWindow` defaults to zero (off). When enabled, a
signed-in author cannot save the same processed body on the same target,
reply parent (or top level), and language within that duration. Non-deleted
comments in every moderation/visibility state participate. Refusals return
`422 duplicate_comment`; anonymous comments are exempt. The check runs inside
the insert transaction after parent validation, under the account's existing
transaction advisory lock, so concurrent creates cannot both pass and failed
saves leave no duplicate record.

Thread lists, replies and the admin list reject offsets above
10,000 with `400 invalid_request` and `offset is at most 10000`. Other lists
keep their existing pagination behavior.

The latest comments feed (`GET /comments/latest`) pages by `cursor`, the previous page's `next`: dated comments newest first, then those of unknown time. Each page reads `limit` comments from the cursor and holds those the caller may see, so it may be short or empty while `next` continues; `next` is absent at the end. A cursor the feed did not hand out is `400 invalid_request`. `useLatestComments` reads past up to four empty pages a load; a load that still found none leaves `hasMore` true.

## Comment bans

A ban is current state only: `{user, scope, reason, until, by}`, no history.
It stops every new comment of that user in its scope: top-level, replies (to
anyone, themselves included) and edits of their comments, on any content in
the scope, their own included. It hides and deletes nothing, and does not stop
reactions, favorites or votes. Scopes:

- `owner:<id>`: content whose resolver `Owner` is `<id>`; managed by that
  owner, any signed-in user, over their own scope only.
- `group:<id>`: a channel and the content it owns (`/channels/{id}/comment-bans...`); managed by holders of `root:comments:ban` and the channel's comment moderators.
- `global`: the whole tenant; managed by holders of `root:comments:ban`, a person or an application (`Engine.Client()` holds every permission), over that scope only.

| Route | Scope | Result |
|---|---|---|
| `GET /comment-bans?limit=&offset=` | the caller's owner scope | `[CommentBan]`, newest first |
| `PUT /comment-bans/{user}` `{"reason","until","at","start_unknown"}` | the caller's owner scope | the ban (created or replaced) |
| `DELETE /comment-bans/{user}` | the caller's owner scope | `204`, idempotent |
| `GET`, `PUT`, `DELETE /global-comment-bans[/{user}]` | `global` | the same; `GET /global-comment-bans/{user}` is that user's ban, `404` when none |
| `GET /{kind}/{id}/can-comment` | the caller on that target | `{"can_comment", "ban", "anonymous", …}` |

`until` is optional (absent: until lifted) and must be in the future; an
expired ban stays listed with `expired: true` until lifted or replaced.
A ban begins when it is set. On every ban route (owner, channel and global), a host recording a ban another system imposed, such as a legacy import, keeps its start: `at` as the source recorded it (not in the future), or `start_unknown: true` when it recorded none, which leaves `banned_at` absent and lists the ban after dated ones. Only a holder of `root:import:write` (`Engine.Client()` holds it) states a start; anyone else is `403 forbidden`.
`CommentBan` carries `user_id`, `user` (Authors), `scope`,
`reason`, `until`, `banned_by` (the person or application that set it, `contentkit` for `Engine.Client()`), `banned_at` and `expired`. A banned write is
`403 comment_banned` with `ban: {scope, reason, until}` (never who banned);
when both scopes apply it reports the one lasting longer
(`*content.BannedError`, `errors.Is(err, content.ErrCommentBanned)`). Anonymous
commenters have no identity to ban. `AnonymizeAccount` removes the bans of a
deleted user and of their owner scope, and blanks them as `banned_by`.

For account bans, call `Engine.SetAccountHidden(ctx, accountID, true)` and
pass `false` when the ban ends. This is separate from scoped comment bans and
account deletion. It hides that author's comments from other readers, latest
comments, published counts and account comment statistics. Authors can still
see their own hidden comments in threads/replies and their standing count,
just as they see their held comments; the latest feed remains public-only.
Staff lists keep them. New comments by a hidden author are stored hidden.
The account's likes and dislikes on comments, content and entities also stop
counting and notifying until unhidden; favorites and poll votes are unaffected.
Reactions remain stored, and those hidden at permanent anonymization stay uncounted.

Only approved, undeleted comments with `author_hidden=false` contribute to
`comment_count` or `reply_count` or publish notices. Hiding withdraws reply
and like notices; unhiding restores eligible notices with their existing
identities. Holds, rejections and deletions survive hide/unhide. Approving,
editing or restoring a hidden comment cannot publish it until unhidden.
Repeated hide/unhide calls do not change counts again. A like notice uses
`comment.liked:<comment id>:<liker id>`: unlike withdraws it and re-like
restores the same notice, without adding another.

## Polls

Polls accept predefined choices only. `kind` defaults to `multiple_choice`;
other kinds are rejected with `400 invalid_request`.
Create a poll with two to ten options in one of the site's languages (a
question of at most 300 characters, options of at most 200), then vote through
`POST /polls/{id}/vote`. A vote is final: concurrent retries never add another
vote. A signed-in vote stores no IP address. Signed-out voting follows
`Config.anonymous.votes`. An address holding imported keyed votes on a poll
([bulk import](docs/import.md)) has voted there: its signed-out vote adds
nothing and answers the latest of those choices as its own.

Imports through `PostImport` can replace choices after voting: kept IDs keep
votes, removed choices lose their votes, and counts settle in the same
transaction. Staff choice mutations remain locked after voting. Upload legacy
poll images with `Client.IngestMedia`, then select their `i-{uuid}` names with
`PollRecord.Image` / `PollOptionRecord.Image` (omitted preserves, empty clears).
The staff option-image setter keeps its voted-poll refusal.

Hosts must clear only preferences they imported, using the named user, target
and original batch source. `FavoriteRecord.Removed` and `ReactionRecord.Value=0`
can clear a row owned by that source or a pre-provenance row with `NULL`
`import_source`; a cleared row records the source. The three provenance states
are `NULL` for unknown history, an empty string for native writes, and a nonempty
string for an import source. Native writes, including same-value actions after an
import, set the native marker. Import clears protect native-marked and
other-source rows; non-clear imports update only their own source's rows.
Hosts must select only their own historical imports when clearing unknown rows;
nothing infers ownership from timestamps or account IDs.
`LegacyReadingRecord.Removed` clears the separate legacy progress fact with its
source change time in `LastReadAt` and optional `Revision`; native measured reading stays. See [import details](docs/import.md) for ordering, bulk
recounts and host call examples.

`closes_at` (optional, `PATCH`-able, `null` clears it) and `is_active = false`
close a poll for voting; its results remain readable, on its own link too.
`closes_at` must come after `live_at`. Scheduled questions are
visible only to staff until their opening time.

Free-text submission, automatic grouping and classifier dependencies are
removed. The database stores only choice polls; questions have no kind column
or answer table.

## Feedback after reactions

`Config.Interactions.Feedback` asks readers why they liked, favorited or disliked content. Only the content kinds in `kinds` ask, each naming the entity kinds its answers pick from:

```yaml
interactions:
  feedback:
    kinds:
      gallery: {tags: [tag], artists: [artist], series: [series, character]}
    favorite: 0.2   # share of each reaction asked about; these are the defaults
    like: 0.2
    dislike: 0.1
    dislike_hideable: 1   # a dislike that can suggest hiding a tag
    per_day: 1      # prompts per person in 24 hours
```

After a reaction the client calls `POST /contents/{id}/feedback` with the reaction (`like`, `favorite` or `dislike`). It answers a prompt, recorded as offered, only when the reader holds that reaction now, the reaction is sampled (the same draw every time for one person, item and reaction), the reader has had fewer than `per_day` prompts in 24 hours and has never been asked about the item. A dislike samples at `dislike_hideable` when one of its culprit tags is `hideable` and no earlier prompt of the reader's suggested hiding it, so readers learn they can hide what they dislike; any other dislike samples at `dislike`. `PATCH /contents/{id}/feedback` stores the answer:

- like or favorite: `artwork`, `artist`, `story`, `series`, `tag` (naming one of the item's tags) or `other`; the answer's `follow_up` is following the artist or series, or browsing the tag.
- dislike: `bad_art`, `bad_story`, `not_into` (naming one of up to three culprit tags: those the domain's content filters offer, or that the reader already dislikes), `misleading` (cover, title or tags) or `other`.
- `other` takes up to 280 characters of text.
- `not_into` a tag the filters can hide (`hideable`) suggests hiding it; `hide: true` writes the account's `content_filter_prefs`, and a signed-out browser keeps the choice itself.

A signed-out browser is the person by its anonymous id (`ContentKit-Anonymous-Id`); its prompts and answers count as its activity. `content_reaction_feedback` keeps one row per person and item: the reaction, the answer, the tag suggested for hiding and whether it was taken. Account erasure deletes the account's rows, and anonymous expiry an idle browser's. An answer is logged as its reaction with the reason; the text never leaves PostgreSQL and ContentKit does not analyze it. An optional AI layer can read it through a port.

## Account lifecycle and interaction erasure

Applications consume AuthKit's retained lifecycle events. On `user.deleted`,
call `ck.SetAccountDeleted(ctx, id, true)`; on restoration pass `false`. A host
of a remote ContentKit calls the routes instead, as a service holding
`access.AccountsLifecycle` (`root:accounts:lifecycle`):
`PUT /v1/accounts/{id}/deleted` with `{"deleted": true|false}`
(`Client.PutAccountDeleted`) and `POST /v1/accounts/{id}/anonymize`
(`Client.PostAccountAnonymize`), both 204 and idempotent.
`GET /v1/accounts/{id}/erasure` (`Client.GetAccountErasure`, Go `Engine.AccountErasure`) reads one account's state in this app (`active`, `deleted`, `purging`, `purged`) with its erasure's `requested_at` and `completed_at`: an erasure is pending while it has the first and not the second.
This changes author display to `<Deleted>` without deleting interactions.
Comment responses use the existing `anon_name` shape without a profile or
account id, so older UI clients display the same label. Ownership remains in
storage until purge and is restored with the account. A deleted account can
also be hidden; clearing either state does not clear the other. Permanent
anonymization preserves comment visibility and counts, including hidden
comments, while removing the hidden-author account marker.
Check current account state before replaying an old deletion/restoration event.

Pass no `OnPurge` callback: AuthKit purges first and records `user.purged`.
Each host's event reader calls `ck.AnonymizeAccount(ctx, id)` and advances its
cursor only after it succeeds. Comments and anonymous reaction/favorite/vote
contributions remain, with their existing counts. Their fresh random actor
key preserves one-person-per-work ranking across versions and interaction
types. Reading statistics use that anonymous key too; the temporary account-to-key mapping is discarded on
completion. Avatar, recent-search and provider cleanup remains part of
the operation; AuthKit's purge has already erased the inbox. A failure is retryable. No periodic erasure sweep is required:
the event reader keeps the obligation pending until completion. Normal startup
allows unfinished purges, including ones the reader has not reached, and never
waits on the avatar primary's receipt for them. The shared avatar URL can remain
reachable until its primary finishes. The `contentkit_account_anonymization`
probe reports purge obligations older than 15 minutes without this app's receipt;
it does not affect `New`.

For a purge, `New` returns `ErrErasureReplayRequired` only when this app's receipt
exists but neither its local completion fence nor lifecycle state `purged`
remains, proving a catalog restore. An app intent without a local fence or
`purging` row also blocks startup. Restore replay repeats `AnonymizeAccount`,
preserving anonymous contributions and removing restored comment, creator and
owner attribution.
Retry replay until its report is complete; a cleanup failure returns an error
and leaves work remaining.

For replicated ClickHouse, configure `ClickHouse.Cluster` with the complete
single-shard replica set, and route its connection pool only within that set.
Cleanup verifies Keeper membership and waits for cluster-wide synchronization
before copying. Missing, unhealthy or incomplete replica configuration keeps
cleanup pending before moving signal data. Counts retain their totals while
the signed-in/anonymous reader split changes. Privileged content/entity imports
and moderator provenance remain host responsibilities; this is not a general
backup-restore or privileged-write policy.

Reading follows the [analytics erasure contract](#analytics-account-deletion).
`MigrateClickHouse` records in the account schema that the app has a signal plane (run `MigratePostgres` first). An app whose plane was never provisioned has no activity to erase; once one was, an engine without ClickHouse returns `ErrSignalPlaneRequired` and the deletion stays pending. Any configured-plane failure returns an error: keep the deletion pending and retry.

Content anonymization commits atomically:

- a permanent tenant/subject fence in `content_erased_subjects`; later writes by
  that subject fail with `content.ErrSubjectErased`;
- the subject's reactions, favorites and poll votes move to the anonymous key
  with counts unchanged; comments (shown as `<Deleted>`), authored items,
  owned entities and reposts lose the account id;
- removal of the subject's comment notifications, creator profile, content
  filter preferences and comment bans of them or in their owner scope (bans
  they set stay, without their id);
- location rules and their history keep what changed and when, without the subject as creator, updater or actor.

Media stores no account id: manifests name no uploader and no editor who restored pages, and the commit rate limit forgets an uploader one window after its last commit. An avatar's folder path keeps the account id: it is the permanent storage fence that keeps a purged id's avatar unwritable, and its cache row is folder bookkeeping, not attribution.

Every writer that stores an account id takes the subject fence and refuses an erased one: comments, reactions, favorites, votes, reposts, content creation (`created_by`) and creators, channel owners and imports naming them (`erased`). Media upload grants refuse an erased account too; since a commit stores no account id, they need no fence. A purged id is never reactivated.

Other tenants and subjects and externally stored media are untouched.
Every guarded writer takes the subject fence before other source locks.
Guarded mutations and anonymization use explicit READ COMMITTED transactions,
so a writer waiting on the subject lock sees the committed fence even under a
REPEATABLE READ default.

### Provider data

Moderators that retain personal data must configure
`content.Options.ProviderDataEraser`. Its `EraseSubjects(ctx, tenant, actorIDs)`
runs after the SQL commit and must durably fence those subjects and remove
retained data, including against calls already in flight; a queued delete is
not completion. Multiple retaining providers need a composite eraser; provider
implementations stay outside ContentKit. Ports that retain nothing implement
`StatelessPolicy()`. Construction rejects a retaining port without an eraser; nil is never an
outage fallback.

The library tests qualify the port contract and source fences against real
PostgreSQL with in-memory retaining providers (paused completions, outages), not
a provider's production persistence. Each retaining adapter must prove durable
deletion/fencing across its own restarts and backups before the host marks
erasure complete. Soft-deleting a poll is not a provider erasure.

### Recovery

Fences and approved payload snapshots are durable user state. A restore must
restore/reapply fences and run `ReplayErasureFences` (`tools
replay-content-erasures`), which repeats `AnonymizeAccount` for every recorded
deletion, before traffic resumes; provider erasure keeps the same
permanent-fence semantics across its own restores. Restored reactions and
favorites of fenced subjects never export.

## Search documents

ContentKit builds its documents: one per content item and language from the
catalog (title, aliases, its entities' names as keywords) and one per entity
and language. Writes mark them dirty in
their own transaction; discovery's search applies the catalog's visibility
rule (`catalog.Viewer`) inside every retrieval route, before any limit.

## Discovery (`/v1`, route group `discovery`)

Hosts list, search and recommend only through these routes
([docs/api/routes.md](docs/api/routes.md)); ContentKit applies the catalog's
visibility rule (access, site scope, content filters, listing and language)
over `content_facets`, and answers one card per content item with the version
that fits the reader (`display_language` first, then position).

- `GET /contents`: `kind`, `groups` (all of), `owner_group`,
  `creators` (credited user ids), `access` (`public`: what anyone opens now;
  `tier`, `group`, `ppv`, `group_ppv`: what stays locked at that level),
  `tiers` (locked behind one of them: a subscribe page's premium), `traits`,
  `attribute=name:value` (declared filterable attributes), `released_on`
  (`YYYY-MM-DD` or `YYYY-MM`, in `tz`), `view_status`
  (`unseen|in_progress|completed`, signed in), `language` (only content
  serving it), `display_language`, `mode` (`lock` marks locked cards,
  `hide` lists only what the reader opens), `sort` (`newest`, `oldest`,
  `title`, `popular` (with `kind` and `window`; see [Popularity](docs/popularity.md)), `top_rated`, `most_favorited`,
  `position` in the first of `groups`, which must be of an ordered entity
  kind, `random`), `cursor`, `limit`. A reader's content filters never hide
  an entity's content from a list requiring that entity: a hidden tag's page
  shows what its count counts, while other lists leave it out. A card's
  `access` has the reader's decision (`allowed`, `sell`) and the version's
  effective rule for everyone (`level`, `tiers`; `public` once free), and
  its `version.has_audio` says the version's media has audio.
- `GET /search` (`q`, the same filters; `relevance` personalized for a
  signed-in reader, or any list sort of every match), `GET
  /typeahead` (direct title/entity-name/alias prefixes only; no contextual
  keywords or typo expansion). `SearchBox` puts matching recent queries first,
  followed by entities and content titles; full search remains broader.
- A query is at most 1 KiB, 256 characters and 16 words, and each word at most 128 characters once normalized (compatibility characters can spell several letters); anything longer answers `400 invalid_request` on `/search`, `/typeahead` and `/manage/search-suggestions` before any retrieval. Search tolerates a typo only in words of 3 to 16 characters, within a bounded set of spellings per query. Typeahead suggests an entity only when the domain lists one of its works, and entity cards' counts and automatic covers come only from works inside the domain and the visitor's location rules.
- A `summary` counts at most 10,000 contents; a larger selection answers lower-bound counts with `truncated: true`.
- Cursors are opaque: one whose value, content id or seed is malformed, or from another sort, answers `400 invalid_request`, as do `tz=Local` and `time_zone=Local`. A `newest`/`oldest` cursor issued before v0.139 is refused once; restart from the first page.
- `GET /contents/{id}/similar`, `GET /recommendations`: candidates admitted
  through the reader's visibility; see [discovery candidates](#discovery-candidates).
  Recommendations fill from the last 30 days' popularity, then the newest
  content the reader has not seen, disliked or hidden.
- `GET /release-dates` (`by=day|month`, the list filters): counts and free
  counts per date.
- `GET /releases` (`days=10`, `time_zone=America/Denver`, the reader/content
  filters and `card_entities`): a complete calendar-day window of card
  metadata, newest first. `DailyReleases` reports `from_date`, `through_date`,
  `time_zone` and every `ReleaseDay`, including empty days. It accepts 1–31
  days, defaults to 10 and UTC, and has no item count cap or cursor. Reveal
  cards from that response in the browser; mount thumbnails only as needed.
  Future, unlisted and deleted publications are excluded.
- Popular ordering uses the shared quality-weighted popularity of the site,
  not personal affinity.
- `GET /content-filters` (public): the configured `content_filters`, their
  entrypoint defaults and the current reader's effective settings.
  `PATCH /me/content-filters` atomically merges submitted shared entity choices,
  preserving omitted values. One entity choice
  applies across the configured `content_filters.applies_to` content kinds.
  `POST /me/content-filters/merge` carries a browser's guest choices into the
  signed-in account at each sign-in: a choice fills an entity the account has
  not set, and a hide wins over the account's show. Its `account_id` must match
  the signed-in account; the SDK sends each set of guest choices once.
  Guest browsers persist choices locally and send
  `ContentKit-Reader-Preferences: {"filters":[{"entity_id":"configured-entity-id","visible":false}]}`.
  The header is ignored for authenticated accounts, grants no access, and
  accepts at most 8 KiB and 128 configured filters. Duplicate IDs and malformed values return `400 invalid_request`; unknown or
  fixed guest IDs are ignored and cannot override policy. Allow the header in the
  host's CORS policy, and prune stale browser choices against a public
  `GET /content-filters` without the header before attaching them to reads.
  Account language remains the host's existing profile preference.
- `GET|DELETE /me/history`, `GET /me/continue` (started, unfinished reads), `PUT|DELETE /contents/{id}/hidden`, `POST /activity` (opens and progress), `POST /me/anonymous-link` (sent once at sign-in); see [activity and reading state](#activity-and-reading-state). History pages by `cursor` or numbered `page` (from 1, page × limit at most 10,000, `summary` on every page) over only what the reader's listing shows, so its pages are full and match `summary.total`.
- `GET /me/favorites`: what the reader favorited, contents as cards or channels, most recent first, by `cursor` or numbered `page` as history pages.
- `GET /sitemap/contents?kind=`, `GET /sitemap/entities?kind=` (open): the
  request site's live, listed pages by id (`cursor`, up to 10000 a page),
  each with `lastmod` and its path per language it serves. Content filters
  and access don't apply.
- Staff (`root:content:view-restricted`): `GET /stats/active` (active people
  per day by access, from `audience_daily`) and `GET /stats/top` (`metric`
  views or comments, `period`, `access`, `tiers`). `GET /me/stats`: the
  reader's finished contents per kind, comments and the reactions they got.
- `GET|DELETE /me/searches`: the reader's recent searches (signed out, its
  anonymous id's), one per query, newest first, which `GET /search` keeps. A clear deletes them (`?query=`
  only that one); erasure deletes them too, and an hourly job deletes those
  unused for 180 days and any recorded while an erasure ran.

A card carries title and path in the display language, cover renditions, the
version (languages, traits, pages, duration), the version's entities with pages
by kind, likes, dislikes, favorites and all-time viewers, the access decision
(`allowed`, `sell`, `requires`, `preview`, `releases`), the reader's
favorite and reaction (signed in) and reading state (progress against the
version's length, position, outcome, hidden), `published_at` and attributes.
Content detail (`GET /contents/{id}`, `GET /versions/{id}`) carries the same
`viewer` standing on the item and each version, to resume from. Without a
signal plane the engine runs on Postgres: `GET /v1/kinds` says
`"signals": false`, contentkit-ui reports nothing and `POST /v1/activity`
answers 501 `not_configured`; reading state stays empty. A configured
ClickHouse that is down fails the `contentkit_clickhouse` probe with the
cause; activity waits in each process's buffer meanwhile, and the engine
retries in the background (migrations, connection, schema) and pings a live
one every 30 seconds with the driver's protocol ping.

Only the staff report reads ClickHouse to serve a request; it carries a 20 s
`max_execution_time` and a 1 GiB `max_memory_usage`. Set `Config.ClickHouse.TLS` (`tls`) to connect to `Addr` over TLS, ClickHouse's secure native port, verifying the server against the system roots or `ca_file`; `MigrateClickHouse` and the engine's own migrations use the same TLS. Without it the password crosses in clear, so keep a plain connection on a private network.

## Search job

A write that changes documents queues the engine's search job in its
transaction; the job also runs at start and every 5 minutes as a backstop. A
run expands renamed entities to their items in batches, drains the dirty queue
and runs a bounded backfill; while work remains, the next run follows at once.
It holds no connection or transaction across builders; each write is a short
transaction fenced by the dirty revision, so overlapping runs only repeat work
and a stale build never overwrites a newer one.

## Media

Media is a self-describing file system in the app's own private bucket; no
database table records what media exists. The app declares everything in one registry
at startup (`media.Config`); ContentKit hard-codes no kinds, names or
layouts.

- **One bucket per app.** The bucket is the tenancy boundary: keys name no
  tenant or app, so two apps never share a bucket. `Config.Scope` names
  database partitions and refs only. A hosted deployment gives each tenant
  app its own bucket and S3 credentials.
- **Items.** App media uses `{kind}/{id}/`. For a content kind, `id` is the
  version ID; a content has no item of its own. Every media ref (`media.RefBody`,
  a copy's `media.CopyFrom`, `Client.IngestMedia`, `/v1/media/{kind}/{id}`)
  names the item by that id alone; the folder, not the manifest, names it. Account media uses
  `_accounts/{kind}/{id}/` in the avatar primary's bucket. Top-level names
  starting with `_` are reserved: no kind takes them. An item holds
  `manifest.json` (gzip JSON, never served), `private/` (hash-named blobs:
  uploads, derived files, editor views), `public/` (published renditions
  such as `cover-460-{generation}.webp`) and `temp/` (in-flight server-side
  writes).
- **Content versions.** `media/versions` answers media's hooks from the
  content model: editors (staff, creators, primary-channel editors) upload, a
  person their own avatar; reads follow the catalog's
  visibility, plus segments' release and the rule's preview;
  a version's media writes its pages, duration, size and
  audio onto `content_versions` (`Facets` refreshes listings). A `Publish`
  kind's reader (its page segments, a locked version's previews (its rule's,
  else its kind's `preview`) and its playback) is planned by
  `GET /v1/contents/{id}/reader` (id or code; `v` and `language` pick the
  version as the detail does) or `GET /v1/versions/{id}/reader` (a version by
  its id), which also sign its first page window. Page-archive
  imports, reader metadata and downloads (a host watermark, download quotas)
  complete it. A reader version with no cover of its own gets its leading
  released page as its cover (an upload marked `auto_cover`); a cover an
  editor uploads replaces it for good.
- **Manifest.** An ordered virtual file system over the item's blobs, each
  named `{area}/{sha256}`: each Upload's files in natural order unless an op
  reorders them, then each preset's outputs in their uploads' order. A
  derived file records `from`, `preset` and `fp` (its inputs' fingerprint);
  it is stale exactly when the fingerprint no longer matches.
- **URLs.** `https://media.<site>/v1/{kind}/{id}/{public|private}/{sha256}`.
  Names are hashes, so no URL is built from a preset's `to` template: reads
  and listings carry them (see "Public image URLs"), and a preset's default
  image is in `GET /v1/media/presets`.

### Registry

```go
var Gallery = media.Kind{Name: "gallery", KeepOriginals: true,
	Uploads: []media.Upload{
		{Path: "originals/{name}", Types: images, MaxBytes: 10 << 20, Required: true},
		{Path: "cover", Types: images, MaxBytes: 10 << 20},
	},
	Private: []media.Private{
		{Name: "thumb", From: "originals/{name}", To: "thumb/{name}.webp", Image: &media.Image{Width: 460, Height: 650, Fit: media.FitCover}},
		{Name: "high", From: "originals/{name}", To: "high/{name}.webp", Image: &media.Image{Quality: 90}},
	},
	Public: []media.Public{
		{Name: "cover", From: "cover", To: "cover-{w}.webp", Widths: []int{230, 460, 920},
			Image: media.Image{Aspect: media.Ratio("46:65")}, Default: "cover.png"},
	},
	Defaults: defaultsFS, // holds cover.png
}

var Video = media.Kind{Name: "video", KeepOriginals: true,
	Uploads: []media.Upload{
		{Path: "source", Types: videoTypes, MaxBytes: maxVideo, Required: true},
		{Path: "subs/{name}", Types: media.SubtitleTypes, MaxBytes: 32 << 20},
		{Path: "poster", Types: images, MaxBytes: 10 << 20, Frames: "source"},
	},
	Private: []media.Private{
		{Name: "hls", From: "source", To: "hls/", HLS: &media.HLS{Ladder: []int{2160, 1080, 480}}},
		{Name: "vtt", From: "subs/{name}", To: "vtt/{name}.vtt", Subtitles: &media.Subtitles{}},
	},
	Public: []media.Public{{Name: "poster", From: "poster", To: "poster-{w}.webp", Widths: []int{640, 1280, 1920}, Default: "poster.png"}},
}

cfg.Media = &contentkit.MediaConfig{Config: media.Config{BaseURL: "https://media.doujins.ai",
	Kinds:   []media.Kind{Gallery, avatar.User()},
	Avatars: media.Avatars{Kind: "user", Preset: "avatar"}}} // people's avatars (Authors)
worker, _ := cfg.MediaRegistry() // the stock worker's MEDIA_KINDS_FILE
```

- **Site images.** A kind no content or entity kind owns (nor `Avatars`, nor
  `poll`) holds images of records the host keeps, keyed by the host's id:
  Doujins' translation requests' covers. In the engine anyone reads its
  public files (`GET /v1/media/{kind}/{id}`) and holders of
  `root:content:write` or `root:import:write` upload them.
- **Account avatars** are the engine's `Config.Accounts.Avatars` (Avatars below).
  `avatar.User()` (`github.com/open-rails/contentkit/media/avatar`) is the
  standard kind: JPEG, PNG and WebP up to 10 MiB, square WebP at 64, 128,
  256 and 512 pixels, a default silhouette (publish it with the other
  defaults: `media-worker publish-defaults`). An avatar's URL names its
  hash, so listings read it from the item cache (one query per response)
  and show the default until one is uploaded. A host building
  its own media without the engine authorizes the kind in `CanUpload`: a
  person their own, staff anyone's (exempt).

- **Uploads** are paths: a literal (`cover`) or a pattern (`originals/{name}`); a file's path adds its extension (`cover.png`), and a put to the same stem replaces it. `Max` caps an Upload's files, frames included, `MaxPixels` lowers the image processor's decoded-pixel bound for its images (avatars: 25 MP), `Frames` lets the `frame` op grab the upload from a video upload (it must accept `image/png`; no other upload takes frames), `Named` lets the server name it (`i-{uuid}`, inline images; it needs a `Max`). `Required` holds a version back until it has an attached upload there: its media state reads `missing` and its publication waits, and a live release without one is withdrawn when it is re-planned. For a kind without `Publish` a failed upload does the same; its state reads `failed`.
- **Private presets** have one producer: `Image` (with `Shapes`, below),
  `HLS` (byte-range fMP4 ladder, audio and subtitle tracks, seek sprite; each
  track's segment table is its own blob) or `Subtitles` (clean WebVTT; a
  video lists them after its own tracks). A video upload whose meta says
  `default_subs` (`media.MetaDefaultSubs`) plays its first subtitle track by
  default (`DEFAULT=YES`), and the shipped player shows it until the viewer
  chooses. A video's original is kept as
  uploaded and is what its download serves. Nothing is upscaled. An HDR
  upload (PQ or HLG transfer) keeps its range in 10-bit AV1 with its
  primaries and HDR10 static metadata; its H.264 rungs, sprite and frames
  are tone-mapped to BT.709 SDR, and each master playlist variant states its
  `VIDEO-RANGE`. An SDR upload is encoded as before. Dolby Vision and HDR10+
  dynamic metadata are dropped: their HDR10 or HLG base is what is kept.
  Image presets default to WebP. A private preset with `Image.Format: media.ImageFormatSource` must end its `To` with `{ext}` (the upload's original extension), such as `download-pages/{name}{ext}`. With an inside fit and no edit, a source within its width/height box passes through with its pixels byte-for-byte and its metadata (EXIF, XMP, IPTC, comments, trailing data) dropped, orientation and colour profile kept; `Image.KeepMetadata` keeps all of it and is required for AVIF, HEIF and TIFF uploads. `Width: 6000, Height: 6000` bounds either edge proportionally; zero leaves an edge unbounded. Oversized or edited JPEG, PNG, WebP and GIF files retain their codec, including animation; other accepted codecs support unchanged passthrough only. Keep archival uploads with `KeepOriginals: true`. A reader kind's `Publish.Download` names such a `HostOnly` preset: the pages ZIP then carries a page's bounded rendition in place of an oversized original. `Shapes` give an image preset another `Image` for uploads of another aspect (width:height), wider than `WiderThan` and no wider than `NoWiderThan` (unset is open). They are data, so the stock worker runs them; they never overlap and keep the preset's format and animation; an upload in none renders `Image`. Tall pages keep more height, wide pages more width:

  ```json
  {"name": "low", "from": "originals/{name}", "to": "low-res/{name}.webp",
   "image": {"width": 1206, "height": 2096, "quality": 90},
   "shapes": [
     {"no_wider_than": "1:2", "image": {"width": 1206, "height": 5065, "quality": 90}},
     {"wider_than": "1:1", "image": {"width": 2412, "height": 2096, "quality": 90}}]}
  ```
- **Public presets** render an upload through its edit at fixed names,
  `{w}` for each width (a width past the edited image renders at its width,
  so every name exists). The object carries its `from` and `fp` as metadata.
  The first public preset of an upload bounds its edit: the crop is fitted to
  `Image.Aspect`, and an edit narrower than `MinWidth` fails.
- **Previews.** There is no partial access to `private/`. A `Publish`
  kind shows part of a locked version through its access rule's (or kind's
  `locked`) `preview`: release copies the leading released pages' renditions
  to `public/`, and the reader plan lists their URLs.
- **Originals.** `KeepOriginals` keeps uploads once their private outputs
  exist (otherwise the blob is dropped and the file marked `gone`; public
  presets' sources are always kept). Except a version's declared audio
  (`Publish.Playback`), the read API never returns an upload's path or URL
  to viewers.
- **Host-only presets.** `Private.HostOnly` keeps an Image output out of generic reads and playlists.
- **`private/` is all or nothing.** One token per item opens every private file of it; a version's `private/` holds only released files. `HostOnly` outputs, of every kind, stay in `internal/`, which no token reaches.
- **Defaults.** A kind's `Defaults` (an `fs.FS`, e.g. `go:embed`) holds the
  images its public presets name in `Public.Default`; the registry checks
  they exist. A shared kind ships its own, so importing apps merge nothing.
- **Shared kinds.** Account avatars use `_accounts/{kind}/{id}/` in the
  primary's bucket. One app (the primary) writes them; other sites reach it
  through its API (Avatars below) and serve its files from their media hosts
  (their `MEDIA_GATEWAY_ROUTES` entry's `accounts` names the primary's bucket).
- The stock worker reads the registry as JSON (`MEDIA_KINDS_FILE`; hooks
  are not included): an engine's is `Config.MediaKinds()`, printed
  by `contentkit media-config`.

### Avatars

```go
// The primary (Doujins): its media holds every avatar.
cfg.Accounts.Avatars = &contentkit.AvatarsConfig{} // avatar.User(), preset "avatar"

// Another site sharing its people (Hentai0): keeps none.
cfg.Accounts.Avatars = &contentkit.AvatarsConfig{
	Primary: "https://doujins.dev/api/v1/contentkit", // the primary's routes
	Key:     os.Getenv("CONTENTKIT_AVATARS_KEY"),     // the primary's API key: root:avatars:write
}
```

- Every author is listed with the avatar's current image, read from the
  tenant's account item cache (`content_media_items` in the account schema,
  which every site of the tenant reads), else the kind's default, read from
  the same cache; the content model's `avatars` (`GET /v1/kinds`) is the
  preset rule with its `default_image`. The primary publishes the default
  (`media-worker publish-defaults` with `DATABASE_URL` and
  `MEDIA_ACCOUNT_SCHEMA`) into `_accounts/user/_default/` in its bucket
  and that cache; other sites publish no account defaults. URLs are at the
  site's own media host, `{media}/v1/_accounts/user/{id}/public/{sha256}`. The
  gateway's resource policy is same-site, so each site's host serves them:
  every media host's `MEDIA_GATEWAY_ROUTES` entry names the primary's bucket
  in `accounts`.
- On the other site, a person's avatar presigns, commits and editor reads
  (`/v1/media/upload/{presign,commit}`, `/v1/media/{kind}/{id}`) go through
  its own routes, which forward them to the primary's with `Key`: only
  their own avatar, within `Media.CommitLimit`. Their token never leaves
  their site and its AuthKit; the browser's one cross-site request is the
  presigned PUT to the primary's bucket (the bucket's CORS lists every
  site). Read URLs come back on the site's media host. The site keeps no
  avatar row, object or worker job; a primary that is down answers 503.
- The primary authorizes a person's own avatar, and anyone's to holders of
  `root:avatars:write` (`access.AvatarsWrite`): staff, and the other sites'
  keys (AuthKit API keys in the root group, a role with that permission
  alone), which it answers with token URLs rather than cookies.
- contentkit-ui's `AvatarUpload` defaults to the viewer's avatar from the
  content model, `useAvatar(id)` shows the viewer's own (anyone else's
  comes with what they wrote) or the default, and both work unchanged on
  either site.
- `AnonymizeAccount` erases avatars on the primary only; people are shared,
  so the primary's deletion (the account deletion every site shares) removes
  them.

### Uploads and commit ops

The upload route group serves the upload API at `/v1/media/upload`:

| Route | Does |
| --- | --- |
| `POST /presign {ref, path, type, size, sha256}` | Checks the path's Upload and `CanUpload`; answers `exists`, one `put`, or a `multipart` ticket, and the `path` to commit (cleaned, with an extension, server-named for `Named`). |
| `POST /parts`, `/parts/list`, `/complete`, `/abort` | Multipart parts bound to their SHA-256; resume; assemble. |
| `POST /commit {ref, ops}` | Applies ops in one conditional write, then enqueues placement and processing. Each uploader's commits are rate limited (`UploadOptions.Commits`, default 1/s, burst 30; 429 `rate_limited`), except for exempt grants. |

Uploads land at a staged name, `temp/u-{uuid}`, which presign answers as
`blob` (or the folder's identical blob, with `exists`); the put op commits
that name. The media worker then hashes each staged upload and places it at
`private/sha256-{hex}` of its bytes before processing (an upload gone or
changed by then fails with `not_uploaded`), so no client ever writes under a
blob name. The upload routes admit a signed-in person or application;
`CanUpload` decides. Importers upload with `Client.IngestMedia` (presign,
PUT or parts, commit; [docs/import.md](docs/import.md)); a file whose `From`
names a key of the item's bucket outside ContentKit's namespaces is copied
server-side instead, so no byte passes through the importer.

| Op | Does |
| --- | --- |
| `put {path, blob, index?, meta?, edit?, unattached?, create_id?, dir?}` | Adds an upload at its natural position (or `index` among its Upload's in its directory), or replaces the one with the same stem. A nonzero UUID `create_id` instead requires an unused stem; repeating that ID is a no-op retry, even after placement or attachment. With `dir` (Directories, below) a page is named by its directory and name instead of its path. |
| `edit {path, edit}` | Crops and rotates an image upload; nil clears. |
| `move {path, index, dir?}` | Reorders an upload among its Upload's in its directory, or with `dir` moves a page into that directory at `index`; its outputs follow. |
| `rename {path, to}` | Renames an upload within its Upload, and its outputs. |
| `remove {path, takedown?}` | Removes an upload and its outputs (cancelling its processing). With `takedown` it also removes the frames grabbed from the upload and the zips that bundled it, then deletes at once the blobs the commit dropped, the removed uploads' editor views and staged objects, and the item's unused public files. With an exempt grant (`UploadGrant.Exempt`, staff) it instead deletes every private blob the item no longer references, earlier versions and all editor views included, which costs re-rendering them; sent again on the path already gone, it runs that sweep again. If a takedown's deletes fail it says so: staff complete it with the exempt takedown, otherwise the leftovers go at the grace sweep. For anyone else a takedown of a path already gone is `not_found`. |
| `attach {path, index?, meta?, dir?}` | Makes an unattached upload part of the item, with `dir` in that directory. |
| `copy {from: {id, path}, to?, edit?, dir?}` | Copies an upload within the kind, including the current item (`id` is the item's own: a version's id for a content kind). Copies within an Upload preserve current private outputs; another Upload or a supplied edit renders its own presets from the original. Blobs copied from another item are reserved like uploads (rate limits, pending quota) before they move. |
| `frame {path, t \| auto, edit?, from?}` | Fills an upload declaring `Frames` from a frame of that video, the one a player shows `t` seconds in; a new video grabs again. With `from: {kind?, id, path}` the frame is of another item's video upload, named by its own id, (`kind` defaults to this item's, in its namespace), which the editor must also be able to write; the worker grabs it once, a still that later changes to that video leave alone. Any other upload takes no frame (400). A frame counts toward the upload's `Max` and is charged to the commit's quota owner: the minimum at commit, the still's size once grabbed (past the quota the frame fails `quota_exceeded`). |
| `meta {meta}` | Sets the template values (`{title}` in download names). |
| `regenerate {preset?, force?}` | Asks the worker to redo stale outputs and retry uploads that failed for their current blob and edit, which any writer of the item may do; `force` redoes every output and needs an exempt grant. |
| `directory {directory: {id, name, parent?}, index?}` | Creates a version's directory, or renames it, moves it under another `parent` or, with `index`, to another place among its siblings. |
| `remove_directory {directory: {id}}` | Removes an empty directory; one holding uploads or directories is `conflict`. |

`CanUpload` is asked for `UploadTarget{Ref, Path}` per op (the upload's stem;
"" for item-wide ops, directory ops among them), and for a copy's or frame's source too. A new item starts hidden
unless anonymous viewers may see it (the engine's access rules). `ProcessOnUpload`
tells the SDK to commit uploads unattached as they land; readers leave them
out until `attach`.

### Directories

A version's pages can be organized into directories: named folders the reader browses as a small file system, nested at most 8 deep, at most 1,000 per version. They are organization only. A directory has no access, publication, comments, reactions or entities of its own; its version's govern every page in it. Directories live in the version's manifest (`directories`, and each page's `dir`), so they change with the pages in one commit.

- A directory's `id` is a UUID the writer chooses (an importer derives one, `contentref.LegacyID`); its `name` is cleaned like a file name and unique among its siblings, ignoring case.
- Pages and the kind's page ZIPs (`Publish.Import`) go in directories. Any other upload with a `dir` is `invalid`, as is an unknown directory.
- An uploaded ZIP's folders become directories under the ZIP's own directory, each reused when one of that name (ignoring case) is already there, in the order the ZIP lists them; its pages go in their folders, named within them. A ZIP whose images all sit in one folder named as the uploaded file (`My Title.zip` holding `My Title/`) is that folder's contents; any other folder is kept, and so is one of a ZIP whose name is unknown. A folder leaving the archive (`..`), nesting past the depth limit or passing the directory count fails the ZIP. A downloaded ZIP uploads back to the same tree.
- A page's name is unique within its directory, as in a file system. A `put` with `dir` finds the page of that name there, so re-sending it replaces that page, never another directory's page of the same name; a name another directory uses gets a distinct path. A page moved where its name is taken gets the next free name (`01 (2)`).
- The manifest keeps a version's pages in reading order, the tree's: a directory's own pages, then its subdirectories in order. That order is the reading order everywhere: chapters' ranges, previews, positions, progress and downloads.
- Editor reads and commit replies carry `directories` and each upload's `dir`. The reader plan's `directories` are those holding a page of the plan, each with its own pages' `[start, end)` of the plan's positions (the ones `segments` use); a locked viewer gets them when the kind shows `length`. A reader's progress is one position in the reading order, so the ranges map it to a directory and page.
- The ZIP download stores each page under its directory's path (`Bonus/Sketches/01.png`), named by its name there.
- A manifest with directories is format 5. A media worker of an earlier release refuses it, instead of rewriting it without them, until it is updated; a manifest without directories stays format 4.

### Reads and playback

The media route group serves the read API at `/v1/media`
(`Config.Media.ReadLimit`):

- `GET /{kind}/{id}?prefix=low-res/&offset=&limit=&download&editor` answers
  `{access, expires, meta, public, locked, total, hls, files: [{path, type, size, w, h, url}]}`
  in manifest order. `access` is `full`, `partial` (a read-only staff
  `editor` inspection: exact, short-lived URLs to ready files, no cookie) or
  `none`. With full access every listed
  file has a URL: plain under the item cookie
  (`Path=/v1/{kind}/{id}/private/`) in cookie mode, with `?t={item
  token}` in URL mode. Without it there is no token, cookie or meta, and the
  only files listed are public ones: a locked version's free preview pages,
  delivered publicly at release. Nothing else tells what a locked item holds,
  only `locked: true` that it holds something. `public` is the item's public
  files (covers), for every viewer who can see it. `expires`
  is when the token stops working; a read before then answers the same token,
  so clients keep what they have and read again shortly before (the SDK's
  gallery and player do). With `download`, each URL carries the file's
  download name as an unsigned `dl`, which the gateway sends as
  `Content-Disposition: attachment` when the name is plain and has the
  file's type. With `editor` (editors only), the
  uploads come with `edit`, `frame`, `meta`, `pending`, `failed`, encode
  `progress` and an `editor_url`: the editor view, rendered on demand by the
  worker (`ReaderOptions.Queue`) from its source and `Config.Editor`. An editor read also
  carries the kind's `uploads`: each upload path's types, `max_bytes`,
  `max` files, crop `aspect` and `min_width`, and for video its limits in
  effect and the `min_aspect`/`max_aspect` its HLS presets accept, so
  clients refuse a file before uploading it. Viewers never get these
  fields, even for served originals.
- `GET /presets` lists every kind's public preset rules (`base`,
  `namespace`, `kind`, `name`, `from`, `to`, `widths`, `aspect`, `min_width`,
  `default_image`): crop bounds, widths and the preset's default without a
  read. Files are named by their hash: an item's current images come from a
  read's `public` (or, server-side, the cache below).
- `GET /{kind}/{id}/hls/{dir}master.m3u8` (a ladder in `hls`), `{path}.m3u8`
  (a track) and `{dir}sprite.vtt` are built per request from the manifest's
  tracks and their index blobs (cached per item and hash, 16 MiB per process).

### Public image URLs

Every item's current public images are cached in Postgres (`content_media_items`) after each manifest write, so server-side rendering resolves a whole page with one indexed query and no bucket read: listings, authors, covers and post bodies carry their URLs. Store names, not URLs; post bodies store references (Interactions). `image.URL(width)` picks a rendition, `image.SrcSet()` gives `srcset`. Browsers use a read's `public` or `usePublicImage`.

### Public storage classes

- Declared public presets are public before release and after unpublishing.
  Publication and billing change only database access policy, private token
  issuance and which files a release moves into `private/`.
- Render the defaults from the deploy step with the worker image:
  `media-worker publish-defaults` (`MEDIA_KINDS_FILE`, `MEDIA_S3_*`)
  writes each kind's `Public.Default` images into its `_default` item, from
  `MEDIA_DEFAULTS_DIR` over ContentKit's own (the avatar silhouette). App
  kinds need no database. The avatar primary's account kind also needs
  `DATABASE_URL` and `MEDIA_ACCOUNT_SCHEMA`: its defaults are recorded in
  the tenant account cache, where every site reads them. Repeating it writes
  nothing (and records what a restored database lost).

### Processing and readiness

- A commit marks an upload `pending` with the presets it feeds; the worker
  clears each as it records the outputs. The worker also finds stale outputs
  itself (a changed spec or recipe after a deploy) and visits every item of
  the kind; the `regenerate` op does one item. A `meta` change rewrites download names only.
- An item is ready when no attached upload is pending (including declared
  public presets); failed once nothing is pending and an upload failed for
  its current blob and edit. The item cache appends a retained processing
  fact when an item's status changes, in the transaction that records the
  manifest write; hosts follow it through the event log.
- Manifests stop at `media.MaxManifestBytes` (16 MiB of JSON); a write past
  it fails. Failure messages are capped at 300 bytes.
- Each process keeps a fixed 128 MiB cache of decoded manifests, each about
  three times its JSON: the largest costs 48 MiB, and a read that misses
  decodes it again (about 0.5 s and 120 MiB at 16 MiB, anonymous reads
  included).
- Refused images record `failed` (`message`, `code`, `details`):
  `image_unreadable`, `image_too_large`, `image_too_small`,
  `animation_not_allowed`, `animation_too_long`, `animation_unsupported`,
  `checksum_mismatch`. GIF and WebP animations keep every frame, delay and
  the loop count; `Image.Animation: media.AnimationReject` refuses them.
  AVIF and HEIF stills need libheif with an AV1 decoder
  (`libheif-plugin-dav1d`); sequences are refused.
- Video and audio uploads are measured from their real packets, not the
  container's declared duration and rate. `Upload.Video`
  (`media.VideoLimits`) caps an upload's running time, frame area, output
  frame rate and planned encode work (output pixels × output frames over
  its HLS rungs and codecs); zero fields take
  `media.DefaultVideoLimits` (4 h, 60 fps, 8192×4320 px, 4e13). An upload
  past them, or a video averaging under one frame a second, fails before
  any encode with `video_too_long`, `video_too_large` or
  `video_over_budget`; one outside its HLS presets' aspect bounds with
  `video_aspect_unsupported` (`details` has `min_aspect` and `max_aspect`).
  A commit past an upload path's `Max` answers `too_many_files` with
  `details.max`. A source declaring a faster rate than its packets
  hold is encoded at its real rate.

### File retirement, deletion and erasure

- A manifest edit that stops referencing a file moves it to the manifest's `retired` list with a due time: 7 days for a replaced file, an hour for a release's leftovers, at once for withdrawn, taken-down or erased files. A file shared by retained entries stays live; reordering entries does not delete or rename it.
- Garbage collection (`contentkit_media_gc`, one job per item) deletes retired files once due, and after a write lists the item's folder once for orphans older than a day. Nothing lists the bucket otherwise.
- Configure the S3 adapter's lifecycle policy and allow `x-amz-tagging` in upload CORS. Worker credentials also need `s3:PutObjectTagging` and `s3:DeleteObjectTagging`. `Store.Configure` preserves unrelated lifecycle rules, expires what is left in `tmp/` (staged uploads, a killed encode's video chunks) and aborts multipart uploads after seven days. Use equivalent server settings where multipart lifecycle is unsupported.
- Soft deletion records the deletion in the manifest and writes the item's gateway fence; restoring removes it. Erasure (`Jobs.Erase`) writes the permanent fence and an empty manifest whose files are all retired and due, then deletes everything else in the item's folder; restoring is refused from the tombstone on.

## Upgrading to 0.174.16

Migration `0016` (Postgres) adds `content_view_counts`. Cards (`counts.views`) and content detail (`views`) show a content's all-time views once the host sends them: ContentKit counts none itself. `Engine.PutViewCounts(ctx, discovery.LegacyViews, …)` sets an earlier system's totals and `discovery.MeasuredViews` the site's own, such as User Intelligence's after each rollup; a content shows their sum. They are display only and never rank a list. Without a push the fields stay absent. A kind with a `locked` view shows views to locked readers only when its `show` names `views`.

## Upgrading to 0.161

No migration. Behavior hosts may notice:

- A search whose result count runs past its two seconds answers 200 with its results and no `summary` (it used to answer 503). Search timeouts are logged at warn.
- An entity or channel cover set to a content shows an image only while that content is live and public (or of a kind whose covers are always shown).
- Concurrent appends to an ordered entity get distinct positions.
- Entity names that are empty after normalization (only zero-width or combining characters) are refused with 400, including in `POST /v1/import` entity rows.
- `GET` and `DELETE /v1/entities/{id}/members` answer 404 for a channel id; `DELETE` reports the memberships it actually removed.
- A merge moves the source's descriptions, keeps its canonical name where the survivor has none in that language, counts every moved membership in `memberships_moved`, and answers 409 with a specific message when two children would share a slug. Children of a deleted series can be edited and deleted.
- ZIP range requests read only the pages they need when the range ends before the last page.

## Upgrading to 0.160

Continue reading (`/me/continue`) now filters before it pages, so every page except the last is full and an empty page never carries a cursor. Hosts that worked around empty pages can drop the workaround. No migration and no host action.

## Upgrading to 0.158

Reading position: a progress report without a point (`current` is 0) no longer resets the saved position, and folding several days of one reader's activity keeps the newest day's position. The UI's Popular grid shows its ranking periods as underline tabs, and daily releases show collapsed dates at once and load their galleries when expanded. No migration and no host action; only the root module is tagged.

## Upgrading to 0.157

Migrations `0003` and `0004` (Postgres). `0003` adds two entity lookup indexes. `0004` adds title sort keys to `content_facets` (filled for every row), the `content_entity_contents` and `content_entity_counts` rollups (filled from the current catalog) and triggers that keep them current; on a large catalog it takes a while and locks `content_facets` while it runs, so run it before the rollout. Entity lists, counts and covers read the rollups unless any released content is scheduled for later (`live_from` in the future) or the reader's scope is bounded by a domain policy or location rule; then they use the previous query. Bulk writes to facets, versions and interaction counts are slower while the triggers maintain the rollups. Title sorting uses the new sort keys, and list summaries are counted in SQL within a shared two-second budget. Popularity: a closed date range computes under the same two-per-process limit as open ranges; a range of days that is not exactly one calendar month or year is cached for 24 hours (months and years are kept). With Redis unreadable, Similar answers an empty list, artist lists omit read-through, and date ranges compute uncached, instead of answering 500. Only the root module is tagged.

## Upgrading to 0.156

Search: a search, typeahead, editor suggestion or search summary that passes its own two-second budget answers 503 `unavailable` (it was 500 and logged as an internal error); the search summary's count has the same two-second limit. A relevance cursor at or past the 10,000-result window answers 400; the last page within it returns what remains and no next cursor. The UI's `errors.unavailable` text is now generic ("Temporarily unavailable. Please try again shortly."). Sitemaps: tag, artist and other entity sitemap pages list each entity's languages in one pass (a 10,000-artist page fell from about two minutes to under a second at 100k items); entries are unchanged. Lock-mode release dates are counted in SQL even when holdings are incomplete (billing down, or more than 1,000 holdings), with the same results. List summaries no longer return covers for filtered-out entities. The media-worker image takes ffmpeg 7.1.6 (CVE-2026-135736). No migration; only the root module is tagged.

## Upgrading to 0.155

Migrations: a release keeps running on a schema a newer release migrated further, for the catalog, account and media worker ledgers. An old pod in a rolling update, a job on an older image and a rollback start and serve; `MigratePostgres` and `New` apply nothing, leave the ledger as it is and log the newer migrations (a `_contract` migration as a warning). A ledger with an edited migration, one built before 0.147.0's baselines, or one that records a newer release's migrations without all of this release's is refused, naming which, and the refusal is not `ErrMigrationsRequired`. Schema changes are expand/contract ([docs/migration.md](docs/migration.md#rolling-updates-and-rollbacks)). No migration; only the root module is tagged.

## Upgrading to 0.154

Readers and downloads: a version's reader plan, download grant and transfer, and its publication, no longer copy the item's manifest once per page (a 2,000-page gallery's plan fell from about 10 s to 0.3 s). The download quota counts per app (its Redis keys name the app), so counts start over once on upgrade. HEAD on a download transfer answers headers only, without reading pages or the original. A download link made stale by an edit answers 404 (it was 403). A retried page-notice restore that already succeeded answers 200.

Requests: NUL or invalid UTF-8 in a query or JSON body answers 400, and in a path 404, on every route (several answered 500).

Comments: banned words match ignoring format characters (such as soft hyphens and zero-width joiners) and runs of whitespace; a mask word containing whitespace is refused; an app holds at most 10,000 banned words; a stored word that folds to nothing is ignored, and a word can be removed by its stored value. Erasing an account republishes the reply notices its replies caused, without its id. A malformed held-queue cursor answers 400. An owner comment ban needs a canonical account id. Global bans, banned words and IP bans apply to the app that set them; an IPv6 address bans that address only.

Reactions and polls: folding a signed-in browser's earlier reactions into a hidden account keeps them uncounted, and hiding or unhiding adjusts counts only for rows that change. A reaction or favorite on any of an item's versions earns the item's feedback prompt. A member can clear their reaction on content no longer visible; the response then omits counts. A poll choice `position` outside 0 to 2,147,483,647 answers 400 (it was 500). No migration; only the root module is tagged.

## Upgrading to 0.153

Public catalog reads return each membership's role: `Content.entities` and `Version.entities` hold one entry per membership, with `role` when it has one, so an entity in two roles is two entries (they were two identical ones). The UI SDK's `entitiesForVersion` merges by entity and role, an edition's entry replacing the shared one with the same role.

Media: the read rate limit counts per app (its Redis keys name the app). An upload commit whose item kept changing answers 503 `unavailable` with `Retry-After` (it was 409 `conflict`): retry the same `operation_id`. A video whose source read fails (an HTTP error, a dropped connection, a 30 s stall) retries; a file that is not a readable video fails at once with `invalid`; an image over the processor's pixel or frame limit has its own message. HLS renditions drop the source's metadata and chapters. FFmpeg runs in its own process group and dies with the worker. `work/` is no longer a reserved top-level name and `s3.Store.Configure` no longer sets the `contentkit-video-work` rule. Presign and copy no longer list `conflict`, `rate_limited` or `too_many_files`, which they never sent. [Restore](docs/restore.md) documents restoring a bucket copy. No migration; only the root module is tagged.

## Upgrading to 0.152

An entity kind with `free_text_roles: true` takes any membership role as written instead of declared `roles`: one line of at most 100 characters without control characters, trimmed. A kind declaring both is refused at startup, and kinds with declared `roles` are unchanged. The UI SDK's membership editors type such a role and show it as written. No migration; only the root module is tagged.

## Upgrading to 0.151

Every module requires OpenRails v0.289.0, AuthKit v1.66.0 and Helpers v1.28.0; `adapters/openrails` v0.17.0 and `adapters/authkit` v0.20.0 are tagged with this release. A host takes OpenRails 0.289's own changes with it: `github.com/open-rails/openrails/adapters/authkit` is gone (drop its require), merchants that share one issuer name their tenants in `MerchantDeclaration.Tenants`, and `Deps.Email` needs `Deps.Contacts` (AuthKit's `Client.Contacts()`). User Intelligence v0.5.0 folds marketing consent into its notification baseline: rebuild that schema.

Member downloads stay open while billing reads fail: the download quota uses the fail-closed filter (claimed tiers, else the user bucket), and a version route whose billing read fails answers 503 `unavailable`. The standalone server bounds its OpenRails calls at 10 s. A library cursor or language with NUL or invalid UTF-8 is 400. A location rule accepts only countries the admin UI lists (plus `XK`) and US states, once each: anything else is 400, and stored rules are untouched ([Location rules](#location-rules)). Migration `0002` replaces the event-log flush function, which appends a transaction's events in one pass; it changes no data.

## Upgrading to 0.149

Every module requires OpenRails v0.288.0 and Helpers v1.26.0; `adapters/openrails` v0.16.0 and `adapters/authkit` v0.19.0 are tagged with this release. Catalog, entity and channel writes now refuse oversized input with 400 before any database work: 100 versions per created content item, 50 creators per item, 1,000 segments per version, a 512-character `sort_key`, a 10,000-character string attribute, 100 names per entity, 100 entities per create, 50 names created per content set, 1,000 memberships per request and 100 metadata entities per channel. NUL or invalid UTF-8 in text is 400, and a malformed id in a route path is 404. An importer that sends more splits its writes.

## Upgrading to 0.148

Every ContentKit module is on Go 1.27.4 and requires AuthKit 1.65, OpenRails 0.288, User Intelligence 0.5 and Helpers v1.25.0. A host takes AuthKit 1.65's own changes with it: `keys.json` holds `signing_keys` and `verify_keys` (the old shape is refused; `cmd/keygen` writes the new one), and `Deps.Email` and `Deps.SMS` are `helpers/message.Sender`s. `Deps.Notifications` is a `helpers/notify.Publisher`: User Intelligence's inbox publisher returns one from `rc/0.5.0` `d5ea63e` on, and its own producer types are gone.

`adapters/openrails` targets OpenRails 0.288's grouped client. `ckopenrails.Billing` takes the merchant's access operations, `ckopenrails.Billing(merchant.Access())`, for an embedded `Engine.Merchant(id)` and a remote `Remote.Merchant(id)` alike. Its port is `ckopenrails.Access`, `Check` alone: account statistics read tenure through it (`CheckEntitlementsParams.Tenure`), so a custom port no longer implements `GetAccessTenure`.

## Upgrading to 0.147

Deploy ContentKit 0.147, User Intelligence `v0.4.1-0.20261202195647-81e11f4e16c6` (rc/0.5.0) and OpenRails 0.288 together. Every notice now carries a required producer sequence (`notify.Publication.Sequence`), which OpenRails sends from 0.288, and `notify/river` is gone: ContentKit's comment notices go to an inbox in ContentKit's database (`inbox.Inbox.Publisher` as `Deps.Notifications`).

0.147 starts a new baseline: rebuild ContentKit's databases and re-import the content and its media ([rebuilding](docs/migration.md#rebuilding-a-database-from-before-01470)). Nothing is migrated in place and nothing queued under the previous release is drained or carried over. A version is addressed by its own id ([details](docs/migration.md#a-version-is-addressed-by-its-own-id)): re-key OpenRails products' entitlements to `<tenant>:content:<version id>`.

The UI SDK no longer reads a host's kind, tier or trait names. Hosts pass what they relied on:

- `entityDisplayName` is removed. Pass `entityName(name, entity)` to `ContentKitProvider`, such as one that capitalizes tag names; components and `useEntityName()` use it.
- Lists no longer switch to the compact video card on `surface="home"`. Pass `compactVideo` to the lists that want it.
- The cover lock no longer hides for a `video` with tier `premium`. Pass `showLockBadge`: `false`, or a per-card predicate such as `(card) => !card.access.tiers?.includes("premium")` where a host badge marks that tier.
- The reading-layout control needs `layoutTrait`, such as `layoutTrait="manhwa_style"`, on `ContentManager`, `ContentEditor` or `VersionEditor`.
- A compact video card without a cover shows the server's `fallback_cover`, else a placeholder. The client no longer looks up a series or season cover, and a cover that fails to load shows the placeholder.
- The entity editor's sort-key messages `railSortKey`, `railSortKeyIn`, `railSortKeyHint` and `railSortKeyPlaceholder` are `orderedSortKey`, `orderedSortKeyIn` and `orderedSortKeyHint`, shown for every ordered kind; the placeholder is gone. Rename overrides of them.
- Bulk upload offers artists for the kind spec's `artist` flag, not an entity kind named `artist`.
- Editors save with a revision (`EntityUpdate.revision`, `VersionInput.revision`, `useContent().saveText(text, revision)`). A 409 `conflict` means another editor saved since; the shipped editors show it.

## Upgrading from v0.69

Post bodies store image references (`contentkit:i-{uuid}`), never URLs;
reads resolve them (Interactions). There is no compatibility for stored
public URLs: a body that names one keeps naming a file that goes stale.

- `content.Media.URLs` (`MediaURLs.InlineURL`) is replaced by
  `Images`: pass `jobs.Manifests()`. `NewRuntime` fills `Media.Reader` from
  its `Reader`.
- `POST /posts/{id}/images` answers `{"ref", "url"}`: store `ref`, show
  `url`. Cover and poll image routes answer null until the image has a
  public file.
- Posts carry `cover` (the name) and `images`; `body` is resolved.
- The host's `BodySanitizer` must keep `contentkit:` image URLs.
- Rewrite stored bodies: replace each image URL of a post's own folder
  (`…/{kind}/{post_id}/public/i-{uuid}….webp`) with `contentkit:i-{uuid}`.
- SDK: `usePost` stores references (`update`, `storedBody`) and shows them
  (`editorBody`, `imageSrc(name)`, `coverSrc`); `media.uploadInline` adds
  `ref`, and its `url` is a preview (null while none exists);
  `posts.imageURL` is `posts.inlineImage`. `defaultImage` and `usePublicImage` give no image for
  a preset without a default (`PresetRule.default_image`).

## Upgrading from v0.70

ContentKit takes the host's auth through AuthKit's contract interfaces and builds its own
gates (Auth). No compatibility: the old ports are gone.

- `RuntimeConfig.Auth: ak.Authenticator()` and `UserInfo: ak.UserInfo()`
  replace `content.Options.Identity`, `Authz` and `Users`; delete the auth
  middleware in front of the mount and the `Identity`/`Authorizer` code.
  `content.Perms` is gone: ContentKit names its permissions
  (`access.Permissions()`, full `root:<resource>:<action>` names), held in
  the Authenticator's root scope. Declare them in the auth's roles from the
  constants (Auth); there is no permission or scope setting.
- `adapters/authkit` is deleted: authors are ContentKit's (`Config.Accounts.Avatars`),
  and account uploads are a few lines of `CanUpload` (Account avatars).
- `media.HandlerOptions.Identity` and `UploadHandlerOptions.Actor` are `Auth`;
  `media.Identity`, `content.Identity`, `content.Authorizer`,
  `content.UserEnricher` and `content.Runtime.Guard` are gone.
- `access.Actor.Kind` is an `auth.SubjectKind`; it gains `Invoker`,
  `Verified`, `Can` and `Person`. Hooks check staff with
  `actor.Can(ctx, scope, perm)`.
- Behind a proxy, rewrite `Request.RemoteAddr` to the client's address:
  anonymous actors are keyed by it.
- Applications (API keys) may use staff routes by permission; personal
  interactions refuse them (403). A failed permission check is 503 (or 401
  when the credential ended), no longer 403.
- `/config`, `/media/presets` and `/codes/{code}` never authenticate; every
  other route answers 401 for a credential that fails, with the provider's
  `WWW-Authenticate`.
- `PublicUser` gains `name`. A deleted account's comments have no `author`.
- Authentication and user-directory types now come from AuthKit v1.24.0:
  change imports from `github.com/open-rails/helpers/auth` and
  `github.com/open-rails/helpers/userinfo` to `github.com/open-rails/authkit/auth`
  and `github.com/open-rails/authkit/userinfo`; the conformance kit is
  `github.com/open-rails/authkit/auth/authtest`. These Go types have the new
  package identity; update the host's implementations and every library
  sharing them together. Shared `helpers/deps` and `helpers/river` utilities
  remain dependencies. A custom host needs no AuthKit runtime.
- The separately versioned `adapters/openrails` module now targets OpenRails
  v0.240.0. Its client port takes `CheckEntitlementsParams` with `CustomerID`
  in the request. Custom wrappers must use that signature; embedded hosts
  pass the client returned by `Engine.MerchantBySlug`.

## Masters (`media.Kind.Master`)

Renditions derive from each upload's master, and downloads serve it. With no
`master` recipe (the default) the master is the original: the manifest names
its hash, and nothing more is stored. A recipe names host hooks in order:

```yaml
media:
  kinds:
    - name: gallery
      master: {steps: [{hook: deskew, version: "2", params: {max_degrees: 3}}]}
```

A hook implements `media.MasterHook`: `Name` (what recipes call it), `Version`,
and `Process`, which reads `MasterInput.Path` and writes `Out`, or answers
`Unchanged`; it may hand the file to an external job. A changed result must be
lossless: WebP lossless (`image/webp`), PNG past 16,383 px, or FFV1 in
Matroska. A video hook writes the whole file, audio and subtitle tracks
included. While a hook fails the upload keeps its previous master and
renditions.

The stock image registers no hooks. A host with hooks builds its own worker
binary from `media/worker`, which is the stock command with them:

```go
package main

import "github.com/open-rails/contentkit/media/worker"

func main() { worker.Main(deskew.Hook{}, upscale.New()) }
```

It takes the stock image's environment and subcommands. Build it against the
libvips the stock image ships and run it on that image:

```dockerfile
FROM golang:1.26-trixie AS build
RUN apt-get update && apt-get install -y --no-install-recommends libvips-dev
WORKDIR /src
COPY . .
RUN CGO_ENABLED=1 go build -trimpath -o /out/media-worker ./cmd/media-worker

FROM ghcr.io/open-rails/contentkit-media-worker:vX.Y.Z
COPY --from=build /out/media-worker /media-worker
```

A worker refuses to start while a recipe names a hook it lacks or at another
version, so the stock image never runs a hooked kind's jobs, and a hook's new
behaviour is a version bump. In process, `worker.New` takes the same hooks in
`Config.Hooks`. After changing a recipe or a preset's spec, run
`contentkit regenerate -kind gallery` (`Engine.RegenerateMedia`): masters
whose recipe changed are made again, then everything derived from them: image
renditions, and for a video its HLS renditions, seek sprite, grabbed frames
(posters) and their renditions.

## Media worker schema

Each host names its own media worker River schema, e.g. `doujins_media_worker`
and `hentai0_media_worker`, and passes it everywhere:
- `Config.Media.WorkerSchema`, which `MigratePostgres` migrates;
- the worker's `MEDIA_WORKER_SCHEMA`.

It is required. Hosts sharing a database must never share one: a worker
drains every job in its schema, so it would take another host's jobs (same
queue and job kinds) and fail them against its own registry and bucket. Queue
names (`media_ingest`, `media_derivatives`) are fixed within a schema.
Every accepted upload passes through `media_ingest`, so a worker must run even
for kinds without presets. Ingest preserves uploaded audio without conversion;
video processing retains its configured soundtracks. Autoscalers (KEDA) can
count available/running/retryable rows in these queues in `{schema}.river_job`.

It is never the host's own River schema either: River elects one leader per
schema, and only the leader enqueues periodic jobs and runs maintenance, from
its own client's config. A media worker leading the host's schema would stop
the host's periodic jobs. The worker runs no DDL: `MigratePostgres` creates and
migrates its schema, and the worker refuses to start until it exists.

## Production media delivery

- **Media host**: serve `cmd/media-gateway` at `media.<site domain>` (same
  site as the pages) and use cookie delivery (`Delivery{Mode: DeliverCookie,
  CookieDomain: "<site domain>"}`); URL delivery only for apps without cookies.
  Either way one item token opens the whole item's `private/`, and viewers
  without access get none.
- **Media gateway config**: `MEDIA_GATEWAY_ROUTES` lists each media host
  once: `{"host", "bucket", "accounts", "origins"}`, its app's bucket and,
  in `accounts`, the bucket holding the tenant's `_accounts/` media (the
  avatar primary's; omit it when the site shows no avatars). An item token
  is bound to its bucket, so one gateway key serves many apps without one
  app's token opening another's item. `origins` are exactly your sites' origins
  (`https://<domain>`, `https://www.<domain>`; no wildcards, no third
  parties). `Cross-Origin-Resource-Policy` is `cross-origin` on `public/`
  files and `same-site` on everything else.
- **Bucket**: one per app, private (no public ACL or policy), and never versioned: media writes refuse a bucket that ever had versioning. The gateway's key reads only `*/private/*` and `*/public/*` of each; only the hosts write.
- **CDN**: may cache `public/` in a shared cache. Every name is a hash, so public files answer `public, max-age=31536000, immutable`. ContentKit does not enqueue CDN invalidation jobs. Never cache `private/` in a shared cache: the token is not part of a cache key the CDN checks, so a cached object would be served without one. Private blobs are hash-named and answer `private, max-age=31536000, immutable` with `CDN-Cache-Control: no-store`, so a CDN that ignores `private` still stores none: tokens guard new reads, not copies a browser already holds, so expiry, key rotation and deletion don't reach those. Every media answer carries `Referrer-Policy: no-referrer`, so a page a media file links to never sees its tokened URL. The gateway sets these headers itself and ignores any `Cache-Control` stored on the object. A CDN hit skips the deletion fence, so a deleted `public/` file can stay served until that copy expires.
- **Denials are 404 by design**: a missing, malformed, expired, wrong-scope
  or unknown-key token on `private/` gets the same response as a
  missing object (status, headers, body; `Cache-Control: no-store`), decided
  before any bucket request, so a response never reveals that protected
  content exists. The reason is logged at debug (`media-gateway: denied`).
  Clients that re-grant on expiry must treat 404 on these URLs as "refresh
  and retry once"; the SDK player's `refresh` does.
- **Key rotation**: add the new key to every media gateway as `MEDIA_GATEWAY_TOKEN_KEY` with the old one as `_TOKEN_KEY_PREVIOUS`, then switch the hosts' `Delivery.SigningKey` with the old key as `Delivery.PreviousKey`, so ZIP download tickets (5 min) and multipart upload tickets (24 h) signed before the switch still verify, then drop the previous key everywhere after the longest token lifetime (TTL rounded up to the window, about 5 h by default) and, on hosts, after a day, the multipart upload tickets' lifetime. A scope change does not revoke already-issued item tokens: they remain valid until expiry while their signing key is accepted. If immediate revocation is required, coordinate a key replacement without accepting the old key and have clients refresh their media grants.
- **Scraping** is limited in three places, none of them the media gateway
  (it keeps no state):
  - `ReaderOptions.Issuance` bounds the distinct items a viewer is given the
    token of per hour (default 120 per account, 600 per anonymous IP;
    `Issuance.Redis` shares the count across replicas, else it is per
    process). It is enforced in `Reader.Grant`, so reads and playlists
    pass it (downloads have their own `media.downloads` quotas); over the limit the read API answers 429
    `rate_limited` with `Retry-After`, and `Grant` returns a `LimitError`
    (`ErrRateLimited`). Opening the same item again within an hour of first
    opening it is free;
    viewers without access, the item's editors and `Issuance.Exempt` actors
    (staff) are not counted. An anonymous viewer is counted by `Actor.IP`
    (an IPv6 address by its /64). The read API fills it from `RemoteAddr`;
    a host route that calls `Grant` or `Read` itself for an anonymous actor
    must set it, or the grant fails with `ErrNoViewerKey` rather than put
    every anonymous viewer in one count. The per-process count forgets some
    viewers once it is full, and they start again.
  - `HandlerOptions.Limit` bounds requests to the read API (at most `Burst`
    per `Burst/PerSecond` per viewer; default 120 per minute). `Engine.Client`
    is not a viewer and is not limited; every credential is.
  - The ingress of the media host limits downloads per IP (Traefik's
    `rateLimit`). Clients treat its 429 as "over the limit" and do not retry
    in a loop (the SDK does not).

  So an account pulls at most `Issuance.PerHour` items an hour, each at the
  ingress's rate. Behind a proxy rewrite `RemoteAddr` to the client's
  address, or every anonymous viewer is counted as the proxy.
  Signed-URL logs name the viewer.
- **Multiple replicas**: the limit is per process unless `Limit.Redis` is set
  (logged at startup), so N replicas allow N times it. Pass the host's
  go-redis client for Redis or Microsoft Garnet (keys under
  `contentkit:media:rl:<app id>:`); replicas then share one sliding window per viewer
  (sorted-set commands in MULTI, no Lua, keys expire a window after their last
  request; replica clocks need NTP).
  A Redis error fails open to the per-process limit for 1 s, logs a warning
  once per outage and increments expvar
  `contentkit_media_ratelimit_redis_errors`: the limit is abuse protection,
  tokens and visibility checks still gate every file.
- **Access**: the engine's access rules gate metadata and private-file reads. Public
  object URLs are always free. Ordinary removal and permanent purge still erase
  obsolete objects.

## Entities

`entities.Store` owns the app's artists, tags, series, characters and
collections; their kinds come from `kinds.Config.EntityKinds`. Shared and
version-level associations are replaced independently. Writes refresh association
facets in the same transaction. Entity counts and automatic covers are derived
on reads, so edits and release times take effect without a recount job.
Channels have a separate `/channels` interface and cannot be read or changed
through ordinary metadata operations. Channel lifecycle changes call AuthKit synchronously and return failures;
descriptive entities need no authorization lifecycle worker.
The entity routes remain `/v1/entities…` and `/v1/contents/{id}/entities`.

Keyword documents enrich content with active associations and their ancestors.
Collection associations remain active until explicitly changed; subscription
and rental expiry belong to the entitlement provider.

Stable descriptive membership fields (`groups`) and channel
access-rule fields (`group_id`),
access values (`group`, `group_ppv`), billing key namespaces (`:group:`) and
AuthKit permission strings and deterministic scope identities retain their
encodings. Descriptive membership fields refer to entities; access-rule `group_id` and
`group`/`group_ppv` refer to paid channel membership. Real AuthKit permission
groups hold editorial roles independently of those read entitlements.

## Activity and reading state

The activity log is ClickHouse's `activity` table: every open, progress
report, reaction, favorite, hide and search, 90 days. A row's subject is the
account id, else a hash of the browser's anonymous id, which the SDK keeps in
local storage, sends as `ContentKit-Anonymous-Id` while signed out and
replaces at sign-out. The API stamps the site (domain and language), the
access (`anonymous`, `account` or the tiers the token claims), the local UTC
offset (`ContentKit-UTC-Offset`, else Cloudflare's `cf-timezone`) and the time.
Each process buffers rows and writes them every second as one
`INSERT … VALUES` with `async_insert=1, wait_for_async_insert=1`.

The analytics job runs every 15 minutes, one at a time. It folds each new
sign-in link (`anonymous_links`) into its account (reading state and
interaction history merge; reactions and recent searches are re-keyed where
the account has none), then recomputes each touched person × gallery × day's outcome from the
log (bounce, neutral, good or complete by the fraction read at a minimum
pace) into `reading_state` by maximum and latest, and rewrites that day's
packed `interaction_history`. It rebuilds today's `content_daily` and
`audience_daily` hourly, yesterday's once after midnight, and deletes erased
rows daily. Every write is a recompute or a max/latest merge, so a repeated
run is harmless. Hiding writes `reading_state` at once.

Legacy reading imports (`legacy_reading`) merge into `reading_state` the same
way.

## Analytics account deletion

`AnonymizeAccount` records the account and the anonymous ids folded into it in
ClickHouse's `erasures` (an `insert_quorum` of every replica; a down replica
fails it), so every read of the log drops their rows at once and the daily
delete removes them, then deletes their `reading_state`, `interaction_history`
and links and records the anonymous ids as erased, so their late rows never
count. After a restore, run `ReplayErasureFences` for the accounts deleted
since the backup. Each host erases its own tenant.

## Discovery candidates

Similar lists are the contents sharing the anchor's most specific entities (rarer ones count more) and its artist, computed in Postgres and cached per content. Recommendations seed from the reader's recent good or complete reads and fuse each seed's similar list. The recommender applies one policy to its candidates: tenant and kinds, never the anchor, seen, disliked and hidden works, the reader's visibility (admission in one batch), dedupe, limit, and the popularity fill.

## Popularity

Popular lists rank by quality-weighted person-days from ClickHouse's `content_daily`, per site, over featured windows precomputed after each hourly rebuild, calendar months and years, or ranges of days. Pages never query ClickHouse for featured windows, and a failed precompute leaves the previous ranking served. See [docs/popularity.md](docs/popularity.md). `top_rated` keeps its separate rating behavior.

## Migration checklist

- Import legacy data through `POST /v1/import` ([docs/import.md](docs/import.md)), never into ContentKit's tables.
- Create and reuse one `contentkit.Engine` per tenant.
- Read lists, search and recommendations through the discovery routes; report reading with the SDK's `useReadingProgress` (`POST /activity`).
- Run migrations explicitly through the host's development/deployment command ([docs/migration.md](docs/migration.md)); app startup checks schema readiness.
- Wire `Options.Moderator` when comments require screening and grant `root:moderation:review` to reviewers. Polls use predefined choices.
- Wire `Engine.AnonymizeAccount` into deletion and read favorites and reactions through the routes.
- Replace `socialkit` imports with `content`: `EntityRef`/`EntityKey`/`entity_type`/`entity_id` → `contentref.ContentRef`/`ContentKey`/`content_kind`/`content_id`; `Entities` → `Resolver`; `Content` → `Processor`; `EntityTypes` → `ContentKinds`; `parent_id` → `reply_to_id`; `Counts(kind, id)` → `Counts([]ContentRef)`; delete the `Recorder` and `Moderation` adapters.
- Replace `content.Options.Storage`/`Media` (`StorageConfig`, `MediaStore`) with `Options.Media` over media, register the content kinds' `Named` body uploads (`Body`, a private image preset) and the `poll` kind with its public preset, and move image uploads to the SDK's `upload` plus the image routes above.
- Adopt the one media model (v0.62.0): declare the registry (`media.Config`), use version ids as item ids, replace slots with upload paths and public presets, and wire the hooks; see "Media".
- Rename `content.Options.PrivateDataEraser` to `ProviderDataEraser`.
- Replace host SQL on ContentKit tables with the reads and events in [Host references](#host-references).

Channel create/delete/restore calls the existing AuthKit client synchronously.
The same channel/group identity makes caller retries safe, including a lost
remote response after commit. Incomplete/deleted channels grant no authority.
There is no `contentkit_entity_sync` or replacement lifecycle job. Imports finish
their channel calls after committing identity, then report provider failures per
record so replay uses the same external IDs. Deleting or restoring any entity,
through the API or an import, finishes its media fence the same way: the
gateway answers 404 for a deleted entity's avatar and cover until it is
restored, and a failure is reported for the caller to retry.

## Authored content and editions

The parent item carries shared identity, channel/editorial policy, creator credits
and inherited metadata associations. `VersionInput.Text` owns titles, summaries,
rich body text and aliases; source/original titles and uploaded files also belong
to the edition. The version's languages determine which edition a language-specific
feed selects. Shared metadata is combined with that edition's own metadata for
presentation without mutating siblings.

A version is addressed by its own id everywhere: `/v1/versions/{id}/…`, its
entitlement key `<tenant>:content:<version id>`, its media item and a
version's interactions. Its parent links it to its siblings, is read from the
catalog and is never supplied to find it; routes that act on the parent
(`/v1/contents/{id}`, adding and ordering versions, shared entities, the page's
reader plan) stay on the parent.

Hosts create an initial edition with `ContentInput.Versions`, including hidden
single-edition post kinds, and edit it through the normal version interface.
New additional versions have no inherited text/media. `Content.title`, `body`,
`description` and `images` are read-only projections from `selected_version_id`,
not parent storage or another writable surface. Parent text routes and version
fork/copy controls are removed. Ordinary source uploads and derivative processing
remain observable through the existing media progress interface.

## Post contributors and attribution

A host grants typed capabilities through its AuthKit roles. `ContentCreate`
permits personal posts outside channels; `ChannelContentCreate` permits
posting in one channel. `ContentEditOwn` and `ChannelContentEditOwn` permit
editing and publishing the caller's own posts. A normal contributor role grants
both create and edit-own. A submission-only role can grant create alone: its
author can read the submitted draft but cannot edit, publish or upload media.
Current create or edit-own authority is required for an author's private reads;
edit-own is required for mutations. Removing those grants applies on the next
request, even when the account remains recorded as the author.

`ContentWrite` and `ChannelContentWrite` retain broad staff/team-editor
semantics. Read-restricted auditors can see drafts but are not media editors.
For every channel, AuthKit's current owner/team roles are authoritative;
`owner_user_id` attribution does not bypass revoked grants. A missing or retired
authoring group grants no direct-owner fallback. Fixed staff blogs use the same
channel model as creator feeds, with `creation: staff` and optional delegated
blog-editor assignments. Channel-bearing items share their parent channel and
read policy across all versions; channel-free kinds retain their configured
version access behavior.

Personal authority also requires immutable `content_items.created_by`, set from
the authenticated tenant account. Editable creator credits are display metadata,
not grants. Imported content without `created_by` remains staff/channel-managed.
App-level own-post permissions never authorize access to arbitrary channels.
OpenRails continues to own paid audience entitlements and their expiration.

### Removed periodic jobs

`contentkit_reclassify` and `contentkit_projection_repair` are no longer
registered or scheduled. Existing rows do not block startup or migrations.
River handles an unknown kind as an ordinary failed attempt and discards the
job when its stored attempt limit is exhausted (three for these former timers).
No application handler runs. Terminal history remains, and queues the fleet
does not consume are unaffected.

No special ContentKit cleanup option is required. An operator who wants to
remove queue noise can use River's existing cancellation tools on reviewed
exact job IDs; empty arguments on the shared queue do not establish app ownership.

### Location rules

Rules name countries (ISO 3166-1 alpha-2) and US states (`US-TX`). Withdrawn or reserved country codes such as `UK`, other subdivisions and duplicate entries answer 400.

Set `Config.GeoIPCityPath` (`geoip_city_path` in YAML/JSON) to a GeoLite2-City
`.mmdb` file to enable country and subdivision matching. ContentKit opens it at
construction and checks its modification time at most once a minute. Replace the
file atomically when updating it. Missing location data leaves country and
subdivision rules unmatched; IP/CIDR rules work without a database. Lookup misses
are logged at debug level and counted in expvar `contentkit_location_geoip_misses`
(lookups that found no country, including private and loopback addresses). Failed
lookups also count in `contentkit_location_geoip_errors`. The engine warns at
startup when enabled rules name countries or subdivisions but no database is configured.

Declare `access.LocationsWrite` (`root:locations:write`) for staff who manage
`/v1/moderation/location-rules`. These routes include paginated rules and retained
history, partial updates (including `enabled`), and `/check?ip=...`, which resolves
an address and lists matching enabled rules per configured domain. Rule changes
and their history snapshots commit together. Rules apply to staff content reads
too. Management reads (`/manage`, writes, a media read's `?editor`) lift them only
for the item's editors, and the location-rule administration routes are exempt.

A rule targeting entities also covers the content they own: a channel target hides the channel's posts from covered visitors everywhere (detail, lists, feeds, search and counts), as a tag target hides tagged content. Merging an entity moves its rule targets to the survivor, recorded in each rule's history as an update by the merge's actor, and a rule saved naming a merged entity targets its survivor.

Host middleware can call `block, blocked, err := ck.SiteBlock(ctx, ip, host)` to
check whole-site rules before rendering host pages. Handle `err` as a failed
policy read. When `blocked`, `block` contains the matched country/subdivision
codes, English names when available, entry kind, and rule ID. This method checks
whole-site rules; content and tag targets are enforced by ContentKit's read APIs.
The host remains responsible for its response to a whole-site match.

Use `ck.VisitorClient(ip, host)` for in-process reads on behalf of an anonymous
visitor. It applies that IP's location rules and the host's content-filter domain.
`ck.Client()` keeps its host application authority. As with HTTP requests, pass
the trusted client IP, not an unverified forwarded header. HTTP integrations set
`Config.TrustedProxies` or rewrite `RemoteAddr` in their own trusted-proxy step ([Client address](#client-address)). Each request reads enabled
rules for its tenant and domain from Postgres; replicas retain no rule cache.
Catalog totals and the cached popularity rankings remain aggregate statistics,
while returned content and public entity counts are filtered for the current
visitor.
