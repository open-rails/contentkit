package mediastore

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"

	"github.com/open-rails/contentkit/media"
	"github.com/open-rails/contentkit/media/layout"
)

// MigrateFrameSources stores the current form of every manifest whose frames
// still store a source beside its content ({id: content, version}), as
// manifests written before a version was named by its own id do. Reading
// one already names the version (media.Frame decodes the old form on every
// read, so any write keeps it); this only persists that, writing what the
// manifest decodes to under the usual conditional write. It visits every
// item of kinds whose uploads take frames; a manifest it cannot read or
// write is logged and left for the next run, and repeating it writes
// nothing. It returns how many manifests it wrote.
func (j *Jobs) MigrateFrameSources(ctx context.Context, kinds ...string) (int, error) {
	n, failed := 0, 0
	for _, name := range kinds {
		k, err := j.reg.Kind(name)
		if err != nil {
			return n, err
		}
		if !slices.ContainsFunc(k.Uploads, func(u media.Upload) bool { return u.Frames != "" }) {
			continue
		}
		for folder, err := range j.store.Folders(ctx, k.root()+k.Name+"/") {
			if err != nil {
				return n, err
			}
			key, ok := layout.ParseFolder(folder)
			if !ok || key.ID == layout.DefaultID {
				continue
			}
			wrote, err := j.persistFrameSources(ctx, k.Name, key.ID, folder+layout.ManifestName)
			if err != nil {
				failed++
				j.cfg.Logger.WarnContext(ctx, "media: frame sources not migrated", "kind", k.Name, "id", key.ID, "error", err)
				continue
			}
			if wrote {
				n++
			}
		}
	}
	if failed > 0 {
		return n, fmt.Errorf("media: %d manifests kept their frame sources' earlier form; run migrate again", failed)
	}
	return n, nil
}

// persistFrameSources writes item id's manifest in its current form when
// its stored form still names a frame's source beside its content.
func (j *Jobs) persistFrameSources(ctx context.Context, kind, id, key string) (bool, error) {
	old, err := j.storesOldFrameSource(ctx, key)
	if errors.Is(err, ErrNotFound) || err == nil && !old {
		return false, nil
	} else if err != nil {
		return false, err
	}
	ref, err := j.reg.Ref(kind, id)
	if err != nil {
		return false, err
	}
	_, err = j.manifests.EditWith(ctx, ref, EditOptions{Existing: true, Lifecycle: true, Persist: true}, func(*Manifest) error { return nil })
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

// storesOldFrameSource reports whether the manifest stored at key still
// names a frame's source beside its content.
func (j *Jobs) storesOldFrameSource(ctx context.Context, key string) (bool, error) {
	rc, _, err := j.store.Get(ctx, key, media.GetOptions{})
	if err != nil {
		return false, err
	}
	defer rc.Close()
	b, err := io.ReadAll(io.LimitReader(rc, maxStoredBytes+1))
	if err != nil {
		return false, err
	}
	if len(b) >= 2 && b[0] == 0x1f && b[1] == 0x8b {
		zr, err := gzip.NewReader(bytes.NewReader(b))
		if err != nil {
			return false, err
		}
		defer zr.Close()
		if b, err = io.ReadAll(io.LimitReader(zr, maxStoredBytes+1)); err != nil {
			return false, err
		}
	}
	type oldFile struct {
		Frame *struct {
			From *struct {
				Version string `json:"version"`
			} `json:"from"`
		} `json:"frame"`
	}
	var stored struct {
		Files []oldFile `json:"files"`
	}
	if err := json.Unmarshal(b, &stored); err != nil {
		return false, err
	}
	return slices.ContainsFunc(stored.Files, func(f oldFile) bool {
		return f.Frame != nil && f.Frame.From != nil && f.Frame.From.Version != ""
	}), nil
}
