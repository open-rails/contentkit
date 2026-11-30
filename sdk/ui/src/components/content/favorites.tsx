import { cn } from "cn";
import { useContext, useMemo } from "react";
import type { MineQuery } from "../../client/content/favorites.js";
import { useMessages } from "../../i18n/context.js";
import { ContentKitContext } from "../../react/context.js";
import { useMyFavorites, useMyFavoritesPage } from "../../react/discovery.js";
import { ContentKitUiRoot } from "../../scope.js";
import { Button } from "#ckui/ui/button";
import { CardGrid, cardListMode, type CardListProps } from "./grid.js";
import { NUMBERED_PAGE_SIZE, NumberedCards, usePage, useStepBack } from "./paged-grid.js";

type FavoritesProps = CardListProps & { query?: Omit<MineQuery, "target"> };

/** Favorite contents, with the same filtering, paid previews and pagination (load more, infinite scroll or numbered pages) as public lists; signed out, a way to sign in. */
export function ContentFavorites(p: FavoritesProps) {
  const ctx = useContext(ContentKitContext);
  const { t } = useMessages();
  if (ctx?.viewer === null) {
    return (
      <ContentKitUiRoot appearance={p.appearance} className={cn("grid justify-items-start gap-3 text-sm text-muted-foreground", p.className)} data-ckui="favorites-signed-out">
        <p>{t("favorites.signIn")}</p>
        {ctx.onSignIn && (
          <Button size="sm" onClick={ctx.onSignIn}>
            {t("paywall.signIn")}
          </Button>
        )}
      </ContentKitUiRoot>
    );
  }
  return p.pagination === "pages" ? <PagedFavorites {...p} /> : <CursorFavorites {...p} />;
}

function CursorFavorites({ query = {}, ...p }: FavoritesProps) {
  const q = useMemo(
    () => ({ ...query, target: "contents" as const, mode: cardListMode(p.locked, query.mode), summary: query.summary ?? true, limit: query.limit ?? p.pageSize }),
    [query, p.pageSize, p.locked],
  );
  const favorites = useMyFavorites(q, { client: p.client });
  const items = useMemo(() => favorites.items.flatMap((item) => (item.content ? [item.content] : [])), [favorites.items]);
  return (
    <CardGrid
      surface="favorites"
      {...p}
      list={{ ...favorites, items }}
      render={JSON.stringify(q)}
      filterKinds={q.kind ? [q.kind] : undefined}
      filterLanguage={q.display_language ?? q.language}
    />
  );
}

function PagedFavorites({ query = {}, ...p }: FavoritesProps) {
  const { page: _page, cursor: _cursor, ...base } = query;
  const q = useMemo<Omit<MineQuery, "target">>(
    () => ({ ...base, summary: true, limit: base.limit ?? p.pageSize ?? NUMBERED_PAGE_SIZE, mode: cardListMode(p.locked, base.mode) }),
    // eslint-disable-next-line react-hooks/exhaustive-deps
    [JSON.stringify(base), p.pageSize, p.locked],
  );
  const [page, setPage] = usePage(p, q);
  const result = useMyFavoritesPage(q, page, { client: p.client });
  useStepBack(result, page, setPage, q.limit ?? NUMBERED_PAGE_SIZE);
  return (
    <NumberedCards
      surface="favorites"
      {...p}
      pageSize={q.limit}
      result={result}
      page={page}
      setPage={setPage}
      render={JSON.stringify([q, page])}
      filterKinds={q.kind ? [q.kind] : undefined}
      filterLanguage={q.display_language ?? q.language}
    />
  );
}
