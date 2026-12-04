package versionstore

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"time"

	"github.com/open-rails/contentkit/access"
	"github.com/open-rails/contentkit/internal/gate"
	mediastore "github.com/open-rails/contentkit/internal/mediastore"
	"github.com/open-rails/contentkit/internal/resolve"
	"github.com/open-rails/contentkit/kinds"
	"github.com/open-rails/contentkit/media"
	"github.com/open-rails/contentkit/media/layout"
	versions "github.com/open-rails/contentkit/media/versions"
)

// decision is one viewer's verdict on a span of a version's pages: the
// resolver's on the version and its segments' release.
type decision struct {
	res      resolve.Resolution
	segs     []segment
	pages    int
	anchored bool
	now      time.Time
}

// whole reports the version open to the viewer, or to an editor. Its audio
// and downloads need it; a chapter not released yet does not close it, as a
// download holds the released pages alone.
func (d decision) whole() bool {
	return d.res.Visible && (d.res.Editor || d.res.Accessible)
}

// wholeForRead includes explicit restricted reading without changing the
// download policy or its editor/watermark distinction.
func (d decision) wholeForRead() bool {
	return d.res.Visible && (d.res.ReadRestricted || d.whole())
}

// decisions use completed publication metadata. Chapter dates select work;
// they never independently authorize or expose prepared media.
func (s *Service) decisions(ctx context.Context, actor access.Actor, kind string, vs []versions.Target, snapshots map[versions.Target]pagesSnapshot) (map[versions.Target]decision, error) {
	res, err := s.decide(ctx, actor, kind, vs)
	if err != nil {
		return nil, err
	}
	out := map[versions.Target]decision{}
	k, _ := s.releaseMedia(kind)
	for _, v := range vs {
		snap, ok := snapshots[v]
		if !ok && k != nil && k.Publish != nil {
			view, _, err := s.releasedView(ctx, k, v)
			if err != nil && !errors.Is(err, ErrNotReady) && !errors.Is(err, mediastore.ErrInvalidManifest) {
				return nil, err // an unreadable manifest releases no pages
			}
			if view != nil {
				snap = view.Pages
			}
		}
		out[v] = decision{res: res[v], segs: snap.Segments, pages: len(snap.Pages), anchored: true, now: s.o.Now()}
	}
	return out, nil
}

// verdict is actor's decision on t alone, without its pages: a download
// asks it before reading t's release, so what is hidden is never pending.
func (s *Service) verdict(ctx context.Context, actor access.Actor, kind string, t versions.Target) (decision, error) {
	res, err := s.decide(ctx, actor, kind, []versions.Target{t})
	if err != nil {
		return decision{}, err
	}
	return decision{res: res[t]}, nil
}

// Plan derives chapter spans from current metadata over an immutable file
// snapshot. Every span reads the same canonical version item.
func (s *Service) Plan(ctx context.Context, actor access.Actor, t versions.Target) (*versions.ReaderPlan, error) {
	v, err := s.one(ctx, t)
	if err != nil {
		return nil, err
	}
	k, err := s.published(v)
	if err != nil {
		return nil, err
	}
	resolved, err := s.decide(ctx, actor, v.Kind, []versions.Target{t})
	if err != nil {
		return nil, err
	}
	if verdict := resolved[t]; verdict.Visible && verdict.ReadRestricted && !verdict.Editor {
		return s.inspectionPlan(ctx, actor, k, t)
	}
	view, m, err := s.releasedView(ctx, k, t)
	if err != nil && !errors.Is(err, ErrNotReady) {
		return nil, err
	}
	var snap pagesSnapshot
	snapshots := map[versions.Target]pagesSnapshot{}
	if view != nil {
		snap = view.Pages
		snapshots[t] = snap
	}
	ds, err := s.decisions(ctx, actor, v.Kind, []versions.Target{t}, snapshots)
	if err != nil {
		return nil, err
	}
	d := ds[t]
	if !d.res.Visible {
		return nil, ErrNotFound
	}
	if view == nil {
		return nil, ErrNotReady
	}
	ref, err := s.ref(k.Name, t)
	if err != nil {
		return nil, err
	}
	paths := map[string]string{}
	for _, f := range m.Files {
		if f.Blob != "" && !f.Gone {
			paths[f.Blob] = f.Path
		}
	}
	// Paths are mutable display metadata; a snapshot grants only its exact
	// immutable blobs. A renamed file still resolves without broadening access.
	for i := range snap.Pages {
		for j := range snap.Pages[i].Files {
			r := &snap.Pages[i].Files[j]
			if path, ok := paths[r.Blob]; ok {
				r.Path = path
			} else {
				return nil, ErrNotReady
			}
		}
	}
	cut := len(snap.Pages)
	length := d.res.Accessible || d.res.Editor || d.res.ReadRestricted || s.o.Kinds.Kinds[v.Kind].LockedView().Shows(kinds.ShowLength)
	plan := &versions.ReaderPlan{Content: t.Content, Version: t.Version, Publication: m.Op, NextReleaseAt: view.Next, Segments: []versions.PlanSegment{}, Previews: []versions.PlanPreview{}, Directories: []versions.PlanDirectory{}}
	if length {
		n := len(snap.Pages)
		plan.Pages = &n
		plan.Directories = planDirectories(m, snap.Pages)
	}
	byPos := map[int]segment{}
	for _, g := range d.segs {
		byPos[g.Position] = g
	}
	item := &media.RefBody{Kind: ref.ContentKind, ID: ref.ContentID}
	readable := map[string]bool{}
	for _, span := range spans(d.segs, len(snap.Pages)) {
		seg := versions.PlanSegment{Position: span.Segment, Start: span.Start, End: span.End, Released: span.End <= cut, Locked: !d.res.Visible || !(d.res.Accessible || d.res.Editor || d.res.ReadRestricted)}
		if span.Segment != nil {
			g := byPos[*span.Segment]
			seg.Title, seg.ReleaseAt = g.Title, g.ReleaseAt
		}
		if seg.Locked && !length {
			continue
		}
		if !seg.Locked {
			seg.Item = item
			for _, pg := range snap.Pages[span.Start:span.End] {
				name := pg.Name
				if name == "" {
					name = k.NameOf(pg.Path)
				}
				pp := versions.PlanPage{ID: sourcePageHash(pg), Name: name, Span: pg.Span, W: pg.Files[0].W, H: pg.Files[0].H, Files: map[string]string{}}
				for _, r := range pg.Files {
					pp.Files[r.Preset] = r.Path
				}
				readable[pp.ID] = true
				seg.Pages = append(seg.Pages, pp)
			}
		}
		plan.Segments = append(plan.Segments, seg)
	}
	if !(d.res.Accessible || d.res.Editor || d.res.ReadRestricted) {
		// Release delivered these renditions publicly: no grant is needed.
		for i, pg := range snap.Pages[:view.Preview] {
			r := pg.Files[0]
			area, blob, valid := layout.SplitBlobRef(r.Blob)
			if !valid || area != layout.AreaPublic {
				return nil, ErrNotReady
			}
			name := pg.Name
			if name == "" {
				name = k.NameOf(pg.Path)
			}
			plan.Previews = append(plan.Previews, versions.PlanPreview{ID: sourcePageHash(pg), Index: i, Name: name, URL: s.reg.PublicURL(ref, blob), W: r.W, H: r.H})
			readable[sourcePageHash(pg)] = true
		}
	}
	files := map[string]bool{}
	if k.Publish.Playback != "" && d.wholeForRead() && len(view.Playback.Tracks) > 0 {
		plan.Playback = &versions.PlanPlayback{Item: *item}
		for _, tr := range view.Playback.Tracks {
			path, ok := paths[tr.File.Blob]
			if !ok {
				return nil, ErrNotReady
			}
			plan.Playback.Tracks = append(plan.Playback.Tracks, versions.PlanTrack{Name: tr.Name, Path: path, Duration: tr.File.Dur})
			files[tr.Name] = true
		}
	}
	if rm, ok := readerMetaOf(m); ok {
		kept := filterReaderMeta(hashReaderPages(rm, snap.Pages), readable, files)
		plan.Reader = &kept
	}
	return plan, nil
}

// planDirectories places m's directories over pages, a plan's pages in
// reading order: each directory holding one of them, its own pages' range
// starting where pages reach its place in the tree.
func planDirectories(m *mediastore.Manifest, pages []page) []versions.PlanDirectory {
	out := []versions.PlanDirectory{}
	if len(m.Directories) == 0 {
		return out
	}
	parent := map[string]string{}
	for _, d := range m.Directories {
		parent[d.ID] = d.Parent
	}
	dirs := make([]string, len(pages))
	held := map[string]bool{}
	for i, p := range pages {
		if f, ok := m.Get(p.Path); ok {
			dirs[i] = f.Dir
		}
		for id := dirs[i]; id != "" && !held[id]; id = parent[id] {
			held[id] = true
		}
	}
	rank := mediastore.DirectoryRanks(m.Directories)
	for _, d := range m.Directories {
		if !held[d.ID] {
			continue
		}
		start := len(pages)
		for i, dir := range dirs {
			if rank[dir] >= rank[d.ID] {
				start = i
				break
			}
		}
		end := start
		for end < len(pages) && dirs[end] == d.ID {
			end++
		}
		out = append(out, versions.PlanDirectory{ID: d.ID, Name: d.Name, Parent: d.Parent, Start: start, End: end})
	}
	return out
}

// signFirstWindow embeds in plan the signed read of its first window: every
// rendition of its first open pages, at most versions.FirstWindow files. A
// refused or failed grant leaves it out; the client reads the item then.
func (s *Service) signFirstWindow(r *http.Request, log *slog.Logger, plan *versions.ReaderPlan) {
	if s.m.Reader == nil {
		return
	}
	var item *media.RefBody
	var paths []string
pages:
	for _, seg := range plan.Segments {
		if seg.Locked || seg.Inspection || seg.Item == nil {
			continue
		}
		for _, p := range seg.Pages {
			files := slices.Sorted(maps.Values(p.Files))
			if len(paths)+len(files) > versions.FirstWindow {
				break pages
			}
			item, paths = seg.Item, append(paths, files...)
		}
	}
	if item == nil {
		return
	}
	ref, err := s.reg.Ref(item.Kind, item.ID)
	if err != nil {
		return
	}
	read, err := s.m.Reader.ReadIssued(r, log, ref, gate.Actor(r.Context()), media.ReadOptions{Paths: paths})
	if err != nil {
		log.WarnContext(r.Context(), "versions: reader plan without its first window", "content", plan.Content, "version", plan.Version, "error", err)
		return
	}
	read.Files = slices.DeleteFunc(read.Files, func(f media.FileInfo) bool { return f.URL == "" })
	read.Total, read.Offset, read.Limit = len(read.Files), 0, len(read.Files)
	if len(read.Files) > 0 {
		plan.Read = read
	}
}
