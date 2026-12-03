import type { EntityKind } from "./generated/wire.js";

/** Whether the entity kind attaches at scope; omitted scopes are content. */
export function allowsEntityScope(spec: EntityKind | undefined, scope: "content" | "version"): boolean {
  return spec?.membership_scopes?.length ? spec.membership_scopes.includes(scope) : scope === "content";
}
