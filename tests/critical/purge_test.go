package critical_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	catalogstore "github.com/open-rails/contentkit/internal/catalogstore"
	mediastore "github.com/open-rails/contentkit/internal/mediastore"

	"github.com/aws/aws-sdk-go-v2/aws"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	ck "github.com/open-rails/contentkit"
	"github.com/open-rails/contentkit/access"
	"github.com/open-rails/contentkit/catalog"
	"github.com/open-rails/contentkit/media"
	"github.com/open-rails/contentkit/media/layout"
	medias3 "github.com/open-rails/contentkit/media/s3"
	"github.com/open-rails/openrails/billing"
	orcatalog "github.com/open-rails/openrails/catalog"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivertype"
)

func TestVersionPurgeDropsItsReleaseReceipts(t *testing.T) {
	w := newWorld(t)
	a := w.apps[0]
	startPublicationRuntime(t, a)
	admin := a.engine.Client()
	ctx := t.Context()
	past := w.clock.now().Add(-time.Hour)
	item, err := admin.PostContents(ctx, catalog.ContentInput{Kind: "gallery",
		Access: &access.Rule{Level: access.TierLevel, Tiers: []string{"gold"}, Releases: []access.Release{{At: past, Level: access.Public}}},
		Versions: []catalog.VersionInput{
			{Languages: []string{"en"}, Text: map[string]catalog.VersionText{"en": {Title: "Purged edition"}}},
			{Languages: []string{"en"}, Text: map[string]catalog.VersionText{"en": {Title: "Kept edition"}}},
		},
	})
	must(t, err)
	_, err = admin.PostContentPublish(ctx, item.ID, catalog.PublishInput{})
	must(t, err)
	awaitDuePublications(t, a)
	purged, kept := item.Versions[0].ID, item.Versions[1].ID
	receipts := func(version string) int {
		var count int
		must(t, w.pool.QueryRow(ctx, `SELECT count(*) FROM `+pgx.Identifier{w.schema, "content_release_receipts"}.Sanitize()+` WHERE version_id=$1`, version).Scan(&count))
		return count
	}
	if receipts(purged) == 0 || receipts(kept) == 0 {
		t.Fatal("both versions must have release receipts before purging")
	}
	must(t, admin.DeleteVersion(ctx, purged))
	var deletedAt time.Time
	must(t, w.pool.QueryRow(ctx, `SELECT deleted_at FROM `+pgx.Identifier{w.schema, "content_versions"}.Sanitize()+` WHERE id=$1`, purged).Scan(&deletedAt))
	w.clock.set(deletedAt.Add(30*24*time.Hour + time.Microsecond))
	runContentPurge(t, w, a)
	var remaining int
	must(t, w.pool.QueryRow(ctx, `SELECT count(*) FROM `+pgx.Identifier{w.schema, "content_versions"}.Sanitize()+` WHERE id=$1`, purged).Scan(&remaining))
	if remaining != 0 {
		t.Fatalf("purged version still has %d rows", remaining)
	}
	if count := receipts(purged); count != 0 {
		t.Fatalf("purged version still has %d release receipts", count)
	}
	if receipts(kept) == 0 {
		t.Fatal("purging one version removed the kept version's release receipts")
	}
}

func TestDeletedContentPurgeOwnsMedia(t *testing.T) {
	w := newWorld(t)
	a := w.apps[0]
	b := attachBilling(t, w, a)
	m := attachMedia(t, w, a)
	admin := a.engine.Client()
	ref := galleryRef(t, admin, "Purchased gallery to purge")
	_, err := admin.IngestMedia(t.Context(), http.DefaultClient, ref.Media(), uuid.NewString(), []ck.MediaFile{{Path: "pages/one.png", Type: "image/png", Body: bytes.NewReader(imageBytes(t))}})
	must(t, err)
	awaitMediaReady(t, admin, ref.Media())
	_, err = admin.PostContentPublish(t.Context(), ref.ID, catalog.PublishInput{})
	must(t, err)
	awaitEditionPublication(t, a, admin, ref.ID, ref.Version)
	contentKey, err := access.VersionKey(a.cfg.Scope.AppID.String(), ref.Version)
	must(t, err)
	product := b.product(t, "purge-history", "Retained billing product", contentKey.String())
	price := b.price(t, product.Key, "purchase", orcatalog.ApplyFixedPrice{UnitAmount: orcatalog.Value(orcatalog.Decimal("5"))})
	_, credential := w.person(t, 0)
	purchase := b.buy(t, w, credential, price.ID, orcatalog.Decimal("5"), uuid.NewString())
	// Reopen only this app's engine through a controllable real S3 wire. The
	// storage service and bytes stay real; the outage rejects deletion and the
	// fresh bucket health check, while catalog reads remain available.
	endpoint, err := url.Parse(os.Getenv("CONTENTKIT_CRITICAL_S3_ENDPOINT"))
	must(t, err)
	proxy := httputil.NewSingleHostReverseProxy(endpoint)
	var failDelete atomic.Bool
	var failCheck atomic.Bool
	var deletes atomic.Int64
	var pauseErasure atomic.Pointer[string]
	erasureEntered, releaseErasure := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	wire := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		deletion := r.Method == http.MethodDelete || r.Method == http.MethodPost && r.URL.Query().Has("delete")
		// Earlier purges can still have recorded late-write cleanup due. Only
		// this version's erasure fence proves its own durable claim committed.
		if target := pauseErasure.Load(); target != nil && r.Method == http.MethodPut && r.URL.Path == *target && pauseErasure.CompareAndSwap(target, nil) {
			close(erasureEntered)
			select {
			case <-releaseErasure:
			case <-r.Context().Done():
				return
			}
		}
		if deletion && failDelete.Load() || failCheck.Load() && strings.HasSuffix(r.URL.Path, "/_probe/_health") {
			if deletion {
				deletes.Add(1)
			}
			http.Error(w, "owned fixture storage deletion unavailable", http.StatusServiceUnavailable)
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	defer func() {
		// A failed assertion must release the handler before Close waits for it.
		releaseOnce.Do(func() { close(releaseErasure) })
		wire.Close()
	}()
	store, err := medias3.New(medias3.Config{Bucket: m.bucket, Endpoint: wire.URL, PublicEndpoint: endpoint.String(), AccessKeyID: os.Getenv("CONTENTKIT_CRITICAL_S3_USER"), SecretAccessKey: os.Getenv("CONTENTKIT_CRITICAL_S3_PASSWORD"), UsePathStyle: true})
	must(t, err)
	a.server.Close()
	must(t, a.engine.Close(t.Context()))
	a.deps.Store = store
	a.engine, err = ck.New(t.Context(), a.cfg, a.deps)
	must(t, err)
	a.server = mountEngine(t, a.engine)
	must(t, a.engine.StartJobs(t.Context()))
	admin = a.engine.Client()
	producer, err := river.NewClient(riverpgxv5.New(w.pool), &river.Config{Schema: w.schema + "_river"})
	must(t, err)
	purge := func(t *testing.T, want rivertype.JobState) int64 {
		t.Helper()
		job, err := producer.Insert(t.Context(), scheduledContentJob{kind: "contentkit_content_purge_deleted"}, &river.InsertOpts{Queue: catalogstore.QueueFor(a.cfg.Scope.AppID.String()), MaxAttempts: 1})
		must(t, err)
		waitForWithin(t, 45*time.Second, func() bool {
			current, err := producer.JobGet(t.Context(), job.Job.ID)
			must(t, err)
			if current.State == rivertype.JobStateCompleted || current.State == rivertype.JobStateDiscarded || current.State == rivertype.JobStateScheduled {
				if current.State != want {
					t.Fatalf("purge finished %s, expected %s: %+v", current.State, want, current.Errors)
				}
				if want == rivertype.JobStateScheduled && (current.Attempt != 0 || current.FinalizedAt != nil) {
					t.Fatalf("storage outage spent the purge budget: %+v", current)
				}
				if want == rivertype.JobStateScheduled && !bytes.Contains(current.Metadata, []byte(`"contentkit_outage_snoozes":`)) {
					t.Fatalf("purge snoozed without confirming the store outage: metadata=%s", current.Metadata)
				}
				return true
			}
			return false
		})
		return job.Job.ID
	}
	objectCount := func() int {
		objects, err := m.management.ListObjectsV2(t.Context(), &awss3.ListObjectsV2Input{Bucket: &m.bucket})
		must(t, err)
		count := 0
		for _, object := range objects.Contents {
			// The permanent gateway erasure fence contains no media bytes and
			// deliberately survives the item it prevents from reappearing.
			// The bucket also holds the store's _probe/ objects, no app item.
			if k, ok := layout.Parse(aws.ToString(object.Key)); ok && !k.Account && k.Name != layout.FenceName && k.Area != layout.AreaManifest {
				count++
			}
		}
		return count
	}
	if objectCount() == 0 {
		t.Fatal("purge positive control has no durable media")
	}
	must(t, admin.DeleteVersion(t.Context(), ref.Version))
	awaitPublicationJobsIdle(t, w, a)
	deleted, err := admin.GetManage(t.Context(), ck.GetManageQuery{State: "deleted", Ids: []string{ref.ID}})
	must(t, err)
	if len(deleted) != 1 || deleted[0].DeletedAt == nil {
		t.Fatalf("missing soft-deleted item: %+v", deleted)
	}
	// The public version does not expose its deletion timestamp. Reading it
	// only positions the controlled clock; deletion assertions remain public
	// API reads and actual object-store bytes.
	var versionDeletedAt time.Time
	must(t, w.pool.QueryRow(t.Context(), "SELECT deleted_at FROM "+pgx.Identifier{w.schema, "content_versions"}.Sanitize()+" WHERE tenant_id=$1 AND id=$2", a.cfg.Scope.AppID.String(), ref.Version).Scan(&versionDeletedAt))
	deadline := versionDeletedAt.Add(30 * 24 * time.Hour)
	parentDeadline := deleted[0].DeletedAt.Add(30 * 24 * time.Hour)
	t.Run("CK-J08-S04_exact_retention_boundary_preserves_soft_deleted_records_and_media", func(t *testing.T) {
		w.clock.set(deadline)
		purge(t, rivertype.JobStateCompleted)
		rows, err := admin.GetManage(t.Context(), ck.GetManageQuery{State: "deleted", Ids: []string{ref.ID}})
		must(t, err)
		if len(rows) != 1 || objectCount() == 0 {
			t.Fatal("retention equality purged before its strict deadline")
		}
	})
	var outageJob int64
	t.Run("CK-J08-S05_storage_failure_retains_database_records_and_retry_obligation", func(t *testing.T) {
		w.clock.set(parentDeadline.Add(time.Microsecond))
		failDelete.Store(true)
		// A failed deletion on a healthy bucket still spends its attempt.
		purge(t, rivertype.JobStateDiscarded)
		failCheck.Store(true)
		outageJob = purge(t, rivertype.JobStateScheduled)
		if deletes.Load() == 0 {
			t.Fatal("storage deletion fault was not exercised")
		}
		rows, err := admin.GetManage(t.Context(), ck.GetManageQuery{State: "deleted", Ids: []string{ref.ID}})
		must(t, err)
		if len(rows) != 1 || objectCount() == 0 {
			t.Fatal("storage failure lost source records or erased media")
		}
	})
	t.Run("CK-J08-S04_CK-J08-S05_retried_same_sweep_erases_media_and_records_but_retains_billing", func(t *testing.T) {
		failDelete.Store(false)
		failCheck.Store(false)
		_, err := producer.JobRetry(t.Context(), outageJob)
		must(t, err)
		waitForWithin(t, 45*time.Second, func() bool {
			current, err := producer.JobGet(t.Context(), outageJob)
			must(t, err)
			if current.State == rivertype.JobStateDiscarded || current.State == rivertype.JobStateCancelled {
				t.Fatalf("purge retry was lost: %+v", current)
			}
			return current.State == rivertype.JobStateCompleted
		})
		rows, err := admin.GetManage(t.Context(), ck.GetManageQuery{State: "deleted", Ids: []string{ref.ID}})
		must(t, err)
		if len(rows) != 0 || objectCount() != 0 {
			objects, err := m.management.ListObjectsV2(t.Context(), &awss3.ListObjectsV2Input{Bucket: &m.bucket})
			must(t, err)
			for _, object := range objects.Contents {
				t.Logf("retained object after purge: %s", aws.ToString(object.Key))
			}
			t.Fatalf("completed purge left content=%d or media=%d", len(rows), objectCount())
		}
		objects, err := m.management.ListObjectsV2(t.Context(), &awss3.ListObjectsV2Input{Bucket: &m.bucket})
		must(t, err)
		for _, object := range objects.Contents {
			if !strings.HasSuffix(aws.ToString(object.Key), "/"+layout.ManifestName) {
				continue
			}
			stored, err := m.management.GetObject(t.Context(), &awss3.GetObjectInput{Bucket: &m.bucket, Key: object.Key})
			must(t, err)
			encoded, err := io.ReadAll(stored.Body)
			stored.Body.Close()
			must(t, err)
			if bytes.HasPrefix(encoded, []byte{0x1f, 0x8b}) {
				compressed, err := gzip.NewReader(bytes.NewReader(encoded))
				must(t, err)
				encoded, err = io.ReadAll(compressed)
				compressed.Close()
				must(t, err)
			}
			var tombstone mediastore.Manifest
			must(t, json.Unmarshal(encoded, &tombstone))
			if tombstone.Deleted == nil || !tombstone.Deleted.Erased || len(tombstone.Files) != 0 {
				t.Fatal("retained manifest still references erased media")
			}
		}
		_, err = getVersion(t.Context(), admin, ref.Version)
		requireError(t, err, 404, "not_found")
		payment, err := b.merchant.Payments().Get(t.Context(), *purchase.Payment.PaymentID)
		must(t, err)
		if payment.Status != billing.PaymentSucceeded || payment.Amount != orcatalog.Decimal("5") {
			t.Fatalf("content purge changed settled payment: %+v", payment)
		}
		invoice, err := b.merchant.Invoices().Get(t.Context(), purchase.ID)
		must(t, err)
		if invoice.ID != purchase.ID || invoice.Status != billing.InvoicePaid {
			t.Fatal("content purge erased purchase history")
		}
		b.read(t, billing.ProductListParams{IDs: []billing.ProductID{product.ID}})
	})
	t.Run("CK-J08-S06_restore_and_durable_purge_claim_have_one_winner", func(t *testing.T) {
		makeDeleted := func(title string) versionRef {
			ref := galleryRef(t, admin, title)
			_, err := admin.IngestMedia(t.Context(), http.DefaultClient, ref.Media(), uuid.NewString(), []ck.MediaFile{{Path: "pages/one.png", Type: "image/png", Body: bytes.NewReader(imageBytes(t))}})
			must(t, err)
			awaitMediaReady(t, admin, ref.Media())
			_, err = admin.PostContentPublish(t.Context(), ref.ID, catalog.PublishInput{})
			must(t, err)
			awaitEditionPublication(t, a, admin, ref.ID, ref.Version)
			must(t, admin.DeleteVersion(t.Context(), ref.Version))
			awaitPublicationJobsIdle(t, w, a)
			rows, err := admin.GetManage(t.Context(), ck.GetManageQuery{State: "deleted", Ids: []string{ref.ID}})
			must(t, err)
			if len(rows) != 1 || rows[0].DeletedAt == nil {
				t.Fatal("race fixture lacks deletion timestamp")
			}
			w.clock.set(rows[0].DeletedAt.Add(30*24*time.Hour + time.Microsecond))
			return ref
		}
		restored := makeDeleted("Restore wins")
		qs := pgx.Identifier{w.schema}.Sanitize()
		const barrier int64 = 612900086
		// The deliberate pause must not reserve an application connection:
		// restore and two queued metadata workers already need three of four
		// CI pool slots. Keep the observer and purger on the application pool.
		holder, err := pgx.ConnectConfig(t.Context(), w.pool.Config().ConnConfig.Copy())
		must(t, err)
		defer func() {
			cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, _ = holder.Exec(cleanup, "SELECT pg_advisory_unlock($1)", barrier)
			_ = holder.Close(cleanup)
		}()
		_, err = holder.Exec(t.Context(), "SELECT pg_advisory_lock($1)", barrier)
		must(t, err)
		_, err = w.pool.Exec(t.Context(), fmt.Sprintf(`CREATE FUNCTION %s.critical_pause_restore() RETURNS trigger LANGUAGE plpgsql AS $$BEGIN IF NEW.id=TG_ARGV[0] AND NEW.state='published' THEN PERFORM pg_advisory_xact_lock(%d); END IF; RETURN NEW; END$$;
CREATE TRIGGER critical_pause_restore BEFORE UPDATE ON %s.content_versions FOR EACH ROW EXECUTE FUNCTION %s.critical_pause_restore('%s')`, qs, barrier, qs, qs, restored.Version))
		must(t, err)
		ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
		defer cancel()
		result := make(chan error, 1)
		go func() {
			_, err := admin.PatchVersion(ctx, restored.Version, catalog.VersionInput{State: "published"})
			result <- err
		}()
		waitFor(t, func() bool {
			var n int
			must(t, w.pool.QueryRow(ctx, "SELECT count(*) FROM pg_locks WHERE locktype='advisory' AND objid=$1 AND NOT granted", barrier).Scan(&n))
			return n == 1
		})
		purge(t, rivertype.JobStateCompleted)
		_, err = holder.Exec(ctx, "SELECT pg_advisory_unlock($1)", barrier)
		must(t, err)
		must(t, <-result)
		live, err := admin.GetContent(t.Context(), restored.ID, ck.GetContentQuery{})
		must(t, err)
		if live.DeletedAt != nil || !live.Live {
			t.Fatalf("restore lost after holding the row first: %+v", live)
		}
		read, err := admin.GetMedia(t.Context(), restored.Kind, restored.Version, ck.GetMediaQuery{Editor: true})
		must(t, err)
		if len(read.Files) == 0 {
			t.Fatal("purger erased media of the winning restore")
		}
		claimed := makeDeleted("Purge claim wins")
		fencePath := "/" + m.bucket + "/" + layout.Prefix(claimed.Kind, claimed.Version) + "public/" + layout.FenceName
		pauseErasure.Store(&fencePath)
		job, err := producer.Insert(t.Context(), scheduledContentJob{kind: "contentkit_content_purge_deleted"}, &river.InsertOpts{Queue: catalogstore.QueueFor(a.cfg.Scope.AppID.String()), MaxAttempts: 1})
		must(t, err)
		select {
		case <-erasureEntered:
		case <-time.After(30 * time.Second):
			t.Fatal("purge never reached the physical storage boundary")
		}
		var locks int
		must(t, w.pool.QueryRow(t.Context(), `SELECT count(*) FROM pg_locks l JOIN pg_stat_activity a ON a.pid=l.pid WHERE l.locktype='tuple' OR (l.mode='RowExclusiveLock' AND a.state='idle in transaction')`).Scan(&locks))
		_, err = admin.PatchVersion(t.Context(), claimed.Version, catalog.VersionInput{State: "published"})
		if err == nil {
			var state, parent string
			_ = w.pool.QueryRow(t.Context(), `SELECT v.state,c.state FROM `+qs+`.content_versions v JOIN `+qs+`.content_items c ON c.id=v.content_id AND c.tenant_id=v.tenant_id WHERE v.id=$1`, claimed.Version).Scan(&state, &parent)
			t.Logf("restore won during the purge's paused fence write: version %s, parent %s, row locks before %d", state, parent, locks)
		}
		requireError(t, err, 409, "conflict")
		releaseOnce.Do(func() { close(releaseErasure) })
		waitForWithin(t, 30*time.Second, func() bool {
			row, err := producer.JobGet(t.Context(), job.Job.ID)
			must(t, err)
			if row.State == rivertype.JobStateDiscarded {
				t.Fatalf("claimed purge failed: %+v", row.Errors)
			}
			return row.State == rivertype.JobStateCompleted
		})
		_, err = admin.GetContent(t.Context(), claimed.ID, ck.GetContentQuery{})
		requireError(t, err, 404, "not_found")
		// The refused restore never lifted the fence: erasure replaced the
		// deletion fence for good.
		head, err := m.management.HeadObject(t.Context(), &awss3.HeadObjectInput{Bucket: &m.bucket, Key: aws.String(strings.TrimPrefix(fencePath, "/"+m.bucket+"/"))})
		must(t, err)
		if head.Metadata[layout.FenceMeta] != layout.FenceErased {
			t.Fatalf("erased version kept a removable fence: %v", head.Metadata)
		}
		_, err = admin.GetContent(t.Context(), restored.ID, ck.GetContentQuery{})
		must(t, err)
	})
}

func newPurgeJobs(t *testing.T, w *world, a *application, store media.Store) (*mediastore.Registry, *mediastore.Jobs) {
	t.Helper()
	config, err := a.cfg.MediaKinds()
	must(t, err)
	registry, err := mediastore.NewRegistry(config, mediastore.Hooks{})
	must(t, err)
	jobs, err := mediastore.NewJobs(mediastore.JobsConfig{Manifests: mustManifests(t, store, registry), Now: w.clock.now})
	must(t, err)
	return registry, jobs
}

type purgeDeleteHook struct {
	media.Store
	beforeDelete func(context.Context, string) error
}

func (s *purgeDeleteHook) Delete(ctx context.Context, key string) error {
	if err := s.beforeDelete(ctx, key); err != nil {
		return err
	}
	return s.Store.Delete(ctx, key)
}
