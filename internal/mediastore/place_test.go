package mediastore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"testing"

	media "github.com/open-rails/contentkit/media"
	"github.com/open-rails/contentkit/media/layout"
)

type placeTestObj struct {
	body        []byte
	contentType string
	etag        string
}

type placeTestStore struct {
	media.Store
	mu   sync.Mutex
	objs map[string]placeTestObj
	seq  int
}

func newPlaceTestStore() *placeTestStore {
	return &placeTestStore{objs: map[string]placeTestObj{}}
}

func (s *placeTestStore) Capabilities(context.Context) (media.Capabilities, error) {
	return media.Capabilities{ConditionalPut: true, ChecksumSHA256: true, NeverVersioned: true}, nil
}

func (s *placeTestStore) Put(_ context.Context, key string, body io.Reader, size int64, opts media.PutOptions) (media.Object, error) {
	b, err := io.ReadAll(body)
	if err != nil {
		return media.Object{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if opts.IfNoneMatch == "*" {
		if _, exists := s.objs[key]; exists {
			return media.Object{}, ErrPreconditionFailed
		}
	}
	if opts.IfMatch != "" {
		cur, exists := s.objs[key]
		if !exists || cur.etag != opts.IfMatch {
			return media.Object{}, ErrPreconditionFailed
		}
	}
	s.seq++
	etag := fmt.Sprintf(`"e%d"`, s.seq)
	s.objs[key] = placeTestObj{body: b, contentType: opts.ContentType, etag: etag}
	return media.Object{Key: key, Size: int64(len(b)), ETag: etag, ContentType: opts.ContentType}, nil
}

func (s *placeTestStore) Get(_ context.Context, key string, _ media.GetOptions) (io.ReadCloser, media.Object, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, ok := s.objs[key]
	if !ok {
		return nil, media.Object{}, ErrNotFound
	}
	cp := append([]byte(nil), o.body...)
	return io.NopCloser(bytes.NewReader(cp)), media.Object{
		Key: key, Size: int64(len(cp)), ETag: o.etag, ContentType: o.contentType,
	}, nil
}

func (s *placeTestStore) Head(_ context.Context, key string) (media.Object, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, ok := s.objs[key]
	if !ok {
		return media.Object{}, ErrNotFound
	}
	return media.Object{Key: key, Size: int64(len(o.body)), ETag: o.etag, ContentType: o.contentType}, nil
}

func (s *placeTestStore) Delete(_ context.Context, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.objs, key)
	return nil
}

func TestLooksLikeActiveMarkup(t *testing.T) {
	for _, tc := range []struct {
		name string
		body []byte
		want bool
	}{
		{"html doc", []byte("<html><body><script>alert(1)</script></body></html>"), true},
		{"doctype with whitespace", []byte(" \n\t<!DOCTYPE html><script>x</script>"), true},
		{"bare svg", []byte(`<svg xmlns="http://www.w3.org/2000/svg" onload="alert(1)"/>`), true},
		{"svg with utf8 bom", append([]byte{0xEF, 0xBB, 0xBF}, []byte("<SVG onload=alert(1)>")...), true},
		{"xml prolog", []byte(`<?xml version="1.0"?><svg xmlns="http://www.w3.org/2000/svg"/>`), true},
		{"png signature", []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0, 0, 0, 13}, false},
		{"jpeg signature", []byte{0xFF, 0xD8, 0xFF, 0xE0, 0, 16, 'J', 'F', 'I', 'F', 0}, false},
		{"plain text non-markup", []byte("not a valid png file"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := looksLikeActiveMarkup(tc.body); got != tc.want {
				t.Fatalf("looksLikeActiveMarkup(%q) = %v, want %v", tc.name, got, tc.want)
			}
		})
	}
}

func TestPlaceRejectsMarkupMasqueradingAsMedia(t *testing.T) {
	scope := layout.Scope{
		TenantID: "0190a000-0000-7000-8000-000000000001",
		AppID:    "0190a000-0000-7000-8000-000000000002",
	}
	reg, err := NewRegistry(media.Config{
		Scope: scope,
		Kinds: []media.Kind{{
			Name: "gallery",
			Uploads: []media.Upload{
				{Path: "pages/{name}", Types: []string{"image/png", "video/mp4", "audio/mpeg"}, MaxBytes: 1 << 20},
			},
		}},
	}, Hooks{})
	if err != nil {
		t.Fatal(err)
	}
	store := newPlaceTestStore()
	manifests, err := NewManifests(store, reg, ManifestOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ref, err := reg.Ref("gallery", "0190a000-0000-7000-8000-000000000003")
	if err != nil {
		t.Fatal(err)
	}
	item, err := reg.Item(ref)
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		staged      string
		path        string
		contentType string
		payload     []byte
		wantReject  bool
	}{
		{NewStaged(), "pages/01.png", "image/png", []byte("<html><script>alert(1)</script></html>"), true},
		{NewStaged(), "pages/02.png", "image/png", []byte(`<svg xmlns="http://www.w3.org/2000/svg" onload="alert(1)"/>`), true},
		{NewStaged(), "pages/03.mp4", "video/mp4", []byte(`<?xml version="1.0"?><svg/>`), true},
		{NewStaged(), "pages/04.mp3", "audio/mpeg", []byte(`<!DOCTYPE html><script>alert(1)</script>`), true},
		{NewStaged(), "pages/05.png", "image/png", []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0, 0, 0, 13}, false},
	}

	m := &Manifest{V: 5}
	for _, tc := range cases {
		stagedKey, err := item.Staged(tc.staged)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.Put(t.Context(), stagedKey, bytes.NewReader(tc.payload), int64(len(tc.payload)), media.PutOptions{ContentType: tc.contentType}); err != nil {
			t.Fatal(err)
		}
		m.Files = append(m.Files, media.File{
			Path:   tc.path,
			Staged: tc.staged,
			Type:   tc.contentType,
			Size:   int64(len(tc.payload)),
		})
	}
	rawMan, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Put(t.Context(), item.ManifestKey(), bytes.NewReader(rawMan), int64(len(rawMan)), media.PutOptions{ContentType: "application/json"}); err != nil {
		t.Fatal(err)
	}

	placed, err := manifests.Place(t.Context(), ref)
	if err != nil {
		t.Fatalf("Place returned error: %v", err)
	}
	if placed != 1 {
		t.Fatalf("placed = %d, want 1 (only valid PNG)", placed)
	}

	gotMan, _, err := manifests.Get(t.Context(), ref)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range cases {
		f, ok := gotMan.Get(tc.path)
		if !ok {
			t.Fatalf("missing %s in manifest", tc.path)
		}
		stagedKey, _ := item.Staged(tc.staged)
		if _, _, err := store.Get(t.Context(), stagedKey, media.GetOptions{}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("staged object %s was not deleted: err=%v", stagedKey, err)
		}
		if tc.wantReject {
			if f.Blob != "" {
				t.Fatalf("%s should have empty Blob, got blob=%q", tc.path, f.Blob)
			}
			if fail := f.Fail(); fail == nil || fail.Code != media.CodeInvalid {
				t.Fatalf("%s failure = %+v, want CodeInvalid", tc.path, fail)
			}
			sum := sha256.Sum256(tc.payload)
			dstKey, _ := item.Blob(layout.BlobRef(item.Kind().Area(""), sum[:]))
			if _, _, err := store.Get(t.Context(), dstKey, media.GetOptions{}); !errors.Is(err, ErrNotFound) {
				t.Fatalf("rejected payload %s was written to %s", tc.path, dstKey)
			}
		} else {
			if f.Blob == "" || f.Staged != "" || f.Fail() != nil {
				t.Fatalf("%s expected clean placement, got %+v", tc.path, f)
			}
		}
	}
}
