import type { AdminComment, Comment, CommentInput, CommentReport, CommentReportInput, CommentStanding, FeedPage, ReactionCounts } from "../generated/wire.js";
import type { Http } from "../http.js";
import { call, type PageQuery } from "../route.js";
import { reactionVerb, type AdminCommentStatus, type Reaction, type Sort, type CommentTarget } from "./types.js";

export interface CommentQuery extends PageQuery {
  sort?: Sort;
  /** Only this language's thread. */
  language?: string;
}

export interface LatestQuery {
  /** The previous page's next. */
  cursor?: string;
  /** Comments read: 20 by default, at most 100. */
  limit?: number;
  /** Only this language's comments. */
  language?: string;
}

export interface AdminCommentQuery extends PageQuery {
  /** Only comments on this content kind. */
  contentKind?: string;
  /** Only comments on this content or entity id. */
  contentId?: string;
  /** Only comments by this user id. */
  author?: string;
  /** Only anonymous comments with this display name. */
  anonName?: string;
  /** Only comments in this state. */
  status?: AdminCommentStatus;
  /** Case-insensitive substring search over comment text. */
  q?: string;
}

/** Comments on an item: threads, replies, edits, tombstones, reactions, standing, the latest feed and moderation. */
export class CommentsClient {
  constructor(private readonly http: Http) {}

  /** The target's top-level comments with reply counts; the caller also gets its own held and rejected ones. */
  list(t: CommentTarget, q: CommentQuery = {}, signal?: AbortSignal): Promise<Comment[]> {
    return call(this.http, "GET", `/${t.type}/{id}/comments`, { params: { id: t.id }, query: q, signal });
  }
  /** A top-level comment's replies, oldest first. */
  replies(id: string, q: PageQuery = {}, signal?: AbortSignal): Promise<Comment[]> {
    return call(this.http, "GET", "/comments/{cid}/replies", { params: { cid: id }, query: q, signal });
  }
  /** Comments on the target in a language's thread, or replies to a top-level comment (reply_to_id); anonymous callers give anon_name. */
  async create(t: CommentTarget, input: CommentInput): Promise<Comment> {
    const emit = this.http.captureChanges();
    const comment: Comment = await call(this.http, "POST", `/${t.type}/{id}/comments`, { params: { id: t.id }, body: input });
    emit({ type: "comment.created", target: t, comment });
    return comment;
  }
  /** Replaces the body: its author, or a moderator. */
  async edit(id: string, body: string): Promise<Comment> {
    const emit = this.http.captureChanges();
    const comment: Comment = await call(this.http, "PATCH", "/comments/{cid}", { params: { cid: id }, body: { body } });
    emit({ type: "comment.updated", comment });
    return comment;
  }
  /** Leaves a tombstone: its author, or a moderator. */
  async delete(id: string): Promise<void> {
    const emit = this.http.captureChanges();
    await call(this.http, "DELETE", "/comments/{cid}", { params: { cid: id } });
    emit({ type: "comment.deleted", id });
  }
  /** Sets the caller's reaction to a comment. */
  async react(id: string, value: Reaction): Promise<ReactionCounts> {
    const emit = this.http.captureChanges();
    const params = { cid: id };
    const counts: ReactionCounts =
      value === 0 ? await call(this.http, "DELETE", "/comments/{cid}/reaction", { params }) : await call(this.http, "POST", `/comments/{cid}/${reactionVerb(value)}` as const, { params });
    emit({ type: "comment.reacted", id, counts });
    return counts;
  }
  /** Commenting permissions and the authoritative visible top-level count in query.language (all languages by default); hidden/locked threads withhold the count. */
  standing(t: CommentTarget, signal?: AbortSignal, query: { language?: string } = {}): Promise<CommentStanding> {
    return call(this.http, "GET", `/${t.type}/{id}/can-comment`, { params: { id: t.id }, query, signal });
  }
  /**
   * The newest published comments across the site, with their items. A page holds only those the caller may see of the
   * `limit` it read, so it may be short or empty while `next` continues; `next` is absent at the end.
   */
  latest(q: LatestQuery = {}, signal?: AbortSignal): Promise<FeedPage> {
    return call(this.http, "GET", "/comments/latest", { query: { ...q }, signal });
  }
  /** Every comment, newest first, deleted, held and rejected ones with their bodies (root:comments:moderate). */
  adminList(q: AdminCommentQuery = {}, signal?: AbortSignal): Promise<AdminComment[]> {
    const { contentKind, contentId, anonName, ...rest } = q;
    return call(this.http, "GET", "/comments/admin", { query: { ...rest, content_kind: contentKind, content_id: contentId, anon_name: anonName }, signal });
  }
  /** Reports a published comment for moderator review. */
  async report(id: string, input: CommentReportInput): Promise<CommentReport> {
    const emit = this.http.captureChanges();
    const out: CommentReport = await call(this.http, "POST", "/comments/{cid}/report", { params: { cid: id }, body: input });
    emit({ type: "comment.reported", id });
    return out;
  }
  /** Restores a deleted comment (root:comments:moderate). */
  async restore(id: string): Promise<void> {
    const emit = this.http.captureChanges();
    await call(this.http, "POST", "/comments/{cid}/restore", { params: { cid: id } });
    emit({ type: "comment.restored", id });
  }
}
