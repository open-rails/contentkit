/**
 * Returns value when it is a safe navigation/media URL: a same-origin relative
 * path starting with `/` (never `//` or containing `\`), or an absolute `http:`
 * or `https:` URL (plus `blob:` when `allowBlob` is set for local editor
 * previews). Rejects control characters, surrounding whitespace, `javascript:`,
 * `data:`, `vbscript:`, protocol-relative URLs, and malformed values.
 */
export function safeUrl(value: string | null | undefined, options?: { allowBlob?: boolean }): string | undefined {
  if (typeof value !== "string" || !value || value.trim() !== value) return undefined;
  for (let i = 0; i < value.length; i++) {
    const code = value.charCodeAt(i);
    if (code < 32 || code === 127) return undefined;
  }
  if (value.startsWith("/")) {
    return !value.startsWith("//") && !value.includes("\\") ? value : undefined;
  }
  try {
    const parsed = new URL(value);
    if (parsed.protocol === "https:" || parsed.protocol === "http:") return value;
    if (options?.allowBlob && parsed.protocol === "blob:") return value;
    return undefined;
  } catch {
    return undefined;
  }
}

/** Whether a validated URL stays on the current origin (safe for SPA client-side navigate). */
export function isSameOriginUrl(url: string): boolean {
  if (url.startsWith("/") && !url.startsWith("//") && !url.includes("\\")) return true;
  if (typeof globalThis.location === "undefined") return false;
  try {
    return new URL(url).origin === globalThis.location.origin;
  } catch {
    return false;
  }
}
