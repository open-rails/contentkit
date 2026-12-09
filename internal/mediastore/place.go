package mediastore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"

	"github.com/open-rails/contentkit/contentref"
	media "github.com/open-rails/contentkit/media"
	"github.com/open-rails/contentkit/media/layout"
	"golang.org/x/sync/errgroup"
)

// placeConcurrency bounds the staged uploads one Place reads at once; each
// single-PUT upload is held in memory (at most MaxSinglePut).
const placeConcurrency = 4

type stagedInfo struct {
	size        int64
	contentType string
}

type placedResult struct {
	blob   string
	reject error // permanent content refusal (e.g. HTML/XML/SVG masquerading as media)
}

// Place moves ref's staged uploads (tmp/u-{uuid}) to their hash names,
// {area}/{sha256} (Kind.Area) of the bytes the server read, and returns how
// many files it placed. The media worker runs it before processing:
//
//  1. read each staged upload, hashing it (the bucket does not verify a
//     client's checksum). A single PUT (at most MaxSinglePut) is written from
//     the bytes that were hashed; a multipart upload, fixed once completed,
//     is copied server-side while its ETag is the one read. Identical bytes
//     land on the same name, so a repeated write is harmless;
//  2. point the files still staged there at their blobs in one edit;
//  3. delete the staged objects the manifest no longer names.
//
// A staged upload that is gone or not the size committed fails its file
// (CodeNotUploaded: upload it again). Every step is idempotent, so a crash
// converges on the next run; a blob a crash leaves unnamed is an orphan GC
// removes.
func (m *Manifests) Place(ctx context.Context, ref contentref.ContentRef) (int, error) {
	item, err := m.reg.Item(ref)
	if err != nil {
		return 0, err
	}
	man, _, err := m.Get(ctx, ref)
	if errors.Is(err, ErrNotFound) {
		return 0, nil
	} else if err != nil {
		return 0, err
	}
	stagedMeta := map[string]stagedInfo{}
	for _, f := range man.Files {
		if f.Staged != "" && f.Fail() == nil {
			stagedMeta[f.Staged] = stagedInfo{size: f.Size, contentType: f.Type}
		}
	}
	if len(stagedMeta) == 0 {
		return 0, nil
	}
	area := item.Kind().Area("")
	var mu sync.Mutex
	results := make(map[string]placedResult, len(stagedMeta))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(placeConcurrency)
	for name, info := range stagedMeta {
		g.Go(func() error {
			res, err := m.placeOne(gctx, item, area, name, info.size, info.contentType)
			if err != nil {
				return fmt.Errorf("media: place %s%s: %w", item.TempPrefix(), name, err)
			}
			mu.Lock()
			results[name] = res
			mu.Unlock()
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return 0, err
	}
	var placed int
	var failed []string
	var failCauses map[string]error
	cur, err := m.EditExisting(ctx, ref, func(cur *Manifest) error {
		placed, failed = 0, failed[:0]
		failCauses = map[string]error{}
		for i := range cur.Files {
			f := &cur.Files[i]
			res, ok := results[f.Staged]
			switch {
			case f.Staged == "" || !ok || f.Fail() != nil:
				continue
			case res.reject != nil:
				f.Failed = NewFailure(*f, res.reject)
				f.Pending = nil
				failed = append(failed, f.Path)
				failCauses[f.Path] = res.reject
				continue
			case res.blob == "":
				f.Failed = &media.Failure{Of: f.Key(), Message: "the upload is gone or changed; upload it again", Code: media.CodeNotUploaded}
				f.Pending = nil
				failed = append(failed, f.Path)
				failCauses[f.Path] = errors.New("media: the staged upload is gone or changed")
				continue
			}
			f.Blob, f.Staged = res.blob, ""
			placed++
		}
		if placed == 0 && len(failed) == 0 {
			return ErrUnchanged
		}
		return nil
	})
	if errors.Is(err, ErrNotFound) {
		return 0, nil // deleted meanwhile: GC takes what this run wrote
	} else if err != nil {
		return 0, err
	}
	if h := m.reg.hooks.Failed; h != nil {
		for _, p := range failed {
			h(ctx, ref, p, failCauses[p])
		}
	}
	staged := cur.StagedNames()
	for name, res := range results {
		if res.reject != nil || !slices.Contains(staged, name) {
			key, _ := item.Staged(name)
			if err := m.store.Delete(ctx, key); err != nil && !errors.Is(err, ErrNotFound) {
				return placed, err
			}
		}
	}
	return placed, nil
}

// placeOne hashes the staged upload, rejects active HTML/XML/SVG payloads
// masquerading as raster/video/audio media types, and writes valid uploads
// under their hash. It returns an empty placedResult when the upload is gone
// or not size bytes.
func (m *Manifests) placeOne(ctx context.Context, item Item, area, name string, size int64, declaredType string) (placedResult, error) {
	src, _ := item.Staged(name)
	rc, obj, err := m.store.Get(ctx, src, media.GetOptions{})
	if errors.Is(err, ErrNotFound) {
		return placedResult{}, nil
	} else if err != nil {
		return placedResult{}, err
	}
	defer rc.Close()
	if obj.Size != size {
		return placedResult{}, nil
	}
	h := sha256.New()
	prefix := &prefixWriter{limit: 4096}
	var body []byte
	if size <= media.MaxSinglePut {
		body = make([]byte, size)
		_, err = io.ReadFull(io.TeeReader(rc, io.MultiWriter(h, prefix)), body)
	} else {
		var n int64
		if n, err = io.Copy(io.MultiWriter(h, prefix), rc); err == nil && n != size {
			err = fmt.Errorf("read %d of %d bytes", n, size)
		}
	}
	if err != nil {
		return placedResult{}, err
	}
	contentType := cmpOr(obj.ContentType, declaredType)
	if (isMediaBinaryType(contentType) || isMediaBinaryType(declaredType)) && looksLikeActiveMarkup(prefix.b) {
		return placedResult{reject: uploadErr(media.CodeInvalid, "upload payload contains HTML, XML, or SVG markup instead of %s", contentType)}, nil
	}
	sum := h.Sum(nil)
	blob := layout.BlobRef(area, sum)
	dst, _ := item.Blob(blob)
	if body != nil {
		_, err = m.store.Put(ctx, dst, bytes.NewReader(body), size, media.PutOptions{ContentType: obj.ContentType, ChecksumSHA256: sum})
	} else {
		_, err = m.store.Copy(ctx, src, dst, media.CopyOptions{IfMatch: obj.ETag})
	}
	return placedResult{blob: blob}, err
}

// isMediaBinaryType reports declared raster, video, or audio types whose bytes
// must never be HTML, XML, or SVG markup.
func isMediaBinaryType(ct string) bool {
	ct = strings.ToLower(strings.TrimSpace(strings.SplitN(ct, ";", 2)[0]))
	if ct == "image/svg+xml" {
		return false
	}
	return strings.HasPrefix(ct, "image/") ||
		strings.HasPrefix(ct, "video/") ||
		strings.HasPrefix(ct, "audio/")
}

// looksLikeActiveMarkup detects HTML, XML, or SVG payloads via
// http.DetectContentType and leading markup tags (including bare <svg> without
// an XML prolog, which DetectContentType classifies as text/plain).
func looksLikeActiveMarkup(prefix []byte) bool {
	if len(prefix) == 0 {
		return false
	}
	sniffed := strings.ToLower(strings.TrimSpace(strings.SplitN(http.DetectContentType(prefix), ";", 2)[0]))
	switch sniffed {
	case "text/html", "text/xml", "application/xml", "image/svg+xml":
		return true
	}
	trimmed := bytes.TrimPrefix(prefix, []byte{0xEF, 0xBB, 0xBF})
	trimmed = bytes.TrimLeft(trimmed, " \t\r\n\f\v")
	if len(trimmed) == 0 || trimmed[0] != '<' {
		return false
	}
	head := strings.ToLower(string(trimmed[:min(len(trimmed), 64)]))
	for _, tag := range []string{"<!doctype", "<html", "<svg", "<?xml", "<script", "<iframe", "<head", "<body", "<math"} {
		if strings.HasPrefix(head, tag) {
			return true
		}
	}
	return false
}
