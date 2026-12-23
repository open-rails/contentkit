import { FavouriteIcon, ThumbsDownIcon, ThumbsUpIcon } from "@hugeicons/core-free-icons";
import { HugeiconsIcon } from "@hugeicons/react";
import { cn } from "cn";
import { useContext, useState } from "react";
import type { ContentKitClient } from "../../client/client.js";
import type { ContentKitError } from "../../client/errors.js";
import { toContentKitError } from "../../client/errors.js";
import type { CommentTarget, Target } from "../../client/content/types.js";
import type { ReactionCounts } from "../../client/generated/wire.js";
import type { ContentKitUiAppearance } from "../../appearance.js";
import { useMessages } from "../../i18n/context.js";
import { ContentKitContext, useErrorReporter, type ContentKitErrorHandler } from "../../react/context.js";
import { useFavorite, useReaction } from "../../react/engagement.js";
import { ContentKitUiRoot } from "../../scope.js";
import { Button } from "#ckui/ui/button";
import { contentError } from "./format.js";


const compact = (n: number, language?: string) => new Intl.NumberFormat(language, { notation: "compact", maximumFractionDigits: 1 }).format(n);

/** Visual style of ReactionButtons: flat ghost buttons (default) or a grouped pill with divider. */
export type ReactionButtonsVariant = "default" | "pill";

/** Visual style of FavoriteButton when unfavorited. */
export type FavoriteButtonVariant = "outline" | "ghost";

export interface ReactionButtonsProps {
  item: Target;
  /** Counts the host already has, used instead of reading them. */
  counts?: ReactionCounts;
  /** Offer dislike too. Default true. */
  dislike?: boolean;
  /** Asks a signed-out visitor to sign in where the server takes no anonymous reactions (default the provider's). */
  onSignIn?: () => void;
  size?: "sm" | "default";
  /** Visual variant: "default" (separate ghost buttons) or "pill" (grouped segmented pill). */
  variant?: ReactionButtonsVariant;
  client?: ContentKitClient;
  onError?: ContentKitErrorHandler;
  className?: string;
  appearance?: ContentKitUiAppearance;
}

/**
 * Like and dislike toggles with counts: they change at once and roll back if
 * the server refuses. Signed out, they react anonymously where the server
 * allows it (`Config.anonymous.reactions`) and ask to sign in elsewhere.
 * Nothing renders where the item's kind's locked view hides reactions.
 */
export function ReactionButtons({ item, counts: initial, dislike = true, onSignIn, size = "default", variant = "default", client, onError, className, appearance }: ReactionButtonsProps) {
  const m = useMessages();
  const { t } = m;
  const r = useReaction(item, { initial, client });
  const ctx = useContext(ContentKitContext);
  const signIn = onSignIn ?? ctx?.onSignIn;
  // Reactions require signing in.
  const mustSignIn = ctx?.viewer === null;
  const report = useErrorReporter(onError);
  const [error, setError] = useState<ContentKitError | null>(null);
  const toggle = (v: 1 | -1) => {
    if (mustSignIn) return signIn?.();
    setError(null);
    r.toggle(v).catch((e) => {
      const err = toContentKitError(e);
      if (err.code === "unauthorized" && signIn) return signIn();
      setError(err);
      report(err, "reaction.save");
    });
  };
  if (r.error && r.counts.likes === undefined && !r.loading) {
    return (
      <ContentKitUiRoot appearance={appearance} className={cn("inline-flex flex-wrap items-center gap-2 text-sm", className)} data-ckui="reaction-buttons" data-state="error">
        <span role="alert" className="text-xs text-destructive">
          {contentError(m, r.error)}
        </span>
        <Button type="button" size="sm" variant="outline" onClick={r.reload}>
          {t("common.retry")}
        </Button>
      </ContentKitUiRoot>
    );
  }
  if (r.counts.likes === undefined && !r.loading) return null;
  const btn = size === "sm" ? "sm" : "default";
  const pill = variant === "pill";
  const btnClass = cn(
    "pointer-coarse:min-h-11 pointer-coarse:min-w-11",
    pill && "h-auto min-h-7 rounded-full px-2.5 py-1 text-[0.8125rem] text-foreground hover:bg-secondary/85 aria-pressed:bg-secondary",
  );
  const hint = mustSignIn ? t("reactions.signIn") : undefined;
  const disabled = mustSignIn && !signIn;
  return (
    <ContentKitUiRoot appearance={appearance} className={cn("inline-flex flex-wrap items-center gap-1 text-sm", className)} data-ckui="reaction-buttons" data-variant={pill ? "pill" : undefined}>
      <div className={pill ? "inline-flex items-center rounded-full bg-card/75 p-0.5" : "inline-flex items-center gap-1"}>
        <Button variant={r.counts.mine === 1 ? "secondary" : "ghost"} size={btn} className={btnClass} aria-pressed={r.counts.mine === 1} aria-label={t("reactions.like")} title={hint} disabled={disabled} onClick={() => toggle(1)}>
          <HugeiconsIcon icon={ThumbsUpIcon} strokeWidth={2} />
          <span className="inline-block min-w-[2ch] text-center tabular-nums" aria-hidden={r.counts.likes === undefined || undefined}>
            {r.counts.likes !== undefined ? compact(r.counts.likes, m.language) : "\u00a0"}
          </span>
        </Button>
        {dislike && pill && <span aria-hidden="true" className="mx-0.5 h-3.5 w-px bg-border/65" />}
        {dislike && (
          <Button variant={r.counts.mine === -1 ? "secondary" : "ghost"} size={btn} className={btnClass} aria-pressed={r.counts.mine === -1} aria-label={t("reactions.dislike")} title={hint} disabled={disabled} onClick={() => toggle(-1)}>
            <HugeiconsIcon icon={ThumbsDownIcon} strokeWidth={2} />
            <span className="inline-block min-w-[2ch] text-center tabular-nums" aria-hidden={r.counts.dislikes === undefined || undefined}>
              {r.counts.dislikes !== undefined ? compact(r.counts.dislikes, m.language) : "\u00a0"}
            </span>
          </Button>
        )}
      </div>
      {error && (
        <span role="alert" className="text-xs text-destructive">
          {error.code === "rate_limited" || error.code === "forbidden" ? contentError(m, error) : t("reactions.failed")}
        </span>
      )}
    </ContentKitUiRoot>
  );
}

export interface FavoriteButtonProps {
  item: CommentTarget;
  /** Whether it is favorited and the item's count, as the host already has them: both given, nothing is read. */
  favorited?: boolean;
  count?: number;
  /** Show the item's favorite count. Default true. */
  showCount?: boolean;
  /** Show the label beside the icon. Default true. */
  label?: boolean;
  /** Asks a signed-out visitor to sign in (default the provider's). */
  onSignIn?: () => void;
  /** After each saved change. */
  onChange?: (favorited: boolean) => void;
  size?: "sm" | "default";
  /** Visual variant when unfavorited: "outline" (default) or "ghost". */
  variant?: FavoriteButtonVariant;
  client?: ContentKitClient;
  onError?: ContentKitErrorHandler;
  className?: string;
  appearance?: ContentKitUiAppearance;
}

/** Adds the item to the signed-in visitor's favorites, or removes it, with the server's count; changes at once and rolls back if refused. */
export function FavoriteButton({ item, favorited, count, showCount = true, label = true, onSignIn, onChange, size = "default", variant = "outline", client, onError, className, appearance }: FavoriteButtonProps) {
  const m = useMessages();
  const { t } = m;
  const ctx = useContext(ContentKitContext);
  const f = useFavorite(item, { initial: favorited !== undefined && count !== undefined ? { favorited, count } : undefined, client });
  const signIn = onSignIn ?? ctx?.onSignIn;
  const report = useErrorReporter(onError);
  const [error, setError] = useState<ContentKitError | null>(null);
  const [status, setStatus] = useState("");
  const shown = showCount ? (f.count ?? count) : undefined;
  const reserveCount = showCount && (shown !== undefined || f.loading);
  const click = () => {
    if (ctx?.viewer === null) return signIn?.();
    setError(null);
    const next = !f.favorited;
    f.set(next).then(
      () => {
        setStatus(t(next ? "favorites.added" : "favorites.removed"));
        onChange?.(next);
      },
      (e) => {
        const err = toContentKitError(e);
        if (err.code === "unauthorized" && signIn) return signIn();
        setError(err);
        report(err, "favorite.save");
      },
    );
  };
  const text = t(ctx?.viewer === null && signIn ? "favorites.signIn" : f.favorited ? "favorites.remove" : "favorites.add");
  const ghost = variant === "ghost";
  return (
    <ContentKitUiRoot appearance={appearance} className={cn("inline-flex flex-wrap items-center gap-2 text-sm", className)} data-ckui="favorite-button" data-variant={ghost ? "ghost" : undefined}>
      <Button
        variant={f.favorited ? "secondary" : variant}
        size={label ? (size === "sm" ? "sm" : "default") : size === "sm" ? "icon-sm" : "icon"}
        className={cn("pointer-coarse:min-h-11 pointer-coarse:min-w-11", ghost && !f.favorited && "text-muted-foreground hover:bg-card hover:text-foreground")}
        aria-pressed={f.favorited}
        aria-label={label ? undefined : text}
        title={label ? undefined : text}
        disabled={f.pending}
        onClick={click}
      >
        <HugeiconsIcon icon={FavouriteIcon} strokeWidth={2} className={cn(f.favorited && "fill-current text-destructive")} />
        {label && <span>{text}</span>}
        {reserveCount && (
          <span className="inline-block min-w-[2ch] text-center tabular-nums text-muted-foreground" aria-hidden={shown === undefined || undefined}>
            {shown !== undefined ? compact(Math.max(0, shown), m.language) : "\u00a0"}
          </span>
        )}
      </Button>
      <span className="sr-only" role="status">
        {status}
      </span>
      {error && (
        <span role="alert" className="text-xs text-destructive">
          {contentError(m, error)}
        </span>
      )}
    </ContentKitUiRoot>
  );
}
