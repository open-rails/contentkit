import { useCallback, useMemo } from "react";
import type { ContentKitClient } from "../client/client.js";
import type { ContentKitError } from "../client/errors.js";
import type { KeyLabel, Product, ProductPage } from "../client/generated/wire.js";
import { keyOf, useContentScope, useResource } from "./use-resource.js";

export interface UseVersionProducts {
  /** The products whose keys include the version's. */
  products: Product[];
  loading: boolean;
  /** forbidden or not_configured when the caller or the site has no product editing. */
  error?: ContentKitError;
  add: (product: string) => Promise<void>;
  remove: (product: string) => Promise<void>;
}

/** The billing products selling a version (root:products:write), and adding it to one or taking it out. */
export function useVersionProducts(version: string | null | undefined, o: { client?: ContentKitClient } = {}): UseVersionProducts {
  const { client, store, scope } = useContentScope(o.client);
  const key = version ? keyOf("version-products", scope, version) : null;
  const r = useResource<ProductPage>(store, key, { type: "version-products", id: version ?? undefined }, (signal) => client.products.list({ version: version! }, signal));
  const current = r.data;
  const add = useCallback(async (product: string) => {
    if (!version || !key) return;
    const p = await client.products.add(version, product);
    store.set(key, { data: [p, ...(current?.data ?? []).filter((x) => x.id !== p.id)] });
  }, [client, version, key, store, current]);
  const remove = useCallback(async (product: string) => {
    if (!version || !key) return;
    await client.products.remove(version, product);
    store.set(key, { data: (current?.data ?? []).filter((x) => x.id !== product) });
  }, [client, version, key, store, current]);
  return { products: current?.data ?? [], loading: !!key && (r.loading || !r.loaded), error: r.error, add, remove };
}

/** Every live product, newest first, for choosing one to add to (the first 100). */
export function useProducts(o: { client?: ContentKitClient; enabled?: boolean } = {}): { products: Product[]; loading: boolean; error?: ContentKitError } {
  const { client, store, scope } = useContentScope(o.client);
  const key = o.enabled === false ? null : keyOf("products", scope);
  const r = useResource<ProductPage>(store, key, { type: "products" }, (signal) => client.products.list({}, signal));
  return { products: useMemo(() => (r.data?.data ?? []).filter((p) => !p.archived), [r.data]), loading: !!key && (r.loading || !r.loaded), error: r.error };
}

/** Labels of entitlement keys by key (GET /v1/entitlements); a key not yet named, or not named at all, is absent. */
export function useKeyLabels(keys: readonly string[], o: { client?: ContentKitClient; language?: string } = {}): { labels: Readonly<Record<string, KeyLabel>>; loading: boolean } {
  const { client, store, scope, language } = useContentScope(o.client);
  const lang = o.language ?? language;
  const unique = useMemo(() => [...new Set(keys)].sort().slice(0, 100), [keys]);
  const key = unique.length ? keyOf("key-labels", scope, lang, ...unique) : null;
  const r = useResource<KeyLabel[]>(store, key, { type: "key-labels", language: lang }, (signal) => client.products.labels({ keys: unique, language: lang }, signal));
  const labels = useMemo(() => Object.fromEntries((r.data ?? []).map((l) => [l.key, l])), [r.data]);
  return { labels, loading: !!key && (r.loading || !r.loaded) };
}
