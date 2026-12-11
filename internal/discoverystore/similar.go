package discoverystore

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/contentkit/contentref"
	discovery "github.com/open-rails/contentkit/discovery"
	entitlement "github.com/open-rails/contentkit/internal/entitlement"
	"github.com/open-rails/contentkit/internal/resolve"
)

// SimilarOptions select a pure-Postgres tag/entity-based similar list.
type SimilarOptions struct {
	discovery.Reader
	Filter
	CardEntities []string
	// Limit defaults to 12 and is capped at 50.
	Limit int
	// Summary counts omissions within the bounded candidate set.
	Summary bool
}

func similarLimit(n int) int {
	if n <= 0 {
		return 12
	}
	return min(n, 50)
}

// Similar lists contents like the anchor content that the reader's listing
// shows, of the anchor's kind unless the filter names one: those sharing its
// most specific entities (IDF-weighted) and its artist (pure PostgreSQL,
// rankings.Engine.Similar).
func (s *Service) Similar(ctx context.Context, anchorID string, o SimilarOptions) (discovery.ContentPage, error) {
	ctx = entitlement.WithMemo(ctx)
	empty := discovery.ContentPage{Contents: []discovery.Card{}}
	if err := contentref.ValidateID(anchorID); err != nil {
		return empty, fmt.Errorf("%w: content id: %w", ErrInvalid, err)
	}
	var kind string
	err := s.readPool().QueryRow(ctx, `SELECT kind FROM `+s.t.items+` WHERE tenant_id = $1 AND id = $2`, s.o.Tenant, anchorID).Scan(&kind)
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
	limit := similarLimit(o.Limit)
	candIDs, err := s.o.Rankings.Similar(ctx, o.Kind, anchorID)
	if err != nil {
		return empty, err
	}
	// Oversample candidates before visibility/filter admission.
	oversample := min(len(candIDs), max(limit*3, 60))
	considered := make([]string, 0, oversample)
	for _, id := range candIDs {
		if id == anchorID {
			continue
		}
		considered = append(considered, id)
		if len(considered) >= oversample {
			break
		}
	}
	var picks []pick
	if len(considered) > 0 {
		picks, err = s.pickAmong(ctx, q, considered)
		if err != nil {
			return empty, err
		}
	}
	if len(picks) > limit {
		picks = picks[:limit]
	}
	cards, err := s.cards(ctx, q, picks, cardOptions{chips: o.CardEntities})
	out := discovery.ContentPage{Contents: cards}
	if err == nil && o.Summary {
		sort, sortErr := s.parseSort(ctx, discovery.SortNewest, Filter{})
		if sortErr != nil {
			return out, sortErr
		}
		out.Summary, err = s.listingSummary(ctx, o.Filter, q, sort, &summaryCandidates{visible: considered, relaxed: considered, truncated: true})
	}
	return out, err
}
