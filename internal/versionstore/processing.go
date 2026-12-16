package versionstore

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/open-rails/contentkit/contentref"
	mediastore "github.com/open-rails/contentkit/internal/mediastore"
	"github.com/open-rails/contentkit/internal/pglock"
	versions "github.com/open-rails/contentkit/media/versions"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
)

// Recorded is the item cache's catalog hook (mediastore.CacheOptions Lock
// and Recorded) for versioned kinds: Lock takes the version's catalog rows,
// Recorded writes its media facts and wakes its release. A deleted manifest
// (a soft delete, a tombstone) needs neither, and its writer may hold those
// rows itself.
func Recorded(pool *pgxpool.Pool, locks *pglock.Locks, riverSchema, contentSchema string, registry *mediastore.Registry) (mediastore.CatalogHook, error) {
	if pool == nil || locks == nil || contentSchema == "" || registry == nil {
		return mediastore.CatalogHook{}, errors.New("versions: the recorded hook needs pool, locks, content schema and registry")
	}
	client, err := river.NewClient(riverpgxv5.New(pool), &river.Config{Schema: riverSchema})
	if err != nil {
		return mediastore.CatalogHook{}, err
	}
	service := func(ctx context.Context, tx pgx.Tx, item mediastore.Item, m *mediastore.Manifest) (*Service, versions.Target, bool, error) {
		ref, k := item.Ref(), item.Kind()
		if !k.Versions || m.Deleted != nil {
			return nil, versions.Target{}, false, nil
		}
		var catalog string
		scope := registry.Scope()
		if err := tx.QueryRow(ctx, `SELECT app_id::text FROM `+pgxIdent(contentSchema, "content_app_bindings")+`
 WHERE tenant_id=$1::uuid AND app_id=$2::uuid`, scope.TenantID, scope.AppID).Scan(&catalog); err != nil {
			return nil, versions.Target{}, false, err
		}
		s := publicationService(pool, locks, contentSchema, catalog, registry)
		s.client = client
		t, err := s.targetOf(ctx, tx, ref.ContentID)
		if errors.Is(err, ErrNotFound) {
			return nil, versions.Target{}, false, nil // the catalog no longer has it
		}
		return s, t, err == nil, err
	}
	return mediastore.CatalogHook{
		Prepare: func(ctx context.Context, tx pgx.Tx, item mediastore.Item, m *mediastore.Manifest) (func(context.Context, pgx.Tx) error, error) {
			s, t, ok, err := service(ctx, tx, item, m)
			if !ok || err != nil {
				return nil, err
			}
			if err := s.lockTarget(ctx, tx, t); err != nil {
				return nil, err
			}
			return func(ctx context.Context, tx pgx.Tx) error {
				var live bool
				err := tx.QueryRow(ctx, `SELECT (v.state='published' AND c.state='published') OR v.released FROM `+s.t.versions+` v
 JOIN `+s.t.items+` c ON c.tenant_id=v.tenant_id AND c.id=v.content_id WHERE v.tenant_id=$1 AND v.id=$2`,
					s.o.Tenant, t.Version).Scan(&live)
				if errors.Is(err, pgx.ErrNoRows) {
					return nil // the catalog no longer has it
				} else if err != nil {
					return err
				}
				if err := s.recordFacts(ctx, tx, item.Kind(), t, m); err != nil {
					return err
				}
				if !live {
					return nil
				}
				return mediastore.Wake(ctx, client, tx, releaseArgs{Version: t.Version},
					river.InsertOpts{Queue: QueueFor(s.o.Tenant), MaxAttempts: 25}, s.o.Now())
			}, nil
		},
	}, nil
}

// publicationService is the narrow storage/scheduling subset used by stock
// processors. It creates no authentication runtime or separate job handler.
func publicationService(pool *pgxpool.Pool, locks *pglock.Locks, schema, tenant string, reg *mediastore.Registry) *Service {
	q := func(name string) string { return pgxIdent(schema, name) }
	return &Service{o: Options{Pool: pool, Locks: locks, Schema: schema, Tenant: tenant, Now: time.Now}, reg: reg,
		t: tables{items: q("content_items"), versions: q("content_versions"), segments: q("content_segments"), entities: q("content_entities"), facets: q("content_facets")}}
}

// PrepareDerivatives prepares page order and automatic cover inputs inside the
// existing derivative attempt, reporting whether either step mutated the
// manifest. Drafts get the same preparation without publishing.
func PrepareDerivatives(pool *pgxpool.Pool, locks *pglock.Locks, schema string, manifests *mediastore.Manifests, uploads *mediastore.Uploads) func(context.Context, contentref.ContentRef) (bool, error) {
	return func(ctx context.Context, ref contentref.ContentRef) (bool, error) {
		reg := manifests.Registry()
		k, err := reg.Kind(ref.ContentKind)
		if err != nil {
			return false, err
		}
		if !k.Versions || k.Publish == nil {
			return false, nil
		}
		var tenant string
		scope := reg.Scope()
		if err := pool.QueryRow(ctx, `SELECT app_id::text FROM `+pgxIdent(schema, "content_app_bindings")+` WHERE tenant_id=$1::uuid AND app_id=$2::uuid`, scope.TenantID, scope.AppID).Scan(&tenant); err != nil {
			return false, err
		}
		s := publicationService(pool, locks, schema, tenant, reg)
		s.o.Logger = slog.Default()
		s.m = Media{Manifests: manifests, Uploads: uploads}
		t, err := s.targetOf(ctx, pool, ref.ContentID)
		if errors.Is(err, ErrNotFound) {
			return false, nil
		} else if err != nil {
			return false, err
		}
		selChanged, err := s.preparePageSelection(ctx, k, t)
		if err != nil && !errors.Is(err, mediastore.ErrNotFound) {
			return selChanged, err
		}
		coverChanged, err := s.applyCover(ctx, k, t)
		return selChanged || coverChanged, err
	}
}
