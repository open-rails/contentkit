package mediastore

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"

	"github.com/open-rails/contentkit/access"
	"github.com/open-rails/contentkit/contentref"
	"github.com/open-rails/contentkit/internal/resolve"
	media "github.com/open-rails/contentkit/media"
	"github.com/open-rails/contentkit/media/layout"
)

// Status requires edit access and issues no media capability, cookie or work.
func (r *Reader) Status(ctx context.Context, ref contentref.ContentRef, actor access.Actor) (*media.MediaStatus, error) {
	item, err := r.reg.Item(ref)
	if err != nil {
		return nil, ErrNotVisible
	}
	res, err := resolve.One(resolve.WithEditorRead(ctx), r.reg.hooks.Resolver, ref, actor)
	if err != nil {
		return nil, errors.Join(ErrResolve, err)
	}
	if !res.Visible || !res.Editor {
		return nil, ErrNotVisible
	}
	return r.statusForItem(ctx, item, ref)
}

// statusForItem loads ref's manifest and computes its MediaStatus after the
// caller has already verified editor access.
func (r *Reader) statusForItem(ctx context.Context, item Item, ref contentref.ContentRef) (*media.MediaStatus, error) {
	m, _, err := r.o.Manifests.Get(ctx, ref)
	if errors.Is(err, ErrNotFound) {
		m = &Manifest{V: media.ManifestVersion}
	} else if err != nil {
		return nil, err
	}
	return statusOf(item.Kind(), m, r.statusProgress(ctx, ref, m)), nil
}

func (r *Reader) statusProgress(ctx context.Context, ref contentref.ContentRef, m *Manifest) media.EncodeStatus {
	if r.o.Progress != nil && slices.ContainsFunc(m.Files, func(f media.File) bool {
		return f.IsUpload() && len(f.Pending) > 0 && isVideoType(f.Type)
	}) {
		if progress, err := r.o.Progress.EncodeProgress(ctx, ref); err == nil {
			return progress
		}
	}
	return media.EncodeStatus{}
}

func statusOf(k *RegisteredKind, m *Manifest, progress media.EncodeStatus) *media.MediaStatus {
	out := &media.MediaStatus{Presets: []media.PresetStatus{}, Failures: []media.ProcessingFailure{}}
	readyOutputs := map[[2]string]bool{}
	imported := map[[2]string]map[string]struct{}{}
	uploads := make([]int, 0, len(m.Files))
	videoPending := false
	for i, f := range m.Files {
		if f.Preset != "" && f.Blob != "" {
			readyOutputs[[2]string{f.From, f.Preset}] = true
			continue
		}
		if !f.IsUpload() {
			continue
		}
		uploads = append(uploads, i)
		if !videoPending && isVideoType(f.Type) && statusHasPending(k, f) {
			videoPending = true
		}
		indexImportedPage(k, f, imported)
	}
	if videoPending {
		out.Encoding = progress.Current()
	}
	presets := map[string]*media.ProcessingCount{}
	processing, failures := false, false
	for _, idx := range uploads {
		f := m.Files[idx]
		failed := f.Fail()
		if failed != nil {
			failures = true
			out.Uploads.Failed++
			out.FailureCount++
			if len(out.Failures) < 32 {
				out.Failures = append(out.Failures, statusFailure(f.Path, failed.Code))
			}
		} else {
			if f.Blob != "" {
				out.Uploads.Completed++
			}
			if f.Blob == "" || statusHasPending(k, f) || (!f.Unattached && k.MasterPending(f)) {
				processing = true
			}
		}
		out.Uploads.Total++
		if isArchiveUpload(k, f) && recordArchiveStatus(k, f, failed, imported, out) {
			processing = true
		}
		recordPresetStatus(k, f, failed, readyOutputs, presets)
	}
	for name, count := range presets {
		out.Presets = append(out.Presets, media.PresetStatus{Name: name, ProcessingCount: *count})
	}
	slices.SortFunc(out.Presets, func(a, b media.PresetStatus) int { return strings.Compare(a.Name, b.Name) })
	switch {
	case processing:
		out.State = media.StateProcessing
	case failures:
		out.State = media.StateFailed
	case len(k.Missing(m)) > 0:
		out.State = media.StateMissing
	default:
		out.State = media.StateReady
	}
	return out
}

func indexImportedPage(k *RegisteredKind, f media.File, imported map[[2]string]map[string]struct{}) {
	i, _, _, _, known := k.upload(f.Path)
	if !known {
		return
	}
	page, err := pageMetadata(f.Meta)
	if err != nil {
		return
	}
	sum, ok := page["archive_sha256"].(string)
	if !ok {
		return
	}
	key := [2]string{sum, k.Uploads[i].Path}
	if imported[key] == nil {
		imported[key] = map[string]struct{}{}
	}
	identity := f.Path
	if index := statusCount(page["source_index"]); index > 0 {
		identity = "index:" + strconv.Itoa(index)
	}
	imported[key][identity] = struct{}{}
}

func recordArchiveStatus(k *RegisteredKind, f media.File, failed *media.Failure, imported map[[2]string]map[string]struct{}, out *media.MediaStatus) bool {
	out.Archives.Total++
	if total := statusCount(f.Meta["archive_pages_total"]); total > 0 {
		if out.Archives.Pages == nil {
			out.Archives.Pages = &media.ProcessingCount{}
		}
		digest, _ := layout.BlobDigest(f.Blob)
		sum := hex.EncodeToString(digest)
		if len(digest) == 0 {
			sum, _ = f.Meta["sha256"].(string)
		}
		done := min(total, len(imported[[2]string{sum, k.ArchiveDestination(f.Path)}]))
		// A completed extraction cannot regress when QA excludes or
		// removes pages later; completion is bound to this exact ZIP.
		if completed, _ := f.Meta["archive_completed_sha256"].(string); sum != "" && completed == sum {
			done = total
		}
		out.Archives.Pages.Total += total
		out.Archives.Pages.Completed += done
		if failed != nil {
			out.Archives.Pages.Failed += total - done
		}
	}
	switch {
	case failed != nil:
		out.Archives.Failed++
		return false
	case statusArchivePending(k, f):
		return true
	default:
		out.Archives.Completed++
		return false
	}
}

func recordPresetStatus(k *RegisteredKind, f media.File, failed *media.Failure, readyOutputs map[[2]string]bool, presets map[string]*media.ProcessingCount) {
	for _, name := range k.Presets(f.Path, f.Unattached) {
		count := presets[name]
		if count == nil {
			count = &media.ProcessingCount{}
			presets[name] = count
		}
		count.Total++
		if failed != nil {
			count.Failed++
			continue
		}
		if f.Blob == "" || slices.Contains(f.Pending, name) {
			continue
		}
		if k.public(name) != nil && f.Gone {
			continue
		}
		if !readyOutputs[[2]string{f.Path, name}] {
			continue
		}
		count.Completed++
	}
}

func statusHasPending(k *RegisteredKind, f media.File) bool {
	return slices.ContainsFunc(f.Pending, func(name string) bool {
		return k.private(name) != nil || !f.Unattached && k.public(name) != nil
	})
}

func isArchiveUpload(k *RegisteredKind, f media.File) bool {
	return f.IsUpload() && k.ArchiveDestination(f.Path) != ""
}

func statusArchivePending(k *RegisteredKind, f media.File) bool {
	if !isArchiveUpload(k, f) || f.Gone || f.Fail() != nil {
		return false
	}
	digest, valid := layout.BlobDigest(f.Blob)
	var sum string
	if valid {
		sum = hex.EncodeToString(digest)
	} else {
		sum, _ = f.Meta["sha256"].(string)
	}
	completed, _ := f.Meta["archive_completed_sha256"].(string)
	return sum == "" || completed != sum
}

func statusFailure(path, code string) media.ProcessingFailure {
	message := "Media processing failed."
	switch code {
	case media.CodeNotUploaded:
		message = "The uploaded file is missing or changed; upload it again."
	case media.CodeImageUnreadable:
		message = "The image could not be decoded."
	case media.CodeImageTooLarge:
		message = "The image has more pixels or frames than the processor allows."
	case media.CodeTooLarge:
		message = "The file exceeds the configured size limit."
	case media.CodeChecksum:
		message = "The uploaded file did not match its checksum."
	case media.CodeType:
		message = "This file type is not supported."
	case media.CodeInvalid:
		message = "The uploaded file is invalid."
	case media.CodeUnavailable:
		message = "Media storage is temporarily unavailable."
	}
	return media.ProcessingFailure{Path: path, Code: code, Message: message}
}

func statusCount(v any) int {
	var n int64
	switch v := v.(type) {
	case int:
		n = int64(v)
	case int64:
		n = v
	case float64:
		if v <= 0 || v > media.MaxUploads || v != float64(int64(v)) {
			return 0
		}
		n = int64(v)
	case json.Number:
		var err error
		n, err = v.Int64()
		if err != nil {
			return 0
		}
	default:
		return 0
	}
	if n < 0 || n > media.MaxUploads {
		return 0
	}
	return int(n)
}
