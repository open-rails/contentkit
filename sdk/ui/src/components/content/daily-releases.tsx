import { ArrowDown01Icon } from "@hugeicons/core-free-icons";
import { HugeiconsIcon } from "@hugeicons/react";
import { cn } from "cn";
import { useContext, useId, useMemo, useState, useRef, type MouseEvent, type ReactNode } from "react";
import type { DailyReleasesQuery } from "../../client/discovery.js";
import type { Card, ReleaseDay } from "../../client/generated/wire.js";
import { useMessages } from "../../i18n/context.js";
import { useDailyReleases, useOpen } from "../../react/discovery.js";
import { useKinds } from "../../react/entities.js";
import { ContentKitContext } from "../../react/context.js";
import { useContentScope } from "../../react/use-resource.js";
import { useNearViewport } from "../../react/viewport.js";
import { ContentKitUiRoot } from "../../scope.js";
import { Button } from "#ckui/ui/button";
import { Skeleton } from "#ckui/ui/skeleton";
import { contentError } from "../social/format.js";
import { ContentSummaryTile } from "./summary-tile.js";
import { ContentFilterDialog } from "./filter-dialog.js";
import { useReleaseReveal } from "./release-reveal.js";
import { ContentCard } from "./card.js";
import { cardGridLayout, cardListMode, isLockedCard, type CardListProps } from "./grid.js";

export interface DailyReleasesProps extends Omit<CardListProps, "infinite" | "pageSize" | "renderCard" | "renderSkeleton" | "loadMedia"> {
  /** One complete calendar window. Defaults to 10 days in the browser's time zone. */
  query?: DailyReleasesQuery;
  /** Cards initially revealed, allocated newest first. Zero defers an explicit single day until expanded. Default 30. */
  initialVisible?: number;
  /** Collapse locked tier previews per day; expansion never grants access. Default false. */
  collapsePremium?: boolean;
  /** Host-specific nouns; defaults use localized generic item labels. */
  summaryLabels?: { premium?: (count: number) => string; filtered?: (count: number) => string };
  /** Additional cached cards revealed by a day's Show more button. Default 30. */
  revealStep?: number;
}

const count = (value: number, fallback: number) => Number.isFinite(value) ? Math.max(0, Math.floor(value)) : fallback;

function calendarDate(date: string | undefined): string | undefined {
  if (!date) return;
  const parsed = new Date(`${date}T12:00:00Z`);
  if (Number.isFinite(parsed.getTime()) && parsed.toISOString().slice(0, 10) === date) return date;
}

/**
 * One metadata request for a calendar window. A known day that starts closed
 * waits for its first expansion. Only visible cards mount images and previews.
 */
export function DailyReleases({ query, initialVisible = 30, revealStep = 30, collapsePremium = false, summaryLabels, ...p }: DailyReleasesProps) {
  const m = useMessages();
  const { client, viewer } = useContentScope(p.client);
  const { kinds } = useKinds({ client: p.client });
  const cardProps = useMemo(() => (p.tiers !== undefined || !kinds?.tiers ? p : { ...p, tiers: kinds.tiers }), [p, kinds?.tiers]);
  const context = useContext(ContentKitContext);
  const request = useMemo(
    () => ({ days: 10, time_zone: Intl.DateTimeFormat().resolvedOptions().timeZone, ...query, mode: cardListMode(p.locked, query?.mode) }),
    [query, p.locked],
  );
  const hideLocked = p.locked === "hide";
  const effectiveCollapse = !hideLocked && (collapsePremium || p.locked === "collapse");
  const showFiltered = p.showFilteredSummary !== false;
  const layout = cardGridLayout(p.grid);
  const requestKey = JSON.stringify(request);
  let remaining = count(initialVisible, 30);
  const deferredDate = remaining === 0 && request.days === 1 ? calendarDate(request.end_date) : undefined;
  // Guest preference changes create a fresh read scope. Keep the open day/dialog
  // while it loads, but never show the old cards or carry data across accounts.
  const identity = useMemo(() => ({ client, viewer, language: context?.language, accessRevision: context?.accessRevision, requestKey }), [client, viewer, context?.language, context?.accessRevision, requestKey]);
  const [opened, setOpened] = useState<typeof identity>();
  const releases = useDailyReleases(deferredDate && opened !== identity ? null : request, { client: p.client });
  const [previous, setPrevious] = useState({ identity, data: releases.data, revision: 0 });
  if (previous.identity !== identity || (releases.data && previous.data !== releases.data)) setPrevious({ identity, data: releases.data, revision: previous.revision + (previous.identity === identity ? 0 : 1) });
  const data = releases.data ?? (previous.identity === identity ? previous.data : undefined);
  const pending = !releases.data && Boolean(data);
  const days = useMemo(() => {
    // The date index has already supplied this heading. Show it before fetching the cards.
    if (deferredDate) return [data?.days.find((day) => day.date === deferredDate) ?? {
      date: deferredDate,
      contents: [],
      filtered_count: 0,
      filtered_entities: [],
    }];
    return data?.days.filter((day) => {
      const contents = hideLocked ? day.contents.filter((card) => !isLockedCard(card)) : day.contents;
      return contents.length > 0 || (showFiltered && day.filtered_count > 0);
    })
      .sort((a, b) => b.date.localeCompare(a.date)) ?? [];
  }, [data, deferredDate, hideLocked, showFiltered]);
  const error = releases.error && (
    <div role="alert" className="grid justify-items-start gap-2">
      <p className="text-destructive">{contentError(m, releases.error)}</p>
      <Button type="button" size="sm" variant="outline" onClick={releases.reload}>{m.t("common.retry")}</Button>
    </div>
  );
  const empty = <div role="status" className="text-muted-foreground">{p.empty ?? m.t("contents.empty")}</div>;
  const cardsSkeleton = (
    <ol aria-hidden className={layout.className} style={layout.style}>
      {Array.from({ length: 6 }, (_, i) => (
        <li key={i} className="grid content-start gap-2">
          <Skeleton
            className={cn("rounded-lg", p.aspectRatio === undefined ? (p.shape === "landscape" ? "aspect-video w-full" : "aspect-[3/4] w-full") : "w-full")}
            style={p.aspectRatio === undefined ? undefined : { aspectRatio: p.aspectRatio }}
          />
          {p.titlePosition !== "cover" && (
            <div className="grid gap-1">
              <div className="grid h-[2lh] content-center gap-2 text-lg leading-snug sm:text-xl">
                <Skeleton className="h-4 w-full" />
                <Skeleton className="h-4 w-3/4" />
              </div>
              <div className="flex h-4 items-center">
                <Skeleton className="h-3 w-1/2" />
              </div>
            </div>
          )}
        </li>
      ))}
    </ol>
  );
  const loadingSkeleton = (
    <div role="status" className="pt-2">
      <span className="sr-only">{m.t("contents.loading")}</span>
      {cardsSkeleton}
    </div>
  );
  const deferredLoading = Boolean(deferredDate && releases.loading && !releases.data);
  const status = deferredDate && (deferredLoading ? undefined : error || (data && !days.some((day) => day.contents.length || day.filtered_count) ? empty : undefined));
  if (releases.loading && !data && remaining === 0 && !deferredDate) return null;
  return (
    <ContentKitUiRoot
      key={previous.revision}
      appearance={p.appearance}
      className={cn("grid gap-6 text-sm", p.className)}
      data-ckui="daily-releases"
      aria-busy={releases.loading}
    >
      {!deferredDate && data && error}
      {!deferredDate && releases.loading && !data ? cardsSkeleton : !deferredDate && releases.error && !data ? error : !days.length ? empty : days.map((day, dayIndex) => {
        const dayContents = hideLocked ? day.contents.filter((card) => !isLockedCard(card)) : day.contents;
        const openCount = effectiveCollapse ? dayContents.filter((card) => !lockedPremium(card)).length : dayContents.length;
        const hasLocked = effectiveCollapse && dayContents.length > openCount;
        const initial = Math.min(remaining, openCount);
        const startOpen = remaining > 0 && (initial > 0 || hasLocked);
        remaining = Math.max(0, remaining - initial - (hasLocked && remaining > initial ? 1 : 0));
        return <ReleaseDaySection
          key={JSON.stringify([requestKey, deferredDate ?? data?.from_date, day.date])}
          day={hideLocked ? { ...day, contents: dayContents } : day}
          pending={pending}
          loading={deferredLoading}
          loadingSkeleton={loadingSkeleton}
          collapsePremium={effectiveCollapse}
          showFiltered={showFiltered}
          startOpen={startOpen}
          summaryLabels={summaryLabels}
          language={request.display_language ?? request.language}
          kinds={request.kind ? [request.kind] : undefined}
          initial={initial}
          eagerCount={dayIndex === 0 ? (p.eagerCount ?? 4) : 0}
          step={Math.max(1, count(revealStep, 30))}
          cardProps={cardProps}
          requestDay={deferredDate ? () => setOpened(identity) : undefined}
          status={status}
        />;
      })}
    </ContentKitUiRoot>
  );
}

type ReleaseCardProps = Omit<DailyReleasesProps, "query" | "initialVisible" | "revealStep" | "collapsePremium" | "summaryLabels">;
const lockedPremium = (card: Card) => !card.access.allowed && card.access.level === "tier";

function ReleaseDaySection({ day, initial, startOpen, eagerCount, step, pending, loading, loadingSkeleton, cardProps: p, collapsePremium, showFiltered, summaryLabels, language, kinds, requestDay, status }: {
  day: ReleaseDay; initial: number; startOpen: boolean; eagerCount: number; step: number; pending: boolean; loading: boolean; loadingSkeleton: ReactNode; cardProps: ReleaseCardProps;
  collapsePremium: boolean; showFiltered: boolean; summaryLabels?: DailyReleasesProps["summaryLabels"]; language?: string; kinds?: string[];
  requestDay?: () => void; status?: ReactNode;
}) {
  const m = useMessages();
  const id = useId();
  const [open, setOpen] = useState(startOpen || (!day.contents.length && showFiltered && day.filtered_count > 0));
  const [visible, setVisible] = useState(initial);
  const [premiumExpanded, setPremiumExpanded] = useState(false);
  const [filtersOpen, setFiltersOpen] = useState(false);
  const filterTrigger = useRef<HTMLElement | null>(null);
  const dayHeading = useRef<HTMLButtonElement>(null);
  const openContents = useMemo(() => (collapsePremium ? day.contents.filter((card) => !lockedPremium(card)) : day.contents), [day.contents, collapsePremium]);
  const lockedContents = useMemo(() => (collapsePremium ? day.contents.filter(lockedPremium) : []), [day.contents, collapsePremium]);
  const premiumCount = lockedContents.length;
  const summaryContentKind = kinds?.[0];
  const entries = useMemo(() => {
    const result: { key: string; card: Card; summary: boolean; position: number }[] = [];
    if (collapsePremium && !premiumExpanded) {
      for (const card of openContents.slice(0, visible)) {
        result.push({ key: card.id, card, summary: false, position: result.length + 1 });
      }
      if (p.premiumLast) result.sort((a, b) => Number(a.card.access.level === "tier") - Number(b.card.access.level === "tier"));
      if (lockedContents.length > 0) {
        result.push({ key: "premium-summary", card: lockedContents[0]!, summary: true, position: result.length + 1 });
      }
      return result;
    }
    let openTaken = 0;
    for (const card of day.contents) {
      if (collapsePremium && lockedPremium(card)) {
        result.push({ key: card.id, card, summary: false, position: result.length + 1 });
      } else if (openTaken < visible) {
        openTaken++;
        result.push({ key: card.id, card, summary: false, position: result.length + 1 });
      }
    }
    if (p.premiumLast) result.sort((a, b) => Number(a.card.access.level === "tier") - Number(b.card.access.level === "tier"));
    return result;
  }, [day.contents, openContents, lockedContents, visible, collapsePremium, premiumExpanded, p.premiumLast]);
  const report = useOpen({ client: p.client });
  const surface = p.surface ?? "releases";
  const layout = cardGridLayout(p.grid);
  const reveal = useReleaseReveal(`${visible}|${entries.map((entry) => entry.key).join("\0")}`);
  const label = new Intl.DateTimeFormat(m.language, { dateStyle: "full", timeZone: "UTC" }).format(new Date(`${day.date}T12:00:00Z`));
  const toggle = () => {
    if (!open) {
      if (!visible) setVisible(requestDay ? step : Math.min(step, openContents.length));
      requestDay?.();
    }
    setOpen(!open);
  };
  const expandPremium = (event: MouseEvent<HTMLButtonElement>) => {
    reveal.prepare(event.detail === 0);
    setPremiumExpanded(true);
  };
  return (
    <section data-ckui="release-day" data-date={day.date}>
      <h2>
        <Button ref={dayHeading} id={`${id}-heading`} type="button" variant="ghost" className="h-auto w-full justify-between gap-3 rounded-none border-x-0 border-t-0 border-border px-0 py-3 text-start text-lg font-semibold hover:bg-transparent aria-expanded:bg-transparent dark:hover:bg-transparent" aria-expanded={open} aria-controls={`${id}-contents`} onClick={toggle}>
          <time dateTime={day.date}>{label}</time>
          <HugeiconsIcon icon={ArrowDown01Icon} strokeWidth={2} className={cn("box-content size-5 shrink-0 rounded-full bg-muted p-1.5 text-muted-foreground transition-transform duration-200 group-hover/button:text-foreground motion-reduce:transition-none", !open && "-rotate-90")} aria-hidden />
        </Button>
      </h2>
      {open && pending && (status || loadingSkeleton)}
      <div hidden={pending} style={pending ? { display: "none" } : undefined} id={`${id}-contents`} role="region" aria-labelledby={`${id}-heading`} aria-hidden={!open || pending} inert={!open || pending} className={cn("grid transition-[grid-template-rows,opacity] duration-250 ease-out motion-reduce:transition-none", open ? "grid-rows-[1fr] opacity-100" : "grid-rows-[0fr] opacity-0")}>
        <div className="min-h-0 overflow-hidden">
          {!pending && loading && loadingSkeleton}
          {!pending && status && <div className="py-3">{status}</div>}
          <ol ref={reveal.grid} className={cn(layout.className, "pt-2")} style={layout.style}>
            {entries.map((entry, index) => entry.summary ?
              <ContentSummaryTile key={entry.key} tileKey={entry.key} contentKind={kinds?.[0] ?? entry.card.kind} count={premiumCount} open={open && !pending} preview={entry.card} cardProps={p} kind="premium" label={summaryLabels?.premium?.(premiumCount) ?? m.plural("releases.premiumMore", premiumCount)} onClick={expandPremium} /> :
              <ReleaseCard key={entry.key} card={entry.card} open={open && !pending} priority={index < eagerCount} onOpen={() => report(entry.card.id, { surface, position: entry.position })} cardProps={p} />)}
            {showFiltered && day.filtered_count > 0 && <ContentSummaryTile tileKey="filtered-summary" contentKind={summaryContentKind} count={day.filtered_count} open={open && !pending} cardProps={p} kind="filtered" filteredEntities={day.filtered_entities} label={summaryLabels?.filtered?.(day.filtered_count) ?? m.plural("releases.filteredMore", day.filtered_count)} onClick={(event) => { filterTrigger.current = event.currentTarget; setFiltersOpen(true); }} />}
          </ol>
          {visible < openContents.length && <div className="flex justify-center pt-5 pb-1"><Button type="button" variant="secondary" onClick={(event) => { reveal.prepare(event.detail === 0); setVisible((n) => Math.min(n + step, openContents.length)); }}>{m.t("contents.showMore")}</Button></div>}
        </div>
      </div>
      <ContentFilterDialog returnFocus={() => !pending && filterTrigger.current?.isConnected ? filterTrigger.current : dayHeading.current} open={filtersOpen} onOpenChange={setFiltersOpen} client={p.client} kinds={kinds} language={language} counts={day.filtered_entities ?? []} description={m.t("releases.filterContext", { date: label })} appearance={p.appearance} />
    </section>
  );
}


function ReleaseCard({ card, open, priority, onOpen, cardProps: p }: { card: Card; open: boolean; priority: boolean; onOpen: () => void; cardProps: ReleaseCardProps }) {
  const [viewport, visible] = useNearViewport({ margin: "0px", leaveMargin: "1200px 0px", eager: priority });
  return <li ref={viewport} data-release-key={card.id}>
    <ContentCard card={card} client={p.client} href={() => (p.href ? p.href(card) : card.path)} shape={p.shape} aspectRatio={p.aspectRatio} titlePosition={p.titlePosition} loadMedia={open && visible} priority={p.priority ?? priority} coverSizes={p.coverSizes} entityKinds={p.entityKinds} chips={p.chips} chipOverflow={p.chipOverflow} chipFit={p.chipFit} filterEntity={p.filterEntity} entityStyle={p.entityStyle} entityLayout={p.entityLayout} metadata={p.metadata} showCounts={p.showCounts} tiers={p.tiers} labels={p.labels} showChannel={p.showChannel} channelHref={p.channelHref} decorate={p.decorate} cardTitle={p.cardTitle} showLockBadge={p.showLockBadge} status={p.status} dimDisliked={p.dimDisliked} onOpen={onOpen} />
  </li>;
}
