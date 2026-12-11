package versionstore

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/open-rails/contentkit/access"
	mediastore "github.com/open-rails/contentkit/internal/mediastore"
	"github.com/open-rails/contentkit/media"
	"github.com/open-rails/contentkit/media/layout"
	versions "github.com/open-rails/contentkit/media/versions"
)

type stubArchiveStore struct {
	media.Store
	body    []byte
	objSize int64
	readN   int64
	byKey   map[string][]byte
}

func (s *stubArchiveStore) Get(_ context.Context, key string, _ media.GetOptions) (io.ReadCloser, media.Object, error) {
	if s.byKey != nil {
		b := s.byKey[key]
		return &countingReadCloser{r: bytes.NewReader(b), n: &s.readN}, media.Object{Key: key, Size: int64(len(b))}, nil
	}
	return &countingReadCloser{r: bytes.NewReader(s.body), n: &s.readN}, media.Object{Key: key, Size: s.objSize}, nil
}

type countingReadCloser struct {
	r io.Reader
	n *int64
}

func (c *countingReadCloser) Read(p []byte) (int, error) {
	k, err := c.r.Read(p)
	*c.n += int64(k)
	return k, err
}

func (c *countingReadCloser) Close() error { return nil }

type stubMarkPolicy struct {
	marked int
}

func (p *stubMarkPolicy) Decide(context.Context, versions.DownloadRequest) (versions.DownloadDecision, error) {
	return versions.DownloadDecision{Allowed: true}, nil
}

func (p *stubMarkPolicy) Mark(_ context.Context, _ access.Actor, _ string, _ int, raw []byte) ([]byte, string, error) {
	p.marked++
	return raw, ".png", nil
}

type deadlineResponseWriter struct {
	*httptest.ResponseRecorder
	deadlines []time.Time
}

func (d *deadlineResponseWriter) SetWriteDeadline(t time.Time) error {
	d.deadlines = append(d.deadlines, t)
	return nil
}

func TestStreamZipCapsMarkedPageBytes(t *testing.T) {
	prev := maxMarkedPageBytes
	maxMarkedPageBytes = 1024
	defer func() { maxMarkedPageBytes = prev }()

	scope := layout.Scope{
		TenantID: "0190a000-0000-7000-8000-000000000001",
		AppID:    "0190a000-0000-7000-8000-000000000002",
	}
	reg, err := mediastore.NewRegistry(media.Config{
		Scope: scope,
		Kinds: []media.Kind{{
			Name:    "gallery",
			Uploads: []media.Upload{{Path: "pages/{name}", Types: []string{"image/png"}, MaxBytes: 1 << 20}},
		}},
	}, mediastore.Hooks{})
	if err != nil {
		t.Fatal(err)
	}

	// Body is 8 KiB even though object metadata claims 512 bytes: LimitReader must stop at 1025 bytes.
	store := &stubArchiveStore{body: bytes.Repeat([]byte("A"), 8192), objSize: 512}
	manifests, err := mediastore.NewManifests(store, reg, mediastore.ManifestOptions{})
	if err != nil {
		t.Fatal(err)
	}
	policy := &stubMarkPolicy{}
	svc := &Service{
		o:  Options{Policy: policy},
		m:  Media{Manifests: manifests},
		dl: &quotas{marked: newMarkedStreamLimiter(2, 16)},
	}
	a := &Archive{
		ctx:     t.Context(),
		s:       svc,
		entries: []zipEntry{{Name: "001.png", Key: "k1", Size: 512}},
		mark:    []int{0},
		who:     access.Actor{ID: "u-1"},
	}

	var out bytes.Buffer
	err = svc.streamZip(t.Context(), &out, a, 0)
	if err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("streamZip oversized marked page error = %v, want size limit error", err)
	}
	if policy.marked != 0 {
		t.Fatalf("Policy.Mark was called %d times on oversized page, want 0", policy.marked)
	}
	if store.readN > maxMarkedPageBytes+1 {
		t.Fatalf("read %d bytes from oversized page, want <= %d", store.readN, maxMarkedPageBytes+1)
	}
}

func TestMarkedStreamLimiterCapsConcurrency(t *testing.T) {
	lim := newMarkedStreamLimiter(2, 3)

	r1, ok := lim.acquire("user:a")
	if !ok {
		t.Fatal("first acquire for user:a failed")
	}
	r2, ok := lim.acquire("user:a")
	if !ok {
		t.Fatal("second acquire for user:a failed")
	}
	if !lim.atLimit("user:a") {
		t.Fatal("expected user:a to be at per-actor limit")
	}
	if _, ok := lim.acquire("user:a"); ok {
		t.Fatal("expected third concurrent acquire for user:a to be rejected")
	}

	r3, ok := lim.acquire("user:b")
	if !ok {
		t.Fatal("acquire for user:b should succeed within global cap")
	}
	if !lim.atLimit("user:c") {
		t.Fatal("expected global cap to be reached")
	}
	if _, ok := lim.acquire("user:c"); ok {
		t.Fatal("expected acquire past global cap to be rejected")
	}

	// Verify streamZip returns *versions.QuotaError when limiter is saturated.
	svc := &Service{dl: &quotas{marked: lim}}
	a := &Archive{ctx: t.Context(), s: svc, mark: []int{0}, who: access.Actor{ID: "u-c"}}
	err := svc.streamZip(t.Context(), io.Discard, a, 0)
	var qe *versions.QuotaError
	if !errors.As(err, &qe) {
		t.Fatalf("streamZip under saturated limiter = %v, want *versions.QuotaError", err)
	}

	r1()
	r2()
	r3()
	if lim.atLimit("user:a") || lim.atLimit("user:c") {
		t.Fatal("expected limiter to clear after releases")
	}
}

func TestArchiveWriterSetsWriteDeadline(t *testing.T) {
	rw := &deadlineResponseWriter{ResponseRecorder: httptest.NewRecorder()}
	aw := newArchiveWriter(t.Context(), rw, rw)
	if _, err := aw.Write([]byte("hello")); err != nil {
		t.Fatalf("Write failed: %v", err)
	}
	if len(rw.deadlines) != 1 {
		t.Fatalf("SetWriteDeadline calls = %d, want 1", len(rw.deadlines))
	}
	if rw.deadlines[0].Before(time.Now().Add(archiveWriteTimeout - 5*time.Second)) {
		t.Fatalf("write deadline %v too soon", rw.deadlines[0])
	}
}

func TestStreamZipStreamsUnmarkedPagesPastMarkedLimit(t *testing.T) {
	prev := maxMarkedPageBytes
	maxMarkedPageBytes = 1024
	defer func() { maxMarkedPageBytes = prev }()

	scope := layout.Scope{
		TenantID: "0190a000-0000-7000-8000-000000000001",
		AppID:    "0190a000-0000-7000-8000-000000000002",
	}
	reg, err := mediastore.NewRegistry(media.Config{
		Scope: scope,
		Kinds: []media.Kind{{
			Name:    "gallery",
			Uploads: []media.Upload{{Path: "pages/{name}", Types: []string{"image/png"}, MaxBytes: 1 << 20}},
		}},
	}, mediastore.Hooks{})
	if err != nil {
		t.Fatal(err)
	}

	markedPage := bytes.Repeat([]byte("M"), 512)
	unmarkedLargePage := bytes.Repeat([]byte("U"), 4096) // > maxMarkedPageBytes, must stream directly
	store := &stubArchiveStore{
		byKey: map[string][]byte{
			"k1": markedPage,
			"k2": unmarkedLargePage,
		},
	}
	manifests, err := mediastore.NewManifests(store, reg, mediastore.ManifestOptions{})
	if err != nil {
		t.Fatal(err)
	}
	policy := &stubMarkPolicy{}
	svc := &Service{
		o:  Options{Policy: policy},
		m:  Media{Manifests: manifests},
		dl: &quotas{marked: newMarkedStreamLimiter(2, 16)},
	}
	a := &Archive{
		ctx: t.Context(),
		s:   svc,
		entries: []zipEntry{
			{Name: "001.png", Key: "k1", Size: int64(len(markedPage))},
			{Name: "002.png", Key: "k2", Size: int64(len(unmarkedLargePage))},
		},
		mark: []int{0},
		who:  access.Actor{ID: "u-1"},
	}

	var out bytes.Buffer
	if err := svc.streamZip(t.Context(), &out, a, 0); err != nil {
		t.Fatalf("streamZip error = %v, want nil", err)
	}
	if policy.marked != 1 {
		t.Fatalf("Policy.Mark calls = %d, want 1", policy.marked)
	}
	zr, err := zip.NewReader(bytes.NewReader(out.Bytes()), int64(out.Len()))
	if err != nil {
		t.Fatalf("zip.NewReader: %v", err)
	}
	if len(zr.File) != 2 {
		t.Fatalf("zip entries = %d, want 2", len(zr.File))
	}
	rc, err := zr.File[1].Open()
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, unmarkedLargePage) {
		t.Fatalf("unmarked page length = %d, want %d", len(got), len(unmarkedLargePage))
	}
}
