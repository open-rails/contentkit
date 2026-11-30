import { cn } from "cn";
import { useEffect, useMemo, useRef, useState } from "react";
import type { ContentQuery, SearchQuery } from "../../client/discovery.js";
import { useMessages } from "../../i18n/context.js";
import { useContentsPage, useLockedCount, useSearchPage, type UseContentsPage } from "../../react/discovery.js";
import { ContentKitUiRoot } from "../../scope.js";
import { CardGrid, cardListMode, SearchEntities, type CardListProps, type SearchResultsProps } from "./grid.js";
import { Pagination } from "./pagination.js";

/** A numbered page's cards unless the list's pageSize or query limit says otherwise; the API's default. */
export const NUMBERED_PAGE_SIZE = 24;

/** The page a list shows: the host's, else its own, which starts again when the query changes. */
export function usePage(p: { page?: number; onPageChange?: (page: number) => void }, query: unknown): [number, (page: number) => void] {
  const key = JSON.stringify(query);
  const [own, setOwn] = useState({ key, page: 1 });
  const ownPage = own.key === key ? own.page : 1;
  const page = Math.max(1, Math.floor(p.page ?? ownPage));
  return [
    page,
    (next) => {
      if (p.page === undefined) setOwn({ key, page: next });
      p.onPageChange?.(next);
    },
  ];
}

/** A page the reader's own removals (or a clear-all) emptied steps back to the last page left. */
export function useStepBack(result: UseContentsPage, page: number, setPage: (page: number) => void, pageSize: number): void {
  const last = Math.max(1, Math.ceil((result.summary?.total ?? 0) / pageSize));
  const emptied = !result.loading && !result.error && result.items.length === 0 && page > last;
  useEffect(() => {
    if (emptied) setPage(last);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [emptied, last]);
}

/** One numbered page of cards between page controls; a page change below the cards scrolls back to their top. */
export function NumberedCards({
  result,
  page,
  setPage,
  render,
  filterKinds,
  filterLanguage,
  onExpandLocked,
  ...p
}: CardListProps & { result: UseContentsPage; page: number; setPage: (page: number) => void; render: string; filterKinds?: readonly string[]; filterLanguage?: string; onExpandLocked?: () => void }) {
  const top = useRef<HTMLDivElement>(null);
  const size = p.pageSize ?? NUMBERED_PAGE_SIZE;
  const total = result.summary?.total ?? 0;
  const list = useMemo(
    () => ({ ...result, summary: result.summary, loadingMore: false, hasMore: false, loadMore: async () => {} }),
    [result],
  );
  const go = (next: number, scroll: boolean) => {
    setPage(next);
    if (scroll) top.current?.scrollIntoView({ block: "start", behavior: "smooth" });
  };
  const controls = (bottom: boolean) =>
    !result.loading || total > 0 ? (
      <Pagination page={page} total={total} atLeast={result.summary?.truncated} pageSize={size} pageHref={p.pageHref} onPageChange={(n) => go(n, bottom)} />
    ) : null;
  return (
    <ContentKitUiRoot appearance={p.appearance} className={cn("grid gap-4 text-sm", p.className)} data-ckui="numbered-grid">
      {/* One wrapper, so a page without controls leaves no empty row and its gap. */}
      <div ref={top} className="grid scroll-mt-20 gap-4">
        {controls(false)}
        <CardGrid {...p} className={undefined} list={list} render={render} filterKinds={filterKinds} filterLanguage={filterLanguage}
          positionOffset={(page - 1) * size} requestId={result.requestId} onExpandLocked={onExpandLocked} />
      </div>
      {list.items.length > 0 && controls(true)}
    </ContentKitUiRoot>
  );
}

/**
 * ContentGrid's numbered pages: each page with the selection total. Collapsed,
 * the pages hold only the open contents and the tile counts the locked ones;
 * opening it lists every content from page 1.
 */
export function PagedContentGrid({ query, locked = "show", ...p }: CardListProps & { query: ContentQuery }) {
  const { page: _page, cursor: _cursor, ...base } = query;
  const key = JSON.stringify(base);
  const [opened, setOpened] = useState<string>();
  const collapsed = locked === "collapse" && opened !== key;
  const q = useMemo<ContentQuery>(
    () => ({ ...base, summary: true, limit: base.limit ?? p.pageSize ?? NUMBERED_PAGE_SIZE, mode: collapsed ? "hide" : cardListMode(locked, base.mode) }),
    // eslint-disable-next-line react-hooks/exhaustive-deps
    [key, p.pageSize, locked, collapsed],
  );
  const [page, setPage] = usePage(p, q);
  const listed = useContentsPage(q, page, { client: p.client });
  // eslint-disable-next-line react-hooks/exhaustive-deps
  const { count } = useLockedCount(useMemo(() => (collapsed ? base : null), [key, collapsed]), { client: p.client });
  const result = useMemo(
    () => (collapsed && listed.summary ? { ...listed, summary: { ...listed.summary, locked_count: count ?? 0 } } : listed),
    [collapsed, listed, count],
  );
  return (
    <NumberedCards
      {...p}
      pageSize={q.limit}
      locked={collapsed ? "collapse" : locked === "collapse" ? "show" : locked}
      onExpandLocked={collapsed ? () => {
        setOpened(key);
        if (page !== 1) setPage(1);
      } : undefined}
      result={result}
      page={page}
      setPage={setPage}
      render={JSON.stringify([q, page])}
      filterKinds={query.kind ? [query.kind] : undefined}
      filterLanguage={query.display_language ?? query.language}
    />
  );
}

/** SearchResults' numbered pages; nothing until the query has text. */
export function PagedSearchResults({ query, entityHref, ...p }: SearchResultsProps) {
  const { t } = useMessages();
  const { page: _page, cursor: _cursor, ...base } = query;
  const q = useMemo<SearchQuery>(
    () => ({ ...base, summary: true, limit: base.limit ?? p.pageSize ?? NUMBERED_PAGE_SIZE, mode: cardListMode(p.locked, base.mode) }),
    // eslint-disable-next-line react-hooks/exhaustive-deps
    [JSON.stringify(base), p.pageSize, p.locked],
  );
  const [page, setPage] = usePage(p, q);
  const result = useSearchPage(q, page, { client: p.client });
  if (!query.q.trim()) return null;
  return (
    <>
      <SearchEntities entities={result.entities} href={entityHref} />
      <NumberedCards
        surface="search"
        empty={t("contents.noResults", { q: query.q.trim() })}
        {...p}
        pageSize={q.limit}
        result={result}
        page={page}
        setPage={setPage}
        render={JSON.stringify([q, page])}
        filterKinds={query.kind ? [query.kind] : undefined}
        filterLanguage={query.display_language ?? query.language}
      />
    </>
  );
}
