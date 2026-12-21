package contentkit

import (
	"context"
	"errors"
	"fmt"
	"sync"

	mediastore "github.com/open-rails/contentkit/internal/mediastore"

	"github.com/jackc/pgx/v5"
	riverhelpers "github.com/open-rails/helpers/river"
	"github.com/riverqueue/river"

	"github.com/open-rails/contentkit/internal/jobhook"
	"github.com/open-rails/contentkit/media"
)

// queueContentKit is the queue of the engine's own jobs.
const queueContentKit = "contentkit"

// jobs is the engine's River composition: one per engine.
type jobs struct {
	e      *Engine
	mu     sync.Mutex
	client *river.Client[pgx.Tx]
}

// contribution is the engine's River composition: its own workers, queues and
// schedules, the catalog's and the publication service's.
func (j *jobs) contribution() riverhelpers.Contribution {
	e := j.e
	own := riverhelpers.NewContribution("contentkit", func(_ context.Context, cfg *river.Config) error {
		if e.erasureRecovery {
			return ErrErasureReplayRequired
		}
		workers := e.cfg.Jobs.MaxWorkers
		if workers <= 0 {
			workers = 2
		}
		if q, ok := cfg.Queues[queueContentKit]; ok && q.MaxWorkers < 1 {
			return fmt.Errorf("contentkit: queue %q needs workers", queueContentKit)
		} else if !ok {
			cfg.Queues[queueContentKit] = river.QueueConfig{MaxWorkers: workers}
		}
		if e.media != nil {
			if _, ok := cfg.Queues[mediastore.GCQueueName]; !ok {
				cfg.Queues[mediastore.GCQueueName] = river.QueueConfig{MaxWorkers: 2}
			}
			if err := river.AddWorkerSafely(cfg.Workers, &mediastore.GCWorker{Jobs: e.media.jobs}); err != nil {
				return err
			}
		}
		return nil
	}, func(_ context.Context, b riverhelpers.Binding) error {
		if b.Pool != e.pool {
			return errors.New("contentkit: River must use Deps.Postgres")
		}
		j.mu.Lock()
		j.client = b.Client
		j.mu.Unlock()
		return nil
	}, func() error {
		j.mu.Lock()
		j.client = nil
		j.mu.Unlock()
		return nil
	})
	var store media.Store
	if e.media != nil {
		store = e.media.store
	}
	parts := []riverhelpers.Contribution{own, e.catalog.RiverJobs(store, e.versions.WakeExhaustedReleases), e.versions.RiverJobs()}
	return riverhelpers.Group(parts...)
}

func init() {
	jobhook.Fleet = func(ctx context.Context, engine any, cfg *river.Config, extra ...riverhelpers.Contribution) (*river.Client[pgx.Tx], error) {
		e := engine.(*Engine)
		e.mu.Lock()
		defer e.mu.Unlock()
		if e.started || e.closed || e.erasureRecovery {
			return nil, errors.New("contentkit: the engine cannot start")
		}
		fleet, err := riverhelpers.NewWithSession(ctx, e.pool, e.session, cfg, append([]riverhelpers.Contribution{e.jobs.contribution()}, extra...)...)
		if err != nil {
			return nil, err
		}
		e.river, e.started = fleet, true
		return fleet, nil
	}
}
