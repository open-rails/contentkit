import type { EntitySummary } from "./generated/wire.js";

/** Shared entities plus this edition's own, with one entry per entity and role. */
export function entitiesForVersion(
  content: { entities: readonly EntitySummary[] },
  version?: { entities: readonly EntitySummary[] } | null,
): EntitySummary[] {
  const key = (entity: EntitySummary) => `${entity.id}\u0000${entity.role ?? ""}`;
  const entities = new Map(content.entities.map((entity) => [key(entity), entity]));
  for (const entity of version?.entities ?? []) entities.set(key(entity), entity);
  return [...entities.values()];
}
