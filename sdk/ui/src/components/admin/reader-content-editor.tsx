import { cn } from "cn";
import { MediaReadinessNotice } from "../media-readiness-notice.js";
import { Delete02Icon, ImageAdd01Icon, MoreHorizontalIcon } from "@hugeicons/core-free-icons";
import { HugeiconsIcon } from "@hugeicons/react";
import { useCallback, useEffect, useId, useMemo, useRef, useState, type ReactNode } from "react";
import { futurePublishInput, parseAttributes, parseFuturePublishAt } from "../../client/entity-fields.js";
import { toContentKitError } from "../../client/errors.js";
import type { Content, ContentModel, FileInfo, EntityCard, Membership, NewEntity, RefBody, Version, VersionText } from "../../client/generated/wire.js";
import { stem } from "../../client/media/client.js";
import { uuidv4 } from "../../client/uuid.js";
import { allowsEntityScope } from "../../client/entity-scopes.js";
import { ruleFor, uploadRules } from "../../client/media/rules.js";
import { isProcessing, pageRemoved } from "../../client/media/windows.js";
import { useLanguageName, useMessages } from "../../i18n/context.js";
import { useContent } from "../../react/contents.js";
import { useErrorReporter, useGuarded } from "../../react/context.js";
import { thumbnailOf, useMediaFolder } from "../../react/folder.js";
import { useReaderFileDraft } from "../../react/reader-file-draft.js";
import { DraftHistoryProvider, useDraftHistory } from "../../react/draft-history.js";
import { useContentEntities } from "../../react/entities.js";
import { useEditorCrop } from "../../react/crop.js";
import { usePageNotices } from "../../react/page-notices.js";
import { useContentScope } from "../../react/use-resource.js";
import { Badge } from "#ckui/ui/badge";
import { Button } from "#ckui/ui/button";
import { Input } from "#ckui/ui/input";
import { Label } from "#ckui/ui/label";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "#ckui/ui/select";
import { Textarea } from "#ckui/ui/textarea";
import { Dialog, DialogContent, DialogHeader, DialogTitle } from "#ckui/ui/dialog";
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuTrigger } from "#ckui/ui/dropdown-menu";
import { PageHeading } from "../page-heading.js";
import { AttributeFields, formOf } from "../entities/fields.js";
import { EntityChips } from "../entities/entity-chips.js";
import { labelOf } from "../entities/parts.js";
import { ImageCropDialog } from "../image-crop-dialog.js";
import { MediaFolderEditor } from "../media-folder-editor.js";
import { useRevisionBase } from "../../react/revision-base.js";
import { useDraft } from "../../react/use-draft.js";
import { RuleFields, cleanRule, complete, VersionEditor, VersionStatus, SegmentsEditor, AddVersion, useNotice, versionLabel, defaultAccessRule, type Notice } from "../content/editors.js";
import { contentAccess, saveContentAccess, selectedEdition } from "../../client/edition-access.js";
import { opensAt, publicationOf, publishEarliest } from "../../client/publication.js";
import { ErrorLine, contentError, formatDate, useAction } from "../social/parts.js";
import { EditorSaveContext, useEditorSaveCoordinator } from "../content/editor-save.js";
import { ReaderManifestEditor } from "./reader-manifest.js";
import { isAudioRule } from "./page-picker.js";
import { PageNotices } from "./page-notices.js";
import { LoadFailed, NoAccess, Rows, useConfirm } from "./shell.js";
import { contentStatus, versionStatus } from "../../client/content-status.js";
import type { ContentEditorProps } from "./content-manager.js";
import { fileTitle } from "./bulk-drafts.js";
import { readerEditor, editor, contentManager, readerManifest } from "../../locales/admin/en.js";

// The admin namespaces this module shows, as English defaults.
const WORDS = { ...readerEditor, ...editor, ...contentManager, ...readerManifest };

const NO_REF: RefBody = { kind: "", id: "" };
const statusDot = { published: "bg-success", scheduled: "bg-sky-500", publishing: "bg-sky-500", draft: "bg-muted-foreground/50" } as const;
const blank = (): VersionText => ({ title: "", slug: "", description: "", body: "" });
const editableText = (version: Version | undefined, language: string): VersionText => version?.text?.[language] ?? blank();
const textOf = (text: VersionText): VersionText => ({
  ...text,
  title: text.title.trim(),
  description: text.description?.trim(),
});
class ValidationError extends Error {}

// Without a visible title, label names the section for assistive technology.
function Panel({ title, label, children, className = "" }: { title?: ReactNode; label?: string; children: ReactNode; className?: string }) {
  return (
    <section aria-label={title ? undefined : label} className={`grid min-w-0 content-start gap-4 rounded-xl border border-border bg-muted/30 p-4 ${className}`}>
      {title && <h2 className="text-base font-semibold">{title}</h2>}
      {children}
    </section>
  );
}

/** A reader work, its files and associations are one editing session. */
export function ReaderContentEditor(p: ContentEditorProps & { model: ContentModel }) {
  return <DraftHistoryProvider><ReaderContentWorkspace {...p} /></DraftHistoryProvider>;
}

function ReaderContentWorkspace(p: ContentEditorProps & { model: ContentModel }) {
  const history = useDraftHistory()!;
  const { client, scope } = useContentScope(p.client);
  const m = useMessages(WORDS);
  const { t } = m;
  const languageName = useLanguageName();
  const ids = useId();
  const guarded = useGuarded();
  const report = useErrorReporter(p.onError);
  const model = p.model,
    spec = model.kinds[p.kind]!;
  const originalAndVersion = spec.title_policy === "original_and_version";
  const offered = p.languages?.map((l) => (typeof l === "string" ? { value: l, label: l } : l));
  const languages = offered?.length ? offered : model.languages.map((l) => ({ value: l, label: l }));
  const languageKey = languages.map((l) => l.value).join("|");
  // A new item starts in the admin's language when the site offers it.
  const [language, setLanguage] = useState(() => (!p.id && languages.find((l) => l.value === m.language || l.value === m.language?.split("-")[0])?.value) || (languages[0]?.value ?? "en"));
  const [chosen, setChosen] = useState("");
  const ed = useContent(p.id, p.kind, language, { client });
  const [created, setCreated] = useState<Content | null>(null);
  const item = ed.content ?? created;
  const owned = useRef({ item, scope, alive: true });
  owned.current.item = item;
  useEffect(() => {
    const owner = owned.current;
    owner.alive = true;
    return () => {
      owner.alive = false;
    };
  }, []);
  const current = () => owned.current.alive && owned.current.scope === scope;
  const creating = useRef<Promise<Content> | null>(null);
  const [allocating, setAllocating] = useState(false);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<unknown>();
  const [notice, setNotice] = useState<Notice>(null);
  const [versionScheduleTarget, setVersionScheduleTarget] = useState<HTMLDivElement | null>(null);
  const [versionActionsTarget, setVersionActionsTarget] = useState<HTMLDivElement | null>(null);
  const [versionReaderTarget, setVersionReaderTarget] = useState<HTMLDivElement | null>(null);
  const [versionRestoreTarget, setVersionRestoreTarget] = useState<HTMLDivElement | null>(null);
  const [versionSchedule, setVersionSchedule] = useState("");
  const [stagedLanguage, setStagedLanguage] = useState<{ version: string; language: string } | null>(null);
  const [coverChoices, setCoverChoices] = useState(false);
  const [draftGeneration, setDraftGeneration] = useState(0);
  const [addingVersion, setAddingVersion] = useState(false);
  const [toolsExpanded, setToolsExpanded] = useState(false);
  // A page tile picked as the thumbnail's source, and the cover upload being cropped.
  const [page, setPage] = useState<FileInfo | null>(null);
  const [thumb, setThumb] = useState<{ path: string; aspect: string } | null>(null);
  const versions = useMemo(() => [...(item?.versions ?? [])].sort((a, b) => a.position - b.position), [item?.versions]);
  const selectedCode = p.versionCode ?? chosen;
  const version = selectedCode ? versions.find((v) => v.code === selectedCode) : versions.find((v) => v.state !== "deleted") ?? versions[0];
  const editionDeleted = version?.state === "deleted";
  const noticeText = useNotice(notice, p.kind, item, version, client);
  const { id: contentID, versionCode, onVersionChange, onLeaveGuard } = p;
  const canonical = useRef("");
  useEffect(() => {
    if (!contentID || !item || !version || versionCode || !onVersionChange) return;
    const key = `${item.id}:${version.code}`;
    if (canonical.current === key) return;
    canonical.current = key;
    onVersionChange(version, { replace: true });
  }, [contentID, versionCode, onVersionChange, item, version]);
  const languageVersion = useRef("");
  useEffect(() => {
    if (!version || languageVersion.current === version.id) return;
    languageVersion.current = version.id;
    const first = version.languages.find((l) => languages.some((option) => option.value === l));
    if (first) setLanguage(first);
  }, [version, languages]);
  const entityKinds = useMemo(() => spec.entities ?? [], [spec.entities]);
  const membership = useContentEntities(entityKinds.length ? item?.id : undefined, { language, client });
  const names = useMemo(() => new Map(membership.entities), [membership.entities]);
  const [picked, setPicked] = useState<ReadonlyMap<string, EntityCard>>(new Map());
  const cards = useMemo(() => new Map([...picked, ...names]), [names, picked]);
  const sharedKinds = useMemo(() => entityKinds.filter((kind) => allowsEntityScope(model.entity_kinds[kind], "content")), [entityKinds, model.entity_kinds]);
  const versionKinds = useMemo(() => entityKinds.filter((kind) => allowsEntityScope(model.entity_kinds[kind], "version")), [entityKinds, model.entity_kinds]);
  const texts = useDraft(useMemo(() => Object.fromEntries(languageKey.split("|").map((l) => [l, editableText(version, l)])), [version, languageKey]));
  // A text save sends the edition revision its edits were made against (409
  // once another editor changed it); a setting this page saves now moves it.
  const textBase = useRevisionBase(client, version ? { kind: "version", id: version.id } : undefined, version?.revision, texts.dirty.length > 0);
  const editionLanguage = stagedLanguage && stagedLanguage.version === version?.id ? stagedLanguage.language : version?.languages[0] ?? language;
  const versionID = version?.id;
  const onVersionLanguagesChange = useCallback((languages: readonly string[]) => {
    if (versionID) setStagedLanguage({ version: versionID, language: languages[0] ?? language });
  }, [versionID, language]);
  const displayTitle = texts.value[editionLanguage]?.title ?? "";
  const details = useDraft(
    useMemo(
      () => ({
        originalTitle: version?.original_title ?? "",
        comments: item?.comments ?? (!spec.comment_modes?.length || spec.comment_modes.includes("open") ? "open" : spec.comment_modes[0]!),
        attributes: formOf(spec.attributes ?? {}, item?.attributes ?? {}),
        access: item ? contentAccess(item, version?.id) ?? defaultAccessRule(model, p.kind) : defaultAccessRule(model, p.kind),
      }),
      [item, version, spec.attributes, spec.comment_modes, model, p.kind],
    ),
  );
  const associations = useDraft(
    useMemo(
      () => ({
        memberships: membership.memberships.filter((a) => !a.version_id && sharedKinds.includes(membership.entities.get(a.group_id ?? "")?.kind ?? "")),
        create: [] as NewEntity[],
      }),
      [membership.memberships, membership.entities, sharedKinds],
    ),
  );
  const versionAssociations = useDraft(
    useMemo(() => ({
      memberships: membership.memberships.filter((a) => a.version_id === version?.id && versionKinds.includes(membership.entities.get(a.group_id ?? "")?.kind ?? "")),
      create: [] as NewEntity[],
    }), [membership.memberships, membership.entities, version?.id, versionKinds]),
  );
  // A scoped kind's new names wait for exactly one linked or new scope entity.
  const scopeMissing = (kind: string, memberships: readonly Membership[], create: readonly NewEntity[]) => {
    const by = model.entity_kinds[kind]?.scoped_by;
    if (!by) return undefined;
    const linked = new Set(memberships.filter((a) => cards.get(a.group_id ?? "")?.kind === by).map((a) => a.group_id));
    return linked.size + create.filter((c) => c.kind === by).length === 1 ? undefined : labelOf(p.labels, by);
  };
  const coordinator = useEditorSaveCoordinator();
  const latest = useRef({ texts, details, associations, versionAssociations, language, editionLanguage });
  latest.current = { texts, details, associations, versionAssociations, language, editionLanguage };
  // Starting entities (e.g. a series' "new gallery") join a new item's draft once, when they resolve.
  const started = useRef(false);
  useEffect(() => {
    if (started.current || p.id || !p.entities?.length) return;
    started.current = true;
    const usable = p.entities.filter((g) => entityKinds.includes(g.kind));
    if (!usable.length) return;
    setPicked((all) => new Map([...all, ...usable.map((g) => [g.id, g] as const)]));
    const seed = (kinds: readonly string[], draft: typeof associations) => draft.edit((d) => ({
      ...d,
      memberships: [...d.memberships, ...usable.filter((g) => kinds.includes(g.kind) && !d.memberships.some((a) => a.group_id === g.id)).map((g) => ({ group_id: g.id }))],
    }));
    seed(sharedKinds, latest.current.associations);
    seed(versionKinds.filter((kind) => !sharedKinds.includes(kind)), latest.current.versionAssociations);
  }, [p.id, p.entities, entityKinds, sharedKinds, versionKinds]);
  const text = texts.value[language] ?? blank();
  const editText = (patch: Partial<VersionText>) => texts.edit((all) => ({ ...all, [language]: { ...(all[language] ?? blank()), ...patch } }));
  const fail = (e: unknown) => {
    if (!current()) return;
    setError(e instanceof ValidationError ? e.message : e);
    if (!(e instanceof ValidationError)) report(toContentKitError(e), "content.save");
  };
  const ensure = async (suggested?: string): Promise<Content> => {
    if (owned.current.item) return owned.current.item;
    if (creating.current) return creating.current;
    setAllocating(true);
    const l = originalAndVersion ? latest.current.editionLanguage : latest.current.language;
    const before = latest.current.texts.get()[l] ?? blank();
    const title = before.title?.trim() || (originalAndVersion && latest.current.details.get().originalTitle.trim()) || fileTitle(suggested ?? "") || t("readerEditor.untitled");
    if (!before.title.trim()) latest.current.texts.edit((all) => ({ ...all, [l]: { ...(all[l] ?? blank()), title } }));
    const input = {
      kind: p.kind,
      versions: [{ languages: [l], text: { [l]: { ...before, title } } }],
      channel_id: spec.channel?.fixed ? undefined : p.channelId,
      access: cleanRule(latest.current.details.get().access),
      ...(spec.comment_modes?.length ? { comments: latest.current.details.get().comments } : {}),
    };
    creating.current = ed
      .create(input)
      .then((content) => {
        owned.current.item = content;
        if (current()) {
          setCreated(content);
          p.onCreated?.(content);
        }
        return content;
      })
      .finally(() => {
        creating.current = null;
        if (current()) setAllocating(false);
      });
    return creating.current;
  };
  const ref = useMemo(() => (item && version ? { kind: p.kind, id: version.id } : null), [p.kind, item, version]);
  const cover = useAction("content.save", p.onError);
  const addVersion = useAction("content.save", p.onError);
  const actions = useAction("content.save", p.onError);
  const sourceFolder = useMediaFolder(ref, { commit: version?.live || editionDeleted ? "manual" : "auto", client, onError: p.onError });
  const sourceFolderRef = useRef(sourceFolder);
  sourceFolderRef.current = sourceFolder;
  const fileDraft = useReaderFileDraft(sourceFolder, client);
  const folder = fileDraft.folder;
  const folderRef = useRef(folder);
  folderRef.current = folder;
  const files = folder.read.read?.files ?? [];
  const showVersion = (v: Version) => {
    ed.reload();
    if (p.onVersionChange) p.onVersionChange(v);
    else setChosen(v.code);
  };
  const openVersion = (v: Version) => {
    setAddingVersion(false);
    showVersion(v);
  };
  const notices = usePageNotices(version?.id, { client });
  const reloadNotices = notices.reload;
  // A ZIP's pages appear after its commit. Media updates alone do not
  // refresh the notices when extraction changes the manifest.
  const mediaKey = ref && folder.read.read ? JSON.stringify([ref.id,
    files.filter((file) => file.upload).map((file) => [file.path, file.size, file.staged, file.pending, file.failed]),
  ]) : null;
  useEffect(() => {
    if (mediaKey) reloadNotices();
  }, [mediaKey, reloadNotices]);
  const pages = folder.groups.filter((g) => g.rule?.page).flatMap((g) => g.files.filter((f) => !pageRemoved(f)));
  useEffect(() => {
    if (page && !pages.some((f) => f.path === page.path)) setPage(null);
  }, [page, pages]);
  const rules = folder.groups.flatMap((g) => (g.rule ? [g.rule] : []));
  const coverFile = version?.cover?.image ? files.find((f) => f.upload && !ruleFor(rules, f.path)?.page && stem(f.path).split("/").at(-1) === version.cover?.image) : undefined;
  // Until it has a cover of its own, a version shows its first page's small rendition, as published versions do.
  const firstPage = pages[0] && thumbnailOf(folder.read.read, pages[0]);
  const coverSrc = version?.cover?.url || coverFile?.editor_url || coverFile?.url || firstPage?.url;
  const coverCrop = useEditorCrop(ref ?? NO_REF, thumb?.path, { client, onError: p.onError, onSaved: () => setThumb(null) });
  const editThumbnail = (path: string) => setThumb({ path, aspect: ruleFor(rules, path)?.aspect ?? "" });
  const mediaFailed = !!folder.error || folder.queue.items.some((q) => q.status === "failed") || files.some((f) => f.failed);
  const processing = files.some(isProcessing);
  const selectedPages = pages.length;
  const filesPending = folder.busy || allocating || processing || folder.read.loading || cover.pending;
  const publishingBlocked =
    folder.busy || allocating || folder.read.loading || cover.pending ||
    mediaFailed ||
    !!folder.read.error ||
    selectedPages === 0 && !files.some((file) => file.upload && !file.unattached && file.type === "application/zip") ||
    coordinator.pending;
  const add = (input: Iterable<File>) => {
    const added = [...input];
    if (!added.length) return;
    folder.add(added);
    // A ZIP carries the gallery's name; a loose page is just "01.png".
    void ensure(added.find((f) => /\.zip$/i.test(f.name))?.name).catch(fail);
  };
  const dirty =
    fileDraft.dirty ||
    texts.dirty.length > 0 ||
    details.dirty.length > 0 ||
    associations.dirty.length > 0 ||
    versionAssociations.dirty.length > 0 ||
    coordinator.dirty;
  // Queued files of a live edition count as edits until a save commits them.
  const unsaved = dirty || folder.pending.length > 0 || folder.queue.items.some((q) => q.status === "uploaded");
  useEffect(() => {
    if (!unsaved && !folder.busy) return;
    const ask = (event: BeforeUnloadEvent) => {
      event.preventDefault();
      event.returnValue = "";
    };
    addEventListener("beforeunload", ask);
    return () => removeEventListener("beforeunload", ask);
  }, [unsaved, folder.busy]);
  const save = async (publish: boolean) => {
    if (saving || editionDeleted) return;
    setError(undefined);
    setNotice(null);
    const publishAt = parseFuturePublishAt(versionSchedule);
    const redated = !!publishAt && released && !!item && !!version && versionSchedule !== futurePublishInput(new Date(opensAt(item, version)).toISOString(), version.live);
    const state = latest.current;
    const active = state.texts.get()[state.language];
    const activeDisplayTitle = state.texts.get()[state.editionLanguage]?.title ?? "";
    if (!(originalAndVersion ? activeDisplayTitle : active?.title)?.trim()) return setError(t(originalAndVersion ? "readerEditor.displayTitleRequired" : "contentManager.titleRequired"));
    const problem = coordinator.problem();
    if (problem) return setError(t("readerEditor.fixSection", { section: problem }));
    if (!complete(state.details.get().access) || (state.details.get().access.level === "tier" && !state.details.get().access.tiers?.length))
      return setError(t("readerEditor.accessRequired"));
    let attributes: Record<string, unknown>;
    try {
      attributes = parseAttributes(spec.attributes ?? {}, state.details.get().attributes);
    } catch (e) {
      return fail(e instanceof RangeError ? new ValidationError(e.message) : e);
    }
    if (publish && publishingBlocked) return setError(t("readerEditor.filesNotReady"));
    if (versionSchedule && !publishAt) return setError(t("contentManager.scheduleFutureRequired"));
    setSaving(true);
    const settleTexts = state.texts.checkpoint(),
      settleDetails = state.details.checkpoint(),
      settleAssociations = state.associations.checkpoint(),
      settleVersionAssociations = state.versionAssociations.checkpoint(),
      settleFiles = fileDraft.checkpoint();
    const changedText = state.texts.dirty.slice();
    const changedDetails = state.details.dirty.slice();
    const snapshotTexts = { ...state.texts.get() };
    if (originalAndVersion) for (const l of changedText) {
      if (snapshotTexts[l] && !snapshotTexts[l].title.trim()) snapshotTexts[l] = { ...snapshotTexts[l], title: activeDisplayTitle };
    }
    const snapshotDetails = state.details.get();
    const snapshotAssociations = state.associations.get().memberships.slice();
    const snapshotCreate = state.associations.get().create.slice();
    const snapshotVersionAssociations = state.versionAssociations.get().memberships.slice();
    const snapshotVersionCreate = state.versionAssociations.get().create.slice();
    const waiting = (c: NewEntity) => !!scopeMissing(c.kind, [...snapshotAssociations, ...snapshotVersionAssociations], [...snapshotCreate, ...snapshotVersionCreate]);
    let cleanAssociations = true;
    let draftSaved = false;
    try {
      let content = await ensure();
      if (!current()) return;
      if (membership.error && (state.associations.dirty.length || state.versionAssociations.dirty.length)) throw membership.error;
      await guarded(async () => {
        const targetVersion = version ? content.versions.find((v) => v.id === version.id) : content.versions[0];
        if (!targetVersion) throw new ValidationError(t("readerEditor.versionMissing"));
        if (changedText.length || changedDetails.includes("originalTitle")) {
          const fresh = await client.contents.version(targetVersion.id, state.editionLanguage);
          const merged = { ...fresh.text };
          for (const key of changedText) {
            const l = String(key), next = snapshotTexts[l];
            if (!next?.title.trim()) throw new ValidationError(t("contentManager.titleRequired"));
            merged[l] = textOf(next);
          }
          await client.contents.updateVersion(targetVersion.id, {
            ...(changedText.length ? { text: merged } : {}),
            ...(changedDetails.includes("originalTitle") ? { original_title: snapshotDetails.originalTitle } : {}),
            revision: version?.id === targetVersion.id ? textBase.current : targetVersion.revision,
          });
          if (!current()) return;
        }
        // Text writes advance the content revision. Fetch the current record
        // before the revision-checked details write, never reuse a stale one.
        content = await client.contents.get(content.id, { language });
        if (!current()) return;
        if (changedDetails.some((field) => field !== "access" && field !== "originalTitle")) {
          content = await client.contents.update(content.id, {
            ...(changedDetails.includes("comments") ? { comments: snapshotDetails.comments } : {}),
            ...(changedDetails.includes("attributes") ? { attributes } : {}),
            revision: content.revision,
          });
        }
        if (changedDetails.includes("access")) {
          const target = version ? selectedEdition(content, version.id) : !item ? selectedEdition(content) : undefined;
          if (!target) throw new ValidationError(t("readerEditor.versionMissing"));
          content = await saveContentAccess(client.contents, content, cleanRule(snapshotDetails.access), target.id);
        }
        if (!current()) return;
        const remember = (saved: { entities: EntityCard[] }) => setPicked((all) => new Map([...all, ...saved.entities.map((g) => [g.id, g] as const)]));
        if (state.associations.dirty.length) {
          const saved = await client.entities.setSharedOfContent(content.id, { kinds: [...sharedKinds], memberships: snapshotAssociations, create: snapshotCreate.filter((c) => !waiting(c)) }, language);
          remember(saved);
          cleanAssociations = settleAssociations({
            memberships: saved.memberships.filter((a) => !a.version_id && sharedKinds.includes(saved.entities.find((g) => g.id === a.group_id)?.kind ?? "")),
            create: snapshotCreate.filter(waiting),
          });
        }
        if (state.versionAssociations.dirty.length) {
          const targetVersion = version ? content.versions.find((v) => v.id === version.id) : content.versions[0];
          if (!targetVersion) throw new ValidationError(t("readerEditor.versionMissing"));
          const saved = await client.entities.setOfVersion(targetVersion.id, { kinds: [...versionKinds], memberships: snapshotVersionAssociations, create: snapshotVersionCreate.filter((c) => !waiting(c)) }, language);
          remember(saved);
          cleanAssociations = settleVersionAssociations({
            memberships: saved.memberships.filter((a) => a.version_id === targetVersion.id && versionKinds.includes(saved.entities.find((g) => g.id === a.group_id)?.kind ?? "")),
            create: snapshotVersionCreate.filter(waiting),
          }) && cleanAssociations;
        }
      });
      if (!current()) return;
      const blocked = await coordinator.save(current);
      if (blocked) throw new ValidationError(t("contentManager.sectionNotSaved", { section: blocked }));
      if (!current()) return;
      // Edition sections can save their own policy. Checkpoint the latest
      // edition rule instead of restoring the earlier details snapshot.
      content = await client.contents.get(content.id, { language });
      if (!current()) return;
      const savedEdition = selectedEdition(content, version?.id);
      const cleanTexts = settleTexts(Object.fromEntries(languages.map((l) => [l.value, savedEdition?.text?.[l.value] ?? snapshotTexts[l.value] ?? blank()])));
      const cleanDetails = settleDetails({
        originalTitle: savedEdition?.original_title ?? "",
        comments: content.comments,
        attributes: formOf(spec.attributes ?? {}, content.attributes),
        access: contentAccess(content, version?.id) ?? snapshotDetails.access,
      });
      if (!cleanTexts || !cleanDetails || !cleanAssociations) throw new ValidationError(t("readerEditor.changedDuringSave"));
      // Files are the last draft mutation: a failed metadata section cannot
      // leave a rename/removal committed behind a still-undoable local draft.
      const currentFolder = folderRef.current;
      if (!currentFolder.busy && (currentFolder.pending.length || currentFolder.queue.items.some((q) => q.status === "uploaded"))) await currentFolder.commit();
      await fileDraft.commit();
      if (!settleFiles()) throw new ValidationError(t("readerEditor.changedDuringSave"));
      draftSaved = true;
      history.clear();
      if (publish) {
        const fresh = sourceFolderRef.current;
        if (!ref || fresh.busy || fresh.error || fresh.queue.items.some((q) => q.status === "failed"))
          throw new ValidationError(t("readerEditor.filesNotReady"));
        const edition = version ? await client.contents.version(version.id, language) : null;
        if (!edition) throw new ValidationError(t("readerEditor.versionMissing"));
        // The same action also retries an unfinished publication of an
        // already-live edition; it never withdraws its active reader snapshot.
        const published = await client.contents.updateVersion(edition.id, { state: "published", publish_at: publishAt });
        if (!current()) return;
        await guarded(() => publishEarliest(client.contents, content.id, published));
        ed.reload();
        history.clear();
        setNotice({ at: publishAt ? Date.parse(publishAt) : 0 });
      } else if (redated && version) {
        await guarded(() => publishEarliest(client.contents, content.id, { id: version.id, publish_at: publishAt }));
        ed.reload();
        setNotice({ at: Date.parse(publishAt!) });
      } else setNotice(t("pollEditor.saved"));
    } catch (e) {
      if (draftSaved && publish) {
        report(toContentKitError(e), "content.save");
        fail(new ValidationError(t("readerEditor.savedPublishFailed", { reason: contentError(m, toContentKitError(e)) })));
      } else fail(e);
    } finally {
      if (current()) setSaving(false);
    }
  };

  const customCover = async (file: File) => {
    const content = await ensure();
    const v = version ? content.versions.find((v) => v.id === version.id) : content.versions[0];
    if (!v || !current()) return;
    const target = { kind: p.kind, id: v.id };
    const up = await client.media.uploadNamed(target, file, { path: await client.media.presetPath(p.kind, "cover", file) });
    if (current()) await client.contents.setCover(v.id, up.name);
  };
  // The thumbnail is the version's cover: a copy of the chosen page, then cropped.
  // Cover uploads are server-named, so the copy takes a fresh i-{uuid} name.
  const setThumbnail = async (file: FileInfo) => {
    if (!ref || !version) return;
    const ext = /\.[^./]+$/.exec(file.path)?.[0] ?? "";
    const path = await client.media.presetPath(p.kind, "cover", new File([], `i-${uuidv4()}${ext}`, { type: file.type }));
    await client.media.commit(ref, [{ op: "copy", from: { id: version.id, path: file.path }, to: path }]);
    if (!current()) return;
    await client.contents.setCover(version.id, stem(path).split("/").at(-1)!);
    if (current()) editThumbnail(path);
  };
  const { confirm, dialog } = useConfirm();
  useEffect(() => {
    onLeaveGuard?.(async () => !unsaved || await confirm({ title: t("readerEditor.leaveVersion"), description: t("readerEditor.discardVersionEdits"), confirm: t("readerEditor.discard") }));
    return () => onLeaveGuard?.(undefined);
  }, [onLeaveGuard, unsaved, confirm, t]);
  if (p.id && !item) return ed.error ? <LoadFailed error={ed.error} message={t("contentManager.loadFailed")} retry={ed.reload} /> : <Rows />;
  const status = item ? contentStatus(item) : "draft";
  const edition = item && version ? versionStatus(item, version) : "draft";
  const released = edition !== "draft", scheduled = edition === "scheduled";
  // A schedule whose date was emptied has one action: publish now.
  const opening = scheduled && unsaved && !versionSchedule;
  const heading = (originalAndVersion ? displayTitle : text.title) || versions.find((v) => v.title && v.state !== "deleted")?.title || t("readerEditor.new");
  const withdraw = t(scheduled ? "contentManager.cancelSchedule" : "contentManager.unpublish");
  const changeDetails = (patch: Partial<typeof details.value>) => details.edit((d) => ({ ...d, ...patch }));
  // The host's label for a language, unless it is only the code.
  const nameOf = (l: string) => { const label = languages.find((x) => x.value === l)?.label; return label && label !== l ? label : languageName(l); };
  const versionChoices = versions.map((v) => ({ id: v.id, label: versionLabel(v, nameOf, p.labels) + (v.state === "deleted" ? ` · ${t("contentManager.deleted")}` : "") }));
  const discardLocalEdits = () => {
    folder.discard();
    fileDraft.discard();
    setDraftGeneration((value) => value + 1);
    texts.checkpoint()(Object.fromEntries(languages.map((l) => [l.value, editableText(version, l.value)])));
    details.checkpoint()({ originalTitle: version?.original_title ?? "", comments: item!.comments, attributes: formOf(spec.attributes ?? {}, item!.attributes ?? {}), access: contentAccess(item!, version?.id) ?? defaultAccessRule(model, p.kind) });
    associations.checkpoint()({ memberships: membership.memberships.filter((a) => !a.version_id && sharedKinds.includes(membership.entities.get(a.group_id ?? "")?.kind ?? "")), create: [] });
    versionAssociations.checkpoint()({ memberships: [], create: [] });
    history.clear();
    setNotice(null);
  };
  const chooseVersion = async (code: string) => {
    const next = versions.find((v) => v.code === code);
    if (!next || next.id === version?.id || saving || filesPending) return;
    if (unsaved && !(await confirm({ title: t("readerEditor.leaveVersion"), description: t("readerEditor.discardVersionEdits"), confirm: t("readerEditor.discard") }))) return;
    if (!current()) return;
    discardLocalEdits();
    if (p.onVersionChange) p.onVersionChange(next);
    else setChosen(next.code);
  };
  const renderEntities = (kinds: readonly string[], draft: typeof associations, scopedVersion?: string) => kinds.map((kind) => {
    const rows = draft.value.memberships.map((a, index) => ({ a, index })).filter(({ a }) => cards.get(a.group_id ?? "")?.kind === kind);
    return <EntityChips key={`${kind}:${scopedVersion ?? "shared"}`} kind={kind} label={scopedVersion ? t("readerEditor.versionKind", { kind: labelOf(p.labels, kind, "other") }) : labelOf(p.labels, kind, "other")} memberships={rows.map(({ a }) => a)} cards={cards}
      spec={model.entity_kinds[kind] ?? {}} labels={p.labels} allowVersionChange={false}
      versionLabel={(id) => versionChoices.find((v) => v.id === id)?.label ?? id} language={language} management={p.management} client={client}
      disabled={!!item && membership.loading} created={draft.value.create.filter((c) => c.kind === kind).map((c) => c.name)}
      needsScope={scopeMissing(kind, [...associations.value.memberships, ...versionAssociations.value.memberships], [...associations.value.create, ...versionAssociations.value.create])}
      onCreatedChange={(names) => draft.edit((d) => ({ ...d, create: [...d.create.filter((c) => c.kind !== kind), ...names.map((name) => ({ kind, name, language }))] }))}
      onChange={(i, patch) => draft.edit((d) => ({ ...d, memberships: d.memberships.map((x, j) => j === rows[i]!.index ? { ...x, ...patch, version_id: scopedVersion } : x) }))}
      onRemove={(i) => draft.edit((d) => ({ ...d, memberships: d.memberships.filter((_, j) => j !== rows[i]!.index) }))}
      onAdd={(card) => {
        setPicked((all) => new Map(all).set(card.id, card));
        draft.edit((d) => ({ ...d, memberships: [...d.memberships, { group_id: card.id, ...(scopedVersion ? { version_id: scopedVersion } : {}) }] }));
      }} />;
  });
  if (item && p.versionCode && !version) return ed.loading ? <Rows /> : <NoAccess>{t("readerEditor.versionMissing")}</NoAccess>;

  return (
    <EditorSaveContext.Provider value={coordinator.context}>
      <div className="grid gap-5 text-base" data-ckui="reader-content-editor" onKeyDown={(event) => {
        if (event.defaultPrevented || saving || !(event.ctrlKey || event.metaKey) || event.altKey || event.key.toLowerCase() !== "z") return;
        if ((event.target as Element).closest("input, textarea, [contenteditable='true']")) return;
        event.preventDefault();
        if (event.shiftKey) history.redo(); else history.undo();
      }}>
        <div className="flex flex-wrap items-center gap-3 rounded-xl border border-border bg-background p-4" data-ckui="editor-header">
          <button
            type="button"
            className="h-36 shrink-0 overflow-hidden rounded-md border border-border bg-muted disabled:cursor-default sm:h-40"
            style={{ aspectRatio: 0.7071 }}
            disabled={saving || cover.pending || editionDeleted}
            title={t("readerEditor.thumbnail")}
            aria-label={t("readerEditor.thumbnail")}
            onClick={() => setCoverChoices(true)}
            data-ckui="editor-thumbnail"
          >
            {coverSrc ? <img src={coverSrc} alt="" className="size-full object-cover" /> : (
              <span className="grid size-full place-content-center justify-items-center gap-1.5 p-2 text-center text-xs text-muted-foreground">
                <HugeiconsIcon icon={ImageAdd01Icon} strokeWidth={2} className="size-6" />
                {t("readerEditor.thumbnail")}
              </span>
            )}
          </button>
          <div className="grid min-w-40 flex-1 gap-1.5">
            <PageHeading className="line-clamp-2 text-lg font-semibold tracking-tight break-words sm:text-xl">
              {heading}
            </PageHeading>
            <div className="flex flex-wrap items-center gap-2 text-sm text-muted-foreground">
              <Badge variant="outline" className="gap-1.5" data-status={status}>
                <span aria-hidden className={cn("size-2 shrink-0 rounded-full", statusDot[status])} />
                {t("readerEditor.galleryStatus", { status: t(`contentManager.${status}`) })}
              </Badge>
              {version && !editionDeleted && edition !== status && <Badge variant="outline">{t("readerEditor.versionStatus", { status: t(`contentManager.${edition}`) })}</Badge>}
              {version && <span>{m.plural("contentEditor.pageCount", folder.read.read ? selectedPages : version.pages ?? 0)}</span>}
              {allocating && <span role="status">{t("common.saving")}</span>}
            </div>
          </div>
          {item && (
            <div className="flex flex-wrap items-center gap-2" data-ckui="version-navigation">
              {version && <Select value={version.code} onValueChange={(code) => code && void chooseVersion(code)} disabled={saving || filesPending}>
                <SelectTrigger aria-label={t("contentEditor.versions")}><SelectValue>{versionChoices.find((v) => v.id === version.id)?.label}</SelectValue></SelectTrigger>
                <SelectContent>{versions.map((v) => <SelectItem key={v.id} value={v.code}>{versionChoices.find((c) => c.id === v.id)?.label}</SelectItem>)}</SelectContent>
              </Select>}
              <Button variant="outline" size="sm" disabled={saving || filesPending || unsaved || editionDeleted} onClick={() => setAddingVersion(true)}>{t("contentEditor.addVersion")}</Button>
            </div>
          )}
          {item && !editionDeleted && p.contentHref?.(item) && (
            <a href={p.contentHref(item)} className="text-sm underline" {...(item.live ? {} : { target: "_blank", rel: "noopener" })}>
              {t(item.live ? "contentManager.view" : "readerEditor.preview")}
            </a>
          )}
          <div ref={setVersionScheduleTarget} className="w-full max-w-full empty:hidden sm:w-auto sm:min-w-52" data-ckui="version-schedule-header" />
        </div>
        {/* Only the actions stay pinned while editing, below any host header that sets --ckui-sticky-top. */}
        <div className="sticky top-[var(--ckui-sticky-top,0px)] z-10 flex flex-wrap items-center justify-end gap-3 rounded-xl border border-border bg-background px-4 py-3 shadow-sm transition-[top] duration-300 motion-reduce:transition-none" data-ckui="editor-toolbar">
          <p className="me-auto min-w-0 truncate text-sm font-medium max-sm:hidden" aria-hidden>{heading}</p>
          <div ref={setVersionRestoreTarget} data-ckui="version-restore-header" />
          {!editionDeleted && (item && !unsaved && !saving ? (
            <span role="status" className="text-sm text-muted-foreground" data-ckui="editor-saved">
              {t("readerEditor.allSaved")}
            </span>
          ) : (!opening || saving) && (
            <Button disabled={saving || allocating || folder.updating || !unsaved} onClick={() => void save(false)}>
              {saving ? t("common.saving") : t(item?.live || released ? "readerEditor.saveChanges" : "readerEditor.saveDraft")}
            </Button>
          ))}
          <Button variant="outline" size="sm" disabled={saving || editionDeleted || !history.canUndo} onClick={history.undo}>{t("editor.undo")}</Button>
          <Button variant="outline" size="sm" disabled={saving || editionDeleted || !history.canRedo} onClick={history.redo}>{t("editor.redo")}</Button>
          {!editionDeleted && !version?.live && (!released || opening) && (
            <Button variant="outline" disabled={saving || publishingBlocked} onClick={() => void save(true)}>
              {t(parseFuturePublishAt(versionSchedule) ? "contentManager.schedule" : "contentManager.publish")}
            </Button>
          )}
          {item && item.state !== "deleted" && (
            <DropdownMenu>
              <DropdownMenuTrigger
                render={<Button size="icon-sm" variant="ghost" disabled={saving || actions.pending} aria-label={t("contentManager.moreActions", { title: (originalAndVersion ? displayTitle : text.title) || item.title || t("contentManager.itemTitle") })} />}
              >
                <HugeiconsIcon icon={MoreHorizontalIcon} strokeWidth={2} />
              </DropdownMenuTrigger>
              <DropdownMenuContent align="end" className="min-w-40">
                <DropdownMenuItem
                  className="text-destructive focus:text-destructive"
                  onClick={() => void actions.run(async () => {
                    if (!(await confirm({ title: t("contentManager.deleteTitle", { title: item.title }), description: t("contentManager.deleteBody"), confirm: t("contentManager.delete") }))) return false;
                    const active = versions.filter((v) => v.state !== "deleted");
                    for (const v of active) await client.contents.removeVersion(v.id);
                    if (current()) p.onDeleted?.(item);
                    return true;
                  })}
                >
                  <HugeiconsIcon icon={Delete02Icon} strokeWidth={2} data-icon="inline-start" />
                  {t("contentManager.delete")}
                </DropdownMenuItem>
              </DropdownMenuContent>
            </DropdownMenu>
          )}
          {error != null && <ErrorLine className="w-full">{typeof error === "string" ? error : contentError(m, toContentKitError(error))}</ErrorLine>}
          {noticeText && (
            <p role="status" className="w-full text-sm text-muted-foreground">
              {noticeText}
            </p>
          )}
        </div>
        <fieldset disabled={saving || actions.pending || editionDeleted} className="grid min-w-0 items-start gap-5 xl:grid-cols-[minmax(0,1fr)_minmax(18rem,24rem)]">
          <div className="grid min-w-0 gap-5">
            <Panel title={t("readerEditor.details")}>
              <p className="text-sm text-muted-foreground">{t(originalAndVersion ? "readerEditor.titlesHint" : "readerEditor.sharedHint")}</p>
              {originalAndVersion ? <div className="grid gap-4">
                <div className="grid gap-1.5">
                  <Label htmlFor={`${ids}-original-title`}>{t("readerEditor.originalTitle")}</Label>
                  <Input id={`${ids}-original-title`} maxLength={512} value={details.value.originalTitle} onChange={(e) => changeDetails({ originalTitle: e.target.value })} />
                </div>
                <div className="grid gap-1.5">
                  <Label htmlFor={`${ids}-title`}>{t("readerEditor.displayTitle", { language: languages.find((l) => l.value === editionLanguage)?.label ?? editionLanguage })}</Label>
                  <Input id={`${ids}-title`} required maxLength={512} value={displayTitle} onChange={(e) => texts.edit((all) => ({ ...all, [editionLanguage]: { ...(all[editionLanguage] ?? blank()), title: e.target.value } }))} />
                </div>
              </div> : <>
              <div className="grid gap-4 sm:grid-cols-[minmax(0,1fr)_10rem]">
                <div className="grid gap-1.5">
                  <Label htmlFor={`${ids}-title`}>{t("contentManager.itemTitle")}</Label>
                  <Input id={`${ids}-title`} required maxLength={300} value={text.title} onChange={(e) => editText({ title: e.target.value })} />
                </div>
                <div className="grid gap-1.5">
                  <Label htmlFor={`${ids}-language`}>{t("contentManager.language")}</Label>
                  <Select value={language} onValueChange={(l) => l && setLanguage(l)}>
                    <SelectTrigger id={`${ids}-language`}>
                      <SelectValue>{languages.find((l) => l.value === language)?.label ?? language}</SelectValue>
                    </SelectTrigger>
                    <SelectContent>
                      {languages.map((l) => (
                        <SelectItem key={l.value} value={l.value}>
                          {l.label}
                        </SelectItem>
                      ))}
                    </SelectContent>
                  </Select>
                </div>
              </div>
              </>}
              <div className="grid gap-1.5">
                <Label htmlFor={`${ids}-description`}>{t("readerEditor.headerText")}</Label>
                <Textarea id={`${ids}-description`} rows={3} value={text.description ?? ""} onChange={(e) => editText({ description: e.target.value })} />
              </div>
              <AttributeFields
                declared={spec.attributes ?? {}}
                form={details.value.attributes}
                onChange={(name, value) => changeDetails({ attributes: { ...details.value.attributes, [name]: value } })}
                labels={p.labels}
              />
            </Panel>
            <Panel title={t("readerEditor.files")}>
              <p className="text-sm text-muted-foreground">{t("readerEditor.fileHelp")}</p>
              {page && (
                <div className="flex flex-wrap items-center gap-2 text-sm" data-ckui="selected-page">
                  <span className="text-muted-foreground">
                    {t("readerEditor.pageSelected", { name: folder.displayNames?.[page.path] ?? page.path.split("/").at(-1)! })} ({pages.findIndex((f) => f.path === page.path) + 1}/{pages.length})
                  </span>
                  <Button size="sm" variant="outline" disabled={cover.pending || saving} onClick={() => void cover.run(() => setThumbnail(page))}>{t("readerEditor.setThumbnail")}</Button>
                  <ErrorLine error={cover.error} />
                </div>
              )}
              {ref && <MediaReadinessNotice item={ref} client={client} />}
              <MediaFolderEditor
                folder={{ ...folder, add }}
                confirmRemove={false}
                label={false}
                layout="grid"
                disabled={saving}
                inputLabel={t("readerEditor.files")}
                selectedPage={page?.path ?? null}
                onSelectPage={(next) => { cover.setError(null); setPage(next); }}
              />
              {folder.read.error && folder.read.read && <LoadFailed error={folder.read.error} message={t("contentManager.loadFailed")} retry={folder.read.reload} />}
              {(mediaFailed || filesPending || (!folder.read.error && selectedPages === 0)) && (
                <p role="status" className="text-sm text-muted-foreground">
                  {mediaFailed ? t("readerEditor.filesFailed") : filesPending ? t("readerEditor.processing") : t("readerEditor.addPages")}
                </p>
              )}
              {item && version && <PageNotices version={version.id} client={client} onError={p.onError} />}
            </Panel>
            {item && version && spec.segments && (
              <Panel title={t("contentEditor.segments")}>
                <SegmentsEditor key={version.id} content={item} version={version} client={client} onError={p.onError} heading={false} />
              </Panel>
            )}
            {item && version && uploadRules(folder.read.read).some(isAudioRule) && (() => {
              const hasAudioFiles = files.some((f) => {
                if (!f.upload || f.unattached) return false;
                const rule = ruleFor(rules, f.path);
                return !!rule && isAudioRule(rule);
              });
              return (
                <details open={!!version.has_audio || hasAudioFiles} className="rounded-xl border border-border bg-muted/30 p-4" data-ckui="reader-audio-panel">
                  <summary className="cursor-pointer font-medium">{t("readerManifest.title")}</summary>
                  <div className="mt-4">
                    <ReaderManifestEditor key={`${version.id}:${draftGeneration}`} kind={item.kind} version={version.id} client={client} onError={p.onError} heading={false} />
                  </div>
                </details>
              );
            })()}
            {item && version && !!p.layoutTrait && spec.versions.traits?.includes(p.layoutTrait) && (
              <details className="rounded-xl border border-border bg-muted/30 p-4" onToggle={(e) => setToolsExpanded(e.currentTarget.open)}>
                <summary className="cursor-pointer font-medium">{t("readerEditor.readerTools")}</summary>
                <div hidden={!toolsExpanded} className="mt-4 grid gap-4">
                  <div ref={setVersionReaderTarget} data-ckui="version-reader-settings" />
                </div>
              </details>
            )}
          </div>
          <aside className="grid min-w-0 gap-5">
            {sharedKinds.length > 0 && membership.error?.code !== "forbidden" && (
              <Panel title={t("readerEditor.sharedEntities")}>
                <p className="text-sm text-muted-foreground">{t("readerEditor.sharedHint")}</p>
                {membership.error && <ErrorLine error={membership.error} />}
                {renderEntities(sharedKinds, associations)}
              </Panel>
            )}
            {item && version && (
              <Panel title={t("readerEditor.versionDetails")}>
                <VersionEditor key={`${version.id}:${draftGeneration}`} content={item} version={version} client={client} labels={p.labels} onError={p.onError} media={false} chapters={false} showTraits={false} actionsTarget={versionActionsTarget} readerToolsTarget={versionReaderTarget} layoutTrait={p.layoutTrait} restoreTarget={versionRestoreTarget} onRestored={() => { history.clear(); ed.reload(); void sourceFolder.read.reload(); }}
                  scheduleTarget={versionScheduleTarget} onScheduleChange={setVersionSchedule} onLanguagesChange={onVersionLanguagesChange} scheduleDisabled={saving}
                  beforeDelete={async () => {
                    if (!current()) return false;
                    return await confirm({ title: t("contentEditor.deleteVersion"), description: t("readerEditor.deleteVersionHelp"), confirm: t("contentEditor.deleteVersion") }) && current();
                  }}
                  onDeleted={() => {
                    if (!current()) return;
                    discardLocalEdits();
                    const next = versions.find((v) => v.id !== version.id && v.state !== "deleted");
                    if (p.onVersionChange) p.onVersionChange(next ?? null, { replace: true });
                    else setChosen(next?.code ?? "");
                    ed.reload();
                  }} />
              </Panel>
            )}
            {versionKinds.length > 0 && membership.error?.code !== "forbidden" && (
              <Panel title={t("readerEditor.versionEntities")}>
                <p className="text-sm text-muted-foreground">{t("readerEditor.versionHint")}</p>
                {renderEntities(versionKinds, versionAssociations, version?.id)}
              </Panel>
            )}
            {!version && <Panel title={t("contentEditor.accessOnlyTitle")}>
              <RuleFields
                value={details.value.access}
                onChange={(access) => changeDetails({ access })}
                model={model}
                kind={p.kind}
                owner={item?.channel_id ?? p.channelId}
                labels={p.labels}
                client={client}
              />
            </Panel>}
            {/* A new gallery has nothing to publish yet, unless comments can be set. */}
            {(item || spec.comment_modes?.length !== 1) && <Panel title={t("readerEditor.publication")}>
              {item && version && (
                <div className="grid gap-1 text-sm">
                  <div className="flex flex-wrap items-center gap-2 font-medium">
                    <span>{version.languages.map(nameOf).join(", ")}</span>
                    <VersionStatus content={item} version={version} />
                  </div>
                  {publicationOf(version)?.error && <ErrorLine>{publicationOf(version)!.error}</ErrorLine>}
                  {version.state === "published" && !version.live && (status === "draft" || scheduled) && (
                    <p className="text-pretty text-muted-foreground">
                      {status === "draft" ? t("readerEditor.hidden_draft") : t("readerEditor.hiddenUntilDate", { date: formatDate(m, new Date(opensAt(item, version)).toISOString()) })}
                    </p>
                  )}
                </div>
              )}
              {spec.comment_modes?.length !== 1 && (
                <>
                  <Label htmlFor={`${ids}-comments`}>{t("contentEditor.comments")}</Label>
                  <Select value={details.value.comments} onValueChange={(comments) => comments && changeDetails({ comments })}>
                    <SelectTrigger id={`${ids}-comments`}>
                      <SelectValue>{t(`contentEditor.comments_${details.value.comments as "open" | "closed" | "hidden"}`)}</SelectValue>
                    </SelectTrigger>
                    <SelectContent>
                      {(["open", "closed", "hidden"] as const).filter((mode) => !spec.comment_modes?.length || spec.comment_modes.includes(mode)).map((value) => (
                        <SelectItem key={value} value={value}>
                          {t(`contentEditor.comments_${value}`)}
                        </SelectItem>
                      ))}
                    </SelectContent>
                  </Select>
                </>
              )}
              <div className="flex flex-wrap items-center justify-end gap-2">
                {/* A ready version of a never-published gallery is not live, so
                    there is nothing to unpublish yet. */}
                {version && released && (
                  <Button variant="outline" disabled={actions.pending} onClick={() => void actions.run(async () => {
                    if ((!scheduled || unsaved) && !(await confirm({ title: withdraw, description: t(scheduled ? "readerEditor.discardBeforeCancelSchedule" : versions.some((v) => v.id !== version.id && v.state === "published") ? (unsaved ? "readerEditor.discardBeforeUnpublish" : "readerEditor.confirmUnpublish") : (unsaved ? "readerEditor.discardBeforeUnpublishLast" : "readerEditor.confirmUnpublishLast")), confirm: scheduled ? t("readerEditor.discard") : withdraw }))) return false;
                    await client.contents.updateVersion(version.id, { state: "draft" });
                    if (current()) { discardLocalEdits(); ed.reload(); setError(undefined); setNotice(t("contentManager.unpublishedNotice")); }
                    return true;
                  })}>
                    {withdraw}
                  </Button>
                )}
                <div ref={setVersionActionsTarget} className="contents" data-ckui="version-destructive-actions" />
              </div>
              <ErrorLine error={actions.error} />
            </Panel>}
          </aside>
        </fieldset>
        <Dialog open={coverChoices} onOpenChange={(open) => !cover.pending && setCoverChoices(open)}>
          <DialogContent showCloseButton={!cover.pending}>
            <DialogHeader><DialogTitle>{t("readerEditor.thumbnail")}</DialogTitle></DialogHeader>
            <p className="text-sm text-muted-foreground">{t("readerEditor.thumbnailHelp")}</p>
            <label className="inline-flex cursor-pointer justify-center rounded-md border border-border px-3 py-2 text-sm font-medium hover:bg-muted">
              {t("contentManager.addCover")}
              <input type="file" accept="image/*" className="sr-only" aria-label={t("contentManager.cover")} disabled={cover.pending || saving} onChange={(e) => {
                const file = e.target.files?.[0]; e.target.value = "";
                if (file) void cover.run(async () => { await customCover(file); return true; }).then((ok) => ok && setCoverChoices(false));
              }} />
            </label>
            {page && <Button disabled={cover.pending || saving} onClick={() => void cover.run(async () => { await setThumbnail(page); return true; }).then((ok) => ok && setCoverChoices(false))}>{t("readerEditor.setThumbnail")}</Button>}
            {coverFile && <Button variant="outline" onClick={() => { setCoverChoices(false); editThumbnail(coverFile.path); }}>{t("folder.crop")}</Button>}
            <ErrorLine error={cover.error} />
          </DialogContent>
        </Dialog>
        <Dialog open={addingVersion} onOpenChange={setAddingVersion}>
          <DialogContent>
            <DialogHeader><DialogTitle>{t("contentEditor.addVersion")}</DialogTitle></DialogHeader>
            <AddVersion heading={false} languages={model.languages} many={spec.versions.languages === "many"} pending={addVersion.pending}
              onAdd={(input) => {
                if (!item) return;
                void addVersion.run(() => client.contents.addVersion(item.id, { ...input, original_title: version?.original_title, original_language: version?.original_language, ...(item.channel_id ? {} : { access: version?.access ?? item.access }) })).then((v) => {
                  if (v && current()) openVersion(v);
                });
              }} />
            <ErrorLine error={addVersion.error} />
          </DialogContent>
        </Dialog>
        {dialog}
        <ImageCropDialog
          open={!!thumb}
          onOpenChange={(open) => !open && coverCrop.status !== "saving" && setThumb(null)}
          source={"source" in coverCrop ? (coverCrop.source ?? null) : null}
          aspect={thumb?.aspect ?? ""}
          rotatable={false}
          initialEdit={"edit" in coverCrop ? coverCrop.edit : null}
          title={t("readerEditor.thumbnail")}
          confirmLabel={t("readerEditor.setThumbnail")}
          busy={coverCrop.status === "saving"}
          error={coverCrop.status === "error" ? contentError(m, coverCrop.error) : undefined}
          onConfirm={(edit) => void coverCrop.save(edit)}
        />
      </div>
    </EditorSaveContext.Provider>
  );
}
