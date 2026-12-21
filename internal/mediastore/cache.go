package mediastore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/open-rails/contentkit/contentref"
	"github.com/open-rails/contentkit/internal/resolve"
	media "github.com/open-rails/contentkit/media"
	"github.com/open-rails/contentkit/media/layout"
	"github.com/open-rails/helpers/eventlog"
	eventpg "github.com/open-rails/helpers/eventlog/postgres"
)

// PGCache is the catalog's cache of item manifests: one content_media_items
// row per item (its revision, ETag, processing status and public images),
// written forward-only by Rev after every manifest write. Everything in it
// is rebuilt from the bucket (Rebuild); nothing about files is kept
// elsewhere in Postgres.
type PGCache struct {
	pool     *pgxpool.Pool
	readPool *pgxpool.Pool
	schema   string
	table    string
	reg      *Registry
	routes   map[string]*PGCache
	o        CacheOptions
}

// CacheOptions are what a recorded write sets off.
type CacheOptions struct {
	// ReadPool is an optional read-only replica pool for cache reads.
	// Nil falls back to the primary pool.
	ReadPool *pgxpool.Pool
	// Catalog locks the catalog rows before the cache row is locked and
	// returns a callback that writes catalog facts once the cache row advances.
	Catalog CatalogHook
	// Processes is told about items with work to do: a rebuild's, as commits
	// and processing jobs enqueue their own. Optional.
	Processes ProcessQueue
	// GC schedules collection of items with retired files; optional.
	GC GCQueue
	// Settle is the manifests' settle period (ManifestOptions.Settle).
	Settle time.Duration
	Now    func() time.Time
}

// CatalogHook is the catalog's part of recording a manifest.
type CatalogHook struct {
	// Prepare runs first in every recording transaction, before the item's row
	// is locked, and returns an optional callback invoked in the same
	// transaction if the item's revision advances.
	Prepare func(ctx context.Context, tx pgx.Tx, item Item, m *Manifest) (func(context.Context, pgx.Tx) error, error)
}

// NewPGCache caches items of reg in schema.
func NewPGCache(pool *pgxpool.Pool, schema string, reg *Registry, o CacheOptions) (*PGCache, error) {
	if pool == nil || schema == "" || reg == nil {
		return nil, errors.New("media: the item cache needs a pool, a schema and a registry")
	}
	if o.Settle <= 0 {
		o.Settle = DefaultSettle
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	readPool := o.ReadPool
	if readPool == nil {
		readPool = pool
	}
	return &PGCache{pool: pool, readPool: readPool, schema: schema, table: pgx.Identifier{schema, "content_media_items"}.Sanitize(), reg: reg, o: o}, nil
}

// RouteCache sends the account partition's items to account.
func RouteCache(app, account *PGCache, partition string) (*PGCache, error) {
	if app == nil || account == nil || app.pool != account.pool || partition == "" {
		return nil, errors.New("media: cache route needs one database and account partition")
	}
	copy := *app
	copy.routes = map[string]*PGCache{partition: account}
	return &copy, nil
}

func (c *PGCache) forTenant(tenant string) *PGCache {
	if q := c.routes[tenant]; q != nil {
		return q
	}
	return c
}

// Pool is the cache's database.
func (c *PGCache) Pool() *pgxpool.Pool { return c.pool }

// cacheRow is an item's cached facts.
type cacheRow struct {
	Rev     int64
	ETag    string
	State   string
	Deleted bool
	Images  []cachedImage
}

// Record caches m, ref's manifest as stored with etag, unless the row
// already holds this revision or a newer one. A row that moves forward runs
// Recorded in the same transaction, appends a processing event when the
// status changed, and then schedules processing and collection.
//
// A kind's defaults (its _default item) are no catalog item and have none of
// that. An app kind's are read from its bucket and not cached; an account
// kind's are, since every site of the tenant reads them here.
func (c *PGCache) Record(ctx context.Context, item Item, m *Manifest, etag string) error {
	return c.record(ctx, item, m, etag, false)
}

func (c *PGCache) record(ctx context.Context, item Item, m *Manifest, etag string, rebuild bool) error {
	k := item.Kind()
	defaults := item.Ref().ContentID == layout.DefaultID
	if defaults && !k.Account {
		return nil
	}
	c = c.forTenant(item.Ref().TenantID)
	ref := item.Ref()
	// Most writes find the row current. Rebuild compares the stored ETag
	// in the upsert, since a snapshot can contain an older revision.
	if !rebuild {
		var rev int64
		err := c.pool.QueryRow(ctx, `SELECT rev FROM `+c.table+` WHERE tenant_id=$1 AND content_kind=$2 AND content_id=$3`,
			ref.TenantID, ref.ContentKind, ref.ContentID).Scan(&rev)
		if err == nil && rev >= m.Rev {
			return nil
		} else if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
	}
	status := statusOf(k, m, media.EncodeStatus{})
	cached := k.publicImages(m)
	if defaults {
		cached = k.defaultImages(m)
	}
	images, err := json.Marshal(cached)
	if err != nil {
		return err
	}
	fact := media.ProcessingEvent{Kind: ref.ContentKind, ContentID: ref.ContentID, State: status.State,
		Uploads: status.Uploads, Archives: status.Archives, Presets: status.Presets, FailureCount: status.FailureCount}
	var advanced bool
	err = pgx.BeginFunc(ctx, c.pool, func(tx pgx.Tx) error {
		var onRecorded func(context.Context, pgx.Tx) error
		if c.o.Catalog.Prepare != nil && !defaults {
			var err error
			if onRecorded, err = c.o.Catalog.Prepare(ctx, tx, item, m); err != nil {
				return err
			}
		}
		var prev []byte
		err := tx.QueryRow(ctx, `SELECT status FROM `+c.table+` WHERE tenant_id=$1 AND content_kind=$2 AND content_id=$3 FOR UPDATE`,
			ref.TenantID, ref.ContentKind, ref.ContentID).Scan(&prev)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		var previous media.ProcessingEvent
		var previousErr error
		if prev != nil {
			previousErr = json.Unmarshal(prev, &previous)
		}
		fact := fact
		if k.Versions && !defaults {
			parent, err := c.versionParent(ctx, tx, ref)
			if err != nil {
				return err
			}
			if parent == "" && prev != nil {
				// A purged version keeps the parent its row recorded.
				if previousErr != nil {
					return previousErr
				}
				parent = previous.ContentID
			}
			fact.ContentID, fact.VersionID = parent, ref.ContentID
		}
		statusJSON, err := json.Marshal(fact)
		if err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `INSERT INTO `+c.table+` AS t
(tenant_id,content_kind,content_id,rev,etag,state,status,images,deleted,updated_at)
VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,now())
ON CONFLICT(tenant_id,content_kind,content_id) DO UPDATE
SET rev=EXCLUDED.rev,etag=EXCLUDED.etag,state=EXCLUDED.state,status=EXCLUDED.status,images=EXCLUDED.images,deleted=EXCLUDED.deleted,updated_at=now()
WHERE ($10 AND t.etag IS DISTINCT FROM EXCLUDED.etag) OR (NOT $10 AND t.rev < EXCLUDED.rev)`,
			ref.TenantID, ref.ContentKind, ref.ContentID, m.Rev, etag, status.State, statusJSON, images, m.Deleted != nil, rebuild)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		advanced = true
		if defaults {
			return nil
		}
		if onRecorded != nil {
			if err := onRecorded(ctx, tx); err != nil {
				return err
			}
		}
		if prev == nil && len(m.Files) == 0 || prev != nil && previousErr == nil && reflect.DeepEqual(previous, fact) {
			return nil
		}
		return c.appendProcessing(ctx, tx, ref, fact, statusJSON)
	})
	if err != nil || defaults || (!advanced && !rebuild) {
		return err
	}
	return c.followUp(ctx, item, m)
}

// followUp schedules what m still needs: processing and collection.
func (c *PGCache) followUp(ctx context.Context, item Item, m *Manifest) error {
	if c.o.Processes != nil && m.Deleted == nil && item.Kind().NeedsProcessing(m) {
		if err := c.o.Processes.Enqueue(ctx, ProcessJob{Ref: item.Ref(), Place: len(m.StagedNames()) > 0}); err != nil {
			return err
		}
	}
	if c.o.GC != nil {
		if at := nextCollection(m, c.o.Settle, c.o.Now().UTC()); !at.IsZero() {
			return c.o.GC.ScheduleGC(ctx, item.Ref(), at)
		}
	}
	return nil
}

func (c *PGCache) appendProcessing(ctx context.Context, tx pgx.Tx, ref contentref.ContentRef, fact media.ProcessingEvent, payload []byte) error {
	eventType := media.EventProcessingProgressed
	if fact.State != media.StateProcessing {
		eventType = media.EventProcessingCompleted
	}
	scope, err := processingEventScope(ctx, tx, c.schema, ref.TenantID)
	if err != nil {
		return err
	}
	var id string
	if err := tx.QueryRow(ctx, `SELECT nextval($1::regclass)::text`, pgx.Identifier{c.schema, "content_event_ids"}.Sanitize()).Scan(&id); err != nil {
		return err
	}
	log, err := eventpg.New(c.pool, eventpg.Config{Schema: c.schema, Source: "contentkit", Scope: scope})
	if err != nil {
		return err
	}
	return log.AppendTx(ctx, tx, eventlog.Event{ID: id, Source: "contentkit", Scope: scope, Type: eventType, Version: 1, OccurredAt: time.Now().UTC(),
		Subject: eventlog.Subject{Type: ref.ContentKind, ID: ref.ContentID}, Data: payload})
}

// versionParent is the content of the version ref names, read from the
// catalog; "" once the catalog no longer has it.
func (c *PGCache) versionParent(ctx context.Context, tx pgx.Tx, ref contentref.ContentRef) (string, error) {
	catalog, err := processingEventScope(ctx, tx, c.schema, ref.TenantID)
	if err != nil {
		return "", err
	}
	var parent string
	err = tx.QueryRow(ctx, `SELECT content_id FROM `+pgx.Identifier{c.schema, "content_versions"}.Sanitize()+` WHERE tenant_id=$1 AND id=$2`, catalog, ref.ContentID).Scan(&parent)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return parent, err
}

func processingEventScope(ctx context.Context, tx pgx.Tx, schema, namespace string) (string, error) {
	scope, scoped := layout.ScopeFromPartition(namespace)
	if !scoped || scope.AppID == "" {
		return namespace, nil
	}
	var catalog string
	err := tx.QueryRow(ctx, `SELECT app_id::text FROM `+pgx.Identifier{schema, "content_app_bindings"}.Sanitize()+` WHERE tenant_id=$1::uuid AND app_id=$2::uuid`, scope.TenantID, scope.AppID).Scan(&catalog)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("media: processing event has no catalog binding for %s", namespace)
	}
	return catalog, err
}

// read loads the cached rows of refs, keyed by ref.
func (c *PGCache) read(ctx context.Context, refs []contentref.ContentRef) (map[contentref.ContentKey]cacheRow, error) {
	out := map[contentref.ContentKey]cacheRow{}
	groups := map[*PGCache][]contentref.ContentRef{}
	for _, ref := range refs {
		q := c.forTenant(ref.TenantID)
		groups[q] = append(groups[q], ref)
	}
	for q, refs := range groups {
		cols := make([][]string, 3)
		for _, ref := range refs {
			for i, v := range []string{ref.TenantID, ref.ContentKind, ref.ContentID} {
				cols[i] = append(cols[i], v)
			}
		}
		p := q.readPool
		if p == nil || resolve.EditorRead(ctx) {
			p = q.pool
		}
		rows, err := p.Query(ctx, `SELECT t.tenant_id,t.content_kind,t.content_id,t.rev,t.etag,t.state,t.deleted,t.images
FROM unnest($1::text[],$2::text[],$3::text[]) AS k(tenant_id,content_kind,content_id)
JOIN `+q.table+` t USING (tenant_id,content_kind,content_id)`, cols[0], cols[1], cols[2])
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var tenant, kind, id string
			var row cacheRow
			var images []byte
			if err := rows.Scan(&tenant, &kind, &id, &row.Rev, &row.ETag, &row.State, &row.Deleted, &images); err != nil {
				rows.Close()
				return nil, err
			}
			if row.Images, err = decodeImages(images); err != nil {
				rows.Close()
				return nil, err
			}
			out[contentref.New(tenant, kind, id).Key()] = row
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// ETag is the manifest ETag recorded for item, "" when it has no row
// (ManifestOptions.Current).
func (c *PGCache) ETag(ctx context.Context, item Item) (string, error) {
	ref := item.Ref()
	if ref.ContentID == layout.DefaultID {
		return "", nil
	}
	q := c.forTenant(ref.TenantID)
	p := q.readPool
	if p == nil || resolve.EditorRead(ctx) {
		p = q.pool
	}
	var etag string
	err := p.QueryRow(ctx, `SELECT etag FROM `+q.table+` WHERE tenant_id=$1 AND content_kind=$2 AND content_id=$3`,
		ref.TenantID, ref.ContentKind, ref.ContentID).Scan(&etag)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return etag, err
}

// Forget drops ref's cached row: its item is gone from the catalog.
func (c *PGCache) ForgetTx(ctx context.Context, tx pgx.Tx, ref contentref.ContentRef) error {
	q := c.forTenant(ref.TenantID)
	_, err := tx.Exec(ctx, `DELETE FROM `+q.table+` WHERE tenant_id=$1 AND content_kind=$2 AND content_id=$3`,
		ref.TenantID, ref.ContentKind, ref.ContentID)
	return err
}

// nextCollection is when m next needs collecting: its earliest due or
// settling entry, or a day after its last write for the orphan pass.
func nextCollection(m *Manifest, settle time.Duration, now time.Time) time.Time {
	var next time.Time
	earlier := func(t time.Time) {
		if next.IsZero() || t.Before(next) {
			next = t
		}
	}
	for _, r := range m.Retired {
		if r.Deleting == nil {
			earlier(r.Due)
		} else {
			earlier(r.Deleting.Add(settle))
		}
	}
	if orphanPass := m.WrittenAt.Add(OrphanAge + time.Hour); orphanPass.After(now) {
		earlier(orphanPass)
	}
	return next
}
