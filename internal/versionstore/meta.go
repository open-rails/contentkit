package versionstore

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/open-rails/contentkit/access"
	mediastore "github.com/open-rails/contentkit/internal/mediastore"
	"github.com/open-rails/contentkit/media"
	versions "github.com/open-rails/contentkit/media/versions"
)

// readerMeta is the manifest meta key of a version's ReaderMeta.
const readerMeta = "reader"

func readerMetaOf(m *mediastore.Manifest) (versions.ReaderMeta, bool) {
	var rm versions.ReaderMeta
	raw, ok := m.Meta[readerMeta]
	if !ok {
		return rm, false
	}
	b, err := json.Marshal(raw)
	return rm, err == nil && json.Unmarshal(b, &rm) == nil && rm.SchemaVersion == 1
}

// filterReaderMeta keeps what names pages and files that exist: anchors on pages,
// cues on files and pages or anchors kept.
func filterReaderMeta(rm versions.ReaderMeta, pages, files map[string]bool) versions.ReaderMeta {
	out := rm
	out.Anchors = slices.DeleteFunc(slices.Clone(rm.Anchors), func(a versions.Anchor) bool { return !pages[a.Page] })
	anchors := map[string]bool{}
	for _, a := range out.Anchors {
		anchors[a.ID] = true
	}
	page := func(p *string) bool { return p == nil || pages[*p] }
	anchor := func(a *string) bool { return a == nil || anchors[*a] }
	out.Background = slices.DeleteFunc(slices.Clone(rm.Background), func(c versions.BackgroundCue) bool {
		return !files[c.File] || !page(c.FromPage) || !page(c.ToPage) || !anchor(c.FromAnchor) || !anchor(c.ToAnchor)
	})
	out.Foreground = slices.DeleteFunc(slices.Clone(rm.Foreground), func(c versions.ForegroundCue) bool {
		return !files[c.File] || !page(c.Page) || !anchor(c.Anchor)
	})
	return out
}

// SetReaderMeta stores v's reader metadata for an editor: every page,
// anchor and file it names must exist.
func (s *Service) SetReaderMeta(ctx context.Context, actor access.Actor, t versions.Target, rm versions.ReaderMeta) error {
	v, err := s.one(ctx, t)
	if err != nil {
		return err
	}
	k, err := s.published(v)
	if err != nil {
		return err
	}
	res, err := s.decide(ctx, actor, v.Kind, []versions.Target{t})
	if err != nil {
		return err
	}
	if !res[t].Editor {
		if res[t].Visible {
			return ErrForbidden
		}
		return ErrNotFound
	}
	if rm.SchemaVersion != 1 {
		return fmt.Errorf("%w: schema_version must be 1", ErrInvalid)
	}
	ref, err := s.ref(k.Name, t)
	if err != nil {
		return err
	}
	_, err = s.m.Manifests.Edit(ctx, ref, func(m *mediastore.Manifest) error {
		pages, files := names(k, m)
		if kept := filterReaderMeta(rm, pages, files); len(kept.Anchors) != len(rm.Anchors) || len(kept.Background) != len(rm.Background) ||
			len(kept.Foreground) != len(rm.Foreground) {
			return fmt.Errorf("%w: the reader metadata names pages, anchors or audio the version does not have", ErrInvalid)
		}
		ids := map[string]bool{}
		for _, a := range rm.Anchors {
			if a.ID == "" || ids[a.ID] || a.OffsetPercent < 0 || a.OffsetPercent > 100 {
				return fmt.Errorf("%w: anchor %q", ErrInvalid, a.ID)
			}
			ids[a.ID] = true
		}
		if m.Meta == nil {
			m.Meta = map[string]any{}
		}
		m.Meta[readerMeta] = rm
		return nil
	})
	return err
}

// names are the {name}s of m's attached pages and audio uploads.
func names(k *mediastore.RegisteredKind, m *mediastore.Manifest) (pages, files map[string]bool) {
	pages, files = map[string]bool{}, map[string]bool{}
	duplicates := map[string]bool{}
	var audio string
	if k.Publish.Playback != "" {
		audio = k.Publish.Playback
	}
	for _, f := range m.Files {
		switch {
		case !f.IsUpload() || f.Unattached:
		case inPattern(k.Publish.Pages, f.Path):
			if !media.PageIncluded(f) {
				continue
			}
			id := pageID(k, f)
			if id == "" || pages[id] {
				duplicates[id] = true
			} else {
				pages[id] = true
			}
		case audio != "" && inPattern(audio, f.Path):
			files[k.NameOf(f.Path)] = true
		}
	}
	for id := range duplicates {
		delete(pages, id)
	}
	return pages, files
}
