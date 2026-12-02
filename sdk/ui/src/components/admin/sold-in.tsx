import { cn } from "cn";
import { useCallback, useId, useMemo, useState } from "react";
import type { ContentKitClient } from "../../client/client.js";
import type { TypeaheadQuery } from "../../client/discovery.js";
import type { Card, KeyLabel, Price } from "../../client/generated/wire.js";
import { useMessages } from "../../i18n/context.js";
import type { Translator } from "../../i18n/messages.js";
import type { ContentKitErrorHandler } from "../../react/context.js";
import { useTypeahead } from "../../react/discovery.js";
import { useKinds } from "../../react/entities.js";
import { useKeyLabels, useProducts, useVersionProducts } from "../../react/products.js";
import { useContentScope } from "../../react/use-resource.js";
import { Button } from "#ckui/ui/button";
import { Input } from "#ckui/ui/input";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "#ckui/ui/select";
import { labelOf, type Labels } from "../entities/parts.js";
import { ErrorLine, useAction } from "../social/parts.js";
import { soldIn } from "../../locales/admin/en.js";

// The admin namespaces this module shows, as English defaults.
const WORDS = { ...soldIn };
// A caller or site without product editing sees no panel.
const OFF = new Set(["forbidden", "unauthorized", "not_configured"]);

/** A price as people read it: "$9.99 / month". */
export function priceText(m: Translator, p: Price): string {
  let price: string;
  try {
    price = new Intl.NumberFormat(m.language, { style: "currency", currency: p.currency }).format(Number(p.amount));
  } catch {
    price = `${p.amount} ${p.currency}`;
  }
  if (p.interval_months) return p.interval_months % 12 === 0 ? m.plural("soldIn.years", p.interval_months / 12, { price }) : m.plural("soldIn.months", p.interval_months, { price });
  if (p.interval_hours) return p.interval_hours % 24 === 0 ? m.plural("soldIn.days", p.interval_hours / 24, { price }) : m.plural("soldIn.hours", p.interval_hours, { price });
  return m.t("soldIn.once", { price });
}

/** An entitlement key as people read it: "Premium (tier)", "{title} (content)", "{name} (membership)", else the key itself. */
export function keyText(m: Translator, key: string, label?: KeyLabel, labels?: Labels): string {
  switch (label?.kind) {
    case "tier":
      return m.t("soldIn.tier", { name: labelOf(labels, label.id ?? key, "one") });
    case "content":
      return label.name ? m.t("soldIn.content", { name: label.name }) : key;
    case "channel":
      return label.name ? m.t("soldIn.channel", { name: label.name }) : key;
  }
  return key;
}

export interface EntitlementKeyProps {
  /** The key, as an OpenRails product lists it. */
  value: string;
  /** Its label when the caller read several at once (useKeyLabels); else it reads its own. */
  label?: KeyLabel;
  /** Tier labels by name; a tier is humanized without. */
  labels?: Labels;
  client?: ContentKitClient;
  className?: string;
}

/** One entitlement key, readable; the raw key is its title. Needs root:products:write to name versions and channels. */
export function EntitlementKey({ value, label, labels, client, className }: EntitlementKeyProps) {
  const m = useMessages(WORDS);
  const own = useKeyLabels(label ? [] : [value], { client });
  return <span className={cn("break-all", className)} title={value} data-ckui="entitlement-key" data-kind={(label ?? own.labels[value])?.kind}>{keyText(m, value, label ?? own.labels[value], labels)}</span>;
}

export interface SoldInPanelProps {
  /** The version, by its id. */
  version: string;
  labels?: Labels;
  client?: ContentKitClient;
  onError?: ContentKitErrorHandler;
  className?: string;
}

/**
 * "Sold in": the billing products whose keys include this version's, with
 * their prices and what else each grants, and adding the version to a
 * product or taking it out. Renders nothing where the site edits no products
 * (`kinds().products`) or the caller lacks root:products:write.
 */
export function SoldInPanel({ version, labels, client: own, onError, className }: SoldInPanelProps) {
  const m = useMessages(WORDS);
  const { t } = m;
  const id = useId();
  const { client } = useContentScope(own);
  const { kinds } = useKinds({ client });
  const enabled = !!kinds?.products;
  const sold = useVersionProducts(enabled ? version : null, { client });
  const off = !enabled || (!!sold.error && OFF.has(sold.error.code));
  const all = useProducts({ client, enabled: enabled && !off && !sold.loading });
  const named = useKeyLabels(useMemo(() => sold.products.flatMap((p) => p.entitlements), [sold.products]), { client });
  const act = useAction("products.save", onError);
  const [choice, setChoice] = useState("");
  if (off) return null;
  const candidates = all.products.filter((p) => !sold.products.some((s) => s.id === p.id));
  const mine = (key: string) => named.labels[key]?.kind === "content" && named.labels[key]?.id === version;
  return (
    <section className={cn("grid gap-3", className)} data-ckui="sold-in" aria-labelledby={`${id}-title`}>
      <div className="grid gap-0.5">
        <h4 id={`${id}-title`} className="text-sm font-medium">{t("soldIn.title")}</h4>
        <p className="text-xs text-muted-foreground">{t("soldIn.hint")}</p>
      </div>
      {!sold.loading && !sold.products.length && <p className="text-sm text-muted-foreground">{t("soldIn.none")}</p>}
      <ul className="grid gap-2">
        {sold.products.map((p) => {
          const others = p.entitlements.filter((k) => !mine(k));
          return (
            <li key={p.id} className="flex flex-wrap items-start gap-x-3 gap-y-1 rounded-md border border-border p-2 text-sm" data-ckui="sold-in-product">
              <div className="grid min-w-0 flex-1 gap-0.5">
                <span className="font-medium">
                  {p.name}
                  {p.archived && <span className="ms-2 text-xs font-normal text-muted-foreground">{t("soldIn.archived")}</span>}
                </span>
                {p.prices.length > 0 && <span className="text-xs text-muted-foreground">{p.prices.map((x) => priceText(m, x)).join(" · ")}</span>}
                {others.length > 0 && (
                  <span className="text-xs text-muted-foreground">
                    {t("soldIn.alsoGrants")}:{" "}
                    {others.map((k, i) => (
                      <span key={k}>
                        {i > 0 && ", "}
                        <EntitlementKey value={k} label={named.labels[k]} labels={labels} client={client} />
                      </span>
                    ))}
                  </span>
                )}
              </div>
              <Button type="button" size="xs" variant="ghost" disabled={act.pending} aria-label={t("soldIn.remove", { name: p.name })} onClick={() => void act.run(() => sold.remove(p.id))}>
                {t("soldIn.remove", { name: p.name })}
              </Button>
            </li>
          );
        })}
      </ul>
      {candidates.length > 0 && (
        <div className="flex flex-wrap items-center gap-2">
          <Select value={choice} onValueChange={(v) => setChoice(String(v ?? ""))}>
            <SelectTrigger size="sm" className="min-w-48" aria-label={t("soldIn.choose")}>
              <SelectValue>{(v: string) => candidates.find((p) => p.id === v)?.name ?? t("soldIn.choose")}</SelectValue>
            </SelectTrigger>
            <SelectContent>
              {candidates.map((p) => <SelectItem key={p.id} value={p.id}>{p.name}</SelectItem>)}
            </SelectContent>
          </Select>
          <Button type="button" size="sm" variant="outline" disabled={!choice || act.pending} onClick={() => void act.run(() => sold.add(choice)).then(() => setChoice(""))}>
            {t("soldIn.add")}
          </Button>
        </div>
      )}
      <ErrorLine error={act.error ?? (sold.error && !OFF.has(sold.error.code) ? sold.error : null) ?? all.error ?? null} />
    </section>
  );
}

export interface ContentKeyPickerProps {
  /** The picked version's key, id and name. */
  onPick: (picked: KeyLabel) => void;
  /** Keys already chosen, not offered again. */
  exclude?: readonly string[];
  client?: ContentKitClient;
  onError?: ContentKitErrorHandler;
  className?: string;
}

/**
 * Adds content to a product by search instead of a pasted key: a title
 * search over the content the caller manages, then its version when it has
 * several. Needs root:products:write to read versions' keys.
 */
export function ContentKeyPicker({ onPick, exclude, client: own, onError, className }: ContentKeyPickerProps) {
  const { t } = useMessages(WORDS);
  const id = useId();
  const { client } = useContentScope(own);
  const [text, setText] = useState("");
  const [active, setActive] = useState(0);
  const [picked, setPicked] = useState<Card | null>(null);
  const [choices, setChoices] = useState<KeyLabel[] | null>(null);
  const act = useAction("products.save", onError);
  const request = useCallback(
    (q: TypeaheadQuery, signal: AbortSignal) => client.discovery.adminSuggestions({ q: q.q, display_language: q.display_language, include_contents: true, include_entities: false, limit: 8 }, signal),
    [client],
  );
  const found = useTypeahead(picked ? "" : text, { request, client, limit: 8 });
  const results = found.contents;
  const open = !picked && text.trim() !== "" && results.length > 0;
  const reset = () => {
    setText("");
    setPicked(null);
    setChoices(null);
    setActive(0);
  };
  const choose = (l: KeyLabel) => {
    reset();
    onPick(l);
  };
  const pick = (card: Card) => {
    setPicked(card);
    void act.run(async () => {
      const content = await client.contents.get(card.id);
      const keyed = await client.products.labels({ versions: content.versions.map((v) => v.id) });
      const left = keyed.filter((l) => !exclude?.includes(l.key));
      if (left.length === 1) choose(left[0]!);
      else setChoices(left);
    });
  };
  return (
    <div className={cn("relative grid gap-2", className)} data-ckui="content-key-picker">
      <Input
        role="combobox"
        aria-label={t("soldIn.search")}
        aria-expanded={open}
        aria-controls={`${id}-list`}
        aria-activedescendant={open ? `${id}-${active}` : undefined}
        aria-autocomplete="list"
        autoComplete="off"
        className="h-8"
        placeholder={t("soldIn.search")}
        value={picked ? picked.title || picked.code : text}
        disabled={act.pending}
        onChange={(e) => {
          setText(e.target.value);
          setPicked(null);
          setChoices(null);
          setActive(0);
        }}
        onKeyDown={(e) => {
          if (e.key === "ArrowDown" && open) {
            e.preventDefault();
            setActive((a) => Math.min(results.length - 1, a + 1));
          } else if (e.key === "ArrowUp" && open) {
            e.preventDefault();
            setActive((a) => Math.max(0, a - 1));
          } else if (e.key === "Enter" && open) {
            e.preventDefault();
            pick(results[active]!);
          } else if (e.key === "Escape") reset();
        }}
      />
      {open && (
        <ul id={`${id}-list`} role="listbox" aria-label={t("soldIn.search")} className="absolute start-0 top-9 z-10 grid w-full overflow-hidden rounded-md border border-border bg-popover text-popover-foreground shadow-md">
          {results.map((c, i) => (
            <li
              key={c.id}
              id={`${id}-${i}`}
              role="option"
              aria-selected={i === active}
              className={cn("cursor-pointer truncate px-3 py-1.5 text-sm", i === active && "bg-accent text-accent-foreground")}
              onMouseEnter={() => setActive(i)}
              onMouseDown={(e) => {
                e.preventDefault();
                pick(c);
              }}
            >
              {c.title || c.code}
            </li>
          ))}
        </ul>
      )}
      {choices && choices.length > 0 && (
        <fieldset className="grid gap-1.5">
          <legend className="mb-1 text-xs text-muted-foreground">{t("soldIn.whichVersion")}</legend>
          <div className="flex flex-wrap gap-2">
            {choices.map((l) => (
              <Button key={l.key} type="button" size="xs" variant="outline" onClick={() => choose(l)}>{l.name || l.key}</Button>
            ))}
          </div>
        </fieldset>
      )}
      <ErrorLine error={act.error} />
    </div>
  );
}
