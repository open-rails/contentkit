import type { CommentBan, CommentStanding, Comment, Content, Entity, ReactionCounts, ResolveInput, Version } from "../generated/wire.js";

/** What an interaction targets: a content item, one of its versions (by the version's own id), a metadata entity or a channel. */
export interface Target {
  type: "contents" | "versions" | "entities" | "channels";
  id: string;
}

/** A target that takes comments and favorites; entities take reactions only. */
export type CommentTarget = Target & { type: "contents" | "versions" | "channels" };

/** The same target. */
export function sameTarget(a?: Target, b?: Target): boolean {
  return !!a && !!b && a.type === b.type && a.id === b.id;
}

/** A reaction: like 1, dislike -1, none 0. */
export type Reaction = -1 | 0 | 1;

/** The route verb that sets a like or dislike; clearing is DELETE …/reaction. */
export function reactionVerb(value: -1 | 1): "like" | "dislike" {
  return value === 1 ? "like" : "dislike";
}

/** Comment order: newest (the default), likes (most liked) or best (Wilson lower bound). */
export type Sort = "newest" | "likes" | "best";

/** A ban route family: "owner" bans from the caller's own content, "global" from the whole site. */
export type BanScope = CommentStanding["ban_scopes"][number];

/** What the review queue holds: comments and content items. */
export type HeldKind = "comment";

/** The moderation rules: banned words or IP bans. */
export type RuleSet = "words" | "ips" | "locations";

/** A reviewer's decision on a held item. */
export type Decision = Exclude<ResolveInput["decision"], "review">;

/** A user-submitted comment report reason. */
export type CommentReportReason = "spam" | "harassment" | "illegal" | "spoilers" | "other";

/** Status filter for listing comment reports. */
export type CommentReportStatus = "open" | "resolved" | "dismissed" | "all";

/** A moderator's resolution action on a comment report. */
export type CommentReportAction = "dismiss" | "hold" | "delete";

/** Status filter for listing comments in admin moderation. */
export type AdminCommentStatus = "published" | "held" | "rejected" | "deleted";

/** A content-module mutation made through the client. */
export type ContentChange =
  /** Created or edited: the item as the server now answers it. */
  | { type: "content.saved"; content: Content }
  /** The item changed (a version added or reordered): refetch it. */
  | { type: "content.changed"; id: string }
  /** A version, by its id, changed: refetch the items holding it. version is the one this write returned, if it returned one. */
  | { type: "version.changed"; id: string; version?: Version }
  | { type: "content.deleted"; id: string }
  /** target is the commented item. */
  | { type: "comment.created"; target: Target; comment: Comment }
  | { type: "comment.updated"; comment: Comment }
  | { type: "comment.deleted"; id: string }
  | { type: "comment.restored"; id: string }
  | { type: "comment.reacted"; id: string; counts: ReactionCounts }
  | { type: "comment.reported"; id: string }
  | { type: "commentReport.resolved"; id: string; commentId: string; action: CommentReportAction }
  | { type: "reaction.changed"; target: Target; counts: ReactionCounts }
  /** count is absent where the target's kind's locked view hides it. */
  | { type: "favorite.changed"; target: Target; favorited: boolean; count?: number }
  | { type: "ban.saved"; scope: BanScope; ban: CommentBan }
  | { type: "ban.lifted"; scope: BanScope; user: string }
  | { type: "moderation.resolved"; kind: HeldKind; id: string; decision: Decision }
  /** Banned words or IP bans changed. */
  | { type: "rules.changed"; rules: RuleSet }
  /** A version's reader metadata changed: its reader plan reads again. */
  | { type: "reader.changed"; version: string }
  /** entity is the one this write returned, if it returned one. */
  | { type: "entities.changed"; entity?: Entity }
  | { type: "channels.changed"; id?: string }
  | { type: "channel.reposts.changed"; id: string }
  /** The reader's content filters changed: every list reads again. */
  | { type: "contentFilters.changed" }
  | { type: "history.changed" }
  /** The reader hid or unhid these contents: every list reads again. */
  | { type: "hidden.changed"; ids: string[] }
  /** The reader's keys changed (a join, a purchase the host reports): reads of access re-run. */
  | { type: "access.changed" };
