export interface SubtitleEntity {
  kind?: string;
  position?: number;
}

export interface SubtitleSource {
  title?: string;
  attributes?: Readonly<Record<string, unknown>>;
  entities?: Readonly<Record<string, readonly SubtitleEntity[]>> | readonly SubtitleEntity[];
}

export interface SubtitleVersion {
  label?: string;
  ordinal?: number;
}

const clean = (value: unknown): string => (typeof value === "string" ? value.trim() : "");

const validPosition = (value: unknown): number | undefined =>
  typeof value === "number" && Number.isFinite(value) && value > 0 ? value : undefined;

const ORDERED_ENTITY_PRIORITY = ["season", "series"] as const;

function entityPosition(entities: SubtitleSource["entities"]): number | undefined {
  if (!entities) return undefined;
  if (Array.isArray(entities)) {
    for (const kind of ORDERED_ENTITY_PRIORITY) {
      for (const item of entities) {
        if (item.kind === kind) {
          const pos = validPosition(item.position);
          if (pos !== undefined) return pos;
        }
      }
    }
    for (const item of entities) {
      const pos = validPosition(item.position);
      if (pos !== undefined) return pos;
    }
    return undefined;
  }
  const byKind = entities as Readonly<Record<string, readonly SubtitleEntity[]>>;
  for (const kind of ORDERED_ENTITY_PRIORITY) {
    for (const item of byKind[kind] ?? []) {
      const pos = validPosition(item.position);
      if (pos !== undefined) return pos;
    }
  }
  for (const list of Object.values(byKind)) {
    for (const item of list) {
      const pos = validPosition(item.position);
      if (pos !== undefined) return pos;
    }
  }
  return undefined;
}

/**
 * A concise episode, chapter, or subtitle label distinguishing multi-part items that
 * share a title (e.g. "Episode 2" or "Chapter 2"), or undefined when none applies.
 */
export function contentSubtitle(
  item: SubtitleSource,
  version: SubtitleVersion | undefined,
  formatNumber: (n: string) => string = (n) => `#${n}`,
): string | undefined {
  const title = clean(item.title).toLowerCase();
  const distinct = (candidate: string) => {
    const trimmed = candidate.trim();
    if (!trimmed) return undefined;
    if (title && title.includes(trimmed.toLowerCase())) return undefined;
    return trimmed;
  };

  const label = clean(version?.label);
  if (label) return distinct(label);

  const attrs = item.attributes;
  const subtitle = clean(attrs?.subtitle) || clean(attrs?.episode_title) || clean(attrs?.episode_name);
  if (subtitle) return distinct(subtitle);

  const raw = attrs?.episode ?? attrs?.episode_number ?? version?.ordinal ?? entityPosition(item.entities);
  if (typeof raw === "number" && Number.isFinite(raw) && raw > 0) {
    return distinct(formatNumber(String(raw)));
  }
  if (typeof raw === "string") {
    const trimmed = raw.trim();
    if (!trimmed) return undefined;
    return distinct(/^\d+$/.test(trimmed) ? formatNumber(trimmed) : trimmed);
  }
  return undefined;
}
