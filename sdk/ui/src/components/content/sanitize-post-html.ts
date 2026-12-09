import DOMPurify, { type Config, type WindowLike } from "dompurify";

const POST_HTML_CONFIG: Config = {
  USE_PROFILES: { html: true },
  ADD_ATTR: ["target", "rel"],
  FORBID_TAGS: ["style"],
};

/**
 * Sanitize post body HTML on the client with DOMPurify as defense-in-depth
 * alongside server-side sanitization. Strips executable markup (`<script>`,
 * inline event handlers, `javascript:` URLs) and `<style>` tags while
 * preserving standard rich-text post markup.
 *
 * SSR-safe: when no DOM `window` is available, fails closed and returns `""`
 * instead of throwing or emitting unsanitized HTML.
 */
export function sanitizePostHtml(html: string): string {
  if (!html) return "";
  if (typeof window === "undefined") return "";
  const purify = DOMPurify.isSupported ? DOMPurify : DOMPurify(window as unknown as WindowLike);
  if (!purify?.isSupported || typeof purify.sanitize !== "function") return "";
  return purify.sanitize(html, POST_HTML_CONFIG);
}
