import type { FileDownload, PageNotices, Pending, ReaderMeta, ReaderPlan } from "./generated/wire.js";
import type { Http } from "./http.js";
import { call, routeURL } from "./route.js";

/** A version's answer while it is prepared (202). */
export const isPending = (x: unknown): x is Pending => !!x && typeof x === "object" && "status" in x && !("pages" in x) && !("url" in x);

/** Content versions, each named by its own id: page notices, reader plans, reader metadata and downloads. */
export class VersionsClient {
  constructor(private readonly http: Http) {}

  /** Editors: undismissed notes about automatic page changes (removed or reordered pages). */
  pageNotices(version: string, signal?: AbortSignal): Promise<PageNotices> {
    return call(this.http, "GET", "/versions/{id}/page-notices", { params: { id: version }, signal });
  }
  /** Editors: hides a page notice. */
  dismissPageNotice(version: string, notice: string): Promise<void> {
    return call(this.http, "POST", "/versions/{id}/page-notices/{notice}/dismiss", { params: { id: version, notice } });
  }
  /** Editors: puts a removed-pages notice's pages back where they were. */
  async restorePageNotice(version: string, notice: string): Promise<PageNotices> {
    const emit = this.http.captureChanges();
    const next: PageNotices = await call(this.http, "POST", "/versions/{id}/page-notices/{notice}/restore", { params: { id: version, notice } });
    emit({ type: "version.changed", id: version });
    emit({ type: "reader.changed", version });
    return next;
  }
  /**
   * The reader plan of the version content (its id or code) opens for this
   * viewer, as contents.get with the same version (an id or code, the page's
   * ?v=) and language selects it, with the signed read of its first page
   * window (read); Pending while that version has no current publication.
   */
  reader(content: string, o: { version?: string | null; language?: string } = {}, signal?: AbortSignal): Promise<ReaderPlan | Pending> {
    return call(this.http, "GET", "/contents/{id}/reader", { params: { id: content }, query: { v: o.version ?? undefined, language: o.language }, signal });
  }
  /** The reader plan of a version by its id; Pending while it has no current publication. */
  plan(version: string, signal?: AbortSignal): Promise<ReaderPlan | Pending> {
    return call(this.http, "GET", "/versions/{id}/reader", { params: { id: version }, signal });
  }
  /** Editors: replaces the version's reader metadata (anchors, audio cues, defaults). */
  async setReader(version: string, meta: ReaderMeta): Promise<void> {
    const emit = this.http.captureChanges();
    await call(this.http, "PUT", "/versions/{id}/reader", { params: { id: version }, body: meta });
    emit({ type: "reader.changed", version });
  }
  /**
   * Grants the version's download, what its kind serves (the original, a
   * rendition, its pages as a zip), charged to the viewer's download quota:
   * `url` (absolute) serves it as an attachment until `expires_at`. Pending
   * while it is prepared (ask again).
   */
  async download(version: string, signal?: AbortSignal): Promise<FileDownload | Pending> {
    const url = routeURL(this.http, "GET", "/versions/{id}/download", { params: { id: version } });
    const out = await this.http.request<FileDownload | Pending>(url, { signal });
    if (isPending(out)) return out;
    // A ZIP URL is the archive route's, relative to this one.
    const base = new URL(url, globalThis.location?.href ?? "http://localhost/");
    return { ...out, url: new URL(out.url, base).toString() };
  }
}
