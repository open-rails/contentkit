package discoverystore

import (
	"context"

	"github.com/google/uuid"

	"github.com/open-rails/contentkit/contentref"
	"github.com/open-rails/contentkit/internal/hub"
	"github.com/open-rails/contentkit/internal/readingstore"
)

// viewStates are the reader's standing with refs' works: opened, completed
// and disliked (pure PostgreSQL from reading_state and content_reactions).
func (s *Service) viewStates(ctx context.Context, reader uuid.UUID, refs []contentref.ContentRef) (map[contentref.ContentKey]hub.ViewState, error) {
	ids := make([]string, len(refs))
	for i, ref := range refs {
		ids[i] = ref.ContentID
	}
	rows, err := s.o.Pool.Query(ctx, `SELECT c.kind, c.id, coalesce(r.last_seen_at IS NOT NULL, false), coalesce(r.best_outcome = $4, false),
 EXISTS (SELECT 1 FROM `+s.t.reactions+` x WHERE x.tenant_id = $1 AND x.user_id = $5 AND x.content_id = c.id AND x.value < 0)
FROM `+s.t.items+` c LEFT JOIN `+s.t.reading+` r ON r.app_id = $2 AND r.subject = $3 AND r.content_id = c.id::uuid
WHERE c.tenant_id = $1 AND c.id = ANY($6)`, s.o.Tenant, s.app(), reader, readingstore.OutcomeComplete, reader.String(), ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[contentref.ContentKey]hub.ViewState{}
	for rows.Next() {
		var kind, id string
		var v hub.ViewState
		if err := rows.Scan(&kind, &id, &v.Seen, &v.Completed, &v.Disliked); err != nil {
			return nil, err
		}
		if v.Seen || v.Disliked {
			out[contentref.New(s.o.Tenant, kind, id).Key()] = v
		}
	}
	return out, rows.Err()
}
