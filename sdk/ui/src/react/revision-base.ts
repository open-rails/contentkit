import { useEffect, useRef } from "react";
import type { ContentKitClient } from "../client/client.js";
import type { ContentKitChange } from "../client/http.js";

/** A record an editor saves with a revision. */
export interface RevisionTarget {
  kind: "entity" | "version";
  id: string;
}

/**
 * The revision an editor's edits were made against, to send with its save:
 * a stale one is 409 conflict. It follows the record while the draft is
 * clean. While dirty, only a write of this tab's applied directly on it moves
 * it, never another session's change.
 */
export function useRevisionBase(client: ContentKitClient, target: RevisionTarget | undefined, revision: number | undefined, dirty: boolean) {
  const base = useRef(revision);
  const of = useRef(target?.id);
  const kind = target?.kind, id = target?.id;
  useEffect(() => {
    if (of.current !== id || !dirty) {
      of.current = id;
      base.current = revision;
    }
  }, [id, revision, dirty]);
  useEffect(() => client.subscribe((change) => {
    const saved = written(change, kind);
    if (saved?.revision !== undefined && saved.id === id && base.current !== undefined && saved.revision === base.current + 1) base.current = saved.revision;
  }), [client, kind, id]);
  return base;
}

function written(change: ContentKitChange, kind?: RevisionTarget["kind"]): { id: string; revision?: number } | undefined {
  if (kind === "entity" && change.type === "entities.changed") return change.entity;
  if (kind === "version" && change.type === "version.changed") return change.version;
  return undefined;
}
