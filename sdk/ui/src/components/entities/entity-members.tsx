import { Cancel01Icon, Image01Icon, Tick02Icon } from "@hugeicons/core-free-icons";
import { HugeiconsIcon } from "@hugeicons/react";
import { cn } from "cn";
import { useCallback, useEffect, useId, useMemo, useState, type ReactNode } from "react";
import type { ContentKitUiAppearance } from "../../appearance.js";
import type { ContentKitClient } from "../../client/client.js";
import { ratio } from "../../client/aspect.js";
import { allowsEntityScope } from "../../client/entity-scopes.js";
import type { Card, Content, EntityDetail, EntityKind, Membership } from "../../client/generated/wire.js";
import { useLanguageName, useMessages } from "../../i18n/context.js";
import { useContentKitClient, type ContentKitErrorHandler } from "../../react/context.js";
import { useTypeahead, type TypeaheadLookupQuery } from "../../react/discovery.js";
import { useEntityMembers, useKinds, type Member } from "../../react/entities.js";
import { usePresets } from "../../react/public.js";
import { ContentKitUiRoot } from "../../scope.js";
import { Badge } from "#ckui/ui/badge";
import { Button, buttonVariants } from "#ckui/ui/button";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "#ckui/ui/select";
import { Skeleton } from "#ckui/ui/skeleton";
import { contentStatus } from "../../client/content-status.js";
import { accessLabel } from "../admin/content-manager.js";
import { contentSubtitle } from "../admin/content-label.js";
import { versionLabel } from "../content/editors.js";
import { SortableList } from "../sortable-list.js";
import { contentError, ErrorLine, useAction } from "../social/parts.js";
import { RoleField } from "./entity-chips.js";
import { labelOf, roleLabel, takesRoles, type Labels } from "./parts.js";
import { editor, contentManager } from "../../locales/admin/en.js";

// The admin namespaces this module shows, as English defaults.
const WORDS = { ...editor, ...contentManager };

const NONE = "__none__";
const UNDO_MS = 8000;
// The managed listing hydrates at most this many ids per request.
const BATCH = 100;

export interface EntityMembersProps {
  entity: Pick<EntityDetail, "id" | "kind" | "name" | "slug" | "cover" | "code">;
  labels?: Labels;
  /** Where a member's card links, e.g. its admin editor; none: not a link. */
  contentHref?: (content: Content) => string | undefined;
  /** Where a new item of a content kind starts already in this entity, e.g. the host's editor with `?with=<code>`; none: no action. */
  newContentHref?: (contentKind: string, entity: EntityMembersProps["entity"]) => string | undefined;
  /** Replaces a member's card body; default its cover and title. */
  renderContent?: (member: Membership, content?: Content) => ReactNode;
  /** Optional host subtitle formatter for member cards/rows. */
  formatSubtitle?: (content: Content) => string | undefined;
  /** Select a member's cover as the entity's. */
  onUseCover?: (contentId: string) => Promise<unknown>;
  pageSize?: number;
  client?: ContentKitClient;
  onError?: ContentKitErrorHandler;
  className?: string;
  appearance?: ContentKitUiAppearance;
}

const refKey = (x: Membership) => `${x.content_id}|${x.version_id ?? ""}`;

/** Members' contents by id through the managed listing: drafts and deleted ones too. */
function useMemberContents(ids: readonly string[], client: ContentKitClient) {
  const [byId, setById] = useState<ReadonlyMap<string, Content>>(new Map());
  const wanted = useMemo(() => [...new Set(ids)].sort(), [ids]);
  useEffect(() => {
    const missing = wanted.filter((id) => !byId.has(id));
    if (!missing.length) return;
    const ctl = new AbortController();
    const batches: string[][] = [];
    for (let i = 0; i < missing.length; i += BATCH) batches.push(missing.slice(i, i + BATCH));
    // A failed lookup leaves the member's id as its label; the list stays usable.
    void Promise.all(batches.map((b) => client.contents.manage({ ids: b, limit: b.length }, ctl.signal).catch(() => [] as Content[]))).then((pages) => {
      if (ctl.signal.aborted) return;
      setById((cur) => {
        const next = new Map(cur);
        for (const c of pages.flat()) next.set(c.id, c);
        return next;
      });
    });
    return () => ctl.abort();
    // byId is read, not a trigger: only new ids fetch.
  }, [wanted, client]); // eslint-disable-line react-hooks/exhaustive-deps
  return byId;
}

const coverOf = (c?: Content) => c?.cover?.url ?? c?.versions.find((v) => v.cover?.url)?.cover?.url;

/**
 * Staff: an entity's contents as cover cards grouped by content kind (an
 * ordered kind as a reorderable list), each with its access, state, role and
 * version; add one by searching titles, remove or use its cover on hover.
 */
export function EntityMembers(p: EntityMembersProps) {
  const m = useMessages(WORDS);
  const { t } = m;
  const languageName = useLanguageName();
  const client = useContentKitClient(p.client);
  const { kinds } = useKinds({ client: p.client });
  const { presets } = usePresets({ client: p.client });
  const spec: EntityKind = kinds?.entity_kinds?.[p.entity.kind] ?? {};
  const members = useEntityMembers(p.entity.id, { pageSize: p.pageSize, client: p.client });
  const contents = useMemberContents(
    useMemo(() => members.items.map((x) => x.content_id!).filter(Boolean), [members.items]),
    client,
  );
  const save = useAction("membership.save", p.onError);
  // The last removal, offered back for a few seconds.
  const [removed, setRemoved] = useState<{ member: Membership; name: string } | null>(null);
  useEffect(() => {
    if (!removed) return;
    const timer = setTimeout(() => setRemoved(null), UNDO_MS);
    return () => clearTimeout(timer);
  }, [removed]);
  const title = (x: Membership) => contents.get(x.content_id ?? "")?.title || x.content_id || "";
  const spoken = (x: Member) => `${title(x)}${x.version_id ? ` (${t("memberships.version")})` : ""}`;
  // Every role of one member shares its place: order unique content and version pairs.
  const order = (items: Member[]) => [...new Map(items.map((x) => [refKey(x), { content_id: x.content_id!, version_id: x.version_id }])).values()];
  const strip = ({ id: _id, ...x }: Member): Membership => x;
  const versionBadgeLabel = (x: Member, c?: Content) => {
    if (!x.version_id) return undefined;
    const version = c?.versions.find((v) => v.id === x.version_id);
    return (version && versionLabel(version, languageName, p.labels)) || t("memberships.version");
  };
  const subtitleOf = (x: Member, c?: Content) => {
    if (!c) return undefined;
    if (p.formatSubtitle) return p.formatSubtitle(c);
    const presentation = kinds?.kinds[c.kind]?.presentation;
    const version = x.version_id ? c.versions.find((v) => v.id === x.version_id) : c.versions[0];
    const formatNumber = (n: string) =>
      presentation === "player" ? t("contents.episode", { n }) : presentation === "reader" ? t("contents.chapter", { n }) : `#${n}`;
    return contentSubtitle(c, version, formatNumber);
  };
  const badges = (x: Member, c?: Content) => {
    const versionText = versionBadgeLabel(x, c);
    return (
      <>
        {c && c.access.level !== "public" && <Badge variant="secondary">{accessLabel(t, c.access, p.labels)}</Badge>}
        {c && (c.state === "deleted" || contentStatus(c) !== "published") && (
          <Badge variant={c.state === "deleted" ? "destructive" : "outline"}>{t(c.state === "deleted" ? "contentManager.deleted" : `contentManager.${contentStatus(c)}`)}</Badge>
        )}
        {versionText && <Badge variant="outline" data-ckui="member-version">{versionText}</Badge>}
        {x.role && <Badge variant="secondary">{roleLabel(spec, p.labels, x.role)}</Badge>}
        {x.state === "proposed" && <Badge variant="secondary">{t("memberships.proposed")}</Badge>}
      </>
    );
  };
  const actions = (x: Member) => (
    <>
      {x.state === "proposed" && (
        <Button size="icon-xs" variant="secondary" disabled={save.pending} aria-label={`${t("memberships.accept")}: ${spoken(x)}`} title={t("memberships.accept")}
          onClick={() => void save.run(() => members.add([{ ...strip(x), state: "active" }]))}>
          <HugeiconsIcon icon={Tick02Icon} strokeWidth={2.5} />
        </Button>
      )}
      {p.onUseCover && !x.version_id && (
        <Button size="icon-xs" variant="secondary" aria-label={`${t("memberships.useCover")}: ${spoken(x)}`} title={t("memberships.useCover")}
          disabled={save.pending || (p.entity.cover?.content_id === x.content_id && !p.entity.cover?.auto)}
          onClick={() => void save.run(() => p.onUseCover!(x.content_id!))}>
          <HugeiconsIcon icon={Image01Icon} strokeWidth={2} />
        </Button>
      )}
      <Button size="icon-xs" variant="secondary" disabled={save.pending} aria-label={t("memberships.remove", { name: spoken(x) })} title={t("common.remove")}
        onClick={() => void save.run(() => members.remove([strip(x)])).then((d) => d !== undefined && setRemoved({ member: strip(x), name: spoken(x) }))}>
        <HugeiconsIcon icon={Cancel01Icon} strokeWidth={2.5} />
      </Button>
    </>
  );
  // Each content kind's cover shape: wide for players (videos), portrait for reader works.
  const shapeOf = (kind?: string) =>
    ratio(presets.find((r) => r.kind === kind && r.name === "cover")?.aspect) ?? (kinds?.kinds[kind ?? ""]?.presentation === "player" ? 16 / 9 : 7 / 10);
  const thumb = (c: Content | undefined, className: string) => {
    const url = coverOf(c);
    const style = { aspectRatio: String(shapeOf(c?.kind)) };
    return url ? <img src={url} alt="" loading="lazy" className={cn("bg-muted object-cover", className)} style={style} /> : <span aria-hidden className={cn("block bg-muted", className)} style={style} />;
  };
  const linked = (x: Member, body: ReactNode, className?: string) => {
    const c = contents.get(x.content_id ?? "");
    const href = c && p.contentHref?.(c);
    return href ? <a href={href} className={cn("hover:underline", className)}>{body}</a> : <span className={className}>{body}</span>;
  };
  const card = (x: Member) => {
    const c = contents.get(x.content_id ?? "");
    const subtitle = subtitleOf(x, c);
    return (
      <li key={x.id} className="group/member relative grid content-start gap-1.5" data-ckui="entity-member" data-content={x.content_id} data-state={x.state ?? "active"}>
        {p.renderContent ? (
          p.renderContent(x, c)
        ) : (
          <>
            {linked(x, thumb(c, "w-full rounded-md"), "block")}
            {linked(x, title(x), cn("line-clamp-2 text-sm font-medium break-words", !c && "font-mono text-xs"))}
            {subtitle && <span className="truncate text-xs text-muted-foreground" data-ckui="member-subtitle">{subtitle}</span>}
          </>
        )}
        <span className="flex flex-wrap gap-1">{badges(x, c)}</span>
        {/* Shown on touch screens, which have no hover; quieter until hovered where there is one. */}
        <span className="absolute end-1 top-1 flex gap-1 transition-opacity [@media(hover:hover)]:not-group-hover/member:not-focus-within:opacity-70">{actions(x)}</span>
      </li>
    );
  };
  const row = (x: Member, handle?: ReactNode) => {
    const c = contents.get(x.content_id ?? "");
    const subtitle = subtitleOf(x, c);
    return (
      <div className="group/member flex flex-wrap items-center gap-2" data-ckui="entity-member" data-content={x.content_id} data-state={x.state ?? "active"}>
        {handle}
        {x.position !== undefined && <span className="w-8 text-xs text-muted-foreground tabular-nums">{x.position}</span>}
        {p.renderContent ? (
          <span className="min-w-0 flex-1">{p.renderContent(x, c)}</span>
        ) : (
          <>
            {linked(x, thumb(c, cn("rounded-md", shapeOf(c?.kind) >= 1 ? "w-28" : "w-16")), "shrink-0")}
            <div className="grid min-w-0 flex-1 gap-0.5">
              {linked(x, title(x), cn("break-words", !c && "font-mono text-xs"))}
              {subtitle && <span className="truncate text-xs text-muted-foreground" data-ckui="member-subtitle">{subtitle}</span>}
            </div>
          </>
        )}
        {badges(x, c)}
        <span className="flex gap-1 opacity-60 transition-opacity group-hover/member:opacity-100 focus-within:opacity-100">{actions(x)}</span>
      </div>
    );
  };
  // Unordered kinds read best as covers per content kind; unknown kinds last.
  const byKind = useMemo(() => {
    const out = new Map<string, Member[]>();
    for (const x of members.items) {
      const kind = contents.get(x.content_id ?? "")?.kind ?? "";
      out.set(kind, [...(out.get(kind) ?? []), x]);
    }
    return [...out].sort(([a], [b]) => (a === "" ? 1 : b === "" ? -1 : a.localeCompare(b)));
  }, [members.items, contents]);
  const allowedContentKinds = useMemo(
    () => Object.entries(kinds?.kinds ?? {}).filter(([, k]) => k.entities?.includes(p.entity.kind)).map(([kind]) => kind),
    [kinds, p.entity.kind],
  );
  // Version-level kinds link a version, which a new item does not have yet.
  const starts = !allowsEntityScope(spec, "content")
    ? []
    : allowedContentKinds.flatMap((kind) => {
        const href = p.newContentHref?.(kind, p.entity);
        return href ? [{ kind, href }] : [];
      });
  return (
    <ContentKitUiRoot appearance={p.appearance} className={cn("grid gap-4 rounded-lg border border-border bg-muted/30 p-4 text-sm", p.className)} data-ckui="entity-members">
      <div className="grid gap-0.5">
        <h3 className="text-sm font-medium" data-ckui="entity-members-heading">
          {t("memberships.members")}
          {!members.loading && (
            <span className="ms-1.5 font-normal text-muted-foreground tabular-nums">
              ({new Intl.NumberFormat(m.language).format(members.items.length)}{members.hasMore ? "+" : ""})
            </span>
          )}
        </h3>
        <p className="text-xs text-muted-foreground">{t("entityEditor.savesNow")}</p>
      </div>
      {starts.length > 0 && (
        <div className="flex flex-wrap gap-2">
          {starts.map((x) => (
            <a key={x.kind} href={x.href} className={buttonVariants({ variant: "outline", size: "sm" })} data-ckui="entity-member-new">
              {t("memberships.newContent", { kind: labelOf(p.labels, x.kind, "one"), name: p.entity.name || p.entity.slug })}
            </a>
          ))}
        </div>
      )}
      <AddContent spec={spec} contentKinds={allowedContentKinds} labels={p.labels} client={client} onAdd={(x) => save.run(() => members.add([x]))} />
      {members.loading && !members.items.length ? (
        <Skeleton className="h-40 w-full" />
      ) : members.error && !members.items.length ? (
        <div role="alert" className="grid justify-items-start gap-2">
          <p className="text-destructive">{contentError(m, members.error)}</p>
          <Button size="sm" variant="outline" onClick={members.reload}>
            {t("common.retry")}
          </Button>
        </div>
      ) : !members.items.length ? (
        <p className="text-muted-foreground">{t("memberships.noMembers")}</p>
      ) : spec.ordered ? (
        <SortableList
          items={members.items}
          id={(x) => x.id}
          name={spoken}
          label={t("memberships.members")}
          disabled={save.pending}
          onMove={(from, to) => {
            const items = [...members.items];
            const [moved] = items.splice(from, 1);
            items.splice(to, 0, moved!);
            void save.run(() => members.reorder(order(items)));
          }}
        >
          {(x, handle) => row(x, handle)}
        </SortableList>
      ) : (
        byKind.map(([kind, items]) => (
          <section key={kind || "other"} className="grid gap-2" data-ckui="entity-members-kind" data-kind={kind}>
            {byKind.length > 1 && kind && <h4 className="text-xs font-medium text-muted-foreground uppercase">{labelOf(p.labels, kind, "other")}</h4>}
            <ul className={cn("grid gap-3", shapeOf(kind) >= 1 ? "grid-cols-[repeat(auto-fill,minmax(11rem,1fr))]" : "grid-cols-[repeat(auto-fill,minmax(7.5rem,1fr))]")}>{items.map(card)}</ul>
          </section>
        ))
      )}
      {members.hasMore && (
        <div className="grid justify-items-center gap-2">
          {members.error && <p role="alert" className="text-destructive">{contentError(m, members.error)}</p>}
          <Button variant="outline" size="sm" disabled={members.loadingMore} onClick={() => void members.loadMore()}>
            {members.loadingMore ? t("entities.loading") : members.error ? t("common.retry") : t("entities.loadMore")}
          </Button>
        </div>
      )}
      {/* Held at the bottom of the screen while the members are in view, wherever the removed one was. */}
      <div role="status" className="sticky bottom-4 z-10 empty:hidden" data-ckui="member-removed">
        {removed && (
          <span className="flex flex-wrap items-center gap-2 rounded-xl border border-border bg-background px-4 py-3 shadow-md">
            <span className="min-w-0 flex-1 break-words">{t("memberships.removed", { name: removed.name })}</span>
            <Button
              size="sm"
              variant="outline"
              disabled={save.pending}
              onClick={() => {
                // Its own position comes back with it, so an ordered member returns to its place.
                const member = removed.member;
                void save.run(() => members.add([member])).then((d) => d !== undefined && setRemoved(null));
              }}
            >
              {t("editor.undo")}
            </Button>
          </span>
        )}
      </div>
      <ErrorLine error={save.error} />
    </ContentKitUiRoot>
  );
}

/** A title search over contents the caller manages; picking one adds it, after its role or version when the kind has them. */
function AddContent({ spec, contentKinds, labels, client, onAdd }: { spec: EntityKind; contentKinds: readonly string[]; labels?: Labels; client: ContentKitClient; onAdd: (m: Membership) => Promise<unknown> }) {
  const { t } = useMessages(WORDS);
  const id = useId();
  const [text, setText] = useState("");
  const [active, setActive] = useState(0);
  const [picked, setPicked] = useState<{ card: Card; versions?: Content["versions"] } | null>(null);
  const [version, setVersion] = useState("");
  const [role, setRole] = useState("");
  const request = useCallback(
    (q: TypeaheadLookupQuery, signal: AbortSignal) =>
      client.discovery.adminSuggestions({
        q: q.q,
        display_language: q.display_language,
        content_kinds: contentKinds.length ? contentKinds : undefined,
        include_contents: true,
        include_entities: false,
        limit: 8,
      }, signal),
    [client, contentKinds],
  );
  const found = useTypeahead(text, { request, client, limit: 8 });
  const results = found.contents;
  const listOpen = text.trim() !== "" && !picked && results.length > 0;
  useEffect(() => setActive(0), [text]);
  const detailed = allowsEntityScope(spec, "version") || takesRoles(spec);
  const wholeContent = allowsEntityScope(spec, "content");
  const only = !wholeContent && picked?.versions?.length === 1 ? picked.versions[0]!.id : "";
  const chosen = version || only;
  const reset = () => {
    setText("");
    setPicked(null);
    setVersion("");
  };
  const add = (card: Card, v?: string) =>
    void onAdd({ content_id: card.id, version_id: v || undefined, role: role || undefined }).then((d) => d !== undefined && reset());
  const pick = (card: Card) => {
    if (!detailed) return add(card);
    setPicked({ card });
    setVersion("");
    setText(card.title);
    // A version-level kind links one version: list the picked content's.
    if (allowsEntityScope(spec, "version"))
      void client.contents.manage({ ids: [card.id], limit: 1 }).then(
        (r) => setPicked((cur) => (cur?.card.id === card.id ? { card, versions: r[0]?.versions?.filter((v) => v.state !== "deleted") } : cur)),
        () => undefined,
      );
  };
  return (
    <div className="grid gap-2" data-ckui="add-member">
      <div className="relative">
        <input
          id={`${id}-q`}
          role="combobox"
          aria-label={t("memberships.searchContent")}
          aria-expanded={listOpen}
          aria-controls={`${id}-list`}
          aria-activedescendant={listOpen ? `${id}-${active}` : undefined}
          aria-autocomplete="list"
          autoComplete="off"
          className="h-8 w-full rounded-md border border-input bg-transparent px-2.5 text-sm outline-none placeholder:text-muted-foreground focus-visible:border-ring focus-visible:ring-2 focus-visible:ring-ring/40"
          placeholder={t("memberships.searchContent")}
          value={text}
          onChange={(e) => {
            setText(e.target.value);
            setPicked(null);
          }}
          onKeyDown={(e) => {
            if (e.key === "ArrowDown" && listOpen) {
              e.preventDefault();
              setActive((a) => Math.min(results.length - 1, a + 1));
            } else if (e.key === "ArrowUp" && listOpen) {
              e.preventDefault();
              setActive((a) => Math.max(0, a - 1));
            } else if (e.key === "Enter" && listOpen) {
              e.preventDefault();
              pick(results[active]!);
            } else if (e.key === "Escape") reset();
          }}
        />
        {listOpen && (
          <ul id={`${id}-list`} role="listbox" aria-label={t("memberships.searchContent")} className="absolute start-0 top-full z-10 mt-1 grid w-full overflow-hidden rounded-md border border-border bg-popover text-popover-foreground shadow-md">
            {results.map((c, i) => (
              <li
                key={c.id}
                id={`${id}-${i}`}
                role="option"
                aria-selected={i === active}
                className={cn("flex cursor-pointer items-center gap-2 px-2 py-1.5 text-sm", i === active && "bg-accent text-accent-foreground")}
                onMouseEnter={() => setActive(i)}
                onMouseDown={(e) => {
                  e.preventDefault();
                  pick(c);
                }}
              >
                {c.cover[0]?.url ? <img src={c.cover[0].url} alt="" className="h-9 w-6 shrink-0 rounded-sm object-cover" /> : <span aria-hidden className="h-9 w-6 shrink-0 rounded-sm bg-muted" />}
                <span className="min-w-0 flex-1 truncate">{c.title}</span>
                <span className="text-xs text-muted-foreground">{labelOf(labels, c.kind, "one")}</span>
              </li>
            ))}
          </ul>
        )}
        {text.trim() !== "" && !picked && !found.loading && !found.error && found.query === text.trim() && !results.length && (
          <p className="mt-1 text-xs text-muted-foreground">{t("memberships.noMatches")}</p>
        )}
        <ErrorLine error={found.error} />
      </div>
      {picked && (
        <div className="flex flex-wrap items-end gap-2" data-ckui="add-member-details">
          {allowsEntityScope(spec, "version") && (
            <Select value={chosen || NONE} onValueChange={(v) => setVersion(v === NONE ? "" : String(v))}>
              <SelectTrigger size="sm" aria-label={t("memberships.version")}>
                <SelectValue>{(v: string) => (v === NONE ? t(wholeContent ? "memberships.wholeContent" : "memberships.chooseVersion") : (picked.versions?.find((x) => x.id === v)?.title ?? v))}</SelectValue>
              </SelectTrigger>
              <SelectContent>
                {wholeContent && <SelectItem value={NONE}>{t("memberships.wholeContent")}</SelectItem>}
                {(picked.versions ?? []).map((v, i) => (
                  <SelectItem key={v.id} value={v.id}>
                    {v.title || `#${i + 1}`}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
          )}
          <RoleField spec={spec} labels={labels} value={role} label={t("memberships.role")} onChange={setRole} />
          <Button size="sm" disabled={!wholeContent && !chosen} onClick={() => add(picked.card, chosen)}>
            {t("memberships.addMember")}
          </Button>
          <Button size="sm" variant="ghost" onClick={reset}>
            {t("common.cancel")}
          </Button>
        </div>
      )}
    </div>
  );
}
