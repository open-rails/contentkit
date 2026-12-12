import { useEffect } from "react";
import { expiryDelay } from "../client/playback.js";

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
