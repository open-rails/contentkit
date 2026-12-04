package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/netip"
	"net/url"
	"os"
	"sync"
	"time"

	mediastore "github.com/open-rails/contentkit/internal/mediastore"

	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/jackc/pgx/v5/pgxpool"
	riverkit "github.com/open-rails/helpers/river"

	"github.com/open-rails/authkit"
	"github.com/open-rails/authkit/authtest"
	"github.com/open-rails/authkit/iam"

	contentkit "github.com/open-rails/contentkit"
	ckauth "github.com/open-rails/contentkit/adapters/authkit"
	"github.com/open-rails/contentkit/content"
	"github.com/open-rails/contentkit/internal/media/workqueue"
	"github.com/open-rails/contentkit/kinds"
	"github.com/open-rails/contentkit/media"
	"github.com/open-rails/contentkit/media/layout"
	mediaS3 "github.com/open-rails/contentkit/media/s3"
	"github.com/open-rails/contentkit/media/token"
)

// The deployment's names; compose.yaml gives the worker the same ones.
const (
	appID        = "00000000-0000-4000-8000-000000000202"
	schema       = "e2e" // ContentKit's tables
	authSchema   = "auth"
	riverSchema  = "e2e_river"        // ContentKit's own River
	authRiver    = "auth_river"       // AuthKit's own River
	workerSchema = "e2e_media_worker" // the media worker's River
	apiPrefix    = "/api/contentkit"
	// onUploadPrefix serves a second ContentKit whose uploads process as they
	// land, as a host splitting its mounts would.
	onUploadPrefix = "/api/contentkit-on-upload"
	// membersPrefix serves a ContentKit that takes nothing anonymous.
	membersPrefix = "/api/contentkit-members"
)

var mediaScope = layout.Scope{TenantID: accountTenantID, AppID: appID}

type harness struct {
	cleanupSignals func(context.Context) error
	pool           *pgxpool.Pool
	auth           *authkit.Client
	outbox         *authtest.Outbox
	store          *mediaS3.Store
	ck             *contentkit.Engine
	members        *contentkit.Engine // takes nothing anonymous
	onUpload       *contentkit.Engine // processes uploads as they land
	items          *items
	faults         *faults
	// Fixture views of ContentKit's storage, standing in for the media
	// worker: the registry, manifests and token ring.
	reg        *mediastore.Registry
	manifests  *mediastore.Manifests
	ring       token.Ring
	users      sync.Map // fixture account ID -> authenticated test user
	s3Endpoint *url.URL
	bucket     string
	origin     string
	media      string
}

// site is the content model: the items tests create (/__test/items) and
// blogs, each a content kind whose media live in its versions (kinds.json);
// comics and movies with traits, segments and every group
// kind; entity kinds that between them declare roles, free-text roles,
// attributes, order, parents, scopes and version-level memberships; a tier and a
// content filter.
var site = func() kinds.Config {
	one := kinds.VersionRules{Languages: "one"}
	grouped := []string{"tag", "artist", "series", "character", "voice_actor", "rail"}
	item := func(route, presentation string) kinds.Kind {
		return kinds.Kind{Route: route, Presentation: presentation, Versions: one, Entities: []string{"tag", "series", "character"}}
	}
	return kinds.Config{Channels: &kinds.Channels{Creation: "users"}, Languages: []string{"en", "de", "ja"}, Tiers: []string{"premium"}, TokenClaims: []string{"premium"}, ContentFilters: kinds.ContentFilters{AppliesTo: []string{"comic"}, Domains: []kinds.Domain{{Name: "main", Filters: []kinds.ContentFilter{{Entity: kinds.EntityRef{Kind: "tag", Slug: "gore"}, Visible: false}}}}}, Kinds: map[string]kinds.Kind{
		"gallery": item("g", "reader"), "album": item("album", "reader"), "note": item("note", "reader"),
		"file": item("file", "reader"), "video": item("v", "player"), "watch": item("watch", "player"), "abr": item("abr", "player"),
		blogKind: {Route: "blog", Presentation: "post", Versions: kinds.VersionRules{Languages: "one", Hidden: true}},
		"comic": {Route: "comics", Presentation: "reader", Versions: kinds.VersionRules{Languages: "one", Traits: []string{"colored", "uncensored"}},
			Segments: true, Entities: grouped, Sort: "newest",
			Attributes: map[string]kinds.Attribute{"format": {Type: "enum", Values: []string{"doujin", "manga"}, Filterable: true}}},
		"movie": {Route: "movies", Presentation: "player", Versions: kinds.VersionRules{Languages: "many", Traits: []string{"uncensored"}},
			Entities: []string{"tag", "series", "rail"}},
	},
		EntityKinds: map[string]kinds.EntityKind{
			"tag": {Route: "tag", MembershipScopes: []kinds.MembershipScope{kinds.VersionScope}},
			"artist": {Route: "artists", Roles: []string{"publisher"}, Attributes: map[string]kinds.Attribute{
				"artist_type": {Type: "enum", Values: []string{"artist", "circle", "company"}},
				"active":      {Type: "bool"}, "works": {Type: "int"}, "debut": {Type: "time"}, "link": {Type: "string"}}},
			"series":      {Route: "series", Ordered: true, Parent: "series"},
			"character":   {Route: "characters", ScopedBy: "series"},
			"voice_actor": {Route: "voice-actors", MembershipScopes: []kinds.MembershipScope{kinds.VersionScope}, FreeTextRoles: true},
			"rail":        {Ordered: true},
		}}
}

func newHarness(ctx context.Context, c config, mediaOrigin string) (_ *harness, err error) {
	h := &harness{items: newItems(), bucket: c.bucket, origin: c.origin, media: mediaOrigin}
	if h.s3Endpoint, err = url.Parse(c.s3Endpoint); err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			h.close()
		}
	}()
	if h.pool, err = openPool(ctx, c.dsn); err != nil {
		return nil, err
	}
	if h.auth, h.outbox, err = newAuth(ctx, c.origin, h.pool); err != nil {
		return nil, fmt.Errorf("authkit: %w", err)
	}
	if err := riverkit.ApplyMigrations(ctx, h.pool, riverkit.MigrationOptions{Schema: riverSchema}); err != nil {
		return nil, err
	}
	if h.store, err = openBucket(ctx, c); err != nil {
		return nil, err
	}
	registry, err := os.ReadFile(c.kinds)
	if err != nil {
		return nil, err
	}
	mc, err := media.ParseConfig(registry)
	if err != nil {
		return nil, err
	}
	mc.BaseURL = mediaOrigin
	mc, avatars, err := splitMedia(mc)
	if err != nil {
		return nil, err
	}

	// One ContentKit per mount, over one schema and app scope.
	tenantID, err := contentkit.ParseTenantID(accountTenantID)
	if err != nil {
		return nil, err
	}
	catalogID, err := contentkit.ParseAppID(appID)
	if err != nil {
		return nil, err
	}
	scope := contentkit.Scope{TenantID: tenantID, AppID: catalogID}
	permissionScope, err := h.auth.Scope(ctx, iam.GroupByID(appID))
	if err != nil {
		return nil, err
	}
	policy, err := ckauth.NewAuthorization(ctx, h.auth, ckauth.AuthorizationConfig{Scope: scope, Issuer: c.origin, AppScope: permissionScope})
	if err != nil {
		return nil, err
	}
	cfg := contentkit.Config{Scope: &scope, Accounts: &contentkit.AccountsConfig{Schema: "e2e_accounts", Avatars: avatars}, Database: contentkit.DatabaseConfig{Schema: schema, RiverSchema: riverSchema}, Content: site(),
		// Browsers reach the harness over loopback, as a host's proxy would:
		// a test names a signed-out visitor's address in X-Forwarded-For.
		TrustedProxies: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8"), netip.MustParsePrefix("::1/128")},
		Interactions: contentkit.InteractionsConfig{
			Anonymous: content.Anonymous{Comments: true, Reactions: true, Votes: true},
			// The suites test the bound; the default may change.
			CommentMaxLength: 400,
			// Generous for a shared suite; a test reaches the comment limit with its own account.
			Limits: contentkit.LimitsConfig{Comment: []contentkit.Rate{{Count: 20, Per: time.Minute}}},
		},
		Media: &contentkit.MediaConfig{Config: mc, WorkerSchema: workerSchema,
			// One-second token windows: a refreshed read signs a new token.
			Delivery:    contentkit.DeliveryConfig{SigningKey: c.tokenKey, Window: time.Second},
			CommitLimit: contentkit.RateLimitConfig{Disabled: true}, ReadLimit: contentkit.RateLimitConfig{Disabled: true},
			Issuance: contentkit.IssuanceConfig{Disabled: true}},
	}
	if h.cleanupSignals, err = prepareSignals(ctx, c, &cfg); err != nil {
		return nil, fmt.Errorf("signal fixture: %w", err)
	}
	deps := contentkit.Deps{Postgres: h.pool, Auth: h.auth.Authenticator(), Authorization: policy, Users: h.auth.UserInfo(), Store: h.store,
		Moderator: moderator{}, BodySanitizer: newPostHTML()}
	if deps.Scopes, err = ckauth.AppScopes(h.auth, scope); err != nil {
		return nil, err
	}
	// New never migrates: the three mounts share this schema and scope.
	if err = contentkit.MigratePostgres(ctx, h.pool, cfg, contentkit.MigrationOptions{Scopes: deps.Scopes}); err != nil {
		return nil, err
	}
	if err = contentkit.MigrateClickHouse(ctx, h.pool, cfg); err != nil {
		return nil, err
	}
	if h.ck, err = contentkit.New(ctx, cfg, deps); err != nil {
		return nil, err
	}
	members, onUpload := cfg, cfg
	members.Interactions.Anonymous = content.Anonymous{}
	uploading := *cfg.Media
	uploading.ProcessOnUpload = true
	onUpload.Media = &uploading
	if h.members, err = contentkit.New(ctx, members, deps); err != nil {
		return nil, err
	}
	if h.onUpload, err = contentkit.New(ctx, onUpload, deps); err != nil {
		return nil, err
	}

	fixture, err := cfg.MediaKinds()
	if err != nil {
		return nil, err
	}
	if h.reg, err = mediastore.NewRegistry(fixture, mediastore.Hooks{}); err != nil {
		return nil, err
	}
	accountStorage, _, err := cfg.AccountMedia()
	if err != nil {
		return nil, err
	}
	queue, err := workqueue.NewWithAccounts(h.pool, h.reg, workerSchema, accountStorage.WorkerSchema)
	if err != nil {
		return nil, err
	}
	cache, err := mediastore.NewPGCache(h.pool, schema, h.reg, mediastore.CacheOptions{Processes: queue})
	if err != nil {
		return nil, err
	}
	account, err := mediastore.NewPGCache(h.pool, accountStorage.Schema, h.reg, mediastore.CacheOptions{Processes: queue})
	if err != nil {
		return nil, err
	}
	if cache, err = mediastore.RouteCache(cache, account, (layout.Scope{TenantID: accountTenantID}).Partition()); err != nil {
		return nil, err
	}
	if h.manifests, err = mediastore.NewManifests(h.store, h.reg, mediastore.ManifestOptions{Written: cache.Record}); err != nil {
		return nil, err
	}
	signing, err := token.ParseKey(c.tokenKey)
	if err != nil {
		return nil, err
	}
	if h.ring, err = token.NewRing(signing, nil); err != nil {
		return nil, err
	}
	// Each library works its jobs on its own River, as one worker process would.
	if err := h.auth.Start(ctx); err != nil {
		return nil, err
	}
	for _, e := range []*contentkit.Engine{h.ck, h.members, h.onUpload} {
		if err := e.StartJobs(ctx); err != nil {
			return nil, err
		}
	}
	h.faults = newFaults(h)
	return h, nil
}

// The worker registry includes avatars; the engine config declares them separately.
func splitMedia(mc media.Config) (media.Config, *contentkit.AvatarsConfig, error) {
	for i, k := range mc.Kinds {
		if k.Name != mc.Avatars.Kind {
			continue
		}
		a := &contentkit.AvatarsConfig{Kind: &k, Preset: mc.Avatars.Preset}
		mc.Kinds = append(append([]media.Kind(nil), mc.Kinds[:i]...), mc.Kinds[i+1:]...)
		mc.Avatars = media.Avatars{}
		return mc, a, nil
	}
	return media.Config{}, nil, errors.New("worker registry has no avatar kind")
}

func (h *harness) close() {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, e := range []*contentkit.Engine{h.ck, h.members, h.onUpload} {
		if err := e.Close(ctx); err != nil {
			log.Printf("close contentkit: %v", err)
		}
	}
	if h.auth != nil {
		if err := h.auth.Close(ctx); err != nil {
			log.Printf("close authkit: %v", err)
		}
	}
	if h.cleanupSignals != nil {
		cleanup := h.cleanupSignals
		h.cleanupSignals = nil
		if err := cleanup(ctx); err != nil {
			log.Printf("drop signal fixture: %v", err)
		}
	}
	if h.pool != nil {
		h.pool.Close()
	}
}

// ref is the item's reference in its kind's namespace.
func openPool(ctx context.Context, dsn string) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, err
	}
	cfg.MaxConns = 40
	deadline := time.Now().Add(2 * time.Minute)
	for {
		pool, err := pgxpool.NewWithConfig(ctx, cfg)
		if err == nil {
			if err = pool.Ping(ctx); err == nil {
				return pool, nil
			}
			pool.Close()
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return nil, fmt.Errorf("postgres: %w", err)
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// openBucket opens the bucket, presigning for the app origin (/{bucket}/ is
// forwarded to MinIO there), and creates it once MinIO answers.
func openBucket(ctx context.Context, c config) (*mediaS3.Store, error) {
	store, err := mediaS3.New(mediaS3.Config{Bucket: c.bucket, Region: "us-east-1", Endpoint: c.s3Endpoint, PublicEndpoint: c.origin,
		AccessKeyID: c.s3Key, SecretAccessKey: c.s3Secret, UsePathStyle: true})
	if err != nil {
		return nil, err
	}
	admin := s3.New(s3.Options{Region: "us-east-1", BaseEndpoint: &c.s3Endpoint, UsePathStyle: true,
		Credentials: credentials.NewStaticCredentialsProvider(c.s3Key, c.s3Secret, "")})
	deadline := time.Now().Add(2 * time.Minute)
	for {
		_, err = admin.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: &c.bucket})
		var owned *types.BucketAlreadyOwnedByYou
		if err == nil || errors.As(err, &owned) {
			return store, store.Check(ctx)
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return nil, fmt.Errorf("minio: %w", err)
		}
		time.Sleep(250 * time.Millisecond)
	}
}
