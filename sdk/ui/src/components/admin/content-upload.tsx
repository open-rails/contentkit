import { useRef, useState } from "react";
import type { ContentKitClient } from "../../client/client.js";
import type { Content, ContentModel, EntityCard } from "../../client/generated/wire.js";
import { useLanguageName, useMessages } from "../../i18n/context.js";
import { useFlowClient } from "../../react/admin.js";
import { useErrorReporter, type ContentKitErrorHandler } from "../../react/context.js";
import { useKinds } from "../../react/entities.js";
import { Button } from "#ckui/ui/button";
import { Label } from "#ckui/ui/label";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "#ckui/ui/select";
import { Switch } from "#ckui/ui/switch";
import { RuleFields, cleanRule, defaultAccessRule } from "../content/editors.js";
import { AttributeFields } from "../entities/fields.js";
import { EntityPicker, labelOf, type Labels } from "../entities/parts.js";
import { applyDraftDefaults, defaultBulkEntityKinds, createDraft, uploadTarget, type BulkDraftDefaults } from "./bulk-drafts.js";
import { UploadQueueBody } from "./upload-queue.js";
import { AdminRoot, LoadFailed, Rows, type AdminFlowProps } from "./shell.js";
import { readerEditor, contentManager } from "../../locales/admin/en.js";

// The admin namespaces this module shows, as English defaults.
const WORDS = { ...readerEditor, ...contentManager };

type Choice = string | { value: string; label: string };
const choices = (list: readonly Choice[], name: (code: string) => string) => list.map((c) => typeof c === "string" ? { value: c, label: name(c) } : c);

export interface ContentUploadProps extends AdminFlowProps {
  /** Configured content kind. Its model defines formats, languages and upload paths. */
  kind: string;
  languages?: readonly Choice[];
  labels?: Labels;
  /** Initial host defaults, editable before dropping files. Nothing is published. */
  defaults?: Omit<BulkDraftDefaults, "artists" | "entities">;
  /** Entity kinds offered as default pickers; defaults to the kind's artist kind or primary model entity kinds. */
  entityKinds?: readonly string[];
  /** Open the created draft in the host's gallery/content editor. */
  onOpen?: (content: Content) => void;
}

/** Drop files into new drafts, with transfer bytes and durable processing progress. */
export function ContentUpload({ client: own, baseUrl, auth, guard, appearance, className, language, messages, onOpen, ...props }: ContentUploadProps) {
  const client = useFlowClient({ client: own, baseUrl, auth });
  return <AdminRoot flow="content-upload" appearance={appearance} className={className} language={language} messages={messages} guard={guard}>
    <ConfiguredUpload key={props.kind} {...props} client={client} open={onOpen} />
  </AdminRoot>;
}
function ConfiguredUpload(props: Omit<ContentUploadBodyProps, "model">) {
  const { kinds, error, reload } = useKinds({ client: props.client });
  const { t } = useMessages(WORDS);
  if (error) return <LoadFailed error={error} message={t("contentManager.loadFailed")} retry={reload} />;
  if (!kinds) return <Rows count={2} />;
  if (!kinds.kinds[props.kind]) return null;
  return <ContentUploadBody {...props} model={kinds} />;
}

interface ContentUploadBodyProps {
  client: ContentKitClient;
  kind: string;
  model: ContentModel;
  languages?: readonly Choice[];
  labels?: Labels;
  defaults?: Omit<BulkDraftDefaults, "artists" | "entities">;
  entityKinds?: readonly string[];
  open?: (content: Content) => void;
  onError?: ContentKitErrorHandler;
}

export function ContentUploadBody({ client, kind, model, languages: offered, labels, defaults: initialDefaults, entityKinds, open, onError }: ContentUploadBodyProps) {
  const { t } = useMessages(WORDS);
  const languageName = useLanguageName();
  const languages = choices(offered ?? model.languages, languageName);
  const spec = model.kinds[kind]!;
  const pickerKinds = (entityKinds ?? defaultBulkEntityKinds(model, kind)).filter((ek) => spec.entities?.includes(ek));
  const [defaults, setDefaults] = useState<BulkDraftDefaults>(initialDefaults ?? {});
  const [pickedEntities, setPickedEntities] = useState<Readonly<Record<string, readonly EntityCard[]>>>({});
  const drafts = useRef(new Map<string, Content>()).current;
  // Queued entries keep this callback and its drafts through retries.
  const created = new WeakMap<File, Awaited<ReturnType<typeof createDraft>>>();
  const report = useErrorReporter(onError);
  const createItem = async (file: File) => {
    const entities: Record<string, string[]> = {};
    for (const ek of pickerKinds) {
      const ids = (pickedEntities[ek] ?? []).map((g) => g.id);
      if (ids.length) entities[ek] = ids;
    }
    const snapshot = { ...defaults, access: defaults.access ? cleanRule(defaults.access) : undefined, entities };
    let draft = created.get(file);
    if (!draft) {
      draft = await createDraft(client, kind, snapshot.language ?? languages[0]?.value ?? model.languages[0] ?? "", file, t("readerEditor.untitled"));
      created.set(file, draft);
    }
    const content = await applyDraftDefaults(client, draft, model, snapshot);
    // An entry names its item, the draft's version.
    drafts.set(draft.ref.id, content);
    return draft.ref;
  };
  const openDraft = (ref: { id: string }) => {
    const known = drafts.get(ref.id);
    if (known) return open?.(known);
    // Resumed after a reload: the draft is no longer in memory.
    void client.contents.getByVersion(ref.id).then((c) => open?.(c), (e) => report(e, "upload"));
  };
  const none = "__none__";
  return <>
    <fieldset className="grid gap-3">
      <legend className="mb-2 text-sm font-medium">{t("contentManager.bulkDefaults")}</legend>
      <div className="grid gap-3 sm:grid-cols-2">
        {spec.attributes?.format && <AttributeFields declared={{ format: { ...spec.attributes.format, required: false } }} form={{ format: defaults.format ?? "" }} onChange={(_, value) => setDefaults((d) => ({ ...d, format: String(value) }))} labels={labels} />}
        <div className="grid gap-1.5">
          <Label>{t("contentManager.language")}</Label>
          <Select value={defaults.language ?? none} onValueChange={(v) => setDefaults((d) => ({ ...d, language: v === none ? undefined : String(v) }))}>
            <SelectTrigger size="sm" aria-label={t("contentManager.language")}>
              <SelectValue>{(v: string) => v === none ? t("contentManager.bulkUnchanged") : languages.find((l) => l.value === v)?.label}</SelectValue>
            </SelectTrigger>
            <SelectContent>
              <SelectItem value={none}>{t("contentManager.bulkUnchanged")}</SelectItem>
              {languages.map((l) => <SelectItem key={l.value} value={l.value}>{l.label}</SelectItem>)}
            </SelectContent>
          </Select>
        </div>
      </div>
      <label className="flex items-center gap-2 text-sm">
        <Switch checked={!!defaults.access} onCheckedChange={(on) => setDefaults((d) => ({ ...d, access: on ? defaultAccessRule(model, kind) : undefined }))} />
        {t("contentManager.bulkAccess")}
      </label>
      {defaults.access && <RuleFields value={defaults.access} onChange={(access) => setDefaults((d) => ({ ...d, access }))} model={model} kind={kind} labels={labels} client={client} />}
      {pickerKinds.map((ek) => {
        const picked = pickedEntities[ek] ?? [];
        const ekLabel = labelOf(labels, ek, "other");
        return (
          <div key={ek} className="grid gap-1.5" data-ckui="bulk-entity-picker" data-kind={ek}>
            <Label>{ekLabel}</Label>
            {picked.map((g) => (
              <div key={g.id} className="flex items-center gap-2 text-sm">
                <span>{g.name || g.slug}</span>
                <Button
                  size="xs"
                  variant="ghost"
                  aria-label={t("memberships.remove", { name: g.name || g.slug })}
                  onClick={() => setPickedEntities((all) => ({ ...all, [ek]: (all[ek] ?? []).filter((a) => a.id !== g.id) }))}
                >
                  {t("common.remove")}
                </Button>
              </div>
            ))}
            <EntityPicker
              management
              kind={ek}
              language={defaults.language}
              exclude={picked.map((g) => g.id)}
              label={ekLabel}
              onPick={(g) => setPickedEntities((all) => ({ ...all, [ek]: [...(all[ek] ?? []), g] }))}
              client={client}
            />
          </div>
        );
      })}
    </fieldset>
    <UploadQueueBody client={client} createItem={createItem}
      target={(ref, file, signal) => uploadTarget(client, ref, file, signal)} accept={spec.presentation === "reader" ? ".zip,application/zip" : "video/*"}
      concurrency={2} storageKey={`ckui.bulk.${kind}`} onOpen={open ? openDraft : undefined} onError={onError} />
  </>;
}

