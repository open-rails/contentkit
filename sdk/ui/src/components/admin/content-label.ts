export interface SubtitleSource {
  title?: string;
  attributes?: Readonly<Record<string, unknown>>;
}

export interface SubtitleVersion {
  label?: string;
  ordinal?: number;
}

const clean = (value: unknown): string => (typeof value === "string" ? value.trim() : "");

/**
 * A concise episode or subtitle label distinguishing multi-episode items that
 * share a title (e.g. "Episode 2"), or undefined when none applies.
 */
export function contentSubtitle(
  item: SubtitleSource,
  version: SubtitleVersion | undefined,
  formatEpisode: (n: string) => string,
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
  const subtitle = clean(attrs?.subtitle) || clean(attrs?.episode_title);
  if (subtitle) return distinct(subtitle);

  const raw = attrs?.episode ?? attrs?.episode_number ?? version?.ordinal;
  if (typeof raw === "number" && Number.isFinite(raw) && raw > 0) {
    return distinct(formatEpisode(String(raw)));
  }
  if (typeof raw === "string") {
    const trimmed = raw.trim();
    if (!trimmed) return undefined;
    return distinct(/^\d+$/.test(trimmed) ? formatEpisode(trimmed) : trimmed);
  }
  return undefined;
}
