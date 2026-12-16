import { LockIcon } from "@hugeicons/core-free-icons";
import { HugeiconsIcon } from "@hugeicons/react";
import { ReleaseNotice } from "./release-notice.js";
import { cn } from "cn";
import { useCallback, useContext, useMemo, type ReactNode } from "react";
import type { ContentKitUiAppearance } from "../../appearance.js";
import type { ContentKitClient } from "../../client/client.js";
import type { Decision, Version } from "../../client/generated/wire.js";
import { useLanguageName, useMessages } from "../../i18n/context.js";
import { ContentKitContext, type ContentKitErrorHandler } from "../../react/context.js";
import { editionOf, findVersion } from "../../react/detail.js";
import { useVersionParam } from "../../react/location.js";
import { useKinds } from "../../react/entities.js";
import { ContentKitUiRoot } from "../../scope.js";
import { Button } from "#ckui/ui/button";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "#ckui/ui/select";
import { labelOf, type Labels } from "../entities/parts.js";
import type { PlayerMenuItem } from "../video-player.js";

export interface PaywallProps {
  /** The locked version's (or card's) decision. */
  decision: Decision;
  /** Opens the host's billing flow for this entitlement. Products and prices live in OpenRails. */
  onCheckout: (o: { key: string }) => void;
  /** Display details supplied by the host's billing catalog, by tier key. */
  tiers?: Readonly<Record<string, { label?: string; price?: string }>>;
  /** Asks a signed-out reader to sign in (they may hold it already); default the provider's. */
  onSignIn?: () => void;
  labels?: Labels;
  /** Additional content supplied by the host. */
  children?: ReactNode;
  client?: ContentKitClient;
  onError?: ContentKitErrorHandler;
  className?: string;
  appearance?: ContentKitUiAppearance;
}

/** Explains the required access and delegates acquisition to the host's billing flow. */
export function Paywall({ decision, onCheckout, tiers, onSignIn, labels, children, client: own, className, appearance }: PaywallProps) {
  const m = useMessages();
  const { t } = m;
  const ctx = useContext(ContentKitContext);
  const { kinds } = useKinds({ client: own });
  if (decision.allowed) return null;
  const signIn = onSignIn ?? ctx?.onSignIn;
  const siteTiers = kinds?.tiers ?? Object.keys(tiers ?? {});
  const required = decision.requires;
  const keys = [...new Set([...(required ? [required] : []), ...(decision.sell ?? [])])];
  const preview = decision.preview;
  return (
    <ContentKitUiRoot appearance={appearance} className={cn("grid gap-3 rounded-lg border border-border p-4 text-sm", className)} data-ckui="paywall">
      <p className="flex items-center gap-2 font-medium">
        <HugeiconsIcon icon={LockIcon} strokeWidth={2} className="size-4" aria-hidden />
        {decision.unknown ? t("paywall.unknown") : required ? t("paywall.requiresFirst") : t("paywall.locked")}
      </p>
      {preview?.pages ? <p className="text-muted-foreground">{m.plural("paywall.previewPages", preview.pages)}</p> : null}
      <ReleaseNotice releases={decision.releases} />
      {!decision.unknown && (
        <div className="flex flex-wrap gap-2" data-ckui="paywall-actions">
          {keys.map((key) => {
            const tier = siteTiers.includes(key) || !!tiers?.[key];
            const label = tier ? t("paywall.subscribe", { tier: tiers?.[key]?.label ?? labelOf(labels, key) }) : t("paywall.getAccess");
            const price = tier ? tiers?.[key]?.price : undefined;
            return (
              <Button key={key} size="sm" aria-label={price ? `${label} ${price}` : label} disabled={!!required && key !== required} onClick={() => onCheckout({ key })} data-ckui={tier ? "paywall-tier" : "paywall-access"} data-tier={tier ? key : undefined}>
                {label}
                {price && <span className="ms-1 opacity-80">{price}</span>}
              </Button>
            );
          })}
        </div>
      )}
      {ctx?.viewer === null && signIn && (
        <p className="text-muted-foreground">
          {t("paywall.haveIt")}{" "}
          <button type="button" className="font-medium text-foreground underline-offset-4 hover:underline" onClick={signIn}>
            {t("paywall.signIn")}
          </button>
        </p>
      )}
      {children}
    </ContentKitUiRoot>
  );
}

export interface VersionPickerProps {
  /** The content's live versions (useContentDetail().versions). */
  versions: readonly Version[];
  /** The version shown, by code or id; default the page's ?v=, else the reader's language's default. */
  value?: string | null;
  /** Receives the chosen version; default writes its code to the page's ?v=. */
  onChange?: (version: Version) => void;
  labels?: Labels;
  className?: string;
  appearance?: ContentKitUiAppearance;
}

/** A version's name: its label, else its traits, else its languages. */
function versionName(v: Version, languageName: (l: string) => string, labels?: Labels): string {
  return v.label || (v.traits.length ? v.traits.map((x) => labelOf(labels, x)).join(" · ") : v.languages.map(languageName).join(", "));
}

const primary = (v: Version) => v.languages[0] ?? "";

/**
 * The shown version (value, else the page's ?v=, else the reader's
 * language's default), the versions' languages, the shown language's
 * variants, and the change handler (default: write ?v=).
 */
function useChoices(versions: readonly Version[], value: string | null | undefined, onChange: ((v: Version) => void) | undefined) {
  const [param, setParam] = useVersionParam();
  const reader = useContext(ContentKitContext)?.language;
  const selected = value === undefined ? param : value;
  const change = useCallback((v: Version) => (onChange ? onChange(v) : setParam(v.code)), [onChange, setParam]);
  return useMemo(() => {
    const sorted = [...versions].sort((a, b) => a.position - b.position);
    const current = findVersion(versions, selected) ?? editionOf(sorted, reader ?? undefined);
    const language = current ? primary(current) : "";
    return { current, language, languages: [...new Set(sorted.map(primary))], variants: sorted.filter((v) => primary(v) === language), change };
  }, [versions, selected, reader, change]);
}

export interface LanguageFallbackNoticeProps extends Omit<VersionPickerProps, "labels"> {
  /** The page's language: the notice shows when the shown version doesn't serve it. */
  language: string;
}

/**
 * A quiet note that the content isn't available in the page's language, which
 * version it shows instead, and each language it does serve to switch to.
 */
export function LanguageFallbackNotice({ versions, value, onChange, language, className, appearance }: LanguageFallbackNoticeProps) {
  const { t } = useMessages();
  const languageName = useLanguageName();
  const { current, languages, change } = useChoices(versions, value, onChange);
  if (!current || !language || current.languages.includes(language)) return null;
  const sorted = [...versions].sort((a, b) => a.position - b.position);
  return (
    <ContentKitUiRoot appearance={appearance} role="note" className={cn("flex flex-wrap items-center gap-2 text-sm text-muted-foreground", className)} data-ckui="language-fallback">
      <span>{t("contents.notInLanguage", { language: languageName(language), shown: languageName(primary(current)) })}</span>
      {languages.length > 1 &&
        languages.map((l) => {
          const v = sorted.find((x) => primary(x) === l)!;
          return (
            <Button key={l} size="xs" variant={l === primary(current) ? "secondary" : "outline"} aria-pressed={l === primary(current)} onClick={() => change(v)}>
              {languageName(l)}
            </Button>
          );
        })}
    </ContentKitUiRoot>
  );
}

export interface VersionFallbackNoticeProps {
  /** The fallback version offered in place of the unavailable edition (useContentDetail().version). */
  version: Version | null;
  /** True when the explicitly requested edition did not match version (useContentDetail().versionFallback). */
  fallback: boolean;
  /** Switches to the available fallback edition (clearing ?v= and any edition-bound sub-page target). */
  onUseFallback?: (version: Version) => void;
  labels?: Labels;
  className?: string;
  appearance?: ContentKitUiAppearance;
}

/**
 * Explains that an explicitly requested edition (?v=) is no longer available
 * and offers the resolved fallback edition as an explicit choice.
 */
export function VersionFallbackNotice({ version, fallback, onUseFallback, labels, className, appearance }: VersionFallbackNoticeProps) {
  const { t } = useMessages();
  const languageName = useLanguageName();
  if (!fallback) return null;
  const shown = version ? versionName(version, languageName, labels) : null;
  return (
    <ContentKitUiRoot
      appearance={appearance}
      role="status"
      className={cn("flex flex-wrap items-center gap-2 rounded-lg border border-border bg-muted/40 px-3 py-2 text-sm text-foreground", className)}
      data-ckui="version-fallback"
    >
      <span>{t("contents.versionUnavailable")}</span>
      {version && onUseFallback && (
        <Button size="xs" variant="outline" onClick={() => onUseFallback(version)}>
          {t("contents.openAvailableVersion", { shown: shown! })}
        </Button>
      )}
    </ContentKitUiRoot>
  );
}

/**
 * Chooses among a content's versions: a language first when they differ in
 * language, then its variants (traits, labels). The choice is the page's ?v=
 * unless value and onChange say otherwise.
 */
export function VersionPicker({ versions, value, onChange, labels, className, appearance }: VersionPickerProps) {
  const { t } = useMessages();
  const languageName = useLanguageName();
  const { current, language, languages, variants, change } = useChoices(versions, value, onChange);
  if (versions.length < 2 || !current) return null;
  return (
    <ContentKitUiRoot appearance={appearance} className={cn("flex flex-wrap items-center gap-2 text-sm", className)} data-ckui="version-picker">
      {languages.length > 1 && (
        <Select
          value={language}
          onValueChange={(l) => {
            const v = [...versions].sort((a, b) => a.position - b.position).find((x) => primary(x) === l);
            if (v) change(v);
          }}
        >
          <SelectTrigger size="sm" aria-label={t("versions.language")}>
            <SelectValue>{(l: string) => languageName(l)}</SelectValue>
          </SelectTrigger>
          <SelectContent>
            {languages.map((l) => (
              <SelectItem key={l} value={l}>
                {languageName(l)}
              </SelectItem>
            ))}
          </SelectContent>
        </Select>
      )}
      {variants.length > 1 && (
        <div role="radiogroup" aria-label={t("versions.version")} className="flex flex-wrap gap-1">
          {variants.map((v) => (
            <Button
              key={v.id}
              size="sm"
              role="radio"
              aria-checked={v.id === current.id}
              variant={v.id === current.id ? "default" : "outline"}
              onClick={() => change(v)}
              data-ckui="version-option"
              data-locked={v.decision.allowed ? undefined : ""}
            >
              {!v.decision.allowed && <HugeiconsIcon icon={LockIcon} strokeWidth={2} className="size-3.5" aria-label={t("versions.locked")} />}
              {versionName(v, languageName, labels)}
            </Button>
          ))}
        </div>
      )}
    </ContentKitUiRoot>
  );
}

export interface VersionMenuOptions {
  /** The version shown, by code or id; default the page's ?v=, else the reader's language's default. */
  value?: string | null;
  /** Receives the chosen version; default writes its code to the page's ?v=. */
  onChange?: (version: Version) => void;
  labels?: Labels;
}

/** VersionPicker as VideoPlayer settings entries (menuItems), for a watch page. */
export function useVersionMenuItems(versions: readonly Version[], o: VersionMenuOptions = {}): PlayerMenuItem[] {
  const { t } = useMessages();
  const languageName = useLanguageName();
  const { current, language, languages, variants, change } = useChoices(versions, o.value, o.onChange);
  const { labels } = o;
  return useMemo(() => {
    if (versions.length < 2 || !current) return [];
    const out: PlayerMenuItem[] = [];
    if (languages.length > 1)
      out.push({
        label: t("versions.language"),
        value: language,
        options: languages.map((l) => ({ value: l, label: languageName(l) })),
        onChange: (l) => {
          const v = versions.find((x) => primary(x) === l);
          if (v) change(v);
        },
      });
    if (variants.length > 1)
      out.push({
        label: t("versions.version"),
        value: current.id,
        options: variants.map((v) => {
          const name = versionName(v, languageName, labels);
          return { value: v.id, label: v.decision.allowed ? name : t("versions.lockedOption", { name }) };
        }),
        onChange: (id) => {
          const v = versions.find((x) => x.id === id);
          if (v) change(v);
        },
      });
    return out;
  }, [versions, current, language, languages, variants, change, labels, t, languageName]);
}
