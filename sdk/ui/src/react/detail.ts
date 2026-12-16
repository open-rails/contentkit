import { useMemo } from "react";
import type { ContentKitClient } from "../client/client.js";
import type { ContentKitError } from "../client/errors.js";
import type { Content, Decision, Version } from "../client/generated/wire.js";
import { parseVersionCode } from "../urls/index.js";
import { useRawVersionParam, useVersionParam } from "./location.js";
import { keyOf, useContentScope, useResource } from "./use-resource.js";

/** A content's live versions, first first. */
export function liveVersions(c: Content | null | undefined): Version[] {
  return (c?.versions ?? []).filter((v) => v.live).sort((a, b) => a.position - b.position);
}

/**
 * The version a reader of language opens by default: the first live one by
 * position serving it, else the first live one. The server picks cards'
 * versions, covers and meta by the same rule. An explicit single-version
 * response preserves the server's selection, including an authorized draft.
 */
export function defaultVersion(c: Content | null | undefined, language?: string): Version | null {
  if (c?.versions.length === 1 && c.versions[0]!.id === c.selected_version_id) return c.versions[0]!;
  return editionOf(liveVersions(c), language);
}

/** defaultVersion among versions: the first by position serving language, else the first. */
export function editionOf(versions: readonly Version[], language?: string): Version | null {
  const sorted = [...versions].sort((a, b) => a.position - b.position);
  return (language ? sorted.find((v) => v.languages.includes(language)) : undefined) ?? sorted[0] ?? null;
}

/** The version selected names: its code (any spelling, the page's ?v=) or its id; undefined when none. */
export function findVersion(versions: readonly Version[], selected: string | null | undefined): Version | undefined {
  if (!selected) return undefined;
  const code = parseVersionCode(selected);
  return versions.find((v) => v.id === selected) ?? (code ? versions.find((v) => v.code === code) : undefined);
}

/**
 * Reports whether an explicitly requested version (code or id) failed to match
 * the resolved version once content has loaded.
 */
export function isVersionFallback(content: Content | null | undefined, version: Version | null, requested: string | null | undefined): boolean {
  const wanted = requested?.trim();
  if (!content || !wanted) return false;
  return !version || !findVersion([version], wanted);
}

export interface UseContentDetail {
  content: Content | null;
  /** Live versions, first first. */
  versions: Version[];
  /** The version shown: the one asked for (?v=) when the reader sees it live or edits it, else the language's default. */
  version: Version | null;
  /** The version explicitly requested via options.version or raw ?v= (even if invalid); null when omitted. */
  requestedVersion: string | null;
  /** True once content has loaded when an explicit requestedVersion did not match the shown version. */
  versionFallback: boolean;
  /** The shown version's access decision: allowed, what is sold, previews. */
  decision: Decision | null;
  /** Every language a live version serves, in version order. */
  languages: string[];
  loading: boolean;
  error?: ContentKitError;
  reload: () => void;
}

export interface ContentDetailOptions {
  language?: string;
  /** The version to show, by code or id; default the page's ?v=. Unknown or not live: the language's default. */
  version?: string | null;
  /** The page's location for its ?v=; default window.location. */
  location?: string;
  client?: ContentKitClient;
}

/**
 * A content page's data in one read: text in the reader's language, live
 * versions with their segments and access decisions, groups, attributes and
 * the version to show, whose text, cover and verdict the item carries.
 */
export function useContentDetail(id: string | null | undefined, o: ContentDetailOptions = {}): UseContentDetail {
  const { client, store, scope, language: provided } = useContentScope(o.client);
  const language = o.language ?? provided;
  const [param] = useVersionParam({ location: o.location });
  const rawParam = useRawVersionParam({ location: o.location });
  const requestedVersion = (o.version === undefined ? rawParam : o.version?.trim() || null) || null;
  const selected = (o.version === undefined ? param : requestedVersion) || null;
  const key = id ? keyOf("content-detail", scope, id, language, selected) : null;
  const r = useResource<Content>(store, key, { type: "content-detail", id: id ?? undefined }, (s) => client.contents.get(id!, { language, version: selected }, s));
  const content = r.data ?? null;
  const versions = useMemo(() => liveVersions(content), [content]);
  const { loading, loaded, error, reload } = r;
  return useMemo(() => {
    const version = content?.versions.find((v) => v.id === content.selected_version_id) ?? defaultVersion(content, language);
    return {
      content,
      versions,
      version,
      requestedVersion,
      versionFallback: isVersionFallback(content, version, requestedVersion),
      decision: version?.decision ?? content?.decision ?? null,
      languages: [...new Set(versions.flatMap((v) => v.languages))],
      loading: !!key && (loading || !loaded),
      error,
      reload,
    };
  }, [content, versions, language, requestedVersion, key, loading, loaded, error, reload]);
}
