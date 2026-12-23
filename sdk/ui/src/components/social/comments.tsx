import { MoreHorizontalIcon, ThumbsDownIcon, ThumbsUpIcon } from "@hugeicons/core-free-icons";
import { HugeiconsIcon } from "@hugeicons/react";
import { cn } from "cn";
import { createContext, useContext, useEffect, useId, useMemo, useRef, useState, type KeyboardEvent, type ReactNode } from "react";
import type { ContentKitClient } from "../../client/client.js";
import type { BanScope, CommentReportReason, Reaction, Sort } from "../../client/content/types.js";
import { toContentKitError, type ContentKitError } from "../../client/errors.js";
import type { CommentTarget } from "../../client/content/types.js";
import type { BanNotice as BanNoticeData, Comment, CommentBan, CommentStanding, PublicUser } from "../../client/generated/wire.js";
import type { ContentKitUiAppearance } from "../../appearance.js";
import { useMessages } from "../../i18n/context.js";
import { useCanComment, useCommentBans, useCommentReplies, useComments, type UseComments } from "../../react/comments.js";
import { ContentKitContext, useErrorReporter, type ContentKitErrorHandler } from "../../react/context.js";
import { ContentKitUiRoot } from "../../scope.js";
import { Badge } from "#ckui/ui/badge";
import { Button } from "#ckui/ui/button";
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "#ckui/ui/dialog";
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuTrigger } from "#ckui/ui/dropdown-menu";
import { Input } from "#ckui/ui/input";
import { Label } from "#ckui/ui/label";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "#ckui/ui/select";
import { Skeleton } from "#ckui/ui/skeleton";
import { Textarea } from "#ckui/ui/textarea";
import { BanNotice, CommentBanDialog } from "./bans.js";
import { ConfirmDialog, contentError, ErrorLine, RelativeTime, UserAvatar, UserName } from "./parts.js";

/** Visual style of Comments: standard bordered notices/composer (default) or low-noise quiet layout. */
export type CommentsVariant = "default" | "quiet";

export interface CommentsProps {
  /** The commented content item, version or channel. */
  item: CommentTarget;
  /** One language's thread: shown, and joined by new comments. */
  language?: string;
  /** The item's total comment count. Otherwise inferred when the whole thread is loaded. */
  count?: number;
  /** Initial order: newest (default) or best (top). */
  sort?: Sort;
  /** Top-level comments per page. Default 20. */
  pageSize?: number;
  /** Replies per page. Default 10. */
  repliesPageSize?: number;
  /**
   * Asks a signed-out visitor to sign in where the server takes no anonymous
   * comments or reactions (default the provider's). Where it does, they
   * comment under a name and react anonymously.
   */
  onSignIn?: () => void;
  /** A body as the host formats it (links, spoilers); default plain text. Bodies are plain text, never HTML: render them as text. */
  renderBody?: (body: string, comment: Comment) => ReactNode;
  /** A profile URL for an author. */
  userHref?: (user: PublicUser) => string | undefined;
  /** The heading; false hides it. Defaults to Comments with a positive count badge. */
  heading?: ReactNode | false;
  /** Visual variant: "default" or "quiet" (borderless notices, bottom-hairline composer, ghost sort). */
  variant?: CommentsVariant;
  client?: ContentKitClient;
  onError?: ContentKitErrorHandler;
  className?: string;
  appearance?: ContentKitUiAppearance;
}

interface Thread {
  item: CommentTarget;
  client?: ContentKitClient;
  comments: UseComments;
  standing: CommentStanding | null;
  /** undefined: not known yet. */
  signedIn?: boolean;
  /** Runs fn, or asks to sign in where signed-out visitors may not comment or react. */
  gate: (kind: Act, fn: () => void) => void;
  /** false: signed out where the server refuses it, with no sign-in to offer. */
  can: (kind: Act) => boolean;
  /** true when the viewer may reply to comments (matches the top composer's closed/ban/standing checks). */
  canReply: boolean;
  /** The server's longest comment (the standing's); undefined until it loads. */
  maxLength?: number;
  repliesPageSize: number;
  renderBody?: CommentsProps["renderBody"];
  userHref?: CommentsProps["userHref"];
  report: (e: unknown, op: "comment.post" | "comment.edit" | "comment.delete" | "comment.react" | "comment.restore" | "comment.report") => void;
  /** Users banned in each scope the caller holds, with the ban. */
  banned: Map<string, { scope: BanScope; ban: CommentBan }[]>;
  openBan: (user: { id: string; name: string }, ban?: CommentBan) => void;
  liftBan: (user: { id: string; name: string }) => void;
  openReport: (comment: { id: string; author: string }) => void;
  /** A post was refused by a ban: its notice. */
  onBanned: (ban: BanNoticeData) => void;
  /** A write was refused as locked: the standing changed. */
  onLocked: () => void;
  variant: CommentsVariant;
}

type Act = "comment" | "react" | "report";

const ThreadContext = createContext<Thread | null>(null);
const useThread = () => useContext(ThreadContext)!;

const mac = typeof navigator !== "undefined" && /Mac|iP(hone|ad)/.test(navigator.platform);
const TRUNCATE = 300;

const authorName = (c: Comment, anonymous: string, deletedAuthor: string) =>
  c.author?.deleted ? deletedAuthor : c.author?.username ?? c.anon_name ?? anonymous;

/**
 * An item's comment thread: top-level comments a page at a time with
 * one-level replies, tombstones, held and rejected states shown to their
 * author, reactions, edit, delete, ban and rate-limit notices, and a sign-in
 * prompt. Moderators (as the server says) edit, delete and restore any
 * comment; an item's owner and site staff ban commenters.
 */
export function Comments(p: CommentsProps) {
  const m = useMessages();
  const { t } = m;
  const ctx = useContext(ContentKitContext);
  const [sort, setSort] = useState<Sort>(p.sort ?? "newest");
  const comments = useComments(p.item, { sort, language: p.language, pageSize: p.pageSize ?? 20, client: p.client });
  const { standing, reload: reloadStanding } = useCanComment(p.item, { language: p.language, client: p.client });
  const report = useErrorReporter(p.onError);
  const signIn = p.onSignIn ?? ctx?.onSignIn;
  const viewer = ctx?.viewer;
  const signedIn = standing ? !!standing.user_id : viewer ? true : viewer === null ? false : undefined;
  const scopes = useMemo(() => standing?.ban_scopes ?? [], [standing]);
  const ownerBans = useCommentBans({ scope: "owner", pageSize: 100, enabled: scopes.includes("owner"), client: p.client });
  const globalBans = useCommentBans({ scope: "global", pageSize: 100, enabled: scopes.includes("global"), client: p.client });
  const [banning, setBanning] = useState<{ user: { id: string; name: string }; ban?: CommentBan } | null>(null);
  const [lifting, setLifting] = useState<{ id: string; name: string } | null>(null);
  const [reporting, setReporting] = useState<{ id: string; author: string } | null>(null);
  const [refusal, setRefusal] = useState<{ ban: BanNoticeData; standing: CommentStanding | null } | null>(null);
  if (refusal && standing !== refusal.standing) setRefusal(null);
  useEffect(() => {
    setRefusal(null);
  }, [p.item.type, p.item.id, viewer]);

  const banned = useMemo(() => {
    const out = new Map<string, { scope: BanScope; ban: CommentBan }[]>();
    const add = (scope: BanScope, list: CommentBan[]) => {
      for (const ban of list) if (!ban.expired) out.set(ban.user_id, [...(out.get(ban.user_id) ?? []), { scope, ban }]);
    };
    if (scopes.includes("owner")) add("owner", ownerBans.items);
    if (scopes.includes("global")) add("global", globalBans.items);
    return out;
  }, [scopes, ownerBans.items, globalBans.items]);

  const variant = p.variant ?? "default";
  const quiet = variant === "quiet";
  // Signed out where the server refuses it: the standing says for comments; reactions require signing in.
  const mustSignIn = (kind: Act) => signedIn === false && (kind === "comment" ? standing?.anonymous === false : true);
  const ban = standing?.ban ?? refusal?.ban ?? null;
  useEffect(() => {
    const expiresAt = ban?.until ? Date.parse(ban.until) : NaN;
    if (!Number.isFinite(expiresAt)) return;
    const delay = expiresAt - Date.now();
    if (delay <= 0 || delay > 24 * 60 * 60 * 1000) return;
    const timer = setTimeout(() => reloadStanding(), delay + 500);
    return () => clearTimeout(timer);
  }, [ban?.until, reloadStanding]);
  const canWrite = standing ? standing.can_comment : true;
  const canReply = standing?.comments !== "closed" && !ban && (mustSignIn("comment") ? !!signIn : canWrite);
  const thread: Thread = {
    item: p.item,
    client: p.client,
    comments,
    standing,
    signedIn,
    gate: (kind, fn) => (mustSignIn(kind) ? signIn?.() : fn()),
    can: (kind) => !mustSignIn(kind) || !!signIn,
    canReply,
    maxLength: standing?.max_length,
    repliesPageSize: p.repliesPageSize ?? 10,
    renderBody: p.renderBody,
    userHref: p.userHref,
    report: (e, op) => report(e, op),
    banned,
    openBan: (user, ban) => setBanning({ user, ban }),
    liftBan: setLifting,
    openReport: setReporting,
    onBanned: (ban) => {
      setRefusal({ ban, standing });
      reloadStanding();
    },
    onLocked: reloadStanding,
    variant,
  };
  // Standing counts the entire visible thread, even while only page one is
  // loaded. Older servers can infer a total only after the list is complete.
  const count = p.count ?? standing?.count ?? (!comments.loading && !comments.error && !comments.hasMore ? comments.items.length : undefined);
  const heading = p.heading === undefined ? t("comments.title") : p.heading;
  const showCount = p.heading === undefined && count !== undefined && count > 0;
  const showSort = count === undefined ? comments.items.length > 1 || comments.hasMore : count > 1;
  const empty = standing?.comments === "open" && !standing.locked && !ban && count === 0 &&
    !comments.loading && !comments.error && !comments.hasMore && comments.items.length === 0;
  const rootClass = cn(
    "grid w-full leading-normal [&_button]:text-sm [&_button]:leading-normal [&_label]:leading-normal",
    quiet ? "gap-3 text-sm" : "gap-6 text-base",
    p.className,
  );
  const headingClass = quiet ? "flex items-center gap-2 text-[0.9375rem] font-semibold leading-[1.3]" : "flex items-center gap-2 text-xl font-semibold leading-[1.4]";
  const noticeClass = quiet ? "py-1 text-[0.8125rem] text-muted-foreground" : "rounded-lg border border-border p-3 text-muted-foreground";

  if (standing?.comments === "hidden") return null;
  if (standing?.locked)
    return (
      <ContentKitUiRoot appearance={p.appearance} className={rootClass} data-ckui="comments" data-locked="" data-variant={quiet ? "quiet" : undefined}>
        {heading !== false && <h2 className={headingClass}>{p.heading ?? t("comments.title")}</h2>}
        <p className={noticeClass} data-ckui="comments-locked">
          {t("comments.unlock")}
        </p>
      </ContentKitUiRoot>
    );
  return (
    <ThreadContext.Provider value={thread}>
      <ContentKitUiRoot appearance={p.appearance} className={rootClass} data-ckui="comments" data-variant={quiet ? "quiet" : undefined}>
        {(heading !== false || showSort) && (
          <div className={cn("flex flex-wrap items-center justify-between gap-2", quiet ? "min-h-8" : "min-h-10")}>
            {heading !== false && (
              <h2 className={headingClass} aria-label={showCount ? m.plural("comments.count", count!) : undefined}>
                {heading}
                {showCount && (
                  <span
                    data-ckui="comments-count"
                    className={quiet ? "text-[0.8125rem] font-medium text-muted-foreground" : "rounded-full bg-muted px-2.5 py-0.5 text-sm font-medium text-muted-foreground"}
                  >
                    {count!.toLocaleString(m.language)}
                  </span>
                )}
              </h2>
            )}
            {showSort && <Select value={sort} onValueChange={(v) => setSort(v as Sort)}>
              <SelectTrigger size="sm" variant={quiet ? "ghost" : "default"} aria-label={t("comments.sort")} className={quiet ? "ms-auto" : "ms-auto h-10!"}>
                <SelectValue>{(v: string) => t(v === "best" ? "comments.best" : "comments.newest")}</SelectValue>
              </SelectTrigger>
              <SelectContent>
                <SelectItem value="newest">{t("comments.newest")}</SelectItem>
                <SelectItem value="best">{t("comments.best")}</SelectItem>
              </SelectContent>
            </Select>}
          </div>
        )}
        {empty && <p className={quiet ? "py-1 text-[0.8125rem] text-muted-foreground" : "text-muted-foreground"} data-ckui="comments-empty">{t("comments.empty")}</p>}
        {standing?.comments === "closed" ? (
          <p className={noticeClass}>{t("comments.closed")}</p>
        ) : ban ? (
          <BanNotice ban={ban} />
        ) : mustSignIn("comment") ? (
          signIn ? (
            <Button
              variant={quiet ? "ghost" : "outline"}
              size={quiet ? "sm" : "lg"}
              className={
                quiet
                  ? "h-auto justify-self-start px-0 py-1 text-[0.8125rem] font-medium text-muted-foreground hover:bg-transparent hover:text-foreground hover:underline hover:underline-offset-4"
                  : "mb-4 justify-self-start px-5"
              }
              onClick={signIn}
            >
              {t("comments.signIn")}
            </Button>
          ) : (
            <p className={noticeClass}>{t("comments.signIn")}</p>
          )
        ) : !canWrite ? (
          <p className={noticeClass}>{t("comments.locked")}</p>
        ) : (
          <Composer
            placeholder={t("comments.placeholder")}
            submit={t("comments.post")}
            askName={signedIn === false}
            onSubmit={async (body, name) => (await comments.post(body, { anonName: name }), true)}
            operation="comment.post"
          />
        )}
        <CommentList />
        {banning && (
          <CommentBanDialog
            open
            onOpenChange={(o) => !o && setBanning(null)}
            user={banning.user}
            scopes={banning.ban ? [banning.ban.scope === "global" ? "global" : "owner"] : scopes}
            ban={banning.ban}
            client={p.client}
            onError={p.onError}
          />
        )}
        {reporting && (
          <CommentReportDialog
            open
            onOpenChange={(o) => !o && setReporting(null)}
            commentId={reporting.id}
            onSubmit={(reason, details) => comments.report(reporting.id, { reason, details: details || undefined })}
            onError={(e) => report(e, "comment.report")}
          />
        )}
        <ConfirmDialog
          open={!!lifting}
          onOpenChange={(o) => !o && setLifting(null)}
          title={t("bans.liftTitle", { name: lifting?.name ?? "" })}
          description={t("bans.liftBody")}
          confirm={t("bans.lift")}
          onConfirm={() => {
            if (!lifting) return;
            for (const b of banned.get(lifting.id) ?? []) {
              void (b.scope === "global" ? globalBans : ownerBans).lift(lifting.id).catch((e) => report(e, "ban.lift"));
            }
          }}
        />
      </ContentKitUiRoot>
    </ThreadContext.Provider>
  );
}

function CommentList() {
  const { t } = useMessages();
  const { comments, variant } = useThread();
  const quiet = variant === "quiet";
  if (comments.loading && !comments.items.length) {
    return (
      <div className="grid gap-4" aria-busy aria-label={t("comments.loading")}>
        {[0, 1, 2].map((i) => (
          <div key={i} className="flex gap-3">
            <Skeleton className="size-8 rounded-full" />
            <div className="grid flex-1 gap-2">
              <Skeleton className="h-3 w-32" />
              <Skeleton className="h-3 w-full" />
            </div>
          </div>
        ))}
      </div>
    );
  }
  if (comments.error && !comments.items.length) {
    return (
      <div className="grid justify-items-start gap-2" data-ckui="comments-error">
        <ErrorLine>{t("comments.loadFailed")}</ErrorLine>
        <Button size="sm" variant="outline" onClick={comments.reload}>
          {t("common.retry")}
        </Button>
      </div>
    );
  }
  if (!comments.items.length) return null;
  return (
    <>
      <ul className={cn("grid divide-y", quiet ? "divide-border/45" : "divide-border")}>
        {comments.items.map((c) => (
          <li key={c.id} className={cn(quiet ? "py-3.5 first:pt-0" : "py-5 first:pt-0")}>
            <TopLevel comment={c} />
          </li>
        ))}
      </ul>
      {comments.error && <ErrorLine error={comments.error} />}
      {comments.hasMore && (
        <Button variant="outline" className="justify-self-center" disabled={comments.loadingMore} onClick={() => void comments.loadMore()}>
          {comments.loadingMore ? t("comments.loading") : t("comments.loadMore")}
        </Button>
      )}
    </>
  );
}

function TopLevel({ comment }: { comment: Comment }) {
  const { t, plural } = useMessages();
  const thread = useThread();
  const [open, setOpen] = useState(false);
  const [replyTo, setReplyTo] = useState<{ name: string; mention: boolean } | null>(null);
  const replies = useCommentReplies(comment.id, { pageSize: thread.repliesPageSize, enabled: open, client: thread.client });
  // Replies stay one level deep, so answering a reply starts with its
  // author's name to say whom it answers.
  const startReply = (name: string, mention = false) =>
    thread.gate("comment", () => {
      setReplyTo({ name, mention });
      if (comment.reply_count > 0) setOpen(true);
    });
  return (
    <div className="grid gap-2">
      <Row comment={comment} onReply={comment.deleted || comment.moderation || !thread.canReply ? undefined : startReply} />
      {(comment.reply_count > 0 || (open && replies.items.length > 0)) && (
        <Button variant="link" size="xs" className="ms-11 justify-self-start border-0! px-0 focus-visible:underline focus-visible:decoration-2 focus-visible:ring-0!" aria-expanded={open} onClick={() => setOpen(!open)}>
          {open ? t("comments.hideReplies") : plural("comments.showReplies", comment.reply_count)}
        </Button>
      )}
      {open && (
        <ul className="ms-11 grid gap-3 border-s border-border ps-3" aria-busy={replies.loading}>
          {replies.loading && !replies.items.length && <li className="text-muted-foreground">{t("comments.loadingReplies")}</li>}
          {replies.items.map((r) => (
            <li key={r.id}>
              <Row comment={r} onReply={r.deleted || r.moderation || !thread.canReply ? undefined : (name) => startReply(name, true)} />
            </li>
          ))}
          {replies.error && (
            <li>
              <ErrorLine error={replies.error} />
            </li>
          )}
          {replies.hasMore && (
            <li>
              <Button variant="link" size="xs" className="px-0" disabled={replies.loadingMore} onClick={() => void replies.loadMore()}>
                {t("comments.moreReplies")}
              </Button>
            </li>
          )}
        </ul>
      )}
      {replyTo !== null && thread.canReply && (
        <div className="ms-11 grid gap-1">
          <p className="text-xs text-muted-foreground">{t("comments.replyingTo", { name: replyTo.name })}</p>
          <Composer
            key={`${replyTo.name}:${replyTo.mention}`}
            initial={replyTo.mention ? `@${replyTo.name} ` : undefined}
            autoFocus
            placeholder={t("comments.replyPlaceholder")}
            submit={t("comments.reply")}
            askName={thread.signedIn === false}
            onCancel={() => setReplyTo(null)}
            operation="comment.post"
            onSubmit={async (body, name) => {
              await thread.comments.post(body, { replyTo: comment.id, anonName: name });
              setReplyTo(null);
              setOpen(true);
              return true;
            }}
          />
        </div>
      )}
    </div>
  );
}

function Row({ comment: c, onReply }: { comment: Comment; onReply?: (name: string) => void }) {
  const m = useMessages();
  const { t } = m;
  const thread = useThread();
  const { standing } = thread;
  const name = authorName(c, t("comments.anonymous"), t("comments.deletedAuthor"));
  const own = !!standing?.user_id && c.user_id === standing.user_id;
  const canDelete = !c.deleted && (own || !!standing?.moderate);
  const canEdit = canDelete && !c.moderation;
  const canBan = !c.deleted && !!c.user_id && !own && (standing?.ban_scopes.length ?? 0) > 0;
  const canReport = !c.deleted && !c.moderation && !own && thread.can("report");
  const canRestore = c.deleted && !!standing?.moderate && !c.deleted_by_author && (c.restorable ?? true);
  const bans = c.user_id ? thread.banned.get(c.user_id) : undefined;
  const [editing, setEditing] = useState(false);
  const [deleting, setDeleting] = useState(false);
  const [expanded, setExpanded] = useState(false);
  const [error, setError] = useState<ContentKitError | null>(null);
  const act = async (op: "comment.delete" | "comment.react" | "comment.restore", fn: () => Promise<unknown>) => {
    setError(null);
    try {
      await fn();
    } catch (e) {
      const err = toContentKitError(e);
      setError(err);
      thread.report(err, op);
    }
  };
  const react = (v: Reaction) => thread.gate("react", () => void act("comment.react", () => thread.comments.react(c, c.mine === v ? 0 : v)));
  const long = !thread.renderBody && c.body.length > TRUNCATE + 40;
  const body = long && !expanded ? c.body.slice(0, TRUNCATE).trimEnd() + "…" : c.body;

  return (
    <article className="flex gap-3" data-ckui="comment" data-comment={c.id} aria-label={name}>
      <UserAvatar user={c.deleted ? undefined : c.author} name={c.deleted ? "?" : name} />
      <div className="grid min-w-0 flex-1 gap-1">
        <header className="flex flex-wrap items-center gap-x-2 gap-y-0.5">
          {c.deleted ? <span className="text-muted-foreground">{t("comments.anonymous")}</span> : <UserName user={c.author} name={name} href={thread.userHref} />}
          <RelativeTime at={c.created_at} className="text-xs text-muted-foreground" />
          {c.moderation === "held" && <Badge variant="secondary">{t("comments.heldBadge")}</Badge>}
          {c.moderation === "rejected" && <Badge variant="destructive">{t("comments.rejectedBadge")}</Badge>}
          {(canDelete || canBan || canReport || canRestore) && (
            <DropdownMenu>
              <DropdownMenuTrigger render={<Button variant="ghost" size="icon-xs" className="ms-auto" aria-label={t("comments.actions")} />}>
                <HugeiconsIcon icon={MoreHorizontalIcon} strokeWidth={2} />
              </DropdownMenuTrigger>
              <DropdownMenuContent align="end">
                {canEdit && <DropdownMenuItem onClick={() => setEditing(true)}>{t("comments.edit")}</DropdownMenuItem>}
                {canDelete && (
                  <DropdownMenuItem className="text-destructive" onClick={() => setDeleting(true)}>
                    {t("comments.delete")}
                  </DropdownMenuItem>
                )}
                {canReport && (
                  <DropdownMenuItem onClick={() => thread.gate("report", () => thread.openReport({ id: c.id, author: name }))}>
                    {t("comments.report")}
                  </DropdownMenuItem>
                )}
                {canRestore && <DropdownMenuItem onClick={() => void act("comment.restore", () => thread.comments.restore(c.id))}>{t("comments.restore")}</DropdownMenuItem>}
                {canBan && !bans && <DropdownMenuItem onClick={() => thread.openBan({ id: c.user_id!, name })}>{t("comments.ban")}</DropdownMenuItem>}
                {canBan && bans && <DropdownMenuItem onClick={() => thread.liftBan({ id: c.user_id!, name })}>{t("comments.unban")}</DropdownMenuItem>}
              </DropdownMenuContent>
            </DropdownMenu>
          )}
        </header>
        {editing ? (
          <Composer
            autoFocus
            initial={c.body}
            submit={t("common.save")}
            onCancel={() => setEditing(false)}
            operation="comment.edit"
            onSubmit={async (next) => {
              if (next !== c.body) await thread.comments.edit(c.id, next);
              setEditing(false);
              return true;
            }}
          />
        ) : c.deleted ? (
          <p className="text-muted-foreground italic">{t("comments.deleted")}</p>
        ) : (
          <div className={cn("break-words whitespace-pre-wrap", thread.variant === "quiet" ? "max-w-[66ch] text-sm leading-normal" : "leading-[1.6]")}>
            {thread.renderBody ? thread.renderBody(c.body, c) : body}
            {long && (
              <Button variant="link" size="xs" className="ms-1 h-auto px-0" onClick={() => setExpanded(!expanded)}>
                {expanded ? t("comments.showLess") : t("comments.showMore")}
              </Button>
            )}
          </div>
        )}
        {c.moderation === "held" && <p className="text-xs text-muted-foreground">{t("comments.held")}</p>}
        {c.moderation === "rejected" && (
          <p className="text-xs text-destructive">{c.moderation_reason ? t("comments.rejected", { reason: c.moderation_reason }) : t("comments.rejectedNoReason")}</p>
        )}
        {/* 24px buttons with a 40px tall hit area, so the row stays compact. */}
        {!c.deleted && !c.moderation && !editing && (
          <div className="-ms-2 flex flex-wrap items-center gap-1 [&>button]:relative [&>button]:after:absolute [&>button]:after:-inset-y-2.5 [&>button]:after:inset-x-0">
            <Button variant={c.mine === 1 ? "secondary" : "ghost"} size="xs" aria-pressed={c.mine === 1} aria-label={t("comments.like")} disabled={!thread.can("react")} onClick={() => react(1)}>
              <HugeiconsIcon icon={ThumbsUpIcon} strokeWidth={2} />
              <span>{c.likes}</span>
            </Button>
            <Button variant={c.mine === -1 ? "secondary" : "ghost"} size="xs" aria-pressed={c.mine === -1} aria-label={t("comments.dislike")} disabled={!thread.can("react")} onClick={() => react(-1)}>
              <HugeiconsIcon icon={ThumbsDownIcon} strokeWidth={2} />
              <span>{c.dislikes}</span>
            </Button>
            {onReply && (
              <Button variant="ghost" size="xs" onClick={() => onReply(name)}>
                {t("comments.reply")}
              </Button>
            )}
          </div>
        )}
        <ErrorLine error={error} />
      </div>
      <ConfirmDialog
        open={deleting}
        onOpenChange={setDeleting}
        title={t("comments.deleteTitle")}
        description={t("comments.deleteBody")}
        confirm={t("comments.delete")}
        onConfirm={() => void act("comment.delete", () => thread.comments.remove(c.id))}
      />
    </article>
  );
}

interface ComposerProps {
  initial?: string;
  placeholder?: string;
  submit: string;
  /** A signed-out visitor gives a name. */
  askName?: boolean;
  autoFocus?: boolean;
  onCancel?: () => void;
  operation: "comment.post" | "comment.edit";
  /** Resolves true to clear the field. */
  onSubmit: (body: string, name?: string) => Promise<boolean>;
}

function Composer(p: ComposerProps) {
  const m = useMessages();
  const { t } = m;
  const thread = useThread();
  const ids = useId();
  const editing = p.operation === "comment.edit";
  const [body, setBody] = useState(p.initial ?? "");
  const [name, setName] = useState("");
  const [pending, setPending] = useState(false);
  const [invalid, setInvalid] = useState<string | null>(null);
  const [error, setError] = useState<string | null>(null);
  const area = useRef<HTMLTextAreaElement>(null);
  // Opening on a mention or an edit puts the caret after the text.
  useEffect(() => {
    const el = area.current;
    if (p.autoFocus && el) el.setSelectionRange(el.value.length, el.value.length);
  }, [p.autoFocus]);
  const max = thread.maxLength;
  const left = max === undefined ? undefined : max - body.length;

  const send = async () => {
    const text = body.trim();
    if (!text) return setInvalid(t("comments.required"));
    if (p.askName && !name.trim()) return setInvalid(t("comments.nameRequired"));
    setInvalid(null);
    setError(null);
    setPending(true);
    try {
      if (await p.onSubmit(text, p.askName ? name.trim() : undefined)) setBody("");
    } catch (e) {
      const err = toContentKitError(e);
      thread.report(err, p.operation);
      if (err.code === "comment_banned" && err.ban) thread.onBanned(err.ban);
      else if (err.code === "comments_locked") thread.onLocked();
      else if (err.code === "comment_moderated") {
        // Held or rejected since this page loaded: show why and refresh the row.
        setError(contentError(m, err));
        thread.comments.reload();
      }
      else if (err.code === "rate_limited") setError(err.retryAfter ? t("comments.rateLimited", { seconds: err.retryAfter }) : t("comments.rateLimitedSoon"));
      else setError(contentError(m, err));
    } finally {
      setPending(false);
    }
  };
  const onKey = (e: KeyboardEvent<HTMLTextAreaElement>) => {
    if (e.key === "Enter" && (e.metaKey || e.ctrlKey)) {
      e.preventDefault();
      void send();
    } else if (e.key === "Escape" && p.onCancel) p.onCancel();
  };
  return (
    <form
      className="grid gap-2"
      data-ckui="comment-composer"
      onSubmit={(e) => {
        e.preventDefault();
        void send();
      }}
    >
      {p.askName && (
        <div className="grid gap-1.5 sm:max-w-xs">
          <Label htmlFor={`${ids}-name`}>{t("comments.name")}</Label>
          <Input className="text-base leading-normal md:text-base" id={`${ids}-name`} value={name} maxLength={60} placeholder={t("comments.namePlaceholder")} onChange={(e) => setName(e.target.value)} autoComplete="nickname" />
        </div>
      )}
      <Textarea
        className={
          thread.variant === "quiet"
            ? "min-h-10 rounded-none border-0 border-b border-border/65 bg-transparent px-0 py-2 text-sm leading-normal shadow-none focus-visible:rounded-xs focus-visible:border-b-foreground focus-visible:ring-2 focus-visible:ring-ring/60 focus-visible:ring-offset-1 focus-visible:ring-offset-background focus-visible:outline-solid focus-visible:outline-2 focus-visible:outline-transparent dark:bg-transparent md:text-sm"
            : "text-base leading-normal md:text-base"
        }
        ref={area}
        value={body}
        rows={p.initial === undefined ? 2 : 3}
        maxLength={max}
        autoFocus={p.autoFocus}
        placeholder={p.placeholder}
        aria-label={p.placeholder ?? p.submit}
        aria-invalid={!!invalid}
        aria-describedby={`${ids}-hint`}
        disabled={pending}
        onChange={(e) => {
          setBody(e.target.value);
          if (invalid) setInvalid(null);
        }}
        onKeyDown={onKey}
      />
      <div className="flex flex-wrap items-center gap-2">
        <span id={`${ids}-hint`} className="me-auto text-xs text-muted-foreground" aria-live="polite">
          {invalid ? (
            <span className="text-destructive">{invalid}</span>
          ) : left !== undefined && max !== undefined && left <= max * 0.2 ? (
            m.plural("comments.charsLeft", left)
          ) : (
            <span className="pointer-coarse:hidden">{t(editing ? "comments.submitHintSave" : "comments.submitHint", { key: mac ? "⌘" : "Ctrl" })}</span>
          )}
        </span>
        {p.onCancel && (
          <Button type="button" size="sm" variant="ghost" className="comfortable:h-10" onClick={p.onCancel} disabled={pending}>
            {t("common.cancel")}
          </Button>
        )}
        <Button type="submit" size="sm" className="comfortable:h-10" disabled={pending}>
          {pending ? t(editing ? "comments.saving" : "comments.posting") : p.submit}
        </Button>
      </div>
      {error && <ErrorLine>{error}</ErrorLine>}
    </form>
  );
}

const REPORT_REASONS: readonly CommentReportReason[] = ["spam", "harassment", "illegal", "spoilers", "other"];

function CommentReportDialog(p: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  commentId: string;
  onSubmit: (reason: CommentReportReason, details: string) => Promise<unknown>;
  onError: (err: ContentKitError) => void;
}) {
  const m = useMessages();
  const { t } = m;
  const ids = useId();
  const [reason, setReason] = useState<CommentReportReason>("spam");
  const [details, setDetails] = useState("");
  const [pending, setPending] = useState(false);
  const [submitted, setSubmitted] = useState(false);
  const [error, setError] = useState<string | null>(null);

  useEffect(() => {
    if (!p.open) return;
    setReason("spam");
    setDetails("");
    setSubmitted(false);
    setError(null);
  }, [p.open, p.commentId]);

  const submit = async () => {
    setPending(true);
    setError(null);
    try {
      await p.onSubmit(reason, details.trim());
      setSubmitted(true);
    } catch (e) {
      const err = toContentKitError(e);
      p.onError(err);
      setError(err.code === "conflict" ? t("comments.reportAlreadySent") : contentError(m, err));
    } finally {
      setPending(false);
    }
  };

  return (
    <Dialog open={p.open} onOpenChange={p.onOpenChange}>
      <DialogContent data-ckui="comment-report-dialog">
        <DialogHeader>
          <DialogTitle>{t("comments.reportTitle")}</DialogTitle>
          <DialogDescription>{t("comments.reportBody")}</DialogDescription>
        </DialogHeader>
        {submitted ? (
          <>
            <p className="text-sm text-foreground" role="status">
              {t("comments.reportSent")}
            </p>
            <DialogFooter>
              <Button type="button" onClick={() => p.onOpenChange(false)}>
                {t("common.close")}
              </Button>
            </DialogFooter>
          </>
        ) : (
          <form
            className="grid gap-4"
            onSubmit={(e) => {
              e.preventDefault();
              void submit();
            }}
          >
            <div className="grid gap-1.5">
              <Label htmlFor={`${ids}-reason`}>{t("comments.reportReason")}</Label>
              <Select value={reason} onValueChange={(v) => setReason(v as CommentReportReason)}>
                <SelectTrigger id={`${ids}-reason`}>
                  <SelectValue>{(v: string) => t(`comments.reportReason_${v as CommentReportReason}`)}</SelectValue>
                </SelectTrigger>
                <SelectContent>
                  {REPORT_REASONS.map((r) => (
                    <SelectItem key={r} value={r}>
                      {t(`comments.reportReason_${r}`)}
                    </SelectItem>
                  ))}
                </SelectContent>
              </Select>
            </div>
            <div className="grid gap-1.5">
              <Label htmlFor={`${ids}-details`}>{t("comments.reportDetails")}</Label>
              <Textarea
                id={`${ids}-details`}
                rows={3}
                maxLength={500}
                value={details}
                placeholder={t("comments.reportDetailsPlaceholder")}
                onChange={(e) => setDetails(e.target.value)}
              />
            </div>
            {error && <ErrorLine>{error}</ErrorLine>}
            <DialogFooter>
              <Button type="button" variant="ghost" disabled={pending} onClick={() => p.onOpenChange(false)}>
                {t("common.cancel")}
              </Button>
              <Button type="submit" disabled={pending}>
                {pending ? t("comments.reportSubmitting") : t("comments.reportSubmit")}
              </Button>
            </DialogFooter>
          </form>
        )}
      </DialogContent>
    </Dialog>
  );
}
