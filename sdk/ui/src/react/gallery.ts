import { useCallback, useRef, useState, type KeyboardEvent, type MouseEvent, type PointerEvent } from "react";
import type { GalleryView } from "../client/gallery.js";

export { useRefreshBeforeExpiry } from "./refresh.js";
export {
  PLAYER_QUALITY_KEY,
  fetchPlaylist,
  hlsLoading,
  useHlsPlayer,
  type HlsPlayerOptions,
  type PlayerQuality,
  type PlayerStatus,
  type PlayerTracks,
  type QualityLevel,
  type UseHlsPlayer,
  type VideoRange,
} from "./hls-player.js";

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
