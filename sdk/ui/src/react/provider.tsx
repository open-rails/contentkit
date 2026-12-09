import { useEffect, useMemo, useRef, useSyncExternalStore, type ReactNode } from "react";
import { useIsomorphicLayoutEffect as useLayoutEffect } from "./use-isomorphic-layout-effect.js";
import type { ContentKitClient } from "../client/client.js";
import type { ContentKitChange } from "../client/http.js";
import type { ContentURLs } from "../urls/index.js";
import { ContentKitContext, type ContentKitErrorHandler, type EntityName, type Navigate } from "./context.js";
import { storeFor } from "./store.js";
import type { LanguagePreference } from "../client/reader-preferences.js";

export interface ContentKitProviderProps {
  client: ContentKitClient;
  /** The signed-in user's id as ContentKit sees it (the actor id), or null when signed out. */
  viewer?: string | null;
  /** Request language; keep it in sync with the client's language callback. */
  language?: string;
  /** Account storage for the preferred language; return null when unset. */
  languagePreference?: LanguagePreference;
  /** Change when the current viewer's permissions or entitlements change. */
  accessRevision?: string | number;
  /** Asks the visitor to sign in: comments, reactions, favorites and votes prompt with it rather than act anonymously. */
  onSignIn?: () => void;
  /** Content URL helpers (createContentURLs from `/urls`). */
  urls?: ContentURLs;
  /** Host router for in-app navigation (a canonical replace). */
  navigate?: Navigate;
  /** Every successful mutation; null scope means refetch instead of applying its data. */
  onChange?: (change: ContentKitChange, scope: string | null) => void;
  /** Receives every failure the components show (a component's own `onError` wins). */
  onError?: ContentKitErrorHandler;
  /** How every component shows an entity's name; keep it stable. Default its name, else its slug. */
  entityName?: EntityName;
  children?: ReactNode;
}

/** Client, URL config, callbacks and the shared read store for every hook below. Renders no DOM. */
export function ContentKitProvider({ client, viewer, language, languagePreference, accessRevision, onSignIn, urls, navigate, onChange, onError, entityName, children }: ContentKitProviderProps) {
  const browser = client.preferences.browser;
  const preferences = useSyncExternalStore(browser.subscribe, browser.snapshot, browser.snapshot);
  const readScope = JSON.stringify({ viewer, language, accessRevision, guestFilters: viewer === null ? preferences.filters : undefined });
  useLayoutEffect(() => { client.preferences.configure(viewer, languagePreference); }, [client, viewer, languagePreference]);
  useLayoutEffect(() => { client.setReadScope(readScope); }, [client, readScope]);
  const changed = useRef(onChange);
  useEffect(() => {
    changed.current = onChange;
  });
  useEffect(() => client.subscribe((c, scope) => changed.current?.(c, scope)), [client]);
  const value = useMemo(
    () => ({ client, viewer, language, accessRevision, readScope, onSignIn, urls, navigate, onError, entityName, store: storeFor(client) }),
    [client, viewer, language, accessRevision, readScope, onSignIn, urls, navigate, onError, entityName],
  );
  return <ContentKitContext.Provider value={value}>{children}</ContentKitContext.Provider>;
}
