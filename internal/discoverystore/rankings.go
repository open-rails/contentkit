package discoverystore

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/open-rails/contentkit/access"
	discovery "github.com/open-rails/contentkit/discovery"
	"github.com/open-rails/contentkit/internal/httpapi"
	"github.com/open-rails/contentkit/internal/rankings"
)

var rankingRoutes = []httpapi.Route[handler]{
	{Spec: httpapi.Spec{Method: httpapi.PUT, Path: "/rankings/{key}", Resource: "rankings", Auth: httpapi.Staff, Perm: string(access.RankingsWrite),
		Doc:       "Atomically replaces a ranking snapshot in PostgreSQL with externally computed ranked IDs (from a host or User Intelligence). An empty list clears the snapshot.",
		Request:   discovery.RankingSnapshotInput{},
		Responses: []httpapi.Reply{httpapi.NoContent}}, Serve: httpapi.H(handler.putRanking)},
}

func (h handler) putRanking(w http.ResponseWriter, r *http.Request) {
	var in discovery.RankingSnapshotInput
	if err := decode(r, &in); err != nil {
		h.fail(w, r, err)
		return
	}
	items, err := rankings.NormalizeSnapshotInput(in)
	if err != nil {
		if errors.Is(err, rankings.ErrInvalid) {
			err = fmt.Errorf("%w: %w", ErrInvalid, err)
		}
		h.fail(w, r, err)
		return
	}
	h.done(w, r, h.s.PutRankingSnapshot(r.Context(), r.PathValue("key"), items))
}

// PutRankingSnapshot atomically replaces the ranking snapshot for key.
func (s *Service) PutRankingSnapshot(ctx context.Context, key string, items []discovery.RankingSnapshotItem) error {
	if err := s.o.Rankings.PutSnapshot(ctx, key, items); err != nil {
		if errors.Is(err, rankings.ErrInvalid) {
			return fmt.Errorf("%w: %w", ErrInvalid, err)
		}
		return err
	}
	return nil
}
