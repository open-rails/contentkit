import { useCallback, useContext, useEffect, useMemo, useSyncExternalStore } from "react";
import type { ContentKitClient } from "../client/client.js";
import type { ContentKitError } from "../client/errors.js";
import { ContentKitContext, useContentKitClient, useReadScope } from "./context.js";
import { resourcesFor, type Fetcher, type Page, type Resource, type ResourceStore, type Tag } from "./resources.js";

/** The client, its shared store, and the provider's viewer, language and sign-in. */
export function useContentScope(own?: ContentKitClient | null) {
  const ctx = useContext(ContentKitContext);
  const client = useContentKitClient(own);
  return { client, store: resourcesFor(client), scope: useReadScope(), viewer: ctx?.viewer, language: ctx?.language, onSignIn: ctx?.onSignIn };
}

const IDLE: Resource<never> = { data: undefined, loading: false, loaded: false };
const none = () => () => {};

/** A shared read: fetched once per key while shown; initial is shown (and seeds the store) until it loads. */
export function useResource<T>(
  store: ResourceStore | null,
  key: string | null,
  tag: Tag,
  fetcher: Fetcher<T>,
  o: { initial?: T; more?: (cursor: string | number, signal: AbortSignal) => Promise<Page<unknown>> } = {},
): Resource<T> & { reload: () => void } {
  const scope = useReadScope();
  // Each key owns its closure cell: switching this subscriber to another key
  // cannot redirect a binding still used by a different subscriber.
  const source = useMemo(() => ({ fetcher, more: o.more, initial: o.initial }),
    // Fetcher identity changes on ordinary renders; only a key change creates a cell.
    // eslint-disable-next-line react-hooks/exhaustive-deps
    [store, key]);
  useEffect(() => {
    source.fetcher = fetcher;
    source.more = o.more;
    source.initial = o.initial;
  });
  const subscribe = useCallback(
    (l: () => void) => (key && store ? store.subscribe(key, { ...tag, readScope: scope }, l) : none()),
    // The tag is part of the key.
    // eslint-disable-next-line react-hooks/exhaustive-deps
    [store, key, scope],
  );
  const snapshot = useCallback(() => (key && store ? store.snapshot<T>(key) : IDLE), [store, key]);
  const entry = useSyncExternalStore(subscribe, snapshot, snapshot);
  useEffect(() => {
    if (!key || !store) return;
    const unbind = store.bind(key, (s) => source.fetcher(s), source.more && ((c, s) => source.more!(c, s)));
    if (source.initial !== undefined && !store.snapshot(key).loaded && !store.snapshot(key).loading) store.set(key, source.initial);
    else store.load(key);
    return unbind;
  }, [store, key, source]);
  const reload = useCallback(() => key && store?.load(key, true), [store, key]);
  if (!entry.loaded && o.initial !== undefined) return { ...entry, data: o.initial, reload };
  return { ...entry, reload };
}

/** A shared list, a page at a time. */
export interface UseList<T, M = unknown> {
  items: T[];
  /** The first page is loading (also on reload). */
  loading: boolean;
  loadingMore: boolean;
  error?: ContentKitError;
  hasMore: boolean;
  loadMore: () => Promise<void>;
  reload: () => void;
  metadata?: M;
}

export type PageFetcher<T, M = unknown> = (cursor: string | number | undefined, signal: AbortSignal) => Promise<Page<T, M>>;

// The items of a list not loaded: one array, so effects keyed on items don't run every render.
const NO_ITEMS: never[] = [];

export function useList<T extends { id: string }, M = unknown>(store: ResourceStore, key: string | null, tag: Tag, page: PageFetcher<T, M>): UseList<T, M> {
  const r = useResource<Page<T, M>>(store, key, tag, (s) => page(undefined, s), { more: (c, s) => page(c, s) });
  const loadMore = useCallback(() => (key ? store.loadMore(key) : Promise.resolve()), [store, key]);
  return {
    items: r.data?.items ?? NO_ITEMS,
    loading: r.loading || (!!key && !r.loaded),
    loadingMore: !!r.loadingMore,
    error: r.error,
    hasMore: r.data ? r.data.next !== null : false,
    loadMore,
    reload: r.reload,
    metadata: r.data?.metadata,
  };
}

/** A limit/offset list as pages: a full page means more may follow. */
export function offsetPages<T>(limit: number, list: (q: { limit: number; offset: number }, signal: AbortSignal) => Promise<T[]>): PageFetcher<T> {
  return async (cursor, signal) => {
    const offset = typeof cursor === "number" ? cursor : 0;
    const items = await list({ limit, offset }, signal);
    return { items, next: items.length < limit ? null : offset + limit };
  };
}

/** A stable store key. */
export const keyOf = (...parts: unknown[]) => JSON.stringify(parts);

/** One numbered page of a list. */
export interface UsePaged<T> {
  items: T[];
  loading: boolean;
  error?: ContentKitError;
  /** Another page follows. */
  hasNext: boolean;
  reload: () => void;
}

/** Page `page` (from 1) of a limit/offset list: one read of limit + 1 tells whether another follows. */
export function usePaged<T extends { id: string }>(
  store: ResourceStore,
  key: string | null,
  tag: Tag,
  page: number,
  limit: number,
  list: (q: { limit: number; offset: number }, signal: AbortSignal) => Promise<T[]>,
): UsePaged<T> {
  const offset = (Math.max(1, page) - 1) * limit;
  const r = useResource<Page<T>>(store, key === null ? null : `${key}#${offset}`, tag, async (signal) => {
    const items = await list({ limit: limit + 1, offset }, signal);
    if (items.length > limit) return { items: items.slice(0, limit), next: offset + limit };
    // Some endpoints cap limit (e.g. 100), so asking for limit + 1 returns at most limit rows.
    // When a full page comes back, probe one row past the page to tell whether another follows.
    if (items.length === limit && limit >= 100) {
      const peek = await list({ limit: 1, offset: offset + limit }, signal);
      return { items, next: peek.length > 0 ? offset + limit : null };
    }
    return { items, next: null };
  });
  return { items: r.data?.items ?? NO_ITEMS, loading: r.loading || (!!key && !r.loaded), error: r.error, hasNext: r.data ? r.data.next !== null : false, reload: r.reload };
}
