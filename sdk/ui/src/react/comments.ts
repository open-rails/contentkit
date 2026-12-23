import { useCallback } from "react";
import type { ContentKitClient } from "../client/client.js";
import type { AdminCommentStatus, BanScope, CommentReportAction, CommentReportStatus, Decision, HeldKind, Reaction, Sort, CommentTarget } from "../client/content/types.js";
import type { ContentKitError } from "../client/errors.js";
import type { AdminComment, BanInput, BannedWord, BannedWordInput, Comment, CommentBan, CommentReport, CommentReportInput, CommentStanding, FeedItem, HeldItem, IPBan, IPBanInput, LocationRule, LocationRuleInput, LocationRulePage, LocationRuleUpdate, ReactionCounts } from "../client/generated/wire.js";
import type { Page, ResourceStore } from "./resources.js";
import { keyOf, offsetPages, useContentScope, useList, useResource, type UseList } from "./use-resource.js";

/** Counts after the caller's reaction changes from counts.mine to value; a hidden tally stays hidden. */
export function withReaction(counts: ReactionCounts, value: Reaction): ReactionCounts {
  const move = (n: number | undefined, from: boolean, to: boolean) => (n === undefined ? undefined : n - (from ? 1 : 0) + (to ? 1 : 0));
  return { likes: move(counts.likes, counts.mine === 1, value === 1), dislikes: move(counts.dislikes, counts.mine === -1, value === -1), mine: value };
}

const commentLists = ["comments", "replies", "latest", "admin-comments"];
const reactionStates = new WeakMap<ResourceStore, Map<string, { token: number; confirmedToken: number; inflight: number; baseline: ReactionCounts }>>();

/** Sets the caller's reaction to a comment in every list showing it at once; rolls back to the confirmed baseline on failure unless a newer one started. */
async function reactToComment(client: ContentKitClient, store: ResourceStore, scope: string, c: Pick<Comment, "id" | "likes" | "dislikes" | "mine">, value: Reaction) {
  let states = reactionStates.get(store);
  if (!states) reactionStates.set(store, (states = new Map()));
  let state = states.get(c.id);
  if (!state) {
    state = { token: 0, confirmedToken: 0, inflight: 0, baseline: { likes: c.likes, dislikes: c.dislikes, mine: c.mine } };
    states.set(c.id, state);
  }
  const token = ++state.token;
  state.inflight++;
  const reads = new Set<number>();
  const put = (counts: ReactionCounts, rollback = false) =>
    store.patch<Page<Comment>>(
      (tag) => commentLists.includes(tag.type) && tag.readScope === scope,
      (page, readVersion) => {
        if (rollback && !reads.has(readVersion)) return page;
        reads.add(readVersion);
        return { ...page, items: page.items.map((x) => (x.id === c.id ? { ...x, ...counts } : x)) };
      },
    );
  const next = withReaction({ likes: c.likes, dislikes: c.dislikes, mine: c.mine }, value);
  put(next);
  try {
    const confirmed = await client.comments.react(c.id, value);
    if (token >= state.confirmedToken) {
      state.confirmedToken = token;
      state.baseline = confirmed;
    }
  } catch (e) {
    if (state.token === token) put(state.baseline, true);
    throw e;
  } finally {
    if (--state.inflight <= 0 && states.get(c.id) === state) states.delete(c.id);
  }
}

export interface UseCommentsOptions {
  sort?: Sort;
  /** One language's thread: the list shows it and new comments join it. */
  language?: string;
  /** Top-level comments per page. Default 20. */
  pageSize?: number;
  client?: ContentKitClient;
}

export interface UseComments extends UseList<Comment> {
  /** Comments on the item, or replies to a top-level comment (replyTo); anonymous callers give anonName. */
  post: (body: string, o?: { replyTo?: string; anonName?: string }) => Promise<Comment>;
  edit: (id: string, body: string) => Promise<Comment>;
  /** Leaves a tombstone. */
  remove: (id: string) => Promise<void>;
  /** Sets the caller's reaction at once, rolled back if the server refuses it. */
  react: (comment: Comment, value: Reaction) => Promise<void>;
  /** Restores a deleted comment (moderators). */
  restore: (id: string) => Promise<void>;
  /** Reports a published comment for moderator review. */
  report: (id: string, input: CommentReportInput) => Promise<CommentReport>;
}

/** A target's top-level comments, a page at a time, with every write; new comments and replies land in place. */
export function useComments(target: CommentTarget, o: UseCommentsOptions = {}): UseComments {
  const { client, store, scope } = useContentScope(o.client);
  const size = o.pageSize ?? 20;
  const sort = o.sort ?? "newest";
  const language = o.language || undefined;
  const { type, id } = target;
  const key = keyOf("comments", scope, type, id, language, sort, size);
  const list = useList(
    store,
    key,
    { type: "comments", target: { type, id }, language },
    offsetPages(size, (q, signal) => client.comments.list({ type, id }, { ...q, sort, language }, signal)),
  );
  const post = useCallback<UseComments["post"]>(
    (body, p = {}) => client.comments.create({ type, id }, { body, reply_to_id: p.replyTo, anon_name: p.anonName, language: p.replyTo ? undefined : language }),
    [client, type, id, language],
  );
  const edit = useCallback((cid: string, body: string) => client.comments.edit(cid, body), [client]);
  const remove = useCallback((cid: string) => client.comments.delete(cid), [client]);
  const restore = useCallback((cid: string) => client.comments.restore(cid), [client]);
  const react = useCallback((c: Comment, v: Reaction) => reactToComment(client, store, scope, c, v), [client, store, scope]);
  const report = useCallback((cid: string, input: CommentReportInput) => client.comments.report(cid, input), [client]);
  return { ...list, post, edit, remove, react, restore, report };
}

/** A top-level comment's replies, oldest first, a page at a time; enabled false defers the first read. */
export function useCommentReplies(id: string, o: { pageSize?: number; enabled?: boolean; client?: ContentKitClient } = {}): UseList<Comment> {
  const { client, store, scope } = useContentScope(o.client);
  const size = o.pageSize ?? 10;
  const key = o.enabled === false ? null : keyOf("replies", scope, id, size);
  return useList(store, key, { type: "replies", id }, offsetPages(size, (q, signal) => client.comments.replies(id, q, signal)));
}

/** Commenting permissions and the entire visible thread's count in language, independent of loaded pages. Hidden/locked threads withhold the count. */
export function useCanComment(target: CommentTarget, o: { language?: string; client?: ContentKitClient } = {}) {
  const { client, store, scope } = useContentScope(o.client);
  const { type, id } = target;
  const language = o.language || undefined;
  const r = useResource<CommentStanding>(store, keyOf("standing", scope, type, id, language), { type: "standing", target: { type, id }, language }, (s) =>
    client.comments.standing({ type, id }, s, { language }),
  );
  return { standing: r.data ?? null, loading: r.loading || !r.loaded, error: r.error, reload: r.reload };
}

/** Server pages one load reads past while the caller may see none of their comments. */
const latestEmptyReads = 4;

/**
 * The newest published comments across the site, with their items (the host shows titles). A load reads past pages the
 * caller may see none of, up to a few; one that still found none is empty with `hasMore`, and the next load goes on.
 */
export function useLatestComments(o: { pageSize?: number; client?: ContentKitClient } = {}): UseList<FeedItem> {
  const { client, store, scope } = useContentScope(o.client);
  const size = o.pageSize ?? 20;
  return useList<FeedItem>(store, keyOf("latest", scope, size), { type: "latest" }, async (cursor, signal) => {
    let next = typeof cursor === "string" ? cursor : undefined;
    for (let reads = 1; ; reads++) {
      const page = await client.comments.latest({ cursor: next, limit: size }, signal);
      next = page.next;
      if (page.items.length || !next || reads === latestEmptyReads) return { items: page.items, next: next ?? null };
    }
  });
}

export interface UseAdminComments extends UseList<AdminComment> {
  remove: (id: string) => Promise<void>;
  restore: (id: string) => Promise<void>;
  react: (comment: Comment, value: Reaction) => Promise<void>;
}

/** Staff: every comment, newest first, deleted, held and rejected ones with their bodies (root:comments:moderate). */
export function useAdminComments(o: { contentKind?: string; contentId?: string; author?: string; anonName?: string; status?: AdminCommentStatus; q?: string; pageSize?: number; client?: ContentKitClient } = {}): UseAdminComments {
  const { client, store, scope } = useContentScope(o.client);
  const size = o.pageSize ?? 25;
  const kind = o.contentKind || undefined;
  const contentId = o.contentId || undefined;
  const author = o.author || undefined;
  const anonName = o.anonName || undefined;
  const status = o.status || undefined;
  const query = o.q?.trim() || undefined;
  const list = useList(
    store,
    keyOf("admin-comments", scope, kind, contentId, author, anonName, status, query, size),
    { type: "admin-comments" },
    offsetPages(size, (q, signal) => client.comments.adminList({ ...q, contentKind: kind, contentId, author, anonName, status, q: query }, signal)),
  );
  const remove = useCallback((id: string) => client.comments.delete(id), [client]);
  const restore = useCallback((id: string) => client.comments.restore(id), [client]);
  const react = useCallback((c: Comment, v: Reaction) => reactToComment(client, store, scope, c, v), [client, store, scope]);
  return { ...list, remove, restore, react };
}

export interface UseModerationQueue extends UseList<HeldItem> {
  /** Approves (publishes) or rejects at the revision the queue listed; the item leaves the queue. */
  resolve: (item: HeldItem, decision: Decision, reason?: string) => Promise<void>;
}

/** Staff: held comments or content awaiting review, oldest first (ModerationReview). */
export function useModerationQueue(o: { kind?: HeldKind; pageSize?: number; client?: ContentKitClient } = {}): UseModerationQueue {
  const { client, store, scope } = useContentScope(o.client);
  const kind = o.kind ?? "comment";
  const size = o.pageSize ?? 20;
  const list = useList<HeldItem>(store, keyOf("held", scope, kind, size), { type: "held" }, async (cursor, signal) => {
    const page = await client.moderation.held({ kind, cursor: typeof cursor === "string" ? cursor : undefined, limit: size }, signal);
    return { items: page.items, next: page.next ?? null };
  });
  const resolve = useCallback(async (item: HeldItem, d: Decision, reason?: string) => void (await client.moderation.resolve(item, d, reason)), [client]);
  return { ...list, resolve };
}

export interface UseCommentReports extends UseList<CommentReport> {
  /** Resolves an open report: dismiss, hold or delete the reported comment. */
  resolve: (item: Pick<CommentReport, "id" | "comment_id">, action: CommentReportAction) => Promise<void>;
}

/** Staff: user-submitted comment reports (root:comments:moderate). */
export function useCommentReports(o: { status?: CommentReportStatus; pageSize?: number; client?: ContentKitClient } = {}): UseCommentReports {
  const { client, store, scope } = useContentScope(o.client);
  const status = o.status ?? "open";
  const size = o.pageSize ?? 20;
  const list = useList<CommentReport>(store, keyOf("comment-reports", scope, status, size), { type: "comment-reports" }, async (cursor, signal) => {
    const page = await client.moderation.commentReports({ status, cursor: typeof cursor === "string" ? cursor : undefined, limit: size }, signal);
    return { items: page.items, next: page.next ?? null };
  });
  const resolve = useCallback(async (item: Pick<CommentReport, "id" | "comment_id">, action: CommentReportAction) => void (await client.moderation.resolveCommentReport(item.id, item.comment_id, action)), [client]);
  return { ...list, resolve };
}

export interface UseCommentBans extends UseList<CommentBan & { id: string }> {
  ban: (user: string, input?: BanInput) => Promise<CommentBan>;
  lift: (user: string) => Promise<void>;
}

/** The bans of one scope: the caller's own ("owner") or the site's ("global", CommentBan), newest first. */
export function useCommentBans(o: { scope?: BanScope; pageSize?: number; enabled?: boolean; client?: ContentKitClient } = {}): UseCommentBans {
  const { client, store, scope: readScope } = useContentScope(o.client);
  const scope = o.scope ?? "global";
  const size = o.pageSize ?? 25;
  const list = useList(
    store,
    o.enabled === false ? null : keyOf("bans", readScope, scope, size),
    { type: "bans", scope },
    offsetPages(size, async (q, signal) => (await client.bans.list(scope, q, signal)).map((b) => ({ ...b, id: b.user_id }))),
  );
  const ban = useCallback((user: string, input?: BanInput) => client.bans.ban(scope, user, input), [client, scope]);
  const lift = useCallback((user: string) => client.bans.lift(scope, user), [client, scope]);
  return { ...list, ban, lift };
}

export interface UseBannedWords {
  words: BannedWord[];
  loading: boolean;
  error?: ContentKitError;
  reload: () => void;
  /** Bans words, or changes what banned ones do. */
  ban: (words: BannedWordInput[]) => Promise<BannedWord[]>;
  unban: (words: string[]) => Promise<void>;
}

/** Staff: the banned words every comment and answer meets (root:comments:moderate). */
export function useBannedWords(o: { enabled?: boolean; client?: ContentKitClient } = {}): UseBannedWords {
  const { client, store, scope } = useContentScope(o.client);
  const r = useResource<BannedWord[]>(store, o.enabled === false ? null : keyOf("moderation-rules", scope, "words"), { type: "moderation-rules", scope: "words" }, (signal) =>
    client.moderation.bannedWords(signal),
  );
  const ban = useCallback((words: BannedWordInput[]) => client.moderation.banWords(words), [client]);
  const unban = useCallback((words: string[]) => client.moderation.unbanWords(words), [client]);
  return { words: r.data ?? [], loading: o.enabled !== false && (r.loading || !r.loaded), error: r.error, reload: r.reload, ban, unban };
}

export interface UseIPBans {
  bans: IPBan[];
  loading: boolean;
  error?: ContentKitError;
  reload: () => void;
  /** Bans addresses or networks, or replaces their bans. */
  ban: (bans: IPBanInput[]) => Promise<IPBan[]>;
  lift: (networks: string[]) => Promise<void>;
}

/** Staff: the IP bans on commenting and answering, newest first (root:comments:moderate). */
export function useIPBans(o: { enabled?: boolean; client?: ContentKitClient } = {}): UseIPBans {
  const { client, store, scope } = useContentScope(o.client);
  const r = useResource<IPBan[]>(store, o.enabled === false ? null : keyOf("moderation-rules", scope, "ips"), { type: "moderation-rules", scope: "ips" }, (signal) =>
    client.moderation.ipBans(signal),
  );
  const ban = useCallback((bans: IPBanInput[]) => client.moderation.banIPs(bans), [client]);
  const lift = useCallback((networks: string[]) => client.moderation.liftIPBans(networks), [client]);
  return { bans: r.data ?? [], loading: o.enabled !== false && (r.loading || !r.loaded), error: r.error, reload: r.reload, ban, lift };
}

export interface UseLocationRules {
  rules: LocationRule[];
  total: number;
  /** The configured domains a rule may name. */
  domains: string[];
  /** Whether the server has a GeoIP database configured for country/state matching. */
  lookupConfigured?: boolean;
  loading: boolean;
  error?: ContentKitError;
  reload: () => void;
  create: (rule: LocationRuleInput) => Promise<LocationRule>;
  update: (id: string, patch: LocationRuleUpdate) => Promise<LocationRule>;
  remove: (id: string) => Promise<void>;
}

/** Staff: the newest 100 location rules (root:locations:write); total counts them all. */
export function useLocationRules(o: { enabled?: boolean; client?: ContentKitClient } = {}): UseLocationRules {
  const { client, store, scope } = useContentScope(o.client);
  const r = useResource<LocationRulePage>(store, o.enabled === false ? null : keyOf("moderation-rules", scope, "locations"), { type: "moderation-rules", scope: "locations" }, (signal) =>
    client.moderation.locationRules({ limit: 100 }, signal),
  );
  const create = useCallback((rule: LocationRuleInput) => client.moderation.createLocationRule(rule), [client]);
  const update = useCallback((id: string, patch: LocationRuleUpdate) => client.moderation.updateLocationRule(id, patch), [client]);
  const remove = useCallback((id: string) => client.moderation.deleteLocationRule(id), [client]);
  return { rules: r.data?.items ?? [], total: r.data?.total ?? 0, domains: r.data?.domains ?? [], lookupConfigured: r.data?.lookup_configured, loading: o.enabled !== false && (r.loading || !r.loaded), error: r.error, reload: r.reload, create, update, remove };
}

export interface UseGlobalCommentBan {
  /** The user's site-wide ban, expired or not; null when none. */
  ban: CommentBan | null;
  loading: boolean;
  error?: ContentKitError;
  reload: () => void;
  /** Bans them, or replaces their ban. */
  save: (input?: BanInput) => Promise<CommentBan>;
  lift: () => Promise<void>;
}

/** Staff: one user's site-wide comment ban (root:comments:ban). */
export function useGlobalCommentBan(user: string, o: { client?: ContentKitClient } = {}): UseGlobalCommentBan {
  const { client, store, scope } = useContentScope(o.client);
  const r = useResource<CommentBan | null>(store, keyOf("ban", scope, user), { type: "bans", scope: "global", id: user }, (signal) => client.bans.get("global", user, signal));
  const save = useCallback((input?: BanInput) => client.bans.ban("global", user, input), [client, user]);
  const lift = useCallback(() => client.bans.lift("global", user), [client, user]);
  return { ban: r.data ?? null, loading: r.loading || !r.loaded, error: r.error, reload: r.reload, save, lift };
}
