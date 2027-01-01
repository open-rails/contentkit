package catalogstore

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/open-rails/authkit/auth"
	"github.com/open-rails/contentkit/access"
	catalog "github.com/open-rails/contentkit/catalog"
	"github.com/open-rails/contentkit/contentref"
	"github.com/open-rails/contentkit/entities"
	channelstore "github.com/open-rails/contentkit/internal/channelstore"
	"github.com/open-rails/contentkit/internal/domainpolicy"
	entitlement "github.com/open-rails/contentkit/internal/entitlement"
	entitystore "github.com/open-rails/contentkit/internal/entitystore"
	"github.com/open-rails/contentkit/internal/gate"
	"github.com/open-rails/contentkit/internal/locationpolicy"
	"github.com/open-rails/contentkit/internal/pglock"
	"github.com/open-rails/contentkit/internal/resolve"
	"github.com/open-rails/contentkit/internal/urlstore"
	"github.com/open-rails/contentkit/kinds"
	"github.com/open-rails/helpers/cache"
	eventpg "github.com/open-rails/helpers/eventlog/postgres"
)

// Querier is a pool or a transaction.
type Querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// Entities answers each version's effective entity ids (its content's
// memberships, its own and what they imply), read in q's transaction, and
// owner entities' cards: *entities.Store.
type Entities interface {
	EffectiveEntities(ctx context.Context, q entitystore.Querier, versionIDs []string) (map[string][]string, error)
	Cards(ctx context.Context, ids []entities.EntityID, o entitystore.CardOptions) ([]entities.EntityCard, error)
}

// Options configures a Store.
type Options struct {
	Pool *pgxpool.Pool
	// ReadPool is an optional read-only replica pool for public catalog reads.
	// Nil falls back to Pool. Editor/management and write-path reads use Pool.
	ReadPool *pgxpool.Pool
	// Locks takes the source locks; nil dials them with Pool's configuration.
	Locks  *pglock.Locks
	Schema string
	Tenant string
	// Kinds is the site's content model. Required.
	Kinds kinds.Config
	// Auth gates the routes and answers staff and owner-entity permissions.
	Auth auth.Authenticator
	// Gate answers viewers' entitlements; nil builds one without billing
	// (only free rules and claimed tiers open).
	Gate *entitlement.Gate
	// Entities answers effective entity ids for content_facets; nil: none. Wire
	// its Options.ContentChanged to Store.ContentChanged.
	Entities Entities
	Channels *channelstore.Store
	// Body sanitizes HTML bodies; nil strips every tag.
	Body catalog.HTMLSanitizer
	// DeletedRetention: see DefaultDeletedRetention.
	DeletedRetention time.Duration
	// EventRetention keeps committed facts independently of reader progress. Zero is fourteen days.
	EventRetention time.Duration
	// OnPurge records required application cleanup in the same transaction.
	OnPurge func(context.Context, pgx.Tx, []contentref.ContentRef) error
	// AfterPurge completes durable cross-store cleanup after local deletion.
	// It runs even when some local deletions failed, and retries via this sweep.
	AfterPurge func(context.Context) error
	// DomainPolicyCache optionally caches domainpolicy.Resolve lookups.
	DomainPolicyCache *domainpolicy.Cache
	// LocationPolicyCache optionally caches locationpolicy rule lookups.
	LocationPolicyCache *locationpolicy.Cache

	Now    func() time.Time
	Logger *slog.Logger
}

// Store is one tenant's catalog.
type Store struct {
	pool           *pgxpool.Pool
	readPool       *pgxpool.Pool
	locks          *pglock.Locks
	schema         string
	qs             string
	tenant         string
	cfg            kinds.Config
	t              tables
	guard          *gate.Gate
	accessG        *entitlement.Gate
	entities       Entities
	channels       *channelstore.Store
	body           catalog.HTMLSanitizer
	media          *Media
	publicationMu  sync.RWMutex
	publication    PublicationScheduler
	standing       catalog.Standing
	retention      time.Duration
	eventRetention time.Duration
	onPurge        func(context.Context, pgx.Tx, []contentref.ContentRef) error
	afterPurge     func(context.Context) error
	domainCache    *domainpolicy.Cache
	locationCache  *locationpolicy.Cache
	now            func() time.Time
	log            *slog.Logger
	totals         *cache.Cache[totalsKey, catalog.Total]
	codes          *urlstore.Store
	eventLog       *eventpg.Store
}

type tables struct {
	items, creators, versions, versionText, segments, facets    string
	entities, entityNames, memberships, prefs, counts, recounts string
	reactions, favorites, comments, accessHistory, views        string
}

func catalogTables(schema string) tables {
	q := func(name string) string { return pgx.Identifier{schema, name}.Sanitize() }
	return tables{items: q("content_items"), creators: q("content_creators"), versions: q("content_versions"),
		versionText: q("content_version_text"), segments: q("content_segments"), facets: q("content_facets"),
		entities: q("content_entities"), entityNames: q("content_entity_names"), memberships: q("content_memberships"),
		prefs: q("content_filter_prefs"), counts: q("content_interaction_counts"), recounts: q("content_import_recounts"),
		reactions: q("content_reactions"), favorites: q("content_favorites"), comments: q("content_comments"), accessHistory: q("content_access_history"),
		views: q("content_view_counts")}
}

// New validates opts and checks the schema has the catalog tables.
func New(ctx context.Context, opts Options) (*Store, error) {
	switch {
	case opts.Pool == nil:
		return nil, errors.New("catalog: Pool is required")
	case strings.TrimSpace(opts.Schema) == "" || strings.TrimSpace(opts.Tenant) == "":
		return nil, errors.New("catalog: Schema and Tenant are required")
	}
	if err := opts.Kinds.Validate(); err != nil {
		return nil, err
	}
	opts.Kinds = opts.Kinds.StorageModel()
	if opts.Locks == nil {
		opts.Locks = pglock.New(opts.Pool.Config())
	}
	if err := gate.Check(opts.Auth); err != nil {
		return nil, fmt.Errorf("catalog: Auth: %w", err)
	}
	readPool := opts.ReadPool
	if readPool == nil {
		readPool = opts.Pool
	}
	s := &Store{
		pool: opts.Pool, readPool: readPool, locks: opts.Locks, schema: opts.Schema, qs: pgx.Identifier{opts.Schema}.Sanitize(), tenant: opts.Tenant, cfg: opts.Kinds,
		t:     catalogTables(opts.Schema),
		guard: &gate.Gate{Auth: opts.Auth, Log: opts.Logger}, accessG: opts.Gate, entities: opts.Entities, channels: opts.Channels,
		body: opts.Body, retention: opts.DeletedRetention, eventRetention: opts.EventRetention, onPurge: opts.OnPurge, afterPurge: opts.AfterPurge,
		domainCache: opts.DomainPolicyCache, locationCache: opts.LocationPolicyCache,
		now: opts.Now, log: opts.Logger,
	}
	if s.accessG == nil {
		g, err := entitlement.NewGate(entitlement.GateConfig{Tenant: opts.Tenant, Kinds: opts.Kinds, Logger: opts.Logger})
		if err != nil {
			return nil, fmt.Errorf("catalog: %w", err)
		}
		s.accessG = g
	} else if s.accessG.Tenant() != opts.Tenant {
		return nil, fmt.Errorf("catalog: Gate tenant %q differs from %q", s.accessG.Tenant(), opts.Tenant)
	}
	if s.body == nil {
		s.body = stripTags{}
	}
	codes, codesErr := urlstore.New(urlstore.Options{Pool: opts.Pool, Schema: opts.Schema, Tenant: opts.Tenant})
	if codesErr != nil {
		return nil, fmt.Errorf("catalog: %w", codesErr)
	}
	s.codes = codes
	if s.eventRetention < 0 {
		return nil, errors.New("catalog: EventRetention must not be negative")
	}
	if s.eventRetention == 0 {
		s.eventRetention = catalog.DefaultEventRetention
	}
	if s.retention <= 0 {
		s.retention = catalog.DefaultDeletedRetention
	}
	if s.now == nil {
		s.now = time.Now
	}
	if s.log == nil {
		s.log = slog.Default()
	}
	if _, err := s.pool.Exec(ctx, `SELECT 1 FROM `+s.t.items+` LIMIT 0; SELECT 1 FROM `+s.t.facets+` LIMIT 0; SELECT epoch FROM `+s.qs+`.eventlog_streams LIMIT 0; SELECT boundary,recorded_at FROM `+s.qs+`.eventlog_events LIMIT 0; SELECT ordinal FROM `+s.qs+`.eventlog_pending LIMIT 0`); err != nil {
		return nil, fmt.Errorf("catalog: schema %q lacks the catalog tables (apply contentkit.Migrate): %w", s.schema, err)
	}
	var err error
	if s.eventLog, err = eventpg.New(s.pool, eventpg.Config{Schema: s.schema, Source: "contentkit", Scope: s.tenant, Retention: s.eventRetention, Now: s.now}); err != nil {
		return nil, fmt.Errorf("catalog: event log: %w", err)
	}
	var scopeExists bool
	if err = s.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM `+s.qs+`.eventlog_streams WHERE source='contentkit' AND scope=$1)`, s.tenant).Scan(&scopeExists); err != nil {
		return nil, fmt.Errorf("catalog: event log scope: %w", err)
	}
	if !scopeExists {
		if err = s.eventLog.EnsureScope(ctx); err != nil {
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != "25006" {
				return nil, fmt.Errorf("catalog: event log scope: %w", err)
			}
		}
	}
	if s.totals, err = cache.New(totalsPolicy, s.loadTotals); err != nil {
		return nil, err
	}
	return s, nil
}

// Close releases the totals cache.
func (s *Store) Close() {
	if s != nil && s.totals != nil {
		s.totals.Close()
	}
}

// BindStanding fills detail reads' viewer state from st; call it once,
// before serving.
func (s *Store) BindStanding(st catalog.Standing) { s.standing = st }

// reader returns the replica pool for public reads, or the primary pool for
// editor/management and post-mutation reads.
func (s *Store) reader(ctx context.Context) *pgxpool.Pool {
	if s.readPool != nil && !resolve.EditorRead(ctx) {
		return s.readPool
	}
	return s.pool
}

// fillStanding attaches a signed-in person's standing with each item and
// its versions, in one read.
func (s *Store) fillStanding(ctx context.Context, actor access.Actor, items []*catalog.Content) error {
	if s.standing == nil || !actor.Member() {
		return nil
	}
	var refs []contentref.ContentRef
	var into []**catalog.ViewerState
	for _, c := range items {
		if c == nil {
			continue
		}
		ref := s.Ref(c.Kind, c.ID)
		refs, into = append(refs, ref), append(into, &c.Viewer)
		for i := range c.Versions {
			refs, into = append(refs, ref.WithVersion(c.Versions[i].ID)), append(into, &c.Versions[i].Viewer)
		}
	}
	if len(refs) == 0 {
		return nil
	}
	got, err := s.standing.Standing(ctx, actor, refs)
	if err != nil {
		return err
	}
	for i := range got {
		*into[i] = &got[i]
	}
	return nil
}

// Ref is a content item's reference.
func (s *Store) Ref(kind, id string) contentref.ContentRef { return contentref.New(s.tenant, kind, id) }

// defaultLanguage is the site's first language.
func (s *Store) defaultLanguage() string { return s.cfg.Languages[0] }

func (s *Store) begin(ctx context.Context) (pgx.Tx, error) {
	return s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
}
