import type {
  Content,
  ContentInput,
  ContentPatch,
  Creator,
  InlineImage,
  ManageCount,
  SegmentInput,
  Version,
  VersionInput,
} from "./generated/wire.js";
import { ContentKitError } from "./errors.js";
import type { Http } from "./http.js";
import { call, type RouteQuery } from "./route.js";
import { publicationPendingNow } from "./publication.js";

/** The URL scheme of an image reference in a content body. */
export const IMAGE_SCHEME = "contentkit:";

/**
 * The reference a body stores for one of its images, by name
 * ("contentkit:i-{uuid}"), where the image's URL would go: reads resolve it to
 * the image's current public file (`Content.images`).
 */
export const imageRef = (name: string) => IMAGE_SCHEME + name;

/** Matches every image reference; the name is group 1. */
export const imageRefs = () => /contentkit:(i-[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})/g;

/** Management filters; kind selects /manage/{kind}, otherwise /manage. */
export type ManageQuery = RouteQuery<"GET", "/manage"> & { kind?: string };

/** The /manage/{kind} filters a count takes. */
export type ManageCountQuery = RouteQuery<"GET", "/manage/{kind}/count"> & { kind: string };

/**
 * Content items: a viewer's reads, and the writes of their creators, their
 * owner group's editors and root:content:write holders.
 */
export class ContentsClient {
  constructor(private readonly http: Http) {}

  /**
   * The item as the caller sees it; text in language, else the site's first,
   * else any. version (an id or code, the page's ?v=) selects that edition's
   * text, cover and verdict when the caller sees it live or edits it, beside
   * every version; else the language's default (selected_version_id).
   */
  get(id: string, o: { language?: string; version?: string | null } = {}, signal?: AbortSignal): Promise<Content> {
    return call(this.http, "GET", "/contents/{id}", { params: { id }, query: { language: o.language, v: o.version ?? undefined }, signal });
  }
  /** A version by its id: its parent's detail with only this version (versions[0]); never falls back to a sibling. */
  getByVersion(version: string, language?: string, signal?: AbortSignal): Promise<Content> {
    return call(this.http, "GET", "/versions/{id}", { params: { id: version }, query: { language }, signal });
  }
  /** A version by its id, as getByVersion shows it. */
  async version(version: string, language?: string, signal?: AbortSignal): Promise<Version> {
    const v = (await this.getByVersion(version, language, signal)).versions[0];
    if (!v) throw new ContentKitError("not_found", `no version ${version}`);
    return v;
  }
  /** Items the caller manages, newest first: all for root:content:write holders, else theirs or an owner group's. Staff who may see hidden content also read items named by `ids`. */
  manage(q: ManageQuery = {}, signal?: AbortSignal): Promise<Content[]> {
    const { kind, ...query } = q;
    return kind
      ? call(this.http, "GET", "/manage/{kind}", { params: { kind }, query, signal })
      : call(this.http, "GET", "/manage", { query, signal });
  }
  /** How many items of a kind the caller manages under these filters: exact up to 10,000, then truncated. */
  manageCount(q: ManageCountQuery, signal?: AbortSignal): Promise<ManageCount> {
    const { kind, ...query } = q;
    return call(this.http, "GET", "/manage/{kind}/count", { params: { kind }, query, signal });
  }
  /** Creates a draft. */
  create(input: ContentInput): Promise<Content> {
    return this.write(call(this.http, "POST", "/contents", { body: input }));
  }
  update(id: string, patch: ContentPatch): Promise<Content> {
    return this.write(call(this.http, "PATCH", "/contents/{id}", { params: { id }, body: patch }));
  }
  setCreators(id: string, creators: Creator[]): Promise<Content> {
    return this.write(call(this.http, "PUT", "/contents/{id}/creators", { params: { id }, body: { creators } }));
  }
  /** Accepts durable publication now or at a future time. Check live/status for completion. */
  publish(id: string, at?: string): Promise<Content> {
    return this.write(call(this.http, "POST", "/contents/{id}/publish", { params: { id }, body: { publish_at: at } }));
  }
  /** Accepts publication once, then observes completion for up to waitMs.
   * A future schedule, failure or timeout returns the latest content. It never
   * resubmits publication while a server-owned operation is processing.
   */
  async publishWhenReady(id: string, at?: string, waitMs = 30_000): Promise<Content> {
    let content = await this.publish(id, at);
    if (at && Date.parse(at) > Date.now()) return content;
    const deadline = Date.now() + Math.max(0, waitMs);
    while (publicationPendingNow(content) && Date.now() < deadline) {
      await new Promise((resolve) => setTimeout(resolve, Math.min(1000, deadline - Date.now())));
      content = await this.write(this.get(id));
    }
    return content;
  }
  unpublish(id: string): Promise<Content> {
    return this.write(call(this.http, "POST", "/contents/{id}/unpublish", { params: { id } }));
  }
  restore(id: string): Promise<Content> {
    return this.write(call(this.http, "POST", "/contents/{id}/restore", { params: { id } }));
  }
  /** Selects a version's cover by the name ("i-{uuid}") of one of its cover uploads; null returns to its first. */
  setCover(version: string, image: string | null): Promise<Version> {
    return this.updateVersion(version, { cover: image ?? "" });
  }
  /**
   * A body image uploaded to a version (its private files): the reference to
   * store in that version's body and a URL that shows it to the editor now
   * (null while none exists).
   */
  inlineImage(version: string, image: string, signal?: AbortSignal): Promise<InlineImage> {
    return call(this.http, "POST", "/versions/{id}/images", { params: { id: version }, body: { image }, signal });
  }
  /** Adds a version after the others, a draft unless input.state says otherwise. */
  async addVersion(id: string, input: VersionInput): Promise<Version> {
    const emit = this.http.captureChanges();
    const out: Version = await call(this.http, "POST", "/contents/{id}/versions", { params: { id }, body: input });
    emit({ type: "content.changed", id });
    return out;
  }
  /** Edits a version by its id. */
  updateVersion(version: string, input: VersionInput): Promise<Version> {
    return this.writeVersion(version, call(this.http, "PATCH", "/versions/{id}", { params: { id: version }, body: input }), true);
  }
  /** Soft-deletes a version; deleting the final version also deletes its parent. */
  async removeVersion(version: string): Promise<void> {
    await this.writeVersion(version, call(this.http, "DELETE", "/versions/{id}", { params: { id: version } }));
  }
  /** Orders the versions: ids lists each version that is not deleted, first first. */
  orderVersions(id: string, ids: string[]): Promise<Content> {
    return this.write(call(this.http, "PUT", "/contents/{id}/versions/order", { params: { id }, body: { ids } }));
  }
  /** Replaces a version's chapter start markers in virtual manifest order and their schedules. */
  setSegments(version: string, segments: SegmentInput[]): Promise<Version> {
    return this.writeVersion(version, call(this.http, "PUT", "/versions/{id}/segments", { params: { id: version }, body: { segments } }), true);
  }

  private async write(p: Promise<Content>): Promise<Content> {
    const emit = this.http.captureChanges();
    const content = await p;
    emit({ type: "content.saved", content });
    return content;
  }

  /** carries: out is the written Version, reported with the change. */
  private async writeVersion<T>(version: string, p: Promise<T>, carries = false): Promise<T> {
    const emit = this.http.captureChanges();
    const out = await p;
    emit(carries ? { type: "version.changed", id: version, version: out as Version } : { type: "version.changed", id: version });
    return out;
  }
}
