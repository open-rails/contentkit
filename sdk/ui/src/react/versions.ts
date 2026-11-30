import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import type { ContentKitClient } from "../client/client.js";
import { ContentKitError, throwIfAborted, toContentKitError } from "../client/errors.js";
import type { FileDownload, Pending, PlanSegment, ReaderPlan } from "../client/generated/wire.js";
import { isPending } from "../client/versions.js";
import { sleep } from "../client/media/client.js";
import { useMessages } from "../i18n/context.js";
import type { Translator } from "../i18n/messages.js";
import { usePageActive } from "./page-active.js";
import { useMediaRead, type ReadWindow } from "./read.js";
import { keyOf, useContentScope, useResource } from "./use-resource.js";

export interface UseReaderPlan {
  /** null while loading, pending or failed. */
  plan: ReaderPlan | null;
  /** The version has no current publication yet; the hook asks again. */
  pending: boolean;
  loading: boolean;
  error?: ContentKitError;
  reload: () => void;
}

// setTimeout's longest delay.
const MAX_DELAY = 2 ** 31 - 1;
/** An overdue release is asked about this many times (about two and a half minutes), then again only when the page wakes. */
const OVERDUE_TRIES = 6;
/** A failed read is retried this many times (about a quarter of an hour), then again only when the page wakes. */
const FAILURE_TRIES = 8;

/**
 * The next publication boundary to observe: the earliest scheduled release,
 * or now + overdue while one is past due (storage work may still be running).
 * A null overdue skips past ones.
 */
export function nextRelease(plan: ReaderPlan | null, now = Date.now(), overdue: number | null = 2000): number | null {
  const next = (plan as ReaderPlan & { next_release_at?: string } | null)?.next_release_at;
  const at = [
    ...(next ? [Date.parse(next)] : []),
    ...(plan?.segments ?? []).flatMap((s) => (!s.released && s.release_at ? [Date.parse(s.release_at)] : [])),
  ].filter(Number.isFinite);
  if (overdue !== null && at.some((time) => time <= now)) return now + overdue;
  const ahead = at.filter((time) => time > now);
  return ahead.length ? Math.min(...ahead) : null;
}

/** Refresh an inspection grant before expiry and observe durable chapter completion. */
export function nextReaderRefresh(plan: ReaderPlan | null, now = Date.now(), overdue: number | null = 2000): number | null {
  const release = nextRelease(plan, now, overdue);
  if (!plan?.expires) return release;
  const renewal = Math.max(now + 5000, plan.expires * 1000 - 60_000);
  return release === null ? renewal : Math.min(release, renewal);
}

/** Reload interval while a release is overdue or the plan pending: 2.5 s, doubling to 60 s. */
export function overdueDelay(attempt: number): number {
  return Math.min(60_000, 2500 * 2 ** attempt);
}

/** Retry interval after the nth failure in a row: 5 s doubling to 5 minutes, never sooner than the server's Retry-After. */
export function failureDelay(failures: number, retryAfter?: number): number {
  return Math.max((retryAfter ?? 0) * 1000, Math.min(300_000, 5000 * 2 ** Math.max(0, failures - 1)));
}

/** Some page or preview of the plan has no identity yet: processing still hashes its source. */
export function unidentified(plan: ReaderPlan): boolean {
  return plan.segments.some((s) => s.pages?.some((p) => !p.id)) || plan.previews.some((p) => !p.id);
}

/**
 * What the answer waits for, and how often it was asked: the attempt grows
 * while the same pending, unidentified or overdue answer repeats, and starts
 * again when it changes.
 */
export function overdueAttempts(answer: ReaderPlan | Pending | null | undefined, last: { mark: string | null; attempt: number }, now = Date.now()): { mark: string | null; attempt: number } {
  const plan = isPending(answer) ? null : answer ?? null;
  const mark = isPending(answer)
    ? "pending"
    : plan && unidentified(plan)
      ? `identity ${plan.publication_id}`
      : plan && nextRelease(plan, now, 0) === now
        ? `overdue ${plan.publication_id} ${plan.next_release_at ?? ""}`
        : null;
  return { mark, attempt: mark !== null && mark === last.mark ? last.attempt + 1 : 0 };
}

/** useReaderPlan's polling state: the last answer and failure, and their repeats. */
export interface PlanPoll {
  answer?: unknown;
  error?: ContentKitError;
  mark: string | null;
  attempt: number;
  failures: number;
}

/**
 * When to read the plan again (ms since the epoch), or null to wait for a
 * change event, a wake or a reload. Failures back off, honouring
 * Retry-After; a pending or unidentified plan backs off to once a minute;
 * an overdue release is asked about a few times. Records the answer in poll.
 */
export function nextPlanRead(answer: ReaderPlan | Pending | undefined, error: ContentKitError | undefined, poll: PlanPoll, now = Date.now()): number | null {
  if (error) {
    if (poll.error !== error) Object.assign(poll, { error, failures: poll.failures + 1 });
    return poll.failures <= FAILURE_TRIES ? now + failureDelay(poll.failures, error.retryAfter) : null;
  }
  Object.assign(poll, { error: undefined, failures: 0 });
  if (poll.answer !== answer) Object.assign(poll, overdueAttempts(answer, poll, now), { answer });
  const delay = overdueDelay(poll.attempt);
  if (isPending(answer)) return now + delay;
  const plan = answer ?? null;
  const refresh = nextReaderRefresh(plan, now, poll.mark?.startsWith("overdue") && poll.attempt < OVERDUE_TRIES ? delay : null);
  if (!poll.mark?.startsWith("identity")) return refresh;
  return refresh === null ? now + delay : Math.min(refresh, now + delay);
}

/** The page woke (shown, or back online): stopped polls start again. */
export function wakePlanPoll(poll: PlanPoll): void {
  Object.assign(poll, { attempt: 0, failures: 0 });
}

/**
 * A version's reader plan for this viewer: its segments (released or not,
 * open or locked), previews, playback item and reader metadata. It asks again
 * while the version is being published or its pages identified (2.5 s,
 * doubling to once a minute), when its next segment is released, before an
 * inspection grant expires and when this client's media changes for the
 * version. An overdue release is asked about for a few minutes; a failure is
 * retried with back-off and Retry-After. Nothing is asked while the tab is
 * hidden or offline; showing it again resumes.
 */
export function useReaderPlan(content: string | null | undefined, version: string | null | undefined, o: { client?: ContentKitClient } = {}): UseReaderPlan {
  const { client, store, scope } = useContentScope(o.client);
  const key = content && version ? keyOf("reader-plan", scope, content, version) : null;
  const r = useResource<ReaderPlan | Pending>(store, key, { type: "reader-plan", id: version ?? undefined }, (s) => client.versions.reader(content!, version!, s));
  const pending = isPending(r.data);
  const terminal = !!r.error && ([401, 403, 404, 410].includes(r.error.status) || ["unauthorized", "forbidden", "not_found", "gone"].includes(r.error.code));
  // Keep a denied plan hidden until a successful response, including across
  // later transient errors.
  const [deniedKey, setDeniedKey] = useState<string | null>(null);
  if (terminal && deniedKey !== key) setDeniedKey(key);
  if (deniedKey === key && r.loaded && !r.loading && !r.error) setDeniedKey(null);
  const denied = terminal || deniedKey === key && (r.loading || !!r.error);
  const plan = !denied && r.data && !pending ? (r.data as ReaderPlan) : null;
  const { data, reload, error, loading } = r;
  const active = usePageActive();
  const poll = useRef<PlanPoll & { key: string | null; active: boolean }>({ key, active, mark: null, attempt: 0, failures: 0 });
  // Every answer schedules the next look while the page is active.
  useEffect(() => {
    const p = poll.current;
    if (p.key !== key) Object.assign(p, { key, answer: undefined, error: undefined, mark: null, attempt: 0, failures: 0 });
    if (active && !p.active) wakePlanPoll(p);
    p.active = active;
    if (loading || terminal || !active) return;
    const at = nextPlanRead(data, error, p, client.now());
    if (at === null) return;
    // The timer adds 500 ms, so a release's own time has passed.
    const t = setTimeout(reload, Math.min(MAX_DELAY, Math.max(0, at - client.now()) + 500));
    return () => clearTimeout(t);
  }, [key, data, error, loading, terminal, active, reload, client]);
  return { plan, pending, loading: !!key && (r.loading || !r.loaded), error: r.error, reload };
}

/** A segment's page with the URL of one rendition, once its item's read signed it. */
export interface ReaderPage {
  /** SHA-256 of the original source image; stable across renaming and reordering. */
  id: string;
  /** Display name only; never a page reference. */
  name: string;
  w: number;
  h: number;
  /** undefined until read, or when the page lacks the rendition. */
  url?: string;
}

export interface UseSegmentPages {
  pages: ReaderPage[];
  loading: boolean;
  error?: ContentKitError;
}

/**
 * An open segment's pages with URLs of one rendition. The local page window
 * selects exact paths in the version's shared media item; chapter boundaries
 * never change those paths. Active URLs refresh before expiry.
 */
export function useSegmentPages(segment: PlanSegment | null | undefined, rendition: string, o: { window?: ReadWindow; client?: ContentKitClient } = {}): UseSegmentPages {
  const item = segment?.item ?? null;
  const start = Math.max(0, o.window?.start ?? 0);
  const selected = (segment?.pages ?? []).slice(start, Math.max(start, o.window?.end ?? 50));
  const paths = selected.flatMap((p) => p.files[rendition] ? [p.files[rendition]!] : []);
  const read = useMediaRead(item ?? { kind: "", id: "" }, { paths, editor: segment?.inspection || undefined, read: item && paths.length ? undefined : null, client: o.client });
  const pages = useMemo(() => {
    const urls = new Map((read.read?.files ?? []).flatMap((f) => (f.url ? [[f.path, f.url] as const] : [])));
    return (segment?.pages ?? []).map((p) => {
      const path = p.files[rendition];
      return { id: p.id, name: p.name, w: p.w, h: p.h, url: path ? urls.get(path) : undefined };
    });
  }, [segment, rendition, read.read]);
  return { pages, loading: !!item && read.loading, error: read.error };
}

export interface UseVersionDownload {
  /**
   * Grants the download (asking again while it is prepared), starts it in the
   * browser and resolves with the grant.
   */
  download: () => Promise<FileDownload>;
  /** Being prepared by the server, or granted and starting. */
  preparing: boolean;
  error?: ContentKitError;
  /** While a quota refused: when the viewer may download again (ms). */
  retryAt?: number;
  /**
   * What to tell the viewer about the last refusal: when a quota frees, when
   * a download the site holds back opens ("available to download in N
   * days"), a locked version, nothing to download, or a failure.
   */
  message?: string;
}

/** Starts a granted download: the browser fetches its URL, an attachment. */
export function startDownload(d: FileDownload): void {
  const a = document.createElement("a");
  a.href = d.url;
  a.download = d.name;
  a.rel = "noopener";
  a.style.display = "none";
  document.body.appendChild(a);
  a.click();
  a.remove();
}

/** The viewer's line for a download refusal at now. */
export function downloadMessage(m: Translator, err: ContentKitError | undefined, now = Date.now()): string | undefined {
  switch (err?.code) {
    case undefined:
      return undefined;
    case "rate_limited":
      return m.t("versionDownload.limited", { minutes: Math.max(1, Math.ceil((err.retryAfter ?? 60) / 60)) });
    case "download_unavailable": {
      const ms = err.availableAt ? Date.parse(err.availableAt) - now : NaN;
      return ms > 0 ? m.plural("versionDownload.availableIn", Math.max(1, Math.ceil(ms / 86_400_000))) : m.t("versionDownload.unavailable");
    }
    case "forbidden":
      return m.t("versionDownload.locked");
    case "no_download":
      return m.error(err);
    default:
      return m.t("versionDownload.failed");
  }
}

/**
 * A version's download, charged to the viewer's download quota: the
 * original or rendition its kind serves, or its pages as a zip. Polls while
 * its source pages are prepared. ZIP assembly streams on demand after
 * publication; render_timeout after ten minutes.
 */
export function useVersionDownload(
  content: string,
  version: string,
  o: { poll?: number; client?: ContentKitClient; start?: (d: FileDownload) => void } = {},
): UseVersionDownload {
  const { client, scope } = useContentScope(o.client);
  const m = useMessages();
  const owner = useMemo(() => ({ client, scope, content, version, active: undefined as AbortController | undefined }), [client, scope, content, version]);
  const [state, setState] = useState<{ owner: typeof owner; preparing: boolean; error?: ContentKitError; retryAt?: number }>();
  useEffect(() => () => owner.active?.abort(), [owner]);
  const current = state?.owner === owner ? state : undefined;
  const start = o.start ?? startDownload;
  const download = useCallback(async () => {
    owner.active?.abort();
    const controller = owner.active = new AbortController();
    const { signal } = controller;
    setState({ owner, preparing: true });
    const until = Date.now() + 600_000;
    try {
      for (;;) {
        const out = await client.versions.download(content, version, signal);
        // Also reject a late result from a transport that ignored cancellation.
        throwIfAborted(signal);
        if (!isPending(out)) {
          start(out);
          return out;
        }
        if (Date.now() >= until) throw new ContentKitError("render_timeout", "the download is still being prepared");
        await sleep(o.poll ?? 3000, signal);
      }
    } catch (e) {
      const error = toContentKitError(e);
      if (!signal.aborted && owner.active === controller) {
        setState({ owner, preparing: false, error, retryAt: error.code === "rate_limited" ? Date.now() + (error.retryAfter ?? 60) * 1000 : undefined });
      }
      throw error;
    } finally {
      if (!signal.aborted && owner.active === controller) setState((state) => state?.owner === owner ? { ...state, preparing: false } : state);
    }
  }, [client, content, version, o.poll, start, owner]);
  return { download, preparing: current?.preparing ?? false, error: current?.error, retryAt: current?.retryAt, message: downloadMessage(m, current?.error) };
}
