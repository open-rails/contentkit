import { useCallback, useContext, useEffect, useState, useSyncExternalStore } from "react";
import type { ContentKitClient } from "../client/client.js";
import { ContentKitContext } from "./context.js";
import { useReadingProgress } from "./use-reading.js";

// A guest's posts read in this browser, and since when it has followed the list.
// Signed-in readers use their measured server history instead. One record per
// browser, whatever the language or filters: at most MAX ids.
interface Reads {
  since: number;
  read: readonly string[];
}

const KEY = "ckui:post-reads";
const MAX = 500;
const listeners = new Set<() => void>();
let snapshot: Reads | undefined;

function storage(): Storage | null {
  try {
    return typeof window === "undefined" ? null : window.localStorage;
  } catch {
    return null;
  }
}

function load(): Reads {
  if (snapshot) return snapshot;
  let reads: Reads = { since: Date.now(), read: [] };
  try {
    const raw = storage()?.getItem(KEY);
    const parsed = raw ? (JSON.parse(raw) as Partial<Reads>) : null;
    if (parsed && typeof parsed.since === "number" && Array.isArray(parsed.read)) reads = { since: parsed.since, read: parsed.read.filter((id) => typeof id === "string").slice(0, MAX) };
  } catch {
    // unreadable storage: everything older than now counts as read
  }
  return (snapshot = reads);
}

function save(reads: Reads) {
  snapshot = reads;
  try {
    storage()?.setItem(KEY, JSON.stringify(reads));
  } catch {
    // private mode or full storage: keep this tab's copy
  }
  for (const l of listeners) l();
}

/** Marks a post read in this browser. */
export function markPostRead(id: string): void {
  const reads = load();
  if (!reads.read.includes(id)) save({ since: reads.since, read: [id, ...reads.read].slice(0, MAX) });
}

function subscribe(listener: () => void) {
  listeners.add(listener);
  const sync = (e: StorageEvent) => {
    if (e.key !== KEY && e.key !== null) return;
    snapshot = undefined;
    listener();
  };
  window.addEventListener("storage", sync);
  return () => {
    listeners.delete(listener);
    window.removeEventListener("storage", sync);
  };
}

export interface PostReads {
  /** Whether a post published at publishedAt is unread. Signed in, seen is the account's measured read. */
  unread: (id: string, publishedAt?: string, seen?: boolean) => boolean;
}

/**
 * Unread posts. Signed in: not measured as read and published within the last
 * windowDays. A guest: published since this browser started following the
 * list and not read here.
 */
export function usePostReads(windowDays = 30): PostReads {
  const member = useContext(ContentKitContext)?.viewer != null;
  const reads = useSyncExternalStore(subscribe, load, load);
  useEffect(() => {
    if (member) return;
    try {
      if (!storage()?.getItem(KEY)) save(load());
    } catch {
      // storage unavailable
    }
  }, [member]);
  const unread = useCallback(
    (id: string, publishedAt?: string, seen?: boolean) => {
      if (!publishedAt) return false;
      if (member) return !seen && Date.parse(publishedAt) > Date.now() - windowDays * 86_400_000;
      return Date.parse(publishedAt) > reads.since && !reads.read.includes(id);
    },
    [reads, member, windowDays],
  );
  return { unread };
}

export interface PostReadingOptions {
  client?: ContentKitClient;
  /** Visible, focused attention before a guest's browser counts the post read; default 3 seconds. */
  guestReadAfter?: number;
}

/**
 * Attach to a text post's body. It reports the post's reading, so the
 * reader's reading state marks it read; a guest's browser also marks it
 * read after guestReadAfter of attention.
 */
export function usePostReading(contentId: string | null | undefined, options: PostReadingOptions = {}): (element: HTMLElement | null) => void {
  const viewer = useContext(ContentKitContext)?.viewer;
  const guest = viewer === null;
  const reading = useReadingProgress(contentId, { client: options.client, length: 1, enabled: typeof viewer === "string" && viewer.length > 0 });
  const [body, setBody] = useState<HTMLElement | null>(null);
  const after = options.guestReadAfter ?? 3000;
  // Attention is shown, visible and focused time, counted from events with one timer for the rest.
  useEffect(() => {
    if (!guest || !contentId || !body || typeof IntersectionObserver === "undefined" || load().read.includes(contentId)) return;
    let shown = false, attended = 0, since: number | undefined, timer: ReturnType<typeof setTimeout> | undefined;
    const update = () => {
      const now = performance.now();
      if (since !== undefined) attended += now - since;
      since = undefined;
      clearTimeout(timer);
      if (attended >= after) return finish(true);
      if (!shown || document.visibilityState === "hidden" || !document.hasFocus()) return;
      since = now;
      timer = setTimeout(update, after - attended);
    };
    const observer = new IntersectionObserver(([entry]) => {
      shown = !!entry?.isIntersecting;
      update();
    });
    const finish = (read: boolean) => {
      clearTimeout(timer);
      observer.disconnect();
      document.removeEventListener("visibilitychange", update);
      removeEventListener("focus", update);
      removeEventListener("blur", update);
      if (read) markPostRead(contentId);
    };
    observer.observe(body);
    document.addEventListener("visibilitychange", update);
    addEventListener("focus", update);
    addEventListener("blur", update);
    return () => finish(false);
  }, [guest, contentId, body, after]);
  const { text } = reading;
  return useCallback(
    (element: HTMLElement | null) => {
      setBody(element);
      text(element);
    },
    [text],
  );
}
