package contentkit

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"slices"
	"time"

	mediastore "github.com/open-rails/contentkit/internal/mediastore"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/open-rails/authkit/auth"
	"github.com/open-rails/authkit/userinfo"
	"github.com/open-rails/helpers/notify"
	"github.com/redis/go-redis/v9"

	"github.com/open-rails/contentkit/access"
	"github.com/open-rails/contentkit/catalog"
	"github.com/open-rails/contentkit/content"
	"github.com/open-rails/contentkit/entities"
	"github.com/open-rails/contentkit/kinds"
	"github.com/open-rails/contentkit/media"
	"github.com/open-rails/contentkit/media/avatar"
	"github.com/open-rails/contentkit/media/versions"
)

// Config is the engine's configuration: plain data.
type Config struct {
	// GeoIPCityPath optionally names a GeoLite2-City .mmdb file.
	GeoIPCityPath string `yaml:"geoip_city_path" json:"geoip_city_path"`
	// TrustedProxies are the proxies in front of the routes (an ingress, a
	// load balancer). A request from one names its client in Forwarded or
	// X-Forwarded-For, read right to left past trusted hops; a malformed
	// chain is 400. Empty, the peer is the client: a host that rewrites
	// Request.RemoteAddr itself leaves it empty.
	TrustedProxies []netip.Prefix `yaml:"trusted_proxies,omitempty" json:"trusted_proxies,omitempty"`
	// Scope is the business and app this engine serves. It is a trusted
	// deployment binding, not request authorization. Required.
	Scope    *Scope         `yaml:"scope" json:"scope"`
	Database DatabaseConfig `yaml:"database" json:"database"`
	// Content is the site's content model: languages, tiers, content kinds
	// (commentable and indexed) and entity kinds. Required.
	Content kinds.Config `yaml:"content" json:"content"`
	// Interactions are what comments, reactions, and favorites allow.
	Interactions InteractionsConfig `yaml:"interactions" json:"interactions"`
	// Media is the media registry and how it is served; nil runs without
	// media (no upload or media route groups).
	Media *MediaConfig `yaml:"media" json:"media"`
	// Accounts declares one shared account space for avatars and account
	// erasure records.
	// It does not combine this site's content catalog with any other site's.
	Accounts *AccountsConfig `json:"accounts,omitempty" yaml:"accounts,omitempty"`
	avatars  *AvatarsConfig  // Accounts.Avatars with its account kind, set by withAccounts

	// Jobs sizes the engine's River queue.
	Jobs JobsConfig `yaml:"jobs" json:"jobs"`
	// EventRetention keeps catalog facts independently of readers; zero is fourteen days.
	EventRetention time.Duration `yaml:"event_retention,omitempty" json:"event_retention,omitempty"`
}

// DatabaseConfig names the Postgres schemas New validates or migrates; the
// pool's role owns them. Shared account metadata may use its separately configured schema.
type DatabaseConfig struct {
	// SkipMigrations makes New validate storage read-only. Hosts then run
	// MigratePostgres/MigrateClickHouse from their explicit migration command.
	// False preserves the existing embedded startup migration behavior.
	SkipMigrations bool `yaml:"skip_migrations" json:"skip_migrations"`
	// Schema holds ContentKit's tables. Empty is "contentkit".
	Schema string `yaml:"schema" json:"schema"`
	// RiverSchema holds the River tables ContentKit's jobs run in; empty is
	// Schema plus "_river". ContentKit's own River client uses it; no host
	// job runs there.
	RiverSchema string `yaml:"river_schema" json:"river_schema"`
}

// InteractionsConfig configures the content module.
type InteractionsConfig struct {
	// Anonymous is what signed-out visitors may do; zero lets them only read.
	Anonymous content.Anonymous `yaml:"anonymous" json:"anonymous"`
	// CommentMaxLength is the longest comment in characters; 0 is the default.
	CommentMaxLength int `yaml:"comment_max_length" json:"comment_max_length"`
	// DuplicateWindow refuses identical comments within this duration; zero disables it.
	DuplicateWindow time.Duration `yaml:"duplicate_window" json:"duplicate_window"`
	// Limits are the per-actor rate limits, shared through Deps.Redis;
	// Engine.Client has none.
	Limits LimitsConfig `yaml:"limits" json:"limits"`
	// ModeratorTimeout bounds one moderation call (default 5s);
	// ModeratorCooldown is how long writes are held after it failed
	// repeatedly (default 30s).
	ModeratorTimeout  time.Duration `yaml:"moderator_timeout" json:"moderator_timeout"`
	ModeratorCooldown time.Duration `yaml:"moderator_cooldown" json:"moderator_cooldown"`
}

// LimitsConfig is content.Limits as data: nil rates take the defaults.
type LimitsConfig struct {
	Disabled        bool   `yaml:"disabled" json:"disabled"`
	Comment         []Rate `yaml:"comment" json:"comment"`
	CommentReaction []Rate `yaml:"comment_reaction" json:"comment_reaction"`
	Reaction        []Rate `yaml:"reaction" json:"reaction"`
	Favorite        []Rate `yaml:"favorite" json:"favorite"`
}

// Rate is Count actions per Per.
type Rate struct {
	Count int           `yaml:"count" json:"count"`
	Per   time.Duration `yaml:"per" json:"per"`
}

// MediaConfig is the media registry (media.Config, rooted at the engine's
// Scope; content kinds' media are their versions', and each entity kind
// gains cover media, media.ForContent) and how ContentKit serves it.
type MediaConfig struct {
	media.Config `yaml:",inline"`
	// WorkerSchema holds the media worker's queue (cmd/media-worker's
	// MEDIA_WORKER_SCHEMA); empty is Database.Schema plus "_media_worker".
	WorkerSchema string         `yaml:"worker_schema" json:"worker_schema"`
	Delivery     DeliveryConfig `yaml:"delivery" json:"delivery"`
	// ProcessOnUpload has the SDK commit each upload as soon as it lands.
	ProcessOnUpload bool `yaml:"process_on_upload" json:"process_on_upload"`
	// HostCommitJobClass lets a dedicated import engine use media.VideoBackfill
	// for commits made through Engine.Client. Empty uses normal priority.
	HostCommitJobClass media.VideoJobClass `yaml:"-" json:"-"`
	// CommitLimit limits each uploader's commits; ReadLimit each viewer's
	// reads, never Engine.Client's. Zero takes media's defaults; Deps.Redis
	// shares them.
	CommitLimit RateLimitConfig `yaml:"commit_limit" json:"commit_limit"`
	ReadLimit   RateLimitConfig `yaml:"read_limit" json:"read_limit"`
	// Issuance limits the items each viewer opens per hour.
	Issuance IssuanceConfig `yaml:"issuance" json:"issuance"`
	// Downloads are the version download quotas (anonymous, user, tiers)
	// and how long a file download's URL lasts; Deps.Redis shares them.
	Downloads versions.Downloads `yaml:"downloads" json:"downloads"`
}

// AvatarsConfig is people's avatars, keyed by the auth subject and shown
// beside comment authors and in moderation lists from the tenant account
// item cache, else the kind's default. Of the sites sharing an account
// store, one holds them and the defaults: the primary. Another sets Primary
// and keeps none: its people's avatar uploads, edits and editor reads go to
// the primary with Key, its media host serves the primary's files (its
// gateway Route's accounts names the primary's bucket, where they are under
// _accounts/), and the primary's AnonymizeAccount erases them.
type AvatarsConfig struct {
	// Kind is the avatar kind; nil is avatar.User() (accounts/user).
	Kind *media.Kind `yaml:"kind" json:"kind"`
	// Preset is the kind's public preset people are shown with; empty is
	// "avatar".
	Preset string `yaml:"preset" json:"preset"`
	// Primary is the primary's ContentKit API base, as its routes are
	// mounted ("https://doujins.dev/api/v1/contentkit"); empty: this engine
	// is the primary.
	Primary string `yaml:"primary" json:"primary"`
	// Key is an API key of the primary's auth holding root:avatars:write
	// (access.AvatarsWrite). A secret: the server reads it from the
	// environment. Required with Primary.
	Key string `yaml:"key" json:"key"`
}

// MediaKinds is the media registry Config.Media serves, scoped to the app: content kinds' media are their versions', each entity kind
// gains cover media (media.ForContent), and the avatar primary holds the
// avatar kind (Config.Accounts.Avatars). The media worker
// runs it from MediaRegistry's JSON.
func (c Config) MediaKinds() (media.Config, error) {
	c.Content = c.Content.StorageModel()
	var err error
	c, _, err = c.withScope()
	if err != nil {
		return media.Config{}, err
	}
	c, err = c.withAccounts()
	if err != nil {
		return media.Config{}, err
	}
	if c.Media == nil {
		return media.Config{}, errors.New("contentkit: Config.Media is not set")
	}
	mc := c.Media.Config
	if mc.Avatars != (media.Avatars{}) {
		return media.Config{}, errors.New("contentkit: people's avatars are Config.Accounts.Avatars, not Config.Media.Avatars")
	}
	for _, k := range mc.Kinds {
		if k.Account {
			return media.Config{}, fmt.Errorf("contentkit: kind %q: account media is Config.Accounts.Avatars', held by the avatar primary", k.Name)
		}
	}
	if a := c.avatars; a != nil && a.Primary == "" {
		kind, preset := a.kind()
		kind.Account = true
		mc.Kinds = append(slices.Clone(mc.Kinds), kind)
		mc.Avatars = media.Avatars{Kind: kind.Name, Preset: preset}
	}
	return media.ForContent(mc, c.Content)
}

// kind is the avatar kind and preset, with their defaults.
func (a *AvatarsConfig) kind() (media.Kind, string) {
	kind, preset := avatar.User(), cmp.Or(a.Preset, "avatar")
	if a.Kind != nil {
		kind = *a.Kind
	}
	return kind, preset
}

// DeliveryConfig is how viewers with access present their item token to the
// media gateway.
type DeliveryConfig struct {
	// Mode is "url" (the default) or "cookie".
	Mode string `yaml:"mode" json:"mode"`
	// CookieDomain is the site's registrable domain; required in cookie mode.
	CookieDomain string `yaml:"cookie_domain" json:"cookie_domain"`
	// SigningKey is the media gateway's current token key, "{kid}:{base64
	// secret}"; PreviousKey the one it still verifies, as the engine does for
	// ZIP download tickets and multipart upload tickets signed before a
	// rotation. A secret: the server reads it from the environment. Required.
	SigningKey  string `yaml:"signing_key" json:"signing_key"`
	PreviousKey string `yaml:"previous_key" json:"previous_key"`
	// TTL is the minimum token lifetime and Window its rounding; zero takes
	// media's defaults.
	TTL    time.Duration `yaml:"ttl" json:"ttl"`
	Window time.Duration `yaml:"window" json:"window"`
}

// RateLimitConfig is media.RateLimit as data.
type RateLimitConfig struct {
	PerSecond float64 `yaml:"per_second" json:"per_second"`
	Burst     int     `yaml:"burst" json:"burst"`
	Disabled  bool    `yaml:"disabled" json:"disabled"`
}

// IssuanceConfig is media.Issuance as data.
type IssuanceConfig struct {
	PerHour          int  `yaml:"per_hour" json:"per_hour"`
	AnonymousPerHour int  `yaml:"anonymous_per_hour" json:"anonymous_per_hour"`
	Disabled         bool `yaml:"disabled" json:"disabled"`
}

// JobsConfig sizes the engine's own River queue.
type JobsConfig struct {
	// MaxWorkers is the queue's concurrency; 0 is 2.
	MaxWorkers int `yaml:"max_workers" json:"max_workers"`
}

// Deps is everything the engine reaches outside its process: connections and
// providers. The host owns each; Close leaves them open.
type Deps struct {
	// Postgres is the pool ContentKit's schemas live in. Required. With
	// PostgresSession it may be a transaction-pooling PgBouncer; its
	// DefaultQueryExecMode is then cache_describe, exec or simple_protocol.
	Postgres *pgxpool.Pool
	// PostgresRead is an optional read-only replica pool used for read-only
	// discovery, catalog, entity, comment, code and ranking queries. Nil falls
	// back to Postgres. Mutations and post-mutation reads always use Postgres.
	PostgresRead *pgxpool.Pool
	// PostgresSession is a direct configuration of the same database and
	// role, without the pooler, for what needs a session: advisory locks held
	// across transactions, River's LISTEN and migrations. ContentKit dials and
	// closes those connections itself. Nil dials them with Postgres's
	// configuration, which must then be direct.
	PostgresSession *pgxpool.Config
	// Redis shares rate limits, issuance counts, and ranking snapshot caches
	// across replicas; nil keeps them per process.
	Redis redis.UniversalClient

	// Auth says who a request is (authkit/auth; AuthKit's
	// ak.Authenticator()). Required.
	Auth auth.Authenticator
	// Authorization binds verified identities and permissions to Scope.
	// Required.
	Authorization Authorization
	// Users is the directory (authkit/userinfo; AuthKit's ak.UserInfo()):
	// authors' names. It must be restricted to Scope.TenantID
	// (AuthKit's ForTenant client); it also verifies privileged avatar targets.
	// Nil shows authors by id and refuses avatar edits. The inbox checks
	// notification recipients against the host's own directory.
	Users userinfo.Lookup
	// Notifications publishes native notices to the host's inbox: User
	// Intelligence's producer for ContentKit on an inbox in ContentKit's
	// database (inbox.Inbox.Publisher), joining each content transaction. An
	// inbox elsewhere would need ContentKit's own delivery job. Nil publishes
	// none; ContentKit keeps no inbox, receipts or inbox routes.
	Notifications notify.Publisher
	// Billing is the site's OpenRails merchant (adapters/openrails.Billing
	// over an embedded engine or the remote client): held entitlement keys
	// and prices, free grants. Nil holds no keys and sells nothing.
	Billing access.Billing
	// Scopes provisions and retires the AuthKit groups of auth_scope entity
	// kinds (adapters/authkit.Scopes over an AuthKit client); nil leaves
	// auth_scope to staff.
	Scopes entities.Scopes

	// Store is the media bucket; required with Config.Media.
	Store media.Store
	// Downloads is the host's download policy: whether a viewer may
	// download a version now, and the pages of a page download it marks.
	// Nil allows every download the access gate and quotas let through and
	// marks none.
	Downloads versions.DownloadPolicy

	// Moderator screens comments; nil publishes every comment.
	Moderator content.ContentModerator
	// ProviderDataEraser erases what a retaining Moderator
	// keeps; required with one.
	ProviderDataEraser content.ProviderDataEraser
	// TextProcessor processes comment text on write; readers render it as
	// text. Nil trims whitespace.
	TextProcessor content.TextProcessor
	// BodySanitizer makes content bodies safe to render as HTML, keeping
	// "contentkit:" image references. Nil strips every tag.
	BodySanitizer catalog.HTMLSanitizer

	// Clock is the time; nil is time.Now.
	Clock func() time.Time
	// Logger; nil is slog.Default().
	Logger *slog.Logger
}

// MediaRegistry is MediaKinds validated and normalized as JSON: the
// media worker's MEDIA_KINDS_FILE (`contentkit media-config` prints it).
func (c Config) MediaRegistry() ([]byte, error) {
	mc, err := c.MediaKinds()
	if err != nil {
		return nil, err
	}
	reg, err := mediastore.NewRegistry(mc, mediastore.Hooks{})
	if err != nil {
		return nil, err
	}
	return json.MarshalIndent(reg, "", "  ")
}
