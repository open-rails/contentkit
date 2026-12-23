import { useEntityName } from "../../react/context.js";
import { FavouriteIcon, LockIcon, SparklesIcon, ThumbsUpIcon, Tick02Icon, Video01Icon } from "@hugeicons/core-free-icons";
import { HugeiconsIcon } from "@hugeicons/react";
import { ReleaseNotice } from "./release-notice.js";
import { cn } from "cn";
import { ChannelAvatar, ChannelLink, type ChannelLike } from "../channels/parts.js";
import { Fragment, lazy, Suspense, useCallback, useContext, useLayoutEffect, useRef, useState, type CSSProperties, type MouseEvent, type ReactNode } from "react";
import type { Card, CardAccess, Chip as EntityChip } from "../../client/generated/wire.js";
import type { ContentKitClient } from "../../client/client.js";
import { ratio } from "../../client/aspect.js";
import { useLanguageName, useMessages } from "../../i18n/context.js";
import type { Translator } from "../../i18n/messages.js";
import { ContentKitContext } from "../../react/context.js";
import { usePresets } from "../../react/public.js";
import { Badge } from "#ckui/ui/badge";
const HoverPreview = lazy(() => import("../hover-preview.js").then((m) => ({ default: m.HoverPreview })));
import { RenditionImg } from "../rendition-img.js";
import { RelativeTime } from "../social/feedback.js";
import { labelOf, type Labels } from "../entities/parts.js";

export interface ContentCardProps {
  card: Card;
  /** Overrides the provider's client for this card's public media configuration. */
  client?: ContentKitClient;
  /** The card's link; default its canonical path. */
  href?: (card: Card) => string | undefined;
  /** Before the card's link is followed: a click signal. */
  onOpen?: (card: Card) => void;
  /** Fallback cover shape when the server declares no preset aspect. Default portrait (3:4). */
  shape?: "portrait" | "landscape";
  /** A CSS aspect ratio overriding shape, such as "182 / 260". */
  aspectRatio?: CSSProperties["aspectRatio"];
  /** Place the title below the cover (default), or over its bottom gradient. */
  titlePosition?: "below" | "cover";
  /** Mount images and previews. False keeps the card's text and reserved cover space. */
  loadMedia?: boolean;
  /** Prioritize cover loading (loading="eager", fetchPriority="high") for above-the-fold LCP cards. Default false. */
  priority?: boolean;
  /** Responsive image sizes attribute for the cover image. */
  coverSizes?: string;
  /** The group kinds whose chips show, in order; default every kind the card names. */
  entityKinds?: readonly string[];
  /** Chips per group kind, or `{ base, lg }` to show a different number from the lg breakpoint. Default 3. */
  chips?: number | { base: number; lg: number };
  /** After a kind's chips, a "+N" chip counting the ones left out. Default false. */
  chipOverflow?: boolean;
  /** Inline chips on one line, as many whole chips as fit (at least one); the "+N" counts the rest. Default false. */
  chipFit?: boolean;
  /** Select which entity chips appear, before the per-kind chip limit. */
  filterEntity?: (entity: EntityChip, kind: string) => boolean;
  /** Bordered chips (default) or plain linked text. */
  entityStyle?: "chips" | "text";
  /** One inline list (default), or a separate row for each group kind. */
  entityLayout?: "inline" | "rows";
  /** Metadata fields to show; omitted fields keep their defaults. */
  metadata?: CardMetadata;
  /** A single metadata line and text entities; an unavailable cover falls back to the card's `fallback_cover`. */
  compactVideo?: boolean;
  /** Show like and favorite totals. Default true. */
  showCounts?: boolean;
  /** Tiers the site sells, so a lock names them; others show as "for sale". */
  tiers?: readonly string[];
  /** Display names of kinds, traits and tiers by identifier. */
  labels?: Labels;
  /** Show the original channel; defaults true, including reposted content. */
  showChannel?: boolean;
  /** The original channel's link; default its canonical path. */
  channelHref?: (g: ChannelLike) => string | undefined;
  /** Over the cover: the host's badges for the card, placed in the cover's box; clicks reach the card. */
  decorate?: (card: Card) => ReactNode;
  /** The title the card shows, e.g. without a prefix its entity rows repeat; default its title, else its code. */
  cardTitle?: (card: Card) => string;
  /** Mark updated, completed and (for staff) deleted cards over the cover. Default true; false when the host draws cardStatus itself. */
  status?: boolean;
  /** Show the cover lock label, for every card or per card. False lets host badges replace it; accessible lock text remains. */
  showLockBadge?: boolean | ((card: Card) => boolean);
  /** Dim the cover of what the reader disliked. Default true. */
  dimDisliked?: boolean;
  /** Below the meta line: the host's own. */
  children?: ReactNode;
  className?: string;
}

export interface CardMetadata {
  languages?: boolean;
  /** True shows all traits; an array selects specific trait identifiers. */
  traits?: boolean | readonly string[];
  pages?: boolean;
  duration?: boolean;
  /** Entity kinds named last in the meta line: the first entity of the first kind the card has, linked. */
  entities?: readonly string[];
}

/** What a card says about the reader's standing and the work's state. */
export interface CardStatus {
  /** A newer version since the reader last read it, else within the last two weeks. */
  updated: boolean;
  completed: boolean;
  /** Only staff and the item's creators are told. */
  deleted: boolean;
  disliked: boolean;
}

const RECENT_MS = 14 * 24 * 60 * 60 * 1000;

export function cardStatus(card: Card, now = Date.now()): CardStatus {
  const updated = card.updated_at ? Date.parse(card.updated_at) : NaN;
  const read = card.viewer?.last_read_at ? Date.parse(card.viewer.last_read_at) : NaN;
  return {
    updated: Number.isFinite(updated) && (Number.isFinite(read) ? updated > read : now - updated < RECENT_MS),
    completed: !!card.viewer?.completed,
    deleted: !!card.deleted,
    disliked: card.viewer?.reaction === -1,
  };
}

/** Select individual status marks; omitted marks remain visible. */
export interface CardStatusOptions {
  updated?: boolean;
  completed?: boolean;
  deleted?: boolean;
}

/** Quiet marks for a card's status: updated, completed and deleted. */
export function CardStatusBadges({ card, show, className }: { card: Card; show?: CardStatusOptions; className?: string }) {
  const { t } = useMessages();
  const state = cardStatus(card);
  const st = {
    updated: state.updated && show?.updated !== false,
    completed: state.completed && show?.completed !== false,
    deleted: state.deleted && show?.deleted !== false,
  };
  if (!st.updated && !st.completed && !st.deleted) return null;
  const icon = "size-4 text-white drop-shadow-[0_0_3px_rgba(0,0,0,0.9)]";
  return (
    <span className={cn("pointer-events-none flex items-center gap-1.5", className)} data-ckui="card-status">
      {st.deleted && <span className="rounded-md bg-background/85 px-1.5 py-0.5 text-xs font-medium text-foreground shadow-sm">{t("contents.deleted")}</span>}
      {st.updated && <HugeiconsIcon icon={SparklesIcon} strokeWidth={2} className={icon} role="img" aria-label={t("contents.updated")} />}
      {st.completed && <HugeiconsIcon icon={Tick02Icon} strokeWidth={2.5} className={icon} role="img" aria-label={t("contents.completed")} />}
    </span>
  );
}

/** The host's badges over a cover. */
function Decorations({ card, decorate, aboveTitle }: { card: Card; decorate?: (card: Card) => ReactNode; aboveTitle?: boolean }) {
  const badges = decorate?.(card);
  if (badges == null || badges === false) return null;
  return (
    <span className={cn("pointer-events-none absolute inset-0", aboveTitle && "z-20")} data-ckui="card-decorations">
      {badges}
    </span>
  );
}

const compact = (n: number, language?: string) => new Intl.NumberFormat(language, { notation: "compact", maximumFractionDigits: 1 }).format(n);

/** Why a card is locked, without copying prices from the billing catalog. */
export function lockLabel(m: Translator, a: CardAccess, tiers: readonly string[] = [], labels?: Labels): string | null {
  if (a.allowed) return null;
  if (a.unknown) return m.t("contents.unknownAccess");
  const tier = a.sell?.find((k) => tiers.includes(k));
  if (tier) return labelOf(labels, tier);
  if (a.sell?.some((k) => k.includes(":group:"))) return m.t("contents.members");
  return m.t("contents.locked");
}

/** A link followed in-app through the provider's navigate. */
function useLink(url: string | undefined, before?: () => void) {
  const navigate = useContext(ContentKitContext)?.navigate;
  return useCallback(
    (e: MouseEvent<HTMLAnchorElement>) => {
      if (e.defaultPrevented || e.button !== 0) return;
      const target = e.currentTarget.getAttribute("href") ?? url ?? "";
      before?.();
      if (!navigate || !url || e.defaultPrevented || e.button !== 0 || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return;
      e.preventDefault();
      navigate(target);
    },
    [navigate, url, before],
  );
}

const DEFAULT_CARD_SIZES = "(max-width: 639px) 50vw, (max-width: 1023px) 33vw, 240px";

/** One content in a listing: cover (a video the reader opens previews over it on hover), title, version, groups, counts, the reader's progress and why it is locked; what its kind's locked view hides is absent. */
export function ContentCard({ card, client, href, onOpen, shape = "portrait", aspectRatio, titlePosition = "below", loadMedia = true, priority = false, coverSizes, entityKinds, chips = 3, chipOverflow = false, chipFit = false, filterEntity, entityStyle = "chips", entityLayout = "inline", metadata, compactVideo = false, showCounts = true, tiers, labels, showChannel = true, channelHref, decorate, cardTitle, showLockBadge = true, status = true, dimDisliked = true, children, className }: ContentCardProps) {
  const m = useMessages();
  const entityDisplayName = useEntityName();
  const { presets } = usePresets({ client });
  const coverAspect = aspectRatio ?? ratio(presets.find((p) => p.kind === card.kind && p.name === "cover")?.aspect);
  const { t } = m;
  const languageName = useLanguageName();
  const url = href ? href(card) : card.path;
  const open = useCallback(() => onOpen?.(card), [onOpen, card]);
  const onClick = useLink(url, open);
  const lock = lockLabel(m, card.access, tiers, labels);
  const showCoverLock = typeof showLockBadge === "function" ? showLockBadge(card) : showLockBadge;
  const st = cardStatus(card);
  const dim = dimDisliked && st.disliked;
  const v = card.version;
  const progress = card.viewer?.completed ? 1 : card.viewer && card.viewer.progress_max > 0 ? Math.min(1, card.viewer.progress / card.viewer.progress_max) : 0;
  const kinds = entityKinds ?? Object.keys(card.entities);
  const limit = typeof chips === "number" ? { base: chips, lg: chips } : chips;
  const entityGroups = kinds.map((kind) => {
    const all = (card.entities[kind] ?? []).filter((entity) => !filterEntity || filterEntity(entity, kind));
    return { kind, entities: all.slice(0, Math.max(limit.base, limit.lg)), total: all.length };
  }).filter(({ entities }) => entities.length > 0);
  const minutes = v.duration_ms ? Math.round(v.duration_ms / 60_000) : 0;
  const selectedTraits = metadata?.traits;
  const traits = selectedTraits === false ? [] : Array.isArray(selectedTraits) ? v.traits.filter((trait) => selectedTraits.includes(trait)) : v.traits;
  const metaEntity = metadata?.entities?.map((kind) => (card.entities[kind] ?? []).filter((entity) => !filterEntity || filterEntity(entity, kind)).map((entity) => ({ ...entity, kind }))[0]).find(Boolean);
  const entityMeta = metaEntity ? <MetaLink key="group" url={metaEntity.path} name={entityDisplayName(metaEntity)} /> : null;
  const compactChannel = compactVideo && showChannel ? card.channel : undefined;
  const meta: ReactNode[] = [
    ...(compactVideo ? [entityMeta, ...traits.map((trait) => labelOf(labels, trait))] : []),
    ...(metadata?.languages === false ? [] : v.languages.map(languageName)),
    metadata?.pages !== false && v.pages ? m.plural("contents.pages", v.pages) : null,
    metadata?.duration !== false && minutes ? m.plural("contents.minutes", minutes) : null,
    !compactVideo && entityMeta,
    compactChannel && <MetaLink key="channel" url={channelHref ? channelHref(compactChannel) : compactChannel.path} name={compactChannel.name || compactChannel.slug} />,
  ].filter(Boolean);
  const title = cardTitle?.(card) || card.title || card.code;
  const entityClassName = cn("flex flex-wrap", entityStyle === "text" ? "gap-x-[0.3em] gap-y-1 [&>li:not(:last-child)]:after:text-muted-foreground [&>li:not(:last-child)]:after:content-[',']" : "gap-1");
  // A chip past one breakpoint's limit shows only at the other.
  const atWidth = (i: number) => i < limit.base && i < limit.lg ? undefined : i < limit.base ? "lg:hidden" : "hidden lg:list-item";
  const overflowItems = (kind: string, total: number) => {
    if (!chipOverflow) return [];
    const base = total - Math.min(total, limit.base);
    const lg = total - Math.min(total, limit.lg);
    const more = (n: number, className?: string) => <li key={`${kind}:more:${className ?? ""}`} data-kind={kind} data-ckui="card-chip-more" className={className}>
      <span aria-hidden><Chip name={`+${n}`} variant={entityStyle} /></span>
      <span className="sr-only">{m.plural("contents.moreChips", n)}</span>
    </li>;
    if (base === lg) return base > 0 ? [more(base)] : [];
    return [base > 0 && more(base, "lg:hidden"), lg > 0 && more(lg, "hidden lg:list-item")].filter(Boolean);
  };
  const entityItems = (kind: string, entities: EntityChip[], total: number) => [
    ...entities.map((entity, i) => <li key={`${kind}:${entity.id}`} data-kind={kind} className={atWidth(i)}><Chip url={entity.path} name={entityDisplayName({ ...entity, kind })} variant={entityStyle} /></li>),
    ...overflowItems(kind, total),
  ];
  const fitting = chipFit && entityLayout === "inline";
  const chipTotal = entityGroups.reduce((n, g) => n + g.total, 0);
  const fittedCandidates = fitting
    ? entityGroups.flatMap(({ kind, entities }) =>
        entities.map((entity, i) => ({
          key: `${kind}:${entity.id}`,
          kind,
          url: entity.path,
          name: entityDisplayName({ ...entity, kind }),
          bpClass: atWidth(i),
        })),
      )
    : [];
  const entityList = entityGroups.length > 0 ? entityLayout === "rows" ? (
    <div className="grid gap-1" data-ckui="card-entities" data-layout="rows">
      {entityGroups.map(({ kind, entities, total }) => <ul key={kind} className={entityClassName} aria-label={labelOf(labels, kind)} data-ckui="card-entity-row" data-kind={kind}>{entityItems(kind, entities, total)}</ul>)}
    </div>
  ) : fitting ? (
    <FittedChipRow
      candidates={fittedCandidates}
      chipTotal={chipTotal}
      shownBase={entityGroups.reduce((n, g) => n + Math.min(g.entities.length, limit.base), 0)}
      shownLg={entityGroups.reduce((n, g) => n + Math.min(g.entities.length, limit.lg), 0)}
      chipOverflow={chipOverflow}
      entityStyle={entityStyle}
      m={m}
    />
  ) : (
    <ul className={entityClassName} data-ckui="card-entities" data-layout="inline">
      {entityGroups.flatMap(({ kind, entities, total }) => entityItems(kind, entities, total))}
    </ul>
  ) : null;
  const metaLine = meta.length > 0 && <p className={cn("text-xs text-muted-foreground", compactVideo ? "truncate" : "line-clamp-2 break-words")} data-ckui="card-meta">
    {meta.map((item, i) => <Fragment key={i}>
      {i > 0 && <><span className="sr-only"> · </span><span className="mx-1.5 mb-px inline-block size-[3px] rounded-full bg-current align-middle" aria-hidden data-ckui="card-meta-dot" /></>}
      {item}
    </Fragment>)}
  </p>;
  const titleLink = <a href={url} onClick={onClick} className={cn("text-lg leading-snug font-medium break-words focus-visible:underline sm:text-xl", titlePosition === "cover" ? "absolute inset-x-0 bottom-0 z-10 bg-linear-to-t from-black/90 via-black/60 to-transparent px-3 pt-10 pb-3 text-white hover:underline" : "hover:underline")} data-ckui="card-title">
    <span className="line-clamp-2">{title}</span>
    {lock && <span className="sr-only"> ({lock})</span>}
    {dim && <span className="sr-only"> ({t("contents.disliked")})</span>}
  </a>;
  const [article, setArticle] = useState<HTMLElement | null>(null);
  return (
    <article ref={setArticle} className={cn("group/card relative isolate grid content-start gap-2", className)} data-ckui="content-card" data-id={card.id} data-locked={lock ? "" : undefined} lang={card.language || undefined}>
      <div className="relative overflow-hidden rounded-lg" data-ckui="card-cover">
        <a href={url} onClick={onClick} className="relative block overflow-hidden rounded-lg bg-muted" tabIndex={-1} aria-hidden>
          <div data-ckui="card-cover-frame" data-disliked={dim || undefined} className={cn(coverAspect === undefined && (shape === "landscape" ? "aspect-video" : "aspect-[3/4]"), "transition-[opacity,filter]", dim && "opacity-50 brightness-75", st.deleted && "opacity-60 grayscale")} style={coverAspect === undefined ? undefined : { aspectRatio: coverAspect }}>
            {loadMedia ? <RenditionImg
              outputs={card.cover}
              alt=""
              fit="cover"
              skeleton
              loading={priority ? "eager" : "lazy"}
              fetchPriority={priority ? "high" : undefined}
              sizes={coverSizes ?? DEFAULT_CARD_SIZES}
              className="size-full transition-transform group-hover/card:scale-[1.02]"
              fallback={compactVideo
                ? <VideoCoverFallback card={card} priority={priority} sizes={coverSizes ?? DEFAULT_CARD_SIZES} />
                : <span className="grid size-full place-items-center text-2xl font-semibold text-muted-foreground">{title.charAt(0).toUpperCase()}</span>}
            /> : <span className="block size-full bg-muted" aria-hidden />}
          </div>
          {loadMedia && v.hls && (
            <Suspense fallback={null}>
              <HoverPreview item={{ kind: card.kind, id: v.id }} dir={v.hls} duration={v.duration_ms ? v.duration_ms / 1000 : undefined} available={card.access.allowed} target={article} client={client} />
            </Suspense>
          )}
          {showCoverLock && lock && (
            <span className="absolute top-2 left-2 inline-flex items-center gap-1 rounded-md bg-background/85 px-1.5 py-0.5 text-xs font-medium text-foreground shadow-sm" data-ckui="card-lock">
              <HugeiconsIcon icon={LockIcon} strokeWidth={2} className="size-3.5" aria-hidden />
              {lock}
            </span>
          )}
          {progress > 0 && (
            <span className={cn("absolute inset-x-0 bottom-0 h-1 bg-background/60", titlePosition === "cover" && "z-20")} data-ckui="card-progress">
              <span className="block h-full bg-primary" style={{ width: `${Math.round(progress * 100)}%` }} />
            </span>
          )}
        </a>
        {titlePosition === "cover" && titleLink}
        {status && <CardStatusBadges card={card} className={cn("absolute right-2 z-20", titlePosition === "cover" ? "top-2" : "bottom-2.5")} />}
        {loadMedia && <Decorations card={card} decorate={decorate} aboveTitle={titlePosition === "cover"} />}
      </div>
      <div className="grid gap-1">
        {titlePosition === "below" && titleLink}
        {!compactVideo && entityStyle === "text" && entityList}
        {!compactVideo && showChannel && card.channel && <ChannelChip channel={card.channel} href={channelHref} loadMedia={loadMedia} />}
        {!compactVideo && traits.length > 0 && <div className="flex flex-wrap gap-1" data-ckui="card-traits">
          {traits.map((trait) => <Badge key={trait} variant="outline" className="h-auto rounded-md text-sm text-muted-foreground" data-ckui="card-trait" data-trait={trait}>{labelOf(labels, trait)}</Badge>)}
        </div>}
        {metaLine}
        {!card.access.allowed && <ReleaseNotice releases={card.access.releases} />}
        
        {(compactVideo || entityStyle === "chips") && entityList}
        {showCounts && (card.counts.favorites !== undefined || card.counts.likes !== undefined) && (
          <p className="flex items-center gap-3 text-xs text-muted-foreground tabular-nums" data-ckui="card-counts">
            {card.counts.favorites !== undefined && (
              <span className="inline-flex items-center gap-1" title={t("contents.favorites")}>
                <HugeiconsIcon icon={FavouriteIcon} strokeWidth={2} className={cn("size-3.5", card.viewer?.favorited && "fill-current text-primary")} aria-hidden />
                <span className="sr-only">{t("contents.favorites")}</span>
                {compact(card.counts.favorites, m.language)}
              </span>
            )}
            {card.counts.likes !== undefined && (
              <span className="inline-flex items-center gap-1" title={t("contents.likes")}>
                <HugeiconsIcon icon={ThumbsUpIcon} strokeWidth={2} className="size-3.5" aria-hidden />
                <span className="sr-only">{t("contents.likes")}</span>
                {compact(card.counts.likes, m.language)}
              </span>
            )}
          </p>
        )}
        {children}
      </div>
    </article>
  );
}

/** A video whose cover is unavailable shows the cover the server carries for it (`fallback_cover`), else a placeholder. */
function VideoCoverFallback({ card, priority, sizes }: { card: Card; priority?: boolean; sizes?: string }) {
  return (
    <span className="absolute inset-0 block">
      <RenditionImg
        outputs={card.fallback_cover?.length ? card.fallback_cover : undefined}
        alt=""
        fit="cover"
        loading={priority ? "eager" : "lazy"}
        fetchPriority={priority ? "high" : undefined}
        sizes={sizes}
        skeleton
        className="size-full"
        data-ckui="card-fallback-cover"
        fallback={<span className="grid size-full place-items-center text-muted-foreground/70" data-ckui="card-cover-placeholder" aria-hidden>
          <HugeiconsIcon icon={Video01Icon} strokeWidth={1.5} className="size-8" />
        </span>}
      />
    </span>
  );
}

/** The original channel, independent of where a post is reposted. */
export function ChannelChip({ channel, href, className, loadMedia = true }: { channel: ChannelLike; href?: (channel: ChannelLike) => string | undefined; className?: string; loadMedia?: boolean }) {
  return <span className={cn("flex min-w-0 text-xs text-muted-foreground", className)} data-ckui="card-channel" data-id={channel.id}>
    <ChannelLink channel={channel} href={href} className="inline-flex min-w-0 items-center gap-1.5 hover:text-foreground">
      {loadMedia ? <ChannelAvatar channel={channel} className="size-5 shrink-0 text-[0.625rem]" /> : <span className="size-5 shrink-0 rounded-full bg-muted" aria-hidden />}
      <span className="truncate">{channel.name || channel.slug}</span>
    </ChannelLink>
  </span>;
}

function MetaLink({ url, name }: { url?: string; name: string }) {
  const onClick = useLink(url);
  return url ? <a href={url} onClick={onClick} className="hover:text-foreground hover:underline">{name}</a> : <span>{name}</span>;
}

function Chip({ url, name, variant = "chips" }: { url?: string; name: string; variant?: "chips" | "text" }) {
  const onClick = useLink(url);
  // A text link is a 24px-tall target, the minimum for a link set this close to its neighbours.
  const cls = variant === "text" ? "inline-block py-0.5 text-sm text-muted-foreground" : "inline-block rounded-md border border-border px-1.5 py-0.5 text-sm text-muted-foreground";
  return url ? (
    <a href={url} onClick={onClick} className={cn(cls, "hover:text-foreground", variant === "text" ? "hover:underline" : "hover:bg-muted")}>
      {name}
    </a>
  ) : (
    <span className={cls}>{name}</span>
  );
}

export interface PostCardProps extends Omit<ContentCardProps, "shape" | "aspectRatio" | "titlePosition" | "chips" | "entityKinds" | "filterEntity" | "entityStyle" | "entityLayout" | "metadata" | "compactVideo" | "cardTitle"> {
  /** Above the title: the post's channel or author; default its channel's chip. */
  byline?: ReactNode;
}

/** A post in a feed: a wide cover, its title, when it was published and what unlocking it costs. */
export function PostCard({ card, href, onOpen, tiers, labels, byline, showChannel = true, channelHref, loadMedia = true, priority = false, coverSizes, showCounts = true, decorate, children, className }: PostCardProps) {
  const m = useMessages();
  const url = href ? href(card) : card.path;
  const open = useCallback(() => onOpen?.(card), [onOpen, card]);
  const onClick = useLink(url, open);
  const lock = lockLabel(m, card.access, tiers, labels);
  const title = card.title || card.code;
  return (
    <article className={cn("relative isolate grid gap-3 rounded-lg border border-border p-3", className)} data-ckui="post-card" data-id={card.id} data-locked={lock ? "" : undefined} lang={card.language || undefined}>
      {byline ?? (showChannel && card.channel && <ChannelChip channel={card.channel} href={channelHref} loadMedia={loadMedia} className="text-sm" />)}
      <a href={url} onClick={onClick} className="grid gap-2">
        <span className="font-medium break-words hover:underline" data-ckui="card-title">
          {title}
        </span>
        {card.cover.length > 0 && (
          <span className="relative block aspect-video overflow-hidden rounded-md bg-muted">
            {loadMedia && <RenditionImg outputs={card.cover} alt="" fit="cover" skeleton loading={priority ? "eager" : "lazy"} fetchPriority={priority ? "high" : undefined} sizes={coverSizes ?? "(max-width: 639px) 100vw, 640px"} className={cn("size-full", lock && "blur-md")} />}
            {loadMedia && <Decorations card={card} decorate={decorate} />}
            {lock && (
              <span className="absolute inset-0 grid place-items-center">
                <span className="inline-flex items-center gap-1 rounded-md bg-background/85 px-2 py-1 text-xs font-medium shadow-sm" data-ckui="card-lock">
                  <HugeiconsIcon icon={LockIcon} strokeWidth={2} className="size-3.5" aria-hidden />
                  {lock}
                </span>
              </span>
            )}
          </span>
        )}
      </a>
      <p className="flex flex-wrap items-center gap-3 text-xs text-muted-foreground">
        {card.published_at && <RelativeTime at={card.published_at} />}
        {!card.cover.length && lock && <span data-ckui="card-lock">{lock}</span>}
        {showCounts && card.counts.favorites !== undefined && (
          <span className="inline-flex items-center gap-1 tabular-nums" data-ckui="card-counts">
            <HugeiconsIcon icon={FavouriteIcon} strokeWidth={2} className={cn("size-3.5", card.viewer?.favorited && "fill-current text-primary")} aria-hidden />
            <span className="sr-only">{m.t("contents.favorites")}</span>
            {compact(card.counts.favorites, m.language)}
          </span>
        )}
      </p>
      {children}
    </article>
  );
}

/** One inline chip row that fits whole chips inside its box and keeps any "+N" badge visible. */
function FittedChipRow({
  candidates,
  chipTotal,
  shownBase,
  shownLg,
  chipOverflow,
  entityStyle,
  m,
}: {
  candidates: readonly { key: string; kind: string; url?: string; name: string; bpClass?: string }[];
  chipTotal: number;
  shownBase: number;
  shownLg: number;
  chipOverflow: boolean;
  entityStyle: "chips" | "text";
  m: Translator;
}) {
  const ulRef = useRef<HTMLUListElement>(null);
  const signature = `${entityStyle}|${chipOverflow ? 1 : 0}|${chipTotal}|${candidates.map((c) => `${c.key}:${c.name}`).join("\0")}`;
  const cacheRef = useRef<{ signature: string; widths: number[]; activeIndices: number[]; gap: number; moreWidth: number; isLg: boolean } | null>(null);
  const [fit, setFit] = useState<{ signature: string; indices: number[]; truncateFirst: boolean } | null>(null);
  const activeFit = fit?.signature === signature ? fit : null;

  useLayoutEffect(() => {
    const ul = ulRef.current;
    if (!ul) return;

    const compute = (containerWidth: number) => {
      const c = cacheRef.current;
      if (!c || c.signature !== signature || containerWidth <= 0) return;
      const { widths, activeIndices, gap, moreWidth } = c;
      const chosen: number[] = [];
      let used = 0;
      for (let i = 0; i < activeIndices.length; i++) {
        const w = widths[i]!;
        const nextUsed = used + (chosen.length > 0 ? gap : 0) + w;
        const hidden = chipTotal - (chosen.length + 1);
        const reserve = chipOverflow && hidden > 0 ? gap + moreWidth : 0;
        if (nextUsed + reserve <= containerWidth + 0.5) {
          chosen.push(activeIndices[i]!);
          used = nextUsed;
        } else {
          break;
        }
      }
      const truncateFirst = chosen.length === 0 && activeIndices.length > 0;
      if (truncateFirst) chosen.push(activeIndices[0]!);
      setFit((prev) => {
        if (
          prev &&
          prev.signature === signature &&
          prev.truncateFirst === truncateFirst &&
          prev.indices.length === chosen.length &&
          prev.indices.every((v, idx) => v === chosen[idx])
        ) {
          return prev;
        }
        return { signature, indices: chosen, truncateFirst };
      });
    };

    const isLg = typeof window !== "undefined" ? window.innerWidth >= 1024 : false;
    if (!activeFit) {
      const containerWidth = ul.clientWidth;
      if (containerWidth > 0) {
        const gap = parseFloat(getComputedStyle(ul).columnGap) || (entityStyle === "text" ? 8 : 4);
        const nodes = ul.querySelectorAll<HTMLLIElement>("li[data-chip-idx]");
        const widths: number[] = [];
        const activeIndices: number[] = [];
        nodes.forEach((li) => {
          const rect = li.getBoundingClientRect();
          if (rect.width > 0) {
            widths.push(rect.width);
            activeIndices.push(Number(li.dataset.chipIdx));
          }
        });
        let moreWidth = 34;
        const moreEl = ul.querySelector<HTMLLIElement>('li[data-ckui="card-chip-more"]');
        if (moreEl) {
          const mw = moreEl.getBoundingClientRect().width;
          if (mw > 0) moreWidth = Math.max(mw + 6, 34);
        }
        cacheRef.current = { signature, widths, activeIndices, gap, moreWidth, isLg };
        compute(containerWidth);
      }
    }

    if (typeof ResizeObserver === "undefined") return;
    const ro = new ResizeObserver(() => {
      const el = ulRef.current;
      if (!el) return;
      const nowLg = typeof window !== "undefined" ? window.innerWidth >= 1024 : false;
      if (cacheRef.current && cacheRef.current.isLg !== nowLg) {
        cacheRef.current = null;
        setFit(null);
        return;
      }
      compute(el.clientWidth);
    });
    ro.observe(ul);
    return () => ro.disconnect();
  }, [signature, activeFit, chipTotal, chipOverflow, entityStyle]);

  const more = (n: number, cls?: string) => (
    <li key={`more:${cls ?? ""}`} data-ckui="card-chip-more" className={cn("shrink-0", cls)}>
      <span aria-hidden><Chip name={`+${n}`} variant={entityStyle} /></span>
      <span className="sr-only">{m.plural("contents.moreChips", n)}</span>
    </li>
  );

  let content: ReactNode;
  if (activeFit) {
    const hidden = chipTotal - activeFit.indices.length;
    content = (
      <>
        {activeFit.indices.map((idx, pos) => {
          const item = candidates[idx]!;
          const trunc = pos === 0 && activeFit.truncateFirst;
          return (
            <li key={item.key} data-kind={item.kind} className={trunc ? "min-w-0 shrink overflow-hidden [&>*]:block [&>*]:truncate" : "shrink-0"}>
              <Chip url={item.url} name={item.name} variant={entityStyle} />
            </li>
          );
        })}
        {chipOverflow && hidden > 0 && more(hidden)}
      </>
    );
  } else {
    const base = chipTotal - shownBase;
    const lg = chipTotal - shownLg;
    const overflow = chipOverflow
      ? base === lg
        ? (base > 0 ? [more(base)] : [])
        : [base > 0 && more(base, "lg:hidden"), lg > 0 && more(lg, "hidden lg:list-item")].filter(Boolean)
      : [];
    content = (
      <>
        {candidates.map((item, idx) => (
          <li key={item.key} data-kind={item.kind} data-chip-idx={idx} className={cn("shrink-0", item.bpClass)}>
            <Chip url={item.url} name={item.name} variant={entityStyle} />
          </li>
        ))}
        {overflow}
      </>
    );
  }

  return (
    <ul
      ref={ulRef}
      className={cn("flex flex-nowrap items-center overflow-hidden whitespace-nowrap", entityStyle === "text" ? "gap-x-2" : "gap-1")}
      data-ckui="card-entities"
      data-layout="inline"
      data-fit=""
    >
      {content}
    </ul>
  );
}
