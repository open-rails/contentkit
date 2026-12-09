import { useEffect, useLayoutEffect } from "react";

/** Browser `useLayoutEffect` with an SSR-safe fallback to `useEffect`. */
export const useIsomorphicLayoutEffect = typeof window === "undefined" ? useEffect : useLayoutEffect;
