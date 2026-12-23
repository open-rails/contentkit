import type { MediaProgress } from "./progress.js";
import { ContentKitError, aborted, failureError, throwIfAborted, toContentKitError } from "../errors.js";
import type { CommitBody, Edit, FileInfo, InlineImage, Op, PresetRule, PresignReply, ReadResult, RefBody, RequestReply } from "../generated/wire.js";
import type { HlsLoader, Http } from "../http.js";
import { call } from "../route.js";
import { MediaApi, type ReadOptions } from "./api.js";
import type { HashOptions } from "./hash.js";
import { Pacer } from "./pacer.js";
import { itemRef } from "./ref.js";
import { defaultTransport, type Transport } from "./transport.js";
import { uuidv4, uuidv7 } from "../uuid.js";

// Hashing (a worker and @noble/hashes) loads with the first upload, not with the client.
const sha256Hex = (blob: Blob, o?: HashOptions) => import("./hash.js").then((m) => m.sha256Hex(blob, o));

/** Upload tuning for the media module. */
export interface MediaOptions {
  /** Sends presigned PUTs. Default XMLHttpRequest (upload progress), else fetch. */
  transport?: Transport;
  /** Parallel parts per multipart upload (the pacer may run fewer). Default 4. */
  concurrency?: number;
  /** Retries per part and per idempotent API call. Default 5. */
  retries?: number;
  /** Delay before retry attempt (0-based); retryAfter is the server's hint in seconds. */
  retryDelay?: (attempt: number, retryAfter?: number) => number;
  /** Seconds one part should take. Default 30. */
  targetPartSeconds?: number;
}

export interface Progress {
  /** processing: committed, waiting for the worker (put). */
  phase: "hashing" | "uploading" | "completing" | "processing";
  loaded: number;
  total: number;
}

export interface UploadOptions {
  ref: RefBody;
  /** The upload path: a literal ("cover") or under a pattern ("originals/001.png"); the server cleans it and adds the extension. */
  path: string;
  /** Content type; default the file's. */
  type?: string;
  /** Aborting pauses: a multipart upload stays resumable from the last state. */
  signal?: AbortSignal;
  onProgress?: (p: Progress) => void;
  /** State saved from onState, to resume a multipart upload of the same file. */
  resume?: UploadState;
  /** Resumable state after every change; null once the upload completed. Persist it to survive a reload. */
  onState?: (s: UploadState | null) => void;
}

/** An upload, ready for a put op. */
export interface UploadedFile {
  /** The path to commit: cleaned, with an extension, named by the server for a Named upload. */
  path: string;
  /** Original file name (the requested name for an unnamed Blob), before canonicalization. */
  sourceName?: string;
  /**
   * The name to commit: the folder's identical blob ("sha256-{hex}-{uuid}") when
   * exists, else the staged upload ("u-{uuid}") the worker hashes and places
   * after the commit.
   */
  blob: string;
  type: string;
  size: number;
  /** The identical file was already in the item's folder; nothing was sent. */
  exists: boolean;
  /** The host processes files on upload: commit it unattached now (the queue does). */
  processOnUpload?: boolean;
}

/** The put op's fields besides path and blob. */
export interface PutOptions {
  /** Refuse to replace an existing upload. Default false. */
  createOnly?: boolean;
  edit?: Edit | null;
  meta?: Record<string, unknown>;
  index?: number;
  /** Wait until the worker processed the upload (waitFor). Default true. */
  wait?: boolean;
  /** How long to wait, ms. */
  timeout?: number;
  /** The upload, before the commit. */
  onUploaded?: (up: UploadedFile) => void;
}

export interface WaitOptions {
  signal?: AbortSignal;
  /** ms; then render_timeout. Default 120000. */
  timeout?: number;
}

export interface PlannedPart {
  number: number;
  offset: number;
  size: number;
  sha256?: string;
}

/** A multipart upload in flight; JSON-serializable. */
export interface UploadState {
  ticket: string;
  path: string;
  /** Retained across multipart pauses and resumes for the eventual put. */
  sourceName?: string;
  /** The staged upload ("u-{uuid}") the parts write. */
  blob: string;
  type: string;
  size: number;
  ref: RefBody;
  file: { name?: string; lastModified?: number; size: number };
  limits: { minPartSize: number; maxPartSize: number; maxParts: number };
  parts: PlannedPart[];
  processOnUpload?: boolean;
}

/** An upload to a server-named (Named) path: a post's or poll's image. */
export interface NamedOptions {
  /** The requested path; the server names the file. Default the file's name. */
  path?: string;
  signal?: AbortSignal;
  onProgress?: (p: Progress) => void;
  /** Wait until the worker processed it. Default true. */
  wait?: boolean;
  /** How long to wait, ms. */
  timeout?: number;
  /** A crop or rotation the file is committed with. */
  edit?: Edit;
}

/** An upload to a Named path, committed. */
export interface NamedUpload {
  /** The server's name for it ("i-{uuid}"), which content routes take. */
  name: string;
  path: string;
  file: FileInfo;
}

/** The media kind of poll folders (content.Media.PollKind). A content item's folder is its kind's. */
export interface ContentFolders {
  /** Default "poll". */
  poll?: string;
}

const named = /^i-[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/;

/** A file to upload again when its blob is gone at commit; type defaults to the file's. */
export type CommitSource = Blob | { file: Blob; type?: string };

export interface CommitOptions {
  signal?: AbortSignal;
  /** UUID for this complete batch. Keep it with unchanged ops for a later retry; default a new UUID. */
  operationID?: string;
  /** Persist the active batch before sending it, including any replacement after re-upload. Resume with its ops and operation_id. */
  onState?: (batch: CommitBody) => void;
  /** Blob ("sha256-…") → the file it was uploaded from. */
  sources?: Record<string, CommitSource>;
}

type Uploadable = Blob & { name?: string; lastModified?: number };

/** Canonical MIME types for extensions browsers commonly leave empty or nonstandard. */
export const MEDIA_TYPES_BY_EXTENSION: Readonly<Record<string, string>> = {
  jpg: "image/jpeg",
  jpeg: "image/jpeg",
  png: "image/png",
  webp: "image/webp",
  gif: "image/gif",
  avif: "image/avif",
  mp4: "video/mp4",
  m4v: "video/mp4",
  mov: "video/quicktime",
  mkv: "video/x-matroska",
  webm: "video/webm",
  m4a: "audio/mp4",
  mp3: "audio/mpeg",
  vtt: "text/vtt",
  srt: "application/x-subrip",
  ass: "text/x-ass",
  ssa: "text/x-ssa",
  zip: "application/zip",
};

/** Infers a canonical MIME type from a filename's extension, or undefined when unknown. */
export function mediaTypeForName(name: string | undefined): string | undefined {
  if (!name) return undefined;
  const dot = name.lastIndexOf(".");
  if (dot < 0 || dot === name.length - 1) return undefined;
  return MEDIA_TYPES_BY_EXTENSION[name.slice(dot + 1).toLowerCase()];
}

/** A path names a file by its full path or, for an upload, its stem ("cover" for "cover.png"). */
export const samePath = (file: string, path: string) => file === path || stem(file) === path;

/** The path without its extension. */
export const stem = (path: string) => {
  const i = path.lastIndexOf(".");
  return i > path.lastIndexOf("/") + 1 ? path.slice(0, i) : path;
};

/** The media module: uploads, commits, reads and HLS. */
export class MediaClient {
  readonly api: MediaApi;
  private readonly transport: Transport;
  private readonly concurrency: number;
  private readonly retries: number;
  private readonly delay: (attempt: number, retryAfter?: number) => number;
  private readonly targetSeconds: number;
  private presetList?: Promise<PresetRule[]>;
  private readonly bodyDirs = new Map<string, string>();

  private readonly folders: Required<ContentFolders>;

  constructor(
    private readonly http: Http,
    o: MediaOptions = {},
    folders: ContentFolders = {},
  ) {
    this.folders = { poll: folders.poll ?? "poll" };
    this.api = new MediaApi(http);
    this.transport = o.transport ?? defaultTransport;
    this.concurrency = o.concurrency ?? 4;
    this.retries = o.retries ?? 5;
    this.delay = o.retryDelay ?? backoff;
    this.targetSeconds = o.targetPartSeconds ?? 30;
  }

  /**
   * Uploads file to the item's folder: it hashes the whole file (off the
   * main thread) and presigns {path, type, size, sha256}, then sends nothing
   * (the folder holds the identical blob), or stages it: one checksum-bound
   * PUT up to 64 MiB, resumable multipart above. A refused presign throws
   * before any bytes move. Commit the result with a put op (or use put());
   * the worker then places a staged upload at the hash of its bytes.
   */
  async upload(file: Uploadable, o: UploadOptions): Promise<UploadedFile> {
    const type = o.type || file.type || mediaTypeForName(file.name);
    if (!type) throw new ContentKitError("invalid_request", "the file has no content type");
    throwIfAborted(o.signal);
    if (o.resume) return this.resumeMultipart(file, o.resume, o);
    const total = file.size;
    const sha256 = await sha256Hex(file, { signal: o.signal, onProgress: (loaded) => o.onProgress?.({ phase: "hashing", loaded, total }) });
    const presign = () => this.api.presign({ ref: o.ref, path: o.path, type, size: total, sha256 }, o.signal);
    let p = await presign();
    const out = (p: PresignReply): UploadedFile => ({ path: p.path, sourceName: file.name || p.source_name, blob: p.blob, type, size: total, exists: !!p.exists, processOnUpload: !!p.process_on_upload });
    if (p.exists) return out(p);
    if (p.multipart) {
      const m = p.multipart;
      const state: UploadState = {
        ticket: m.ticket,
        path: p.path,
        sourceName: file.name || p.source_name,
        blob: p.blob,
        type,
        size: total,
        ref: o.ref,
        file: fingerprint(file),
        limits: { minPartSize: m.min_part_size, maxPartSize: m.max_part_size, maxParts: m.max_parts },
        parts: [],
        processOnUpload: !!p.process_on_upload,
      };
      return this.multipart(file, state, new Set(), o);
    }
    await this.retry(
      async () => {
        if (p.exists) return;
        await this.transport(p.put!, file, { signal: o.signal, onProgress: (loaded) => o.onProgress?.({ phase: "uploading", loaded, total }) });
      },
      o.signal,
      async (err) => {
        // An expired URL: presign again (a Named upload gets a new name).
        if (err.code === "storage" && err.status === 403) p = await presign();
      },
    );
    return out(p);
  }

  /**
   * Uploads file and commits it as a put to its path (with edit, meta and
   * index), then by default waits until the worker processed it; resolves
   * with the upload as an editor reads it.
   */
  async put(file: Uploadable, o: UploadOptions & PutOptions): Promise<FileInfo> {
    const up = await this.upload(file, o);
    o.onUploaded?.(up);
    const op: Op = { op: "put", path: up.path, source_name: up.sourceName, blob: up.blob };
    if (o.createOnly) op.create_id = uuidv4();
    else op.replace = true;
    if (o.edit) op.edit = o.edit;
    if (o.meta) op.meta = o.meta;
    if (o.index !== undefined) op.index = o.index;
    const files = await this.commit(o.ref, [op], { signal: o.signal, sources: { [up.blob]: { file, type: up.type } } });
    const stored = (op.create_id ? files.find((f) => f.create_id === op.create_id) : undefined) ?? files.find((f) => f.path === up.path);
    if (o.wait === false) return stored ?? { path: up.path, type: up.type };
    o.onProgress?.({ phase: "processing", loaded: up.size, total: up.size });
    return this.waitFor(o.ref, stored?.path ?? up.path, { signal: o.signal, timeout: o.timeout });
  }

  /**
   * Applies ops to the item in one conditional write; returns its uploads as
   * an editor reads them. With sources (blob → the file uploaded as it), a
   * not_uploaded refusal (the blob expired or is due for cleanup) uploads
   * the affected files again and retries the commit once.
   */
  async commit(ref: RefBody, ops: Op[], o: CommitOptions = {}): Promise<FileInfo[]> {
    const emit = this.http.captureChanges();
    // Snapshot the batch once: retries must not pick up edits to the caller's
    // ops while the first request or its response is still in flight.
    const body: CommitBody = structuredClone({ ref, ops, operation_id: o.operationID ?? uuidv7() });
    o.onState?.(structuredClone(body));
    let files: FileInfo[];
    try {
      files = (await this.retry(() => this.api.commit(body, o.signal), o.signal)).files;
    } catch (e) {
      if (!(e instanceof ContentKitError) || e.code !== "not_uploaded") throw e;
      const sources = o.sources ?? {};
      const puts = body.ops.filter((op) => op.op === "put" && op.blob && op.blob in sources);
      const stale = [...new Set(puts.map((op) => op.blob!))].filter((b) => !e.blobs || e.blobs.includes(b));
      if (stale.length === 0) throw e;
      const renamed = new Map<string, string>();
      for (const blob of stale) {
        const src = sources[blob]!;
        const file = src instanceof Blob ? src : src.file;
        const type = src instanceof Blob ? undefined : src.type;
        const op = puts.find((p) => p.blob === blob)!;
        renamed.set(blob, (await this.upload(file, { ref: body.ref, path: op.path!, type, signal: o.signal })).blob);
      }
      const retried = body.ops.map((op) => (op.blob && renamed.has(op.blob) ? { ...op, blob: renamed.get(op.blob) } : op));
      // Re-uploading changes the inputs. This is a new batch, not a retry
      // under the old ID; transport retries retain its new identity.
      const replacement = { ref: body.ref, ops: retried, operation_id: uuidv7() };
      o.onState?.(structuredClone(replacement));
      files = (await this.retry(() => this.api.commit(replacement, o.signal), o.signal)).files;
    }
    emit({ type: "media.committed", ref: itemRef(ref), files });
    return files;
  }

  /** The read API: the item's files under prefix in manifest order, with signed URLs for what this viewer may have. */
  async read(ref: RefBody, o: ReadOptions & { signal?: AbortSignal } = {}): Promise<ReadResult> {
    return this.retry(() => this.api.read(ref, o, o.signal), o.signal);
  }

  /** One authenticated stream; callers own bounded reconnect and cancellation. */
  watch(ref: RefBody, receive: (update: MediaProgress) => void | Promise<void>, signal: AbortSignal, after = ""): Promise<void> {
    return this.api.watch(ref, receive, signal, after);
  }

  /** Wait for one upload using current reads and retained processing updates. */
  async waitFor(ref: RefBody, path: string, o: WaitOptions = {}): Promise<FileInfo> {
    const emit = this.http.captureChanges();
    const file = await this.untilReady(ref, path, o, (r, f) => {
      if (!f.pending?.length && !f.staged && (f.size ?? 0) > 0) return f;
    });
    emit({ type: "media.processed", ref: itemRef(ref), file });
    return file;
  }

  /** Wait for the editor rendition; reading it still requests its rendering. */
  editorView(ref: RefBody, path: string, o: WaitOptions = {}): Promise<{ url: string; width: number; height: number; edit?: Edit }> {
    return this.untilReady(ref, path, { timeout: 30_000, ...o }, (_r, f) => {
      if (f.editor_url && f.w && f.h) return { url: f.editor_url, width: f.w, height: f.h, ...(f.edit ? { edit: f.edit } : {}) };
    });
  }

  private async untilReady<T>(ref: RefBody, path: string, o: WaitOptions, inspect: (read: ReadResult, file: FileInfo) => T | undefined): Promise<T> {
    const controller = new AbortController();
    const abort = () => controller.abort(o.signal?.reason);
    if (o.signal?.aborted) abort();
    else o.signal?.addEventListener("abort", abort, { once: true });
    const timer = setTimeout(() => controller.abort(new ContentKitError("render_timeout", `${path} is still processing`)), o.timeout ?? 120_000);
    let result: T | undefined;
    let cursor = "";
    const check = async (snapshot?: ReadResult) => {
      const read = await this.read(ref, { editor: true, prefix: stem(path), signal: controller.signal });
      const file = read.files.find((f) => f.upload && samePath(f.path, path));
      if (!file) {
        // Accepted ingest may not have applied its manifest yet. The canonical
        // status includes that durable admission; an absent file is not final.
        const current = snapshot ?? await this.read(ref, { status: true, signal: controller.signal });
        if (current.status?.state === "processing") return;
        throw new ContentKitError("not_found", `no upload ${path}`, { status: 404 });
      }
      if (file.failed) throw failureError(file.failed);
      result = inspect(read, file);
    };
    try {
      await check();
      if (result !== undefined) return result;
      await this.retry(() => this.watch(ref, async (update) => {
        if (update.event !== "heartbeat") {
          await check(update.read);
          if (result !== undefined) controller.abort();
        }
        cursor = update.cursor;
      }, controller.signal, cursor), controller.signal);
      throw new ContentKitError("network", "Media progress disconnected.");
    } catch (error) {
      if (result !== undefined) return result;
      if (controller.signal.reason instanceof ContentKitError) throw controller.signal.reason;
      throw error;
    } finally {
      clearTimeout(timer);
      o.signal?.removeEventListener("abort", abort);
      controller.abort();
    }
  }

  /**
   * Every kind's public presets, fetched once per client: crop bounds,
   * widths and default images. An item's current image is in its read's
   * `public`, never built from a preset. Shared by every caller, so it takes
   * no signal; a failed fetch is retried on the next call.
   */
  presets(): Promise<PresetRule[]> {
    this.presetList ??= this.retry(() => this.api.presets()).catch((e: unknown) => {
      this.presetList = undefined;
      throw e;
    });
    return this.presetList;
  }

  /** The folder of an HLS ladder from a read's `hls`: `{media}/{kind}/{id}/hls/{dir}`; master.m3u8 and sprite.vtt resolve under it. */
  hlsBase(ref: RefBody, dir: string): string {
    return `${this.api.itemURL(ref)}/hls/${dir}`;
  }

  /** How players load HLS from this API (playlists through the client's fetch); pass it to players as is. */
  get hls(): HlsLoader {
    return this.http.hls;
  }

  /**
   * Uploads an image to the item's server-named upload path and commits it
   * (by default waiting until it is processed); resolves with the name content
   * routes take: a poll or option image, a post cover.
   */
  async uploadNamed(ref: RefBody, file: Uploadable, o: NamedOptions = {}): Promise<NamedUpload> {
    const f = await this.put(file, { ref, path: o.path ?? (file.name || "image"), signal: o.signal, onProgress: o.onProgress, wait: o.wait, timeout: o.timeout, edit: o.edit });
    const name = stem(f.path.slice(f.path.lastIndexOf("/") + 1));
    if (!named.test(name)) throw new ContentKitError("invalid_request", `${f.path} is not a server-named upload path of ${ref.kind}`);
    return { name, path: f.path, file: f };
  }

  /**
   * An image for a version's rich-text body (item: the version's media item,
   * named by the version's id), uploaded to its body upload (the kind's `body`
   * upload rule), a private file only viewers who open the version read;
   * resolves with its reference to store in the body (`ref`) and a URL that
   * shows it to the editor now (`url`, null while none exists).
   */
  async uploadInline(item: RefBody, file: Uploadable, o: NamedOptions = {}): Promise<NamedUpload & InlineImage> {
    const up = await this.uploadNamed(item, file, { ...o, path: o.path ?? (await this.bodyPath(item, file)) });
    const r: InlineImage = await call(this.http, "POST", "/versions/{id}/images", { params: { id: item.id }, body: { image: up.name }, signal: o.signal });
    return { ...up, ...r };
  }

  /** The upload path of file as a body image of item's kind, from its editor read's body rule. */
  private async bodyPath(item: RefBody, file: Uploadable): Promise<string> {
    let dir = this.bodyDirs.get(item.kind);
    if (dir === undefined) {
      const { uploads } = await this.read(item, { editor: true, limit: 1 });
      // Non-editors get the reader view, which carries no upload rules.
      if (!uploads) throw new ContentKitError("forbidden", `only editors of ${item.kind} ${item.id} upload to it`);
      const rule = uploads.find((r) => r.body);
      if (!rule) throw new ContentKitError("invalid_request", `kind ${item.kind} takes no body images`);
      dir = rule.path.endsWith("{name}") ? rule.path.slice(0, -"{name}".length) : rule.path;
      this.bodyDirs.set(item.kind, dir);
    }
    return dir + (file.name || "image");
  }

  /** The upload path of file for kind's public preset (its first without one): the preset's source, its {name} the file's. */
  async presetPath(kind: string, preset: string | undefined, file: Uploadable): Promise<string> {
    const name = file.name || "image";
    const rule = (await this.presets()).find((p) => p.kind === kind && (!preset || p.name === preset));
    if (!rule) return name;
    return rule.from.endsWith("{name}") ? rule.from.slice(0, -"{name}".length) + name : rule.from;
  }

  /** The media folder of a poll. */
  pollRef(id: string): RefBody {
    return { kind: this.folders.poll, id };
  }

  /** Discards a paused multipart upload. */
  async discard(state: UploadState): Promise<void> {
    await this.api.abort(state.ref, { ticket: state.ticket });
  }

  private async resumeMultipart(file: Uploadable, state: UploadState, o: UploadOptions): Promise<UploadedFile> {
    const fp = fingerprint(file);
    if (fp.size !== state.size || fp.name !== state.file.name || fp.lastModified !== state.file.lastModified) {
      throw new ContentKitError("resume_mismatch", "the saved upload is for a different file");
    }
    let listed;
    try {
      listed = await this.retry(() => this.api.listParts(state.ref, { ticket: state.ticket }, o.signal), o.signal);
    } catch (err) {
      // Gone: already completed (Complete is idempotent) or expired.
      if (err instanceof ContentKitError && err.code === "not_found") return this.complete(state, o);
      throw err;
    }
    const landed = new Set<number>();
    for (const l of listed.parts) {
      const plan = state.parts.find((p) => p.number === l.number);
      if (!plan || plan.size !== l.size || (l.sha256 && plan.sha256 !== l.sha256)) {
        // Parts this state does not describe: the upload cannot be finished consistently.
        await this.discard(state).catch(() => {});
        o.onState?.(null);
        return this.upload(file, { ...o, resume: undefined });
      }
      landed.add(l.number);
    }
    return this.multipart(file, structuredClone(state), landed, o);
  }

  private async multipart(file: Uploadable, state: UploadState, landed: Set<number>, o: UploadOptions): Promise<UploadedFile> {
    const pacer = new Pacer({ ...state.limits, maxConcurrency: this.concurrency, targetSeconds: this.targetSeconds });
    const emitState = () => o.onState?.(structuredClone(state));
    const sending = new Map<number, number>();
    let sent = state.parts.filter((p) => landed.has(p.number)).reduce((n, p) => n + p.size, 0);
    const emitProgress = () => {
      let loaded = sent;
      for (const n of sending.values()) loaded += n;
      o.onProgress?.({ phase: "uploading", loaded, total: state.size });
    };
    const pending = state.parts.filter((p) => !landed.has(p.number));
    let offset = state.parts.reduce((end, p) => Math.max(end, p.offset + p.size), 0);
    const next = (): PlannedPart | undefined => {
      const p = pending.shift();
      if (p || offset >= state.size) return p;
      const part: PlannedPart = {
        number: state.parts.length + 1,
        offset,
        size: Math.min(pacer.partSize(), state.size - offset),
      };
      offset += part.size;
      state.parts.push(part);
      return part;
    };

    const stop = new AbortController();
    const signal = o.signal ? AbortSignal.any([o.signal, stop.signal]) : stop.signal;
    // Parts hash and presign ahead of the PUT slots, so a freed slot starts
    // its next PUT at once; pacer.concurrency bounds only the PUTs.
    let putting = 0;
    const waiting: (() => void)[] = [];
    const acquire = () =>
      new Promise<void>((resolve, reject) => {
        const take = () => {
          signal.removeEventListener("abort", drop);
          putting++;
          resolve();
        };
        const drop = () => {
          waiting.splice(waiting.indexOf(take) >>> 0, 1);
          reject(aborted(signal));
        };
        if (putting < pacer.concurrency) return take();
        if (signal.aborted) return reject(aborted(signal));
        signal.addEventListener("abort", drop, { once: true });
        waiting.push(take);
      });
    const release = () => {
      putting--;
      while (putting < pacer.concurrency && waiting.length) waiting.shift()!();
    };
    const run = async (part: PlannedPart) => {
      const body = file.slice(part.offset, part.offset + part.size);
      await this.retry(async () => {
        if (!part.sha256) {
          part.sha256 = await sha256Hex(body, { signal });
          emitState();
        }
        const { parts } = await this.api.parts(
          state.ref,
          { ticket: state.ticket, parts: [{ number: part.number, size: part.size, sha256: part.sha256 }] },
          signal,
        );
        const req = parts[0]?.request as RequestReply;
        await acquire();
        const began = performance.now();
        const alongside = putting;
        try {
          await this.transport(req, body, {
            signal,
            onProgress: (n) => {
              sending.set(part.number, n);
              emitProgress();
            },
          });
        } finally {
          sending.delete(part.number);
          release();
        }
        pacer.record(part.size, performance.now() - began, alongside);
        sent += part.size;
        emitProgress();
      }, signal);
    };

    emitState();
    emitProgress();
    const inFlight = new Set<Promise<void>>();
    let failure: unknown;
    for (;;) {
      let part: PlannedPart | undefined;
      while (failure === undefined && inFlight.size < pacer.concurrency + 2 && (part = next())) {
        emitState();
        const job: Promise<void> = run(part).then(
          () => void inFlight.delete(job),
          (err) => {
            inFlight.delete(job);
            if (failure === undefined) {
              failure = err;
              stop.abort();
            }
          },
        );
        inFlight.add(job);
      }
      if (inFlight.size === 0) break;
      await Promise.race(inFlight);
    }
    if (failure !== undefined) {
      throw o.signal?.aborted ? aborted(o.signal) : failure;
    }
    return this.complete(state, o);
  }

  private async complete(state: UploadState, o: UploadOptions): Promise<UploadedFile> {
    o.onProgress?.({ phase: "completing", loaded: state.size, total: state.size });
    const c = await this.retry(() => this.api.complete(state.ref, { ticket: state.ticket }, o.signal), o.signal);
    o.onState?.(null);
    return { path: state.path, sourceName: state.sourceName || state.file.name, blob: c.blob, type: c.type, size: c.size, exists: false, processOnUpload: state.processOnUpload };
  }

  private async retry<T>(fn: () => Promise<T>, signal?: AbortSignal, before?: (err: ContentKitError) => Promise<void>): Promise<T> {
    for (let attempt = 0; ; attempt++) {
      try {
        return await fn();
      } catch (e) {
        const err = toContentKitError(e);
        if (signal?.aborted) throw aborted(signal);
        if (!err.transient || attempt >= this.retries) throw err;
        await sleep(this.delay(attempt, err.retryAfter), signal);
        await before?.(err);
      }
    }
  }
}

function fingerprint(f: Uploadable): UploadState["file"] {
  return { name: f.name, lastModified: f.lastModified, size: f.size };
}

/** Exponential backoff from 1 s to 30 s with jitter, or the server's Retry-After. */
export function backoff(attempt: number, retryAfter?: number): number {
  if (retryAfter) return retryAfter * 1000;
  const base = Math.min(30_000, 1000 * 2 ** attempt);
  return base * (0.75 + Math.random() * 0.5);
}

export function sleep(ms: number, signal?: AbortSignal): Promise<void> {
  return new Promise((resolve, reject) => {
    if (signal?.aborted) return reject(aborted(signal));
    const t = setTimeout(() => {
      signal?.removeEventListener("abort", onAbort);
      resolve();
    }, ms);
    const onAbort = () => {
      clearTimeout(t);
      reject(aborted(signal));
    };
    signal?.addEventListener("abort", onAbort, { once: true });
  });
}
