package discoverystore

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/contentkit/contentref"
	discovery "github.com/open-rails/contentkit/discovery"
	entitlement "github.com/open-rails/contentkit/internal/entitlement"
	"github.com/open-rails/contentkit/internal/rankings"
	"github.com/open-rails/contentkit/internal/resolve"
)

// RecommendationOptions select a similar or "for you" list.
type RecommendationOptions struct {
	discovery.Reader
	Filter
	CardEntities []string
	// Limit defaults to 12 and is capped at 50.
	Limit int
	// Summary counts omissions within the bounded recommendation candidates.
	Summary bool
}

// admission is Admit over the reader's visibility and filter, keeping the
// version each admitted content shows.
type admission struct {
	s          *Service
	q          *sel
	picked     map[string]pick
	candidates map[string]struct{}
}

func (a *admission) admit(ctx context.Context, refs []contentref.ContentRef) (map[contentref.ContentKey]bool, error) {
	ids := make([]string, len(refs))
	for i, r := range refs {
		ids[i] = r.ContentID
		if a.candidates != nil {
			a.candidates[r.ContentID] = struct{}{}
		}
	}
	picks, err := a.s.pickAmong(ctx, a.q, ids)
	if err != nil {
		return nil, err
	}
	kept := map[string]bool{}
	for _, p := range picks {
		a.picked[p.content], kept[p.content] = p, true
	}
	out := make(map[contentref.ContentKey]bool, len(refs))
	for _, r := range refs {
		out[r.Key()] = kept[r.ContentID]
	}
	return out, nil
}

func (a *admission) cards(ctx context.Context, hits []discovery.Hit, o RecommendationOptions) (discovery.ContentPage, error) {
	picks := make([]pick, 0, len(hits))
	for _, h := range hits {
		if p, ok := a.picked[h.ContentID]; ok {
			picks = append(picks, p)
		}
	}
	cards, err := a.s.cards(ctx, a.q, picks, cardOptions{chips: o.CardEntities})
	out := discovery.ContentPage{Contents: cards}
	if err == nil && o.Summary {
		ids := make([]string, 0, len(a.candidates))
		for id := range a.candidates {
			ids = append(ids, id)
		}
		sort, sortErr := a.s.parseSort(ctx, discovery.SortNewest, Filter{})
		if sortErr != nil {
			return out, sortErr
		}
		out.Summary, err = a.s.listingSummary(ctx, o.Filter, a.q, sort, &summaryCandidates{visible: ids, relaxed: ids, truncated: true})
	}
	return out, err
}

func recLimit(n int) int {
	if n <= 0 {
		return 12
	}
	return min(n, 50)
}

// Similar lists contents like the anchor content that the reader's listing
// shows, of the anchor's kind unless the filter names one: those sharing its
// most specific entities, rarer ones counting more, and its artist
// (rankings.Engine.Similar).
func (s *Service) Similar(ctx context.Context, anchorID string, o RecommendationOptions) (discovery.ContentPage, error) {
	ctx = entitlement.WithMemo(ctx)
	empty := discovery.ContentPage{Contents: []discovery.Card{}}
	who, known := s.reader(o.Reader)
	recs := s.recommender(who, known)
	if err := contentref.ValidateID(anchorID); err != nil {
		return empty, fmt.Errorf("%w: content id: %w", ErrInvalid, err)
	}
	var kind string
	err := s.o.Pool.QueryRow(ctx, `SELECT kind FROM `+s.t.items+` WHERE tenant_id = $1 AND id = $2`, s.o.Tenant, anchorID).Scan(&kind)
	if errors.Is(err, pgx.ErrNoRows) {
		return empty, ErrNotFound
	}
	if err != nil {
		return empty, err
	}
	anchor := contentref.New(s.o.Tenant, kind, anchorID)
	res, err := resolve.One(ctx, s.o.Resolver, anchor, o.Actor)
	if err != nil {
		return empty, err
	}
	if !res.Visible {
		return empty, ErrNotFound
	}
	if o.Kind == "" {
		o.Kind = kind
	}
	q, err := s.compile(ctx, o.Reader, o.Filter)
	if err != nil {
		return empty, err
	}
	a := &admission{s: s, q: q, picked: map[string]pick{}}
	if o.Summary {
		a.candidates = map[string]struct{}{}
	}
	hits, err := recs.Similar(ctx, anchor, discovery.SimilarOptions{Limit: recLimit(o.Limit), ContentKinds: []string{o.Kind}, Admit: a.admit})
	if err != nil {
		return empty, err
	}
	return a.cards(ctx, hits, o)
}

// Recommendations lists contents for the signed-in reader from their
// history, filled from what is popular lately, then ever, then newest, that
// their listing shows; seen and disliked content left out.
func (s *Service) Recommendations(ctx context.Context, o RecommendationOptions) (discovery.ContentPage, error) {
	ctx = entitlement.WithMemo(ctx)
	empty := discovery.ContentPage{Contents: []discovery.Card{}}
	if !o.Actor.Member() {
		return empty, fmt.Errorf("%w: recommendations need a signed-in reader", ErrInvalid)
	}
	who, known := s.reader(o.Reader)
	if !known {
		return empty, nil
	}
	recs := s.recommender(who, known)
	q, err := s.compile(ctx, o.Reader, o.Filter)
	if err != nil {
		return empty, err
	}
	a := &admission{s: s, q: q, picked: map[string]pick{}}
	if o.Summary {
		a.candidates = map[string]struct{}{}
	}
	hits, err := recs.Recommend(ctx, discovery.RecommendOptions{ContentKinds: s.searchKinds(o.Kind),
		Limit: recLimit(o.Limit), Backfill: s.newest(q), Admit: a.admit,
		Popular: func(ctx context.Context, kind string, limit int) ([]string, error) {
			return s.topPopular(ctx, o.Reader, kind, rankings.Days30, limit)
		}})
	if err != nil {
		return empty, err
	}
	return a.cards(ctx, hits, o)
}

// newest backfills a "for you" list with the newest contents q lists.
func (s *Service) newest(q *sel) discovery.Backfill {
	return func(ctx context.Context, kind string, exclude []string, limit int) ([]contentref.ContentRef, error) {
		o, err := s.parseSort(ctx, discovery.SortNewest, Filter{})
		if err != nil {
			return nil, err
		}
		sub := q.with("f.kind = @b_kind", pgx.NamedArgs{"b_kind": kind})
		if len(exclude) > 0 {
			sub = sub.with("NOT EXISTS (SELECT 1 FROM unnest(@b_exclude::text[]) AS e(id) WHERE e.id = f.content_id)",
				pgx.NamedArgs{"b_exclude": exclude})
		}
		picks, _, err := s.page(ctx, sub, o, "", limit, 0)
		if err != nil {
			return nil, err
		}
		out := make([]contentref.ContentRef, len(picks))
		for i, p := range picks {
			out[i] = contentref.New(s.o.Tenant, kind, p.content)
		}
		return out, nil
	}
}
