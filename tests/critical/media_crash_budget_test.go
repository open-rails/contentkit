package critical_test

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/contentkit/internal/media/workqueue"
	"github.com/open-rails/contentkit/media"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
)

// Work that kills its worker (a libvips crash) is rescued by River with no
// failure returned. Rescues spend none of the failure budget, since a crash may
// be another job's, but past their own cap the upload fails instead of
// crashing pods forever and freezing its version's releases.
func TestMediaJobThatKillsItsWorkerFails(t *testing.T) {
	for _, kind := range []string{(workqueue.IngestArgs{}).Kind(), (workqueue.DerivativeArgs{}).Kind()} {
		for _, crashes := range []int{workqueue.MaxRescues - 1, workqueue.MaxRescues} {
			name := "CK-J09-S70_rescues_end_at_their_own_cap/" + kind + "/within_budget"
			if crashes == workqueue.MaxRescues {
				name = "CK-J09-S70_rescues_end_at_their_own_cap/" + kind + "/exhausted"
			}
			t.Run(name, func(t *testing.T) {
				m := newResilientMedia(t)
				g := newPageGroups(t, m, "Crashing upload", landscapePages(t, 1, 0))
				page := "pages/p00.png"
				pending, err := g.jobs.JobList(t.Context(), river.NewJobListParams().Kinds((workqueue.IngestArgs{}).Kind()))
				must(t, err)
				if kind == (workqueue.IngestArgs{}).Kind() {
					// A second staged page waits for the pending ingest job.
					page = "pages/p01.png"
					_, err := g.client.PostMediaUploadCommit(t.Context(), media.CommitBody{Ref: g.ref.Media(), OperationID: uuid.NewString(), Ops: []media.Op{stageFile(t, g.client, g.ref.Media(), page, pageImage(t, 96, 64, 1))}})
					must(t, err)
				} else {
					// The page is placed: only its derivative job runs.
					for _, job := range pending.Jobs {
						_, err := g.jobs.JobDelete(t.Context(), job.ID)
						must(t, err)
					}
					_, err := g.jobs.Insert(t.Context(), workqueue.DerivativeArgs{Ref: g.target}, workqueue.DerivativeInsertOpts(""))
					must(t, err)
				}
				jobs, err := g.jobs.JobList(t.Context(), river.NewJobListParams().Kinds(kind))
				must(t, err)
				if len(jobs.Jobs) != 1 {
					t.Fatalf("want one %s job, got %d", kind, len(jobs.Jobs))
				}
				job := jobs.Jobs[0]
				// What River's rescuer leaves after each hard kill.
				_, err = m.pool.Exec(t.Context(), "UPDATE "+pgx.Identifier{m.config.Schema, "river_job"}.Sanitize()+`
SET attempt = $2::int, state = 'available', scheduled_at = now(), errors = ARRAY(
 SELECT jsonb_build_object('at', now(), 'attempt', n, 'error', 'Stuck job rescued by JobRescuer')
 FROM generate_series(1, $2::int) AS n
) WHERE id = $1`, job.ID, crashes)
				must(t, err)
				startVideoFailureWorker(t, m)
				var final *rivertype.JobRow
				waitForWithin(t, 60*time.Second, func() bool {
					final, err = g.jobs.JobGet(t.Context(), job.ID)
					must(t, err)
					return final.State == rivertype.JobStateCompleted || final.State == rivertype.JobStateCancelled || final.State == rivertype.JobStateDiscarded
				})
				snapshot, _, err := g.manifests.Get(t.Context(), g.target)
				must(t, err)
				file, ok := snapshot.Get(page)
				if !ok {
					t.Fatalf("%s is missing", page)
				}
				if crashes < workqueue.MaxRescues {
					if final.State != rivertype.JobStateCompleted || file.Fail() != nil {
						t.Fatalf("rescues within the budget did not finish the work: job=%s file=%+v", final.State, file)
					}
					return
				}
				if final.State != rivertype.JobStateCancelled || file.Fail() == nil {
					t.Fatalf("a job that killed its worker %d times was not failed: job=%s attempt=%d file=%+v", crashes, final.State, final.Attempt, file)
				}
			})
		}
	}
}
