package critical_test

import (
	"bytes"
	"context"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	ck "github.com/open-rails/contentkit"
	"github.com/open-rails/contentkit/access"
	"github.com/open-rails/contentkit/catalog"
	"github.com/open-rails/contentkit/internal/catalogstore"
	"github.com/open-rails/contentkit/internal/jobhook"
	"github.com/open-rails/contentkit/internal/mediastore"
	versionstore "github.com/open-rails/contentkit/internal/versionstore"
	"github.com/open-rails/contentkit/kinds"
	"github.com/open-rails/contentkit/media"
	"github.com/open-rails/contentkit/media/layout"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivertype"
)

type followUpArgs struct {
	Version string `json:"version"`
	After   int64  `json:"after"`
}

func (followUpArgs) Kind() string { return "contentkit_publication" }

func TestReleaseFollowUpLeavesOneJob(t *testing.T) {
	w := newWorld(t)
	a := w.apps[0]
	startPublicationRuntime(t, a)
	admin := a.engine.Client()
	ctx := t.Context()
	item, err := admin.PostContents(ctx, catalog.ContentInput{Kind: "article", Versions: []catalog.VersionInput{{Languages: []string{"en"}, Text: map[string]catalog.VersionText{"en": {Title: "Scheduled article", Body: "Scheduled body"}}}}})
	must(t, err)
	later := w.clock.now().Add(time.Hour)
	_, err = admin.PostContentPublish(ctx, item.ID, catalog.PublishInput{PublishAt: &later})
	must(t, err)
	awaitDuePublications(t, a)
	version := item.Versions[0].ID
	plain := currentPublicationJob(t, a, version)
	if plain.ID == 0 || plain.State != "scheduled" {
		t.Fatalf("publication job did not snooze until its deadline: %+v", plain)
	}
	producer, err := river.NewClient(riverpgxv5.New(w.pool), &river.Config{Schema: publicationRiverSchema(a)})
	must(t, err)
	followUp, err := producer.Insert(ctx, followUpArgs{Version: version, After: plain.ID}, &river.InsertOpts{Queue: versionstore.QueueFor(publicationTenant(a)), MaxAttempts: 25})
	must(t, err)
	waitFor(t, func() bool {
		job, err := producer.JobGet(ctx, followUp.Job.ID)
		must(t, err)
		if job.State == rivertype.JobStateDiscarded {
			t.Fatalf("publication follow-up was discarded: %+v", job.Errors)
		}
		return job.State != rivertype.JobStateAvailable && job.State != rivertype.JobStateRunning
	})
	var pending int
	must(t, w.pool.QueryRow(ctx, `SELECT count(*) FROM `+pgx.Identifier{publicationRiverSchema(a), "river_job"}.Sanitize()+`
 WHERE kind='contentkit_publication' AND args->>'version'=$1 AND state NOT IN ('completed','cancelled','discarded')`, version).Scan(&pending))
	if pending != 1 {
		t.Fatalf("version has %d unfinished publication jobs, want 1", pending)
	}
	if current := currentPublicationJob(t, a, version); current.ID != plain.ID {
		t.Fatalf("follow-up replaced the version's own job: got %d, want %d", current.ID, plain.ID)
	}

	// With no plain job waiting, the follow-up inserts one using the store clock.
	_, err = producer.JobCancel(ctx, plain.ID)
	must(t, err)
	w.clock.set(w.clock.now().Add(15 * time.Minute))
	followUp, err = producer.Insert(ctx, followUpArgs{Version: version, After: plain.ID}, &river.InsertOpts{Queue: versionstore.QueueFor(publicationTenant(a)), MaxAttempts: 25})
	must(t, err)
	waitFor(t, func() bool {
		job, err := producer.JobGet(ctx, followUp.Job.ID)
		must(t, err)
		return job.State == rivertype.JobStateCompleted
	})
	if current := currentPublicationJob(t, a, version); current.State != "scheduled" || !current.Due.Equal(later) {
		t.Fatalf("follow-up scheduled at %v (%s), want %v", current.Due, current.State, later)
	}
}

// A release is all or nothing: a published gallery and a video whose media
// still processes serve nothing, and every manifest write wakes the release,
// so both release once processing settles. A released edition re-plans when
// processing changes a page, serving the new rendition and keeping a later
// chapter's date.
func TestReleaseWakesWhenProcessingSettles(t *testing.T) {
	m := newResilientMedia(t, func(c *ck.Config) {
		c.Media.Kinds[0].Publish = &media.Publish{Pages: "pages/{name}", Renditions: []string{"reader"}}
		c.Content.Kinds["clip"] = kinds.Kind{Route: "clips", Presentation: "player", Versions: kinds.VersionRules{Languages: "one", Hidden: true}}
		c.Media.Config.Kinds = append(c.Media.Config.Kinds, media.Kind{Name: "clip", KeepOriginals: true,
			Uploads: []media.Upload{{Path: "source", Types: []string{"video/mp4"}, MaxBytes: 10 << 20}},
			Private: []media.Private{{Name: "stream", From: "source", To: "streams/", HLS: &media.HLS{Ladder: []int{360, 240, 144}}}},
		})
	})
	admin, reader := m.app.engine.Client(), m.app.client("")
	served := func(ref versionRef) map[string]string {
		view, err := reader.GetMedia(t.Context(), ref.Kind, ref.Version, ck.GetMediaQuery{})
		if err != nil {
			return nil
		}
		out := map[string]string{}
		for _, file := range view.Files {
			if u, err := url.Parse(file.URL); err == nil && file.URL != "" {
				out[file.Path] = u.Path // its hash: a new rendition has a new path
			}
		}
		return out
	}
	paths := func(files map[string]string) []string {
		out := make([]string, 0, len(files))
		for p := range files {
			out = append(out, p)
		}
		slices.Sort(out)
		return out
	}

	// Both editions are published before any processing runs.
	gallery := galleryRef(t, admin, "Wakes on settle")
	_, err := admin.IngestMedia(t.Context(), http.DefaultClient, gallery.Media(), uuid.NewString(), []ck.MediaFile{
		{Path: "pages/01.png", Type: "image/png", Body: bytes.NewReader(chapterImage(t, 31))},
		{Path: "pages/02.png", Type: "image/png", Body: bytes.NewReader(chapterImage(t, 97))},
		{Path: "pages/03.png", Type: "image/png", Body: bytes.NewReader(chapterImage(t, 151))},
		{Path: "pages/04.png", Type: "image/png", Body: bytes.NewReader(chapterImage(t, 211))},
	})
	must(t, err)
	source := filepath.Join(t.TempDir(), "source.mp4")
	command := exec.CommandContext(t.Context(), "ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=640x360:rate=12", "-t", "2", "-an", "-c:v", "libx264", "-threads", "1", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-movflags", "+faststart", source)
	if out, err := command.CombinedOutput(); err != nil {
		t.Fatalf("create real video source: %v %s", err, out)
	}
	video, err := os.ReadFile(source)
	must(t, err)
	item, err := admin.PostContents(t.Context(), catalog.ContentInput{Kind: "clip", Versions: []catalog.VersionInput{{Languages: []string{"en"}, Text: map[string]catalog.VersionText{"en": {Title: "Wakes on settle"}}}}})
	must(t, err)
	clip := versionRef{Kind: "clip", ID: item.ID, Version: item.Versions[0].ID}
	_, err = admin.IngestMedia(t.Context(), http.DefaultClient, clip.Media(), uuid.NewString(), []ck.MediaFile{{Path: "source.mp4", Type: "video/mp4", Body: bytes.NewReader(video)}})
	must(t, err)
	for _, ref := range []versionRef{gallery, clip} {
		_, err = admin.PostContentPublish(t.Context(), ref.ID, catalog.PublishInput{})
		must(t, err)
	}
	// No worker processes yet: each release runs, finds processing, holds.
	for _, ref := range []versionRef{gallery, clip} {
		waitForWithin(t, 45*time.Second, func() bool { return currentPublicationJob(t, m.app, ref.Version).ID == 0 })
	}
	if files := served(gallery); len(files) != 0 {
		t.Fatalf("a gallery still processing serves %v", paths(files))
	}
	if view, err := getVersion(t.Context(), admin, clip.Version); err != nil || view.Live {
		t.Fatalf("a video still processing went live: %+v %v", view, err)
	}
	startVideoFailureWorker(t, m)

	awaitMediaReady(t, admin, gallery.Media())
	pages := []string{"reader/01.webp", "reader/02.webp", "reader/03.webp", "reader/04.webp"}
	waitForWithin(t, 20*time.Second, func() bool { return slices.Equal(paths(served(gallery)), pages) })
	awaitMediaReady(t, admin, clip.Media())
	waitForWithin(t, 20*time.Second, func() bool {
		view, err := getVersion(t.Context(), admin, clip.Version)
		return err == nil && view.Live
	})
	var checkpoints int
	must(t, m.pool.QueryRow(t.Context(), `SELECT count(*) FROM `+m.config.Schema+`.encode_chunk WHERE state='done'`).Scan(&checkpoints))
	if checkpoints < 2 {
		t.Fatalf("the video finished in %d encoding checkpoints; the fixture needs several", checkpoints)
	}

	// A later chapter waits for its date. Replacing a released page re-plans
	// once its processing settles; the date stays.
	future := m.clock.now().Add(time.Hour)
	_, err = admin.PutVersionSegments(t.Context(), gallery.Version, catalog.SegmentsInput{Segments: []catalog.SegmentInput{
		{Title: "One", StartPage: "pages/01.png"}, {Title: "Two", StartPage: "pages/03.png", ReleaseAt: &future},
	}})
	must(t, err)
	waitForWithin(t, 45*time.Second, func() bool { return slices.Equal(paths(served(gallery)), pages[:2]) })
	waiting := func() {
		t.Helper()
		// Each wake waits for River's 5s scheduler, and a follow-up adds another.
		waitForWithin(t, 45*time.Second, func() bool {
			job := currentPublicationJob(t, m.app, gallery.Version)
			return job.State == "scheduled" && job.Due.After(time.Now().Add(30*time.Minute))
		})
	}
	waiting()
	before := served(gallery)["reader/02.webp"]
	_, err = admin.PostMediaUploadCommit(t.Context(), media.CommitBody{Ref: gallery.Media(), OperationID: uuid.NewString(), Ops: []media.Op{{Op: media.OpEdit, Path: "pages/02.png", Edit: &media.Edit{Rotate: 90}}}})
	must(t, err)
	awaitMediaReady(t, admin, gallery.Media())
	waitForWithin(t, 20*time.Second, func() bool {
		after := served(gallery)["reader/02.webp"]
		return after != "" && after != before
	})
	if got := paths(served(gallery)); !slices.Equal(got, pages[:2]) {
		t.Fatalf("re-planned edition serves %v, want only chapter one %v", got, pages[:2])
	}
	waiting()
}

func TestReleaseHolds(t *testing.T) {
	for _, scenario := range []string{"tighten_during_processing", "republish_during_settle"} {
		t.Run(scenario, func(t *testing.T) {
			m := newResilientMedia(t, func(c *ck.Config) {
				c.Media.Kinds[0].Publish = &media.Publish{Pages: "pages/{name}", Renditions: []string{"reader"}}
			})
			ctx := t.Context()
			admin, reader := m.app.engine.Client(), m.app.client("")
			ref := galleryRef(t, admin, "Release hold")
			ingest := func(name string, shade uint8) {
				t.Helper()
				_, err := admin.IngestMedia(ctx, http.DefaultClient, ref.Media(), uuid.NewString(), []ck.MediaFile{
					{Path: name, Type: "image/png", Body: bytes.NewReader(chapterImage(t, shade))},
				})
				must(t, err)
			}
			publish := func() {
				t.Helper()
				_, err := admin.PostContentPublish(ctx, ref.ID, catalog.PublishInput{})
				must(t, err)
				awaitDuePublications(t, m.app)
			}
			mediaFiles := func() int {
				view, err := reader.GetMedia(ctx, ref.Kind, ref.Version, ck.GetMediaQuery{})
				if err != nil {
					return 0
				}
				return len(view.Files)
			}
			stop := startVideoFailureWorker(t, m)
			ingest("pages/01.png", 31)
			awaitMediaReady(t, admin, ref.Media())
			publish()
			waitFor(t, func() bool { return mediaFiles() == 1 })
			stop()

			if scenario == "tighten_during_processing" {
				view, err := reader.GetMedia(ctx, ref.Kind, ref.Version, ck.GetMediaQuery{})
				must(t, err)
				publicURL := view.Files[0].URL
				status := func() int {
					t.Helper()
					res, err := http.Get(publicURL)
					must(t, err)
					res.Body.Close()
					return res.StatusCode
				}
				if got := status(); got != http.StatusOK {
					t.Fatalf("public page returned %d before access tightened", got)
				}
				ingest("pages/02.png", 97)
				processing, err := admin.GetMedia(ctx, ref.Kind, ref.Version, ck.GetMediaQuery{Editor: true})
				must(t, err)
				if processing.State != media.StateProcessing {
					t.Fatalf("second page did not leave the gallery processing: %s", processing.State)
				}
				locked := &access.Rule{Level: access.TierLevel, Tiers: []string{"gold"}}
				_, err = admin.PatchVersion(ctx, ref.Version, catalog.VersionInput{Access: locked})
				must(t, err)
				awaitDuePublications(t, m.app)
				if got := mediaFiles(); got != 0 {
					t.Fatalf("anonymous media still serves %d files after access tightened", got)
				}
				waitFor(t, func() bool { return status() == http.StatusNotFound })
				// Let the retired public name settle so only processing can hold the loosening.
				m.clock.set(m.clock.now().Add(16 * time.Minute))
				_, err = admin.PatchVersion(ctx, ref.Version, catalog.VersionInput{Access: &access.Rule{Level: access.Public}})
				must(t, err)
				awaitDuePublications(t, m.app)
				if got := mediaFiles(); got != 0 {
					t.Fatalf("loosening served %d files while the new page still processed", got)
				}
				startVideoFailureWorker(t, m)
				awaitMediaReady(t, admin, ref.Media())
				waitFor(t, func() bool { return mediaFiles() == 2 })
				return
			}

			manifests, target := failureManifests(t, m, ref.Media())
			withdraw := func(answered bool) {
				t.Helper()
				_, err := admin.PostContentUnpublish(ctx, ref.ID)
				must(t, err)
				awaitDuePublications(t, m.app)
				waitFor(t, func() bool {
					cur, _, err := manifests.Get(ctx, target)
					must(t, err)
					return slices.ContainsFunc(cur.Retired, func(r mediastore.Retired) bool {
						return layout.BlobArea(r.Blob) == layout.AreaPublic && r.Deleting != nil && r.Answered == answered
					})
				})
			}
			// An answered DELETE holds nothing back.
			withdraw(true)
			_, err := admin.PostContentPublish(ctx, ref.ID, catalog.PublishInput{})
			must(t, err)
			waitFor(t, func() bool { return mediaFiles() == 1 })

			var refused atomic.Bool
			m.wire.mu.Lock()
			m.wire.refuseOutput = func(r *http.Request) bool {
				if r.Method != http.MethodDelete || !strings.Contains(r.URL.Path, "/public/") {
					return false
				}
				refused.Store(true)
				return true
			}
			m.wire.mu.Unlock()
			withdraw(false)
			waitFor(t, refused.Load)
			publish()
			var released bool
			must(t, m.pool.QueryRow(ctx, "SELECT released FROM "+pgx.Identifier{m.schema, "content_versions"}.Sanitize()+" WHERE id=$1", ref.Version).Scan(&released))
			if released {
				t.Fatalf("republish went live during the settle window with %d files", mediaFiles())
			}
			_, err = reader.GetContent(ctx, ref.ID, ck.GetContentQuery{})
			requireError(t, err, 404, "not_found")
			if job := currentPublicationJob(t, m.app, ref.Version); job.State != "scheduled" {
				t.Fatalf("republish did not schedule a retry: %+v", job)
			}
			m.wire.mu.Lock()
			m.wire.refuseOutput = nil
			m.wire.mu.Unlock()
			m.clock.set(m.clock.now().Add(16 * time.Minute))
			awaitDuePublications(t, m.app)
			waitFor(t, func() bool { return mediaFiles() == 1 })
		})
	}
}

func TestMaintenanceRecoversExhaustedRelease(t *testing.T) {
	w := newWorld(t)
	a := w.apps[0]
	ctx := t.Context()
	admin, reader := a.engine.Client(), a.client("")
	schema := publicationRiverSchema(a)
	fleet, err := jobhook.Fleet(ctx, a.engine, &river.Config{Schema: schema, Queues: map[string]river.QueueConfig{}})
	must(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		must(t, fleet.Stop(ctx))
	})
	article := func(title string) catalog.Content {
		t.Helper()
		item, err := admin.PostContents(ctx, catalog.ContentInput{Kind: "article", Versions: []catalog.VersionInput{
			{Languages: []string{"en"}, Text: map[string]catalog.VersionText{"en": {Title: title, Body: title}}},
		}})
		must(t, err)
		return item
	}
	stranded, control := article("Exhausted release"), article("Ordinary scheduled release")
	due := w.clock.now().Add(time.Hour)
	_, err = admin.PostContentPublish(ctx, stranded.ID, catalog.PublishInput{PublishAt: &due})
	must(t, err)
	failed := currentPublicationJob(t, a, stranded.Versions[0].ID)
	table := pgx.Identifier{schema, "river_job"}.Sanitize()
	_, err = w.pool.Exec(ctx, "UPDATE "+table+" SET state='discarded', attempt=max_attempts, finalized_at=now() WHERE id=$1", failed.ID)
	must(t, err)
	w.clock.set(w.clock.now().Add(2 * time.Hour))
	_, err = reader.GetContent(ctx, stranded.ID, ck.GetContentQuery{})
	requireError(t, err, 404, "not_found")
	future := w.clock.now().Add(time.Hour)
	_, err = admin.PostContentPublish(ctx, control.ID, catalog.PublishInput{PublishAt: &future})
	must(t, err)
	maintenance, err := fleet.Insert(ctx, scheduledContentJob{kind: "contentkit_content_purge_deleted"}, &river.InsertOpts{Queue: catalogstore.QueueFor(publicationTenant(a))})
	must(t, err)
	must(t, fleet.Start(ctx))
	waitFor(t, func() bool {
		job, err := fleet.JobGet(ctx, maintenance.Job.ID)
		must(t, err)
		return job.State == rivertype.JobStateCompleted
	})
	waitFor(t, func() bool {
		job := currentPublicationJob(t, a, control.Versions[0].ID)
		return job.State == "scheduled"
	})
	w.clock.set(w.clock.now().Add(2 * time.Hour))
	wakeDuePublicationJobs(t, a)
	waitFor(t, func() bool {
		out, err := reader.GetContent(ctx, control.ID, ck.GetContentQuery{})
		return err == nil && out.Live
	})
	waitForWithin(t, 5*time.Second, func() bool {
		out, err := reader.GetContent(ctx, stranded.ID, ck.GetContentQuery{})
		return err == nil && out.Live
	})
}
