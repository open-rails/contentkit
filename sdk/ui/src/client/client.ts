import { ChannelsClient } from "./channels.js";
import { CatalogClient } from "./catalog.js";
import { CodesClient } from "./codes.js";
import { ContentsClient } from "./contents.js";
import { BansClient } from "./content/bans.js";
import { CommentsClient } from "./content/comments.js";
import { FavoritesClient } from "./content/favorites.js";
import { ModerationClient } from "./content/moderation.js";
import { PollsClient } from "./content/polls.js";
import { ReactionsClient } from "./content/reactions.js";
import type { Batch, Config, ContentModel, RefBody, Result } from "./generated/wire.js";
import { DiscoveryClient } from "./discovery.js";
import { EntitiesClient } from "./entities.js";
import { FeedbackClient } from "./feedback.js";
import { ProductsClient } from "./products.js";
import { StatsClient } from "./stats.js";
import { VersionsClient } from "./versions.js";
import { Http, type ContentKitChange, type ContentKitModule, type HttpOptions } from "./http.js";
import { learnAccountKinds } from "./media/api.js";
import { MediaClient, type ContentFolders, type MediaOptions } from "./media/client.js";
import { call } from "./route.js";
import { ReaderPreferencesClient } from "./reader-preferences.js";

export interface ContentKitClientOptions extends HttpOptions {
  /** Upload tuning (transport, part concurrency, retries). */
  media?: MediaOptions;
  /** The media kind of poll folders, when the host renamed it (content.Media). */
  folders?: ContentFolders;
  /** Reuse account inbox presentation with the AuthKit-owned transport. */
}

/**
 * One ContentKit deployment as the browser sees it. Each module is a property
 * over one shared transport (mounts, auth, language, errors, change events).
 */
export interface ContentKitClient {
  /** Uploads, multipart, commits, reads, frames, HLS bases, the HLS loader and inline images. */
  readonly media: MediaClient;
  /** Content items: reads, and writes for their creators, channel editors and staff. */
  readonly contents: ContentsClient;
  /** Catalog totals and the staff-readable committed event log. */
  readonly catalog: CatalogClient;
  /** Threads, replies, edits, tombstones, reactions, standing, the latest feed, moderation. */
  readonly comments: CommentsClient;
  /** Likes and dislikes of an item. */
  readonly reactions: ReactionsClient;
  /** The signed-in caller's favorites. */
  readonly favorites: FavoritesClient;
  /** Polls: predefined choices, final votes and the staff editor. */
  readonly polls: PollsClient;
  /** Comment bans, owner and global. */
  readonly bans: BansClient;
  /** The review queue of held comments and content. */
  readonly moderation: ModerationClient;
  /** Entities: listings, pages, staff writes and memberships. */
  readonly entities: EntitiesClient;
  /** Channel identity, authoring permissions and repost feeds. */
  readonly channels: ChannelsClient;
  /** Lists, search, typeahead, rails, release dates, content filters, purchase library, history, continue reading, hiding and activity. */
  readonly discovery: DiscoveryClient;
  /** Feedback prompts after likes, favorites and dislikes, their answers and hide suggestions. */
  readonly feedback: FeedbackClient;
  /** Content versions: reader plans, reader metadata, forks and downloads. */
  readonly versions: VersionsClient;
  /** Content-code lookup. */
  readonly codes: CodesClient;
  /** Billing products selling versions, and readable entitlement keys (root:products:write). */
  readonly products: ProductsClient;
  /** Staff activity and rankings; the signed-in reader's own statistics. */
  readonly stats: StatsClient;
  /** The signed-in person's account inbox; transport may be supplied by AuthKit. */
  /** Browser guest preferences, their carry-over at sign-in and registration inheritance of the language. */
  readonly preferences: ReaderPreferencesClient;

  /** What the content module allows: which interactions signed-out visitors may make. */
  config(signal?: AbortSignal): Promise<Config>;
  /** The site's content model: languages, tiers, kinds, group kinds and content filters. */
  kinds(signal?: AbortSignal): Promise<ContentModel>;
  /** Staff bulk import (root:import:write): groups, contents, memberships and aliases, idempotent per source. */
  import(batch: Batch): Promise<Result>;
  /** A module's base URL as configured (no trailing slash). */
  url(module: ContentKitModule, ref?: RefBody): string;
  /** The server's current time (ms since the epoch) as estimated from its responses; `expires` of reads and plans compare against it. */
  now(): number;
  /** Cache context only, not authentication. The React provider keeps this in sync. */
  setReadScope(scope: string): void;
  /** Every successful mutation; a null scope means its data predates a context change. */
  subscribe(listener: (change: ContentKitChange, scope: string | null) => void): () => void;
}

export function createContentKitClient(options: ContentKitClientOptions): ContentKitClient {
  const { media: mediaOptions, folders, ...http } = options;
  const h = new Http(http);
  const media = new MediaClient(h, mediaOptions, folders);
  const discovery = new DiscoveryClient(h);
  const preferences = new ReaderPreferencesClient(h);
  return {
    media,
    contents: new ContentsClient(h),
    catalog: new CatalogClient(h),
    comments: new CommentsClient(h),
    reactions: new ReactionsClient(h),
    favorites: new FavoritesClient(h),
    polls: new PollsClient(h, media),
    bans: new BansClient(h),
    moderation: new ModerationClient(h),
    entities: new EntitiesClient(h, media),
    channels: new ChannelsClient(h, media),
    discovery,
    feedback: new FeedbackClient(h, discovery, preferences),
    versions: new VersionsClient(h),
    codes: new CodesClient(h),
    products: new ProductsClient(h),
    stats: new StatsClient(h),
    preferences,
    config: (signal) => call(h, "GET", "/config", { signal }),
    kinds: (signal) =>
      call(h, "GET", "/kinds", { signal }).then((model: ContentModel) => {
        learnAccountKinds(h, model);
        return model;
      }),
    import: (batch) => call(h, "POST", "/import", { body: batch }),
    url: (module, ref) => h.mount(module, ref),
    now: () => h.now(),
    setReadScope: (scope) => h.setReadScope(scope),
    subscribe: (listener) => h.subscribe(listener),
  };
}
