import { useCallback, useState } from "react";
import type { ContentKitClient } from "../client/client.js";
import type { ContentKitError } from "../client/errors.js";
import { toContentKitError } from "../client/errors.js";
import type { CommentTarget, Reaction, Target } from "../client/content/types.js";
import type { FavoriteState, ReactionCounts } from "../client/generated/wire.js";
import { withReaction } from "./comments.js";
import { keyOf, useContentScope, useResource } from "./use-resource.js";

export interface UseReaction {
  counts: ReactionCounts;
  loading: boolean;
  error?: ContentKitError;
  /** Re-reads the reaction counts after a failed load. */
  reload: () => void;
  /** Sets the caller's reaction at once; rolled back if the server refuses it. */
  set: (value: Reaction) => Promise<void>;
  /** Sets value, or clears it when it is the current one. */
  toggle: (value: 1 | -1) => Promise<void>;
}

const ZERO: ReactionCounts = { mine: 0 };

/**
 * A target's likes and dislikes and the caller's own reaction (initial:
 * counts the host already has). The counts are absent where the target's
 * kind's locked view hides them.
 */
export function useReaction(target: Target, o: { initial?: ReactionCounts; client?: ContentKitClient } = {}): UseReaction {
  const { client, store, scope } = useContentScope(o.client);
  const { type, id } = target;
  const key = keyOf("reaction", scope, type, id);
  const r = useResource<ReactionCounts>(store, key, { type: "reaction", target: { type, id } }, (s) => client.reactions.get({ type, id }, s), {
    initial: o.initial,
  });
  const counts = r.data ?? ZERO;
  const set = useCallback(
    async (value: Reaction) => {
      const prev = store.snapshot<ReactionCounts>(key).data ?? counts;
      const next = withReaction(prev, value);
      const token = store.mark(key, prev);
      store.set(key, next);
      try {
        await client.reactions.set({ type, id }, value);
        store.commit(key, token, next);
      } catch (e) {
        store.rollback(key, token, prev);
        throw toContentKitError(e);
      }
    },
    [client, store, key, type, id, counts],
  );
  const toggle = useCallback((value: 1 | -1) => set(counts.mine === value ? 0 : value), [set, counts.mine]);
  return { counts, loading: r.loading || (!r.loaded && o.initial === undefined), error: r.error, reload: r.reload, set, toggle };
}

export interface UseFavorite {
  favorited: boolean;
  /** How many favorited the item; undefined until read, or where its kind's locked view hides it. */
  count?: number;
  loading: boolean;
  /** A write is in flight. */
  pending: boolean;
  error?: ContentKitError;
  /** Sets it at once (count moved by one); rolled back if the server refuses it. */
  set: (favorited: boolean) => Promise<void>;
  toggle: () => Promise<void>;
}

/**
 * An item's favorite count and whether the signed-in caller favorited it
 * (initial: what the host already has). Signed out, favorited stays false.
 */
export function useFavorite(target: CommentTarget, o: { initial?: FavoriteState; client?: ContentKitClient } = {}): UseFavorite {
  const { client, store, scope } = useContentScope(o.client);
  const { type, id } = target;
  const key = keyOf("favorite", scope, type, id);
  const r = useResource<FavoriteState>(store, key, { type: "favorite", target: { type, id } }, (s) => client.favorites.get({ type, id }, s), {
    initial: o.initial,
  });
  const favorited = !!r.data?.favorited;
  const [inflight, setInflight] = useState(0);
  const pending = inflight > 0;
  const set = useCallback(
    async (next: boolean) => {
      const prev = store.snapshot<FavoriteState>(key).data;
      const optimistic: FavoriteState | undefined = prev
        ? prev.favorited === next
          ? prev
          : { favorited: next, count: prev.count === undefined ? undefined : Math.max(0, prev.count + (next ? 1 : -1)) }
        : undefined;
      const token = store.mark(key, prev);
      if (optimistic && optimistic !== prev) store.set<FavoriteState>(key, optimistic);
      setInflight((n) => n + 1);
      try {
        await client.favorites.set({ type, id }, next);
        store.commit(key, token, optimistic);
      } catch (e) {
        if (prev) store.rollback(key, token, prev);
        else store.commit(key, token);
        throw toContentKitError(e);
      } finally {
        setInflight((n) => Math.max(0, n - 1));
      }
    },
    [client, store, key, type, id],
  );
  const toggle = useCallback(() => set(!favorited), [set, favorited]);
  return { favorited, count: r.data?.count, loading: r.loading || (!r.loaded && o.initial === undefined), pending, error: r.error, set, toggle };
}
