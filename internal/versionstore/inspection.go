package versionstore

import (
	"context"
	"errors"

	"github.com/open-rails/contentkit/access"
	mediastore "github.com/open-rails/contentkit/internal/mediastore"
	"github.com/open-rails/contentkit/internal/resolve"
	versions "github.com/open-rails/contentkit/media/versions"
)

// inspectionPlan is an in-memory administrative view, never a publication.
// It lists only prepared reader derivatives that the same explicit inspection
// media request will authorize. Declared reader audio can pass through, but
// this view cannot obtain other source exports or download-only renditions.
func (s *Service) inspectionPlan(ctx context.Context, actor access.Actor, k *mediastore.RegisteredKind, target versions.Target) (*versions.ReaderPlan, error) {
	if s.m.Reader == nil {
		return nil, ErrNotReady
	}
	ref, err := s.ref(k.Name, target)
	if err != nil {
		return nil, err
	}
	grant, err := s.m.Reader.Grant(resolve.WithEditorRead(ctx), ref, actor)
	if err != nil {
		return nil, err
	}
	if !grant.Resolution.ReadRestricted || grant.Editor() {
		return nil, ErrForbidden
	}
	pages, err := pagesOf(k, grant.Manifest)
	if err != nil {
		return nil, err
	}
	groups, err := s.segments(ctx, s.o.Pool, []string{target.Version})
	if err != nil {
		return nil, err
	}
	chapters, err := resolveChapterStarts(readableStarts(groups[target.Version], sourcePages(k, grant.Manifest)), pages)
	if err != nil {
		return nil, err
	}
	released := false
	if view, _, err := s.releasedView(ctx, k, target); err == nil {
		released = len(view.Pages.Pages) > 0
	} else if !errors.Is(err, ErrNotReady) {
		return nil, err
	}
	allowFile := func(path, blob string) bool {
		file, exists := grant.Manifest.Get(path)
		return exists && file.Blob == blob && grant.Allowed(file)
	}
	var tracks []versions.PlanTrack
	if k.Publish.Playback != "" {
		found, err := tracksOf(k, grant.Manifest)
		if err != nil {
			return nil, err
		}
		for _, tr := range found {
			if allowFile(tr.File.Path, tr.File.Blob) {
				tracks = append(tracks, versions.PlanTrack{Name: tr.Name, Path: tr.File.Path, Duration: tr.File.Dur})
			}
		}
	}
	return s.buildReaderPlan(planInput{
		target:     target,
		ref:        ref,
		kind:       k,
		manifest:   grant.Manifest,
		pages:      pages,
		segs:       chapters,
		open:       true,
		showLength: true,
		inspection: true,
		released:   released,
		allowFile:  allowFile,
		tracks:     tracks,
		expires:    grant.Expires.Unix(),
	})
}
