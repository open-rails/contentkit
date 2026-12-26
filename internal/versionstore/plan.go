package versionstore

import (
	"cmp"
	"context"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"time"

	"github.com/open-rails/contentkit/access"
	"github.com/open-rails/contentkit/contentref"
	"github.com/open-rails/contentkit/internal/gate"
	mediastore "github.com/open-rails/contentkit/internal/mediastore"
	"github.com/open-rails/contentkit/internal/resolve"
	"github.com/open-rails/contentkit/kinds"
	"github.com/open-rails/contentkit/media"
	"github.com/open-rails/contentkit/media/layout"
	versions "github.com/open-rails/contentkit/media/versions"
)

// decision is one viewer's verdict on a version's access.
type decision struct {
	res resolve.Resolution
}

// whole reports the version open to the viewer, or to an editor. Its audio
// and downloads need it; a chapter not released yet does not close it, as a
// download holds the released pages alone.
func (d decision) whole() bool {
	return d.res.Visible && (d.res.Editor || d.res.Accessible)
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
	plan, _, _, err := s.plan(ctx, actor, t)
	return plan, err
}

func (s *Service) plan(ctx context.Context, actor access.Actor, t versions.Target) (*versions.ReaderPlan, resolve.Resolution, *mediastore.Manifest, error) {
	v, err := s.one(ctx, t)
	if err != nil {
		return nil, resolve.Resolution{}, nil, err
	}
	k, err := s.published(v)
	if err != nil {
		return nil, resolve.Resolution{}, nil, err
	}
	resolved, err := s.decide(ctx, actor, v.Kind, []versions.Target{t})
	if err != nil {
		return nil, resolve.Resolution{}, nil, err
	}
	verdict := resolved[t]
	if !verdict.Visible {
		return nil, verdict, nil, ErrNotFound
	}
	if verdict.ReadRestricted && !verdict.Editor {
		plan, err := s.inspectionPlan(ctx, actor, k, t)
		return plan, verdict, nil, err
	}
	view, m, err := s.releasedView(ctx, k, t)
	if err != nil {
		return nil, verdict, nil, err
	}
	ref, err := s.ref(k.Name, t)
	if err != nil {
		return nil, verdict, nil, err
	}
	snap := view.Pages
	if !currentPaths(snap.Pages, m) {
		return nil, verdict, nil, ErrNotReady
	}
	open := verdict.Accessible || verdict.Editor
	showLength := open || s.o.Kinds.Kinds[v.Kind].LockedView().Shows(kinds.ShowLength)
	var previews []page
	if !open {
		previews = snap.Pages[:view.Preview]
	}
	var tracks []versions.PlanTrack
	if k.Publish.Playback != "" && open && len(view.Playback.Tracks) > 0 {
		paths := make(map[string]string, len(m.Files))
		for _, f := range m.Files {
			if f.Blob != "" && !f.Gone {
				paths[f.Blob] = f.Path
			}
		}
		tracks = make([]versions.PlanTrack, 0, len(view.Playback.Tracks))
		for _, tr := range view.Playback.Tracks {
			p, ok := paths[tr.File.Blob]
			if !ok {
				return nil, verdict, nil, ErrNotReady
			}
			tracks = append(tracks, versions.PlanTrack{Name: tr.Name, Path: p, Duration: tr.File.Dur})
		}
	}
	plan, err := s.buildReaderPlan(planInput{
		target:     t,
		ref:        ref,
		kind:       k,
		manifest:   m,
		pages:      snap.Pages,
		segs:       snap.Segments,
		open:       open,
		showLength: showLength,
		previews:   previews,
		tracks:     tracks,
		pubOp:      m.Op,
		nextAt:     view.Next,
	})
	return plan, verdict, m, err
}

// currentPaths moves pages' files to their paths in m, or reports false when m
// no longer holds one. Paths are mutable display metadata; a snapshot grants
// only its exact immutable blobs, so a renamed file still resolves without
// broadening access. A cover made from a page can hold the same bytes as the
// page's own rendition, so the file of the same preset comes first: a read of
// the page signs only that one.
func currentPaths(pages []page, m *mediastore.Manifest) bool {
	type key struct{ preset, blob string }
	own := make(map[key]string, len(m.Files))
	paths := make(map[string]string, len(m.Files))
	for _, f := range m.Files {
		if f.Blob != "" && !f.Gone {
			own[key{f.Preset, f.Blob}] = f.Path
			paths[f.Blob] = f.Path
		}
	}
	for i := range pages {
		for j := range pages[i].Files {
			r := &pages[i].Files[j]
			p, ok := own[key{r.Preset, r.Blob}]
			if !ok {
				p, ok = paths[r.Blob]
			}
			if !ok {
				return false
			}
			r.Path = p
		}
	}
	return true
}

type planInput struct {
	target     versions.Target
	ref        contentref.ContentRef
	kind       *mediastore.RegisteredKind
	manifest   *mediastore.Manifest
	pages      []page
	segs       []segment
	open       bool
	showLength bool
	inspection bool
	released   bool
	allowFile  func(path, blob string) bool
	previews   []page
	tracks     []versions.PlanTrack
	pubOp      string
	nextAt     *time.Time
	expires    int64
}

func (s *Service) buildReaderPlan(in planInput) (*versions.ReaderPlan, error) {
	plan := &versions.ReaderPlan{
		Content:       in.target.Content,
		Version:       in.target.Version,
		Publication:   in.pubOp,
		NextReleaseAt: in.nextAt,
		Expires:       in.expires,
		Segments:      []versions.PlanSegment{},
		Previews:      []versions.PlanPreview{},
		Directories:   []versions.PlanDirectory{},
	}
	if in.showLength {
		n := len(in.pages)
		plan.Pages = &n
		plan.Directories = planDirectories(in.manifest, in.pages)
	}
	byPos := make(map[int]segment, len(in.segs))
	for _, g := range in.segs {
		byPos[g.Position] = g
	}
	item := &media.RefBody{Kind: in.ref.ContentKind, ID: in.ref.ContentID}
	readable := map[string]bool{}
	for _, span := range spans(in.segs, len(in.pages)) {
		seg := versions.PlanSegment{
			Position:   span.Segment,
			Start:      span.Start,
			End:        span.End,
			Released:   !in.inspection || in.released,
			Locked:     !in.open,
			Inspection: in.inspection,
		}
		if span.Segment != nil {
			g := byPos[*span.Segment]
			seg.Title, seg.ReleaseAt = g.Title, g.ReleaseAt
			if in.inspection {
				seg.Released = in.released && g.ReleasedAt != nil
			}
		}
		if seg.Locked && !in.showLength {
			continue
		}
		if !seg.Locked {
			seg.Item = item
			for _, pg := range in.pages[span.Start:span.End] {
				pp, err := buildPlanPage(in.kind, pg, in.allowFile)
				if err != nil {
					return nil, err
				}
				readable[pp.ID] = true
				seg.Pages = append(seg.Pages, pp)
			}
		}
		plan.Segments = append(plan.Segments, seg)
	}
	// Release delivered these renditions publicly: no grant is needed.
	for i, pg := range in.previews {
		r := pg.Files[0]
		area, blob, valid := layout.SplitBlobRef(r.Blob)
		if !valid || area != layout.AreaPublic {
			return nil, ErrNotReady
		}
		name := cmp.Or(pg.Name, in.kind.NameOf(pg.Path))
		plan.Previews = append(plan.Previews, versions.PlanPreview{
			ID:    pg.SourceHash,
			Index: i,
			Name:  name,
			URL:   s.reg.PublicURL(in.ref, blob),
			W:     r.W,
			H:     r.H,
		})
		readable[pg.SourceHash] = true
	}
	playable := map[string]bool{}
	if len(in.tracks) > 0 {
		plan.Playback = &versions.PlanPlayback{Item: *item, Inspection: in.inspection, Tracks: in.tracks}
		for _, tr := range in.tracks {
			playable[tr.Name] = true
		}
	}
	if rm, ok := readerMetaOf(in.manifest); ok {
		kept := filterReaderMeta(rm, readable, playable)
		plan.Reader = &kept
	}
	return plan, nil
}

func buildPlanPage(k *mediastore.RegisteredKind, pg page, allowFile func(path, blob string) bool) (versions.PlanPage, error) {
	pp := versions.PlanPage{
		ID:    pg.SourceHash,
		Name:  cmp.Or(pg.Name, k.NameOf(pg.Path)),
		Span:  pg.Span,
		Files: make(map[string]string, len(pg.Files)),
	}
	for _, r := range pg.Files {
		if allowFile != nil && !allowFile(r.Path, r.Blob) {
			continue
		}
		if pp.W == 0 {
			pp.W, pp.H = r.W, r.H
		}
		pp.Files[r.Preset] = r.Path
	}
	if len(pp.Files) == 0 {
		return versions.PlanPage{}, ErrNotReady
	}
	return pp, nil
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
func (s *Service) signFirstWindow(r *http.Request, log *slog.Logger, plan *versions.ReaderPlan, verdict resolve.Resolution, m *mediastore.Manifest) {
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
	read, err := s.m.Reader.ReadIssuedResolved(r, log, ref, gate.Actor(r.Context()), verdict, m, media.ReadOptions{Paths: paths})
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
