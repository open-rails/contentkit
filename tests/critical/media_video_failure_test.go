package critical_test

import (
	"bytes"
	"context"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	mediastore "github.com/open-rails/contentkit/internal/mediastore"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	ck "github.com/open-rails/contentkit"
	"github.com/open-rails/contentkit/contentref"
	"github.com/open-rails/contentkit/internal/media/workqueue"
	"github.com/open-rails/contentkit/media"
	"github.com/open-rails/contentkit/media/worker"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
)

// Refuse actual object writes after successful work, then regenerate through
// the public API. Both queue exhaustion and persisted media state are observed.
func TestMediaVideoFailureRecovery(t *testing.T) {
	for _, mode := range []string{"video", "subtitle", "poster", "image-before-video", "shutdown", "source-read", "truncated-source", "cut-reads", "unreadable"} {
		t.Run(mode, func(t *testing.T) {
			m := newResilientMedia(t, func(c *ck.Config) {
				k := &c.Media.Config.Kinds[0]
				k.Uploads = append(k.Uploads, media.Upload{Path: "source", Types: []string{"video/mp4"}, MaxBytes: 10 << 20})
				switch mode {
				case "subtitle":
					k.Uploads = append(k.Uploads, media.Upload{Path: "subs/{name}", Types: []string{"application/x-subrip"}, MaxBytes: 1 << 20})
					k.Private = append(k.Private, media.Private{Name: "captions", From: "subs/{name}", To: "captions/{name}.vtt", Subtitles: &media.Subtitles{}})
				case "poster":
					k.Uploads = append(k.Uploads, media.Upload{Path: "poster", Types: []string{"image/png"}, MaxBytes: 1 << 20, Frames: "source"})
					k.Private = append(k.Private, media.Private{Name: "poster", From: "poster", To: "posters/preview.webp", Image: &media.Image{Width: 48, Height: 48}})
				default:
					k.Private = append(k.Private,
						media.Private{Name: "stream", From: "source", To: "streams/", HLS: &media.HLS{Ladder: []int{240, 144}}})
				}
			})
			client := m.app.engine.Client()
			ref := galleryRef(t, client, "Exhausted "+mode)
			source := filepath.Join(t.TempDir(), "source.mp4")
			command := exec.CommandContext(t.Context(), "ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=426x240:rate=12", "-t", "1", "-an", "-c:v", "libx264", "-threads", "1", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-movflags", "+faststart", source)
			if out, err := command.CombinedOutput(); err != nil {
				t.Fatalf("create source: %v %s", err, out)
			}
			video, err := os.ReadFile(source)
			must(t, err)
			if mode == "unreadable" {
				video = bytes.Repeat([]byte("not a video "), 1000)
			}
			const subtitle = "1\n00:00:00,000 --> 00:00:00,900\nHello\n"
			files := []ck.MediaFile{{Path: "pages/one.png", Type: "image/png", Body: bytes.NewReader(imageBytes(t))}, {Path: "source.mp4", Type: "video/mp4", Body: bytes.NewReader(video)}}
			if mode == "subtitle" {
				files = append(files, ck.MediaFile{Path: "subs/en.srt", Type: "application/x-subrip", Body: strings.NewReader(subtitle)})
			}
			_, err = client.IngestMedia(t.Context(), nil, ref.Media(), uuid.NewString(), files)
			must(t, err)
			if mode == "poster" {
				_, err = client.PostMediaUploadCommit(t.Context(), media.CommitBody{Ref: ref.Media(), OperationID: uuid.NewString(), Ops: []media.Op{{Op: media.OpFrame, Path: "poster", Auto: true}}})
				must(t, err)
			}
			if mode == "shutdown" {
				hold := m.wire.pause(t, func(r *http.Request) bool {
					return r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/internal/") && strings.HasPrefix(r.Header.Get("Content-Type"), "video/mp4") && !strings.HasSuffix(r.URL.Path, digestBytes(video))
				})
				stop := startVideoFailureWorker(t, m)
				select {
				case <-hold.arrived:
				case <-time.After(30 * time.Second):
					t.Fatal("video worker did not reach the held output")
				}
				stop()
				read, err := client.GetMedia(t.Context(), ref.Kind, ref.Version, ck.GetMediaQuery{Status: true})
				must(t, err)
				if read.Status == nil || read.Status.State != media.StateProcessing || read.Status.FailureCount != 0 {
					t.Fatalf("shutdown marked video failed: %+v", read.Status)
				}
				hold.unblock()
				startVideoFailureWorker(t, m)
				awaitVideoRecovery(t, client, ref.Media())
				jobs, err := m.queue(t).JobList(t.Context(), river.NewJobListParams().Kinds((workqueue.DerivativeArgs{}).Kind()))
				must(t, err)
				for _, job := range jobs.Jobs {
					if len(job.Errors) != 0 {
						t.Fatalf("shutdown consumed a failure attempt: %+v", job.Errors)
					}
				}
				return
			}

			if mode == "source-read" {
				var refused int
				m.wire.mu.Lock()
				m.wire.refuseOutput = func(r *http.Request) bool {
					if refused == 0 && r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, digestBytes(video)) {
						refused++
						return true
					}
					return false
				}
				m.wire.mu.Unlock()
				startVideoFailureWorker(t, m)
				queue := m.queue(t)
				var retried bool
				waitForWithin(t, 60*time.Second, func() bool {
					jobs, err := queue.JobList(t.Context(), river.NewJobListParams().Kinds((workqueue.DerivativeArgs{}).Kind()))
					must(t, err)
					finished := len(jobs.Jobs) > 0
					for _, job := range jobs.Jobs {
						for _, e := range job.Errors {
							retried = retried || strings.Contains(e.Error, "Server returned 403")
						}
						if job.State == rivertype.JobStateRetryable {
							_, err := queue.JobRetry(t.Context(), job.ID)
							must(t, err)
						}
						if job.State != rivertype.JobStateCompleted {
							finished = false
						}
					}
					return finished
				})
				awaitVideoRecovery(t, client, ref.Media())
				m.wire.mu.Lock()
				count := refused
				m.wire.mu.Unlock()
				if count != 1 || !retried {
					t.Fatalf("source read: refusals=%d retried=%t", count, retried)
				}
				return
			}
			if mode == "truncated-source" {
				dir := t.TempDir()
				probe, err := exec.LookPath("ffprobe")
				must(t, err)
				t.Setenv("REAL_FFPROBE", probe)
				t.Setenv("TRUNCATED_READS", filepath.Join(dir, "reads"))
				t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
				must(t, os.WriteFile(filepath.Join(dir, "ffprobe"), []byte(`#!/bin/sh
for arg do
	case "$arg" in
	http*)
		if [ -f "$TRUNCATED_READS" ]; then
			printf x >> "$TRUNCATED_READS"
			printf 'Stream ends prematurely at 4096, should be 8192\n' >&2
			exit 0
		fi
		;;
	esac
done
exec "$REAL_FFPROBE" "$@"
`), 0o700))
				log := filepath.Join(dir, "reads")
				must(t, os.WriteFile(log, nil, 0o600))
				startVideoFailureWorker(t, m)
				queue := m.queue(t)
				table := pgx.Identifier{m.config.Schema, "river_job"}.Sanitize()
				waitForWithin(t, 60*time.Second, func() bool {
					jobs, err := queue.JobList(t.Context(), river.NewJobListParams().Kinds((workqueue.DerivativeArgs{}).Kind()))
					must(t, err)
					for _, job := range jobs.Jobs {
						switch job.State {
						case rivertype.JobStateCancelled, rivertype.JobStateDiscarded:
							t.Fatalf("truncated reads exhausted the job: attempt=%d errors=%+v", job.Attempt, job.Errors)
						case rivertype.JobStateRetryable, rivertype.JobStateScheduled:
							reads, err := os.ReadFile(log)
							must(t, err)
							if len(reads) > workqueue.MaxAttempts {
								if len(job.Errors) != 0 {
									t.Fatalf("truncations spent attempts: %+v", job.Errors)
								}
								must(t, os.Remove(log))
							}
							_, err = m.pool.Exec(t.Context(), "UPDATE "+table+" SET scheduled_at=now(),state='available' WHERE id=$1 AND state=$2", job.ID, job.State)
							must(t, err)
							return len(reads) > workqueue.MaxAttempts
						}
					}
					return false
				})
				awaitVideoRecovery(t, client, ref.Media())
				return
			}

			if mode == "cut-reads" {
				// ffprobe and ffmpeg exit 0 with what they read, so each cut must be retried,
				// not published. The first packet scan finds nothing; then each file ffmpeg reads is cut once.
				dir := t.TempDir()
				probe, err := exec.LookPath("ffprobe")
				must(t, err)
				t.Setenv("REAL_FFPROBE", probe)
				t.Setenv("SCANNED", filepath.Join(dir, "scanned"))
				t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
				must(t, os.WriteFile(filepath.Join(dir, "ffprobe"), []byte(`#!/bin/sh
case "$*" in
*packet=*http*)
	if [ ! -f "$SCANNED" ]; then
		: > "$SCANNED"
		exit 0
	fi
	;;
esac
case "$*" in
*http*) exec "$REAL_FFPROBE" -user_agent ffprobe "$@" ;;
esac
exec "$REAL_FFPROBE" "$@"
`), 0o700))
				cuts := map[string]bool{}
				m.wire.mu.Lock()
				m.wire.cutRead = func(r *http.Request) bool {
					if r.Method != http.MethodGet || !strings.HasPrefix(r.UserAgent(), "Lavf") || cuts[r.URL.Path] {
						return false
					}
					cuts[r.URL.Path] = true
					return true
				}
				m.wire.mu.Unlock()
				startVideoFailureWorker(t, m)
				table := pgx.Identifier{m.config.Schema, "river_job"}.Sanitize()
				waitForWithin(t, 60*time.Second, func() bool {
					_, err := m.pool.Exec(t.Context(), "UPDATE "+table+" SET scheduled_at=now(),state='available' WHERE state IN ('scheduled','retryable')")
					must(t, err)
					read, err := client.GetMedia(t.Context(), ref.Kind, ref.Version, ck.GetMediaQuery{Status: true})
					must(t, err)
					return read.Status != nil && read.Status.State == media.StateReady
				})
				m.wire.mu.Lock()
				count := len(cuts)
				m.wire.mu.Unlock()
				if count != 3 { // the source and one chunk of each rung
					t.Fatalf("cut %d files, want 3", count)
				}
				var spent string
				must(t, m.pool.QueryRow(t.Context(), "SELECT coalesce(string_agg(errors::text,' '),'') FROM "+table).Scan(&spent))
				if spent != "" {
					t.Fatalf("cut reads spent attempts: %s", spent)
				}
				read, err := client.GetMedia(t.Context(), ref.Kind, ref.Version, ck.GetMediaQuery{Prefix: "streams/", Editor: true})
				must(t, err)
				var streams int
				for _, f := range read.Files {
					if f.Type == "video/mp4" {
						if streams++; math.Abs(f.Dur-1) > 0.05 {
							t.Errorf("%s lasts %.2fs of a 1s source", f.Path, f.Dur)
						}
					}
				}
				if streams != 2 {
					t.Fatalf("published %d streams, want 2: %+v", streams, read.Files)
				}
				return
			}

			if mode == "unreadable" {
				startVideoFailureWorker(t, m)
				waitForWithin(t, 60*time.Second, func() bool {
					read, err := client.GetMedia(t.Context(), ref.Kind, ref.Version, ck.GetMediaQuery{Status: true})
					must(t, err)
					if read.Status == nil || read.Status.State != media.StateFailed {
						return false
					}
					if read.Status.FailureCount != 1 || len(read.Status.Failures) != 1 || read.Status.Failures[0].Path != "source.mp4" {
						t.Fatalf("unreadable video status: %+v", read.Status)
					}
					failure := read.Status.Failures[0]
					if failure.Code != media.CodeInvalid || failure.Message != "The uploaded file is invalid." {
						t.Fatalf("unreadable video failure: %+v", failure)
					}
					jobs, err := m.queue(t).JobList(t.Context(), river.NewJobListParams().Kinds((workqueue.DerivativeArgs{}).Kind()))
					must(t, err)
					if len(jobs.Jobs) == 0 {
						return false
					}
					for _, job := range jobs.Jobs {
						if job.State != rivertype.JobStateCompleted {
							return false
						}
						if job.Attempt != 1 || len(job.Errors) != 0 {
							t.Fatalf("unreadable video retried: attempt=%d errors=%+v", job.Attempt, job.Errors)
						}
					}
					return true
				})
				return
			}

			var videoPuts int
			m.wire.mu.Lock()
			// Placing an upload writes its own hash: never refused, as only
			// processing outputs are.
			placed := map[string]bool{digestBytes(imageBytes(t)): true, digestBytes(video): true, digestBytes([]byte(subtitle)): true}
			m.wire.refuseOutput = func(r *http.Request) bool {
				if r.Method != http.MethodPut || !strings.Contains(r.URL.Path, "/internal/") || placed[path.Base(r.URL.Path)] {
					return false
				}
				kind := r.Header.Get("Content-Type")
				switch mode {
				case "video":
					if strings.HasPrefix(kind, "video/mp4") {
						videoPuts++
						return videoPuts > 1 // the first rung lands, the rest fail
					}
					return strings.HasPrefix(kind, "video/mp4")
				case "subtitle":
					return strings.HasPrefix(kind, "text/vtt")
				case "poster":
					return strings.HasPrefix(kind, "image/png")
				case "image-before-video":
					return strings.HasPrefix(kind, "image/webp")
				}
				return false
			}
			m.wire.mu.Unlock()
			startVideoFailureWorker(t, m)
			queue := m.queue(t)
			var finished *rivertype.JobRow
			waitForWithin(t, 60*time.Second, func() bool {
				jobs, err := queue.JobList(t.Context(), river.NewJobListParams().Kinds((workqueue.DerivativeArgs{}).Kind()))
				must(t, err)
				for _, job := range jobs.Jobs {
					if job.State == rivertype.JobStateRetryable {
						_, err := queue.JobRetry(t.Context(), job.ID)
						must(t, err)
					}
					if job.State == rivertype.JobStateCancelled || job.State == rivertype.JobStateDiscarded {
						finished = job
						return true
					}
				}
				return false
			})
			if finished.State != rivertype.JobStateCancelled || finished.Attempt != workqueue.MaxAttempts {
				t.Fatalf("exhausted job: state=%s attempt=%d errors=%+v", finished.State, finished.Attempt, finished.Errors)
			}
			read, err := client.GetMedia(t.Context(), ref.Kind, ref.Version, ck.GetMediaQuery{Status: true})
			must(t, err)
			if read.Status == nil || read.Status.State != media.StateFailed {
				t.Fatalf("exhausted %s remained pending: %+v", mode, read.Status)
			}
			manifests, logical := failureManifests(t, m, ref.Media())
			before, _, err := manifests.Get(t.Context(), logical)
			must(t, err)
			want := []string{"source.mp4"}
			switch mode {
			case "subtitle":
				want = []string{"subs/en.srt"}
			case "poster":
				want = []string{"poster.png"}
			case "image-before-video":
				want = append(want, "pages/one.png")
			}
			if mode == "image-before-video" {
				imageFailures := 0
				for _, failure := range read.Status.Failures {
					if failure.Path == "pages/one.png" {
						imageFailures++
					}
				}
				if imageFailures != 1 || read.Status.FailureCount != len(read.Status.Failures) {
					t.Fatalf("exhausted image missing from failure status: %+v", read.Status)
				}
			}
			for _, name := range want {
				f, ok := before.Get(name)
				if !ok || f.Fail() == nil || len(f.Pending) != 0 {
					t.Fatalf("failure missing for %s: %+v", name, f)
				}
			}
			outputs := map[string]string{}
			for _, f := range before.Files {
				if !f.IsUpload() && f.Blob != "" {
					outputs[f.Path] = f.Blob
				}
			}
			if mode != "image-before-video" && outputs["reader/one.webp"] == "" {
				t.Fatal("completed image was lost")
			}
			var checkpoints string
			if mode == "video" {
				if outputs["streams/144-h264.mp4"] == "" {
					t.Fatalf("partial video outputs were lost: %+v", outputs)
				}
				checkpoints = videoFailureCheckpoints(t, m)
				if checkpoints == "[]" {
					t.Fatal("no real completed encoding checkpoint")
				}
			}
			m.wire.mu.Lock()
			m.wire.refuseOutput = nil
			m.wire.mu.Unlock()
			_, err = client.PostMediaUploadCommit(t.Context(), media.CommitBody{Ref: ref.Media(), OperationID: uuid.NewString(), Ops: []media.Op{{Op: media.OpRegenerate}}})
			must(t, err)
			awaitVideoRecovery(t, client, ref.Media())
			after, _, err := manifests.Get(t.Context(), logical)
			must(t, err)
			for path, blob := range outputs {
				f, ok := after.Get(path)
				if !ok || f.Blob != blob {
					t.Fatalf("regeneration replaced completed output %s", path)
				}
			}
			if mode == "video" {
				if after := videoFailureCheckpoints(t, m); after != checkpoints {
					t.Fatalf("regeneration changed encoding checkpoints: before=%s after=%s", checkpoints, after)
				}
			}
		})
	}
}

func startVideoFailureWorker(t *testing.T, m *resilientMedia) func() {
	t.Helper()
	config := m.config
	config.VideoCodecs = []media.Codec{media.CodecH264}
	config.VideoEncoder, config.Preset, config.TopPreset = "cpu", "ultrafast", "ultrafast"
	config.TempDir = t.TempDir()
	processor, err := worker.New(t.Context(), config)
	must(t, err)
	run, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- processor.Run(run) }()
	var once sync.Once
	stop := func() {
		once.Do(func() {
			cancel()
			select {
			case err := <-done:
				if err != nil {
					t.Error(err)
				}
			case <-time.After(20 * time.Second):
				t.Error("worker did not stop")
			}
		})
	}
	t.Cleanup(stop)
	return stop
}

func failureManifests(t *testing.T, m *resilientMedia, ref media.RefBody) (*mediastore.Manifests, contentref.ContentRef) {
	t.Helper()
	logical, err := m.registry.Ref(ref.Kind, ref.ID)
	must(t, err)
	manifests, err := mediastore.NewManifests(m.storage.store, m.registry, mediastore.ManifestOptions{})
	must(t, err)
	return manifests, logical
}

func awaitVideoRecovery(t *testing.T, client *ck.Client, ref media.RefBody) {
	t.Helper()
	waitForWithin(t, 60*time.Second, func() bool {
		read, err := client.GetMedia(t.Context(), ref.Kind, ref.ID, ck.GetMediaQuery{Status: true})
		must(t, err)
		return read.Status != nil && read.Status.State == media.StateReady && read.Status.FailureCount == 0
	})
}

func videoFailureCheckpoints(t *testing.T, m *resilientMedia) string {
	t.Helper()
	var checkpoints string
	must(t, m.pool.QueryRow(t.Context(), `SELECT coalesce(jsonb_agg(jsonb_build_object(
 'run',run_id,'ordinal',ordinal,'state',state,'output_hash',md5(output::text),'finished_at',finished_at)
 ORDER BY run_id,ordinal),'[]')::text FROM `+pgx.Identifier{m.config.Schema, "encode_chunk"}.Sanitize()).Scan(&checkpoints))
	return checkpoints
}
