import { cn } from "cn";
import { useMemo, useState } from "react";
import { popularQuery, type ContentQuery, type FeaturedWindow, type PopularQuery, type PopularWindow } from "../../client/discovery.js";
import { useMessages } from "../../i18n/context.js";
import type { MessageKey } from "../../i18n/messages.js";
import { useContents, type UseContents } from "../../react/discovery.js";
import { ContentKitUiRoot } from "../../scope.js";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "#ckui/ui/tabs";
import { CardGrid, cardListMode, type CardListProps } from "./grid.js";

const WINDOWS: readonly FeaturedWindow[] = ["week", "30d", "90d", "year", "all"];

export interface PopularContentGridProps extends Omit<CardListProps, "infinite"> {
  query: PopularQuery & { kind: string };
  /** The window shown: a featured one's tab, or any other window (a calendar month or year, a range of days) without a tab. The week by default. */
  window?: PopularWindow;
  onWindowChange?: (window: FeaturedWindow) => void;
  /** The featured windows offered as tabs, in order. */
  windows?: readonly FeaturedWindow[];
}

/** A kind's popular contents over a window, with a tab per featured window. */
export function PopularContentGrid({ query, window, onWindowChange, windows = WINDOWS, ...p }: PopularContentGridProps) {
  const m = useMessages();
  const [own, setOwn] = useState<FeaturedWindow>(windows[0] ?? "week");
  const current: PopularWindow = window ?? own;
  const selected = (windows as readonly string[]).includes(current) ? current : "custom";
  const q = useMemo(
    () => (windows.length ? popularQuery(current, { ...query, summary: query.summary ?? true, limit: query.limit ?? p.pageSize, mode: cardListMode(p.locked, query.mode) }) : null),
    [windows.length, current, query, p.pageSize, p.locked],
  );
  const list = useContents(q, { client: p.client });
  if (!q) return null;
  return (
    <ContentKitUiRoot appearance={p.appearance} className={cn("grid gap-4 text-sm", p.className)} data-ckui="popular-grid">
      <Tabs
        value={selected}
        onValueChange={(value) => {
          const w = windows.find((x) => x === value);
          if (!w) return;
          if (window === undefined) setOwn(w);
          onWindowChange?.(w);
        }}
        className="gap-4"
      >
        <TabsList
          variant="line"
          aria-label={m.t("listing.popularPeriod")}
          className="w-full flex-wrap items-stretch justify-start gap-x-4 gap-y-1 border-b border-border p-0 group-data-horizontal/tabs:h-auto"
        >
          {windows.map((w) => (
            <TabsTrigger
              key={w}
              value={w}
              className="h-auto min-h-10 max-w-full flex-none justify-start rounded-none px-0 py-2 text-start whitespace-normal wrap-anywhere after:bg-primary group-data-horizontal/tabs:after:bottom-[-2px]"
            >
              <span className="block first-letter:uppercase">{m.t(`listing.period_${w}` as MessageKey)}</span>
            </TabsTrigger>
          ))}
        </TabsList>
        <TabsContent value={selected}>
          <PopularGrid {...p} query={query} q={q} list={list} />
        </TabsContent>
      </Tabs>
    </ContentKitUiRoot>
  );
}

function PopularGrid({ query, q, list, ...p }: CardListProps & { query: PopularQuery; q: ContentQuery; list: UseContents }) {
  return (
    <CardGrid {...p} surface={p.surface ?? "popular"} list={list} render={JSON.stringify(q)} filterKinds={query.kind ? [query.kind] : undefined} filterLanguage={query.display_language ?? query.language} empty={p.empty} infinite />
  );
}
