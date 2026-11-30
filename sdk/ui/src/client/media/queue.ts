import { ContentKitError, aborted, throwIfAborted, toContentKitError } from "../errors.js";
import type { FileInfo, Op, RefBody } from "../generated/wire.js";
import { fill } from "../public.js";
import { uuidv4, uuidv7 } from "../uuid.js";
import { samePath, stem, type MediaClient, type Progress, type UploadedFile, type UploadState } from "./client.js";

export type ItemStatus = "queued" | "uploading" | "uploaded" | "failed" | "committed";

export interface QueueItem {
  readonly id: string;
  readonly file: File;
  /** The upload path the commit puts; the server's canonical one once uploaded. */
  path: string;
  meta?: Record<string, unknown>;
  /** A page the commit places among the item's pages by file name instead of appending, until the queue is rearranged. */
  byName?: boolean;
  status: ItemStatus;
  progress?: Progress;
  error?: ContentKitError;
  result?: UploadedFile;
  /** Resumable multipart state while uploading or after a failure. */
  state?: UploadState;
  /**
   * Committed unattached for processing on upload (the host's
   * ProcessOnUpload): commit() attaches it, remove() discards it.
   */
  unattached?: boolean;
  /** The server's view of an unattached upload while it processes (editor read): dims, pending, failed, progress. */
  processing?: FileInfo;
  /** Processing finished (placed and outputs written, or failed). */
  processed?: boolean;
}

export interface QueueSnapshot {
  readonly items: readonly QueueItem[];
  /** A rate or permission refusal: no new uploads start until start(). */
  readonly blocked?: ContentKitError;
  /** Every item is uploaded (or committed) and none is in flight. */
  readonly ready: boolean;
}

export interface QueueOptions {
  ref: RefBody;
  /** Each file's upload path: a template whose {name} is the file's name, e.g. "originals/{name}". */
  path: string;
  /** Files uploading at once. Default 2. */
  concurrency?: number;
  /** Start uploads as files are added. Default true. */
  autoStart?: boolean;
  /** Called with every item state change, to persist resumable state. */
  onState?: (item: QueueItem, state: UploadState | null) => void;
  /** Milliseconds before the first processing poll of unattached uploads, and between polls while they change; polls that find no change back off to 15 s. Default 2000. */
  pollInterval?: number;
}

/** An op index past the end of the list: the upload is appended. */
const END = 2 ** 31 - 1;
/** Longest wait between processing polls that find nothing new. */
const IDLE_POLL = 15_000;
/** Longest wait after failed polls. */
const FAILED_POLL = 60_000;

/**
 * An ordered file queue for one item: uploads in the background, keeps the
 * order the user arranges, and commits the uploads as puts appended in that
 * order; pages added byName go where their file names sort. Framework-free;
 * the React hooks wrap it.
 */
export class ItemUploadQueue {
  private items: QueueItem[] = [];
  private blocked?: ContentKitError;
  private running = new Map<string, AbortController>();
  private listeners = new Set<() => void>();
  private snap!: QueueSnapshot;
  private started: boolean;
  /** In-flight unattached commits, by item id. */
  private staging = new Map<string, Promise<FileInfo | undefined>>();
  private poll?: ReturnType<typeof setTimeout>;
  private pollDelay?: number;
  private pollFailures = 0;
  private disposed = false;
  private batch?: { input: string; operationID: string };

  constructor(
    private readonly client: MediaClient,
    private readonly o: QueueOptions,
  ) {
    this.started = o.autoStart ?? true;
    this.publish();
  }

  subscribe = (fn: () => void): (() => void) => {
    this.listeners.add(fn);
    return () => this.listeners.delete(fn);
  };

  getSnapshot = (): QueueSnapshot => this.snap;

  /** Queues files; state restores a multipart upload saved through onState before a reload. */
  add(
    files: Iterable<File>,
    opts: { path?: (f: File) => string; state?: (f: File) => UploadState | undefined; byName?: (f: File) => boolean } = {},
  ): QueueItem[] {
    const added = [...files].map(
      (file): QueueItem => ({
        id: uuidv4(),
        file,
        path: opts.path?.(file) ?? fill(this.o.path, { name: file.name }),
        ...(opts.byName?.(file) ? { byName: true } : {}),
        status: "queued",
        state: opts.state?.(file),
      }),
    );
    this.items.push(...added);
    this.changed();
    return added;
  }

  /** Moves an item to index (before commit). */
  move(id: string, index: number): void {
    const from = this.items.findIndex((i) => i.id === id);
    if (from < 0) return;
    const [item] = this.items.splice(from, 1);
    this.items.splice(Math.max(0, Math.min(index, this.items.length)), 0, item!);
    // An arranged queue commits in its own order, not by name.
    this.items = this.items.map((i) => (i.byName ? { ...i, byName: false } : i));
    this.changed();
  }

  update(id: string, patch: Pick<Partial<QueueItem>, "path" | "meta">): void {
    const item = this.find(id);
    if (item?.unattached && patch.path && patch.path !== item.path) {
      void this.client.commit(this.o.ref, [{ op: "rename", path: item.path, to: patch.path }]).then(
        (files) => {
          const f = files.find((x) => samePath(x.path, stem(patch.path!)));
          if (f) this.patch(id, { path: f.path });
        },
        () => {},
      );
    }
    this.patch(id, patch);
  }

  /**
   * Removes an item, discarding its multipart upload if one is open, or its
   * unattached upload (the commit removes it and its outputs).
   */
  remove(id: string): void {
    const item = this.find(id);
    if (!item) return;
    this.running.get(id)?.abort();
    if (item.state) void this.client.discard(item.state).catch(() => {});
    const staged = this.staging.get(id);
    if (item.unattached || staged) {
      void (staged ?? Promise.resolve())
        .then((file) => {
          if (file || item.unattached) {
            return this.client.commit(this.o.ref, [{ op: "remove", path: file?.path ?? item.path }]);
          }
        })
        .catch(() => {});
    }
    this.o.onState?.(item, null);
    this.items = this.items.filter((i) => i.id !== id);
    this.changed();
  }

  /** Re-queues a failed item; a multipart upload resumes from its state. */
  retry(id: string): void {
    this.patch(id, { status: "queued", error: undefined });
  }

  /** Starts uploading (autoStart false) or lifts a block after a refusal. */
  start(): void {
    this.started = true;
    this.blocked = undefined;
    this.changed();
  }

  /** Stops starting uploads and pauses running ones (they stay resumable). */
  pause(): void {
    this.started = false;
    for (const c of this.running.values()) c.abort();
    this.changed();
  }

  /**
   * Commits every uploaded item, in queue order, after the item's uploads:
   * unattached ones are attached (no reprocessing), the rest put. With head,
   * only the uploaded items before the first one still uploading or failed
   * (a draft committing files as they finish). attach adds unattached
   * uploads the queue does not hold (an earlier visit's) after them. Returns
   * the item's attached uploads in order.
   */
  async commit(signal?: AbortSignal, o: { head?: boolean; attach?: readonly string[] } = {}): Promise<FileInfo[]> {
    // Only the uploaded head of the queue, so files land in the order added.
    const uploadedHead = (items: QueueItem[]) => {
      const end = items.findIndex((i) => i.status !== "uploaded" && i.status !== "committed");
      return end >= 0 ? items.slice(0, end) : items;
    };
    // An upload still staging has no server path yet, and a put by its
    // requested path would be a no-op beside the staged copy. Fix the batch
    // now and wait for its stagings only, so neither later uploads nor a
    // stalled staging further back hold it.
    const batchIDs = new Set((o.head ? uploadedHead(this.items) : this.items).filter((i) => i.status === "uploaded").map((i) => i.id));
    const staging = [...batchIDs].flatMap((id) => this.staging.get(id) ?? []);
    if (staging.length) {
      await untilAborted(Promise.all(staging), signal);
      throwIfAborted(signal);
    }
    // Re-read the order: a failed staging or an upload moved in front ends a head batch.
    const current = () => (o.head ? uploadedHead(this.items) : this.items).filter((i) => batchIDs.has(i.id) && i.status === "uploaded");
    // A staging whose reply was lost may still have landed under a path the
    // queue never learned; find it by its create ID. Without a read, it waits
    // for the next commit rather than guess a path.
    const unknown = current().filter((i) => i.result?.processOnUpload && !i.unattached);
    if (unknown.length) {
      const listed = await this.client.read(this.o.ref, { editor: true, signal }).then(
        (r) => r.files,
        (e: unknown) => {
          if (toContentKitError(e).code === "aborted") throw e;
          return undefined;
        },
      );
      for (const i of unknown) {
        const f = listed?.find((x) => x.create_id === i.id);
        if (!listed) batchIDs.delete(i.id);
        else if (f?.unattached) this.set(i.id, { unattached: true, path: f.path, result: { ...i.result!, path: f.path } });
        else if (f) this.set(i.id, { status: "committed", unattached: false, path: f.path, result: { ...i.result!, path: f.path } });
      }
      if (!listed && o.head) {
        // Stop the head batch before the first page it could not place.
        const order = this.items.filter((i) => i.status === "uploaded");
        const first = order.findIndex((i) => unknown.some((u) => u.id === i.id));
        for (const i of order.slice(first)) batchIDs.delete(i.id);
      }
      this.changed();
    }
    const ready = current();
    // A stray read before its staging reply arrived is a queued upload: it
    // attaches in queue order, not here.
    const strays = (o.attach ?? []).filter((path) => !this.items.some((i) => stem(i.path) === stem(path)));
    if (ready.length === 0 && strays.length === 0) return [];
    const ops = ready.flatMap((i): Op[] => {
      // Without an index the server places the page by file name.
      const at = i.byName ? {} : { index: END };
      const attach: Op = { op: "attach", path: i.path, ...at, ...(i.meta ? { meta: i.meta } : {}) };
      if (i.unattached) return [attach];
      return [{ op: "put", path: i.path, source_name: i.result!.sourceName, blob: i.result!.blob, create_id: i.id, ...at, ...(i.meta ? { meta: i.meta } : {}) }];
    });
    for (const path of strays) ops.push({ op: "attach", path, index: END });
    const sources = Object.fromEntries(ready.map((i) => [i.result!.blob, { file: i.file, type: i.result!.type }]));
    const input = JSON.stringify(ops);
    if (this.batch?.input !== input) this.batch = { input, operationID: uuidv7() };
    const batch = this.batch;
    const files = await this.client.commit(this.o.ref, ops, {
      signal,
      sources,
      operationID: batch.operationID,
      onState: (body) => {
        batch.input = JSON.stringify(body.ops);
        batch.operationID = body.operation_id;
        let changed = false;
        for (const op of body.ops) {
          if (op.op !== "put" || !op.blob) continue;
          const original = ready.find((i) => i.id === op.create_id);
          if (!original?.result) continue;
          const current = this.find(original.id);
          if (current?.result && current.result.blob === original.result.blob && current.result.blob !== op.blob) {
            changed = this.set(current.id, { result: { ...current.result, blob: op.blob } }) || changed;
          }
        }
        if (changed) this.changed();
      },
    });
    for (const i of ready) {
      const file = files.find((f) => f.create_id === i.id) ?? files.find((f) => samePath(f.path, i.path));
      this.set(i.id, { status: "committed", unattached: false, ...(file ? { path: file.path, result: { ...i.result!, path: file.path } } : {}) });
    }
    this.changed();
    return files.filter((f) => !f.unattached);
  }

  /** Aborts running uploads and stops polling for good, so nothing holds the files; call on unmount. */
  dispose(): void {
    this.started = false;
    this.disposed = true;
    for (const c of this.running.values()) c.abort();
    clearTimeout(this.poll);
    this.poll = undefined;
    this.listeners.clear();
  }

  /** dispose() was called. */
  get isDisposed(): boolean {
    return this.disposed;
  }

  /** Commits an uploaded file unattached, so the host processes it now. */
  private stage(id: string): void {
    const item = this.find(id);
    if (!item?.result) return;
    const { blob, type, sourceName } = item.result;
    const op: Op = { op: "put", path: item.path, source_name: sourceName, blob, create_id: item.id, unattached: true, ...(item.meta ? { meta: item.meta } : {}) };
    const p = this.client
      .commit(this.o.ref, [op], { sources: { [blob]: { file: item.file, type } } })
      .then(
        (files) => {
          const f = files.find((x) => x.unattached && x.create_id === id) ?? files.find((x) => x.unattached && samePath(x.path, stem(item.path)));
          if (f && this.find(id)) this.patch(id, { unattached: true, path: f.path, result: { ...item.result!, path: f.path } });
          // A new upload processes now: poll at the short interval again.
          this.pollDelay = undefined;
          clearTimeout(this.poll);
          this.poll = undefined;
          this.schedulePoll();
          return f;
        },
        (error: unknown) => {
          if (error instanceof ContentKitError && error.code === "conflict") {
            this.patch(id, { status: "failed", error });
          }
          // Other failures leave it uploaded; commit() retries the same create.
          return undefined;
        },
      )
      .finally(() => this.staging.delete(id));
    this.staging.set(id, p);
  }

  private schedulePoll(delay = this.pollDelay ?? this.o.pollInterval ?? 2000): void {
    if (this.poll || this.disposed) return;
    this.poll = setTimeout(() => {
      this.poll = undefined;
      void this.refresh().then((next) => {
        if (next !== null) this.schedulePoll(next);
      });
    }, delay);
  }

  /**
   * Reads the processing state of unattached uploads still processing; the
   * next poll's delay, or null to stop (none left, a refusal, disposed).
   */
  private async refresh(): Promise<number | null> {
    const pending = this.items.filter((i) => i.unattached && !i.processed);
    if (pending.length === 0 || this.disposed) return null;
    const base = this.o.pollInterval ?? 2000;
    let files: FileInfo[];
    try {
      files = (await this.client.read(this.o.ref, { editor: true })).files;
    } catch (e) {
      const error = toContentKitError(e);
      // A refusal will not change by asking again; the next staging polls anew.
      if (this.disposed || (error.refusal && error.status !== 408 && !error.isLimit)) return null;
      this.pollFailures++;
      return Math.max((error.retryAfter ?? 0) * 1000, Math.min(FAILED_POLL, base * 2 ** this.pollFailures));
    }
    this.pollFailures = 0;
    if (this.disposed) return null;
    const byPath = new Map(files.filter((f) => f.upload).map((f) => [f.path, f]));
    let changed = false;
    for (const i of pending) {
      const f = byPath.get(i.path);
      if (!f) continue;
      const processed = !!f.failed || (!f.pending?.length && !f.staged);
      const current = this.find(i.id);
      if (current && processed === !!current.processed && JSON.stringify(current.processing) === JSON.stringify(f)) continue;
      changed = this.set(i.id, { processing: f, processed }) || changed;
    }
    if (changed) this.changed();
    if (!this.items.some((i) => i.unattached && !i.processed)) return null;
    this.pollDelay = changed ? base : Math.min(IDLE_POLL, Math.round((this.pollDelay ?? base) * 1.5));
    return this.pollDelay;
  }

  private find(id: string): QueueItem | undefined {
    return this.items.find((i) => i.id === id);
  }

  private patch(id: string, patch: Partial<QueueItem>): void {
    if (this.set(id, patch)) this.changed();
  }

  private set(id: string, patch: Partial<QueueItem>): boolean {
    const i = this.items.findIndex((x) => x.id === id);
    if (i >= 0) this.items[i] = { ...this.items[i]!, ...patch };
    return i >= 0;
  }

  private changed(): void {
    this.pump();
    this.publish();
    for (const fn of this.listeners) fn();
  }

  private publish(): void {
    this.snap = {
      items: [...this.items],
      blocked: this.blocked,
      ready:
        this.running.size === 0 &&
        this.items.length > 0 &&
        this.items.every((i) => i.status === "uploaded" || i.status === "committed"),
    };
  }

  private pump(): void {
    if (!this.started || this.blocked) return;
    const limit = this.o.concurrency ?? 2;
    for (const item of this.items) {
      if (this.running.size >= limit) return;
      if (item.status === "queued" && !this.running.has(item.id)) this.run(item.id);
    }
  }

  private run(id: string): void {
    const item = this.find(id)!;
    const ctl = new AbortController();
    this.running.set(id, ctl);
    this.set(id, { status: "uploading", progress: undefined, error: undefined });
    this.client
      .upload(item.file, {
        ref: this.o.ref,
        path: item.path,
        signal: ctl.signal,
        resume: item.state,
        onProgress: (progress) => this.patch(id, { progress }),
        onState: (state) => {
          this.patch(id, { state: state ?? undefined });
          const cur = this.find(id);
          if (cur) this.o.onState?.(cur, state);
        },
      })
      .then(
        (result) => {
          this.running.delete(id);
          this.patch(id, { status: "uploaded", result, path: result.path, state: undefined });
          if (result.processOnUpload) this.stage(id);
        },
        (e: unknown) => {
          this.running.delete(id);
          const error = toContentKitError(e);
          if (error.code === "aborted") {
            this.patch(id, { status: "queued" });
            return;
          }
          if (error.blocksQueue) {
            // Refused for every file: keep it queued behind the block.
            this.blocked = error;
            this.patch(id, { status: "queued", error });
            return;
          }
          this.patch(id, { status: "failed", error });
        },
      );
  }
}

/** Settles with promise, or rejects once signal aborts. */
function untilAborted<T>(promise: Promise<T>, signal?: AbortSignal): Promise<T> {
  if (!signal) return promise;
  return new Promise<T>((resolve, reject) => {
    const stop = () => reject(aborted(signal));
    if (signal.aborted) return stop();
    signal.addEventListener("abort", stop, { once: true });
    promise.then(resolve, reject).finally(() => signal.removeEventListener("abort", stop));
  });
}
