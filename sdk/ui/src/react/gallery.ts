import { useCallback, useEffect, useRef, useState, type KeyboardEvent, type MouseEvent, type PointerEvent } from "react";
import type { GalleryView } from "../client/gallery.js";
import type { HlsLoader } from "../client/http.js";
import type { CapLevelController, Level, Loader, LoaderCallbacks, LoaderConfiguration, LoaderStats, PlaylistLoaderConstructor, PlaylistLoaderContext } from "hls.js";
import {
  NETWORK_FAILURES_BEFORE_ERROR,
  abrHlsConfig,
  capRung,
  classifyHlsError,
  classifyMediaError,
  hlsConfig,
  initialEstimate,
  otherLevels,
  expiryDelay,
  refreshable,
  startRung,
  statusKind,
  type AbrPolicy,
  type ConnectionHint,
  type PlaybackError,
} from "../client/playback.js";
import { PLAYER_TRACKS_KEY, PLAYER_VOLUME_KEY, pickSubtitles, pickTrack, readTrackPrefs, readVolume, writeTrackPrefs, type PlayerTrack } from "../client/player.js";

export const GALLERY_VIEW_KEY = "ckui.media-gallery.view";

export interface GalleryViewOptions {
  /** Controlled view. */
  view?: GalleryView;
  defaultView?: GalleryView;
  onViewChange?: (view: GalleryView) => void;
  /** localStorage key remembering the viewer's choice; null disables. */
  storageKey?: string | null;
}

function stored(key: string | null): GalleryView | undefined {
  if (!key) return undefined;
  try {
    const v = globalThis.localStorage?.getItem(key);
    return v === "grid" || v === "carousel" ? v : undefined;
  } catch {
    return undefined;
  }
}

/** Carousel or grid, controlled or not; the viewer's last choice is remembered. */
export function useGalleryView({ view, defaultView = "carousel", onViewChange, storageKey = GALLERY_VIEW_KEY }: GalleryViewOptions = {}) {
  const [own, setOwn] = useState<GalleryView>(() => stored(storageKey) ?? defaultView);
  const set = useCallback(
    (v: GalleryView) => {
      setOwn(v);
      if (storageKey)
        try {
          globalThis.localStorage?.setItem(storageKey, v);
        } catch {
          // private mode or blocked storage: the choice lasts this page
        }
      onViewChange?.(v);
    },
    [storageKey, onViewChange],
  );
  return [view ?? own, set] as const;
}

export interface CarouselOptions {
  count: number;
  index?: number;
  defaultIndex?: number;
  onIndexChange?: (index: number) => void;
}

export interface UseCarousel {
  index: number;
  go: (index: number) => void;
  next: () => void;
  prev: () => void;
  /** Pixels the track follows the finger by during a swipe. */
  offset: number;
  dragging: boolean;
  /** Spread on the swipe surface (touch-action: pan-y keeps vertical scrolling). */
  swipe: {
    onPointerDown: (e: PointerEvent<HTMLElement>) => void;
    onPointerMove: (e: PointerEvent<HTMLElement>) => void;
    onPointerUp: (e: PointerEvent<HTMLElement>) => void;
    onPointerCancel: (e: PointerEvent<HTMLElement>) => void;
    onClickCapture: (e: MouseEvent<HTMLElement>) => void;
  };
  /** ← → Home End. */
  onKeyDown: (e: KeyboardEvent<HTMLElement>) => void;
}

// A drag starting on a playing video's control bar scrubs instead of swiping.
function onControls(e: PointerEvent<HTMLElement>) {
  const t = e.target as HTMLElement;
  if (t.closest?.("[data-ckui-noswipe]")) return true;
  if (!(t instanceof HTMLVideoElement) || !t.controls) return false;
  return e.pointerType === "mouse" || e.clientY > t.getBoundingClientRect().bottom - 56;
}

/** Index, keyboard and swipe state for any carousel UI. */
export function useCarousel({ count, index: given, defaultIndex = 0, onIndexChange }: CarouselOptions): UseCarousel {
  const [own, setOwn] = useState(defaultIndex);
  const index = Math.min(Math.max(0, given ?? own), Math.max(0, count - 1));
  const go = useCallback(
    (i: number) => {
      const n = Math.min(Math.max(0, i), Math.max(0, count - 1));
      setOwn(n);
      onIndexChange?.(n);
    },
    [count, onIndexChange],
  );
  const [offset, setOffset] = useState(0);
  const [dragging, setDragging] = useState(false);
  const drag = useRef<{ id: number; x: number; y: number; t: number; width: number; axis?: "x" | "y" } | null>(null);
  const swallowClick = useRef(false);

  const end = (e: PointerEvent<HTMLElement>, cancel: boolean) => {
    const d = drag.current;
    if (!d || d.id !== e.pointerId) return;
    drag.current = null;
    if (d.axis !== "x") return;
    const dx = e.clientX - d.x;
    const fast = Math.abs(dx) / Math.max(1, e.timeStamp - d.t) > 0.5;
    setDragging(false);
    setOffset(0);
    swallowClick.current = true;
    if (!cancel && (Math.abs(dx) > d.width * 0.2 || (fast && Math.abs(dx) > 30))) go(index + (dx < 0 ? 1 : -1));
  };

  return {
    index,
    go,
    next: () => go(index + 1),
    prev: () => go(index - 1),
    offset,
    dragging,
    swipe: {
      onPointerDown: (e) => {
        // A touch swipe ends without a click, so the flag must not outlive the gesture: it would eat the next tap (a nav button's).
        swallowClick.current = false;
        if (count < 2 || (e.pointerType === "mouse" && e.button !== 0) || onControls(e)) return;
        drag.current = { id: e.pointerId, x: e.clientX, y: e.clientY, t: e.timeStamp, width: e.currentTarget.clientWidth || 1 };
      },
      onPointerMove: (e) => {
        const d = drag.current;
        if (!d || d.id !== e.pointerId) return;
        const dx = e.clientX - d.x;
        const dy = e.clientY - d.y;
        if (!d.axis) {
          if (Math.abs(dx) < 8 && Math.abs(dy) < 8) return;
          d.axis = Math.abs(dx) > Math.abs(dy) ? "x" : "y";
          if (d.axis === "y") {
            drag.current = null;
            return;
          }
          e.currentTarget.setPointerCapture?.(e.pointerId);
          setDragging(true);
        }
        const edge = (index === 0 && dx > 0) || (index === count - 1 && dx < 0);
        setOffset(edge ? dx / 3 : dx);
      },
      onPointerUp: (e) => end(e, false),
      onPointerCancel: (e) => end(e, true),
      onClickCapture: (e) => {
        if (!swallowClick.current) return;
        swallowClick.current = false;
        e.preventDefault();
        e.stopPropagation();
      },
    },
    onKeyDown: (e) => {
      const to = { ArrowLeft: index - 1, ArrowRight: index + 1, Home: 0, End: count - 1 }[e.key];
      // A key the player took (a seek) is not a slide change.
      if (to === undefined || e.defaultPrevented || (e.target as HTMLElement).closest?.("input, textarea, video, [contenteditable], [role=menu]")) return;
      e.preventDefault();
      go(to);
    },
  };
}

export type PlayerStatus = "idle" | "loading" | "playing" | "paused" | "buffering" | "ended" | "error";

export interface HlsPlayerOptions {
  /** The master playlist; nothing loads while absent. */
  src?: string | null;
  /** Loads playlists with the app's credentials and prepares segment requests: the media client's `hls`. */
  loader?: HlsLoader;
  /**
   * Re-grants access (refetch the read API). Called shortly before `expires`,
   * and once after a 401, 403 or 404 — media-gateway answers an expired token
   * with 404 — after which the player retries, resuming where it was.
   */
  refresh?: () => unknown;
  /**
   * The read's `expires` (unix seconds). When a later one arrives the player
   * loads its playlists again at the playhead if their URLs carry the token.
   */
  expires?: number;
  /** Inactive pauses (a swiped-away slide). Default true. */
  active?: boolean;
  /** No playback progress and no bytes for this long is an error. Default 10 s. */
  stallTimeout?: number;
  /** Adaptive-bitrate policy; defaults start at 1080p when the connection allows. */
  abr?: AbrPolicy;
  /** localStorage key remembering the viewer's manual quality; null disables. */
  qualityKey?: string | null;
  /** Where playback starts, seconds (a resume point); a committed preview starts here too. */
  startAt?: number;
  /** Loads and plays at once. A browser that blocks it leaves the play button: never a muted start. */
  autoPlay?: boolean;
  /** The audio language (BCP 47) until the viewer chooses one. */
  audioLanguage?: string;
  /** The subtitle language until the viewer chooses; absent or null: off. */
  subtitleLanguage?: string | null;
  /** localStorage key remembering the viewer's volume and mute; null disables. */
  volumeKey?: string | null;
  /** localStorage key remembering the viewer's audio and subtitle languages; null disables. */
  trackKey?: string | null;
}

export const PLAYER_QUALITY_KEY = "ckui.player.quality";

// One timer per refresh callback: a gallery and its players share a read.
const refreshTimers = new Map<() => unknown, { expires: number; subs: number; timer: ReturnType<typeof setTimeout> }>();

/**
 * Calls refresh shortly before expires (a read's, unix seconds), once however
 * many components ask with the same callback. The next read's later expiry
 * arms it again; a refresh that fails or changes nothing does not repeat.
 */
export function useRefreshBeforeExpiry(expires: number | undefined, refresh: (() => unknown) | undefined) {
  useEffect(() => {
    const delay = expiryDelay(expires);
    if (delay === null || !expires || !refresh) return;
    let entry = refreshTimers.get(refresh);
    if (entry?.expires !== expires) {
      if (entry) clearTimeout(entry.timer);
      const made = {
        expires,
        subs: 0,
        timer: setTimeout(() => {
          if (refreshTimers.get(refresh) === made) refreshTimers.delete(refresh);
          Promise.resolve().then(refresh).catch(() => {});
        }, delay),
      };
      refreshTimers.set(refresh, (entry = made));
    }
    const mine = entry;
    mine.subs++;
    return () => {
      if (--mine.subs > 0 || refreshTimers.get(refresh) !== mine) return;
      clearTimeout(mine.timer);
      refreshTimers.delete(refresh);
    };
  }, [expires, refresh]);
}

/** A selectable rendition; `height` is its short side (portrait 1080×1920 is 1080). */
export interface QualityLevel {
  index: number;
  height: number;
  width: number;
  bitrate: number;
  /** The level's VIDEO-RANGE: every level of a player has the same. */
  range: VideoRange;
}

/** An HLS VIDEO-RANGE: HDR is PQ (HDR10) or HLG. */
export type VideoRange = "SDR" | "PQ" | "HLG";

const rangeOf = (l: { videoRange?: string }): VideoRange => (l.videoRange === "PQ" || l.videoRange === "HLG" ? l.videoRange : "SDR");

export interface PlayerQuality {
  /** Ascending; empty until the manifest loads, and always under native HLS (Safari), which picks for itself. */
  levels: QualityLevel[];
  /** The locked level index, or -1 for Auto. */
  selected: number;
  /** The level playing now, or -1 before the first switch. */
  current: number;
  /** Locks a level (-1: back to Auto) and remembers the choice. */
  select: (index: number) => void;
}

export interface PlayerTracks {
  /** Empty until the manifest lists them. */
  list: PlayerTrack[];
  /** The playing track's index; -1 for none (subtitles off). */
  selected: number;
  /** Switches track (-1: subtitles off) and remembers its language. */
  select: (index: number) => void;
}

export interface UseHlsPlayer {
  /** Attach to the `<video>`. */
  ref: (el: HTMLVideoElement | null) => void;
  status: PlayerStatus;
  error?: PlaybackError;
  /** Playback began at least once (show native controls). */
  started: boolean;
  /** Plays unmuted with controls; during a preview, restarts it from 0. */
  play: () => void;
  /** Loads and plays muted from `at` seconds at the lowest rendition (ABR then takes over); not after play. */
  preview: (at: number) => void;
  /** Stops a preview and unloads the player; failures during one are silent. */
  unload: () => void;
  /** A preview is loaded or playing. */
  previewing: boolean;
  /** Reloads from scratch and plays. */
  retry: () => void;
  quality: PlayerQuality;
  audio: PlayerTracks;
  /** The selected subtitle track's TextTrack is kept "hidden": its cues are the caller's to draw. */
  subtitles: PlayerTracks;
}

const HLS_TYPE = "application/vnd.apple.mpegurl";
let hinted = false;

function corsHint() {
  if (hinted || typeof console === "undefined") return;
  hinted = true;
  console.warn(
    `contentkit: video requests failed with no response (status 0). If media is served from another origin, ` +
      `media-gateway must allow this page: add ${globalThis.location?.origin ?? "the app origin"} to its MEDIA_GATEWAY_ROUTES origins.`,
  );
}

/** Fetches a playlist: the loader's, else a plain fetch. */
export const fetchPlaylist = (loader: HlsLoader | undefined, url: string, signal?: AbortSignal): Promise<Response> =>
  loader ? loader.playlist(url, signal) : fetch(url, { signal: signal ?? null });

// Safari plays HLS natively and hides statuses; one playlist request tells access from absence.
function probe(url: string, loader?: HlsLoader, signal?: AbortSignal): Promise<number> {
  const ctrl = new AbortController();
  const onAbort = () => ctrl.abort();
  if (signal?.aborted) ctrl.abort();
  else signal?.addEventListener("abort", onAbort, { once: true });
  const timer = setTimeout(() => ctrl.abort(), 8000);
  return fetchPlaylist(loader, url, ctrl.signal).then(
    (r) => r.status,
    () => 0,
  ).finally(() => {
    clearTimeout(timer);
    signal?.removeEventListener("abort", onAbort);
  });
}

// hls.js loads playlists through fetchPlaylist (the app's credentials, DPoP
// included) instead of its XHR loader; statuses reach its retry and the
// player's refresh as before.
function playlistLoader(load: (url: string, signal: AbortSignal) => Promise<Response>): PlaylistLoaderConstructor {
  return class implements Loader<PlaylistLoaderContext> {
    context: PlaylistLoaderContext | null = null;
    stats: LoaderStats = {
      aborted: false, loaded: 0, retry: 0, total: 0, chunkCount: 0, bwEstimate: 0,
      loading: { start: 0, first: 0, end: 0 }, parsing: { start: 0, end: 0 }, buffering: { start: 0, first: 0, end: 0 },
    };
    private ctrl: AbortController | null = null;
    private timer: ReturnType<typeof setTimeout> | undefined;
    private headers: Headers | null = null;
    private callbacks: LoaderCallbacks<PlaylistLoaderContext> | null = null;

    load(context: PlaylistLoaderContext, config: LoaderConfiguration, callbacks: LoaderCallbacks<PlaylistLoaderContext>) {
      clearTimeout(this.timer);
      this.timer = undefined;
      this.ctrl?.abort();
      const ctrl = new AbortController();
      Object.assign(this, { context, callbacks, ctrl });
      const s = this.stats;
      s.loading.start = performance.now();
      const limit = config.loadPolicy.maxLoadTimeMs;
      if (limit > 0 && Number.isFinite(limit))
        this.timer = setTimeout(() => {
          this.timer = undefined;
          ctrl.abort();
          if (this.ctrl === ctrl) callbacks.onTimeout(s, context, null);
        }, limit);
      load(context.url, ctrl.signal)
        .then(async (res) => {
          s.loading.first = performance.now();
          const text = await res.text();
          if (this.ctrl !== ctrl || ctrl.signal.aborted) return;
          clearTimeout(this.timer);
          this.timer = undefined;
          this.headers = res.headers;
          s.loaded = s.total = text.length;
          s.loading.end = performance.now();
          if (!res.ok) return callbacks.onError({ code: res.status, text: res.statusText }, context, res, s);
          callbacks.onSuccess({ url: res.url || context.url, data: text, code: res.status }, s, context, res);
        })
        .catch((err: unknown) => {
          if (this.ctrl !== ctrl || ctrl.signal.aborted) return;
          clearTimeout(this.timer);
          this.timer = undefined;
          callbacks.onError({ code: 0, text: String(err) }, context, null, s);
        });
    }

    abort() {
      clearTimeout(this.timer);
      this.ctrl?.abort();
      this.stats.aborted = true;
      if (this.context) this.callbacks?.onAbort?.(this.stats, this.context, null);
    }

    destroy() {
      clearTimeout(this.timer);
      this.ctrl?.abort();
      this.ctrl = this.callbacks = this.context = null;
    }

    getResponseHeader(name: string) {
      return this.headers?.get(name) ?? null;
    }

    getCacheAge() {
      const age = this.headers?.get("age");
      return age ? Number(age) : null;
    }
  };
}

/** hls.js loading through the loader: playlists with the app's credentials, segments with cookies only. */
export const hlsLoading = (loader: () => HlsLoader | undefined) => ({
  pLoader: playlistLoader((url, signal) => fetchPlaylist(loader(), url, signal)),
  xhrSetup: (xhr: XMLHttpRequest, url: string) => loader()?.segment(xhr, url),
});

function storedQuality(key: string | null): number | "auto" | null {
  if (!key) return null;
  try {
    const v = globalThis.localStorage?.getItem(key);
    return v === "auto" ? v : v && Number(v) > 0 ? Number(v) : null;
  } catch {
    return null;
  }
}

function storeQuality(key: string | null, v: number | "auto") {
  if (!key) return;
  try {
    globalThis.localStorage?.setItem(key, String(v));
  } catch {
    // private mode or blocked storage
  }
}

interface NativeAudioTrack {
  label: string;
  language: string;
  enabled: boolean;
}
type NativeAudioTracks = ArrayLike<NativeAudioTrack> & EventTarget;

const subtitleTracks = (el: HTMLVideoElement) => Array.from(el.textTracks).filter((t) => t.kind === "subtitles" || t.kind === "captions");

const asTracks = (ts: readonly { name?: string; label?: string; lang?: string; language?: string; forced?: boolean }[]): PlayerTrack[] =>
  ts.map((t, index) => {
    const lang = t.lang || t.language || undefined;
    return { index, label: t.name || t.label || lang || "", lang, ...(t.forced ? { forced: true } : {}) };
  });

// The last throughput measured on this page seeds the next player.
let measured = 0;

function connection(): ConnectionHint | null {
  const c = (globalThis.navigator as { connection?: ConnectionHint } | undefined)?.connection;
  return c ? { downlink: c.downlink, saveData: c.saveData } : null;
}

// hls.js's cap to the player's device-pixel size, with the policy's floor and ceiling.
function capController(Base: typeof CapLevelController | undefined, policy: AbrPolicy | undefined): typeof CapLevelController | undefined {
  if (!Base) return undefined;
  return class extends Base {
    override getMaxLevel(capLevelIndex: number): number {
      const levels: Level[] = (this as unknown as { hls: { levels: Level[] } | null }).hls?.levels ?? [];
      return capRung(levels.slice(0, capLevelIndex + 1), this.mediaWidth, this.mediaHeight, policy);
    }
  };
}

/**
 * HLS playback that fails fast with a reason: hls.js (lazy-loaded) or native
 * HLS, tuned retries, a grant refresh before expiry and one on 401/403/404,
 * and a stall watchdog.
 */
export function useHlsPlayer({
  src,
  loader,
  refresh,
  expires,
  active = true,
  stallTimeout = 10_000,
  abr,
  qualityKey = PLAYER_QUALITY_KEY,
  startAt,
  autoPlay,
  audioLanguage,
  subtitleLanguage,
  volumeKey = PLAYER_VOLUME_KEY,
  trackKey = PLAYER_TRACKS_KEY,
}: HlsPlayerOptions): UseHlsPlayer {
  const [el, setEl] = useState<HTMLVideoElement | null>(null);
  const [status, setStatus] = useState<PlayerStatus>("idle");
  const [error, setError] = useState<PlaybackError>();
  const [started, setStarted] = useState(false);
  // Nothing loads until the first play.
  const [armed, setArmed] = useState(false);
  const [session, setSession] = useState(0);
  const [previewing, setPreviewing] = useState(false);
  // The preview's start while one is loaded; null otherwise.
  const previewAt = useRef<number | null>(null);
  const stopPreview = useRef<() => void>(() => {});
  const want = useRef(false);
  const reloading = useRef(false);
  const start = useRef<(() => void) | null>(null);
  const refreshed = useRef(false);
  const resumeAt = useRef(0);
  const lastProgress = useRef(0);
  const [levels, setLevels] = useState<QualityLevel[]>([]);
  const [selected, setSelected] = useState(-1);
  const [current, setCurrent] = useState(-1);
  const choose = useRef<(index: number) => void>(() => {});
  const [audioList, setAudioList] = useState<PlayerTrack[]>([]);
  const [audioSel, setAudioSel] = useState(-1);
  const [subList, setSubList] = useState<PlayerTrack[]>([]);
  const [subSel, setSubSel] = useState(-1);
  const chooseAudio = useRef<(index: number) => void>(() => {});
  const chooseSubs = useRef<(index: number) => void>(() => {});
  const startedRef = useRef(started);
  startedRef.current = started;
  // A preview becoming real playback: drop its buffer so the chosen level or ABR takes over.
  const commit = useRef<() => void>(() => {});
  const opts = useRef({ loader, refresh, abr, qualityKey, startAt, audioLanguage, subtitleLanguage, volumeKey, trackKey });
  opts.current = { loader, refresh, abr, qualityKey, startAt, audioLanguage, subtitleLanguage, volumeKey, trackKey };
  // Loads the playlists again at the playhead when they hold the old token.
  const renew = useRef<() => void>(() => {});
  useRefreshBeforeExpiry(expires, refresh);
  const granted = useRef(expires);
  useEffect(() => {
    const before = granted.current;
    granted.current = expires;
    if (expires && before && expires > before) renew.current();
  }, [expires]);

  // A new source starts fresh at its resume point.
  const prevSrc = useRef(src);
  useEffect(() => {
    resumeAt.current = opts.current.startAt ?? 0;
    if (prevSrc.current !== src) {
      prevSrc.current = src;
      refreshed.current = false;
      reloading.current = false;
      setStarted(false);
      setError(undefined);
    }
  }, [src]);

  // Accept an updated resume point before playback starts.
  useEffect(() => {
    if (!started && !armed) resumeAt.current = startAt ?? 0;
  }, [startAt, started, armed]);

  useEffect(() => {
    if (!el || !src || !armed) return;
    let dead = false;
    let cancelled = false;
    const effectCtrl = new AbortController();
    let destroy = () => {};
    let failures = 0;
    let native = false;
    setError(undefined);
    setLevels([]);
    setSelected(-1);
    setCurrent(-1);
    setAudioList([]);
    setAudioSel(-1);
    setSubList([]);
    setSubSel(-1);
    choose.current = () => {};
    chooseAudio.current = () => {};
    chooseSubs.current = () => {};
    commit.current = () => {};
    renew.current = () => {};
    const reload = () => {
      if (dead) return;
      if (previewAt.current !== null) return stopPreview.current();
      resumeAt.current = el.currentTime || 0;
      reloading.current = true;
      dead = true;
      destroy();
      setSession((s) => s + 1);
    };
    setStatus(want.current ? "loading" : startedRef.current ? "paused" : "idle");
    const fail = (e: PlaybackError) => {
      if (dead) return;
      const again = opts.current.refresh;
      if (refreshable(e) && again && !refreshed.current) {
        refreshed.current = true;
        resumeAt.current = el.currentTime || 0;
        if (previewAt.current !== null) previewAt.current = resumeAt.current || previewAt.current;
        reloading.current = true;
        dead = true;
        destroy();
        setStatus("loading");
        Promise.resolve()
          .then(again)
          .catch(() => {})
          .finally(() => {
            if (!cancelled) setSession((s) => s + 1);
          });
        return;
      }
      if (previewAt.current !== null) return stopPreview.current();
      if (e.kind === "network") corsHint();
      dead = true;
      reloading.current = false;
      destroy();
      want.current = false;
      setError(e);
      setStatus("error");
    };
    const onMediaError = () => native && fail(classifyMediaError(el.error));
    // A blocked autoplay leaves the play button; it never retries muted.
    const play = () =>
      el.play().catch((e: unknown) => {
        if (dead || (e as { name?: string } | null)?.name !== "NotAllowedError") return;
        want.current = false;
        setStatus((s) => (s === "error" ? s : startedRef.current ? "paused" : "idle"));
      });
    const prefs = () => readTrackPrefs(opts.current.trackKey);
    const wantedSubs = (tracks: readonly { lang?: string; language?: string; default?: boolean }[]) =>
      pickSubtitles(
        tracks.map((t) => ({ lang: t.lang || t.language, default: t.default })),
        prefs().subtitles,
        opts.current.subtitleLanguage,
      );
    el.addEventListener("error", onMediaError);
    import("hls.js").then(
      ({ default: Hls }) => {
        if (dead) return;
        if (Hls.isSupported()) {
          let loading = false;
          const conn = connection();
          const policy = conn?.saveData ? { ...opts.current.abr, preferHighRes: false } : opts.current.abr;
          const estimate = initialEstimate(policy, conn, measured);
          const hls = new Hls({
            ...hlsConfig,
            ...abrHlsConfig(policy, estimate),
            capLevelController: capController(Hls.DefaultConfig.capLevelController, policy),
            autoStartLoad: false,
            ...hlsLoading(() => opts.current.loader),
          });
          destroy = () => hls.destroy();
          // The player draws the cues of the chosen track ("hidden"), above its controls.
          hls.subtitleDisplay = false;
          const syncAudio = () => {
            setAudioList(asTracks(hls.audioTracks));
            setAudioSel(hls.audioTrack);
          };
          const syncSubs = () => {
            setSubList(asTracks(hls.subtitleTracks));
            setSubSel(hls.subtitleTrack);
          };
          hls.on(Hls.Events.AUDIO_TRACKS_UPDATED, () => {
            const i = pickTrack(hls.audioTracks, prefs().audio ?? opts.current.audioLanguage);
            if (i >= 0 && i !== hls.audioTrack) hls.audioTrack = i;
            syncAudio();
          });
          hls.on(Hls.Events.AUDIO_TRACK_SWITCHED, syncAudio);
          // A preview loads no subtitles; the commit applies the choice.
          const applySubs = () => {
            if (previewAt.current === null && hls.subtitleTracks.length) hls.subtitleTrack = wantedSubs(hls.subtitleTracks);
          };
          // hls.js selects its own default right after this event: choose after it.
          hls.on(Hls.Events.SUBTITLE_TRACKS_UPDATED, () => {
            syncSubs();
            queueMicrotask(() => {
              if (dead) return;
              applySubs();
              syncSubs();
            });
          });
          hls.on(Hls.Events.SUBTITLE_TRACK_SWITCH, syncSubs);
          chooseAudio.current = (i) => {
            hls.audioTrack = i;
          };
          chooseSubs.current = (i) => {
            hls.subtitleTrack = i;
            setSubSel(i);
          };
          hls.on(Hls.Events.ERROR, (_, d) => {
            const e = classifyHlsError(d);
            if (d.fatal || e.kind === "access" || e.kind === "not_found" || e.kind === "rate_limited") fail(e);
            else if (e.kind === "network" && ++failures >= NETWORK_FAILURES_BEFORE_ERROR) fail(e);
          });
          // A manual choice before loading applies at start.
          let locked = -1;
          const autoStart = () => {
            const box = el.getBoundingClientRect();
            const dpr = globalThis.devicePixelRatio || 1;
            const cap = capRung(hls.levels, box.width * dpr, box.height * dpr, policy);
            return startRung(hls.levels, hls.bandwidthEstimate || estimate, cap, conn);
          };
          // Flush everything buffered and reload at the playhead (-1: ABR's pick).
          let reseek = false;
          const flush = (level: number) => {
            reseek = true;
            hls.currentLevel = level;
          };
          // Browsers keep playing the GOP already decoding after a flush; seeking in place drops it.
          hls.on(Hls.Events.BUFFER_FLUSHED, () => {
            if (!reseek) return;
            reseek = false;
            // eslint-disable-next-line no-self-assign -- a seek in place is the point
            el.currentTime = el.currentTime;
          });
          choose.current = (i) => {
            locked = i;
            setSelected(i);
            if (!loading) return;
            // Auto hands back to ABR without a flush.
            if (i >= 0) flush(i);
            else hls.nextLevel = -1;
          };
          commit.current = () => {
            applySubs();
            if (!loading) return;
            flush(locked);
            if (locked < 0) hls.nextAutoLevel = autoStart();
          };
          hls.on(Hls.Events.LEVEL_SWITCHED, (_, d) => setCurrent(d.level));
          hls.on(Hls.Events.FRAG_LOADED, () => {
            failures = 0;
            lastProgress.current = Date.now();
            measured = hls.bandwidthEstimate;
          });
          // Media playlists are loaded once: their segment URLs keep the token they were signed with.
          const tokenInUrl = () => hls.levels.some((l) => /[?&]t=/.test(l.details?.fragments[0]?.url ?? ""));
          renew.current = () => {
            if (loading && tokenInUrl()) reload();
          };
          let parsed = false;
          start.current = () => {
            if (!parsed) return;
            if (!loading) {
              loading = true;
              const at = previewAt.current;
              if (at !== null) {
                hls.startLevel = 0;
                hls.startLoad(at);
              } else {
                hls.startLevel = locked >= 0 ? locked : autoStart();
                if (locked >= 0) hls.loadLevel = locked;
                hls.startLoad(resumeAt.current || -1);
              }
              resumeAt.current = 0;
            }
            void play();
          };
          hls.on(Hls.Events.MANIFEST_PARSED, () => {
            void otherLevels(hls.levels, hls.firstLevel).then((drop) => {
              if (dead) return;
              for (const i of drop) hls.removeLevel(i);
              parsed = true;
              const max = policy?.maxHeight ?? Infinity;
              const list = hls.levels
                .map((l, index) => ({ index, height: Math.min(l.width, l.height) || l.height, width: l.width, bitrate: l.bitrate, range: rangeOf(l) }))
                .filter((l) => l.height > 0 && l.height <= max);
              setLevels(list);
              // A remembered rung this video lacks (e.g. 2160p not yet encoded) plays Auto.
              const saved = storedQuality(opts.current.qualityKey);
              const match = typeof saved === "number" ? list.find((l) => l.height === saved) : undefined;
              if (match) choose.current(match.index);
              reloading.current = false;
              if (want.current) start.current?.();
            });
          });
          hls.loadSource(src);
          hls.attachMedia(el);
          return;
        }
        if (!el.canPlayType(HLS_TYPE)) return fail({ kind: "unsupported", code: "no-hls" });
        void probe(src, opts.current.loader, effectCtrl.signal).then((code) => {
          if (dead) return;
          if (code < 200 || code >= 400) return fail({ kind: statusKind(code), code: `probe/${code}`, status: code });
          native = true;
          renew.current = reload; // its playlists cannot be inspected
          const audioTracks = (el as { audioTracks?: NativeAudioTracks }).audioTracks;
          const syncTracks = () => {
            const a = audioTracks ? Array.from(audioTracks) : [];
            setAudioList(asTracks(a));
            setAudioSel(a.findIndex((t) => t.enabled));
            const t = subtitleTracks(el);
            setSubList(asTracks(t));
            setSubSel(t.findIndex((x) => x.mode !== "disabled"));
          };
          chooseAudio.current = (i) => {
            const t = audioTracks?.[i];
            if (t) t.enabled = true;
            syncTracks();
          };
          // Safari lists text tracks as it finds them: the wanted language applies until the viewer chooses.
          // It shows a playlist's default track by itself; remember which, before choosing.
          let chosen = false;
          const nativeDefaults = new Set<TextTrack>();
          const showSubs = (i: number) => {
            subtitleTracks(el).forEach((t, j) => (t.mode = j === i ? "hidden" : "disabled"));
            syncTracks();
          };
          chooseSubs.current = (i) => {
            chosen = true;
            showSubs(i);
          };
          const wantedNative = () => {
            if (chosen || previewAt.current !== null) return syncTracks();
            const tracks = subtitleTracks(el);
            for (const t of tracks) if (t.mode === "showing") nativeDefaults.add(t);
            showSubs(wantedSubs(tracks.map((t) => ({ lang: t.language, default: nativeDefaults.has(t) }))));
          };
          const seekTarget = previewAt.current !== null ? previewAt.current : resumeAt.current;
          resumeAt.current = 0;
          let metadataHandled = false;
          const firstTracks = () => {
            if (metadataHandled) return;
            metadataHandled = true;
            if (seekTarget > 0) el.currentTime = seekTarget;
            const a = audioTracks ? Array.from(audioTracks) : [];
            const i = pickTrack(asTracks(a), prefs().audio ?? opts.current.audioLanguage);
            if (i >= 0 && !a[i]!.enabled) a[i]!.enabled = true;
            wantedNative();
          };
          el.addEventListener("loadedmetadata", firstTracks, { once: true });
          el.textTracks.addEventListener?.("addtrack", wantedNative);
          audioTracks?.addEventListener("change", syncTracks);
          el.src = src;
          if (el.readyState >= 1) firstTracks();
          destroy = () => {
            el.removeEventListener("loadedmetadata", firstTracks);
            el.textTracks.removeEventListener?.("addtrack", wantedNative);
            audioTracks?.removeEventListener("change", syncTracks);
            el.removeAttribute("src");
            el.load();
          };
          commit.current = wantedNative;
          start.current = () => void play();
          reloading.current = false;
          if (want.current) start.current();
        });
      },
      () => fail({ kind: "unsupported", code: "hls.js" }),
    );
    return () => {
      dead = true;
      cancelled = true;
      effectCtrl.abort();
      renew.current = () => {};
      start.current = null;
      el.removeEventListener("error", onMediaError);
      destroy();
    };
  }, [el, src, armed, session]);

  // Media element state.
  useEffect(() => {
    if (!el) return;
    const set = (s: PlayerStatus) => () => setStatus((cur) => (cur === "error" ? cur : s));
    const handlers: Record<string, () => void> = {
      playing: () => {
        if (previewAt.current === null) setStarted(true);
        refreshed.current = false;
        lastProgress.current = Date.now();
        set("playing")();
      },
      pause: () => {
        if (!el.ended && !reloading.current) {
          want.current = false;
          set("paused")();
        }
      },
      waiting: () => want.current && set("buffering")(),
      ended: () => (previewAt.current !== null ? stopPreview.current() : set("ended")()),
      progress: () => (lastProgress.current = Date.now()),
      play: () => {
        reloading.current = false;
        want.current = true;
        lastProgress.current = Date.now();
      },
    };
    for (const [k, h] of Object.entries(handlers)) el.addEventListener(k, h);
    return () => {
      for (const [k, h] of Object.entries(handlers)) el.removeEventListener(k, h);
    };
  }, [el]);

  // Only the visible player plays.
  useEffect(() => {
    if (!active && el && !el.paused) el.pause();
    if (!active) want.current = false;
  }, [active, el]);

  // Stall watchdog: wanting playback, yet neither time nor bytes move.
  const statusRef = useRef(status);
  statusRef.current = status;
  const watching = status === "loading" || status === "buffering" || status === "playing";
  useEffect(() => {
    if (!watching || !el) return;
    let time = el.currentTime;
    lastProgress.current = Math.max(lastProgress.current, Date.now());
    const id = setInterval(() => {
      const currentStatus = statusRef.current;
      if (!want.current || (el.paused && currentStatus !== "loading" && currentStatus !== "buffering")) return;
      if (el.currentTime !== time) {
        time = el.currentTime;
        lastProgress.current = Date.now();
      } else if (Date.now() - lastProgress.current > stallTimeout) {
        if (previewAt.current !== null) return stopPreview.current();
        el.pause();
        want.current = false;
        setError({ kind: "stalled", code: "stall" });
        setStatus("error");
      }
    }, 1000);
    return () => clearInterval(id);
  }, [watching, el, stallTimeout]);

  const retry = useCallback(() => {
    reloading.current = false;
    want.current = true;
    refreshed.current = false;
    lastProgress.current = Date.now();
    setError(undefined);
    setStatus("loading");
    setArmed(true);
    setSession((s) => s + 1);
  }, []);

  // The viewer's volume and mute; a preview's mute is the player's, never stored.
  const restoreVolume = useCallback(() => {
    if (!el) return;
    const v = readVolume(opts.current.volumeKey);
    el.volume = v.volume;
    el.muted = v.muted;
  }, [el]);

  const unload = useCallback(() => {
    if (previewAt.current === null) return;
    previewAt.current = null;
    reloading.current = false;
    want.current = false;
    setPreviewing(false);
    setArmed(false); // the load effect's cleanup destroys hls and detaches the media
    setStatus("idle");
    if (el) {
      el.pause();
      restoreVolume();
    }
  }, [el, restoreVolume]);
  stopPreview.current = unload;

  const preview = useCallback(
    (at: number) => {
      // Not once playback was asked for: the preview would swallow its failures.
      if (!el || started || error || want.current || previewAt.current !== null) return;
      previewAt.current = Math.max(0, at);
      el.muted = true;
      want.current = true;
      lastProgress.current = Date.now();
      setPreviewing(true);
      setArmed(true);
      start.current?.();
    },
    [el, started, error],
  );

  const play = useCallback(() => {
    if (error) return retry();
    if (previewAt.current !== null) {
      // Committed: the preview's player becomes the real one, from the start (or the resume point).
      previewAt.current = null;
      setPreviewing(false);
      if (el) {
        restoreVolume();
        el.currentTime = opts.current.startAt ?? 0;
      }
      commit.current();
      setStarted(true);
    } else if (!startedRef.current) restoreVolume();
    want.current = true;
    lastProgress.current = Date.now();
    setStatus("loading");
    setArmed(true);
    start.current?.();
  }, [error, retry, el, restoreVolume]);

  const playRef = useRef(play);
  playRef.current = play;
  const auto = useRef(autoPlay);
  auto.current = autoPlay;
  useEffect(() => {
    if (el && src && auto.current) playRef.current();
  }, [el, src]);

  const levelsRef = useRef(levels);
  levelsRef.current = levels;
  const select = useCallback((index: number) => {
    choose.current(index);
    const h = levelsRef.current.find((l) => l.index === index)?.height;
    storeQuality(opts.current.qualityKey, index === -1 || !h ? "auto" : h);
  }, []);

  const audioRef = useRef(audioList);
  audioRef.current = audioList;
  const subsRef = useRef(subList);
  subsRef.current = subList;
  const selectAudio = useCallback((index: number) => {
    chooseAudio.current(index);
    const lang = audioRef.current[index]?.lang;
    if (lang) writeTrackPrefs(opts.current.trackKey, { audio: lang });
  }, []);
  const selectSubs = useCallback((index: number) => {
    chooseSubs.current(index);
    const lang = index < 0 ? "off" : subsRef.current[index]?.lang;
    if (lang) writeTrackPrefs(opts.current.trackKey, { subtitles: lang });
  }, []);

  return {
    ref: setEl,
    status,
    error,
    started,
    play,
    preview,
    unload,
    previewing,
    retry,
    quality: { levels, selected, current, select },
    audio: { list: audioList, selected: audioSel, select: selectAudio },
    subtitles: { list: subList, selected: subSel, select: selectSubs },
  };
}
