import type { Attribute } from "./generated/wire.js";

/** How ContentKit compares names (contentkit_keyword_normalize): accents dropped, lowercase, single spaces. */
export function fold(s: string): string {
  return s.normalize("NFKD").replace(/[̀-ͯ]/g, "").normalize("NFC").toLowerCase().replace(/\s+/g, " ").trim();
}

/** The letter bucket a name lists under: its first letter a-z, else "#". */
export function letterOf(name: string): string {
  const c = fold(name).charAt(0);
  return c >= "a" && c <= "z" ? c : "#";
}

/** The letter buckets of a directory, in order. */
export const LETTERS: readonly string[] = [..."abcdefghijklmnopqrstuvwxyz", "#"];

/** The address name the server makes from a name; "" for letters it alone can fold. */
export function addressName(name: string): string {
  const plain = name.normalize("NFKD").replace(/[\p{Mn}'‘’ʼ]/gu, "");
  if (/[^ -~]/.test(plain)) return "";
  return plain.toLowerCase().replace(/[^a-z0-9]+/g, "-").replace(/^-|-$/g, "");
}

/** A slug from a name: lowercase words joined by dashes. */
export function slugify(name: string): string {
  return fold(name)
    .replace(/[\s/]+/g, "-")
    .replace(/[^\p{L}\p{N}-]+/gu, "")
    .replace(/-+/g, "-")
    .replace(/^-|-$/g, "")
    .slice(0, 200);
}

/** A datetime-local input's value for an instant, in local time ("" for none). */
export function toLocalInput(iso: string | null | undefined): string {
  if (!iso) return "";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return "";
  const p = (n: number) => String(n).padStart(2, "0");
  return `${d.getFullYear()}-${p(d.getMonth() + 1)}-${p(d.getDate())}T${p(d.getHours())}:${p(d.getMinutes())}`;
}

/** The instant a datetime-local input names, as RFC 3339; undefined when empty or invalid. */
export function fromLocalInput(value: string): string | undefined {
  if (!value) return undefined;
  const d = new Date(value);
  return Number.isNaN(d.getTime()) ? undefined : d.toISOString();
}

/** A go-live field's value: only a date still to come, since a past one publishes immediately. */
export function futurePublishInput(publishAt: string | null | undefined, live: boolean | undefined): string {
  return !live && publishAt && Date.parse(publishAt) > Date.now() ? toLocalInput(publishAt) : "";
}

/** The instant a go-live field names, only when it is still to come. */
export function parseFuturePublishAt(value: string): string | undefined {
  const at = fromLocalInput(value.trim());
  return at && Date.parse(at) > Date.now() ? at : undefined;
}

/** A form field's value for an attribute: text for the inputs, a boolean for a switch. */
export function attributeInput(spec: Attribute, value: unknown): string | boolean {
  if (spec.type === "bool") return value === true;
  if (value === undefined || value === null) return "";
  return spec.type === "time" ? toLocalInput(String(value)) : String(value);
}

/**
 * An attribute's value from its form field; undefined drops it (an empty
 * field, an unchecked switch: absent reads as false). A value that is not of
 * the attribute's type throws a RangeError.
 */
export function parseAttribute(spec: Attribute, input: string | boolean): unknown {
  if (spec.type === "bool") return input === true || (spec.required ? false : undefined);
  const s = String(input).trim();
  if (!s) return undefined;
  switch (spec.type) {
    case "int": {
      const n = Number(s);
      if (!Number.isSafeInteger(n)) throw new RangeError(`${s} is not a whole number`);
      return n;
    }
    case "enum":
      if (!spec.values?.includes(s)) throw new RangeError(`${s} is not one of ${spec.values?.join(", ")}`);
      return s;
    case "time": {
      const t = fromLocalInput(s);
      if (!t) throw new RangeError(`${s} is not a time`);
      return t;
    }
    default:
      return s;
  }
}

/** Every declared attribute's value from the form, undeclared ones dropped. */
export function parseAttributes(declared: Readonly<Record<string, Attribute>>, form: Readonly<Record<string, string | boolean>>): Record<string, unknown> {
  const out: Record<string, unknown> = {};
  for (const [name, spec] of Object.entries(declared)) {
    const v = name in form ? parseAttribute(spec, form[name]!) : undefined;
    if (spec.required && v === undefined) throw new RangeError(`${humanize(name)} is required`);
    if (v !== undefined) out[name] = v;
  }
  return out;
}

/** "voice_actor" → "Voice actor": an identifier's fallback label. */
export function humanize(id: string): string {
  const s = id.replace(/[_-]+/g, " ").trim();
  return s.charAt(0).toUpperCase() + s.slice(1);
}

/** An entity's name as shown: its name, else its slug, through the host's `entityName` (useEntityName). */
export interface EntityNameSource {
  kind: string;
  name?: string;
  slug?: string;
}
