package discoverystore

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	discovery "github.com/open-rails/contentkit/discovery"
	"github.com/open-rails/contentkit/internal/edition"
	entitlement "github.com/open-rails/contentkit/internal/entitlement"
)

// DailyReleasesOptions selects a complete calendar-day window of releases.
type DailyReleasesOptions struct {
	discovery.Reader
	Filter
	// Days includes EndDate, or today; 10 by default, from 1 through 31.
	Days int
	// EndDate is an inclusive YYYY-MM-DD in TimeZone; today by default.
	// Future dates are rejected. Visibility is evaluated at the current time.
	EndDate string
	// TimeZone is an IANA zone, UTC by default.
	TimeZone     string
	CardEntities []string
}

func releaseWindow(now time.Time, days int, name, endDate string) (time.Time, time.Time, *time.Location, error) {
	if days == 0 {
		days = 10
	}
	if days < 1 || days > 31 {
		return time.Time{}, time.Time{}, nil, fmt.Errorf("%w: days must be from 1 through 31", ErrInvalid)
	}
	if name == "" {
		name = "UTC"
	}
	loc, err := zone(name)
	if err != nil {
		return time.Time{}, time.Time{}, nil, fmt.Errorf("%w: time_zone must name an IANA time zone", ErrInvalid)
	}
	local := now.In(loc)
	today := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, loc)
	through := today
	if endDate != "" {
		through, err = time.ParseInLocation(time.DateOnly, endDate, loc)
		if err != nil || through.Year() < 1 || through.After(today) {
			return time.Time{}, time.Time{}, nil, fmt.Errorf("%w: end_date must be a valid YYYY-MM-DD on or before today in time_zone", ErrInvalid)
		}
	}
	from := through.AddDate(0, 0, 1-days)
	if from.Year() < 1 {
		from = time.Date(1, 1, 1, 0, 0, 0, 0, loc)
	}
	return from, through, loc, nil
}

// Releases reads one complete window so clients can reveal more cards without
// additional API calls. It shares listing visibility, preferences and access.
func (s *Service) Releases(ctx context.Context, o DailyReleasesOptions) (discovery.DailyReleases, error) {
	ctx = entitlement.WithMemo(ctx)
	out := discovery.DailyReleases{Days: []discovery.ReleaseDay{}}
	now := s.now()
	from, through, loc, err := releaseWindow(now, o.Days, o.TimeZone, o.EndDate)
	if err != nil {
		return out, err
	}
	out.TimeZone, out.FromDate, out.ThroughDate = loc.String(), from.Format(time.DateOnly), through.Format(time.DateOnly)
	for day := through; !day.Before(from); day = day.AddDate(0, 0, -1) {
		out.Days = append(out.Days, discovery.ReleaseDay{Date: day.Format(time.DateOnly), Contents: []discovery.Card{}, FilteredEntities: []discovery.ReleaseFilteredEntity{}})
	}
	filter := o.Filter
	filter.ReleasedOn = ""
	filter.TimeZone = loc.String()
	q, err := s.compile(ctx, o.Reader, filter)
	if err != nil {
		return out, err
	}
	load := func(loadCtx context.Context) (discovery.DailyReleases, error) {
		res := out
		res.Days = make([]discovery.ReleaseDay, len(out.Days))
		for i, d := range out.Days {
			d.Contents = []discovery.Card{}
			d.FilteredEntities = []discovery.ReleaseFilteredEntity{}
			res.Days[i] = d
		}
		until := through.AddDate(0, 0, 1)
		got, err := s.releasePicks(loadCtx, q, from, until, now)
		if err != nil {
			return res, err
		}
		indices := make(map[string]int, len(res.Days))
		for i, day := range res.Days {
			indices[day.Date] = i
		}
		// Bound each hydration query, never the result. Every selected item is
		// returned, while a busy window does not become one oversized SQL array.
		const batchSize = 256
		visible := make([]string, 0, len(got))
		for offset := 0; offset < len(got); offset += batchSize {
			batch := got[offset:min(offset+batchSize, len(got))]
			picks := make([]pick, len(batch))
			dates := make(map[string]string, len(batch))
			for i, r := range batch {
				picks[i] = r.pick
				dates[r.content] = r.at.In(loc).Format(time.DateOnly)
			}
			cards, err := s.cards(loadCtx, q, picks, cardOptions{chips: o.CardEntities})
			if err != nil {
				return res, err
			}
			for _, card := range cards {
				visible = append(visible, card.ID)
				if i, ok := indices[dates[card.ID]]; ok {
					res.Days[i].Contents = append(res.Days[i].Contents, card)
				}
			}
		}
		if err := s.filteredReleases(loadCtx, &res, filter, q, visible, from, until, now); err != nil {
			return res, err
		}
		return res, nil
	}
	if canCacheReleases(o, q) {
		if key, kerr := releasesCacheKey(q, from, through, loc, o); kerr == nil {
			return s.releases.getOrLoad(ctx, key, s.now, load)
		}
	}
	return load(ctx)
}

type releasePick struct {
	pick
	at time.Time
}

// releasePicks applies feed-only publication and language constraints even to
// privileged readers, then selects the same preferred edition as card lists.
func (s *Service) releasePicks(ctx context.Context, q *sel, from, until, now time.Time) ([]releasePick, error) {
	pred := "f.published_at >= @r_from AND f.published_at < @r_until AND f.published_at <= @r_now AND " + edition.Open("f", "@r_now::timestamptz") + " AND NOT f.deleted"
	args := pgx.NamedArgs{"r_from": from, "r_until": until, "r_now": now}
	if q.reader.Language != "" {
		pred += " AND f.languages @> ARRAY[@r_language]::text[]"
		args["r_language"] = q.reader.Language
	}
	q = q.with(pred, args)
	rows, err := s.readPool().Query(ctx, fmt.Sprintf(`SELECT p.content_id, p.version_id, p.published_at FROM (
 SELECT DISTINCT ON (f.content_id) f.content_id, f.version_id, f.published_at
 FROM %s f WHERE %s ORDER BY f.content_id, %s) p
 ORDER BY p.published_at DESC, p.content_id DESC`, s.t.facets, q.predicate(), preference), q.args)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (releasePick, error) {
		var r releasePick
		err := row.Scan(&r.content, &r.version, &r.at)
		return r, err
	})
}
