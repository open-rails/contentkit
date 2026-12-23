import { Cancel01Icon, File01Icon, Folder01Icon, Image01Icon, Search01Icon, TagsIcon, UserIcon, Video01Icon } from "@hugeicons/core-free-icons";
import { HugeiconsIcon, type IconSvgElement } from "@hugeicons/react";
import { cn } from "cn";
import { useCallback, useContext, useEffect, useId, useMemo, useRef, useState, type KeyboardEvent, type RefObject } from "react";
import { createPortal } from "react-dom";
import type { ContentKitUiAppearance } from "../../appearance.js";
import type { ContentKitClient } from "../../client/client.js";
import type { EntityNameSource } from "../../client/entity-fields.js";
import type { Card, EntityCard } from "../../client/generated/wire.js";
import { isSameOriginUrl, safeUrl } from "../../client/safe-url.js";
import { useMessages } from "../../i18n/context.js";
import { ContentKitContext, useEntityName } from "../../react/context.js";
import { useKinds } from "../../react/entities.js";
import { useTypeahead, type TypeaheadLookupQuery } from "../../react/discovery.js";
import { useIsomorphicLayoutEffect as useLayoutEffect } from "../../react/use-isomorphic-layout-effect.js";
import { useContentScope } from "../../react/use-resource.js";
import { ContentKitUiRoot } from "../../scope.js";
import { Badge } from "#ckui/ui/badge";
import { Input } from "#ckui/ui/input";
import { labelOf, type Labels } from "../entities/parts.js";
import { RenditionImg } from "../rendition-img.js";
import { contentSubtitle } from "./content-label.js";
import { contentManager } from "../../locales/admin/en.js";

const WORDS = { ...contentManager };

export interface AdminQuickSearchProps {
  /** Content kinds for which the host offers an authorized editor. */
  contentKinds: readonly string[];
  /** Entity kinds for which the host offers an authorized editor. */
  entityKinds: readonly string[];
  /** An editor URL; returning undefined omits that suggestion. Public paths are never used. */
  contentHref: (item: Card) => string | undefined;
  entityHref: (entity: EntityCard) => string | undefined;
  defaultValue?: string;
  placeholder?: string;
  labels?: Labels;
  disabled?: boolean;
  /** Called after a navigable suggestion is chosen. */
  onSelect?: () => void;
  /** Optional host subtitle formatter for content suggestions. */
  formatSubtitle?: (item: Card) => string | undefined;
  /** Header portals below the field; dialog keeps suggestions in the layout. */
  presentation?: "inline" | "header" | "dialog";
  client?: ContentKitClient;
  className?: string;
  appearance?: ContentKitUiAppearance;
}

type Suggestion = { type: "content"; card: Card } | { type: "entity"; entity: EntityCard };
const suggestionKey = (s: Suggestion) => (s.type === "content" ? `c:${s.card.id}` : `g:${s.entity.id}`);
const suggestionKind = (s: Suggestion) => (s.type === "content" ? s.card.kind : s.entity.kind);
const suggestionNamer = (entityName: (entity: EntityNameSource) => string) => (s: Suggestion) =>
  s.type === "content" ? s.card.title || s.card.code : entityName(s.entity);

const TYPE_ICONS: Record<string, { icon: IconSvgElement; color: string }> = {
  channel: { icon: UserIcon, color: "text-blue-500 dark:text-blue-400" },
  artist: { icon: UserIcon, color: "text-blue-500 dark:text-blue-400" },
  series: { icon: Folder01Icon, color: "text-yellow-600 dark:text-yellow-400" },
  gallery: { icon: Image01Icon, color: "text-green-600 dark:text-green-400" },
  video: { icon: Video01Icon, color: "text-sky-500 dark:text-sky-400" },
  post: { icon: File01Icon, color: "text-purple-500 dark:text-purple-400" },
  blog: { icon: File01Icon, color: "text-purple-500 dark:text-purple-400" },
  poll: { icon: File01Icon, color: "text-purple-500 dark:text-purple-400" },
  character: { icon: UserIcon, color: "text-purple-500 dark:text-purple-400" },
  tag: { icon: TagsIcon, color: "text-orange-500 dark:text-orange-400" },
};

function useHeaderAnchor(open: boolean, enabled: boolean, root: RefObject<HTMLDivElement | null>, input: RefObject<HTMLInputElement | null>) {
  const [position, setPosition] = useState({ top: 0, left: 0, width: 0 });
  useLayoutEffect(() => {
    if (!open || !enabled || !root.current) return;
    const anchor = input.current ?? root.current;
    const view = root.current.ownerDocument.defaultView;
    if (!view) return;
    const measure = () => {
      const rect = anchor.getBoundingClientRect();
      setPosition({ top: Math.max(0, Math.min(view.innerHeight, rect.bottom + 4)), left: rect.left, width: rect.width });
    };
    measure();
    const observer = typeof ResizeObserver === "undefined" ? undefined : new ResizeObserver(measure);
    observer?.observe(anchor);
    view.addEventListener("resize", measure);
    view.addEventListener("scroll", measure, true);
    view.visualViewport?.addEventListener("resize", measure);
    view.visualViewport?.addEventListener("scroll", measure);
    return () => {
      observer?.disconnect();
      view.removeEventListener("resize", measure);
      view.removeEventListener("scroll", measure, true);
      view.visualViewport?.removeEventListener("resize", measure);
      view.visualViewport?.removeEventListener("scroll", measure);
    };
  }, [open, enabled, root, input]);
  return position;
}

function SearchTypeIcon({ kind }: { kind: string }) {
  const type = TYPE_ICONS[kind];
  return <HugeiconsIcon icon={type?.icon ?? Search01Icon} strokeWidth={2} className={cn("size-4 shrink-0", type?.color ?? "text-muted-foreground")} data-search-kind={kind} aria-hidden />;
}

/** Quick navigation to authorized editors over GET /v1/manage/search-suggestions. */
export function AdminQuickSearch(p: AdminQuickSearchProps) {
  const { client, scope } = useContentScope(p.client);
  const disabled = p.disabled || (p.contentKinds.length === 0 && p.entityKinds.length === 0);
  const targets = JSON.stringify([p.contentKinds, p.entityKinds]);
  const [boundary, setBoundary] = useState({ client, scope, disabled, targets, key: 0 });
  let current = boundary;
  if (boundary.client !== client || boundary.scope !== scope || boundary.disabled !== disabled || boundary.targets !== targets) {
    current = { client, scope, disabled, targets, key: boundary.key + 1 };
    setBoundary(current);
  }
  return <QuickSearch key={current.key} {...p} client={client} disabled={disabled} />;
}

function QuickSearch({ contentKinds, entityKinds, contentHref, entityHref, formatSubtitle, ...p }: AdminQuickSearchProps & { client: ContentKitClient }) {
  const suggestionName = suggestionNamer(useEntityName());
  const { t, error } = useMessages(WORDS);
  const { kinds: model } = useKinds({ client: p.client });
  const id = useId();
  const navigate = useContext(ContentKitContext)?.navigate;
  const [text, setText] = useState(p.defaultValue ?? "");
  const [open, setOpen] = useState(false);
  const [active, setActive] = useState<string | null>();
  const root = useRef<HTMLDivElement>(null);
  const panel = useRef<HTMLDivElement>(null);
  const input = useRef<HTMLInputElement>(null);
  const header = p.presentation === "header";
  const dialog = p.presentation === "dialog";
  const anchor = useHeaderAnchor(open, header, root, input);
  const { top } = anchor;
  const empty = !text.trim();

  // AdminQuickSearch remounts QuickSearch whenever the serialized kinds change;
  // keep latest props in a ref so inline arrays/callbacks never reset useTypeahead.
  const latest = useRef({ contentKinds, entityKinds });
  latest.current = { contentKinds, entityKinds };

  const request = useCallback(async (query: TypeaheadLookupQuery, signal: AbortSignal) => {
    const { contentKinds: ck, entityKinds: ek } = latest.current;
    return p.client.discovery.adminSuggestions({
      q: query.q,
      display_language: query.display_language,
      content_kinds: ck,
      entity_kinds: ek,
      include_contents: ck.length > 0,
      include_entities: ek.length > 0,
      limit: query.limit,
    }, signal);
  }, [p.client]);

  const found = useTypeahead(text, { client: p.client, request, minLength: p.disabled ? Infinity : 1 });
  const current = found.query === text.trim();
  const visible = useMemo<Suggestion[]>(() => {
    if (empty || !current) return [];
    const contents: Suggestion[] = found.contents
      .filter((item) => contentKinds.includes(item.kind) && !!contentHref(item))
      .map((card) => ({ type: "content", card }));
    const entities: Suggestion[] = found.entities
      .filter((entity) => entityKinds.includes(entity.kind) && !!entityHref(entity))
      .map((entity) => ({ type: "entity", entity }));
    return header ? [...contents, ...entities] : [...entities, ...contents];
  }, [empty, current, header, found.contents, found.entities, contentKinds, entityKinds, contentHref, entityHref]);

  const activeIndex = active === null ? Math.min(0, visible.length - 1) : visible.findIndex((s) => suggestionKey(s) === active);
  const selected = visible[activeIndex];
  const suggestionHref = (s: Suggestion) => safeUrl(s.type === "content" ? contentHref(s.card) : entityHref(s.entity));
  const activate = (index: number) => {
    const suggestion = visible[index];
    setActive(suggestion ? suggestionKey(suggestion) : index >= 0 ? null : undefined);
  };
  const loading = !empty && (!current || found.loading);

  useEffect(() => {
    if (!open) return;
    const outside = (event: PointerEvent) => {
      if (!root.current?.contains(event.target as Node) && !panel.current?.contains(event.target as Node)) setOpen(false);
    };
    document.addEventListener("pointerdown", outside);
    return () => document.removeEventListener("pointerdown", outside);
  }, [open]);

  const reveal = () => {
    if (!p.disabled) setOpen(true);
  };
  const go = (s: Suggestion) => {
    const url = suggestionHref(s);
    setOpen(false);
    if (!url) return;
    p.onSelect?.();
    if (navigate && isSameOriginUrl(url)) navigate(url);
    else location.assign(url);
  };
  const panelKeyDown = (event: KeyboardEvent) => {
    if (event.key !== "Escape") return;
    event.preventDefault();
    input.current?.focus();
    setOpen(false);
    setActive(undefined);
  };

  const results = (
    <>
      <ul id={`${id}-list`} role="listbox" aria-label={t("contents.suggestions")} className={cn("grid min-w-0 grid-cols-1", header && "gap-0.5")}>
        {visible.map((s, i) => {
          const kindSpec = s.type === "content" ? model?.kinds[s.card.kind] : undefined;
          const presentation = kindSpec?.presentation;
          const isLandscape = s.type === "content" && (presentation === "player" || s.card.kind === "video");
          const formatNumber = (n: string) =>
            presentation === "player" || s.type === "content" && s.card.kind === "video"
              ? t("contents.episode", { n })
              : presentation === "reader"
                ? t("contents.chapter", { n })
                : `#${n}`;
          const subtitle = s.type === "content"
            ? (formatSubtitle ? formatSubtitle(s.card) : contentSubtitle(s.card, s.card.version, formatNumber))
            : undefined;
          const cover = s.type === "content" ? (s.card.cover?.length ? s.card.cover : s.card.fallback_cover) : undefined;
          const name = suggestionName(s);
          const fullName = subtitle ? `${name} · ${subtitle}` : name;
          const statusLabel = s.type === "content"
            ? (s.card.deleted ? t("contentManager.deleted") : s.card.published_at ? t("contentEditor.live") : t("contentManager.draft"))
            : undefined;
          const thumbBox = isLandscape ? "h-9 w-16" : "h-10 w-8";
          const thumbFallback = (
            <span className="grid size-full place-items-center" data-ckui="suggestion-fallback">
              <SearchTypeIcon kind={suggestionKind(s)} />
            </span>
          );
          return (
          <li
            key={suggestionKey(s)}
            id={`${id}-${i}`}
            role="option"
            aria-label={header ? `${labelOf(p.labels, suggestionKind(s))} ${fullName}` : undefined}
            aria-selected={i === activeIndex}
            data-ckui="suggestion"
            data-type={s.type}
            className={cn(
              "relative flex min-w-0 cursor-pointer items-center overflow-hidden",
              header
                ? "gap-3 rounded-lg px-2 py-1.5 text-sm font-medium hover:bg-foreground/10"
                : dialog
                  ? "min-h-11 gap-3 rounded-md p-2 text-sm hover:bg-accent hover:text-accent-foreground"
                  : "gap-2 px-2 py-1.5",
              i === activeIndex && (header ? "bg-foreground/15" : "bg-accent text-accent-foreground"),
            )}
            onMouseEnter={() => setActive(suggestionKey(s))}
            onMouseDown={(e) => e.preventDefault()}
          >
            <a
              href={suggestionHref(s)}
              className="absolute inset-0 z-10"
              aria-label={fullName}
              onMouseDown={(e) => e.stopPropagation()}
              onClick={(e) => {
                const url = safeUrl(e.currentTarget.getAttribute("href"));
                if (e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return;
                e.preventDefault();
                setOpen(false);
                p.onSelect?.();
                if (!url) return;
                if (navigate && isSameOriginUrl(url)) navigate(url);
                else location.assign(url);
              }}
            />
            {header ? (
              <>
                {s.type === "content" ? (
                  <span className={cn(thumbBox, "shrink-0 overflow-hidden rounded bg-muted")} data-ckui="suggestion-thumb" data-landscape={isLandscape ? "true" : undefined}>
                    <RenditionImg outputs={cover} alt="" fit="cover" sizes={isLandscape ? "64px" : "40px"} className="size-full" fallback={thumbFallback} />
                  </span>
                ) : (
                  <span className="grid h-10 w-8 shrink-0 place-items-center">
                    <SearchTypeIcon kind={suggestionKind(s)} />
                  </span>
                )}
                <span className="min-w-0 flex-1 truncate">
                  <span>{name}</span>
                  {subtitle && <span className="font-normal text-muted-foreground" data-ckui="suggestion-subtitle"> · {subtitle}</span>}
                </span>
                {statusLabel && (
                  <Badge variant={s.type === "content" && s.card.deleted ? "destructive" : "outline"} className="shrink-0 text-[11px]" data-ckui="suggestion-status">
                    {statusLabel}
                  </Badge>
                )}
                <span className={cn("max-w-24 shrink-0 truncate text-xs font-normal text-muted-foreground", s.type === "content" && "sr-only")}>
                  {labelOf(p.labels, suggestionKind(s))}
                </span>
              </>
            ) : s.type === "content" ? (
              <>
                <span className={cn(thumbBox, "shrink-0 overflow-hidden rounded bg-muted")} data-ckui="suggestion-thumb" data-landscape={isLandscape ? "true" : undefined}>
                  <RenditionImg outputs={cover} alt="" fit="cover" sizes={isLandscape ? "64px" : "40px"} className="size-full" fallback={thumbFallback} />
                </span>
                <span className="min-w-0 flex-1 truncate">
                  <span>{name}</span>
                  {subtitle && <span className="text-muted-foreground" data-ckui="suggestion-subtitle"> · {subtitle}</span>}
                </span>
                {statusLabel && (
                  <Badge variant={s.card.deleted ? "destructive" : "outline"} className="shrink-0 text-[11px]" data-ckui="suggestion-status">
                    {statusLabel}
                  </Badge>
                )}
              </>
            ) : (
              <>
                <span className="min-w-0 flex-1 truncate">{name}</span>
                <span className="max-w-24 shrink-0 truncate text-xs text-muted-foreground">{labelOf(p.labels, suggestionKind(s))}</span>
              </>
            )}
          </li>
          );
        })}
      </ul>
      {loading ? (
        <div role="status" className={cn("text-muted-foreground", header ? "flex justify-center py-4" : dialog ? "px-2 py-8 text-center" : "px-3 py-2")}>
          {header ? (
            <>
              <span className="size-6 animate-spin rounded-full border-2 border-muted border-t-foreground motion-reduce:animate-none" aria-hidden />
              <span className="sr-only">{t("contents.loading")}</span>
            </>
          ) : (
            t("contents.loading")
          )}
        </div>
      ) : !empty && found.error ? (
        <p role="alert" className={cn("px-3 py-2 text-destructive", (header || dialog) && "px-2 py-8 text-center")}>
          {error(found.error)}
        </p>
      ) : (
        visible.length === 0 && (
          <div role="status" className={cn("text-muted-foreground", header ? "px-2 py-3" : dialog ? "px-2 py-8 text-center" : "px-3 py-2")}>
            <p>{t(empty ? "contents.searchHint" : "contents.noResults", { q: text.trim() })}</p>
          </div>
        )
      )}
    </>
  );

  return (
    <ContentKitUiRoot
      ref={root}
      appearance={p.appearance}
      className={cn("relative text-sm", dialog && "flex min-h-0 flex-col gap-4", p.className)}
      data-ckui="search-box"
      onBlur={(event) => {
        if (!event.currentTarget.contains(event.relatedTarget) && !panel.current?.contains(event.relatedTarget)) setOpen(false);
      }}
    >
      <form
        role="search"
        className="relative shrink-0"
        onSubmit={(e) => {
          e.preventDefault();
          if (p.disabled) return;
          if (open && selected) return go(selected);
          if (!text.trim()) {
            input.current?.focus();
            reveal();
          }
        }}
      >
        {header ? (
          <button
            type="submit"
            disabled={p.disabled}
            onMouseDown={(e) => e.preventDefault()}
            className="absolute top-1/2 left-2.5 -translate-y-1/2 rounded text-muted-foreground after:absolute after:-inset-y-3 after:-start-2.5 after:-end-1.5 hover:text-foreground focus-visible:outline-2 focus-visible:outline-ring"
            aria-label={t("contents.search")}
          >
            <HugeiconsIcon icon={Search01Icon} strokeWidth={2} className="size-4" aria-hidden />
          </button>
        ) : (
          <HugeiconsIcon
            icon={Search01Icon}
            strokeWidth={2}
            className={cn("pointer-events-none absolute top-1/2 left-2.5 size-4 -translate-y-1/2 text-muted-foreground", dialog && "left-3.5 size-4.5")}
            aria-hidden
          />
        )}
        <Input
          ref={input}
          type={header ? "text" : "search"}
          role="combobox"
          aria-label={t("contents.search")}
          aria-expanded={open}
          aria-controls={`${id}-list`}
          aria-activedescendant={open && selected ? `${id}-${activeIndex}` : undefined}
          aria-autocomplete="list"
          autoComplete="off"
          disabled={p.disabled}
          className={cn(
            "h-9 ps-8",
            dialog && "h-12 border-border bg-background ps-10 text-base shadow-none focus-visible:ring-2 focus-visible:ring-ring/25 md:text-base dark:bg-background",
            header && "rounded-full border-border/50 bg-foreground/10 pe-9 text-base shadow-none focus-visible:border-foreground/20 focus-visible:ring-2 focus-visible:ring-ring/25 md:text-base",
          )}
          value={text}
          placeholder={p.placeholder ?? t("contents.searchPlaceholder")}
          onChange={(e) => {
            setText(e.target.value);
            setOpen(true);
            setActive(undefined);
          }}
          onFocus={reveal}
          onClick={reveal}
          onKeyDown={(e) => {
            if (e.key === "Escape") {
              e.preventDefault();
              setOpen(false);
              setActive(undefined);
              return;
            }
            if (e.key === "ArrowDown") {
              e.preventDefault();
              reveal();
              activate(open ? Math.min(visible.length - 1, activeIndex + 1) : 0);
            } else if (e.key === "ArrowUp" && open) {
              e.preventDefault();
              activate(Math.max(-1, activeIndex - 1));
            }
          }}
        />
        {header && (text || open) && (
          <button
            type="button"
            disabled={p.disabled}
            className="absolute top-1/2 right-2.5 -translate-y-1/2 rounded p-0.5 text-muted-foreground after:absolute after:-inset-2.5 hover:text-foreground focus-visible:outline-2 focus-visible:outline-ring"
            aria-label={text ? t("contents.clearSearch") : t("contents.closeSearch")}
            onMouseDown={(event) => event.preventDefault()}
            onClick={() => {
              input.current?.focus();
              setActive(undefined);
              if (text) {
                setText("");
                setOpen(true);
              } else {
                setOpen(false);
              }
            }}
          >
            <HugeiconsIcon icon={Cancel01Icon} strokeWidth={2} className="size-4" aria-hidden />
          </button>
        )}
      </form>
      {open &&
        (header ? (
          createPortal(
            <ContentKitUiRoot appearance={p.appearance} className="fixed inset-x-0 bottom-0 z-[70] text-sm" style={{ top }} data-ckui="search-layer">
              <div className="absolute inset-0 bg-black/30" data-ckui="search-backdrop" aria-hidden />
              <div
                ref={panel}
                style={{ width: anchor.width, marginLeft: anchor.left }}
                className="relative origin-top animate-[search-expand_300ms_ease-out] rounded-xl border border-border bg-popover text-popover-foreground shadow-2xl transition-none motion-reduce:animate-none"
                data-ckui="search-panel"
                onKeyDown={panelKeyDown}
              >
                <div className="w-full p-2">
                  <div className="[--search-max-height:70vh] overflow-y-auto md:[--search-max-height:60vh]" style={{ maxHeight: `min(var(--search-max-height), calc(100dvh - ${top}px - 1.875rem))` }}>
                    <div>{results}</div>
                  </div>
                </div>
              </div>
            </ContentKitUiRoot>,
            document.body,
          )
        ) : (
          <div
            ref={panel}
            className={cn(
              "absolute top-full z-20 mt-1 grid max-h-96 w-full overflow-auto rounded-md border border-border bg-popover py-1 text-popover-foreground shadow-md",
              dialog && "relative top-auto z-auto m-0 block min-h-[min(9rem,20dvh)] max-h-[min(24rem,50dvh)] border-0 bg-transparent p-2 shadow-none overscroll-contain",
            )}
            data-ckui="search-panel"
            onKeyDown={panelKeyDown}
          >
            {results}
          </div>
        ))}
    </ContentKitUiRoot>
  );
}
