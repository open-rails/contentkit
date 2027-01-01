package critical_test

import (
	"bytes"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	ck "github.com/open-rails/contentkit"
	"github.com/open-rails/contentkit/catalog"
	mediastore "github.com/open-rails/contentkit/internal/mediastore"
	"github.com/open-rails/contentkit/kinds"
	"github.com/open-rails/contentkit/media"
)

// Readiness is a pure function of the registry and manifest. A required
// upload counts only once attached (and, for pages, included); one that is
// present but processing or failed reports that state instead.
func TestRequiredUploadReadiness(t *testing.T) {
	registry, err := mediastore.NewRegistry(media.Config{Scope: newMediaScope(), Kinds: []media.Kind{
		{Name: "clip", Uploads: []media.Upload{
			{Path: "source", Types: []string{"video/mp4"}, MaxBytes: 1 << 20, Required: true},
			{Path: "poster", Types: []string{"image/png"}, MaxBytes: 1 << 20},
		}, Private: []media.Private{{Name: "stream", From: "source", To: "streams/", HLS: &media.HLS{Ladder: []int{144}}}}},
		{Name: "gallery", Uploads: []media.Upload{{Path: "pages/{name}", Types: []string{"image/png"}, MaxBytes: 1 << 20, Required: true}},
			Private: []media.Private{{Name: "reader", From: "pages/{name}", To: "reader/{name}.webp", Image: &media.Image{Width: 48, Height: 48}}}},
		{Name: "optional", Uploads: []media.Upload{{Path: "source", Types: []string{"video/mp4"}, MaxBytes: 1 << 20}}},
	}}, mediastore.Hooks{})
	must(t, err)
	failed := media.File{Path: "source.mp4", Type: "video/mp4", Blob: "sha256-failed"}
	failed.Failed = &media.Failure{Of: failed.Key(), Message: "unreadable"}
	poster := media.File{Path: "poster.png", Type: "image/png", Blob: "sha256-poster"}
	page := func(name string, included bool) media.File {
		return media.File{Path: "pages/" + name + ".png", Type: "image/png", Blob: "sha256-" + name, Meta: map[string]any{"page": map[string]any{"included": included}}}
	}
	for _, c := range []struct {
		name, kind, state string
		files             []media.File
		missing           []string
	}{
		{"no uploads", "clip", media.StateMissing, nil, []string{"source"}},
		{"only an optional upload", "clip", media.StateMissing, []media.File{poster}, []string{"source"}},
		{"source staged", "clip", media.StateProcessing, []media.File{{Path: "source.mp4", Type: "video/mp4", Staged: "u-1"}}, nil},
		{"source encoding", "clip", media.StateProcessing, []media.File{{Path: "source.mp4", Type: "video/mp4", Blob: "sha256-source", Pending: []string{"stream"}}}, nil},
		{"source encoded", "clip", media.StateReady, []media.File{poster, {Path: "source.mp4", Type: "video/mp4", Blob: "sha256-source"}}, nil},
		{"source not attached", "clip", media.StateMissing, []media.File{{Path: "source.mp4", Type: "video/mp4", Blob: "sha256-source", Unattached: true}}, []string{"source"}},
		{"source failed", "clip", media.StateFailed, []media.File{failed}, nil},
		{"one included page", "gallery", media.StateReady, []media.File{page("01", false), page("02", true)}, nil},
		{"every page excluded", "gallery", media.StateMissing, []media.File{page("01", false)}, []string{"pages/{name}"}},
		{"nothing required", "optional", media.StateReady, nil, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			k, err := registry.Kind(c.kind)
			must(t, err)
			got := k.Readiness(&mediastore.Manifest{V: media.ManifestVersion, Files: c.files})
			if got.State != c.state || !slices.Equal(got.Missing, c.missing) || got.Ready() != (c.state == media.StateReady) {
				t.Fatalf("readiness = %+v, want state %q missing %v", got, c.state, c.missing)
			}
		})
	}
}

// A version never releases without its required upload, or with a failed one. Releases made before
// the upload was required (a clip's source, a gallery's pages) are withdrawn by
// Reconcile, those holding it stay, and a withdrawn version returns once its
// source is uploaded and encoded.
func TestRequiredUploadHoldsRelease(t *testing.T) {
	m := newResilientMedia(t, func(c *ck.Config) {
		c.Media.Kinds[0].Publish = &media.Publish{Pages: "pages/{name}", Renditions: []string{"reader"}}
		c.Content.Kinds["clip"] = kinds.Kind{Route: "clips", Presentation: "player", Versions: kinds.VersionRules{Languages: "one", Hidden: true}}
		c.Media.Config.Kinds = append(c.Media.Config.Kinds, media.Kind{Name: "clip", KeepOriginals: true,
			Uploads: []media.Upload{{Path: "source", Types: []string{"video/mp4"}, MaxBytes: 10 << 20}, {Path: "poster", Types: []string{"image/png"}, MaxBytes: 1 << 20}},
			Private: []media.Private{{Name: "stream", From: "source", To: "streams/", HLS: &media.HLS{Ladder: []int{144}}}},
			Public:  []media.Public{{Name: "poster", From: "poster", To: "poster-{w}.webp", Widths: []int{16}, Image: media.Image{Aspect: media.Square}}},
		})
	})
	encoded := filepath.Join(t.TempDir(), "source.mp4")
	command := exec.CommandContext(t.Context(), "ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=256x144:rate=12", "-t", "1", "-an", "-c:v", "libx264", "-threads", "1", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-movflags", "+faststart", encoded)
	if out, err := command.CombinedOutput(); err != nil {
		t.Fatalf("create real video source: %v %s", err, out)
	}
	video, err := os.ReadFile(encoded)
	must(t, err)
	source := func() ck.MediaFile {
		return ck.MediaFile{Path: "source.mp4", Type: "video/mp4", Body: bytes.NewReader(video)}
	}
	unreadable := func() ck.MediaFile {
		return ck.MediaFile{Path: "source.mp4", Type: "video/mp4", Body: strings.NewReader("not a video")}
	}
	poster := func() ck.MediaFile {
		return ck.MediaFile{Path: "poster.png", Type: "image/png", Body: bytes.NewReader(imageBytes(t))}
	}
	admin := m.app.engine.Client()
	publish := func(ref versionRef) {
		_, err := admin.PostContentPublish(t.Context(), ref.ID, catalog.PublishInput{})
		must(t, err)
	}
	draft := func(title string, files ...ck.MediaFile) versionRef {
		item, err := admin.PostContents(t.Context(), catalog.ContentInput{Kind: "clip", Versions: []catalog.VersionInput{{Languages: []string{"en"}, Text: map[string]catalog.VersionText{"en": {Title: title}}}}})
		must(t, err)
		ref := versionRef{Kind: "clip", ID: item.ID, Version: item.Versions[0].ID}
		_, err = admin.IngestMedia(t.Context(), http.DefaultClient, ref.Media(), uuid.NewString(), files)
		must(t, err)
		return ref
	}
	clip := func(title string, files ...ck.MediaFile) versionRef {
		ref := draft(title, files...)
		publish(ref)
		return ref
	}
	gallery := func(title string, files ...ck.MediaFile) versionRef {
		ref := galleryRef(t, admin, title)
		_, err := admin.IngestMedia(t.Context(), http.DefaultClient, ref.Media(), uuid.NewString(), files)
		must(t, err)
		publish(ref)
		return ref
	}
	cover := func() ck.MediaFile {
		return ck.MediaFile{Path: "cover.png", Type: "image/png", Body: bytes.NewReader(imageBytes(t))}
	}
	version := func(ref versionRef) catalog.Version {
		v, err := getVersion(t.Context(), admin, ref.Version)
		must(t, err)
		return v
	}
	publication := func(ref versionRef) string {
		if p := version(ref).Publication; p != nil {
			return p.State
		}
		return ""
	}
	itemState := func(ref versionRef) string {
		read, err := admin.GetMedia(t.Context(), ref.Kind, ref.Version, ck.GetMediaQuery{Editor: true})
		must(t, err)
		if read.Status == nil || read.Status.State != read.State {
			t.Fatalf("editor read state %q disagrees with its status %+v", read.State, read.Status)
		}
		return read.State
	}
	listed := func(kind string) []string {
		page, err := m.app.client("").GetContents(t.Context(), ck.GetContentsQuery{Kind: kind})
		must(t, err)
		var ids []string
		for _, c := range page.Contents {
			ids = append(ids, c.ID)
		}
		slices.Sort(ids)
		return ids
	}
	ids := func(refs ...versionRef) []string {
		var out []string
		for _, ref := range refs {
			out = append(out, ref.ID)
		}
		slices.Sort(out)
		return out
	}
	stopWorker := startVideoFailureWorker(t, m)

	// Before the source is required, a version without one releases: the
	// data an import leaves behind.
	kept := clip("Encoded before the rule", source(), poster())
	legacy := clip("Released without a source", poster())
	broken := clip("Released with a broken source", unreadable())
	paged := gallery("Pages before the rule", ck.MediaFile{Path: "pages/01.png", Type: "image/png", Body: bytes.NewReader(imageBytes(t))}, cover())
	pageless := gallery("Released without pages", cover())
	for _, ref := range []versionRef{kept, legacy, broken, paged, pageless} {
		awaitEditionPublication(t, m.app, admin, ref.ID, ref.Version)
	}
	waitForWithin(t, 20*time.Second, func() bool {
		return itemState(broken) == media.StateFailed && slices.Equal(listed("clip"), ids(kept, legacy, broken)) && slices.Equal(listed("gallery"), ids(paged, pageless))
	})
	stopWorker()
	m.app.server.Close()
	must(t, m.app.engine.Close(t.Context()))
	for i := range m.app.cfg.Media.Kinds {
		if name := m.app.cfg.Media.Kinds[i].Name; name == "clip" || name == "gallery" {
			m.app.cfg.Media.Kinds[i].Uploads[0].Required = true
		}
	}
	m.app.engine, err = ck.New(t.Context(), m.app.cfg, m.app.deps)
	must(t, err)
	m.app.server = mountEngine(t, m.app.engine)
	config, err := m.app.cfg.MediaKinds()
	must(t, err)
	m.config.Kinds = config
	m.registry, err = mediastore.NewRegistry(config, mediastore.Hooks{})
	must(t, err)
	admin = m.app.engine.Client()
	m.wire.mu.Lock()
	m.wire.refuseOutput = func(r *http.Request) bool {
		return r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/"+kept.Version+"/manifest.json")
	}
	m.wire.mu.Unlock()
	reconciled, err := m.app.engine.Reconcile(t.Context())
	m.wire.mu.Lock()
	m.wire.refuseOutput = nil
	m.wire.mu.Unlock()
	if err == nil || !strings.Contains(err.Error(), kept.Version) {
		t.Errorf("Reconcile reported %v for the failed manifest read of %s", err, kept.Version)
	}
	if reconciled.Releases != 3 {
		t.Fatalf("Reconcile queued %d releases, want the clips without a usable source and the gallery without pages", reconciled.Releases)
	}
	must(t, m.app.engine.StartJobs(t.Context()))
	startVideoFailureWorker(t, m)

	waitForWithin(t, 45*time.Second, func() bool {
		wakeDuePublicationJobs(t, m.app)
		return !version(legacy).Live && publication(legacy) == "pending" && !version(broken).Live && !version(pageless).Live && publication(pageless) == "pending"
	})
	waitForWithin(t, 20*time.Second, func() bool {
		return slices.Equal(listed("clip"), ids(kept)) && slices.Equal(listed("gallery"), ids(paged))
	})
	_, err = m.app.client("").GetVersion(t.Context(), legacy.Version, ck.GetVersionQuery{})
	requireError(t, err, 404, "not_found")
	if !version(kept).Live || !version(paged).Live {
		t.Fatal("Reconcile withdrew a release that holds its required upload")
	}
	for _, ref := range []versionRef{legacy, pageless} {
		if state := itemState(ref); state != media.StateMissing {
			t.Fatalf("editors read a %s without its required upload as %q, want missing", ref.Kind, state)
		}
	}

	// A version published without its source, or with one that failed, never activates a release.
	for state, ref := range map[string]versionRef{
		media.StateMissing: clip("Published without a source", poster()),
		media.StateFailed:  clip("Published with a broken source", unreadable()),
	} {
		waitForWithin(t, 45*time.Second, func() bool {
			wakeDuePublicationJobs(t, m.app)
			return publication(ref) == "pending" && itemState(ref) == state && currentPublicationJob(t, m.app, ref.Version).ID == 0
		})
		var released bool
		must(t, m.pool.QueryRow(t.Context(), `SELECT released FROM `+pgx.Identifier{m.schema, "content_versions"}.Sanitize()+` WHERE tenant_id=$1 AND id=$2`,
			publicationTenant(m.app), ref.Version).Scan(&released))
		if v := version(ref); released || v.Live || v.PublishedAt != nil {
			t.Fatalf("a version whose source is %s was released: released=%v live=%v published_at=%v", state, released, v.Live, v.PublishedAt)
		}
	}

	// The withdrawn version's source arrives: it stays unreleased while its
	// stream encodes, then releases.
	hold := m.wire.pause(t, func(r *http.Request) bool {
		return r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/internal/") && strings.HasPrefix(r.Header.Get("Content-Type"), "video/mp4") && !strings.HasSuffix(r.URL.Path, digestBytes(video))
	})
	_, err = admin.IngestMedia(t.Context(), http.DefaultClient, legacy.Media(), uuid.NewString(), []ck.MediaFile{source()})
	must(t, err)
	select {
	case <-hold.arrived:
	case <-time.After(60 * time.Second):
		t.Fatal("the encode never reached its held output")
	}
	wakeDuePublicationJobs(t, m.app)
	if state := itemState(legacy); state != media.StateProcessing || version(legacy).Live {
		t.Fatalf("a version released while its source encoded: state=%q", state)
	}
	hold.unblock()
	awaitMediaReady(t, admin, legacy.Media())
	awaitEditionPublication(t, m.app, admin, legacy.ID, legacy.Version)
	waitForWithin(t, 20*time.Second, func() bool { return slices.Equal(listed("clip"), ids(kept, legacy)) })
	reconciled, err = m.app.engine.Reconcile(t.Context())
	must(t, err)
	if reconciled.Releases != 0 {
		t.Fatalf("Reconcile queued %d releases after every live release held its source", reconciled.Releases)
	}
}
