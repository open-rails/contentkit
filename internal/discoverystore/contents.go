package discoverystore

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/open-rails/contentkit/access"
	discovery "github.com/open-rails/contentkit/discovery"
	entitlement "github.com/open-rails/contentkit/internal/entitlement"
)

// ListOptions select one page of a list.
type ListOptions struct {
	discovery.Reader
	Filter
	// Sort is newest, oldest, title, popular, top_rated, most_favorited,
	// position or random; the kind's configured sort, else newest, by
	// default. Popular needs Kind.
	Sort string
	// Window is the popular sort's ranking window (rankings.ParseWindow):
	// week by default, a featured window, a calendar month or year, or a
	// range of days. It selects activity days, independently of
	// publication-date filters.
	Window string
	// SiteLanguage picks the popular sort's site when Language is empty:
	// the request's Accept-Language.
	SiteLanguage string
	// CardEntities are the entity kinds cards name; every kind with a page by
	// default.
	CardEntities []string
	Cursor       string
	// Page numbers pages from 1 instead of Cursor.
	Page int
	// Limit defaults to 24 and is capped at 100.
	Limit int
	// Summary adds selection-wide counts on the first page, or on every
	// numbered page.
	Summary bool
}

func pageLimit(n, def int) int {
	if n <= 0 {
		return def
	}
	return min(n, 100)
}

// maxPageOffset bounds numbered pages; deeper reading pages by cursor.
const maxPageOffset = 10_000

// pageOffset is a numbered page's offset; zero without one.
func pageOffset(page, limit int, cursor, sort string) (int, error) {
	switch {
	case page == 0:
		return 0, nil
	case page < 0:
		return 0, fmt.Errorf("%w: page", ErrInvalid)
	case cursor != "":
		return 0, fmt.Errorf("%w: page and cursor are exclusive", ErrInvalid)
	case sort == discovery.SortRandom:
		return 0, fmt.Errorf("%w: random lists page by cursor", ErrInvalid)
	case page > maxPageOffset/limit: // page*limit could overflow
		return 0, fmt.Errorf("%w: page × limit is at most %d", ErrInvalid, maxPageOffset)
	}
	return (page - 1) * limit, nil
}

// List pages cards: one per content item the reader's listing shows that
// matches the filter, in the sort's order.
func (s *Service) List(ctx context.Context, o ListOptions) (discovery.ContentPage, error) {
	ctx = entitlement.WithMemo(ctx)
	sort := s.sortName(o.Sort, o.Kind)
	if o.Window != "" && sort != discovery.SortPopular {
		return discovery.ContentPage{Contents: []discovery.Card{}}, fmt.Errorf("%w: window needs sort=popular", ErrInvalid)
	}
	q, err := s.compile(ctx, o.Reader, o.Filter)
	if err != nil {
		return discovery.ContentPage{Contents: []discovery.Card{}}, err
	}
	limit := pageLimit(o.Limit, 24)
	var picks []pick
	var next string
	var srt order
	if sort == discovery.SortPopular {
		var offset int
		if offset, err = pageOffset(o.Page, limit, o.Cursor, sort); err != nil {
			return discovery.ContentPage{Contents: []discovery.Card{}}, err
		}
		picks, next, err = s.popular(ctx, q, popularQuery{reader: o.Reader, kind: o.Kind, window: o.Window, siteLanguage: o.SiteLanguage,
			cursor: o.Cursor, limit: limit, offset: offset, selective: o.Filter.selective()})
		if err == nil && o.Summary && o.Cursor == "" {
			srt, err = s.parseSort(ctx, discovery.SortNewest, Filter{})
		}
	} else {
		var offset int
		if srt, err = s.parseSort(ctx, o.Sort, o.Filter); err == nil {
			if offset, err = pageOffset(o.Page, limit, o.Cursor, sort); err == nil {
				picks, next, err = s.page(ctx, q, srt, o.Cursor, limit, offset)
			}
		}
	}
	if err != nil {
		return discovery.ContentPage{Contents: []discovery.Card{}}, err
	}
	cards, err := s.cards(ctx, q, picks, cardOptions{chips: o.CardEntities})
	if err == nil && o.Filter.includeReposts {
		err = s.repostContext(ctx, q, o.Filter.ChannelIDs[0], cards)
	}
	out := discovery.ContentPage{Contents: cards, NextCursor: next}
	if err == nil && o.Summary && o.Cursor == "" {
		out.Summary, err = s.cachedListingSummary(ctx, o.Filter, q, srt)
	}
	return out, err
}

// ReleaseDatesOptions select the release date index.
type ReleaseDatesOptions struct {
	discovery.Reader
	Filter
	// By is month (the default) or day.
	By string
	// Cursor is the previous page's next_cursor: dates before it follow.
	Cursor string
	// Limit defaults to 60 and is capped at 1000.
	Limit int
}

// ReleaseDates counts the contents the reader's listing shows by the day or
// month they were published, newest first.
func (s *Service) ReleaseDates(ctx context.Context, o ReleaseDatesOptions) (discovery.ReleaseDates, error) {
	ctx = entitlement.WithMemo(ctx)
	out := discovery.ReleaseDates{Dates: []discovery.DateCount{}}
	unit, layout, format := "month", "2006-01", "YYYY-MM"
	switch o.By {
	case "", "month":
	case "day":
		unit, layout, format = "day", time.DateOnly, "YYYY-MM-DD"
	default:
		return out, fmt.Errorf("%w: by %q is day or month", ErrInvalid, o.By)
	}
	q, err := s.compile(ctx, o.Reader, o.Filter)
	if err != nil {
		return out, err
	}
	limit := o.Limit
	if limit <= 0 {
		limit = 60
	}
	limit = min(limit, 1000)
	if o.Cursor != "" {
		if _, err := time.Parse(layout, o.Cursor); err != nil {
			return out, fmt.Errorf("%w: cursor", ErrInvalid)
		}
	}
	filter, err := s.o.Gate.Filter(ctx, q.reader.Actor)
	if err != nil && !errors.Is(err, entitlement.ErrUnavailable) {
		return out, err
	}
	var dates []discovery.DateCount
	// Lock mode drops no candidate a reader cannot open, so incomplete
	// holdings cannot change its counts.
	if q.reader.Mode != access.Hide || filter.Complete() {
		dates, err = s.sqlReleaseDates(ctx, q, unit, layout, format, o.Cursor, limit)
	} else {
		dates, err = s.settledReleaseDates(ctx, q, layout, o.Cursor)
	}
	if err != nil {
		return out, err
	}
	if len(dates) > limit {
		dates = dates[:limit]
		out.NextCursor = dates[limit-1].Date
	}
	out.Dates = append(out.Dates, dates...)
	return out, nil
}

func (s *Service) sqlReleaseDates(ctx context.Context, q *sel, unit, layout, format, before string, limit int) ([]discovery.DateCount, error) {
	args := pgx.NamedArgs{"d_unit": unit, "d_format": format, "d_tz": q.loc.String(), "d_limit": limit + 1}
	for k, v := range q.args {
		args[k] = v
	}
	beforePred := "true"
	if before != "" {
		beforePred, args["d_before"] = "d.date < @d_before::text", before
	}
	// Pick the edition a card would show before assigning its date and
	// free count. A sibling cannot move it to another bucket or open it.
	rows, err := s.readPool().Query(ctx, fmt.Sprintf(`SELECT d.date, count(*)::int, count(*) FILTER (WHERE d.free)::int FROM (
 SELECT to_char(date_trunc(@d_unit::text, p.published_at AT TIME ZONE @d_tz::text), @d_format::text) AS date, p.free FROM (
  SELECT DISTINCT ON (f.content_id) f.published_at, %s AS free
  FROM %s f WHERE %s AND f.published_at IS NOT NULL ORDER BY f.content_id, %s) p) d
WHERE %s GROUP BY d.date ORDER BY d.date DESC LIMIT @d_limit`, entitlement.PublicSQL("f"), s.t.facets, q.predicate(), preference, beforePred), args)
	var dates []discovery.DateCount
	if err == nil {
		dates, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (discovery.DateCount, error) {
			var d discovery.DateCount
			err := r.Scan(&d.Date, &d.Count, &d.Free)
			return d, err
		})
	}
	if isInvalidParameterValue(err) {
		// If Postgres rejects a Go-validated IANA zone with SQLSTATE 22023
		// (e.g. its OS tzdata lags behind Go's tzdata), bucket in Go so a
		// valid IANA zone never fails the request.
		return s.releaseDatesInGo(ctx, q, layout, before)
	}
	return dates, err
}

func isInvalidParameterValue(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "22023"
}

// releaseDatesInGo buckets the SQL fast path's preferred editions in Go when
// Postgres rejects a Go-validated time zone name with SQLSTATE 22023.
func (s *Service) releaseDatesInGo(ctx context.Context, q *sel, layout, before string) ([]discovery.DateCount, error) {
	rows, err := s.readPool().Query(ctx, fmt.Sprintf(`SELECT DISTINCT ON (f.content_id) f.published_at, %s AS free
 FROM %s f WHERE %s AND f.published_at IS NOT NULL ORDER BY f.content_id, %s`, entitlement.PublicSQL("f"), s.t.facets, q.predicate(), preference), q.args)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	counts := map[string]discovery.DateCount{}
	for rows.Next() {
		var publishedAt time.Time
		var free bool
		if err := rows.Scan(&publishedAt, &free); err != nil {
			return nil, err
		}
		addReleaseDate(counts, publishedAt, free, q.loc, layout, before)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return sortReleaseDates(counts), nil
}

// settledReleaseDates counts hide-mode dates after the same preferred-edition
// selection and access settlement as List. All candidates must be settled
// before limiting buckets: a denied-only date must not consume a page or
// become its cursor.
func (s *Service) settledReleaseDates(ctx context.Context, q *sel, layout, before string) ([]discovery.DateCount, error) {
	counts := map[string]discovery.DateCount{}
	_, _, err := s.summaryRows(ctx, q.with("f.published_at IS NOT NULL", nil), order{}, nil, 0, false, func(row cardRow) {
		if row.PublishedAt == nil {
			return
		}
		addReleaseDate(counts, *row.PublishedAt, row.Access.Level == access.Public, q.loc, layout, before)
	})
	if err != nil {
		return nil, err
	}
	return sortReleaseDates(counts), nil
}

func addReleaseDate(counts map[string]discovery.DateCount, at time.Time, free bool, loc *time.Location, layout, before string) {
	date := at.In(loc).Format(layout)
	if before != "" && date >= before {
		return
	}
	d := counts[date]
	d.Date, d.Count = date, d.Count+1
	if free {
		d.Free++
	}
	counts[date] = d
}

func sortReleaseDates(counts map[string]discovery.DateCount) []discovery.DateCount {
	dates := make([]discovery.DateCount, 0, len(counts))
	for _, d := range counts {
		dates = append(dates, d)
	}
	slices.SortFunc(dates, func(a, b discovery.DateCount) int { return strings.Compare(b.Date, a.Date) })
	return dates
}
