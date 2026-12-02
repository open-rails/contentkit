package critical_test

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivertype"

	ck "github.com/open-rails/contentkit"
	"github.com/open-rails/contentkit/contentref"
	"github.com/open-rails/contentkit/internal/media/workqueue"
	"github.com/open-rails/contentkit/internal/mediastore"
	"github.com/open-rails/contentkit/internal/migrations"
	"github.com/open-rails/contentkit/internal/versionstore"
	"github.com/open-rails/contentkit/media"
)

// preUpgradeRelease is a release job as releases before a version was named
// by its own id queued it.
type preUpgradeRelease struct {
	Content string `json:"content"`
	Version string `json:"version"`
}

func (preUpgradeRelease) Kind() string { return "contentkit_publication" }

// upgradedRelease is the same job as this release queues it.
type upgradedRelease struct {
	Version string `json:"version"`
	After   int64  `json:"after,omitempty"`
}

func (upgradedRelease) Kind() string { return "contentkit_publication" }

// Work queued before the upgrade names a version beside its parent. Migration
// 0009 rewrites it to name the version alone, under the unique key River
// gives the new args, so it runs, and a job queued later for the same work
// joins it instead of running beside it.
func TestJobsQueuedBeforeVersionsByID(t *testing.T) {
	w := newWorld(t)
	a := w.apps[0]
	attachMedia(t, w, a, func(c *ck.Config) {
		c.Media.Kinds[0].Publish = &media.Publish{Pages: "pages/{name}", Renditions: []string{"reader"}}
	})
	admin := a.engine.Client()
	ref := galleryRef(t, admin, "Queued before the upgrade")
	_, err := admin.IngestMedia(t.Context(), http.DefaultClient, ref.Media(), uuid.NewString(), []ck.MediaFile{{Path: "pages/01.png", Type: "image/png", Body: bytes.NewReader(imageBytes(t))}})
	must(t, err)
	awaitMediaReady(t, admin, ref.Media())
	config, err := a.cfg.MediaKinds()
	must(t, err)
	reg, err := mediastore.NewRegistry(config, mediastore.Hooks{})
	must(t, err)
	item, err := reg.Ref("gallery", ref.Version)
	must(t, err)
	before := contentref.NewVersion(item.TenantID, "gallery", ref.ID, ref.Version)
	host, worker := publicationRiverSchema(a), a.cfg.Media.WorkerSchema
	client := func(schema string) *river.Client[pgx.Tx] {
		c, err := river.NewClient(riverpgxv5.New(w.pool), &river.Config{Schema: schema})
		must(t, err)
		return c
	}
	hostClient, workerClient := client(host), client(worker)
	later := time.Now().Add(24 * time.Hour)
	insert := func(c *river.Client[pgx.Tx], args river.JobArgs, queue string, at time.Time) *rivertype.JobInsertResult {
		t.Helper()
		res, err := c.Insert(t.Context(), args, &river.InsertOpts{Queue: queue, ScheduledAt: at, UniqueOpts: mediastore.PendingOnce, MaxAttempts: 25})
		must(t, err)
		return res
	}
	releaseQueue := versionstore.QueueFor(a.cfg.Scope.AppID.String())
	release := insert(hostClient, preUpgradeRelease{Content: ref.ID, Version: ref.Version}, releaseQueue, later).Job.ID
	derivatives := insert(workerClient, workqueue.DerivativeArgs{Ref: before, Force: true}, workqueue.DerivativeQueue, later).Job.ID
	insert(hostClient, mediastore.GCArgs{Ref: before}, mediastore.GCQueueName, later)
	// Another version's release already runs in the new form (as a worker of
	// the new release took it), and the old form is queued behind it.
	other := galleryRef(t, admin, "Queued behind a running release")
	running := insert(hostClient, upgradedRelease{Version: other.Version}, releaseQueue, later).Job.ID
	_, err = w.pool.Exec(t.Context(), `UPDATE `+pgx.Identifier{host, "river_job"}.Sanitize()+` SET state = 'running', attempt = 1, attempted_at = now() WHERE id = $1`, running)
	must(t, err)
	behind := insert(hostClient, preUpgradeRelease{Content: other.ID, Version: other.Version}, releaseQueue, later).Job.ID

	// The upgrade: migration 0009 as MigratePostgres runs it.
	sql, err := fs.ReadFile(migrations.Postgres, "0009_versions_by_id.up.sql")
	must(t, err)
	must(t, pgx.BeginFunc(t.Context(), w.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(t.Context(), "SET LOCAL search_path TO "+pgx.Identifier{w.schema}.Sanitize()+", public"); err != nil {
			return err
		}
		_, err := tx.Exec(t.Context(), string(sql), pgx.QueryExecModeSimpleProtocol)
		return err
	}))

	t.Run("CK-J43-S06_work_queued_before_the_upgrade_names_the_version_alone_and_completes", func(t *testing.T) {
		job := func(c *river.Client[pgx.Tx], id int64) *rivertype.JobRow {
			t.Helper()
			row, err := c.JobGet(t.Context(), id)
			must(t, err)
			return row
		}
		var args map[string]json.RawMessage
		must(t, json.Unmarshal(job(hostClient, release).EncodedArgs, &args))
		if _, ok := args["content"]; ok {
			t.Fatalf("the release job still names the version's parent: %s", job(hostClient, release).EncodedArgs)
		}
		var media workqueue.DerivativeArgs
		must(t, json.Unmarshal(job(workerClient, derivatives).EncodedArgs, &media))
		if media.Ref.ContentID != ref.Version || media.Ref.ContentVersionID != nil {
			t.Fatalf("the media job names %+v, want the version %s alone", media.Ref, ref.Version)
		}
		// River's key for the new args is the rewritten job's: a job queued
		// now for the same work joins it.
		if res := insert(hostClient, upgradedRelease{Version: ref.Version}, releaseQueue, later); !res.UniqueSkippedAsDuplicate || res.Job.ID != release {
			t.Fatalf("a release queued after the upgrade did not join the rewritten one: %+v", res.Job)
		}
		if res := insert(workerClient, workqueue.DerivativeArgs{Ref: item, Force: true}, workqueue.DerivativeQueue, later); !res.UniqueSkippedAsDuplicate || res.Job.ID != derivatives {
			t.Fatalf("a media job queued after the upgrade did not join the rewritten one: %+v", res.Job)
		}
		// The old form queued behind a running release follows it, as a
		// release queued now behind it would: it is neither dropped nor run
		// beside it.
		var follows upgradedRelease
		must(t, json.Unmarshal(job(hostClient, behind).EncodedArgs, &follows))
		if follows.Version != other.Version || follows.After != running {
			t.Fatalf("the release queued behind running job %d is %s", running, job(hostClient, behind).EncodedArgs)
		}
		if res := insert(hostClient, upgradedRelease{Version: other.Version}, releaseQueue, later); !res.UniqueSkippedAsDuplicate || res.Job.ID != running {
			t.Fatalf("a release queued after the upgrade did not join the running one: %+v", res.Job)
		}
		if res := insert(hostClient, upgradedRelease{Version: other.Version, After: running}, releaseQueue, later); !res.UniqueSkippedAsDuplicate || res.Job.ID != behind {
			t.Fatalf("a follow-up queued after the upgrade did not join the rewritten one: %+v", res.Job)
		}
		_, err := w.pool.Exec(t.Context(), `UPDATE `+pgx.Identifier{host, "river_job"}.Sanitize()+` SET state = 'completed', finalized_at = now() WHERE id = $1`, running)
		must(t, err)
		// The item's collection was already queued in the new form: the
		// rewritten one was its duplicate, so one remains.
		var collections, old int
		must(t, w.pool.QueryRow(t.Context(), `SELECT count(*), count(*) FILTER (WHERE args->'ref' ? 'content_version_id') FROM `+pgx.Identifier{host, "river_job"}.Sanitize()+`
 WHERE kind = $1 AND finalized_at IS NULL AND args->'ref'->>'content_id' IN ($2, $3)`, (mediastore.GCArgs{}).Kind(), ref.ID, ref.Version).Scan(&collections, &old))
		if collections != 1 || old != 0 {
			t.Fatalf("the item has %d pending collections, %d in the old form; want one in the new", collections, old)
		}
		// Due now, both run to completion.
		for _, due := range []struct {
			schema string
			id     int64
			client *river.Client[pgx.Tx]
		}{{host, release, hostClient}, {worker, derivatives, workerClient}} {
			_, err := w.pool.Exec(t.Context(), `UPDATE `+pgx.Identifier{due.schema, "river_job"}.Sanitize()+` SET state = 'available', scheduled_at = now() WHERE id = $1`, due.id)
			must(t, err)
			waitForWithin(t, 60*time.Second, func() bool {
				row := job(due.client, due.id)
				if row.State == rivertype.JobStateCancelled || row.State == rivertype.JobStateDiscarded {
					t.Fatalf("job %s %d ended %s: %+v", row.Kind, row.ID, row.State, row.Errors)
				}
				return row.State == rivertype.JobStateCompleted
			})
		}
		awaitMediaReady(t, admin, ref.Media())
	})
}
