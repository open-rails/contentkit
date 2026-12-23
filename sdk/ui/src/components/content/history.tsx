import { useMemo, type ReactNode } from "react";
import type { Card } from "../../client/generated/wire.js";
import type { HistoryQuery } from "../../client/discovery.js";
import { formatDuration } from "../../client/gallery.js";
import { useMessages } from "../../i18n/context.js";
import { useHistory, useHistoryPage, type UseHistory } from "../../react/discovery.js";
import { useKinds } from "../../react/entities.js";
import { Button } from "#ckui/ui/button";
import { ContentKitUiRoot } from "../../scope.js";
import { formatDate, relativeTime } from "../social/format.js";
import { ErrorLine, useAction } from "../social/feedback.js";
import { ContentCard } from "./card.js";
import { CardGrid, cardListMode, type CardListProps } from "./grid.js";
import { NUMBERED_PAGE_SIZE, NumberedCards, usePage, useStepBack } from "./paged-grid.js";

type HistoryProps = CardListProps & { query?: HistoryQuery; /** The page's heading, sharing a row with the clear-all. */ heading?: ReactNode };

/** The signed-in reader's history, each removable, with a clear-all; nothing signed out. Load more, infinite scroll or numbered pages. */
export function ContentHistory(p: HistoryProps) {
  return p.pagination === "pages" ? <PagedHistory {...p} /> : <CursorHistory {...p} />;
}

function CursorHistory({ query = {}, heading, ...p }: HistoryProps) {
  const { t } = useMessages();
  const q = useMemo(() => ({ ...query, summary: true, mode: cardListMode(p.locked, query.mode), limit: query.limit ?? p.pageSize }), [query, p.pageSize, p.locked]);
  const list = useHistory(q, { client: p.client });
  return (
    <HistoryFrame {...p} heading={heading} kind={query.kind} shown={list.items.length > 0} forget={list.forget}>
      {(renderCard) => (
        <CardGrid surface="history" empty={t("contents.historyEmpty")} {...p} list={list} render={JSON.stringify(q)} filterLanguage={q.language} renderCard={renderCard} />
      )}
    </HistoryFrame>
  );
}

function PagedHistory({ query = {}, heading, ...p }: HistoryProps) {
  const { t } = useMessages();
  const { page: _page, cursor: _cursor, ...base } = query;
  const q = useMemo<HistoryQuery>(
    () => ({ ...base, summary: true, limit: base.limit ?? p.pageSize ?? NUMBERED_PAGE_SIZE, mode: cardListMode(p.locked, base.mode) }),
    // eslint-disable-next-line react-hooks/exhaustive-deps
    [JSON.stringify(base), p.pageSize, p.locked],
  );
  const [page, setPage] = usePage(p, q);
  const result = useHistoryPage(q, page, { client: p.client });
  useStepBack(result, page, setPage, q.limit ?? NUMBERED_PAGE_SIZE);
  return (
    <HistoryFrame {...p} heading={heading} kind={query.kind} shown={result.items.length > 0 || (result.summary?.total ?? 0) > 0} forget={result.forget}>
      {(renderCard) => (
        <NumberedCards
          surface="history"
          empty={t("contents.historyEmpty")}
          {...p}
          pageSize={q.limit}
          result={result}
          page={page}
          setPage={setPage}
          render={JSON.stringify([q, page])}
          filterKinds={query.kind ? [query.kind] : undefined}
          filterLanguage={q.display_language ?? q.language}
          renderCard={renderCard}
        />
      )}
    </HistoryFrame>
  );
}

/** The heading row with the clear-all, and each card with its progress and a remove. */
function HistoryFrame({
  heading,
  kind,
  shown,
  forget,
  children,
  ...p
}: CardListProps & { heading?: ReactNode; kind?: string; shown: boolean; forget: UseHistory["forget"]; children: (renderCard: NonNullable<CardListProps["renderCard"]>) => ReactNode }) {
  const { t } = useMessages();
  const action = useAction("history.forget");
  const { kinds } = useKinds({ client: p.client });
  const eager = Math.max(0, Math.floor(p.eagerCount ?? 4));
  const renderCard =
    p.renderCard ??
    ((card: Card, position: number) => (
      <ContentCard
        card={card}
        client={p.client}
        href={p.href}
        shape={p.shape}
        aspectRatio={p.aspectRatio}
        titlePosition={p.titlePosition}
        loadMedia={p.loadMedia}
        priority={p.priority ?? ((position - 1) % (p.pageSize ?? NUMBERED_PAGE_SIZE)) < eager}
        coverSizes={p.coverSizes}
        entityKinds={p.entityKinds}
        chips={p.chips}
        chipOverflow={p.chipOverflow}
        chipFit={p.chipFit}
        filterEntity={p.filterEntity}
        entityStyle={p.entityStyle}
        entityLayout={p.entityLayout}
        metadata={p.metadata}
        showCounts={p.showCounts}
        tiers={p.tiers ?? kinds?.tiers}
        labels={p.labels}
        showChannel={p.showChannel}
        channelHref={p.channelHref}
        decorate={p.decorate}
        cardTitle={p.cardTitle}
        showLockBadge={p.showLockBadge}
      >
        <HistoryProgress card={card} presentation={kinds?.kinds[card.kind]?.presentation} />
        <Button size="xs" variant="ghost" className="justify-self-start comfortable:h-10" disabled={action.pending} onClick={() => void action.run(() => forget({ content_id: card.id }))}>
          {t("contents.removeFromHistory")}
        </Button>
      </ContentCard>
    ));
  return (
    <div className="grid gap-3" data-ckui="content-history">
      {(heading || shown) && (
        <div className="flex flex-wrap items-center justify-between gap-2">
          {heading}
          {shown && (
            // The host's heading stays outside the scoped root so it keeps its own type.
            <ContentKitUiRoot appearance={p.appearance} className="ms-auto">
              <Button size="sm" variant="outline" className="comfortable:h-10" disabled={action.pending} onClick={() => void action.run(() => forget(kind ? { kind } : {}))}>
                {t("contents.clearHistory")}
              </Button>
            </ContentKitUiRoot>
          )}
        </div>
      )}
      {action.error && (
        <ContentKitUiRoot appearance={p.appearance}>
          <ErrorLine error={action.error} />
        </ContentKitUiRoot>
      )}
      {children(renderCard)}
    </div>
  );
}

/** When the reader last read or watched it, and how far: pages for a reader, time for a player. */
function HistoryProgress({ card, presentation }: { card: Card; presentation?: string }) {
  const m = useMessages();
  const v = card.viewer;
  if (!v) return null;
  const done = v.completed ? v.progress_max : Math.min(v.progress, v.progress_max);
  const amount =
    v.progress_max > 0 && presentation === "reader"
      ? m.plural("contents.pageProgress", v.progress_max, { progress: done })
      : v.progress_max > 0 && presentation === "player"
        ? `${formatDuration(done)} / ${formatDuration(v.progress_max)}`
        : null;
  if (!v.last_read_at && !amount) return null;
  return (
    <p className="flex flex-wrap gap-x-2 text-xs tabular-nums text-muted-foreground" data-ckui="history-progress">
      {v.last_read_at && (
        <time dateTime={v.last_read_at} title={formatDate(m, v.last_read_at)}>
          {m.t(presentation === "player" ? "contents.watchedAgo" : "contents.readAgo", { time: relativeTime(m, v.last_read_at) })}
        </time>
      )}
      {amount && <span>{amount}</span>}
    </p>
  );
}
