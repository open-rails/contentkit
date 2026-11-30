package critical_test

import (
	"fmt"
	"slices"
	"testing"
	"time"

	ck "github.com/open-rails/contentkit"
	"github.com/open-rails/contentkit/catalog"
	discovery "github.com/open-rails/contentkit/discovery"
	"github.com/open-rails/contentkit/importer"
)

// readerPage reads one page of a reader's list: by number from 1, or by
// cursor with page 0.
type readerPage func(t *testing.T, page int, cursor string, limit int) ([]string, string, *discovery.ListingSummary, error)

// History and favorites page by cursor or by number over only what the
// reader's listing shows, so every page is full, the pages join without
// overlap or gap, and each numbered page carries the visible total.
func TestNumberedReaderPages(t *testing.T) {
	w := newWorld(t)
	a := w.apps[0]
	admin, ctx := a.engine.Client(), t.Context()
	reader, token := w.person(t, 0)
	member := a.client(token)
	items := make([]catalog.Content, 7)
	for i := range items {
		items[i] = publishedArticle(t, a, fmt.Sprintf("Numbered reader page %d", i))
	}
	// Item i was read and favorited i hours before the last; the oldest
	// favorite's time is unknown, so it pages last either way.
	base := time.Now().UTC().Truncate(time.Second)
	at := func(i int) time.Time { return base.Add(time.Duration(i-len(items)) * time.Hour) }
	batch := importer.Batch{Source: "numbered-reader-pages"}
	for i, item := range items {
		target := importer.TargetRef{Content: &importer.Ref{ID: item.ID}}
		batch.LegacyReading = append(batch.LegacyReading, importer.LegacyReadingRecord{Target: target, UserID: reader.ID, LastReadAt: at(i), Progress: 1, ProgressMax: 10})
		favorite := importer.FavoriteRecord{Target: target, UserID: reader.ID}
		if i > 0 {
			when := at(i)
			favorite.CreatedAt = &when
		}
		batch.Favorites = append(batch.Favorites, favorite)
	}
	res, err := admin.PostImport(ctx, batch)
	must(t, err)
	if len(res.Failed) != 0 {
		t.Fatalf("import refused records: %+v", res)
	}
	// The reader hides one; another stops being published. Neither may take
	// a place on a page or count in a total.
	must(t, member.PutContentHidden(ctx, items[2].ID))
	_, err = admin.PostContentUnpublish(ctx, items[4].ID)
	must(t, err)
	visible := []string{items[6].ID, items[5].ID, items[3].ID, items[1].ID, items[0].ID}
	yes := true

	t.Run("CK-J32-S18_history_pages_are_exact_by_cursor_and_number", func(t *testing.T) {
		exactPages(t, func(t *testing.T, page int, cursor string, limit int) ([]string, string, *discovery.ListingSummary, error) {
			got, err := member.GetMeHistory(ctx, ck.GetMeHistoryQuery{Kind: "article", Page: page, Cursor: cursor, Limit: limit, Summary: &yes})
			return ids(got), got.NextCursor, got.Summary, err
		}, visible)
	})

	t.Run("CK-J07-S63_favorite_pages_are_exact_by_cursor_and_number", func(t *testing.T) {
		exactPages(t, func(t *testing.T, page int, cursor string, limit int) ([]string, string, *discovery.ListingSummary, error) {
			got, err := member.GetMeFavorites(ctx, ck.GetMeFavoritesQuery{Kind: "article", Page: page, Cursor: cursor, Limit: limit, Summary: &yes})
			out := []string{}
			for _, x := range got.Items {
				if x.Content == nil {
					t.Fatalf("a content favorite without its card: %+v", x)
				}
				out = append(out, x.Content.ID)
			}
			return out, got.NextCursor, got.Summary, err
		}, visible)
	})
}

// exactPages checks read pages want, most recent first, two at a time.
func exactPages(t *testing.T, read readerPage, want []string) {
	t.Helper()
	const limit = 2
	pages := (len(want) + limit - 1) / limit
	var numbered []string
	for page := 1; page <= pages+1; page++ {
		got, _, summary, err := read(t, page, "", limit)
		must(t, err)
		if summary == nil || summary.Total != len(want) || summary.Truncated {
			t.Fatalf("page %d summary %+v, want the visible total %d on every page", page, summary, len(want))
		}
		if size := max(0, min(limit, len(want)-(page-1)*limit)); len(got) != size {
			t.Fatalf("page %d holds %v, want %d contents", page, got, size)
		}
		numbered = append(numbered, got...)
	}
	if !slices.Equal(numbered, want) {
		t.Fatalf("numbered pages hold %v, want %v without overlap or gap", numbered, want)
	}
	var cursored []string
	cursor, first := "", ""
	for range len(want) {
		got, next, summary, err := read(t, 0, cursor, limit)
		must(t, err)
		if (cursor == "") != (summary != nil) {
			t.Fatalf("cursor page after %q has summary %+v; only the first has one", cursor, summary)
		}
		if next != "" && len(got) != limit {
			t.Fatalf("cursor page %v is short of %d before the end", got, limit)
		}
		cursored = append(cursored, got...)
		if cursor == "" {
			first = next
		}
		if cursor = next; cursor == "" {
			break
		}
	}
	if !slices.Equal(cursored, want) {
		t.Fatalf("cursor pages hold %v, want %v", cursored, want)
	}
	// The deepest numbered page is page × limit = 10,000; past it, a page
	// with a cursor or below 1 is refused.
	deepest, _, _, err := read(t, 10_000/limit, "", limit)
	must(t, err)
	if len(deepest) != 0 {
		t.Fatalf("page %d holds %v", 10_000/limit, deepest)
	}
	for _, q := range []struct {
		page   int
		cursor string
	}{{10_000/limit + 1, ""}, {2, first}, {-1, ""}} {
		_, _, _, err := read(t, q.page, q.cursor, limit)
		requireError(t, err, 400, "invalid_request")
	}
}
