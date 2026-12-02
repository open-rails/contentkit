package mediastore

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"

	"github.com/open-rails/contentkit/media"
	"github.com/open-rails/contentkit/media/layout"
)

// MigrateFrameSources rewrites the frames whose From names another item's
// version beside its content ({id: content, version}), as manifests written
// before a version was named by its own id store them, to name the version
// alone. It reads the manifest of every item of kinds whose uploads take
// frames and edits only those holding such a frame, so repeating it changes
// nothing. It returns how many manifests it edited.
func (j *Jobs) MigrateFrameSources(ctx context.Context, kinds ...string) (int, error) {
	n := 0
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
			versions, err := j.oldFrameSources(ctx, folder+layout.ManifestName)
			if errors.Is(err, ErrNotFound) {
				continue
			} else if err != nil {
				return n, err
			}
			if len(versions) == 0 {
				continue
			}
			ref, err := j.reg.Ref(k.Name, key.ID)
			if err != nil {
				return n, err
			}
			_, err = j.manifests.EditWith(ctx, ref, EditOptions{Existing: true, Lifecycle: true}, func(m *Manifest) error {
				for i := range m.Files {
					f := &m.Files[i]
					if v, ok := versions[f.Path]; ok && f.Frame != nil && f.Frame.From != nil {
						f.Frame.From.ID = v
					}
				}
				return nil
			})
			if errors.Is(err, ErrNotFound) {
				continue
			} else if err != nil {
				return n, err
			}
			n++
		}
	}
	return n, nil
}

// oldFrameSources reads the stored manifest at key and returns, by path, the
// version its frames' From still names beside a content.
func (j *Jobs) oldFrameSources(ctx context.Context, key string) (map[string]string, error) {
	rc, _, err := j.store.Get(ctx, key, media.GetOptions{})
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	b, err := io.ReadAll(io.LimitReader(rc, maxStoredBytes+1))
	if err != nil {
		return nil, err
	}
	if len(b) >= 2 && b[0] == 0x1f && b[1] == 0x8b {
		zr, err := gzip.NewReader(bytes.NewReader(b))
		if err != nil {
			return nil, err
		}
		defer zr.Close()
		if b, err = io.ReadAll(io.LimitReader(zr, maxStoredBytes+1)); err != nil {
			return nil, err
		}
	}
	var stored struct {
		Files []struct {
			Path  string `json:"path"`
			Frame *struct {
				From *struct {
					Version string `json:"version"`
				} `json:"from"`
			} `json:"frame"`
		} `json:"files"`
	}
	if err := json.Unmarshal(b, &stored); err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, f := range stored.Files {
		if f.Frame != nil && f.Frame.From != nil && f.Frame.From.Version != "" {
			out[f.Path] = f.Frame.From.Version
		}
	}
	return out, nil
}
