import { toContentKitError } from "../../client/errors.js";
import type { Translator } from "../../i18n/messages.js";

const WORDED = ["forbidden", "unauthorized", "not_found", "conflict", "comments_locked", "not_joinable"] as const;
const worded = (code: string): code is (typeof WORDED)[number] => (WORDED as readonly string[]).includes(code);

/** A content refusal or fault in words: the content wording for shared codes, else the code's. */
export function contentError(m: Translator, e: unknown): string {
  const err = toContentKitError(e);
  if (err.code === "rate_limited") return m.t("contentErrors.rate_limited", { seconds: err.retryAfter ?? 60 });
  if (worded(err.code)) return m.t(`contentErrors.${err.code}`);
  if (err.code === "moderation_rejected") return err.message ? m.t("comments.rejected", { reason: err.message }) : m.t("comments.rejectedNoReason");
  return m.error(err);
}

/** "3 minutes ago", in the UI's language. */
export function relativeTime(m: Translator, iso: string, now = Date.now()): string {
  const s = (Date.parse(iso) - now) / 1000;
  const a = Math.abs(s);
  if (a < 45) return m.t("time.justNow");
  const f = new Intl.RelativeTimeFormat(m.language, { numeric: "auto" });
  if (a < 2700) return f.format(Math.round(s / 60), "minute");
  if (a < 79200) return f.format(Math.round(s / 3600), "hour");
  if (a < 2246400) return f.format(Math.round(s / 86400), "day");
  if (a < 28512000) return f.format(Math.round(s / 2592000), "month");
  return f.format(Math.round(s / 31536000), "year");
}

export function formatDate(m: Translator, iso: string, time = true): string {
  return new Intl.DateTimeFormat(m.language, time ? { dateStyle: "medium", timeStyle: "short" } : { dateStyle: "medium" }).format(new Date(iso));
}
