package versionstore

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	riverhelpers "github.com/open-rails/helpers/river"
	"github.com/riverqueue/river"
)

// RiverJobs contributes the publication worker and queue to the host's
// River composition, beside media's own.
func (s *Service) RiverJobs() riverhelpers.Contribution {
	return riverhelpers.NewContribution("contentkit-publication", func(_ context.Context, cfg *river.Config) error {
		if s.o.MediaConfigured && s.m.Manifests == nil {
			return errors.New("versions: configured media must be bound before River jobs")
		}
		if err := s.addPublicationWorker(cfg.Workers); err != nil {
			return err
		}
		if _, ok := cfg.Queues[QueueFor(s.o.Tenant)]; !ok {
			cfg.Queues[QueueFor(s.o.Tenant)] = river.QueueConfig{MaxWorkers: 2}
		}
		return nil
	}, func(_ context.Context, b riverhelpers.Binding) error {
		if b.Pool != s.o.Pool {
			return errors.New("versions: River must use the service's pool")
		}
		s.mu.Lock()
		s.client = b.Client
		s.mu.Unlock()
		return nil
	}, func() error {
		s.mu.Lock()
		s.client = nil
		s.mu.Unlock()
		return nil
	})
}

func (s *Service) bound() (*river.Client[pgx.Tx], error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.client == nil {
		return nil, errors.New("versions: River jobs are not composed into a client")
	}
	return s.client, nil
}

// WakeExhaustedReleases gives discarded work one more attempt per maintenance
// pass. A later request or any unfinished job already owns that release.
func (s *Service) WakeExhaustedReleases(ctx context.Context, schema string) error {
	client := river.ClientFromContext[pgx.Tx](ctx)
	jobs := pgxIdent(schema, "river_job")
	return pgx.BeginFunc(ctx, s.o.Pool, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT j.id FROM `+jobs+` j
 JOIN `+s.t.versions+` v ON v.tenant_id=$1 AND v.id=j.args->>'version'
 JOIN `+s.t.items+` c ON c.tenant_id=v.tenant_id AND c.id=v.content_id
 WHERE j.kind=$2 AND j.queue=$3 AND j.state='discarded' AND j.attempt>=j.max_attempts
 AND v.state<>'deleted' AND c.state<>'deleted' AND (v.released OR v.state='published' AND c.state='published')
 AND NOT EXISTS (SELECT 1 FROM `+jobs+` other
   WHERE other.kind=j.kind AND other.queue=j.queue AND other.args @> jsonb_build_object('version',v.id)
   AND (other.id>j.id OR other.state NOT IN ('completed','cancelled','discarded')))
 ORDER BY j.finalized_at,j.id LIMIT 100 FOR UPDATE OF j SKIP LOCKED`,
			s.o.Tenant, (releaseArgs{}).Kind(), QueueFor(s.o.Tenant))
		if err != nil {
			return err
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
		if err != nil {
			return err
		}
		for _, id := range ids {
			if _, err := client.JobRetryTx(ctx, tx, id); err != nil {
				return err
			}
		}
		return nil
	})
}
