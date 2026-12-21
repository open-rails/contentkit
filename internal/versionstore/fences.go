package versionstore

import (
	"context"
	"errors"
	"maps"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/open-rails/contentkit/internal/mediastore"
	versions "github.com/open-rails/contentkit/media/versions"
	"golang.org/x/sync/errgroup"
)

// SyncFences makes each target version's gateway fence follow the catalog:
// a version deleted itself or with its content serves nothing until restored.
// It reads the catalog, then writes the bucket with no transaction open (a
// manifest write records itself under the catalog's row locks). A catalog
// write racing a sync wakes the publication job again, whose next run syncs
// the newer state; an erased item stays erased.
func (s *Service) SyncFences(ctx context.Context, targets []versions.Target) error {
	if s.reg == nil || s.m.Jobs == nil {
		return nil
	}
	byContent := map[string][]string{} // nil: every version
	for _, t := range targets {
		vers, seen := byContent[t.Content]
		switch {
		case t.Version == "":
			byContent[t.Content] = nil
		case !seen || vers != nil:
			byContent[t.Content] = append(vers, t.Version)
		}
	}
	var failures error
	for _, content := range slices.Sorted(maps.Keys(byContent)) {
		failures = errors.Join(failures, s.syncFences(ctx, content, byContent[content]))
	}
	return failures
}

func (s *Service) syncFences(ctx context.Context, content string, vers []string) error {
	var kind string
	var deleted bool
	err := s.o.Pool.QueryRow(ctx, `SELECT kind,state='deleted' FROM `+s.t.items+` WHERE tenant_id=$1 AND id=$2`,
		s.o.Tenant, content).Scan(&kind, &deleted)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // purged: erasure fenced its versions for good
	} else if err != nil {
		return err
	}
	if k, err := s.reg.Kind(kind); err != nil || !k.Versions {
		return nil
	}
	rows, err := s.o.Pool.Query(ctx, `SELECT id,state='deleted' FROM `+s.t.versions+`
 WHERE tenant_id=$1 AND ($3::text[] IS NULL AND content_id=$2 OR id=ANY($3)) ORDER BY id`, s.o.Tenant, content, vers)
	if err != nil {
		return err
	}
	type version struct {
		ID      string
		Deleted bool
	}
	found, err := pgx.CollectRows(rows, pgx.RowToStructByPos[version])
	if err != nil {
		return err
	}
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(8)
	for _, v := range found {
		g.Go(func() error {
			ref, err := s.reg.Ref(kind, v.ID)
			if err != nil {
				return err
			}
			return s.m.Jobs.SetDeleted(gctx, ref, deleted || v.Deleted)
		})
	}
	return g.Wait()
}

// RebuildDeletedFences re-applies catalog deletions newer than a bucket
// snapshot, including drafts with no publication job and entities.
func RebuildDeletedFences(ctx context.Context, pool *pgxpool.Pool, schema string, jobs *mediastore.Jobs) error {
	reg := jobs.Manifests().Registry()
	scope := reg.Scope()
	q := func(table string) string { return pgxIdent(schema, table) }
	rows, err := pool.Query(ctx, `WITH app AS (
 SELECT app_id::text AS id FROM `+q("content_app_bindings")+` WHERE tenant_id=$1::uuid AND app_id=$2::uuid
)
SELECT c.kind, v.id, v.purge_claimed_at IS NOT NULL FROM app JOIN `+q("content_items")+` c ON c.tenant_id=app.id
 JOIN `+q("content_versions")+` v ON v.tenant_id=c.tenant_id AND v.content_id=c.id
 WHERE c.state='deleted' OR v.state='deleted'
UNION ALL
SELECT e.kind, e.id, e.media_purged_at IS NOT NULL FROM app JOIN `+q("content_entities")+` e ON e.tenant_id=app.id
 WHERE e.state='deleted'`, scope.TenantID, scope.AppID)
	if err != nil {
		return err
	}
	type deletion struct {
		Kind, ID string
		Erased   bool
	}
	deleted, err := pgx.CollectRows(rows, pgx.RowToStructByPos[deletion])
	if err != nil {
		return err
	}
	for _, d := range deleted {
		if _, err := reg.Kind(d.Kind); err != nil {
			continue // this kind has no media in the bucket
		}
		ref, err := reg.Ref(d.Kind, d.ID)
		if err != nil {
			return err
		}
		if d.Erased {
			err = jobs.Tombstone(ctx, ref)
		} else {
			err = jobs.SetDeleted(ctx, ref, true)
		}
		if err != nil {
			return err
		}
	}
	return nil
}
