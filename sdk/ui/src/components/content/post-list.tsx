import { HugeiconsIcon } from "@hugeicons/react";
import { Image01Icon, LockIcon } from "@hugeicons/core-free-icons";
import { cn } from "cn";
import { useMemo, useRef, type CSSProperties, type ReactNode, type Ref } from "react";
import type { ContentKitUiAppearance } from "../../appearance.js";
import { ratio } from "../../client/aspect.js";
import type { ContentKitClient } from "../../client/client.js";
import type { ContentQuery, FeaturedWindow } from "../../client/discovery.js";
import type { ContentKitError } from "../../client/errors.js";
import type { Card } from "../../client/generated/wire.js";
import { useMessages } from "../../i18n/context.js";
import { useContents, useContentsPage } from "../../react/discovery.js";
import { usePostReads } from "../../react/post-reads.js";
import { usePresets } from "../../react/public.js";
import { ContentKitUiRoot } from "../../scope.js";
import { Button } from "#ckui/ui/button";
import { Skeleton } from "#ckui/ui/skeleton";
import { RenditionImg } from "../rendition-img.js";
import { contentError } from "../social/format.js";
import { lockLabel, type PostCardProps } from "./card.js";
import { usePage } from "./paged-grid.js";
import { InAppLink } from "./in-app-link.js";
import { Pagination } from "./pagination.js";

export interface PostListProps {
  /** The post kind. */
  kind: string;
  /** Display language for titles, excerpts and paths; default the provider's. */
  language?: string;
  href?: (card: Card) => string;
  /** Posts per page; default 10. */
  pageSize?: number;
  /** Numbered pages with the selection total, instead of "Load more". */
  pagination?: "pages";
  /** The numbered page, from 1; with onPageChange the host keeps it (in its URL). */
  page?: number;
  onPageChange?: (page: number) => void;
  /** Each page's link, for crawlers and opening in a new tab. */
  pageHref?: (page: number) => string;
  /** A CSS aspect ratio for covers; default the kind's cover preset, else 331 / 232. */
  aspectRatio?: CSSProperties["aspectRatio"];
  /** Trending window for the sidebar, or false to leave it out; default the week. Shown while the site records signals. */
  trending?: FeaturedWindow | false;
  /** Posts per sidebar section; default 5, 0 hides the sidebar. */
  sidebarSize?: number;
  /** Excerpt length in characters; default 220. */
  excerptLength?: number;
  /** Signed in, posts unread within this many days are marked; default 30. */
  unreadDays?: number;
  tiers?: readonly string[];
  labels?: PostCardProps["labels"];
  empty?: ReactNode;
  client?: ContentKitClient;
  appearance?: ContentKitUiAppearance;
  className?: string;
}

const LEGACY_POST_COVER = "331 / 232";

/** The kind's cover shape: the host's, else its cover preset's, else the legacy post cover. */
export function usePostCoverAspect(kind: string, aspectRatio?: CSSProperties["aspectRatio"], client?: ContentKitClient): CSSProperties["aspectRatio"] {
  const { presets } = usePresets({ client });
  return aspectRatio ?? ratio(presets.find((p) => p.kind === kind && p.name === "cover")?.aspect) ?? LEGACY_POST_COVER;
}

/** True when a sidebar list only repeats the articles already visible in the main list. */
export function isRedundantSidebar(sidebarItems: readonly Pick<Card, "id">[], mainItems: readonly Pick<Card, "id">[]): boolean {
  if (!sidebarItems.length || !mainItems.length) return false;
  if (sidebarItems.length <= mainItems.length && sidebarItems.every((card, i) => card.id === mainItems[i]?.id)) return true;
  if (sidebarItems.length === mainItems.length) {
    const mainIds = new Set(mainItems.map((card) => card.id));
    if (sidebarItems.every((card) => mainIds.has(card.id))) return true;
  }
  return false;
}

/**
 * Posts newest first with cover, date, excerpt and an unread mark, beside a
 * Newest/Trending sidebar. Trending is the kind's popular window; it never
 * counts views. Redundant sidebar blocks that repeat the main list are omitted.
 * With pagination="pages" the list is numbered pages, the page kept by the
 * host (page/onPageChange) or by the list.
 */
export function PostList(p: PostListProps) {
  return p.pagination === "pages" ? <PagedPosts {...p} /> : <CursorPosts {...p} />;
}

function CursorPosts(p: PostListProps) {
  const m = useMessages();
  const { t } = m;
  const { kind, language, pageSize = 10, client } = p;
  const list = useContents(useMemo(() => ({ kind, sort: "newest" as const, limit: pageSize, display_language: language }), [kind, pageSize, language]), { client });
  const moreError = list.error && list.items.length > 0 ? list.error : undefined;
  return (
    <PostListLayout {...p} page={1} items={list.items} loading={list.loading} error={list.error} reload={list.reload}>
      {moreError && (
        <div role="alert" className="grid justify-items-center gap-2" data-ckui="post-list-more-error">
          <p className="text-destructive">{contentError(m, moreError)}</p>
          <Button
            size="sm"
            variant="outline"
            disabled={list.loadingMore}
            onClick={() => void (list.hasMore ? list.loadMore() : list.reload())}
          >
            {list.loadingMore ? t("contents.loading") : t("common.retry")}
          </Button>
        </div>
      )}
      {list.hasMore && !moreError && (
        <Button variant="outline" className="justify-self-center" disabled={list.loadingMore} onClick={() => void list.loadMore()}>
          {list.loadingMore ? t("contents.loading") : t("contents.loadMore")}
        </Button>
      )}
    </PostListLayout>
  );
}

function PagedPosts(p: PostListProps) {
  const { kind, language, pageSize = 10, client } = p;
  const query = useMemo<ContentQuery>(() => ({ kind, sort: "newest", limit: pageSize, display_language: language, summary: true }), [kind, pageSize, language]);
  const [page, setPage] = usePage(p, query);
  const result = useContentsPage(query, page, { client });
  const top = useRef<HTMLDivElement>(null);
  const total = result.summary?.total ?? 0;
  const controls = (bottom: boolean) =>
    !result.loading || total > 0 ? (
      <Pagination
        page={page}
        total={total}
        atLeast={result.summary?.truncated}
        pageSize={pageSize}
        pageHref={p.pageHref}
        onPageChange={(next) => {
          setPage(next);
          if (bottom) top.current?.scrollIntoView({ block: "start", behavior: "smooth" });
        }}
      />
    ) : null;
  return (
    <PostListLayout {...p} page={page} items={result.items} loading={result.loading} error={result.error} reload={result.reload} listRef={top} header={controls(false)}>
      {result.items.length > 0 && controls(true)}
    </PostListLayout>
  );
}

function PostListLayout({ kind, language, href, pageSize = 10, aspectRatio, trending = "week", sidebarSize = 5, excerptLength = 220, unreadDays = 30, tiers, labels, empty, client, appearance, className, page = 1, items, loading, error, reload, listRef, header, children }: PostListProps & { page?: number; items: Card[]; loading: boolean; error?: ContentKitError; reload?: () => void; listRef?: Ref<HTMLDivElement>; header?: ReactNode; children?: ReactNode }) {
  const m = useMessages();
  const { t } = m;
  const reads = usePostReads(unreadDays);
  const aspect = usePostCoverAspect(kind, aspectRatio, client);
  const url = (card: Card) => (href ? href(card) : card.path);
  const sidebarEnabled = sidebarSize > 0;
  // Page 1 is already sorted newest first, so a "Newest" sidebar would only repeat the top of the main list.
  const wantNewest = sidebarEnabled && page > 1;
  const wantTrending = sidebarEnabled && !!trending;
  const newestList = useContents(useMemo(() => (wantNewest ? { kind, sort: "newest" as const, limit: sidebarSize, display_language: language } : null), [wantNewest, kind, sidebarSize, language]), { client });
  const trendingList = useContents(useMemo(() => (wantTrending ? { kind, sort: "popular" as const, window: trending as FeaturedWindow, limit: sidebarSize, display_language: language } : null), [wantTrending, kind, trending, sidebarSize, language]), { client });
  const newestItems = newestList.items.slice(0, sidebarSize);
  const trendingItems = trendingList.items.slice(0, sidebarSize);
  const showNewest = wantNewest && (newestList.loading || (newestItems.length > 0 && !isRedundantSidebar(newestItems, items)));
  const showTrending = wantTrending && !loading && !trendingList.loading && trendingItems.length > 0 && !isRedundantSidebar(trendingItems, items) && (!showNewest || !isRedundantSidebar(trendingItems, newestItems));
  const sidebar = showNewest || showTrending;
  return (
    <ContentKitUiRoot appearance={appearance} className={cn("grid gap-6 text-sm", sidebar && "lg:grid-cols-[minmax(0,1fr)_18rem]", className)} data-ckui="post-list">
      <div ref={listRef} className="grid min-w-0 scroll-mt-20 content-start gap-3">
        {header}
        {loading ? (
          <ol className="grid divide-y divide-border" aria-busy>
            {Array.from({ length: Math.min(pageSize, 4) }, (_, i) => (
              <li key={i} className="grid gap-4 py-4 sm:grid-cols-[14rem_minmax(0,1fr)]">
                <Skeleton className="w-full rounded-lg" style={{ aspectRatio: aspect }} />
                <div className="grid content-start gap-2">
                  <Skeleton className="h-5 w-3/4" />
                  <Skeleton className="h-3 w-24" />
                  <Skeleton className="h-3 w-full" />
                  <Skeleton className="h-3 w-5/6" />
                </div>
              </li>
            ))}
          </ol>
        ) : error && items.length === 0 ? (
          <div role="alert" className="grid justify-items-start gap-2" data-ckui="post-list-error">
            <p className="text-destructive">{contentError(m, error)}</p>
            {reload && (
              <Button size="sm" variant="outline" onClick={reload}>
                {t("common.retry")}
              </Button>
            )}
          </div>
        ) : items.length === 0 ? (
          <p className="text-muted-foreground">{empty ?? t("contents.empty")}</p>
        ) : (
          <ol className="grid divide-y divide-border">
            {items.map((card, index) => (
              <PostRow
                key={card.id}
                card={card}
                url={url(card)}
                aspect={aspect}
                priority={index < 2}
                unread={reads.unread(card.id, card.published_at, card.viewer?.seen || card.viewer?.completed)}
                excerptLength={excerptLength}
                lock={lockLabel(m, card.access, tiers, labels)}
              />
            ))}
          </ol>
        )}
        {children}
      </div>
      {sidebar && (
        <aside className="grid content-start gap-6" data-ckui="post-list-sidebar">
          {showNewest && <PostSidebarSection title={t("postList.newest")} items={newestItems} loading={newestList.loading} size={sidebarSize} url={url} aspect={aspect} dataSection="post-sidebar-newest" />}
          {showTrending && <PostSidebarSection title={t("postList.trending")} items={trendingItems} loading={trendingList.loading} size={sidebarSize} url={url} aspect={aspect} dataSection="post-sidebar-trending" />}
        </aside>
      )}
    </ContentKitUiRoot>
  );
}

function PostRow({ card, url, aspect, priority, unread, lock, excerptLength }: { card: Card; url: string; aspect: CSSProperties["aspectRatio"]; priority?: boolean; unread: boolean; lock: string | null; excerptLength: number }) {
  const { t } = useMessages();
  const text = excerpt(card.excerpt ?? "", excerptLength);
  const cover = card.cover?.length ? card.cover : card.fallback_cover;
  return (
    <li className="grid gap-4 py-4 sm:grid-cols-[14rem_minmax(0,1fr)]" data-ckui="post-row" data-id={card.id} data-unread={unread || undefined} lang={card.language || undefined}>
      <InAppLink href={url} className="relative block overflow-hidden rounded-lg bg-muted" style={{ aspectRatio: aspect }} tabIndex={-1} aria-hidden>
        {cover?.length ? <RenditionImg outputs={cover} alt="" fit="cover" skeleton loading={priority ? "eager" : "lazy"} fetchPriority={priority ? "high" : undefined} sizes="(max-width: 639px) 100vw, 224px" fallback={<NoCover className="size-8" />} className={cn("size-full", lock && "blur-md")} /> : <NoCover className="size-8" />}
      </InAppLink>
      <div className="grid min-w-0 content-start gap-1.5">
        <InAppLink href={url} className="flex items-start gap-2 text-lg leading-snug font-semibold break-words hover:underline">
          {unread && (
            <span className="mt-2 size-2 shrink-0 rounded-full bg-primary" data-ckui="post-unread">
              <span className="sr-only">{t("postList.unread")}</span>
            </span>
          )}
          <span>{card.title || card.code}</span>
        </InAppLink>
        <p className="flex flex-wrap items-center gap-3 text-xs text-muted-foreground">
          {card.published_at && <PublishedDate at={card.published_at} />}
          {lock && (
            <span className="inline-flex items-center gap-1" data-ckui="card-lock">
              <HugeiconsIcon icon={LockIcon} strokeWidth={2} className="size-3.5" aria-hidden />
              {lock}
            </span>
          )}
        </p>
        {text && <p className="line-clamp-3 leading-relaxed text-muted-foreground">{text}</p>}
      </div>
    </li>
  );
}

/** A post without a cover keeps its thumbnail slot, filled with a quiet image mark. */
function NoCover({ className }: { className: string }) {
  return (
    <span aria-hidden className="grid size-full place-items-center text-muted-foreground" data-ckui="post-no-cover">
      <HugeiconsIcon icon={Image01Icon} strokeWidth={1.5} className={className} />
    </span>
  );
}

export function PostSidebarSection({ title, items, loading, size, url, aspect, currentId, dataSection }: { title: ReactNode; items: readonly Card[]; loading: boolean; size: number; url: (card: Card) => string; aspect: CSSProperties["aspectRatio"]; currentId?: string; dataSection?: string }) {
  if (!loading && items.length === 0) return null;
  return (
    <section className="grid content-start gap-3" aria-label={typeof title === "string" ? title : undefined} data-ckui={dataSection}>
      <h2 className="text-base font-semibold">{title}</h2>
      <ol className="grid gap-3">
        {loading
          ? Array.from({ length: Math.min(size, 3) }, (_, i) => (
              <li key={i} className="grid grid-cols-[5rem_minmax(0,1fr)] items-center gap-3">
                <Skeleton className="w-full rounded-md" style={{ aspectRatio: aspect }} />
                <div className="grid gap-1.5">
                  <Skeleton className="h-3.5 w-full" />
                  <Skeleton className="h-3 w-1/2" />
                </div>
              </li>
            ))
          : items.slice(0, size).map((card) => {
              const cover = card.cover?.length ? card.cover : card.fallback_cover;
              return (
                <li key={card.id}>
                  <InAppLink
                    href={url(card)}
                    aria-current={currentId && card.id === currentId ? "page" : undefined}
                    className="group grid grid-cols-[5rem_minmax(0,1fr)] items-center gap-3 text-sm leading-snug text-foreground [overflow-wrap:anywhere] focus-visible:outline-2 focus-visible:outline-offset-4 focus-visible:outline-ring"
                  >
                    <span className="block overflow-hidden rounded-md bg-muted" style={{ aspectRatio: aspect }}>
                      {cover?.length ? (
                        <RenditionImg
                          outputs={cover}
                          alt=""
                          fit="cover"
                          skeleton
                          loading="lazy"
                          sizes="80px"
                          fallback={<NoCover className="size-5" />}
                          className={cn("size-full transition-transform duration-200 group-hover:scale-[1.03]", !card.access.allowed && "blur-sm")}
                        />
                      ) : (
                        <NoCover className="size-5" />
                      )}
                    </span>
                    <span className="grid min-w-0 gap-1">
                      <span className="line-clamp-2 font-medium break-words transition-colors group-hover:text-primary group-hover:underline">
                        {card.title || card.code}
                      </span>
                      {card.published_at && <PublishedDate at={card.published_at} className="text-xs text-muted-foreground" />}
                    </span>
                  </InAppLink>
                </li>
              );
            })}
      </ol>
    </section>
  );
}

/** At most length characters, cut at a word boundary with an ellipsis. */
export function excerpt(text: string, length: number): string {
  const s = text.replace(/\s+/g, " ").trim();
  if (s.length <= length) return s;
  const cut = s.slice(0, length + 1);
  const space = cut.lastIndexOf(" ");
  return `${(space > length * 0.6 ? cut.slice(0, space) : s.slice(0, length)).replace(/[\s.,;:!?-]+$/, "")}…`;
}

/** A post's publication day, in the same style as release dates. */
function PublishedDate({ at, className }: { at: string; className?: string }) {
  const m = useMessages();
  return (
    <time dateTime={at} className={className}>
      {new Intl.DateTimeFormat(m.language, { dateStyle: "medium", timeZone: "UTC" }).format(new Date(at))}
    </time>
  );
}
