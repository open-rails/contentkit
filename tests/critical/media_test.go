package critical_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	ck "github.com/open-rails/contentkit"
	"github.com/open-rails/contentkit/internal/jobhook"
	"github.com/open-rails/contentkit/media"
	"github.com/open-rails/contentkit/media/gateway"
	medias3 "github.com/open-rails/contentkit/media/s3"
	"github.com/open-rails/contentkit/media/token"
	"github.com/open-rails/contentkit/media/worker"
	"github.com/riverqueue/river"
	_ "golang.org/x/image/webp"
)

type mediaWorld struct {
	store         *medias3.Store
	bucket        string
	gateway       *httptest.Server
	key           token.Key
	signing       string
	worker        *worker.Worker
	cancel        context.CancelFunc
	workerDone    chan error
	management    *awss3.Client
	gatewayConfig gateway.Config
	scratch       string // the worker's own TempDir
	workerConfig  worker.Config
}

func newMediaStorage(t *testing.T, scope ck.Scope) *mediaWorld {
	t.Helper()
	endpoint := os.Getenv("CONTENTKIT_CRITICAL_S3_ENDPOINT")
	if endpoint == "" {
		t.Fatal("CONTENTKIT_CRITICAL_S3_ENDPOINT is required for selected real-media scenarios")
	}
	user, password := os.Getenv("CONTENTKIT_CRITICAL_S3_USER"), os.Getenv("CONTENTKIT_CRITICAL_S3_PASSWORD")
	if user == "" || password == "" {
		t.Fatal("owned object-store credentials are required")
	}
	m := &mediaWorld{bucket: "ck-critical-" + uuid.NewString()}
	management := awss3.New(awss3.Options{Region: "us-east-1", BaseEndpoint: aws.String(endpoint), UsePathStyle: true, Credentials: credentials.NewStaticCredentialsProvider(user, password, ""), RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired})
	m.management = management
	_, err := management.CreateBucket(t.Context(), &awss3.CreateBucketInput{Bucket: &m.bucket})
	must(t, err)
	m.store, err = medias3.New(medias3.Config{Bucket: m.bucket, Endpoint: endpoint, AccessKeyID: user, SecretAccessKey: password, UsePathStyle: true})
	must(t, err)
	secret := make([]byte, 32)
	_, err = rand.Read(secret)
	must(t, err)
	signing := "critical:" + base64.StdEncoding.EncodeToString(secret)
	m.signing = signing
	m.key, err = token.ParseKey(signing)
	must(t, err)
	ring, err := token.NewRing(m.key, nil)
	must(t, err)
	m.gatewayConfig = gateway.Config{Endpoint: endpoint, AccessKeyID: user, SecretAccessKey: password, Ring: ring,
		Routes: []gateway.Route{{Host: "127.0.0.1", Bucket: m.bucket, Origins: []string{"https://critical.invalid"}}}}
	handler, err := gateway.New(m.gatewayConfig)
	must(t, err)
	m.gateway = httptest.NewServer(handler)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		m.gateway.Close()
		for {
			objects, err := management.ListObjectsV2(ctx, &awss3.ListObjectsV2Input{Bucket: &m.bucket})
			if err != nil {
				t.Errorf("list owned media cleanup: %v", err)
				return
			}
			if len(objects.Contents) == 0 {
				break
			}
			keys := []types.ObjectIdentifier{}
			for _, object := range objects.Contents {
				keys = append(keys, types.ObjectIdentifier{Key: object.Key})
			}
			if _, err := management.DeleteObjects(ctx, &awss3.DeleteObjectsInput{Bucket: &m.bucket, Delete: &types.Delete{Objects: keys}}); err != nil {
				t.Errorf("delete owned media: %v", err)
				return
			}
		}
		if _, err := management.DeleteBucket(ctx, &awss3.DeleteBucketInput{Bucket: &m.bucket}); err != nil {
			t.Errorf("delete owned bucket: %v", err)
		}
	})
	return m
}

func attachMedia(t *testing.T, w *world, a *application, configure ...func(*ck.Config)) *mediaWorld {
	t.Helper()
	return attachMediaWith(t, w, a, nil, configure...)
}

// attachMediaWith is attachMedia with the engine's bucket wrapped (faults,
// counters); the worker keeps the bucket itself.
func attachMediaWith(t *testing.T, w *world, a *application, wrap func(media.Store) media.Store, configure ...func(*ck.Config)) *mediaWorld {
	t.Helper()
	m := newMediaStorage(t, *a.cfg.Scope)
	var err error
	a.server.Close()
	must(t, a.engine.Close(t.Context()))
	// Poll promptly without changing commit or capability-issuance limits.
	a.cfg.Media = &ck.MediaConfig{Config: media.Config{BaseURL: m.gateway.URL, Kinds: []media.Kind{{Name: "gallery", KeepOriginals: true,
		Uploads: []media.Upload{{Path: "pages/{name}", Types: []string{"image/png"}, MaxBytes: 1 << 20, Max: 4}, {Path: "cover", Types: []string{"image/png"}, MaxBytes: 1 << 20}, {Path: "attachments/{name}", Types: []string{"text/plain"}, MaxBytes: 80 << 20, Max: 2}},
		Private: []media.Private{{Name: "reader", From: "pages/{name}", To: "reader/{name}.webp", Image: &media.Image{Width: 48, Height: 48}}},
		Public:  []media.Public{{Name: "cover", From: "cover", To: "cover-{w}.webp", Widths: []int{16, 32}, Image: media.Image{Aspect: media.Square}}},
	}}}, ReadLimit: ck.RateLimitConfig{Disabled: true}, WorkerSchema: w.schema + "_media_worker", Delivery: ck.DeliveryConfig{Mode: string(media.DeliverURL), SigningKey: m.signing, TTL: time.Minute, Window: time.Second}}
	for _, apply := range configure {
		apply(&a.cfg)
	}
	accountStorage, accountPrimary, err := a.cfg.AccountMedia()
	must(t, err)
	// The route's accounts is the bucket of the tenant's avatar primary,
	// attached first; a secondary serves its files from there.
	accounts := ""
	switch {
	case accountPrimary:
		accounts = m.bucket
		w.avatarBuckets.Store(a.cfg.Scope.TenantID, m.bucket)
	case a.cfg.Accounts != nil && a.cfg.Accounts.Avatars != nil:
		bucket, ok := w.avatarBuckets.Load(a.cfg.Scope.TenantID)
		if !ok {
			t.Fatal("attach the tenant's avatar primary first")
		}
		accounts = bucket.(string)
	}
	if accounts != "" {
		m.gatewayConfig.Routes[0].Accounts = accounts
		handler, err := gateway.New(m.gatewayConfig)
		must(t, err)
		m.gateway.Close()
		m.gateway = httptest.NewServer(handler)
		a.cfg.Media.BaseURL = m.gateway.URL
	}
	if accountPrimary {
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			_, err := w.pool.Exec(ctx, "DROP SCHEMA IF EXISTS "+pgx.Identifier{accountStorage.WorkerSchema}.Sanitize()+" CASCADE")
			must(t, err)
		})
	}
	a.deps.Store = m.store
	if wrap != nil {
		a.deps.Store = wrap(m.store)
	}
	must(t, ck.MigratePostgres(t.Context(), w.pool, a.cfg))
	a.cfg.Database.SkipMigrations = true
	a.engine, err = ck.New(t.Context(), a.cfg, a.deps)
	must(t, err)
	routes, err := a.engine.Routes(ck.Routes{Prefix: "/content", Groups: a.engine.RouteGroups()})
	must(t, err)
	mux := http.NewServeMux()
	for _, route := range routes {
		mux.Handle(route.Path, route.Handler)
	}
	a.server = httptest.NewServer(withSessionProofs(t, mux))
	config, err := a.cfg.MediaKinds()
	must(t, err)
	m.scratch = t.TempDir()
	workerConfig := worker.Config{Pool: w.pool, Schema: a.cfg.Media.WorkerSchema, ContentSchema: w.schema, HostSchema: w.schema + "_river", Store: m.store, Kinds: config, Threads: 1, IngestWorkers: 1, ImageSources: 1, DerivativeWorkers: 1, ShutdownGrace: time.Second, TempDir: m.scratch}
	if accountPrimary {
		workerConfig.AccountSchema, workerConfig.AccountWorkerSchema = accountStorage.Schema, accountStorage.WorkerSchema
	}
	m.workerConfig = workerConfig
	m.worker, err = worker.New(t.Context(), workerConfig)
	must(t, err)
	run, cancel := context.WithCancel(context.Background())
	m.cancel = cancel
	m.workerDone = make(chan error, 1)
	go func() { m.workerDone <- m.worker.Run(run) }()
	must(t, a.engine.StartJobs(run))
	t.Cleanup(func() {
		a.server.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if err := a.engine.Close(ctx); err != nil {
			t.Errorf("drain media engine: %v", err)
		}
		m.cancel()
		select {
		case err := <-m.workerDone:
			if err != nil {
				t.Errorf("stop owned media worker: %v", err)
			}
		case <-time.After(15 * time.Second):
			t.Error("owned media worker failed to stop")
		}
	})
	return m
}

// restart rebuilds a's engine and the media worker over the same bucket and
// database once change has changed their configuration (a deploy).
func (m *mediaWorld) restart(t *testing.T, a *application, change func(*ck.Config, *worker.Config)) {
	t.Helper()
	a.server.Close()
	must(t, a.engine.Close(t.Context()))
	m.cancel()
	select {
	case err := <-m.workerDone:
		must(t, err)
	case <-time.After(15 * time.Second):
		t.Fatal("media worker did not stop")
	}
	change(&a.cfg, &m.workerConfig)
	var err error
	a.engine, err = ck.New(t.Context(), a.cfg, a.deps)
	must(t, err)
	a.server = mountEngine(t, a.engine)
	config, err := a.cfg.MediaKinds()
	must(t, err)
	m.workerConfig.Kinds = config
	m.worker, err = worker.New(t.Context(), m.workerConfig)
	must(t, err)
	run, cancel := context.WithCancel(context.Background())
	m.cancel, m.workerDone = cancel, make(chan error, 1)
	go func() { m.workerDone <- m.worker.Run(run) }()
	must(t, a.engine.StartJobs(run))
}

// handOff redeploys a's engine once change has changed its configuration
// and stops the in-process worker, so a worker process takes the media jobs.
func (m *mediaWorld) handOff(t *testing.T, a *application, change func(*ck.Config)) {
	t.Helper()
	a.server.Close()
	must(t, a.engine.Close(t.Context()))
	m.cancel()
	select {
	case err := <-m.workerDone:
		must(t, err)
	case <-time.After(15 * time.Second):
		t.Fatal("media worker did not stop")
	}
	m.workerDone <- nil // stopped: the cleanup finds it so
	change(&a.cfg)
	var err error
	a.engine, err = ck.New(t.Context(), a.cfg, a.deps)
	must(t, err)
	a.server = mountEngine(t, a.engine)
	run, cancel := context.WithCancel(context.Background())
	m.cancel = cancel
	must(t, a.engine.StartJobs(run))
}

func imageBytes(t testing.TB) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, 96, 64))
	for y := 0; y < 64; y++ {
		for x := 0; x < 96; x++ {
			img.SetNRGBA(x, y, color.NRGBA{R: uint8(x * 2), G: uint8(y * 3), B: 40, A: 255})
		}
	}
	var encoded bytes.Buffer
	must(t, png.Encode(&encoded, img))
	return encoded.Bytes()
}

func TestMediaFactsDoNotRefreshSearch(t *testing.T) {
	m := newResilientMedia(t, func(cfg *ck.Config) {
		cfg.Media.Kinds[0].Publish = &media.Publish{Pages: "pages/{name}", Renditions: []string{"reader"}}
	})
	a := m.app
	// Keep the real job producers bound, with consumers stopped so no worker
	// can hide a dirty mark or search job emitted by the media commit.
	a.server.Close()
	must(t, a.engine.Close(t.Context()))
	var err error
	a.engine, err = ck.New(t.Context(), a.cfg, a.deps)
	must(t, err)
	a.server = mountEngine(t, a.engine)
	_, err = jobhook.Fleet(t.Context(), a.engine, &river.Config{Schema: publicationRiverSchema(a), Queues: map[string]river.QueueConfig{}})
	must(t, err)
	client := a.engine.Client()
	ref := galleryRef(t, client, "Facts without search churn")
	q := func(table string) string { return pgx.Identifier{m.schema, table}.Sanitize() }
	jobs := pgx.Identifier{publicationRiverSchema(a), "river_job"}.Sanitize()
	var marked, queued int
	must(t, m.pool.QueryRow(t.Context(), `SELECT count(*) FROM `+q("content_search_dirty")+` WHERE content_id=$1`, ref.ID).Scan(&marked))
	must(t, m.pool.QueryRow(t.Context(), `SELECT count(*) FROM `+jobs+` WHERE kind='contentkit_search_sync'`).Scan(&queued))
	if marked == 0 || queued == 0 {
		t.Fatalf("catalog creation did not exercise search producers: marked=%d queued=%d", marked, queued)
	}
	_, err = m.pool.Exec(t.Context(), `DELETE FROM `+q("content_search_dirty")+` WHERE content_id=$1`, ref.ID)
	must(t, err)
	_, err = m.pool.Exec(t.Context(), `DELETE FROM `+jobs+` WHERE kind='contentkit_search_sync'`)
	must(t, err)
	facet := func() searchTuple {
		t.Helper()
		var row searchTuple
		must(t, m.pool.QueryRow(t.Context(), `SELECT ctid::text,xmin::text,updated_at FROM `+q("content_facets")+` WHERE version_id=$1`, ref.Version).Scan(&row.Location, &row.Revision, &row.Updated))
		return row
	}
	before := facet()
	var pagesBefore *int
	must(t, m.pool.QueryRow(t.Context(), `SELECT pages FROM `+q("content_versions")+` WHERE id=$1`, ref.Version).Scan(&pagesBefore))
	if pagesBefore != nil && *pagesBefore != 0 {
		t.Fatalf("new gallery already has %d pages", *pagesBefore)
	}
	op := stageFile(t, client, ref.Media(), "pages/one.png", imageBytes(t))
	_, err = client.PostMediaUploadCommit(t.Context(), media.CommitBody{Ref: ref.Media(), OperationID: uuid.NewString(), Ops: []media.Op{op}})
	must(t, err)
	var pages int
	must(t, m.pool.QueryRow(t.Context(), `SELECT pages FROM `+q("content_versions")+` WHERE id=$1`, ref.Version).Scan(&pages))
	must(t, m.pool.QueryRow(t.Context(), `SELECT count(*) FROM `+q("content_search_dirty")+` WHERE content_id=$1`, ref.ID).Scan(&marked))
	must(t, m.pool.QueryRow(t.Context(), `SELECT count(*) FROM `+jobs+` WHERE kind='contentkit_search_sync'`).Scan(&queued))
	if after := facet(); pages != 1 || after != before || marked != 0 || queued != 0 {
		t.Fatalf("media facts: pages=%d facet before=%+v after=%+v dirty=%d search jobs=%d", pages, before, after, marked, queued)
	}
}
