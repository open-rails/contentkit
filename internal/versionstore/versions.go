package versionstore

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/open-rails/authkit/auth"
	"github.com/open-rails/contentkit/access"
	"github.com/open-rails/contentkit/contentref"
	entitlement "github.com/open-rails/contentkit/internal/entitlement"
	"github.com/open-rails/contentkit/internal/gate"
	mediastore "github.com/open-rails/contentkit/internal/mediastore"
	"github.com/open-rails/contentkit/internal/pglock"
	"github.com/open-rails/contentkit/internal/resolve"
	"github.com/open-rails/contentkit/kinds"
	"github.com/open-rails/contentkit/media"
	versions "github.com/open-rails/contentkit/media/versions"
	"github.com/redis/go-redis/v9"
	"github.com/riverqueue/river"
)

// Facets is the catalog callback for listing and publication updates.
type Facets interface {
	RefreshTx(ctx context.Context, tx pgx.Tx, vers []string) error
}

// Editions picks the version a content item opens for a request's viewer:
// the catalog's choice for its detail page.
type Editions interface {
	// Edition is the version content (its id or code) opens: version (an id or
	// code) when the viewer sees it live or edits it, else the default for the
	// request's language. found is false for content the viewer does not see.
	Edition(r *http.Request, content, version string) (t versions.Target, found bool, err error)
}

// Others answer the media kinds of neither contents nor groups: posts' and
// polls' images.
type Others interface {
	resolve.Resolver
	media.UploadAuthorizer
}

// Options configure a Service.
type Options struct {
	Tenant   string // the content tables' tenant
	Schema   string // ContentKit's schema
	Pool     *pgxpool.Pool
	ReadPool *pgxpool.Pool // optional read-only replica pool for public reads
	// Locks takes the source locks; nil dials them with Pool's configuration.
	Locks *pglock.Locks
	Kinds kinds.Config       // the site's content and entity kinds
	Auth  auth.Authenticator // the engine's: staff and group scope checks
	// MediaConfigured requires Bind before a release can run. A service without
	// media still owns publication requests, completed access and deadlines.
	MediaConfigured bool
	// AccountExists verifies avatar targets in this tenant's account directory.
	// Required.
	AccountExists func(context.Context, string) (bool, error)
	// Resolver decides versions ({kind, content, version}) for a viewer:
	// Visible (live, or edited by them), Accessible (opened by them) and
	// Editor.
	Resolver resolve.Resolver
	// Gate answers the tiers a viewer holds for download quotas; optional.
	Gate      *entitlement.Gate
	Facets    Facets
	Editions  Editions                // the catalog: which version a reader plan opens
	Others    Others                  // nil refuses every other kind
	Policy    versions.DownloadPolicy // the host's download policy; nil allows every download and marks none
	Downloads versions.Downloads
	// Redis shares download counts across replicas; nil keeps them per process.
	Redis  redis.UniversalClient
	Logger *slog.Logger
	Now    func() time.Time
}

// Media is the media runtime built over Service.Hooks.
type Media struct {
	Manifests *mediastore.Manifests
	Cache     *mediastore.PGCache
	Uploads   *mediastore.Uploads
	Jobs      *mediastore.Jobs
	Reader    *mediastore.Reader // signs file downloads; nil serves none
}

// Service owns publication for content versions and their optional media.
type Service struct {
	o   Options
	t   tables
	reg *mediastore.Registry
	m   Media
	dl  *quotas

	mu     sync.Mutex
	client *river.Client[pgx.Tx]
}

type tables struct {
	items, versions, segments, entities, facets string
}

// New validates o. When media is configured, build it with Hooks, then Bind it.
func New(o Options) (*Service, error) {
	if o.Tenant == "" || o.Schema == "" || o.Pool == nil || o.Resolver == nil || o.Facets == nil || o.Editions == nil || o.AccountExists == nil {
		return nil, errors.New("versions: Tenant, Schema, Pool, Resolver, Facets, Editions and AccountExists are required")
	}
	if o.Locks == nil {
		o.Locks = pglock.New(o.Pool.Config())
	}
	if err := o.Kinds.Validate(); err != nil {
		return nil, fmt.Errorf("versions: Kinds: %w", err)
	}
	if err := gate.Check(o.Auth); err != nil {
		return nil, fmt.Errorf("versions: Auth: %w", err)
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	q := func(t string) string { return pgxIdent(o.Schema, t) }
	s := &Service{o: o, t: tables{items: q("content_items"), versions: q("content_versions"), segments: q("content_segments"),
		entities: q("content_entities"), facets: q("content_facets")}}
	var err error
	if s.dl, err = newQuotas(o.Downloads, o.Tenant, o.Redis, o.Kinds.Tiers, o.Logger, o.Now); err != nil {
		return nil, err
	}
	return s, nil
}

// Hooks are media's hooks over the content model, for media.NewRegistry.
func (s *Service) Hooks() mediastore.Hooks {
	return mediastore.Hooks{Resolver: resolver{s}, CanUpload: uploads{s}, ValidatePathsChanged: s.validatePathsChanged, PathsChanged: s.pathsChanged, Failed: s.failed}
}

// Bind attaches the media runtime built over Hooks.
func (s *Service) Bind(m Media) error {
	if m.Manifests == nil || m.Cache == nil || m.Uploads == nil || m.Jobs == nil {
		return errors.New("versions: Bind needs Manifests, Cache, Uploads and Jobs")
	}
	s.m, s.reg = m, m.Manifests.Registry()
	return nil
}

// system is this package's own actor: its commits and ingests. No
// authenticator yields its kind.
var system = access.Actor{ID: "contentkit", Kind: "contentkit:system"}

func isSystem(a access.Actor) bool { return a.Kind == system.Kind && a.ID == system.ID && !a.Anonymous }

// ref is the media ref of a target of kind: its version's item.
func (s *Service) ref(kind string, t versions.Target) (contentref.ContentRef, error) {
	return s.reg.Ref(kind, t.Version)
}

// readPool returns the read-only replica pool when configured, else Pool.
func (s *Service) readPool() *pgxpool.Pool {
	if s.o.ReadPool != nil {
		return s.o.ReadPool
	}
	return s.o.Pool
}

// targetOf is the version vid names, with its parent read from the catalog:
// a version is named by its id alone. ErrNotFound when there is none.
func (s *Service) targetOf(ctx context.Context, q querier, vid string) (versions.Target, error) {
	t := versions.Target{Version: vid}
	if contentref.ValidateID(vid) != nil {
		return t, ErrNotFound
	}
	err := q.QueryRow(ctx, `SELECT content_id FROM `+s.t.versions+` WHERE tenant_id = $1 AND id = $2`, s.o.Tenant, vid).Scan(&t.Content)
	if errors.Is(err, pgx.ErrNoRows) {
		return t, ErrNotFound
	}
	return t, err
}

// decide resolves targets of kind for actor.
func (s *Service) decide(ctx context.Context, actor access.Actor, kind string, targets []versions.Target) (map[versions.Target]resolve.Resolution, error) {
	refs := make([]contentref.ContentRef, len(targets))
	for i, t := range targets {
		refs[i] = contentref.New(s.o.Tenant, kind, t.Content).WithVersion(t.Version)
	}
	got, err := s.o.Resolver.Resolve(ctx, refs, actor)
	if err != nil {
		return nil, err
	}
	out := make(map[versions.Target]resolve.Resolution, len(targets))
	for i, t := range targets {
		out[t] = got[refs[i].Key()]
	}
	return out, nil
}

// version is one version row and its content's kind.
type version struct {
	versions.Target
	Kind     string
	Language string
}

// versions loads the versions of targets that exist, found by version id
// and keyed by target.
func (s *Service) versions(ctx context.Context, q querier, targets []versions.Target) (map[versions.Target]version, error) {
	ids := make([]string, len(targets))
	for i, t := range targets {
		ids[i] = t.Version
	}
	rows, err := q.Query(ctx, `SELECT v.content_id, v.id, c.kind, v.languages[1] FROM `+s.t.versions+` v
JOIN `+s.t.items+` c ON c.tenant_id = $1 AND c.id = v.content_id
WHERE v.tenant_id = $1 AND v.id = ANY($2::text[])`, s.o.Tenant, ids)
	if err != nil {
		return nil, err
	}
	out := map[versions.Target]version{}
	for rows.Next() {
		var v version
		if err := rows.Scan(&v.Content, &v.Version, &v.Kind, &v.Language); err != nil {
			rows.Close()
			return nil, err
		}
		out[v.Target] = v
	}
	return out, rows.Err()
}

// one loads one version.
func (s *Service) one(ctx context.Context, t versions.Target) (version, error) {
	vs, err := s.versions(ctx, s.o.Pool, []versions.Target{t})
	if err != nil {
		return version{}, err
	}
	v, ok := vs[t]
	if !ok {
		return version{}, ErrNotFound
	}
	return v, nil
}

// published is a version's kind, which must publish.
func (s *Service) published(v version) (*mediastore.RegisteredKind, error) {
	k, err := s.reg.Kind(v.Kind)
	if err != nil || !k.Versions || k.Publish == nil {
		return nil, fmt.Errorf("%w: kind %q publishes no versions", ErrNotFound, v.Kind)
	}
	return k, nil
}

type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

var (
	// ErrNotFound is a content or version that does not exist, or that the
	// viewer may not see.
	ErrNotFound = errors.New("versions: not found")
)

var (
	// ErrNotReady is a version whose media is still processing or not yet published.
	ErrNotReady = errors.New("versions: media not ready")
)

var (
	// ErrNoDownload is a version without the file its kind's download
	// serves: nothing uploaded, or an upload that failed or was dropped.
	ErrNoDownload = errors.New("versions: no download")
)

var (
	// ErrForbidden is what the viewer sees but may not do.
	ErrForbidden = errors.New("versions: forbidden")
)

var (
	// ErrInvalid is a malformed request.
	ErrInvalid = errors.New("versions: invalid")
)

var (
	// errRetired is a publication an edit superseded while it was built.
	errRetired = errors.New("versions: publication retired")
)

func pgxIdent(schema, table string) string { return pgx.Identifier{schema, table}.Sanitize() }
