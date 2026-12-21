package contentkit

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"

	"github.com/open-rails/contentkit/internal/mediastore"

	versionstore "github.com/open-rails/contentkit/internal/versionstore"
)

// catalogMedia preserves the catalog's existing deletion-sweep seam while the
// Engine also owns entity/poll/account folders in the same routed media store.
type catalogMedia struct {
	*versionstore.Service
	engine *Engine
}

func (m catalogMedia) ResumeDeletes(ctx context.Context, limit int) (int, error) {
	n, err := m.engine.entities.PurgeFolders(ctx, limit)
	client, clientErr := river.ClientFromContextSafely[pgx.Tx](ctx)
	if clientErr != nil {
		return n, errors.Join(err, clientErr)
	}
	return n, errors.Join(err, m.engine.media.jobs.ScheduleDefaultGC(ctx, mediastore.RiverGC{Client: client}))
}
