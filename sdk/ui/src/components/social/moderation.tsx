import { cn } from "cn";
import { useEffect, useId, useLayoutEffect, useMemo, useRef, useState } from "react";
import type { ContentKitClient } from "../../client/client.js";
import type { AdminCommentStatus, CommentReportAction, CommentReportReason, Decision } from "../../client/content/types.js";
import { toContentKitError, type ContentKitError } from "../../client/errors.js";
import type { AdminComment, CommentReport, HeldItem, PublicUser } from "../../client/generated/wire.js";
import { useMessages } from "../../i18n/context.js";
import { useAdminLocation, useFlowClient, useStaffAccess, type AdminLocation, type FlowClientOptions, type StaffAccess } from "../../react/admin.js";
import { useCommentReports, useModerationQueue } from "../../react/comments.js";
import { useErrorReporter, type ContentKitErrorHandler } from "../../react/context.js";
import { keyOf, useContentScope, usePaged } from "../../react/use-resource.js";
import { Badge } from "#ckui/ui/badge";
import { Button } from "#ckui/ui/button";
import { Input } from "#ckui/ui/input";
import { Label } from "#ckui/ui/label";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "#ckui/ui/select";
import { Skeleton } from "#ckui/ui/skeleton";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "#ckui/ui/tabs";
import { AdminRoot, NoAccess, Pager, Rows, pageOf, useConfirm, useGuarded, type AdminFlowProps, type AdminRouteProps } from "../admin/shell.js";
import { PageHeading } from "../page-heading.js";
import { CommentBanDialog, CommentBans } from "./bans.js";
import { BannedWords, IPBans } from "./rules.js";
import { ContentTarget, contentError, ErrorLine, RelativeTime, useContentTitles, UserAvatar, UserName } from "./parts.js";
import { moderationRules } from "../../locales/admin/en.js";

// The admin namespaces this module shows, as English defaults.
const WORDS = { ...moderationRules };

export type ModerationSection = "comments" | "reports" | "queue" | "bans" | "words" | "ips";

export interface CommentModerationProps extends AdminFlowProps, AdminRouteProps {
  /** Content kinds offered as a filter of the comment list: codes, or codes with labels. */
  contentKinds?: readonly (string | { value: string; label: string })[];
  /** A link to a commented item. */
  itemHref?: (item: { kind: string; id: string }) => string | undefined;
  userHref?: (user: PublicUser) => string | undefined;
  /** The sections, in order; the first is at basePath, the others at basePath/{section}. Default all. */
  sections?: readonly ModerationSection[];
  pageSize?: number;
}

const ALL_SECTIONS: readonly ModerationSection[] = ["comments", "reports", "queue", "bans", "words", "ips"];

/** Which moderation sections the caller may use: every comment, the review queue, the site's bans, banned words and IP bans. */
export function useCommentModerationAccess(o: FlowClientOptions = {}): StaffAccess<ModerationSection> {
  return useStaffAccess(ALL_SECTIONS, o);
}

/**
 * Staff: every comment (deleted, held and rejected ones with their text) to
 * delete, restore or ban its author, by content kind or author; the review
 * queue of held comments and content to approve or reject; the site's
 * comment bans; and the rules every comment and answer meets (banned words,
 * IP bans). Sections, filters and pages live in the URL under basePath;
 * the caller sees only the sections its permissions allow.
 */
export function CommentModeration({ client: own, baseUrl, auth, guard, appearance, className, language, messages, sections = ALL_SECTIONS, ...p }: CommentModerationProps) {
  const client = useFlowClient({ client: own, baseUrl, auth });
  return (
    <AdminRoot flow="comment-moderation" appearance={appearance} className={className} language={language} messages={messages} guard={guard}>
      <Moderation {...p} client={client} sections={sections} />
    </AdminRoot>
  );
}

type Rest = Omit<CommentModerationProps, "client" | "baseUrl" | "auth" | "guard" | "appearance" | "className" | "language" | "messages" | "sections" | "basePath" | "navigation"> & {
  client: ContentKitClient;
};

function Moderation({ sections, basePath, navigation, ...p }: Rest & { sections: readonly ModerationSection[]; basePath?: string; navigation?: CommentModerationProps["navigation"] }) {
  const { t } = useMessages(WORDS);
  const loc = useAdminLocation(basePath, navigation);
  const access = useCommentModerationAccess({ client: p.client });
  const allowed = sections.filter((s) => access.allowed[s]);
  const label: Record<ModerationSection, string> = {
    comments: t("moderation.all"),
    reports: t("moderation.reports"),
    queue: t("moderation.queue"),
    bans: t("moderation.bans"),
    words: t("moderationRules.words"),
    ips: t("moderationRules.ips"),
  };
  const title = <PageHeading className="text-xl font-semibold tracking-tight">{t("moderation.title")}</PageHeading>;
  if (access.loading)
    return (
      <>
        {title}
        <Rows />
      </>
    );
  if (!allowed.length)
    return (
      <>
        {title}
        <NoAccess>{t("moderation.noAccess")}</NoAccess>
      </>
    );
  const viewOf = (s: ModerationSection) => (s === sections[0] ? "" : s);
  const asked = (loc.view || sections[0]) as ModerationSection;
  const section = allowed.includes(asked) ? asked : allowed[0]!;
  const view = viewOf(section);
  return (
    <>
      {title}
      <Tabs value={section} onValueChange={(v) => loc.go(viewOf(v as ModerationSection))}>
        {allowed.length > 1 && (
          <TabsList className="flex-wrap group-data-horizontal/tabs:h-auto">
            {allowed.map((s) => (
              <TabsTrigger key={s} value={s} className="h-7.5">
                {label[s]}
              </TabsTrigger>
            ))}
          </TabsList>
        )}
        <TabsContent value={section} className="pt-3">
          {section === "comments" && <AllComments {...p} loc={loc} view={view} canBan={allowed.includes("bans")} />}
          {section === "reports" && (
            <ReportsQueue
              {...p}
              onFilterAuthor={allowed.includes("comments") ? (id) => loc.go(viewOf("comments"), { author: id }) : undefined}
              canBan={allowed.includes("bans")}
            />
          )}
          {section === "queue" && (
            <Queue
              {...p}
              onFilterAuthor={allowed.includes("comments") ? (id) => loc.go(viewOf("comments"), { author: id }) : undefined}
              canBan={allowed.includes("bans")}
            />
          )}
          {section === "bans" && (
            <CommentBans
              scope="global"
              pageSize={p.pageSize}
              page={pageOf(loc.query)}
              onPageChange={(n) => loc.go(view, { page: n > 1 ? n : undefined })}
              userHref={p.userHref}
              client={p.client}
              onError={p.onError}
            />
          )}
          {section === "words" && <BannedWords client={p.client} onError={p.onError} />}
          {section === "ips" && <IPBans client={p.client} onError={p.onError} />}
        </TabsContent>
      </Tabs>
    </>
  );
}

type SectionProps = Rest & { loc: AdminLocation; view: string };

function status(c: AdminComment): "deleted" | "held" | "rejected" | "published" {
  if (c.deleted) return "deleted";
  return c.moderation === "held" ? "held" : c.moderation === "rejected" ? "rejected" : "published";
}

const UUID_RE = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;
const USER_ID_RE = /^(?:u|usr|user)[_-][a-zA-Z0-9_-]+$/i;
const DELETED_ACCOUNT_NAME = "<deleted>";
const isDeletedAccountName = (name?: string | null) => name?.trim().toLowerCase() === DELETED_ACCOUNT_NAME;
const isDeletedAccountRow = (userId?: string | null, anonName?: string | null) => !userId && isDeletedAccountName(anonName);

export type AuthorFilterMatch =
  | { kind: "user"; value: string }
  | { kind: "anon"; value: string }
  | { kind: "unmatched"; value: string };

/** Resolves a typed username, guest name, or user id against visible comments. */
export function resolveAuthorTarget(
  input: string,
  items: readonly Pick<AdminComment, "user_id" | "anon_name" | "author">[],
): AuthorFilterMatch | null {
  const trimmed = input.trim();
  if (!trimmed) return null;
  const lower = trimmed.toLowerCase();
  const byId = items.find((c) => c.user_id && c.user_id === trimmed);
  if (byId?.user_id) return { kind: "user", value: byId.user_id };
  const byUsername = items.find((c) => c.user_id && c.author?.username?.toLowerCase() === lower);
  if (byUsername?.user_id) return { kind: "user", value: byUsername.user_id };
  if (lower !== DELETED_ACCOUNT_NAME) {
    const byAnon = items.find((c) => !c.user_id && !isDeletedAccountName(c.anon_name) && c.anon_name?.toLowerCase() === lower);
    if (byAnon?.anon_name) return { kind: "anon", value: byAnon.anon_name };
  }
  if (UUID_RE.test(trimmed) || USER_ID_RE.test(trimmed)) return { kind: "user", value: trimmed };
  return { kind: "unmatched", value: trimmed };
}

function formatUserId(id: string): string {
  return id.length > 18 ? `${id.slice(0, 8)}…${id.slice(-4)}` : id;
}

function CopyableUserId({ id }: { id: string }) {
  const { t } = useMessages(WORDS);
  const [copied, setCopied] = useState(false);
  useEffect(() => {
    if (!copied) return;
    const timer = setTimeout(() => setCopied(false), 1500);
    return () => clearTimeout(timer);
  }, [copied]);
  return (
    <button
      type="button"
      data-ckui="author-id"
      title={`${t("moderation.copyId")}: ${id}`}
      aria-label={`${t("moderation.copyId")}: ${id}`}
      className="inline-flex shrink-0 items-center whitespace-nowrap rounded bg-muted px-1.5 py-0.5 font-mono text-[11px] text-muted-foreground transition-colors hover:text-foreground"
      onClick={() => {
        void navigator.clipboard?.writeText(id).then(() => setCopied(true), () => {});
      }}
    >
      {copied ? t("moderation.copiedId") : formatUserId(id)}
    </button>
  );
}

const COMMENT_PAGE_SIZES = [25, 50, 100] as const;
const ADMIN_COMMENT_STATUSES: readonly AdminCommentStatus[] = ["published", "held", "rejected", "deleted"];

function AllComments({ loc, view, client, canBan = true, ...p }: SectionProps & { canBan?: boolean }) {
  const m = useMessages(WORDS);
  const { t } = m;
  const ids = useId();
  const kinds = useMemo(() => (p.contentKinds ?? []).map((k) => (typeof k === "string" ? { value: k, label: k } : k)), [p.contentKinds]);
  const kind = loc.query.get("kind") ?? "";
  const author = loc.query.get("author") ?? "";
  const rawAnon = loc.query.get("anon") ?? "";
  const anon = isDeletedAccountName(rawAnon) ? "" : rawAnon;
  const rawStatus = loc.query.get("status") ?? "";
  const statusFilter: AdminCommentStatus | "" = ADMIN_COMMENT_STATUSES.includes(rawStatus as AdminCommentStatus) ? (rawStatus as AdminCommentStatus) : "";
  const queryText = loc.query.get("q") ?? "";
  const targetId = loc.query.get("target") ?? "";
  const page = pageOf(loc.query);
  const defaultSize = p.pageSize ?? 25;
  const sizeParam = Number(loc.query.get("size"));
  const size = COMMENT_PAGE_SIZES.find((n) => n === sizeParam) ?? defaultSize;
  const currentQuery = { kind, author, anon, status: statusFilter, q: queryText, target: targetId, size: size !== defaultSize ? size : undefined };
  const filter = (next: { kind?: string; author?: string; anon?: string; status?: string; q?: string; target?: string; size?: number; page?: number }) =>
    loc.go(view, { ...currentQuery, ...next });
  const activeFilterValue = author || anon;
  const [authorInput, setAuthorInput] = useState(activeFilterValue);
  const [searchInput, setSearchInput] = useState(queryText);
  const [targetInput, setTargetInput] = useState(targetId);
  const [authorUnmatched, setAuthorUnmatched] = useState<string | null>(null);
  useEffect(() => {
    setAuthorInput(activeFilterValue);
    setAuthorUnmatched(null);
  }, [activeFilterValue]);
  useEffect(() => setSearchInput(queryText), [queryText]);
  useEffect(() => setTargetInput(targetId), [targetId]);
  const { store, scope } = useContentScope(client);
  const list = usePaged(store, keyOf("admin-comments-page", scope, kind, targetId, author, anon, statusFilter, queryText, size), { type: "admin-comments" }, page, size, (q, signal) =>
    client.comments.adminList({ ...q, contentKind: kind || undefined, contentId: targetId || undefined, author: author || undefined, anonName: anon || undefined, status: statusFilter || undefined, q: queryText || undefined }, signal),
  );
  const titles = useContentTitles(client, list.items.map((c) => c.content_id));
  const report = useErrorReporter(p.onError);
  const guarded = useGuarded();
  const { confirm, dialog } = useConfirm();
  const [error, setError] = useState<ContentKitError | null>(null);
  const [bulkPending, setBulkPending] = useState(false);
  const [banning, setBanning] = useState<{ id: string; name: string } | null>(null);
  const [selected, setSelected] = useState<ReadonlySet<string>>(new Set());
  useEffect(() => setSelected(new Set()), [kind, targetId, author, anon, statusFilter, queryText, page, size]);
  const act = (op: "comment.delete" | "comment.restore", fn: () => Promise<unknown>) => {
    setError(null);
    guarded(fn).catch((e) => {
      const err = toContentKitError(e);
      setError(err);
      report(err, op);
    });
  };
  const byName = author ? (list.items.find((c) => c.user_id === author)?.author?.username ?? author) : anon;
  const visibleUndeleted = useMemo(() => list.items.filter((c) => !c.deleted), [list.items]);
  const chosenUndeleted = useMemo(() => visibleUndeleted.filter((c) => selected.has(c.id)), [visibleUndeleted, selected]);
  const allSelectableChosen = visibleUndeleted.length > 0 && chosenUndeleted.length === visibleUndeleted.length;
  const toggleSelected = (id: string, on: boolean) =>
    setSelected((cur) => {
      const next = new Set(cur);
      if (on) next.add(id);
      else next.delete(id);
      return next;
    });
  const deleteBatch = async (targets: readonly AdminComment[], title: string, description: string) => {
    if (!targets.length) return;
    const ok = await confirm({ title, description, confirm: t("moderation.delete") });
    if (!ok) return;
    setError(null);
    setBulkPending(true);
    try {
      await guarded(async () => {
        for (let i = 0; i < targets.length; i += 4) {
          await Promise.all(targets.slice(i, i + 4).map((c) => client.comments.delete(c.id)));
        }
      });
      setSelected(new Set());
    } catch (e) {
      const err = toContentKitError(e);
      setError(err);
      report(err, "comment.delete");
    } finally {
      setBulkPending(false);
    }
  };
  const deleteVisible = () => {
    if (!author) return;
    return deleteBatch(
      visibleUndeleted,
      m.plural("moderation.deleteVisibleTitle", visibleUndeleted.length),
      t("moderation.deleteVisibleBody", { name: byName || author }),
    );
  };
  const deleteSelected = () =>
    deleteBatch(
      chosenUndeleted,
      m.plural("moderation.deleteSelectedTitle", chosenUndeleted.length),
      t("moderation.deleteSelectedBody"),
    );
  return (
    <div className="grid gap-3">
      <div className="grid gap-1.5">
        <div className="flex flex-wrap items-end gap-2">
          {kinds.length > 0 && (
            <Select value={kind} onValueChange={(v) => filter({ kind: String(v ?? ""), page: undefined })}>
              <SelectTrigger size="sm" aria-label={t("moderation.kind")}>
                <SelectValue>{(v: string) => (v ? (kinds.find((k) => k.value === v)?.label ?? v) : t("moderation.allKinds"))}</SelectValue>
              </SelectTrigger>
              <SelectContent>
                <SelectItem value="">{t("moderation.allKinds")}</SelectItem>
                {kinds.map((k) => (
                  <SelectItem key={k.value} value={k.value}>
                    {k.label}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
          )}
          <Select value={statusFilter} onValueChange={(v) => filter({ status: String(v ?? ""), page: undefined })}>
            <SelectTrigger size="sm" aria-label={t("moderation.statusFilter")}>
              <SelectValue>{(v: string) => (v ? t(`moderation.${v as AdminCommentStatus}`) : t("moderation.allStatuses"))}</SelectValue>
            </SelectTrigger>
            <SelectContent>
              <SelectItem value="">{t("moderation.allStatuses")}</SelectItem>
              {ADMIN_COMMENT_STATUSES.map((st) => (
                <SelectItem key={st} value={st}>
                  {t(`moderation.${st}`)}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
          <form
            className="flex min-w-[min(100%,24rem)] flex-1 flex-wrap items-end gap-2"
            onSubmit={(e) => {
              e.preventDefault();
              filter({ q: searchInput.trim(), target: targetInput.trim(), page: undefined });
            }}
          >
            <div className="grid min-w-40 flex-1 gap-1">
              <Label htmlFor={`${ids}-search`} className="sr-only">
                {t("moderation.searchLabel")}
              </Label>
              <Input
                id={`${ids}-search`}
                type="search"
                className="h-8"
                value={searchInput}
                placeholder={t("moderation.searchPlaceholder")}
                onChange={(e) => setSearchInput(e.target.value)}
              />
            </div>
            <div className="grid w-40 gap-1">
              <Label htmlFor={`${ids}-target`} className="sr-only">
                {t("moderation.targetFilter")}
              </Label>
              <Input
                id={`${ids}-target`}
                className="h-8"
                value={targetInput}
                placeholder={t("moderation.targetPlaceholder")}
                onChange={(e) => setTargetInput(e.target.value)}
              />
            </div>
            <Button type="submit" size="sm" variant="outline">
              {t("moderation.filter")}
            </Button>
          </form>
          <form
            className="flex min-w-56 flex-1 items-end gap-2"
            onSubmit={(e) => {
              e.preventDefault();
              const resolved = resolveAuthorTarget(authorInput, list.items);
              if (!resolved) {
                setAuthorUnmatched(null);
                filter({ author: "", anon: "", page: undefined });
                return;
              }
              if (resolved.kind === "user") {
                setAuthorUnmatched(null);
                filter({ author: resolved.value, anon: "", page: undefined });
                return;
              }
              if (resolved.kind === "anon") {
                setAuthorUnmatched(null);
                filter({ author: "", anon: resolved.value, page: undefined });
                return;
              }
              setAuthorUnmatched(resolved.value);
            }}
          >
            <div className="grid flex-1 gap-1">
              <Label htmlFor={`${ids}-author`} className="sr-only">
                {t("moderation.author")}
              </Label>
              <Input
                id={`${ids}-author`}
                className="h-8"
                aria-describedby={`${ids}-author-hint`}
                value={authorInput}
                placeholder={t("moderation.authorPlaceholder")}
                onChange={(e) => {
                  setAuthorInput(e.target.value);
                  if (authorUnmatched) setAuthorUnmatched(null);
                }}
              />
            </div>
            <Button type="submit" size="sm" variant="outline">
              {t("moderation.filter")}
            </Button>
          </form>
        </div>
        <p id={`${ids}-author-hint`} className="text-xs text-muted-foreground">
          {t("moderation.authorHint")}
        </p>
        {authorUnmatched && (
          <div role="alert" className="flex flex-wrap items-center gap-2 rounded-md border border-destructive/40 bg-destructive/5 px-3 py-2 text-xs text-destructive" data-ckui="author-filter-error">
            <span className="min-w-0 flex-1">{t("moderation.authorNotFound", { name: authorUnmatched })}</span>
            {!isDeletedAccountName(authorUnmatched) && (
              <Button
                type="button"
                size="xs"
                variant="outline"
                onClick={() => {
                  const name = authorUnmatched;
                  setAuthorUnmatched(null);
                  filter({ author: "", anon: name, page: undefined });
                }}
              >
                {t("moderation.searchGuest", { name: authorUnmatched })}
              </Button>
            )}
          </div>
        )}
      </div>
      {(author || anon) && (
        <div className="flex flex-wrap items-center gap-2 rounded-md border border-border bg-muted/30 px-3 py-2" data-ckui="author-filter">
          <span className="font-medium">
            {author ? t("moderation.byAuthor", { name: byName }) : t("moderation.byGuestName", { name: anon })}
          </span>
          {anon && <Badge variant="secondary">{t("moderation.guest")}</Badge>}
          {author && byName !== author && <CopyableUserId id={author} />}
          <div className="ms-auto flex flex-wrap items-center gap-1.5">
            {author && visibleUndeleted.length > 0 && (
              <Button size="sm" variant="destructive" disabled={bulkPending} onClick={() => void deleteVisible()} data-ckui="delete-visible">
                {t("moderation.deleteVisible", { count: visibleUndeleted.length })}
              </Button>
            )}
            {canBan && author && (
              <Button size="sm" variant="outline" onClick={() => setBanning({ id: author, name: byName })}>
                {t("comments.ban")}
              </Button>
            )}
            <Button size="sm" variant="ghost" onClick={() => filter({ author: "", anon: "", page: undefined })}>
              {t("moderation.clearAuthor")}
            </Button>
          </div>
        </div>
      )}
      {visibleUndeleted.length > 0 && (
        <div className="flex flex-wrap items-center gap-2 rounded-md border border-border bg-muted/30 px-3 py-1.5 text-xs" data-ckui="comments-bulk-bar">
          <label className="inline-flex items-center gap-2 text-muted-foreground">
            <input
              type="checkbox"
              className="size-4 shrink-0 accent-primary"
              checked={allSelectableChosen}
              ref={(el) => {
                if (el) el.indeterminate = chosenUndeleted.length > 0 && !allSelectableChosen;
              }}
              aria-label={t("moderation.selectPage")}
              onChange={(e) => setSelected(e.target.checked ? new Set(visibleUndeleted.map((c) => c.id)) : new Set())}
            />
            <span>{chosenUndeleted.length > 0 ? t("moderation.selected", { count: chosenUndeleted.length }) : t("moderation.selectPage")}</span>
          </label>
          {chosenUndeleted.length > 0 && (
            <div className="ms-auto flex flex-wrap items-center gap-1.5">
              <Button size="xs" variant="destructive" disabled={bulkPending} onClick={() => void deleteSelected()} data-ckui="delete-selected">
                {t("moderation.deleteSelected", { count: chosenUndeleted.length })}
              </Button>
              <Button size="xs" variant="ghost" disabled={bulkPending} onClick={() => setSelected(new Set())}>
                {t("moderation.clearSelection")}
              </Button>
            </div>
          )}
        </div>
      )}
      <ErrorLine error={error} />
      <Listing loading={list.loading} error={list.error} empty={t("moderation.empty")} count={list.items.length} reload={list.reload}>
        {list.items.map((c) => {
          const isDeletedAccount = isDeletedAccountRow(c.user_id, c.anon_name);
          const isGuest = !c.user_id && !isDeletedAccount;
          const canRestore = c.deleted && !c.deleted_by_author && (c.restorable ?? true);
          const name = c.author?.username ?? c.anon_name ?? c.user_id ?? t("comments.anonymous");
          const s = status(c);
          const href = p.itemHref?.({ kind: c.content_kind, id: c.content_id });
          return (
            <li key={c.id} className="grid gap-2 p-3 has-checked:bg-muted/30" data-ckui="admin-comment" data-status={s}>
              <div className="flex flex-wrap items-center gap-x-2 gap-y-1">
                {!c.deleted && (
                  <input
                    type="checkbox"
                    className="size-4 shrink-0 accent-primary"
                    checked={selected.has(c.id)}
                    aria-label={t("moderation.selectComment", { name })}
                    onChange={(e) => toggleSelected(c.id, e.target.checked)}
                  />
                )}
                <UserAvatar user={c.author} name={name} size="sm" />
                <UserName user={c.author} name={name} href={p.userHref} />
                {isDeletedAccount ? (
                  <Badge variant="secondary" data-ckui="deleted-account-badge">{t("moderation.deletedAccount")}</Badge>
                ) : isGuest ? (
                  <Badge variant="secondary" data-ckui="guest-badge">{t("moderation.guest")}</Badge>
                ) : (
                  c.user_id && c.user_id !== name && <CopyableUserId id={c.user_id} />
                )}
                <RelativeTime at={c.created_at} className="text-xs text-muted-foreground" />
                <Badge variant={s === "published" ? "outline" : s === "held" ? "secondary" : "destructive"}>{t(`moderation.${s}`)}</Badge>
                {c.reply_to_id && <Badge variant="outline">{t("moderation.reply")}</Badge>}
                <span className="text-xs text-muted-foreground">
                  {t("moderation.on")} <ContentTarget kind={c.content_kind} id={c.content_id} title={titles[c.content_id]} href={href} />
                </span>
              </div>
              <ExpandableBody body={c.body} clamp="line-clamp-4" className={cn(c.deleted && "text-muted-foreground line-through")} />
              {c.deleted && (
                <p className="text-xs text-muted-foreground" data-ckui="comment-delete-audit">
                  {c.deleted_by_author
                    ? t("moderation.deletedByAuthor")
                    : c.deleted_by
                      ? t("moderation.removedByModeratorActor", { actor: c.deleted_by })
                      : t("moderation.removedByModerator")}
                </p>
              )}
              {!c.deleted && c.restored_by && (
                <p className="text-xs text-muted-foreground" data-ckui="comment-restore-audit">
                  {t("moderation.restoredByModerator", { actor: c.restored_by })}
                </p>
              )}
              {c.moderation_reason && <p className="text-xs text-muted-foreground">{t("moderation.heldBecause", { reason: c.moderation_reason })}</p>}
              <div className="flex flex-wrap gap-2">
                {c.deleted ? (
                  canRestore && (
                    <Button size="sm" variant="outline" onClick={() => act("comment.restore", () => client.comments.restore(c.id))}>
                      {t("moderation.restore")}
                    </Button>
                  )
                ) : (
                  <Button size="sm" variant="destructive" onClick={() => act("comment.delete", () => client.comments.delete(c.id))}>
                    {t("moderation.delete")}
                  </Button>
                )}
                {c.user_id && c.user_id !== author && (
                  <Button size="sm" variant="ghost" onClick={() => filter({ author: c.user_id!, anon: "", page: undefined })}>
                    {t("moderation.theirComments")}
                  </Button>
                )}
                {isGuest && c.anon_name && c.anon_name.toLowerCase() !== anon.toLowerCase() && (
                  <Button size="sm" variant="ghost" onClick={() => filter({ author: "", anon: c.anon_name!, page: undefined })}>
                    {t("moderation.theirComments")}
                  </Button>
                )}
                {canBan && c.user_id && (
                  <Button size="sm" variant="ghost" onClick={() => setBanning({ id: c.user_id!, name })}>
                    {t("comments.ban")}
                  </Button>
                )}
              </div>
            </li>
          );
        })}
      </Listing>
      <Pager
        page={page}
        hasNext={list.hasNext}
        disabled={list.loading}
        pageSize={size}
        pageSizes={COMMENT_PAGE_SIZES}
        onPageSize={(n) => filter({ size: n !== defaultSize ? n : undefined, page: undefined })}
        onPage={(n) => filter({ page: n > 1 ? n : undefined })}
      />
      {banning && <CommentBanDialog open onOpenChange={(o) => !o && setBanning(null)} user={banning} scopes={["global"]} client={client} onError={p.onError} />}
      {dialog}
    </div>
  );
}

function Queue({ onFilterAuthor, canBan = true, ...p }: Rest & { onFilterAuthor?: (id: string) => void; canBan?: boolean }) {
  const m = useMessages(WORDS);
  const { t } = m;
  const queue = useModerationQueue({ kind: "comment", pageSize: p.pageSize, client: p.client });
  const titles = useContentTitles(p.client, queue.items.map((it) => it.ref.content_id));
  const [banning, setBanning] = useState<{ id: string; name: string } | null>(null);
  return (
    <div className="grid gap-3">
      <Listing loading={queue.loading || queue.loadingMore} error={queue.error} empty={t("moderation.queueEmpty")} count={queue.items.length} reload={queue.items.length && queue.hasMore ? () => void queue.loadMore() : queue.reload}>
        {queue.items.map((it) => (
          <HeldRow
            key={it.id}
            item={it}
            title={titles[it.ref.content_id]}
            itemHref={p.itemHref}
            userHref={p.userHref}
            onResolve={queue.resolve}
            reload={queue.reload}
            onError={p.onError}
            onFilterAuthor={onFilterAuthor}
            onBan={canBan ? setBanning : undefined}
          />
        ))}
      </Listing>
      {queue.hasMore && !queue.error && (
        <Button variant="outline" className="justify-self-center" disabled={queue.loadingMore} onClick={() => void queue.loadMore()}>
          {t("moderation.loadMore")}
        </Button>
      )}
      {banning && <CommentBanDialog open onOpenChange={(o) => !o && setBanning(null)} user={banning} scopes={["global"]} client={p.client} onError={p.onError} />}
    </div>
  );
}

function HeldRow(p: {
  item: HeldItem;
  title?: string;
  itemHref?: Rest["itemHref"];
  userHref?: Rest["userHref"];
  onResolve: (item: HeldItem, d: Decision, reason?: string) => Promise<void>;
  reload: () => void;
  onError?: ContentKitErrorHandler;
  onFilterAuthor?: (id: string) => void;
  onBan?: (user: { id: string; name: string }) => void;
}) {
  const m = useMessages(WORDS);
  const { t } = m;
  const report = useErrorReporter(p.onError);
  const guarded = useGuarded();
  const { item: it } = p;
  const [rejecting, setRejecting] = useState(false);
  const [reason, setReason] = useState("");
  const [pending, setPending] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const name = it.author?.username ?? it.anon_name ?? it.author_id ?? t("comments.anonymous");
  const href = p.itemHref?.({ kind: it.ref.content_kind, id: it.ref.content_id });
  const resolve = async (d: Decision) => {
    setPending(true);
    setError(null);
    try {
      await guarded(() => p.onResolve(it, d, d === "reject" ? reason.trim() || undefined : undefined));
    } catch (e) {
      const err = toContentKitError(e);
      report(err, "moderation.resolve");
      // A stale revision: the text changed since it was listed.
      if (err.code === "not_found" || err.code === "conflict") {
        setError(t("moderation.stale"));
        p.reload();
      } else setError(contentError(m, err));
    } finally {
      setPending(false);
    }
  };
  return (
    <li className="grid gap-2 p-3" data-ckui="held-item">
      <div className="flex flex-wrap items-center gap-x-2 gap-y-1">
        <UserAvatar user={it.author} name={name} size="sm" />
        <UserName user={it.author} name={name} href={p.userHref} />
        {!it.author_id ? (
          isDeletedAccountRow(it.author_id, it.anon_name) ? (
            <Badge variant="secondary" data-ckui="deleted-account-badge">{t("moderation.deletedAccount")}</Badge>
          ) : (
            <Badge variant="secondary" data-ckui="guest-badge">{t("moderation.guest")}</Badge>
          )
        ) : (
          it.author_id !== name && <CopyableUserId id={it.author_id} />
        )}
        <RelativeTime at={it.held_at} className="text-xs text-muted-foreground" />
        {href && (
          <a className="text-xs text-muted-foreground hover:underline" href={href}>
            {t("moderation.on")} {p.title || `${it.ref.content_kind}/${it.ref.content_id}`}
          </a>
        )}
      </div>
      {it.title && <p className="font-medium">{it.title}</p>}
      <ExpandableBody body={it.body} clamp="line-clamp-6" />
      {(it.reason || it.error) && <p className="text-xs text-muted-foreground">{t("moderation.heldBecause", { reason: it.reason || it.error || "" })}</p>}
      {rejecting && (
        <Input value={reason} maxLength={500} placeholder={t("moderation.rejectReason")} aria-label={t("moderation.rejectReason")} onChange={(e) => setReason(e.target.value)} autoFocus />
      )}
      <div className="flex flex-wrap gap-2">
        <Button size="sm" disabled={pending} onClick={() => void resolve("approve")}>
          {t("moderation.approve")}
        </Button>
        <Button size="sm" variant="destructive" disabled={pending} onClick={() => (rejecting ? void resolve("reject") : setRejecting(true))}>
          {t("moderation.reject")}
        </Button>
        {rejecting && (
          <Button size="sm" variant="ghost" onClick={() => setRejecting(false)}>
            {t("common.cancel")}
          </Button>
        )}
        {it.author_id && p.onFilterAuthor && (
          <Button size="sm" variant="ghost" onClick={() => p.onFilterAuthor!(it.author_id!)}>
            {t("moderation.theirComments")}
          </Button>
        )}
        {it.author_id && p.onBan && (
          <Button size="sm" variant="ghost" onClick={() => p.onBan!({ id: it.author_id!, name })}>
            {t("comments.ban")}
          </Button>
        )}
      </div>
      {error && <ErrorLine>{error}</ErrorLine>}
    </li>
  );
}

function Listing(p: { loading: boolean; error?: ContentKitError; empty: string; count: number; reload: () => void; children: React.ReactNode }) {
  const m = useMessages(WORDS);
  const { t } = m;
  if (p.loading && !p.count) {
    return (
      <div className="grid gap-3" aria-busy>
        <Skeleton className="h-16 w-full" />
        <Skeleton className="h-16 w-full" />
      </div>
    );
  }
  if (p.error && !p.count) {
    return (
      <div className="grid justify-items-start gap-2">
        <ErrorLine>{p.error.code === "forbidden" || p.error.code === "unauthorized" ? contentError(m, p.error) : t("moderation.loadFailed")}</ErrorLine>
        <Button size="sm" variant="outline" onClick={p.reload}>
          {t("common.retry")}
        </Button>
      </div>
    );
  }
  if (!p.count) return <p className="text-muted-foreground">{p.empty}</p>;
  return <>
    <ul className="grid divide-y divide-border rounded-lg border border-border">{p.children}</ul>
    {p.error && <div className="grid justify-items-center gap-2">
      <ErrorLine error={p.error} />
      <Button size="sm" variant="outline" disabled={p.loading} onClick={p.reload}>
        {t("common.retry")}
      </Button>
    </div>}
  </>;
}

function ReportsQueue({ onFilterAuthor, canBan = true, ...p }: Rest & { onFilterAuthor?: (id: string) => void; canBan?: boolean }) {
  const { t } = useMessages(WORDS);
  const reports = useCommentReports({ status: "open", pageSize: p.pageSize, client: p.client });
  const titles = useContentTitles(p.client, reports.items.map((it) => it.ref.content_id));
  const [banning, setBanning] = useState<{ id: string; name: string } | null>(null);
  return (
    <div className="grid gap-3">
      <Listing
        loading={reports.loading || reports.loadingMore}
        error={reports.error}
        empty={t("moderation.reportsEmpty")}
        count={reports.items.length}
        reload={reports.items.length && reports.hasMore ? () => void reports.loadMore() : reports.reload}
      >
        {reports.items.map((it) => (
          <ReportRow
            key={it.id}
            item={it}
            title={titles[it.ref.content_id]}
            itemHref={p.itemHref}
            userHref={p.userHref}
            onResolve={reports.resolve}
            reload={reports.reload}
            onError={p.onError}
            onFilterAuthor={onFilterAuthor}
            onBan={canBan ? setBanning : undefined}
          />
        ))}
      </Listing>
      {reports.hasMore && !reports.error && (
        <Button variant="outline" className="justify-self-center" disabled={reports.loadingMore} onClick={() => void reports.loadMore()}>
          {t("moderation.loadMore")}
        </Button>
      )}
      {banning && <CommentBanDialog open onOpenChange={(o) => !o && setBanning(null)} user={banning} scopes={["global"]} client={p.client} onError={p.onError} />}
    </div>
  );
}

function ReportRow(p: {
  item: CommentReport;
  title?: string;
  itemHref?: Rest["itemHref"];
  userHref?: Rest["userHref"];
  onResolve: (item: Pick<CommentReport, "id" | "comment_id">, action: CommentReportAction) => Promise<void>;
  reload: () => void;
  onError?: ContentKitErrorHandler;
  onFilterAuthor?: (id: string) => void;
  onBan?: (user: { id: string; name: string }) => void;
}) {
  const m = useMessages(WORDS);
  const { t } = m;
  const report = useErrorReporter(p.onError);
  const guarded = useGuarded();
  const { item: it } = p;
  const [pending, setPending] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const authorName = it.comment_author?.username ?? it.comment_anon_name ?? it.comment_author_id ?? t("comments.anonymous");
  const reporterName = it.reporter?.username ?? it.reporter_id ?? t("comments.anonymous");
  const href = p.itemHref?.({ kind: it.ref.content_kind, id: it.ref.content_id });
  const reasonLabel = (["spam", "harassment", "spoilers", "illegal", "other"] as readonly string[]).includes(it.reason)
    ? t(`comments.reportReason_${it.reason as CommentReportReason}`)
    : it.reason;
  const resolve = async (action: CommentReportAction) => {
    setPending(true);
    setError(null);
    try {
      await guarded(() => p.onResolve(it, action));
    } catch (e) {
      const err = toContentKitError(e);
      report(err, "moderation.resolve");
      if (err.code === "not_found") {
        setError(t("moderation.stale"));
        p.reload();
      } else {
        setError(contentError(m, err));
      }
    } finally {
      setPending(false);
    }
  };
  return (
    <li className="grid gap-2 p-3" data-ckui="comment-report-item">
      <div className="flex flex-wrap items-center gap-x-2 gap-y-1">
        <UserAvatar user={it.comment_author} name={authorName} size="sm" />
        <UserName user={it.comment_author} name={authorName} href={p.userHref} />
        {!it.comment_author_id ? (
          isDeletedAccountRow(it.comment_author_id, it.comment_anon_name) ? (
            <Badge variant="secondary" data-ckui="deleted-account-badge">{t("moderation.deletedAccount")}</Badge>
          ) : (
            <Badge variant="secondary" data-ckui="guest-badge">{t("moderation.guest")}</Badge>
          )
        ) : (
          it.comment_author_id !== authorName && <CopyableUserId id={it.comment_author_id} />
        )}
        <RelativeTime at={it.created_at} className="text-xs text-muted-foreground" />
        <Badge variant="outline">{reasonLabel}</Badge>
        <span className="text-xs text-muted-foreground">
          {t("moderation.on")} <ContentTarget kind={it.ref.content_kind} id={it.ref.content_id} title={p.title} href={href} />
        </span>
      </div>
      <ExpandableBody body={it.comment_body} clamp="line-clamp-6" className={cn(it.comment_deleted && "text-muted-foreground line-through")} />
      <p className="text-xs text-muted-foreground">
        {t("moderation.reportedBy", { name: reporterName })} · {t("moderation.reportReasonLabel", { reason: reasonLabel })}
        {it.details ? ` — ${it.details}` : ""}
      </p>
      <div className="flex flex-wrap gap-2">
        <Button size="sm" variant="outline" disabled={pending} onClick={() => void resolve("dismiss")}>
          {t("moderation.dismissReport")}
        </Button>
        {!it.comment_deleted && it.comment_moderation !== "held" && (
          <Button size="sm" variant="secondary" disabled={pending} onClick={() => void resolve("hold")}>
            {t("moderation.holdComment")}
          </Button>
        )}
        {!it.comment_deleted && (
          <Button size="sm" variant="destructive" disabled={pending} onClick={() => void resolve("delete")}>
            {t("moderation.delete")}
          </Button>
        )}
        {it.comment_author_id && p.onFilterAuthor && (
          <Button size="sm" variant="ghost" onClick={() => p.onFilterAuthor!(it.comment_author_id!)}>
            {t("moderation.theirComments")}
          </Button>
        )}
        {it.comment_author_id && p.onBan && (
          <Button size="sm" variant="ghost" onClick={() => p.onBan!({ id: it.comment_author_id!, name: authorName })}>
            {t("comments.ban")}
          </Button>
        )}
      </div>
      {error && <ErrorLine>{error}</ErrorLine>}
    </li>
  );
}

function ExpandableBody({ body = "", clamp, className }: { body?: string; clamp: "line-clamp-4" | "line-clamp-6"; className?: string }) {
  const { t } = useMessages(WORDS);
  const ref = useRef<HTMLParagraphElement>(null);
  const [expanded, setExpanded] = useState(false);
  const [clamped, setClamped] = useState(false);
  const lines = clamp === "line-clamp-4" ? 4 : 6;
  useLayoutEffect(() => {
    const el = ref.current;
    if (!el || expanded) return;
    const measure = () => {
      if (el.clientHeight > 0) {
        setClamped(el.scrollHeight > el.clientHeight + 1);
      } else {
        setClamped(body.length > lines * 65 || body.split("\n").length > lines);
      }
    };
    measure();
    if (typeof ResizeObserver === "undefined") return;
    const ro = new ResizeObserver(measure);
    ro.observe(el);
    return () => ro.disconnect();
  }, [body, expanded, lines]);
  return (
    <div className="grid justify-items-start gap-1">
      <p ref={ref} className={cn(!expanded && clamp, "break-words whitespace-pre-wrap", className)}>
        {body}
      </p>
      {(clamped || expanded) && (
        <Button
          type="button"
          size="xs"
          variant="link"
          className="h-auto p-0 text-xs"
          aria-expanded={expanded}
          data-ckui="moderation-expand-body"
          onClick={() => setExpanded((v) => !v)}
        >
          {t(expanded ? "comments.showLess" : "comments.showMore")}
        </Button>
      )}
    </div>
  );
}
