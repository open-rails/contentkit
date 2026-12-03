/** Explicit visibility or a reset that follows the current domain default. */
export type ReaderFilterChoice =
  | { entity_id: string; visible: boolean; default?: never }
  | { entity_id: string; default: true; visible?: never };
export type ReaderFilters = readonly ReaderFilterChoice[];

export interface GuestReaderPreferences {
  language?: string;
  filters: ReaderFilters;
}
/** A registration's guest language, saved to the account once. */
export interface PendingReaderPreferences {
  account: string;
  language?: string;
  languageDone: boolean;
  languageObserved?: boolean;
  initialLanguage?: string | null;
}

// carried is the filter list last merged into an account, so each set goes once.
type Document = GuestReaderPreferences & { registrations: readonly PendingReaderPreferences[]; carried?: string };
const EMPTY: Document = Object.freeze({ filters: Object.freeze([]), registrations: Object.freeze([]) });

function language(value: unknown): string | undefined {
  if (typeof value !== "string" || value.length > 64) return;
  try {
    return Intl.getCanonicalLocales(value)[0];
  } catch {
    return;
  }
}
function filters(value: unknown): ReaderFilterChoice[] {
  if (!Array.isArray(value)) return [];
  const entries = new Map<string, ReaderFilterChoice>();
  for (const row of value) {
    const id = row?.entity_id;
    if (typeof id !== "string" || !id || id.length > 128) continue;
    if (row.default === true && row.visible === undefined) entries.set(id, { entity_id: id, default: true });
    else if (row.default === undefined && typeof row.visible === "boolean")
      entries.set(id, { entity_id: id, visible: row.visible });
  }
  return [...entries].sort(([a], [b]) => a.localeCompare(b)).map(([, row]) => row);
}

function freezeChoices(value: GuestReaderPreferences): GuestReaderPreferences {
  return { language: value.language, filters: Object.freeze(value.filters.map((row) => Object.freeze({ ...row }))) };
}
function decode(raw: string | null): Document {
  try {
    const parsed: unknown = JSON.parse(raw ?? "{}");
    if (!parsed || typeof parsed !== "object") return EMPTY;
    const value = parsed as Record<string, unknown>;
    const registrations: PendingReaderPreferences[] = [];
    if (Array.isArray(value.registrations))
      for (const entry of value.registrations.slice(0, 20)) {
        if (
          !entry ||
          typeof entry.account !== "string" ||
          !entry.account ||
          entry.account.length > 128 ||
          registrations.some((r) => r.account === entry.account)
        )
          continue;
        registrations.push({
          account: entry.account,
          language: language(entry.language),
          languageDone: entry.languageDone === true,
          languageObserved: entry.languageObserved === true,
          initialLanguage: entry.initialLanguage === null ? null : language(entry.initialLanguage),
        });
      }
    return {
      language: language(value.language),
      filters: filters(value.filters),
      registrations,
      carried: typeof value.carried === "string" ? value.carried : undefined,
    };
  } catch {
    return EMPTY;
  }
}

/** Anonymous choices, registration retries and the filters carried into an account, isolated to one catalog URL. */
export class BrowserReaderPreferences {
  private value: Document = EMPTY;
  private publicValue: GuestReaderPreferences = Object.freeze({ filters: Object.freeze([]) });
  private encoded = JSON.stringify(EMPTY);
  private unavailable = false;
  private readonly listeners = new Set<() => void>();
  constructor(
    private readonly key: string,
    private readonly browser?: Window,
  ) {
    this.sync();
  }
  readonly snapshot = (): GuestReaderPreferences => this.publicValue;
  readonly subscribe = (listener: () => void): (() => void) => {
    this.sync();
    if (!this.listeners.size) this.browser?.addEventListener("storage", this.onStorage);
    this.listeners.add(listener);
    return () => {
      this.listeners.delete(listener);
      if (!this.listeners.size) this.browser?.removeEventListener("storage", this.onStorage);
    };
  };
  setLanguage(value: string): void {
    const next = language(value);
    if (!next) throw new Error("contentkit: invalid preferred language");
    this.sync();
    this.save({ ...this.value, language: next });
  }
  setFilters(value: ReaderFilters, validate?: (next: GuestReaderPreferences) => void): void {
    this.sync();
    const merged = new Map(this.value.filters.map((row) => [row.entity_id, row]));
    for (const row of filters(value)) merged.set(row.entity_id, row);
    const next = {
      ...this.value,
      filters: [...merged.values()].sort((a, b) => a.entity_id.localeCompare(b.entity_id)),
    };
    validate?.(next);
    this.save(next);
  }
  /** The signed-out filter choices not yet carried into an account. */
  uncarried(): ReaderFilters | undefined {
    this.sync();
    const filters = this.value.filters;
    return filters.length && JSON.stringify(filters) !== this.value.carried ? filters : undefined;
  }
  /** Notes filters as merged into an account; they stay this browser's signed-out choices. */
  carried(filters: ReaderFilters): void {
    this.sync();
    this.save({ ...this.value, carried: JSON.stringify(filters) });
  }
  pending(account: string): PendingReaderPreferences | undefined {
    this.sync();
    return this.value.registrations.find((r) => r.account === account);
  }
  register(account: string): void {
    this.sync();
    if (!account || account.length > 128) throw new Error("contentkit: registration account is required");
    if (this.pending(account) || !this.value.language) return;
    if (this.value.registrations.length >= 20) throw new Error("contentkit: too many pending preference registrations");
    this.save({
      ...this.value,
      registrations: [...this.value.registrations, { account, language: this.value.language, languageDone: false }],
    });
  }
  complete(account: string): void {
    this.sync();
    const registrations = this.value.registrations.map((r) => (r.account === account ? { ...r, languageDone: true } : r)).filter((r) => !r.languageDone);
    this.save({ ...this.value, registrations });
  }
  observeLanguage(account: string, initialLanguage: string | null): void {
    this.sync();
    this.save({
      ...this.value,
      registrations: this.value.registrations.map((r) =>
        r.account === account && !r.languageObserved ? { ...r, languageObserved: true, initialLanguage } : r,
      ),
    });
  }
  private readonly onStorage = (event: StorageEvent): void => {
    if (event.key === null || event.key === this.key) this.sync();
  };

  private sync(): void {
    if (!this.browser || this.unavailable) return;
    try {
      this.replace(decode(this.browser.localStorage.getItem(this.key)));
    } catch {
      this.unavailable = true;
    }
  }

  private save(next: Document): void {
    if (this.browser && !this.unavailable) {
      try {
        this.browser.localStorage.setItem(this.key, JSON.stringify(next));
      } catch {
        this.unavailable = true;
      }
    }
    this.replace(next);
  }

  private replace(next: Document): void {
    const encoded = JSON.stringify({
      language: next.language,
      filters: next.filters,
      registrations: next.registrations,
      carried: next.carried,
    });
    if (encoded === this.encoded) return;
    this.encoded = encoded;
    this.value = Object.freeze({
      ...freezeChoices(next),
      registrations: Object.freeze(next.registrations.map((r) => Object.freeze({ ...r }))),
      carried: next.carried,
    });
    const publicValue = { language: this.value.language, filters: this.value.filters };
    if (JSON.stringify(publicValue) !== JSON.stringify(this.publicValue)) this.publicValue = Object.freeze(publicValue);
    for (const listener of this.listeners) {
      try {
        listener();
      } catch {
        /* Observers do not own persistence. */
      }
    }
  }
}

const stores = new WeakMap<Window, Map<string, BrowserReaderPreferences>>();

/** Same-app clients share a store; server-rendered requests never do. */
export function browserReaderPreferences(mount: string): BrowserReaderPreferences {
  const browser = typeof window === "undefined" ? undefined : window;
  let scope = mount.replace(/\/+$/, "");
  if (browser) {
    try {
      scope = new URL(scope, browser.location.href).href;
    } catch {
      /* Keep the explicit app key. */
    }
  }
  const key = `contentkit:reader-preferences:v2:${scope}`;
  if (!browser) return new BrowserReaderPreferences(key);
  let scoped = stores.get(browser);
  if (!scoped) stores.set(browser, (scoped = new Map()));
  let store = scoped.get(key);
  if (!store) scoped.set(key, (store = new BrowserReaderPreferences(key, browser)));
  return store;
}
