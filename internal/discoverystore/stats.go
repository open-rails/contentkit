package discoverystore

import (
	"context"
	"fmt"
	"net/http"

	"github.com/open-rails/contentkit/access"
	discovery "github.com/open-rails/contentkit/discovery"
	"github.com/open-rails/contentkit/internal/gate"
	"github.com/open-rails/contentkit/internal/httpapi"
	"github.com/open-rails/contentkit/internal/readingstore"
	"github.com/open-rails/contentkit/internal/subject"
)

var statsRoutes = []httpapi.Route[handler]{
	{Spec: httpapi.Spec{Method: httpapi.GET, Path: "/me/stats", Resource: "stats", Auth: httpapi.User,
		Doc:       "The signed-in reader's account statistics: the contents they finished per kind, their comments and the reactions those received, and elapsed access seconds per tier when billing supplies its history.",
		Responses: []httpapi.Reply{httpapi.OK(discovery.MyStats{})}}, Serve: httpapi.H(handler.myStats)},
}

func (h handler) myStats(w http.ResponseWriter, r *http.Request) {
	out, err := h.s.MyStats(r.Context(), gate.Actor(r.Context()))
	h.reply(w, r, out, err)
}

// MyStats reads a person's account statistics.
func (s *Service) MyStats(ctx context.Context, actor access.Actor) (discovery.MyStats, error) {
	out := discovery.MyStats{Completed: map[string]int64{}}
	if !actor.Member() {
		return out, fmt.Errorf("%w: account statistics need a signed-in person", ErrInvalid)
	}
	if s.o.Tenure != nil && len(s.o.Kinds.Tiers) > 0 {
		seconds, err := s.o.Tenure.Tenure(ctx, actor.AccountID(), s.o.Kinds.Tiers, s.o.Now())
		if err != nil {
			s.o.Logger.WarnContext(ctx, "discovery: access tenure unavailable", "err", err)
		} else {
			out.AccessSeconds = seconds
		}
	}
	if err := s.readPool().QueryRow(ctx, `SELECT count(*), coalesce(sum(likes), 0), coalesce(sum(dislikes), 0) FROM `+s.t.comments+`
 WHERE tenant_id = $1 AND user_id = $2 AND deleted_at IS NULL AND moderation = 'approved' AND NOT author_hidden`, s.o.Tenant, actor.AccountID()).Scan(
		&out.Comments, &out.CommentLikes, &out.CommentDislikes); err != nil {
		return out, err
	}
	for _, kind := range s.kindNames() {
		out.Completed[kind] = 0
	}
	who, ok := subject.Account(actor.AccountID())
	if !ok {
		return out, nil
	}
	rows, err := s.readPool().Query(ctx, `SELECT c.kind, count(*) FROM `+s.t.reading+` r JOIN `+s.t.items+` c ON c.tenant_id = $1 AND c.id = r.content_id::text
 WHERE r.app_id = $2 AND r.subject = $3 AND r.best_outcome = $4 GROUP BY c.kind`, s.o.Tenant, s.app(), who, readingstore.OutcomeComplete)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var kind string
		var n int64
		if err := rows.Scan(&kind, &n); err != nil {
			return out, err
		}
		if _, ok := out.Completed[kind]; ok {
			out.Completed[kind] = n
		}
	}
	return out, rows.Err()
}
