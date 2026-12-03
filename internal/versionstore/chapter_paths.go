package versionstore

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/open-rails/contentkit/contentref"
	mediastore "github.com/open-rails/contentkit/internal/mediastore"
	media "github.com/open-rails/contentkit/media"
	"github.com/open-rails/contentkit/media/layout"
	versions "github.com/open-rails/contentkit/media/versions"
)

// WithChapterLocks runs fn, which authors chapter markers, once every target
// exists. Markers name virtual paths; a commit that renames or removes one
// validates against them in every attempt and moves them after it lands.
func (s *Service) WithChapterLocks(ctx context.Context, targets []versions.Target, fn func() error) error {
	vs, err := s.versions(ctx, s.o.Pool, targets)
	if err != nil {
		return err
	}
	for _, target := range targets {
		if _, ok := vs[target]; !ok {
			return ErrNotFound
		}
	}
	return fn()
}

func validateChapterPaths(ctx context.Context, q querier, table, tenant, version string, renames map[string]string, removed []string) error {
	if len(removed) == 0 {
		return nil
	}
	rows, err := q.Query(ctx, `SELECT start_page FROM `+table+` WHERE tenant_id=$1 AND version_id=$2 AND start_page IS NOT NULL`, tenant, version)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var marker string
		if err := rows.Scan(&marker); err != nil {
			return err
		}
		if next, ok := renames[marker]; ok {
			marker = next
		}
		if slices.Contains(removed, marker) {
			return fmt.Errorf("%w: %w", ErrInvalid, &media.UploadError{Code: media.CodeInvalid, Message: fmt.Sprintf("choose a new chapter start before removing %q", marker)})
		}
	}
	return rows.Err()
}

func applyChapterPaths(ctx context.Context, tx pgx.Tx, table, tenant, version string, renames map[string]string, removed []string) error {
	if err := validateChapterPaths(ctx, tx, table, tenant, version, renames, removed); err != nil {
		return err
	}
	if len(renames) == 0 {
		return nil
	}
	from := make([]string, 0, len(renames))
	for path := range renames {
		from = append(from, path)
	}
	slices.Sort(from)
	to := make([]string, len(from))
	for i, path := range from {
		to[i] = renames[path]
	}
	rows, err := tx.Query(ctx, `SELECT c.id,r.new_path FROM `+table+` c
 JOIN unnest($3::text[],$4::text[]) AS r(old_path,new_path) ON c.start_page=r.old_path
 WHERE c.tenant_id=$1 AND c.version_id=$2 FOR UPDATE OF c`, tenant, version, from, to)
	if err != nil {
		return err
	}
	type marker struct{ ID, Path string }
	markers, err := pgx.CollectRows(rows, pgx.RowToStructByPos[marker])
	if err != nil || len(markers) == 0 {
		return err
	}
	ids, paths := make([]string, len(markers)), make([]string, len(markers))
	for i, m := range markers {
		ids[i], paths[i] = m.ID, m.Path
	}
	// Release marker-name uniqueness within this transaction so a batch can
	// swap names without creating a transient duplicate. Numeric bounds are
	// only a temporary valid storage shape; authored markers remain paths.
	if _, err := tx.Exec(ctx, `UPDATE `+table+` SET start_page=NULL,start_index=0,end_index=1
 WHERE tenant_id=$1 AND version_id=$2 AND id=ANY($3)`, tenant, version, ids); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE `+table+` c SET start_page=r.path,start_index=NULL,end_index=NULL
 FROM unnest($3::text[],$4::text[]) AS r(id,path)
 WHERE c.tenant_id=$1 AND c.version_id=$2 AND c.id=r.id`, tenant, version, ids, paths)
	return err
}

func (s *Service) validatePathsChanged(ctx context.Context, ref contentref.ContentRef, renames map[string]string, removed []string) error {
	k, err := s.reg.Kind(ref.ContentKind)
	if err != nil || !k.Versions {
		return err
	}
	return validateChapterPaths(ctx, s.o.Pool, s.t.segments, s.o.Tenant, ref.ContentID, renames, removed)
}

func (s *Service) pathsChanged(ctx context.Context, ref contentref.ContentRef, renames map[string]string, removed []string) error {
	k, err := s.reg.Kind(ref.ContentKind)
	if err != nil || !k.Versions {
		return err
	}
	return pgx.BeginFunc(ctx, s.o.Pool, func(tx pgx.Tx) error {
		if err := applyChapterPaths(ctx, tx, s.t.segments, s.o.Tenant, ref.ContentID, renames, removed); err != nil {
			return err
		}
		t, err := s.targetOf(ctx, tx, ref.ContentID)
		if errors.Is(err, ErrNotFound) {
			return nil
		} else if err != nil {
			return err
		}
		return s.SchedulePublicationTx(ctx, tx, []versions.Target{t})
	})
}

// ChapterPathHooks installs the same marker contract in stock workers.
func ChapterPathHooks(pool *pgxpool.Pool, schema string, registry *mediastore.Registry, wake func(context.Context, pgx.Tx, contentref.ContentRef) error) mediastore.Hooks {
	table := pgxIdent(schema, "content_segments")
	tenant := func(ctx context.Context, q querier, ref contentref.ContentRef) (string, error) {
		kind, err := registry.Kind(ref.ContentKind)
		if err != nil || !kind.Versions {
			return "", err
		}
		if _, err := registry.Item(ref); err != nil {
			return "", err
		}
		partition := ref.TenantID
		if scope, scoped := layout.ScopeFromPartition(partition); scoped {
			if err := q.QueryRow(ctx, `SELECT app_id::text FROM `+pgxIdent(schema, "content_app_bindings")+` WHERE tenant_id=$1::uuid AND app_id=$2::uuid`, scope.TenantID, scope.AppID).Scan(&partition); err != nil {
				return "", err
			}
		}
		return partition, nil
	}
	return mediastore.Hooks{
		ValidatePathsChanged: func(ctx context.Context, ref contentref.ContentRef, renames map[string]string, removed []string) error {
			partition, err := tenant(ctx, pool, ref)
			if err != nil || partition == "" {
				return err
			}
			return validateChapterPaths(ctx, pool, table, partition, ref.ContentID, renames, removed)
		},
		PathsChanged: func(ctx context.Context, ref contentref.ContentRef, renames map[string]string, removed []string) error {
			return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
				partition, err := tenant(ctx, tx, ref)
				if err != nil || partition == "" {
					return err
				}
				if err := applyChapterPaths(ctx, tx, table, partition, ref.ContentID, renames, removed); err != nil {
					return err
				}
				if wake == nil {
					return errors.New("versions: chapter mutation needs durable publisher")
				}
				return wake(ctx, tx, ref)
			})
		},
	}
}
