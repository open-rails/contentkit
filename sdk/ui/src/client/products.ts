import type { KeyLabel, Product, ProductPage } from "./generated/wire.js";
import type { Http } from "./http.js";
import { call } from "./route.js";

export interface ProductQuery {
  /** Only the products selling this version (its own key). */
  version?: string;
  cursor?: string;
  limit?: number;
}

export interface KeyLabelQuery {
  /** Entitlement keys, each named in order. */
  keys?: readonly string[];
  /** Version ids: each existing one is named after the keys, with its key. */
  versions?: readonly string[];
  language?: string;
}

/**
 * Billing products as content editing sees them (root:products:write), on a
 * site whose host passes Deps.Products (`kinds().products`): which sell a
 * version, adding a version to one or taking it out, and readable keys.
 */
export class ProductsClient {
  constructor(private readonly http: Http) {}

  /** Products newest first, archived ones included; `version` narrows them to those selling it. */
  list(q: ProductQuery = {}, signal?: AbortSignal): Promise<ProductPage> {
    return call(this.http, "GET", "/products", { query: q, signal });
  }
  /** Adds the version's key to the product; its holders open the version at once. */
  add(version: string, product: string): Promise<Product> {
    return call(this.http, "PUT", "/versions/{id}/products/{product}", { params: { id: version, product } });
  }
  /** Takes the version's key out of the product; its holders lose the version at once. */
  remove(version: string, product: string): Promise<void> {
    return call(this.http, "DELETE", "/versions/{id}/products/{product}", { params: { id: version, product } });
  }
  /** Names keys (a tier, a version's title, a channel's name) and versions' keys, at most 100 in all. */
  labels(q: KeyLabelQuery, signal?: AbortSignal): Promise<KeyLabel[]> {
    return call(this.http, "GET", "/entitlements", { query: { key: q.keys, version: q.versions, language: q.language }, signal });
  }
}
