import type { Content, Version } from "./generated/wire.js";
import { contentOpensAt, opensAt } from "./publication.js";

export type ContentStatus = "draft" | "scheduled" | "publishing" | "published";

/** An item's status as the manager names it. */
export function contentStatus(c: Content): ContentStatus {
  if (c.state === "draft") return "draft";
  if (!c.live) {
    // Unpublishing an item's only version leaves the item published with
    // nothing to put live; it is a draft, not a publication in progress.
    if (c.versions && !c.versions.some((v) => v.state === "published")) return "draft";
    return contentOpensAt(c) > Date.now() ? "scheduled" : "publishing";
  }
  return "published";
}

/** One version's status, whatever its siblings do. */
export function versionStatus(c: Pick<Content, "state" | "publish_at">, v: Version): ContentStatus {
  if (v.live) return "published";
  if (c.state !== "published" || v.state !== "published") return "draft";
  return opensAt(c, v) > Date.now() ? "scheduled" : "publishing";
}
