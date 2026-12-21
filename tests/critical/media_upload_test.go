package critical_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/authkit/authtest"
	"github.com/open-rails/authkit/iam"
	ck "github.com/open-rails/contentkit"
	"github.com/open-rails/contentkit/catalog"
	"github.com/open-rails/contentkit/internal/mediastore"
	"github.com/open-rails/contentkit/media"
	"github.com/open-rails/contentkit/media/layout"
)

func TestUploadAcceptanceAndRetry(t *testing.T) {
	w := newWorld(t)
	a := w.apps[0]
	logs, err := os.CreateTemp(t.TempDir(), "media-log")
	must(t, err)
	t.Cleanup(func() { must(t, logs.Close()) })
	a.deps.Logger = slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	// contended names a version whose manifest writes the bucket refuses as
	// if another writer always won.
	var contended atomic.Value
	attachMediaWith(t, w, a, func(store media.Store) media.Store {
		return &countingStore{Store: store, failPut: func(key string) error {
			if v, _ := contended.Load().(string); v != "" && strings.Contains(key, v) && strings.HasSuffix(key, layout.ManifestName) {
				return mediastore.ErrPreconditionFailed
			}
			return nil
		}}
	})
	owner, credential := w.person(t, 0)
	authtest.GrantRole(t, w.tenant[0], a.group, iam.UserSubject(owner.ID), w.writer)
	client := a.client(credential)
	payload := imageBytes(t)

	t.Run("queue_priority", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			priority int
		}{
			{"interactive", 1},
			{"import", 4},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ref := galleryRef(t, client, tc.name+" upload priority")
				files := []ck.MediaFile{{Path: "pages/one.png", Type: "image/png", Body: bytes.NewReader(payload)}}
				uploader := client
				if tc.name == "import" {
					cfg := a.cfg
					mediaConfig := *cfg.Media
					mediaConfig.HostCommitJobClass = media.VideoBackfill
					cfg.Media = &mediaConfig
					importEngine, err := ck.New(t.Context(), cfg, a.deps)
					must(t, err)
					t.Cleanup(func() { must(t, importEngine.Close(context.Background())) })
					uploader = importEngine.Client()
				}
				_, err := uploader.IngestMedia(t.Context(), nil, ref.Media(), uuid.NewString(), files)
				must(t, err)
				awaitMediaReady(t, client, ref.Media())
				jobs := pgx.Identifier{a.cfg.Media.WorkerSchema, "river_job"}.Sanitize()
				for _, kind := range []string{"contentkit_media_ingest", "contentkit_media_derivatives"} {
					var priorities []int
					must(t, w.pool.QueryRow(t.Context(), "SELECT array_agg(DISTINCT priority ORDER BY priority) FROM "+jobs+
						" WHERE kind=$1 AND args->'ref'->>'content_id'=$2 AND args->>'editor' IS DISTINCT FROM 'true'", kind, ref.Version).Scan(&priorities))
					if !slices.Equal(priorities, []int{tc.priority}) {
						t.Errorf("%s priorities = %v, want [%d]", kind, priorities, tc.priority)
					}
				}
			})
		}
	})
	t.Run("editor_lookup_grant_log", func(t *testing.T) {
		ref := galleryRef(t, client, "editor lookup grant log")
		_, err := client.IngestMedia(t.Context(), nil, ref.Media(), uuid.NewString(), []ck.MediaFile{
			{Path: "pages/one.png", Type: "image/png", Body: bytes.NewReader(payload), Meta: map[string]any{"legacy_image": "fixture"}},
		})
		must(t, err)
		host := a.engine.Client()
		query := ck.GetMediaQuery{Prefix: "pages/", Editor: true, Limit: 1}
		read, err := host.GetMedia(t.Context(), ref.Kind, ref.Version, query)
		must(t, err)
		if len(read.Files) != 1 || read.Files[0].Meta["legacy_image"] != "fixture" || read.Expires == 0 {
			t.Fatalf("editor lookup lost upload metadata or grant: %+v", read)
		}
		status, err := host.GetMedia(t.Context(), ref.Kind, ref.Version, ck.GetMediaQuery{Status: true})
		must(t, err)
		if status.Status == nil || len(status.Files) != 0 || status.Expires != 0 {
			t.Fatalf("status lookup did not return counts without a grant: %+v", status)
		}
		grantLogs := func() []string {
			t.Helper()
			body, err := os.ReadFile(logs.Name())
			must(t, err)
			var grants []string
			for line := range strings.SplitSeq(string(body), "\n") {
				if strings.Contains(line, ref.Version) && strings.Contains(line, `msg="media urls signed"`) {
					grants = append(grants, line)
				}
			}
			return grants
		}
		if grants := grantLogs(); len(grants) != 0 {
			t.Fatalf("expected no grant logs for host lookups, got %q", grants)
		}

		read, err = client.GetMedia(t.Context(), ref.Kind, ref.Version, query)
		must(t, err)
		if len(read.Files) != 1 || read.Files[0].Meta["legacy_image"] != "fixture" || read.Expires == 0 {
			t.Fatalf("authenticated editor lookup lost upload metadata or grant: %+v", read)
		}
		if grants := grantLogs(); len(grants) != 1 || !strings.Contains(grants[0], "level=INFO") {
			t.Fatalf("expected one info grant log for the authenticated editor lookup, got %q", grants)
		}
	})
	t.Run("CK-J09-S02_draft_progress_survives_engine_reopen", func(t *testing.T) {
		ref := galleryRef(t, client, "reopen accepted upload")
		_, err := client.IngestMedia(t.Context(), nil, ref.Media(), uuid.NewString(), []ck.MediaFile{{Path: "pages/one.png", Type: "image/png", Body: bytes.NewReader(payload)}})
		must(t, err)
		cfg := a.cfg
		cfg.Database.SkipMigrations = true
		reopened, err := ck.New(t.Context(), cfg, a.deps)
		must(t, err)
		defer func() { must(t, reopened.Close(context.Background())) }()
		ready := awaitMediaReady(t, reopened.Client(), ref.Media())
		if ready.Status == nil || ready.Status.Uploads.Total != 1 || ready.Status.Uploads.Completed != 1 {
			t.Fatalf("reopened processing status: %+v", ready.Status)
		}
		_, err = a.client("").GetContent(t.Context(), ref.ID, ck.GetContentQuery{})
		requireError(t, err, 404, "not_found")
		status, err := client.GetMedia(t.Context(), ref.Kind, ref.Version, ck.GetMediaQuery{Status: true})
		must(t, err)
		if status.Status == nil || status.Status.State != media.StateReady || len(status.Files) != 0 || status.Expires != 0 {
			t.Fatalf("status read either lost progress or issued a capability: %+v", status)
		}
	})
	t.Run("CK-J09-S03_foreign_owner_and_version_cannot_adopt_staged_bytes", func(t *testing.T) {
		ref := galleryRef(t, client, "owned upload")
		op := stageFile(t, client, ref.Media(), "pages/one.png", payload)
		_, outsider := w.person(t, 0)
		_, err := a.client(outsider).PostMediaUploadCommit(t.Context(), media.CommitBody{Ref: ref.Media(), OperationID: uuid.NewString(), Ops: []media.Op{op}})
		requireError(t, err, 403, "forbidden")
		other := galleryRef(t, client, "another version folder")
		_, err = client.PostMediaUploadCommit(t.Context(), media.CommitBody{Ref: other.Media(), OperationID: uuid.NewString(), Ops: []media.Op{op}})
		requireError(t, err, 409, "not_uploaded")
		// A version is its own item: its parent's id names none to stage into.
		_, err = client.PostMediaUploadPresign(t.Context(), media.PresignBody{Ref: media.RefBody{Kind: other.Kind, ID: other.ID}, Path: "pages/two.png", Type: "image/png", Size: int64(len(payload)), SHA256: digestBytes(payload)})
		requireError(t, err, 403, "forbidden")
		_, err = client.PostMediaUploadCommit(t.Context(), media.CommitBody{Ref: ref.Media(), OperationID: uuid.NewString(), Ops: []media.Op{op}})
		must(t, err)
		ready := awaitMediaReady(t, client, ref.Media())
		requireMediaPaths(t, ready, "pages/one.png", "reader/one.webp")
		// A caller cannot choose a sibling app in either the request body or mount.
		_, err = w.apps[1].client(credential).GetContent(t.Context(), ref.ID, ck.GetContentQuery{})
		requireError(t, err, 404, "not_found")
	})
	t.Run("CK-J09-S04_invalid_type_path_size_and_checksum_leave_no_adopted_files", func(t *testing.T) {
		ref := galleryRef(t, client, "validation")
		valid := media.PresignBody{Ref: ref.Media(), Path: "pages/one.png", Type: "image/png", Size: int64(len(payload)), SHA256: digestBytes(payload)}
		for _, tc := range []struct {
			name   string
			change func(*media.PresignBody)
			status int
			code   string
		}{
			{"type", func(b *media.PresignBody) { b.Type = "application/javascript" }, 415, "type_not_allowed"},
			{"path", func(b *media.PresignBody) { b.Path = "../cover.png" }, 404, "not_found"},
			{"size", func(b *media.PresignBody) { b.Size = 2 << 20 }, 413, "too_large"},
			{"digest", func(b *media.PresignBody) { b.SHA256 = "not-a-digest" }, 400, "invalid_request"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				b := valid
				tc.change(&b)
				_, err := client.PostMediaUploadPresign(t.Context(), b)
				requireError(t, err, tc.status, tc.code)
			})
		}
		plan := uploadPlan(t, client, ref.Media(), "pages/one.png", "image/png", payload)
		corrupt := bytes.Clone(payload)
		corrupt[len(corrupt)-1] ^= 1
		code, _ := transfer(t, *plan.Put, corrupt)
		if code < 400 {
			t.Fatalf("S3 accepted checksum mismatch: %d", code)
		}
		_, err := client.PostMediaUploadCommit(t.Context(), media.CommitBody{Ref: ref.Media(), OperationID: uuid.NewString(), Ops: []media.Op{{Op: media.OpPut, Path: plan.Path, Blob: plan.Blob}}})
		requireError(t, err, 409, "not_uploaded")
		read, err := client.GetMedia(t.Context(), ref.Kind, ref.Version, ck.GetMediaQuery{Editor: true})
		must(t, err)
		if len(read.Files) != 0 {
			t.Fatalf("rejected upload appeared in manifest: %+v", read.Files)
		}
		if code, body := transfer(t, *plan.Put, payload); code != 200 {
			t.Fatalf("valid checksum control: %d %s", code, body)
		}
	})
	t.Run("CK-J09-S05_file_count_rejection_is_atomic", func(t *testing.T) {
		ref := galleryRef(t, client, "file count boundary")
		var ops []media.Op
		for i := 0; i < 5; i++ {
			ops = append(ops, stageFile(t, client, ref.Media(), fmt.Sprintf("pages/%d.png", i), payload))
		}
		_, err := client.PostMediaUploadCommit(t.Context(), media.CommitBody{Ref: ref.Media(), OperationID: uuid.NewString(), Ops: ops})
		requireError(t, err, 409, "too_many_files")
		read, err := client.GetMedia(t.Context(), ref.Kind, ref.Version, ck.GetMediaQuery{Editor: true})
		must(t, err)
		if len(read.Files) != 0 {
			t.Fatal("over-limit batch partially committed")
		}
		_, err = client.PostMediaUploadCommit(t.Context(), media.CommitBody{Ref: ref.Media(), OperationID: uuid.NewString(), Ops: ops[:4]})
		must(t, err)
		read = awaitMediaReady(t, client, ref.Media())
		seen := map[string]bool{}
		for _, file := range read.Files {
			if file.Upload {
				seen[file.Path] = true
			}
		}
		for i := 0; i < 4; i++ {
			if !seen[fmt.Sprintf("pages/%d.png", i)] {
				t.Fatal("at-limit batch lost an accepted file")
			}
		}
		if seen["pages/4.png"] {
			t.Fatal("refused fifth file was adopted")
		}
	})
	t.Run("late_page_without_index_goes_after_its_name_predecessor", func(t *testing.T) {
		ref := galleryRef(t, client, "late page placement")
		commit := func(ops ...media.Op) {
			t.Helper()
			_, err := client.PostMediaUploadCommit(t.Context(), media.CommitBody{Ref: ref.Media(), OperationID: uuid.NewString(), Ops: ops})
			must(t, err)
		}
		commit(stageFile(t, client, ref.Media(), "pages/01.png", payload), stageFile(t, client, ref.Media(), "pages/03.png", payload))
		first := 0
		commit(media.Op{Op: media.OpMove, Path: "pages/03.png", Index: &first})
		commit(stageFile(t, client, ref.Media(), "pages/02.png", payload))
		read, err := client.GetMedia(t.Context(), ref.Kind, ref.Version, ck.GetMediaQuery{Editor: true})
		must(t, err)
		var order []string
		for _, file := range read.Files {
			if file.Upload {
				order = append(order, file.Path)
			}
		}
		// 02 follows 01; the page moved to the front stays there.
		if want := []string{"pages/03.png", "pages/01.png", "pages/02.png"}; !slices.Equal(order, want) {
			t.Fatalf("page order = %v; want %v", order, want)
		}
	})
	t.Run("CK-J11-S01_lost_commit_response_replays_exact_batch", func(t *testing.T) {
		ref := galleryRef(t, client, "commit response lost")
		op := stageFile(t, client, ref.Media(), "pages/one.png", payload)
		batch := media.CommitBody{Ref: ref.Media(), OperationID: uuid.NewString(), Ops: []media.Op{op}}
		var accepted atomic.Bool
		proxy := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, in *http.Request) {
			request, err := http.NewRequestWithContext(in.Context(), in.Method, a.server.URL+in.URL.RequestURI(), in.Body)
			if err != nil {
				t.Error(err)
				return
			}
			request.Header = in.Header.Clone()
			res, err := http.DefaultClient.Do(request)
			if err != nil {
				t.Error(err)
				return
			}
			defer res.Body.Close()
			_, _ = io.Copy(io.Discard, res.Body)
			if res.StatusCode != 200 {
				t.Errorf("upstream commit returned %d", res.StatusCode)
			}
			accepted.Store(res.StatusCode == 200)
			connection, _, err := out.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			connection.Close()
		}))
		defer proxy.Close()
		uncertain := ck.NewClient(proxy.URL+"/content", &http.Client{Transport: bearerTransport{test: t, auth: w.auth, token: credential, base: http.DefaultTransport}})
		_, err := uncertain.PostMediaUploadCommit(t.Context(), batch)
		if err == nil || !accepted.Load() {
			t.Fatalf("did not lose an accepted response: %v accepted=%v", err, accepted.Load())
		}
		_, err = client.PostMediaUploadCommit(t.Context(), batch)
		must(t, err)
		read := awaitMediaReady(t, client, ref.Media())
		requireMediaPaths(t, read, "pages/one.png", "reader/one.webp")
		_, err = a.client("").GetContent(t.Context(), ref.ID, ck.GetContentQuery{})
		requireError(t, err, 404, "not_found")
	})
	t.Run("CK-J11-S02_changed_batch_reusing_operation_id_conflicts", func(t *testing.T) {
		ref := galleryRef(t, client, "commit identity")
		op := stageFile(t, client, ref.Media(), "pages/one.png", payload)
		batch := media.CommitBody{Ref: ref.Media(), OperationID: uuid.NewString(), Ops: []media.Op{op}}
		_, err := client.PostMediaUploadCommit(t.Context(), batch)
		must(t, err)
		batch.Ops = []media.Op{{Op: media.OpRemove, Path: op.Path}}
		_, err = client.PostMediaUploadCommit(t.Context(), batch)
		requireError(t, err, 409, "conflict")
		read := awaitMediaReady(t, client, ref.Media())
		requireMediaPaths(t, read, "pages/one.png", "reader/one.webp")
		// An item that keeps changing is not a reused id: the same batch is
		// worth retrying.
		contended.Store(ref.Version)
		retried := media.CommitBody{Ref: ref.Media(), OperationID: uuid.NewString(), Ops: []media.Op{{Op: media.OpRemove, Path: op.Path}}}
		_, err = client.PostMediaUploadCommit(t.Context(), retried)
		contended.Store("")
		requireError(t, err, 503, "unavailable")
		var got *ck.Error
		if errors.As(err, &got) && got.RetryAfter <= 0 {
			t.Fatalf("contention answered no Retry-After: %+v", got)
		}
		_, err = client.PostMediaUploadCommit(t.Context(), retried)
		must(t, err)
	})
	t.Run("CK-J09-S06_image_edit_preserves_published_access_and_source_bytes", func(t *testing.T) {
		ref := galleryRef(t, client, "immutable image edit")
		_, err := client.IngestMedia(t.Context(), nil, ref.Media(), uuid.NewString(), []ck.MediaFile{{Path: "pages/one.png", Type: "image/png", Body: bytes.NewReader(payload)}})
		must(t, err)
		_, err = client.PostContentPublish(t.Context(), ref.ID, catalog.PublishInput{})
		must(t, err)
		before := awaitMediaReady(t, client, ref.Media())
		awaitEditionPublication(t, a, client, ref.ID, ref.Version)
		var source string
		for _, file := range before.Files {
			if file.Path == "pages/one.png" {
				source = file.URL
			}
		}
		if source == "" {
			t.Fatal("source URL missing")
		}
		_, err = client.PostMediaUploadCommit(t.Context(), media.CommitBody{Ref: ref.Media(), OperationID: uuid.NewString(), Ops: []media.Op{{Op: media.OpEdit, Path: "pages/one.png", Edit: &media.Edit{Rotate: 90}}}})
		must(t, err)
		awaitMediaReady(t, client, ref.Media())
		var read media.ReadResult
		waitForWithin(t, 45*time.Second, func() bool {
			wakeDuePublicationJobs(t, a)
			time.Sleep(50 * time.Millisecond)
			read, err = a.client("").GetMedia(t.Context(), ref.Kind, ref.Version, ck.GetMediaQuery{})
			return err == nil && len(read.Files) == 1 && read.Files[0].Path == "reader/one.webp" && read.Files[0].W == 32 && read.Files[0].H == 48
		})
		assertImage(t, read.Files[0].URL, 32, 48)
		res, err := http.Get(source)
		must(t, err)
		original, err := io.ReadAll(res.Body)
		res.Body.Close()
		must(t, err)
		if res.StatusCode != 200 || !bytes.Equal(original, payload) {
			t.Fatal("editing changed or revoked the immutable source bytes")
		}
		if read.Access != media.AccessFull {
			t.Fatalf("edit changed published access: %+v", read)
		}
	})
}
