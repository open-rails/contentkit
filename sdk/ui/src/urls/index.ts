// ContentKit content URLs: /{lang}/{route}/{CODE}[/{slug}][?v={version}]. Every
// page is under its language, the default included; the code is the only part
// of the path the server reads, the slug is decoration, and ?v= selects a
// version. Mirrors Go's contenturl (the two share contenturl/testdata/vectors.json).

export const CODE_LENGTH = 9;

/** Crockford base32: digits and uppercase letters without I, L, O, U. */
export const CODE_ALPHABET = "0123456789ABCDEFGHJKMNPQRSTVWXYZ";

function parseCrockford(input: string, length: number): string | null {
  let out = "";
  for (const ch of input) {
    if (ch === "-") continue;
    if (ch.length !== 1 || ch.charCodeAt(0) > 0x7f) return null;
    let c = ch.toUpperCase();
    if (c === "O") c = "0";
    else if (c === "I" || c === "L") c = "1";
    if (!CODE_ALPHABET.includes(c) || out.length === length) return null;
    out += c;
  }
  if (out.length !== length || !/[A-Z]/.test(out)) return null;
  return out;
}

/**
 * Reads a code with Crockford's decoding rules (any case, O as 0, I and L as 1,
 * hyphens ignored) and returns its canonical form, or null when the input is
 * not a code. An all-digit result is never a code (it reads as a legacy id).
 */
export function parseCode(input: string): string | null {
  return parseCrockford(input, CODE_LENGTH);
}

/** The query parameter that selects a version on its content's page. */
export const VERSION_PARAM = "v";

export const VERSION_CODE_LENGTH = 4;

/** Reads a version code (four characters, parseCode's rules); null when the input is not one. */
export function parseVersionCode(input: string): string | null {
  return parseCrockford(input, VERSION_CODE_LENGTH);
}

/** The version code a location's (or search string's) ?v= names; null when it names none. */
export function versionParam(location: string | URLSearchParams): string | null {
  const v = (typeof location === "string" ? searchOf(location) : location).get(VERSION_PARAM);
  return v === null ? null : parseVersionCode(v);
}

/** The raw non-empty ?v= value (even when not a canonical version code); null when omitted or blank. */
export function rawVersionParam(location: string | URLSearchParams): string | null {
  const v = (typeof location === "string" ? searchOf(location) : location).get(VERSION_PARAM)?.trim();
  return v ? v : null;
}

function searchOf(location: string): URLSearchParams {
  const noHash = location.split("#", 1)[0]!;
  const q = noHash.indexOf("?");
  return new URLSearchParams(q < 0 ? "" : noHash.slice(q + 1));
}

/** location with ?v= set to code, or removed for null; its other parameters and hash stay. */
export function withVersion(location: string, code: string | null): string {
  const hashAt = location.indexOf("#");
  const hash = hashAt < 0 ? "" : location.slice(hashAt);
  const rest = hashAt < 0 ? location : location.slice(0, hashAt);
  const q = rest.indexOf("?");
  const params = new URLSearchParams(q < 0 ? "" : rest.slice(q + 1));
  if (code === null) params.delete(VERSION_PARAM);
  else params.set(VERSION_PARAM, code);
  const search = params.toString();
  return (q < 0 ? rest : rest.slice(0, q)) + (search ? `?${search}` : "") + hash;
}

/** Reports whether input is a code in canonical form. */
export function isCode(input: string): boolean {
  return parseCode(input) === input;
}

/** A resolved content link, as ContentKit and host APIs return it. */
export interface ContentLink {
  content_kind: string;
  code: string;
  slug: string;
  /** Localized slugs keyed by language; the default slug applies otherwise. */
  slugs?: Record<string, string>;
}

/** The slug for language, falling back to the default slug. */
export function slugFor(link: Pick<ContentLink, "slug" | "slugs">, language = ""): string {
  return (language && link.slugs?.[language]) || link.slug;
}

export type QueryInit = string | URLSearchParams | Record<string, string | number | boolean | null | undefined>;

export interface PathOptions {
  /** The page's language; ContentURLs use the site's default when unset. */
  language?: string;
  /** Query string for sub-pages, e.g. { p: 12 }. Null and undefined values are dropped. */
  query?: QueryInit;
  /** A version code (Version.code): ?v= selects that version on the page. */
  version?: string | null;
}

function queryString(query: QueryInit | undefined, version?: string | null): string {
  let params: URLSearchParams;
  if (query === undefined) {
    params = new URLSearchParams();
  } else if (typeof query === "string" || query instanceof URLSearchParams) {
    params = new URLSearchParams(query);
  } else {
    params = new URLSearchParams();
    for (const [k, v] of Object.entries(query)) {
      if (v !== null && v !== undefined) params.append(k, String(v));
    }
  }
  if (version) params.set(VERSION_PARAM, version);
  const s = params.toString();
  return s ? `?${s}` : "";
}

/**
 * The language of a page asked for in language on a site of languages, its
 * default first: language, else the default. Every content page is under its
 * language. Mirrors Go's contenturl.Prefix.
 */
export function languagePrefix(languages: readonly string[], language = ""): string {
  return language || languages[0] || "";
}

/** Joins /{language}/{route}/{code}[/{slug}][?query]; slug is the "/"-joined decorative path. ContentURLs.path() picks the language. */
export function contentPath(route: string, code: string, slug = "", options: PathOptions = {}): string {
  const prefix = options.language ? `/${options.language}` : "";
  return `${prefix}/${route}/${code}${slug ? `/${slug}` : ""}${queryString(options.query, options.version)}`;
}

export interface ContentURLConfig {
  /** Content kind -> the host's route segment ({ video: "watch", gallery: "g" }). */
  routes: Record<string, string>;
  /**
   * The site's languages, its default first (the content model's). Required:
   * every content path starts with one; an unprefixed location is not canonical.
   */
  languages: string[];
  /** The site's origin ("https://example.com") for absolute URLs (canonical links, og:url). */
  origin?: string;
}

export interface ParsedContentPath {
  /** "" when unprefixed. */
  language: string;
  route: string;
  /** Canonical form. */
  code: string;
  rawCode: string;
  /** As written; "" when absent. */
  slug: string;
}

export interface CanonicalResult {
  /** The canonical path. */
  path: string;
  /** path plus the location's query. */
  location: string;
  /** The location's path is not canonical: replace it with location. */
  redirect: boolean;
}

export interface CanonicalOptions {
  /** The language an unprefixed location redirects to (the reader's); default the site's default. */
  language?: string;
}

export interface HreflangOptions {
  /** Languages the content exists in; default every configured language. */
  languages?: readonly string[];
  /** The language x-default points at, listed or not; default the site's default language. */
  defaultLanguage?: string;
  /** The origin for absolute URLs; default the configured one (throws without either). */
  origin?: string;
}

export interface ContentURLs {
  /** The configured language segments. */
  readonly languages: readonly string[];
  /** The configured origin, without a trailing slash. */
  readonly origin?: string;
  /** link's page in a language (the default when unset), with ?v= for a version; throws when its kind has no route. */
  path(link: ContentLink, options?: PathOptions): string;
  /** path() on the configured origin; throws without one. */
  url(link: ContentLink, options?: PathOptions): string;
  /** Splits a pathname; null when it is not a content path (or its code is invalid). */
  parse(pathname: string): ParsedContentPath | null;
  /**
   * Compares a location (pathname plus optional ?query and #hash) with link's
   * canonical path, for a client-side history.replaceState after the page's
   * data arrives; the query (?v= included) stays. null when the location is
   * not a content path or link's kind has no route.
   */
  canonical(location: string, link: ContentLink, options?: CanonicalOptions): CanonicalResult | null;
  /**
   * hreflang alternates: each language's absolute URL of link (its own
   * slug), plus x-default, the default language's. Never a version's: a
   * version's canonical URL is its language page.
   */
  hreflang(link: ContentLink, options?: HreflangOptions): Record<string, string>;
}

/** Query parameters that only track a visit: never part of a canonical URL. */
export const TRACKING_PARAMS = ["gclid", "gbraid", "wbraid", "dclid", "fbclid", "msclkid", "yclid", "twclid", "igshid", "mc_cid", "mc_eid", "_ga", "_gl"];

/**
 * href without tracking parameters (utm_* and TRACKING_PARAMS, plus drop),
 * its fragment or a trailing slash: the canonical URL of a page that is not
 * a content page.
 */
export function canonicalURL(href: string, options: { drop?: readonly string[] } = {}): string {
  const url = new URL(href);
  const drop = new Set([...TRACKING_PARAMS, ...(options.drop ?? [])]);
  for (const key of [...url.searchParams.keys()]) if (key.startsWith("utm_") || drop.has(key)) url.searchParams.delete(key);
  url.hash = "";
  if (url.pathname.length > 1 && url.pathname.endsWith("/")) url.pathname = url.pathname.replace(/\/+$/, "");
  return url.toString();
}

const SEGMENT = /^[a-z0-9][a-z0-9_-]*$/;

/** Builds the URL helpers for one host's routes. */
export function createContentURLs(config: ContentURLConfig): ContentURLs {
  const routes = { ...config.routes };
  const origin = config.origin?.replace(/\/+$/, "");
  if (origin !== undefined && !/^https?:\/\/[^/?#]+$/.test(origin)) throw new Error(`contentkit-ui/urls: origin ${JSON.stringify(config.origin)} is not an http(s) origin`);
  const languages = [...(config.languages ?? [])];
  const routeSet = new Set(Object.values(routes));
  if (routeSet.size === 0) throw new Error("contentkit-ui/urls: routes is empty");
  if (languages.length === 0) throw new Error("contentkit-ui/urls: languages is empty");
  for (const r of [...routeSet, ...languages]) {
    if (!SEGMENT.test(r)) throw new Error(`contentkit-ui/urls: ${JSON.stringify(r)} is not one lowercase path segment`);
  }
  for (const l of languages) {
    if (routeSet.has(l)) throw new Error(`contentkit-ui/urls: language ${JSON.stringify(l)} is also a route`);
  }

  const canonicalPath = (link: ContentLink, language: string): string | null => {
    const route = routes[link.content_kind];
    const lang = languagePrefix(languages, language);
    return route === undefined ? null : contentPath(route, link.code, slugFor(link, lang), { language: lang });
  };

  const parse = (pathname: string): ParsedContentPath | null => {
    if (!pathname.startsWith("/")) return null;
    let rest = pathname.slice(1);
    if (rest.endsWith("/")) rest = rest.slice(0, -1);
    let segs = rest.split("/");
    if (segs.some((s) => s === "")) return null;
    let language = "";
    if (segs.length > 2 && languages.includes(segs[0]!)) {
      language = segs[0]!;
      segs = segs.slice(1);
    }
    // A stray first segment before a known route (an unserved language) is dropped, so it redirects.
    if (!language && segs.length > 2 && !routeSet.has(segs[0]!) && routeSet.has(segs[1]!)) segs = segs.slice(1);
    if (segs.length < 2 || !routeSet.has(segs[0]!)) return null;
    const code = parseCode(segs[1]!);
    if (code === null) return null;
    // Decorative segments (an entity and a title); stale or extra ones redirect.
    return { language, route: segs[0]!, code, rawCode: segs[1]!, slug: segs.slice(2).join("/") };
  };

  const path = (link: ContentLink, options: PathOptions = {}): string => {
    const route = routes[link.content_kind];
    if (route === undefined) throw new Error(`contentkit-ui/urls: no route for kind ${JSON.stringify(link.content_kind)}`);
    const language = languagePrefix(languages, options.language);
    return contentPath(route, link.code, slugFor(link, language), { ...options, language });
  };

  return {
    languages,
    origin,
    path,
    url(link, options) {
      if (origin === undefined) throw new Error("contentkit-ui/urls: url() needs ContentURLConfig.origin");
      return origin + path(link, options);
    },
    parse,
    canonical(location, link, options = {}) {
      const noHash = location.split("#", 1)[0]!;
      const q = noHash.indexOf("?");
      const pathname = q < 0 ? noHash : noHash.slice(0, q);
      const search = q < 0 ? "" : noHash.slice(q + 1);
      const parsed = parse(pathname);
      if (parsed === null) return null;
      const language = parsed.language || (options.language && languages.includes(options.language) ? options.language : "");
      const path = canonicalPath(link, language);
      if (path === null) return null;
      return { path, location: search ? `${path}?${search}` : path, redirect: pathname !== path };
    },
    hreflang(link, options = {}) {
      const base = options.origin?.replace(/\/+$/, "") ?? origin;
      if (base === undefined) throw new Error("contentkit-ui/urls: hreflang() needs an origin");
      const out: Record<string, string> = {};
      const langs = (options.languages ?? languages).filter((l) => languages.includes(l));
      for (const language of langs) out[language] = base + path(link, { language });
      const def = options.defaultLanguage ?? languages[0];
      if (langs.length) out["x-default"] = base + path(link, { language: def });
      return out;
    },
  };
}
