import type { ContentKitClient } from "../client/client.js";
import { sameItem } from "../client/media/ref.js";
import { toContentKitError, type ContentKitError } from "../client/errors.js";
import type { FileInfo, ReadResult, RefBody } from "../client/generated/wire.js";
import type { ContentKitChange } from "../client/http.js";
import type { ReadOptions } from "../client/media/api.js";
import { samePath, sleep } from "../client/media/client.js";
import { isProcessing, processing } from "../client/media/windows.js";
import { expiryDelay } from "../client/playback.js";
import { onPageActive, pageActive } from "./page-active.js";

export interface ReadEntry {
  read: ReadResult | null;
  loading: boolean;
  /** A read or set() has completed. */
  loaded: boolean;
  error?: ContentKitError;
}

/** What one reader asks of a shared read beyond the read itself. */
export interface ReadPolicy {
  /** Read again shortly before the URLs expire. */
  refresh?: boolean;
}

/**
 * How load() treats a read in flight: "initial" reads only when nothing is
 * loaded or loading; "refresh" joins one in flight (timers, a player's grant
 * refresh); "reload" restarts it (after a change the in-flight read predates);
 * "changed" is a reload after a server change event, at most one per
 * CHANGE_GAP: a burst of events (one per committed or processed page) waits
 * for one trailing read instead of restarting the read for each.
 */
export type LoadMode = "initial" | "refresh" | "reload" | "changed";

interface Slot {
  key: string;
  scope: string;
  ref: RefBody;
  options: ReadOptions;
  listeners: Map<() => void, ReadPolicy>;
  entry: ReadEntry;
  ctl?: AbortController;
  timer?: ReturnType<typeof setTimeout>;
  /** When the latest read started, and the trailing read a change still owes. */
  started?: number;
  again?: ReturnType<typeof setTimeout>;
  /** A local patch landed after the read in flight started: that read is older than what shows. */
  stale?: boolean;
  /** Settles when the current/owed read finishes (or the slot is replaced/dropped). */
  pending?: { promise: Promise<void>; resolve: () => void };
}

const IDLE: ReadEntry = { read: null, loading: false, loaded: false };

/** rate_limited reads are retried this often before the error shows. */
const RATE_LIMIT_RETRIES = 3;

/** Change-driven reads of one slot are at least this far apart (ms). */
const CHANGE_GAP = 1000;

export function readKey(ref: RefBody, o: ReadOptions = {}): string {
  return JSON.stringify([ref.kind, ref.id, o.prefix ?? "", o.offset ?? 0, o.limit ?? 0, !!o.download, !!o.editor, !!o.status, [...new Set(o.paths ?? [])].sort()]);
}

/** The read with the upload at path replaced by file in place (appended when new, removed when null). */
export function withUpload(read: ReadResult | null, path: string, file: FileInfo | null): ReadResult {
  const all = read?.files ?? [];
  const at = all.findIndex((x) => x.upload && samePath(x.path, path));
  const files = all.filter((_, i) => i !== at);
  if (file) files.splice(at < 0 ? files.length : at, 0, file);
  return { access: "full", expires: 0, total: 0, offset: 0, limit: 0, ...read, files };
}

/**
 * The reads hooks share, per client: one request per item and options while
 * any hook shows it. set() updates every reader in place; a commit reloads
 * the item's reads and a processed upload is patched into its editor reads.
 * Processing uses one SSE observer per item and account scope. URL expiry
 * keeps its own shared refresh timer.
 */
export class ReadStore {
  private readonly slots = new Map<string, Slot>();
  private readonly observers = new Map<string, AbortController>();
  /** Refreshes due while the tab was hidden or offline, made when it is active again. */
  private readonly deferred = new Set<string>();
  private stopWaiting?: () => void;

  private observe(s: Slot): void {
    if ((!s.options.editor && !s.options.status) || !s.entry.read || !processing(s.entry.read) || !s.listeners.size) return;
    const key = s.scope + readKey(s.ref);
    if (this.observers.has(key)) return;
    const controller = new AbortController();
    this.observers.set(key, controller);
    const matching = () => [...this.slots.values()].filter((slot) => slot.scope === s.scope && sameItem(slot.ref, s.ref) && (slot.options.editor || slot.options.status) && slot.listeners.size);
    const run = async () => {
      let cursor = "";
      for (let attempt = 0; ; attempt++) {
        let authorizedSnapshot = false;
        try {
          await this.client.media.watch(s.ref, (update) => {
            if (controller.signal.aborted) return;
            cursor = update.cursor;
            if (!update.read) return;
            if (update.event === "snapshot" || update.event === "resync") authorizedSnapshot = true;
            let completed = false;
            for (const slot of matching()) {
              const before = slot.entry.read;
              const read = slot.options.status ? update.read : before ? { ...before, status: update.read.status, state: update.read.state } : null;
              if (read) this.update(slot, { read, error: undefined, ...(slot.options.status ? { loading: false, loaded: true } : {}) });
              if (read && slot.ctl) slot.stale = true;
              if (!slot.options.status) this.load(slot.key, "changed");
              if (read && finished(before, read)) completed = true;
            }
            if (completed) this.reloadViewers(s.ref);
            if (!processing(update.read)) {
              this.observers.delete(key);
              controller.abort();
            }
          }, controller.signal, cursor);
          return;
        } catch (error) {
          if (controller.signal.aborted) return;
          const failure = toContentKitError(error);
          // A long stream keeps its original credential. After an authorized
          // snapshot, one fresh request lets the host's auth fetch refresh it.
          // A refused reconnect gets no snapshot and therefore stops here.
          if (failure.code === "unauthorized" && authorizedSnapshot) {
            for (const slot of matching()) {
              slot.ctl?.abort();
              slot.ctl = undefined;
              clearTimeout(slot.timer);
              this.settle(slot);
              this.update(slot, { read: null, error: undefined, loading: true });
            }
            attempt = 0;
            continue;
          }
          if (!failure.transient || attempt >= 3) {
            for (const slot of matching()) {
              slot.ctl?.abort();
              slot.ctl = undefined;
              clearTimeout(slot.timer);
              this.settle(slot);
              this.update(slot, { read: null, error: failure, loading: false });
            }
            return;
          }
          await sleep(Math.min(8000, 1000 * 2 ** attempt), controller.signal);
        }
      }
    };
    void run().catch(() => {}).finally(() => {
      if (this.observers.get(key) === controller) this.observers.delete(key);
    });
  }

  private stopUnusedObservers(): void {
    for (const [key, controller] of this.observers) {
      if (![...this.slots.values()].some((slot) => slot.scope + readKey(slot.ref) === key && (slot.options.editor || slot.options.status) && slot.listeners.size)) {
        controller.abort();
        this.observers.delete(key);
      }
    }
  }

  constructor(private readonly client: ContentKitClient) {
    client.subscribe((c, scope) => this.apply(c, scope));
  }

  subscribe(key: string, ref: RefBody, options: ReadOptions, listener: () => void, policy: ReadPolicy = {}, scope = "{}"): () => void {
    let s = this.slots.get(key);
    if (!s) this.slots.set(key, (s = { key, scope, ref, options, listeners: new Map(), entry: IDLE }));
    const slot = s;
    slot.listeners.set(listener, policy);
    this.schedule(slot);
    return () => {
      slot.listeners.delete(listener);
      // Kept across a StrictMode remount; dropped once no hook shows it.
      queueMicrotask(() => {
        if (this.slots.get(key) !== slot) return;
        if (slot.listeners.size) return this.schedule(slot);
        slot.ctl?.abort();
        clearTimeout(slot.timer);
        clearTimeout(slot.again);
        this.settle(slot);
        this.slots.delete(key);
        this.deferred.delete(key);
        this.stopUnusedObservers();
      });
    };
  }

  snapshot(key: string): ReadEntry {
    return this.slots.get(key)?.entry ?? IDLE;
  }

  load(key: string, mode: LoadMode = "initial"): Promise<void> {
    const s = this.slots.get(key);
    if (!s) return Promise.resolve();
    if (mode === "initial" && (s.entry.loaded || s.ctl)) return s.pending?.promise ?? Promise.resolve();
    if (mode === "refresh" && s.ctl) return s.pending?.promise ?? Promise.resolve();
    if (mode === "changed") {
      const wait = s.ctl ? CHANGE_GAP : (s.started ?? 0) + CHANGE_GAP - Date.now();
      if (wait > 0) {
        s.again ??= setTimeout(() => {
          s.again = undefined;
          void this.load(s.key, "changed");
        }, wait);
        // A newer read is owed: what lands first is not yet final.
        if (!s.entry.loading) this.update(s, { loading: true });
        return this.ensurePending(s);
      }
    }
    clearTimeout(s.again);
    s.again = undefined;
    s.stale = false;
    s.started = Date.now();
    s.ctl?.abort();
    clearTimeout(s.timer);
    const ctl = (s.ctl = new AbortController());
    const pending = this.ensurePending(s);
    this.update(s, { loading: true, error: undefined });
    this.fetch(s, ctl.signal).then(
      (read) => {
        if (s.ctl !== ctl) return;
        s.ctl = undefined;
        // Never show a read older than a patch already shown; the owed read replaces it.
        if (s.stale) {
          void this.load(s.key, "changed");
          return;
        }
        const before = s.entry.read;
        this.update(s, { read, loading: !!s.again, loaded: true, error: undefined });
        this.schedule(s);
        if (s.options.editor && finished(before, read)) this.reloadViewers(s.ref);
        if (!s.again) this.settle(s);
      },
      (e) => {
        if (s.ctl !== ctl) return;
        s.ctl = undefined;
        const error = toContentKitError(e);
        const before = s.entry.read;
        // A fault, unlike a refusal, leaves the previous grant usable until it
        // expires; the refresh timer retries it meanwhile.
        const fault = error.transient || error.status >= 500 || error.status === 408 || error.code === "rate_limited" || error.code === "aborted";
        const keep = fault && !!before && (!before.expires || before.expires * 1000 > this.client.now());
        this.update(s, { read: keep ? before : null, loading: !!s.again, loaded: true, error });
        if (keep) this.schedule(s);
        if (!s.again) this.settle(s);
      },
    );
    return pending;
  }

  /** Replaces the read for every hook showing it, without refetching. */
  set(key: string, read: ReadResult): void {
    const s = this.slots.get(key);
    if (!s) return;
    s.ctl?.abort();
    s.ctl = undefined;
    clearTimeout(s.again);
    s.again = undefined;
    this.update(s, { read, loading: false, loaded: true, error: undefined });
    this.schedule(s);
    this.settle(s);
  }

  private ensurePending(s: Slot): Promise<void> {
    if (!s.pending) {
      let resolve!: () => void;
      const promise = new Promise<void>((r) => (resolve = r));
      s.pending = { promise, resolve };
    }
    return s.pending.promise;
  }

  private settle(s: Slot): void {
    const p = s.pending;
    s.pending = undefined;
    p?.resolve();
  }

  // The client retries transport faults; a read rate limit waits it out here.
  private async fetch(s: Slot, signal: AbortSignal): Promise<ReadResult> {
    for (let attempt = 0; ; attempt++) {
      try {
        return await this.client.media.read(s.ref, { ...s.options, signal });
      } catch (e) {
        const err = toContentKitError(e);
        if (err.code !== "rate_limited" || attempt >= RATE_LIMIT_RETRIES || signal.aborted) throw err;
        await sleep(Math.min(30, err.retryAfter ?? 1) * 1000, signal);
      }
    }
  }

  // Signed URL expiry refresh is independent of processing observation.
  private schedule(s: Slot): void {
    clearTimeout(s.timer);
    s.timer = undefined;
    this.observe(s);
    const read = s.entry.read;
    if (!read || s.ctl || !s.listeners.size) return;
    let delay: number | null = null;
    if ([...s.listeners.values()].some((p) => p.refresh)) {
      const d = expiryDelay(read.expires, this.client.now());
      if (d !== null) delay = delay === null ? d : Math.min(delay, d);
    }
    if (delay !== null) s.timer = setTimeout(() => this.refresh(s.key), delay);
  }

  // A hidden or offline tab shows no new URLs: its refresh waits until it is active.
  private refresh(key: string): void {
    if (pageActive()) {
      void this.load(key, "refresh");
      return;
    }
    this.deferred.add(key);
    this.stopWaiting ??= onPageActive(() => {
      if (!pageActive()) return;
      this.stopWaiting?.();
      this.stopWaiting = undefined;
      const keys = [...this.deferred];
      this.deferred.clear();
      for (const k of keys) if (this.slots.has(k)) this.load(k, "refresh");
    });
  }

  // Uploads finished processing: the item's viewer reads list new files and URLs.
  private reloadViewers(ref: RefBody): void {
    for (const [key, s] of this.slots) {
      if (!s.options.editor && sameItem(s.ref, ref) && (s.entry.loaded || s.ctl)) this.load(key, "changed");
    }
  }

  private apply(change: ContentKitChange, scope: string | null): void {
    if (change.type !== "media.committed" && change.type !== "media.processed") return;
    const { ref } = change;
    for (const [key, s] of this.slots) {
      if (!sameItem(s.ref, ref)) continue;
      if (change.type === "media.committed") {
        if (s.entry.loaded || s.ctl) this.load(key, "changed");
        continue;
      }
      const read = s.entry.read;
      const { file } = change;
      if (!read) continue;
      // Viewer URLs and responses from an earlier scope require a fresh read.
      if (!s.options.editor || s.options.status || s.scope !== scope) {
        this.load(key, "changed");
        continue;
      }
      if (s.options.prefix && !file.path.startsWith(s.options.prefix)) continue;
      this.update(s, { read: withUpload(read, file.path, file) });
      // A read in flight may predate the processing.
      if (s.ctl) {
        s.stale = true;
        this.load(key, "changed");
      }
    }
  }

  // A new entry per change: useSyncExternalStore compares snapshots by identity.
  private update(s: Slot, patch: Partial<ReadEntry>): void {
    s.entry = { ...s.entry, ...patch };
    for (const l of s.listeners.keys()) l();
  }
}

/** Some upload processing in before is done (or failed) in after. */
function finished(before: ReadResult | null, after: ReadResult): boolean {
  if (!before) return false;
  if (before.status?.state === "processing" && after.status?.state === "ready") return true;
  const now = new Map(after.files.filter((f) => f.upload).map((f) => [f.path, f]));
  return before.files.some((f) => isProcessing(f) && now.has(f.path) && !isProcessing(now.get(f.path)!));
}

const stores = new WeakMap<ContentKitClient, ReadStore>();

/** The client's shared read store. */
export function storeFor(client: ContentKitClient): ReadStore {
  let s = stores.get(client);
  if (!s) stores.set(client, (s = new ReadStore(client)));
  return s;
}
