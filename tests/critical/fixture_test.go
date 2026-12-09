package critical_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/open-rails/authkit"
	"github.com/open-rails/authkit/auth"
	"github.com/open-rails/authkit/authtest"
	"github.com/open-rails/authkit/iam"
	"github.com/open-rails/authkit/keys"
	ck "github.com/open-rails/contentkit"
	"github.com/open-rails/contentkit/access"
	ckauth "github.com/open-rails/contentkit/adapters/authkit"
	"github.com/open-rails/contentkit/catalog"
	"github.com/open-rails/contentkit/kinds"
	"github.com/open-rails/user-intelligence/inbox"
	"github.com/open-rails/user-intelligence/notify"
	notifypg "github.com/open-rails/user-intelligence/notify/postgres"
)

type clock struct {
	mu sync.RWMutex
	at time.Time
}

func (c *clock) now() time.Time   { c.mu.RLock(); defer c.mu.RUnlock(); return c.at }
func (c *clock) set(at time.Time) { c.mu.Lock(); defer c.mu.Unlock(); c.at = at }

// world contains real public runtimes. The only controlled dependency is time;
// AuthKit's Outbox is an external mail/SMS transport, not an identity mock.
type world struct {
	pool               *pgxpool.Pool
	auth               *authkit.Client
	roles              *authkit.Roles
	writer             iam.Role
	editor             iam.Role // writer who also edits entities
	contributor        iam.Role
	submitter          iam.Role
	ownEditor          iam.Role
	viewer             iam.Role
	moderator          iam.Role
	commentManager     iam.Role
	importer           iam.Role
	banImporter        iam.Role
	locationManager    iam.Role
	globalReviewer     iam.Role
	channelWriter      iam.Role
	channelContributor iam.Role
	channelSubmitter   iam.Role
	channelOwnEditor   iam.Role
	channelModerator   iam.Role
	channelManager     iam.Role
	tenant             [2]*authkit.Client
	apps               []*application
	clock              *clock
	schema             string
	// authSchema holds AuthKit's tables.
	authSchema string
	// crmSchema holds the hosts' inbox (User Intelligence).
	crmSchema string
	signer    keys.Signer
	configure []func(*ck.Config)
	// avatarBuckets are each tenant's avatar primary's bucket, by tenant ID.
	avatarBuckets sync.Map
	authStart     sync.Once
}

type application struct {
	test   *testing.T
	world  *world
	engine *ck.Engine
	cfg    ck.Config
	deps   ck.Deps
	group  iam.GroupRef
	server *httptest.Server
	tenant *authkit.Client
	// inbox is the host's inbox as this app's deployment mounts it: its
	// app-visible notices are its alone, its tenant's are every app's.
	inbox       *inbox.Inbox
	inboxScope  string
	inboxServer *httptest.Server
	inboxStore  *notifypg.Store
}

func newWorld(t *testing.T, configure ...func(*ck.Config)) *world {
	return newWorldAuth(t, nil, configure...)
}

func newWorldAuth(t *testing.T, configureAuth func(*authkit.Config), configure ...func(*ck.Config)) *world {
	t.Helper()
	dsn := os.Getenv("CONTENTKIT_CRITICAL_PG")
	if dsn == "" {
		t.Fatal("CONTENTKIT_CRITICAL_PG is required; integration cases never skip or use a default database")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	must(t, err)
	t.Cleanup(pool.Close)
	must(t, pool.Ping(ctx))
	_, err = pool.Exec(ctx, "CREATE EXTENSION IF NOT EXISTS pg_trgm; CREATE EXTENSION IF NOT EXISTS pgroonga")
	must(t, err)
	w := &world{pool: pool, clock: &clock{at: time.Now().UTC().Truncate(time.Second)}, schema: "ckc_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:20], configure: configure}
	w.authSchema = w.schema + "_auth"
	w.crmSchema = w.schema + "_crm"
	// Registered before AuthKit's own cleanup, so it runs after AuthKit closes.
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		// The standalone server keeps AuthKit's River in <schema>_river.
		for _, schema := range []string{w.authSchema, w.authSchema + "_river", w.crmSchema} {
			if _, err := pool.Exec(ctx, "DROP SCHEMA IF EXISTS "+pgx.Identifier{schema}.Sanitize()+" CASCADE"); err != nil {
				t.Errorf("drop fixture schema: %v", err)
			}
		}
	})
	must(t, notifypg.Migrate(ctx, pool, w.crmSchema))
	w.roles = authkit.NewRoles(authkit.APIKeys)
	appPersona := w.roles.Persona("app", authkit.APIKeys)
	permissions := map[access.Permission]iam.Perm{}
	for _, permission := range access.Permissions() {
		permissions[permission] = appPersona.Declare(ckauth.AppPermission(permission))[0]
	}
	write := permissions[access.ContentWrite]
	moderate := permissions[access.CommentsModerate]
	w.writer = appPersona.Role("writer", write)
	w.editor = appPersona.Role("editor", write, permissions[access.EntitiesWrite])
	w.contributor = appPersona.Role("contributor", permissions[access.ContentCreate], permissions[access.ContentEditOwn])
	w.submitter = appPersona.Role("submitter", permissions[access.ContentCreate])
	w.ownEditor = appPersona.Role("own-editor", permissions[access.ContentEditOwn])
	w.viewer = appPersona.Role("auditor", permissions[access.ContentViewRestricted])
	w.moderator = appPersona.Role("moderator", moderate)
	w.commentManager = appPersona.Role("comment-manager", moderate, permissions[access.CommentsBan], permissions[access.ModerationReview])
	w.importer = appPersona.Role("importer", permissions[access.ImportWrite])
	w.banImporter = appPersona.Role("ban-importer", permissions[access.CommentsBan], permissions[access.ImportWrite])
	w.locationManager = appPersona.Role("location-manager", permissions[access.LocationsWrite])
	w.globalReviewer = w.roles.Root.Role("reviewer", moderate)
	channel := w.roles.Persona("channel")
	channelPermissions := map[string]iam.Perm{}
	for _, permission := range access.ChannelPermissions() {
		channelPermissions[permission] = channel.Declare(permission)[0]
	}
	w.channelWriter = channel.Role("writer", channelPermissions["channel:content:write"])
	w.channelContributor = channel.Role("contributor", channelPermissions["channel:content:create"], channelPermissions["channel:content:edit-own"])
	w.channelSubmitter = channel.Role("submitter", channelPermissions["channel:content:create"])
	w.channelOwnEditor = channel.Role("own-editor", channelPermissions["channel:content:edit-own"])
	w.channelModerator = channel.Role("moderator", channelPermissions["channel:comments:moderate"])
	w.channelManager = channel.Role("manager", channelPermissions["channel:settings:manage"], channelPermissions["channel:media:write"])
	w.auth, _ = authtest.New(t,
		authtest.WithConfig(func(c *authkit.Config) {
			c.Roles = w.roles
			c.Tenancy = authkit.TenancyMulti // tenants and their apps share one directory
			c.Database.Schema = w.authSchema
			authtest.LiftLimits(c)
			if configureAuth != nil {
				configureAuth(c)
			}
		}),
		authtest.WithDeps(func(d *authkit.Deps) { d.Postgres = pool; w.signer = keys.SignerFor(d.KeySource, "") }))
	sessionIssuer.Store(w.auth)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		for _, suffix := range []string{"_media_worker", "_river", ""} {
			_, err := pool.Exec(ctx, "DROP SCHEMA IF EXISTS "+pgx.Identifier{w.schema + suffix}.Sanitize()+" CASCADE")
			if err != nil {
				t.Errorf("drop owned fixture schema: %v", err)
			}
		}
	})
	for i := range w.tenant {
		tid := iam.NewTenantID()
		must(t, w.auth.Tenants().Create(ctx, iam.Tenant{ID: tid, Slug: "ck-" + tid.String()}))
		w.tenant[i] = authtest.Replica(t, w.auth, authtest.WithConfig(func(c *authkit.Config) {
			c.DefaultTenantID = tid
			c.Database.SkipMigrations = true
		}))
		for n := 0; n < 2; n++ {
			w.apps = append(w.apps, w.newApplication(t, w.tenant[i], tid))
		}
	}
	return w
}

func (w *world) newApplication(t *testing.T, tenant *authkit.Client, tid iam.TenantID) *application {
	t.Helper()
	ctx := t.Context()
	aid := ck.NewAppID()
	persona, err := w.auth.Persona("app")
	must(t, err)
	_, err = tenant.Groups().Create(ctx, iam.NewGroup{ID: aid.String(), TenantID: tid, Persona: persona})
	must(t, err)
	group := iam.GroupByID(aid.String())
	permissionScope, err := tenant.Scope(ctx, group)
	must(t, err)
	ctid, err := ck.ParseTenantID(tid.String())
	must(t, err)
	scope := ck.Scope{TenantID: ctid, AppID: aid}
	policy, err := ckauth.NewAuthorization(ctx, w.auth, ckauth.AuthorizationConfig{Scope: scope, Issuer: authtest.Issuer, AppScope: permissionScope})
	must(t, err)
	// All apps share tables so missing tenant/app predicates cannot hide
	// behind separately provisioned databases or schemas.
	cfg := ck.Config{Scope: &scope, Database: ck.DatabaseConfig{Schema: w.schema},
		Content: kinds.Config{Languages: []string{"en", "de"}, Tiers: []string{"gold"}, Channels: &kinds.Channels{Creation: "users", Route: "channels", MaxPerOwner: 1}, EntityKinds: map[string]kinds.EntityKind{}, Kinds: map[string]kinds.Kind{
			"article": {Channel: &kinds.ChannelPolicy{}, Route: "articles", Presentation: "post", Versions: kinds.VersionRules{Languages: "one", Hidden: true}},
			"gallery": {Route: "galleries", Presentation: "reader", Versions: kinds.VersionRules{Languages: "one"}, Segments: true},
		}},
	}
	deps := ck.Deps{Postgres: w.pool, Auth: w.auth.Authenticator(), Authorization: policy, Users: tenant.UserInfo(), Clock: w.clock.now}
	for _, configure := range w.configure {
		configure(&cfg)
	}
	// The host's inbox (User Intelligence) in this app's deployment: the
	// tenant is its scope, the app its view. ContentKit publishes in process.
	a := &application{test: t, world: w, cfg: cfg, group: group, tenant: tenant, inboxScope: tid.String()}
	a.inbox, err = inbox.New(inbox.Config{Pool: w.pool, Schema: w.crmSchema, AppID: aid.String(), Producers: []inbox.Producer{
		{Name: "contentkit", Origin: notify.OriginScope{System: "contentkit", Scope: aid.String()}, Visibility: notify.VisibilityApp},
		{Name: "application", Origin: notify.OriginScope{System: "critical", Scope: aid.String()}, Visibility: notify.VisibilityApp},
		{Name: "critical-shared", Origin: notify.OriginScope{System: "critical-shared", Scope: tid.String()}, Visibility: notify.VisibilityTenant},
	}})
	must(t, err)
	deps.Notifications, err = a.inbox.Publisher(a.inboxScope, "contentkit")
	must(t, err)
	a.inboxStore, err = a.inbox.Store(a.inboxScope)
	must(t, err)
	// Mounted at the root: a DPoP proof names the path the authenticator sees.
	a.inboxServer = httptest.NewServer(a.inbox.Handler(w.identify(a.inboxScope)))
	t.Cleanup(a.inboxServer.Close)
	deps.Scopes, err = ckauth.AppScopes(w.auth, scope)
	must(t, err)
	a.deps = deps
	a.engine, err = ck.New(ctx, cfg, deps)
	must(t, err)
	routes, err := a.engine.Routes(ck.Routes{Prefix: "/content", Groups: a.engine.RouteGroups()})
	must(t, err)
	mux := http.NewServeMux()
	for _, route := range routes {
		mux.Handle(route.Path, route.Handler)
	}
	a.server = httptest.NewServer(withSessionProofs(t, mux))
	t.Cleanup(func() {
		a.server.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := a.engine.Close(ctx); err != nil {
			t.Errorf("close ContentKit: %v", err)
		}
	})
	return a
}

// bearerTransport presents token as a signed-in browser does: a session
// SignIn bound to a DPoP key with a fresh proof naming auth's origin
// (authtest.Authorize), an API key or any other token as Bearer. Without auth
// every token goes as Bearer.
type bearerTransport struct {
	test  testing.TB
	auth  *authkit.Client
	token string
	base  http.RoundTripper
}

func (b bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header = r.Header.Clone()
	presentToken(b.test, b.auth, r, b.token)
	return b.base.RoundTrip(r)
}

func presentToken(t testing.TB, auth *authkit.Client, r *http.Request, token string) {
	switch {
	case token == "":
	case auth == nil:
		r.Header.Set("Authorization", "Bearer "+token)
	default:
		authtest.Authorize(t, auth, r, token)
	}
}

// sessionIssuer is an AuthKit client of the suite's issuer (authtest.Issuer).
// authtest.Authorize reads only its public origin, and authtest keeps every
// SignIn session's DPoP key for the process, so any world's client presents
// any world's sessions.
var sessionIssuer atomic.Pointer[authkit.Client]

// withSessionProofs fronts a ContentKit test server as a browser's own
// transport would: a Bearer token a browser or Node driver sent arrives as
// authtest.Authorize presents it, a session SignIn bound to a DPoP key with
// its proof. Only this process holds the session keys. Any other credential,
// and a request already carrying a proof, passes unchanged.
func withSessionProofs(t testing.TB, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if scheme, token, ok := strings.Cut(r.Header.Get("Authorization"), " "); ok && strings.EqualFold(scheme, "Bearer") && r.Header.Get("DPoP") == "" {
			if auth := sessionIssuer.Load(); auth != nil {
				r = r.Clone(r.Context())
				authtest.Authorize(t, auth, r, token)
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (a *application) client(token string) *ck.Client {
	return ck.NewClient(a.server.URL+"/content", &http.Client{Transport: bearerTransport{test: a.test, auth: a.tenant, token: token, base: http.DefaultTransport}})
}

func (w *world) person(t *testing.T, tenant int) (authtest.User, string) {
	t.Helper()
	user := authtest.NewUser(t, w.tenant[tenant])
	return user, authtest.SignIn(t, w.tenant[tenant], user).AccessToken
}

// identify is the inbox's Identify over the world's AuthKit: a user's own
// session reads that user's inbox in scope; any other credential reads none.
func (w *world) identify(scope string) inbox.Identify {
	return func(r *http.Request) (inbox.Viewer, error) {
		verified, err := w.auth.Authenticator().Authenticate(r)
		if err != nil {
			return inbox.Viewer{}, fmt.Errorf("%w: %w", inbox.ErrUnauthenticated, err)
		}
		id := verified.Identity()
		viewer := inbox.Viewer{Scope: scope}
		if id.SubjectKind == auth.SubjectUser && id.Credential.Kind == auth.CredentialSession && id.SelfInvoked() {
			viewer.UserID = id.Subject
		}
		return viewer, nil
	}
}

// eraseInbox erases id's inbox in every tenant's scope and fences delayed
// publications, as a host's account erasure does.
func (w *world) eraseInbox(ctx context.Context, id string) error {
	for _, a := range w.apps {
		if err := a.inboxStore.EraseRecipient(ctx, notify.User(id)); err != nil {
			return err
		}
	}
	return nil
}

// startAuth runs AuthKit's own River once, for its account purges.
func (w *world) startAuth(t *testing.T) {
	t.Helper()
	w.authStart.Do(func() { must(t, w.auth.Start(context.Background())) })
}

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func publishedArticle(t *testing.T, a *application, title string) catalog.Content {
	t.Helper()
	startPublicationRuntime(t, a)
	item, err := a.engine.Client().PostContents(t.Context(), catalog.ContentInput{Kind: "article", Versions: []catalog.VersionInput{{Languages: []string{"en"}, Text: map[string]catalog.VersionText{"en": {Title: title, Body: "Published body: " + title}}}}})
	must(t, err)
	item, err = a.engine.Client().PostContentPublish(t.Context(), item.ID, catalog.PublishInput{})
	must(t, err)
	var got catalog.Content
	waitForWithin(t, 45*time.Second, func() bool {
		wakeDuePublicationJobs(t, a)
		got, err = a.client("").GetContent(t.Context(), item.ID, ck.GetContentQuery{})
		return err == nil && got.Live
	})
	if got.ID != item.ID || got.Body != "Published body: "+title || !got.Decision.Allowed {
		t.Fatalf("fixture was not publicly readable: %+v", got)
	}
	item, err = a.engine.Client().GetContent(t.Context(), item.ID, ck.GetContentQuery{})
	must(t, err)
	return item
}

// Tests that request a published fixture exercise its real durable workers.
// newWorld itself remains unstarted for lifecycle and clock-only refusal tests.
func startPublicationRuntime(t *testing.T, a *application) {
	t.Helper()
	if err := a.engine.Ready(t.Context()); err != nil {
		if err.Error() != "contentkit: not started" {
			t.Fatal(err)
		}
		must(t, a.engine.StartJobs(t.Context()))
	}
}
