import { useSyncExternalStore } from "react";

/** Background reads are worth making: the tab is visible and the browser online. */
export function pageActive(): boolean {
  const visible = typeof document === "undefined" || document.visibilityState !== "hidden";
  return visible && (typeof navigator === "undefined" || navigator.onLine !== false);
}

/** Calls listener when the tab shows or hides, or the browser goes on- or offline. */
export function onPageActive(listener: () => void): () => void {
  if (typeof addEventListener !== "function") return () => {};
  document.addEventListener("visibilitychange", listener);
  addEventListener("online", listener);
  addEventListener("offline", listener);
  return () => {
    document.removeEventListener("visibilitychange", listener);
    removeEventListener("online", listener);
    removeEventListener("offline", listener);
  };
}

/** pageActive() as React state. */
export function usePageActive(): boolean {
  return useSyncExternalStore(onPageActive, pageActive, () => true);
}
