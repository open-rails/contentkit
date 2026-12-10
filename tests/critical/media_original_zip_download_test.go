package critical_test

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	catalogstore "github.com/open-rails/contentkit/internal/catalogstore"
	mediastore "github.com/open-rails/contentkit/internal/mediastore"
	versionstore "github.com/open-rails/contentkit/internal/versionstore"

	"github.com/google/uuid"
	"github.com/open-rails/authkit"
	"github.com/open-rails/authkit/authtest"
	ck "github.com/open-rails/contentkit"
	"github.com/open-rails/contentkit/access"
	"github.com/open-rails/contentkit/catalog"
	"github.com/open-rails/contentkit/media"
	"github.com/open-rails/contentkit/media/token"
	"github.com/open-rails/contentkit/media/versions"
)

func TestOriginalZIPCannotBypassChapterRelease(t *testing.T) {
	w := newWorld(t)
	a := w.apps[0]
	store := &countingStore{}
	storage := attachMediaWith(t, w, a, func(s media.Store) media.Store { store.Store = s; return store }, func(c *ck.Config) {
		kind := &c.Media.Kinds[0]
		kind.Uploads = append(kind.Uploads, media.Upload{Path: "import/{name}", Types: []string{"application/zip"}, MaxBytes: 1 << 20},
			media.Upload{Path: "archive", Types: []string{"application/zip"}, MaxBytes: 1 << 20})
		kind.Publish = &media.Publish{Pages: "pages/{name}", Renditions: []string{"reader"}, Import: "import/{name}"}
		kind.Private = append(kind.Private, media.Private{Name: "archive-pages", From: "pages/{name}", To: "download-pages/{name}{ext}", Image: &media.Image{Format: media.ImageFormatSource}})
	})
	admin := a.engine.Client()
	ref := galleryRef(t, admin, "Original archive includes a future chapter")
	pages := [][]byte{chapterImage(t, 37), chapterImage(t, 41), chapterImage(t, 53), chapterImage(t, 89)}
	var uploaded bytes.Buffer
	archive := zip.NewWriter(&uploaded)
	for i, body := range pages {
		name := []string{"001.png", "002.png", "003.png", "020.png"}[i]
		file, err := archive.Create(name)
		must(t, err)
		_, err = file.Write(body)
		must(t, err)
	}
	must(t, archive.Close())
	_, err := admin.IngestMedia(t.Context(), http.DefaultClient, ref.Media(), uuid.NewString(), []ck.MediaFile{
		{Path: "import/original.zip", Type: "application/zip", Body: bytes.NewReader(uploaded.Bytes())},
		{Path: "archive.zip", Type: "application/zip", Body: bytes.NewReader(uploaded.Bytes())}})
	must(t, err)
	prepared := awaitMediaReady(t, admin, ref.Media())
	var paths []string
	for _, file := range prepared.Files {
		if file.Upload && strings.HasPrefix(file.Path, "pages/") {
			paths = append(paths, file.Path)
		}
	}
	if len(paths) != len(pages) {
		t.Fatalf("real ZIP did not produce %d page originals: %v", len(pages), paths)
	}
	future := w.clock.now().Add(time.Hour)
	_, err = admin.PutVersionSegments(t.Context(), ref.Version, catalog.SegmentsInput{Segments: []catalog.SegmentInput{{Title: "Released", StartPage: paths[0]}, {Title: "Future", StartPage: paths[len(paths)-1], ReleaseAt: &future}}})
	must(t, err)
	_, err = admin.PostContentPublish(t.Context(), ref.ID, catalog.PublishInput{})
	must(t, err)
	awaitEditionPublication(t, a, admin, ref.ID, ref.Version)
	reader := a.client("")
	var grant versions.FileDownload
	waitForWithin(t, 45*time.Second, func() bool {
		reply, err := reader.GetVersionDownload(t.Context(), ref.Version)
		must(t, err)
		if reply.Status == 202 {
			return false
		}
		must(t, reply.Decode(&grant))
		return grant.URL != ""
	})
	base, err := url.Parse(a.server.URL + "/content/v1/versions/" + ref.Version + "/download")
	must(t, err)
	relative, err := url.Parse(grant.URL)
	must(t, err)
	target := base.ResolveReference(relative).String()
	response, err := http.Get(target)
	must(t, err)
	body, err := io.ReadAll(response.Body)
	response.Body.Close()
	must(t, err)
	if response.StatusCode != 200 {
		t.Fatalf("released-set archive failed: HTTP%d %s", response.StatusCode, body)
	}
	released, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
	must(t, err)
	if len(released.File) != len(pages)-1 {
		t.Fatalf("released-set ZIP includes %d files, want %d", len(released.File), len(pages)-1)
	}
	for i, entry := range released.File {
		file, err := entry.Open()
		must(t, err)
		page, err := io.ReadAll(file)
		file.Close()
		must(t, err)
		if !bytes.Equal(page, pages[i]) {
			t.Fatalf("released archive selected the wrong bytes for %s", entry.Name)
		}
	}
	t.Run("CK-J13-S12_zip_ranges_skip_whole_pages_before_the_start", func(t *testing.T) {
		first, err := released.File[0].DataOffset()
		must(t, err)
		middle, err := released.File[1].DataOffset()
		must(t, err)
		last, err := released.File[2].DataOffset()
		must(t, err)
		firstEnd := first + int64(released.File[0].UncompressedSize64)
		lastEnd := last + int64(released.File[2].UncompressedSize64)
		for _, tc := range []struct {
			name       string
			start, end int64
			reads      int64
		}{
			{"first bytes", 0, 31, 0},
			{"middle page", middle + 8, middle + 31, 1},
			{"last page", last + 8, lastEnd - 1, 1},
			{"last descriptor boundary", lastEnd, lastEnd, 3},
			{"tail with central directory", lastEnd, int64(len(body)) - 1, 3},
			{"spanning pages", first + 8, last + 31, 0},
			{"single byte at page boundary", middle, middle, 1},
			{"page descriptor CRC", firstEnd + 4, firstEnd + 7, 0},
		} {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, target, nil)
			must(t, err)
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", tc.start, tc.end))
			before := store.reads.Load()
			res, err := http.DefaultClient.Do(req)
			must(t, err)
			got, err := io.ReadAll(res.Body)
			res.Body.Close()
			must(t, err)
			if res.StatusCode != http.StatusPartialContent || !bytes.Equal(got, body[tc.start:tc.end+1]) {
				t.Errorf("%s: HTTP %d, %d bytes, want 206 and the full ZIP's slice of %d bytes", tc.name, res.StatusCode, len(got), tc.end-tc.start+1)
			}
			if reads := store.reads.Load() - before; tc.reads != 0 && reads != tc.reads {
				t.Errorf("%s: read %d page objects, want %d", tc.name, reads, tc.reads)
			}
		}
	})

	// The lower-level media library permits a literal upload as Download.
	// Compose its real catalog/versions interfaces over the same published
	// item, selecting the retained original ZIP rather than the generated ZIP.
	// Do not fabricate an HLS-on-ZIP Engine configuration to reach this seam.
	model, err := a.cfg.MediaKinds()
	must(t, err)
	for i := range model.Kinds {
		if model.Kinds[i].Name == ref.Kind {
			model.Kinds[i].Download = "archive"
		}
	}
	owner := a.cfg.Scope.AppID.String()
	roles := authkit.NewRoles()
	roles.Root.Declare(access.Names(access.Permissions()...)...)
	identity, _ := authtest.New(t, authtest.WithConfig(func(c *authkit.Config) { c.Roles = roles }), authtest.WithDeps(func(d *authkit.Deps) { d.Postgres = w.pool }))
	cat, err := catalogstore.New(t.Context(), catalogstore.Options{Pool: w.pool, Schema: w.schema, Tenant: owner, Kinds: a.cfg.Content, Auth: identity.Authenticator(), Now: w.clock.now})
	must(t, err)
	service, err := versionstore.New(versionstore.Options{Pool: w.pool, Schema: w.schema, Tenant: owner, Kinds: a.cfg.Content, Auth: identity.Authenticator(), Resolver: cat.Resolver(), Facets: cat, Editions: cat, Now: w.clock.now,
		AccountExists: func(context.Context, string) (bool, error) { return false, nil }})
	must(t, err)
	registry, err := mediastore.NewRegistry(model, service.Hooks())
	must(t, err)
	jobs, err := mediastore.NewJobs(mediastore.JobsConfig{Manifests: mustManifests(t, storage.store, registry), Processes: mustQueue(t, w.pool, registry, a.cfg.Media.WorkerSchema)})
	must(t, err)
	ring, err := token.NewRing(storage.key, nil)
	must(t, err)
	uploads, err := mediastore.NewUploads(mediastore.UploadOptions{Store: storage.store, Manifests: jobs.Manifests(), Tickets: &ring})
	must(t, err)
	delivery, err := mediastore.NewReader(mediastore.ReaderOptions{Manifests: jobs.Manifests(), Delivery: media.Delivery{Mode: media.DeliverURL, Keys: deliveryKeys(t, storage.key)}})
	must(t, err)
	cache, err := mediastore.NewPGCache(w.pool, w.schema, registry, mediastore.CacheOptions{})
	must(t, err)
	must(t, service.Bind(versionstore.Media{Manifests: jobs.Manifests(), Cache: cache, Uploads: uploads, Jobs: jobs, Reader: delivery}))
	raw, err := service.Download(t.Context(), access.Actor{Anonymous: true, IP: "127.0.0.1"}, versions.Target{Content: ref.ID, Version: ref.Version})
	if !errors.Is(err, versionstore.ErrNoDownload) || raw != nil {
		t.Fatalf("raw original ZIP bypassed future chapter release: granted=%t error=%v", raw != nil, err)
	}
}
