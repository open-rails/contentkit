import { useEntityName } from "../../react/context.js";
import { cn } from "cn";
import { useCallback, useContext, useEffect, useId, useMemo, useState, type MouseEvent, type ReactNode } from "react";
import type { ContentKitClient } from "../../client/client.js";
import { humanize } from "../../client/entity-fields.js";
import { safeUrl } from "../../client/safe-url.js";
import { isClientNavigation } from "../content/in-app-link.js";
import type { Avatar, EntityCard, EntitiesCover, EntityKind } from "../../client/generated/wire.js";
import { useMessages } from "../../i18n/context.js";
import { ContentKitContext } from "../../react/context.js";
import { useTypeahead } from "../../react/discovery.js";
import { Input } from "#ckui/ui/input";
import { ProfileImage } from "../profile-image.js";
import { ErrorLine } from "../social/feedback.js";

/** A entity as covers and links need it. */
export type EntityLike = Pick<EntityCard, "id" | "kind" | "name" | "slug" | "path"> & { cover?: EntitiesCover; avatar?: Avatar };

/** Display names of kinds, attributes, roles and values by identifier; a missing one shows the identifier humanized. A kind may name one and many apart, and may include a helper description. */
export type Labels = Readonly<Record<string, string | { one: string; other: string; description?: string }>>;

/** Simple English plural of a humanized kind identifier without a host label. */
function pluralizeWord(word: string): string {
  if (!word) return word;
  const lower = word.toLowerCase();
  if (lower.endsWith("s") && !lower.endsWith("ss")) return word;
  if (/[^aeiou]y$/i.test(word)) return `${word.slice(0, -1)}ies`;
  if (/(?:ch|sh|x|z|ss)$/i.test(word)) return `${word}es`;
  return `${word}s`;
}

/** A label; a kind's plural only when asked for, since traits, tiers, attributes and values have none. */
export const labelOf = (labels: Labels | undefined, id: string, form: "one" | "other" = "one") => {
  const label = labels?.[id];
  if (label !== undefined) return typeof label === "string" ? label : label[form];
  const base = humanize(id);
  return form === "other" ? pluralizeWord(base) : base;
};

/** Optional helper description for an attribute or kind from host labels. */
export const descriptionOf = (labels: Labels | undefined, id: string): string | undefined => {
  const label = labels?.[id];
  return label && typeof label === "object" ? label.description : undefined;
};

/** Whether a kind's memberships take a role: a declared one or, with `free_text_roles`, any. */
export const takesRoles = (spec: EntityKind) => !!spec.free_text_roles || !!spec.roles?.length;

/** A membership role as shown: as written on a free-text kind, else its label. */
export const roleLabel = (spec: EntityKind, labels: Labels | undefined, role: string) => (spec.free_text_roles ? role : labelOf(labels, role));


export interface EntityCoverProps {
  entity: EntityLike;
  /** Shown instead, e.g. a cover just uploaded. */
  src?: string;
  className?: string;
}

/** A metadata entity's cover. */
export function EntityCover({ entity, ...props }: EntityCoverProps) {
  return <ProfileImage {...props} value={entity} slot="cover" marker="entity-cover" />;
}

/** A metadata entity's avatar. */
export function EntityAvatar({ entity, ...props }: EntityCoverProps) {
  return <ProfileImage {...props} value={entity} slot="avatar" marker="entity-avatar" />;
}

/** A link to a entity's page: `href`, else its canonical path; in-app through the provider's navigate. */
export function EntityLink({ entity, href, className, children }: { entity: EntityLike; href?: (g: EntityLike) => string | undefined; className?: string; children: ReactNode }) {
  const navigate = useContext(ContentKitContext)?.navigate;
  const url = safeUrl(href ? href(entity) : entity.path);
  const onClick = useCallback(
    (e: MouseEvent<HTMLAnchorElement>) => {
      if (!navigate || !isClientNavigation(e, url)) return;
      e.preventDefault();
      navigate(url);
    },
    [navigate, url],
  );
  if (!url) return <span className={className}>{children}</span>;
  return (
    <a href={url} className={className} onClick={onClick}>
      {children}
    </a>
  );
}

export interface EntityPickerProps {
  kind: string;
  /** Names in this language. */
  language?: string;
  /** Entities not offered, by id. */
  exclude?: readonly string[];
  label: string;
  onPick: (entity: EntityCard) => void;
  client?: ContentKitClient;
  autoFocus?: boolean;
  /** Staff lookup, including internal entities. Requires entity-management permission. */
  management?: boolean;
  className?: string;
}

/** A lookup over one kind's entities (GET /v1/entities or GET /v1/manage/entities). */
export function EntityPicker({ kind, language, exclude, label, onPick, client, autoFocus, className, management }: EntityPickerProps) {
  const entityDisplayName = useEntityName();
  const { t } = useMessages();
  const id = useId();
  const [text, setText] = useState("");
  const [active, setActive] = useState(0);
  const found = useTypeahead(text, { entity_kinds: [kind], display_language: language, limit: 10, client, management });
  const q = text.trim();
  const fresh = !!q && found.query === q && !found.loading;
  const results = useMemo(() => (fresh ? found.entities.filter((g) => g.kind === kind && !exclude?.includes(g.id)).slice(0, 8) : []), [fresh, found.entities, kind, exclude]);
  useEffect(() => setActive(0), [q]);
  const pick = (g: EntityCard) => {
    setText("");
    onPick(g);
  };
  const open = results.length > 0;
  return (
    <div className={cn("relative grid min-w-48 flex-1 gap-1", className)} data-ckui="entity-picker">
      <Input
        role="combobox"
        aria-label={label}
        aria-expanded={open}
        aria-controls={`${id}-list`}
        aria-activedescendant={open ? `${id}-${active}` : undefined}
        aria-autocomplete="list"
        autoComplete="off"
        className="h-8"
        value={text}
        placeholder={t("entities.searchPlaceholder")}
        autoFocus={autoFocus}
        onChange={(e) => setText(e.target.value)}
        onKeyDown={(e) => {
          if (!open) return;
          if (e.key === "ArrowDown") {
            e.preventDefault();
            setActive((a) => Math.min(results.length - 1, a + 1));
          } else if (e.key === "ArrowUp") {
            e.preventDefault();
            setActive((a) => Math.max(0, a - 1));
          } else if (e.key === "Enter") {
            e.preventDefault();
            pick(results[active]!);
          } else if (e.key === "Escape") setText("");
        }}
      />
      {open && (
        <ul id={`${id}-list`} role="listbox" aria-label={label} className="absolute top-full z-10 mt-1 grid w-full overflow-hidden rounded-md border border-border bg-popover text-popover-foreground shadow-md">
          {results.map((g, i) => (
            <li
              key={g.id}
              id={`${id}-${i}`}
              role="option"
              aria-selected={i === active}
              className={cn("flex cursor-pointer items-baseline justify-between gap-2 px-3 py-1.5", i === active && "bg-accent text-accent-foreground")}
              onMouseEnter={() => setActive(i)}
              onMouseDown={(e) => {
                e.preventDefault();
                pick(g);
              }}
            >
              <span className="min-w-0 truncate">{entityDisplayName(g)}</span>
              <span className="text-xs text-muted-foreground">{g.slug}</span>
            </li>
          ))}
        </ul>
      )}
      {q && !open && found.query === q && !found.loading && !found.error && (
        <p className="text-xs text-muted-foreground" role="status">
          {t("entities.noMatch")}
        </p>
      )}
      <ErrorLine error={found.error} />
    </div>
  );
}
