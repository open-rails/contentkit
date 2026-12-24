import type { ContentsClient } from "./contents.js";
import type { Content, Version } from "./generated/wire.js";

const time = (at: string | undefined) => Date.parse(at ?? "") || 0;

/** When a version opens (ms since the epoch): the later of its own date and its content's. */
export function opensAt(content: Partial<Pick<Content, "publish_at">>, version: Pick<Version, "publish_at">): number {
  return Math.max(time(content.publish_at), time(version.publish_at));
}

/** When the first of a content's published versions opens. */
export function contentOpensAt(content: Pick<Content, "publish_at"> & Partial<Pick<Content, "versions">>): number {
  const published = content.versions?.filter((version) => version.state === "published") ?? [];
  return published.length ? Math.min(...published.map((version) => opensAt(content, version))) : opensAt(content, {});
}

/** Opens a content with its earliest published version. saved is the one just published, as its write answered (a read may lag); the others keep their time. */
export async function publishEarliest(contents: Pick<ContentsClient, "get" | "publish" | "updateVersion">, id: string, saved: Pick<Version, "id" | "publish_at">): Promise<void> {
  const content = await contents.get(id);
  if (content.live) return;
  const now = Date.now();
  const others = content.versions.filter((v) => v.id !== saved.id && v.state === "published")
    .map((v) => ({ id: v.id, own: time(v.publish_at), opens: opensAt(content, v) }));
  // An undated version of a draft content has no date to keep: it opens with the content.
  const first = Math.min(time(saved.publish_at), ...others.filter((v) => content.state === "published" || v.own > now).map((v) => v.opens));
  for (const v of others) if (v.opens > Math.max(v.own, first, now)) await contents.updateVersion(v.id, { publish_at: new Date(v.opens).toISOString() });
  await contents.publish(content.id, first > now ? new Date(first).toISOString() : undefined);
}

/** Editor-only status of the accepted publication operation. Older responses
 * may omit it; reader availability is always the separate version.live value.
 */
export function publicationOf(version: Version): { state: string; scheduled_at?: string; error?: string } | undefined {
  return (version as Version & { publication?: { state: string; scheduled_at?: string; error?: string } }).publication;
}

export function publicationPhase(version: Version, now = Date.now()): "scheduled" | "pending" | "waiting" | "running" | "failed" | null {
  const publication = publicationOf(version);
  if (!publication || publication.state === "completed" || publication.state === "cancelled") return null;
  if (publication.state === "failed") return "failed";
  if (Date.parse(publication.scheduled_at ?? "") > now) return "scheduled";
  if (publication.state === "waiting" || publication.state === "running") return publication.state;
  return "pending";
}

/** A live edition can still have an unfinished replacement. Wait for due
 * accepted work, returning future schedules and durable failures to the caller.
 */
export function publicationPendingNow(content: Pick<Content, "live" | "state" | "publish_at" | "versions">, now = Date.now()): boolean {
  const versions = (content.versions ?? []).filter((version) => version.state === "published");
  if (versions.some((version) => publicationPhase(version, now) === "failed")) return false;
  return versions.some((version) => {
    const phase = publicationPhase(version, now);
    if (phase === "scheduled") return false;
    if (phase !== null) return true;
    if (publicationOf(version)) return false;
    return content.state === "published" && !version.live && opensAt(content, version) <= now;
  });
}

/** Observe only accepted editor work; a timestamp never changes local access. */
export function nextPublicationRefresh(content: (Pick<Content, "versions"> & Partial<Pick<Content, "state" | "publish_at">>) | null, now = Date.now()): number | null {
  const due = (content?.versions ?? []).flatMap((version) => {
    const phase = publicationPhase(version, now);
    const publication = publicationOf(version);
    if (!publication) {
      // Text-only catalogs use the existing publication worker without a
      // media-copy request. Their intended state still needs observation.
      if (content?.state !== "published" || version.state !== "published" || version.live) return [];
      const scheduled = opensAt(content, version);
      return [scheduled > now ? scheduled : now + 2000];
    }
    if (phase === null || phase === "failed") return [];
    return [phase === "scheduled" ? Date.parse(publication.scheduled_at ?? "") : now + 2000];
  });
  return due.length ? Math.min(...due) : null;
}
