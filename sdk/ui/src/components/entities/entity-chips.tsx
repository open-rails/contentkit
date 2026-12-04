import { useEntityName } from "../../react/context.js";
import { Add01Icon, Cancel01Icon } from "@hugeicons/core-free-icons";
import { HugeiconsIcon } from "@hugeicons/react";
import { cn } from "cn";
import { useEffect, useId, useMemo, useRef, useState } from "react";
import type { ContentKitClient } from "../../client/client.js";
import { allowsEntityScope } from "../../client/entity-scopes.js";
import type { EntityCard, EntityKind, Membership } from "../../client/generated/wire.js";
import { useMessages } from "../../i18n/context.js";
import { useContentKitClient } from "../../react/context.js";
import { useTypeahead } from "../../react/discovery.js";
import { ErrorLine } from "../social/parts.js";
import { Badge } from "#ckui/ui/badge";
import { Button } from "#ckui/ui/button";
import { Input } from "#ckui/ui/input";
import { Label } from "#ckui/ui/label";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "#ckui/ui/select";
import { labelOf, roleLabel, takesRoles, type Labels } from "./parts.js";

export interface EntityChipsProps {
  /** The entity kind these links join. */
  kind: string;
  label: string;
  /** This kind's memberships, in order; callbacks index into this list. */
  memberships: readonly Membership[];
  cards: ReadonlyMap<string, EntityCard>;
  spec: EntityKind;
  labels?: Labels;
  versions?: readonly VersionChoice[];
  /** False when the enclosing editor already fixes the shared/version scope. */
  allowVersionChange?: boolean;
  versionLabel: (id: string) => string;
  language?: string;
  /** Staff lookup, including internal entities. */
  management?: boolean;
  client?: ContentKitClient;
  disabled?: boolean;
  /** Names no entity carries yet, created on save (kinds with spec.creatable). */
  created?: readonly string[];
  onCreatedChange?: (names: string[]) => void;
  /** A scoped kind's new names wait for exactly one entity of this scope (its label). */
  needsScope?: string;
  onAdd: (card: EntityCard) => void;
  onChange: (index: number, patch: Partial<Membership>) => void;
  onRemove: (index: number) => void;
}

const fold = (s: string) =>
  s
    .normalize("NFKD")
    .replace(/\p{M}/gu, "")
    .toLocaleLowerCase()
    .replace(/\s+/g, " ")
    .trim();

/** Splits typed or pasted text on commas and newlines into trimmed tokens. */
export function splitTokens(text: string): string[] {
  return text
    .split(/[,\n]/)
    .map((s) => s.trim())
    .filter(Boolean);
}

/** The entity a typed name means: an exact name or slug match, never a loose one. */
export function resolveToken(token: string, found: readonly EntityCard[], kind: string): EntityCard | undefined {
  const own = found.filter((g) => g.kind === kind);
  const key = fold(token);
  return own.find((g) => fold(g.name) === key) ?? own.find((g) => fold(g.slug) === key);
}

/**
 * A content's links to one entity kind as chips: type or paste names
 * separated by commas, remove with × or Backspace. A chip with roles,
 * versions, positions or a proposal opens those details. Enter, a comma or
 * leaving the field takes the entity named exactly as typed; any other name
 * is new, created on save, where the kind is creatable; elsewhere it stays
 * marked and is not saved. A looser suggestion is taken only when chosen.
 */
export function EntityChips(p: EntityChipsProps) {
  const entityDisplayName = useEntityName();
  const { t } = useMessages();
  const id = useId();
  const client = useContentKitClient(p.client);
  const input = useRef<HTMLInputElement>(null);
  const [text, setText] = useState("");
  const [pending, setPending] = useState<string[]>([]);
  const [missing, setMissing] = useState<string[]>([]);
  const created = p.created ?? [];
  const creatable = !!p.spec.creatable && !!p.onCreatedChange;
  // Lookups settle out of order; each appends to the latest list.
  const latestCreated = useRef(created);
  latestCreated.current = created;
  const setCreated = (names: string[]) => {
    latestCreated.current = names;
    p.onCreatedChange?.(names);
  };
  const [open, setOpen] = useState<number | null>(null);
  // The option the user moved to; until then the exact match, else "create".
  const [active, setActive] = useState<number | null>(null);
  const fragment = text.trim();
  const found = useTypeahead(fragment, { entity_kinds: [p.kind], display_language: p.language, limit: 8, client: p.client, management: p.management });
  const name = (m: Membership) => {
    const card = p.cards.get(m.group_id ?? "");
    return card ? card.name || card.slug : (m.group_id ?? "");
  };
  // A whole-content link without a role is the one duplicate to skip.
  const plain = useMemo(() => new Set(p.memberships.filter((m) => (p.allowVersionChange === false || !m.version_id) && !m.role).map((m) => m.group_id)), [p.memberships, p.allowVersionChange]);
  const suggestions = useMemo(() => found.entities.filter((g) => g.kind === p.kind && !plain.has(g.id)).slice(0, 6), [found.entities, p.kind, plain]);
  const exact = resolveToken(fragment, suggestions, p.kind);
  const typed = fold(fragment);
  const listed = [...p.memberships.map(name), ...pending, ...created].some((n) => fold(n) === typed);
  const offerCreate = creatable && fragment !== "" && !exact && !listed;
  // null is the "create" option.
  const options: (EntityCard | null)[] = offerCreate ? [null, ...suggestions] : suggestions;
  const listOpen = fragment !== "" && options.length > 0;
  useEffect(() => setActive(null), [fragment, suggestions]);
  const current = active ?? (exact ? options.indexOf(exact) : offerCreate ? 0 : -1);
  const detailed = (m: Membership) => (allowsEntityScope(p.spec, "version") && p.allowVersionChange !== false) || takesRoles(p.spec) || !!p.spec.ordered || m.state === "proposed";
  const add = (card: EntityCard) => {
    if (plain.has(card.id)) return false;
    p.onAdd(card);
    return true;
  };
  const lookup = (token: string) =>
    p.management
      ? client.entities.manage({ q: token, kind: p.kind, language: p.language, limit: 10 }).then((page) => page.entities)
      : client.discovery.typeahead({ q: token, entity_kinds: [p.kind], display_language: p.language, limit: 10 }).then((r) => r.entities);
  const commit = (tokens: string[]) => {
    const known = new Set([...p.memberships.map((m) => fold(name(m))), ...pending.map(fold), ...missing.map(fold), ...created.map(fold)]);
    const fresh: string[] = [];
    for (const token of tokens) {
      if (known.has(fold(token))) continue;
      known.add(fold(token));
      fresh.push(token);
    }
    if (!fresh.length) return;
    setPending((all) => [...all, ...fresh]);
    for (const token of fresh) {
      lookup(token).then(
        (cards) => {
          const card = resolveToken(token, cards, p.kind);
          if (card) add(card);
          else if (creatable) setCreated([...latestCreated.current, token]);
          else setMissing((all) => [...all, token]);
        },
        () => setMissing((all) => [...all, token]),
      ).finally(() => setPending((all) => all.filter((x) => x !== token)));
    }
  };
  const type = (value: string) => {
    if (!/[,\n]/.test(value)) return setText(value);
    const parts = value.split(/[,\n]/);
    setText(parts.pop() ?? "");
    commit(parts.map((s) => s.trim()).filter(Boolean));
  };
  // One picked name with roles, versions or positions opens its details.
  const pick = (card: EntityCard) => {
    setText("");
    if (add(card) && (allowsEntityScope(p.spec, "version") && p.allowVersionChange !== false || takesRoles(p.spec) || p.spec.ordered)) setOpen(p.memberships.length);
  };
  const removeLast = () => {
    if (missing.length) return setMissing((all) => all.slice(0, -1));
    if (created.length) return setCreated(created.slice(0, -1));
    if (p.memberships.length) p.onRemove(p.memberships.length - 1);
  };
  const detail = open !== null ? p.memberships[open] : undefined;
  return (
    <div className="grid min-w-0 gap-1.5" data-ckui="entity-chips" data-entity-kind={p.kind}>
      <label htmlFor={`${id}-input`} className="font-semibold">
        {p.label}
      </label>
      <div
        className={cn(
          "relative flex min-h-9 flex-wrap items-center gap-1.5 rounded-md border border-input bg-transparent px-2 py-1.5 focus-within:border-ring focus-within:ring-[3px] focus-within:ring-ring/50",
          p.disabled && "pointer-events-none opacity-50",
        )}
        onClick={() => input.current?.focus()}
      >
        <ul className="contents" aria-label={p.label}>
          {p.memberships.map((m, i) => {
            const n = name(m);
            const extra = [m.role && roleLabel(p.spec, p.labels, m.role), m.version_id && p.allowVersionChange !== false && p.versionLabel(m.version_id), m.position != null && `#${m.position}`].filter(Boolean).join(" · ");
            return (
              <li key={`${m.group_id}:${i}`} className={cn("inline-flex max-w-full items-center gap-1 rounded-md bg-muted py-0.5 ps-2 pe-1 text-sm", m.state === "proposed" && "border border-dashed border-primary", open === i && "ring-2 ring-ring")} data-ckui="entity-chip" data-entity={p.cards.get(m.group_id ?? "")?.slug}>
                {detailed(m) ? (
                  <button type="button" className="min-w-0 truncate text-start hover:underline" aria-expanded={open === i} aria-label={t("memberships.chipDetails", { name: n })} onClick={(e) => (e.stopPropagation(), setOpen(open === i ? null : i))}>
                    {n}
                    {extra && <span className="text-muted-foreground"> · {extra}</span>}
                    {m.state === "proposed" && <span className="text-primary"> · {t("memberships.proposed")}</span>}
                  </button>
                ) : (
                  <span className="min-w-0 truncate">{n}</span>
                )}
                <button type="button" className="rounded-sm p-0.5 text-muted-foreground hover:bg-background hover:text-foreground" aria-label={t("memberships.remove", { name: n })} onClick={(e) => (e.stopPropagation(), open === i && setOpen(null), p.onRemove(i))}>
                  <HugeiconsIcon icon={Cancel01Icon} className="size-3" strokeWidth={2.5} />
                </button>
              </li>
            );
          })}
          {pending.map((token) => (
            <li key={`pending:${token}`} className="inline-flex items-center rounded-md bg-muted px-2 py-0.5 text-sm opacity-60" aria-busy>
              {token}
            </li>
          ))}
          {created.map((token, i) => (
            <li
              key={`new:${token}`}
              className={cn("inline-flex items-center gap-1 rounded-md py-0.5 ps-2 pe-1 text-sm", p.needsScope ? "border border-dashed border-destructive text-muted-foreground" : "bg-destructive/15 text-destructive")}
              data-ckui="entity-chip-new"
              data-needs-scope={p.needsScope ? "" : undefined}
            >
              <span className="min-w-0 truncate" title={t("memberships.newChip", { name: token })}>
                {token}
              </span>
              <button type="button" className="rounded-sm p-0.5 hover:bg-destructive/15" aria-label={t("memberships.remove", { name: token })} onClick={(e) => (e.stopPropagation(), setCreated(created.filter((_, j) => j !== i)))}>
                <HugeiconsIcon icon={Cancel01Icon} className="size-3" strokeWidth={2.5} />
              </button>
            </li>
          ))}
          {missing.map((token, i) => (
            <li key={`missing:${token}`} className="inline-flex items-center gap-1 rounded-md border border-dashed border-destructive py-0.5 ps-2 pe-1 text-sm text-destructive" data-ckui="entity-chip-missing">
              <span className="line-through">{token}</span>
              <button type="button" className="rounded-sm p-0.5 hover:bg-destructive/15" aria-label={t("memberships.remove", { name: token })} onClick={(e) => (e.stopPropagation(), setMissing((all) => all.filter((_, j) => j !== i)))}>
                <HugeiconsIcon icon={Cancel01Icon} className="size-3" strokeWidth={2.5} />
              </button>
            </li>
          ))}
        </ul>
        <input
          ref={input}
          id={`${id}-input`}
          role="combobox"
          aria-label={t("memberships.add", { kind: p.label })}
          aria-expanded={listOpen}
          aria-controls={`${id}-list`}
          aria-activedescendant={listOpen && current >= 0 ? `${id}-${current}` : undefined}
          aria-autocomplete="list"
          autoComplete="off"
          disabled={p.disabled}
          className="min-w-32 flex-1 bg-transparent text-sm outline-none placeholder:text-muted-foreground"
          placeholder={p.memberships.length || missing.length || created.length ? "" : t("memberships.chipsPlaceholder")}
          value={text}
          onChange={(e) => type(e.target.value)}
          onBlur={() => {
            if (fragment) commit([fragment]);
            setText("");
          }}
          onKeyDown={(e) => {
            if (e.key === "Backspace" && text === "") {
              e.preventDefault();
              removeLast();
            } else if (e.key === "ArrowDown" && listOpen) {
              e.preventDefault();
              setActive(Math.min(options.length - 1, current + 1));
            } else if (e.key === "ArrowUp" && listOpen) {
              e.preventDefault();
              setActive(Math.max(0, current - 1));
            } else if (e.key === "Enter") {
              e.preventDefault();
              const option = listOpen ? options[current] : undefined;
              if (option) pick(option);
              else if (fragment) {
                commit([fragment]);
                setText("");
              }
            } else if (e.key === "Escape") setText("");
          }}
        />
        {listOpen && (
          <ul id={`${id}-list`} role="listbox" aria-label={p.label} className="absolute start-0 top-full z-10 mt-1 grid w-full overflow-hidden rounded-md border border-border bg-popover text-popover-foreground shadow-md">
            {options.map((g, i) =>
              g ? (
                <li
                  key={g.id}
                  id={`${id}-${i}`}
                  role="option"
                  aria-selected={i === current}
                  className={cn("flex cursor-pointer items-baseline justify-between gap-2 px-3 py-1.5 text-sm", i === current && "bg-accent text-accent-foreground")}
                  onMouseEnter={() => setActive(i)}
                  onMouseDown={(e) => {
                    e.preventDefault();
                    pick(g);
                  }}
                >
                  <span className="min-w-0 truncate">{entityDisplayName(g)}</span>
                  <span className="text-xs text-muted-foreground">{g.slug}</span>
                </li>
              ) : (
                <li
                  key="create"
                  id={`${id}-${i}`}
                  role="option"
                  aria-selected={i === current}
                  className={cn("flex cursor-pointer items-center gap-2 px-3 py-1.5 text-sm", suggestions.length > 0 && "border-b border-border", i === current && "bg-accent text-accent-foreground")}
                  data-ckui="entity-create-option"
                  onMouseEnter={() => setActive(i)}
                  onMouseDown={(e) => {
                    e.preventDefault();
                    commit([fragment]);
                    setText("");
                  }}
                >
                  <HugeiconsIcon icon={Add01Icon} className="size-3.5 shrink-0 text-muted-foreground" strokeWidth={2} aria-hidden />
                  <span className="min-w-0 truncate">{t("memberships.createOption", { name: fragment })}</span>
                </li>
              ),
            )}
          </ul>
        )}
      </div>
      {created.length > 0 && <p className="text-xs text-muted-foreground">{p.needsScope ? t("memberships.needsScope", { scope: p.needsScope }) : t("memberships.newHint")}</p>}
      {missing.length > 0 && (
        <p className="text-xs text-destructive" role="status">
          {t("memberships.notFound", { names: missing.join(", ") })}
        </p>
      )}
      <ErrorLine error={found.error} />
      {detail && open !== null && (
        <ul>
          <MembershipRow
            m={detail}
            card={p.cards.get(detail.group_id ?? "")}
            spec={p.spec}
            labels={p.labels}
            versions={p.versions}
            allowVersionChange={p.allowVersionChange}
            versionLabel={p.versionLabel}
            onChange={(patch) => p.onChange(open, patch)}
            onRemove={() => {
              setOpen(null);
              p.onRemove(open);
            }}
          />
        </ul>
      )}
    </div>
  );
}

const NONE = "__none__";

/** A version a membership may target. */
export interface VersionChoice {
  id: string;
  label: string;
}

export function MembershipRow({
  m: x,
  card,
  spec,
  labels,
  versions,
  allowVersionChange = true,
  versionLabel,
  onChange,
  onRemove,
}: {
  m: Membership;
  card?: EntityCard;
  spec: EntityKind;
  labels?: Labels;
  versions?: readonly VersionChoice[];
  allowVersionChange?: boolean;
  versionLabel: (id: string) => string;
  onChange: (patch: Partial<Membership>) => void;
  onRemove: () => void;
}) {
  const { t } = useMessages();
  const id = useId();
  const name = card ? card.name || card.slug : (x.group_id ?? "");
  const versionIds = [...new Set([...(versions ?? []).map((v) => v.id), ...(x.version_id ? [x.version_id] : [])])];
  return (
    <li className="flex flex-wrap items-center gap-2 rounded-md border border-border p-2" data-ckui="membership" data-entity={card?.slug} data-state={x.state ?? "active"}>
      <span className="min-w-0 flex-1 font-medium break-words">{name}</span>
      {x.state === "proposed" && (
        <>
          <Badge variant="secondary">{t("memberships.proposed")}</Badge>
          <Button type="button" size="xs" variant="outline" onClick={() => onChange({ state: "active" })}>
            {t("memberships.accept")}
          </Button>
        </>
      )}
      {allowVersionChange && allowsEntityScope(spec, "version") && versionIds.length > 0 && (
        <Select value={x.version_id ?? NONE} onValueChange={(v) => onChange({ version_id: v === NONE ? undefined : String(v) })}>
          <SelectTrigger size="sm" aria-label={t("memberships.versionOf", { name })}>
            <SelectValue>{(v: string) => (v === NONE ? t("memberships.wholeContent") : versionLabel(v))}</SelectValue>
          </SelectTrigger>
          <SelectContent>
            {allowsEntityScope(spec, "content") && <SelectItem value={NONE}>{t("memberships.wholeContent")}</SelectItem>}
            {versionIds.map((v) => (
              <SelectItem key={v} value={v}>
                {versionLabel(v)}
              </SelectItem>
            ))}
          </SelectContent>
        </Select>
      )}
      <RoleField spec={spec} labels={labels} value={x.role ?? ""} label={t("memberships.roleOf", { name })} onChange={(role) => onChange({ role: role || undefined })} />
      {spec.ordered && (
        <div className="flex items-center gap-1">
          <Label htmlFor={`${id}-pos`} className="text-xs text-muted-foreground">
            {t("memberships.position")}
          </Label>
          <Input
            id={`${id}-pos`}
            className="h-8 w-20"
            type="number"
            min={0}
            step={1}
            value={x.position ?? ""}
            placeholder={t("memberships.last")}
            onChange={(e) => onChange({ position: e.target.value === "" ? undefined : Math.max(0, Math.trunc(Number(e.target.value))) })}
          />
        </div>
      )}
      <Button type="button" size="xs" variant="ghost" aria-label={t("memberships.remove", { name })} onClick={onRemove}>
        {t("common.remove")}
      </Button>
    </li>
  );
}

/** A membership's role: typed as written on a free-text kind, else one of the declared roles; nothing on a kind without roles. */
export function RoleField({ spec, labels, value, label, onChange }: { spec: EntityKind; labels?: Labels; value: string; label: string; onChange: (role: string) => void }) {
  const { t } = useMessages();
  if (spec.free_text_roles)
    return <Input className="h-8 w-44" value={value} aria-label={label} placeholder={t("memberships.role")} onChange={(e) => onChange(e.target.value)} data-ckui="role-text" />;
  if (!spec.roles?.length) return null;
  return (
    <Select value={value || NONE} onValueChange={(v) => onChange(v === NONE ? "" : String(v))}>
      <SelectTrigger size="sm" aria-label={label}>
        <SelectValue>{(v: string) => (v === NONE ? t("memberships.noRole") : labelOf(labels, v))}</SelectValue>
      </SelectTrigger>
      <SelectContent>
        <SelectItem value={NONE}>{t("memberships.noRole")}</SelectItem>
        {spec.roles.map((r) => (
          <SelectItem key={r} value={r}>
            {labelOf(labels, r)}
          </SelectItem>
        ))}
      </SelectContent>
    </Select>
  );
}
