package versionstore

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/contentkit/access"
	"github.com/open-rails/contentkit/contentref"
	mediastore "github.com/open-rails/contentkit/internal/mediastore"
	"github.com/open-rails/contentkit/internal/uuidv7"
	"github.com/open-rails/contentkit/kinds"
	"github.com/open-rails/contentkit/media"
	"github.com/open-rails/contentkit/media/layout"
	versions "github.com/open-rails/contentkit/media/versions"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"golang.org/x/sync/errgroup"
)

// A release is a move. Unreleased files sit in internal/, which nothing
// serves; releasing copies them to private/ (public/ for a free version's or
// a preview's pages), writes the manifest with their new areas, and leaves
// the internal/ copies retired for GC (an hour). A crash anywhere re-runs
// from the manifest: copies are idempotent, and until the manifest switches,
// readers see the old areas complete. Withdrawal is the same move back.
//
// One job per version (releaseArgs) runs it: woken by every catalog change
// that can move files and by every manifest write, snoozed until the next
// chapter or audience deadline.

// releaseMedia returns only an explicitly configured kind. Absence is an
// ordinary publication without storage; a configured runtime must be bound.
func (s *Service) releaseMedia(kind string) (*mediastore.RegisteredKind, error) {
	if _, exists := s.o.Kinds.Kinds[kind]; !exists {
		return nil, fmt.Errorf("%w: publication kind %q is not configured", ErrInvalid, kind)
	}
	if s.reg == nil {
		if s.o.MediaConfigured {
			return nil, errors.New("versions: configured publication media is not bound")
		}
		return nil, nil
	}
	k, err := s.reg.Kind(kind)
	if errors.Is(err, mediastore.ErrUnknownKind) {
		return nil, nil
	}
	return k, err
}

// releaseLeftovers is how long a release keeps the copies it moved from.
const releaseLeftovers = time.Hour

type publicationCompletion interface {
	CompletePublicationTx(context.Context, pgx.Tx, versions.Target, time.Time) error
	WithdrawPublicationTx(context.Context, pgx.Tx, versions.Target, bool) error
	PublicationCompletedTx(context.Context, pgx.Tx, versions.Target, string, []string, bool, time.Time) error
}

// releaseArgs is a version's release job, named by the version's id.
type releaseArgs struct {
	Version string `json:"version"`
	After   int64  `json:"after,omitempty"`
}

func (releaseArgs) Kind() string { return "contentkit_publication" }

func (a releaseArgs) FollowUp(id int64) river.JobArgs {
	a.After = id
	return a
}

type releaseWorker struct {
	river.WorkerDefaults[releaseArgs]
	s *Service
}

func (s *Service) addPublicationWorker(workers *river.Workers) error {
	return river.AddWorkerSafely(workers, &releaseWorker{s: s})
}

func (w *releaseWorker) Timeout(*river.Job[releaseArgs]) time.Duration { return 30 * time.Minute }

func (w *releaseWorker) Work(ctx context.Context, job *river.Job[releaseArgs]) error {
	if err := mediastore.WaitFor(ctx, river.ClientFromContext[pgx.Tx](ctx), job.Args.After); err != nil {
		return err
	}
	t, err := w.s.targetOf(ctx, w.s.o.Pool, job.Args.Version)
	// Deletion and restore wake this job: keep the gateway fence in step.
	if err == nil {
		err = w.s.SyncFences(ctx, []versions.Target{t})
	}
	var next time.Time
	if err == nil || errors.Is(err, ErrNotFound) && t.Content != "" {
		next, err = w.s.release(ctx, t, job.Attempt > 1)
	}
	switch {
	case errors.Is(err, ErrNotFound):
		return nil
	case errors.Is(err, mediastore.ErrInvalidManifest):
		return river.JobCancel(err)
	case err != nil:
		return err
	case next.IsZero():
		return nil
	}
	now := w.s.o.Now()
	wait := max(time.Second, next.Sub(now))
	if job.Args.After != 0 {
		// A follow-up hands its next deadline to the version's own job, so
		// one job per version stays pending, unless that job would not run by
		// then (running, or backing off after a failure).
		client := river.ClientFromContext[pgx.Tx](ctx)
		at := now.Add(wait)
		res, err := client.Insert(ctx, releaseArgs{Version: job.Args.Version}, &river.InsertOpts{Queue: QueueFor(w.s.o.Tenant), MaxAttempts: 25, ScheduledAt: at, UniqueOpts: mediastore.PendingOnce})
		switch {
		case err != nil:
			return err
		case !res.UniqueSkippedAsDuplicate, res.Job.State == rivertype.JobStateAvailable:
			return nil
		case res.Job.State == rivertype.JobStateScheduled:
			if res.Job.ScheduledAt.After(at) {
				_, err = client.JobRetry(ctx, res.Job.ID)
			}
			return err
		}
	}
	return river.JobSnooze(wait)
}

// SchedulePublicationTx wakes the release of each target, a version by its
// id (or with an empty Version every version of the content), in tx: its job
// runs now, whatever it last planned for later.
func (s *Service) SchedulePublicationTx(ctx context.Context, tx pgx.Tx, targets []versions.Target) error {
	if tx == nil {
		return errors.New("versions: publication scheduling requires a transaction")
	}
	contents, vers := make([]string, len(targets)), make([]string, len(targets))
	for i, target := range targets {
		contents[i], vers[i] = target.Content, target.Version
	}
	// A draft with nothing released has nothing to publish or withdraw.
	rows, err := tx.Query(ctx, `SELECT DISTINCT v.content_id,v.id FROM `+s.t.versions+` v
 JOIN unnest($2::text[],$3::text[]) AS target(content_id,version_id)
 ON target.version_id=v.id OR target.version_id='' AND target.content_id=v.content_id
 JOIN `+s.t.items+` c ON c.tenant_id=v.tenant_id AND c.id=v.content_id
 WHERE v.tenant_id=$1 AND (v.released OR v.state='published' AND c.state='published')
 ORDER BY v.content_id,v.id`, s.o.Tenant, contents, vers)
	if err != nil {
		return err
	}
	resolved, err := pgx.CollectRows(rows, pgx.RowToStructByPos[versions.Target])
	if err != nil || len(resolved) == 0 {
		return err
	}
	client, err := s.bound()
	if err != nil {
		return err
	}
	for _, t := range resolved {
		if err := mediastore.Wake(ctx, client, tx, releaseArgs{Version: t.Version},
			river.InsertOpts{Queue: QueueFor(s.o.Tenant), MaxAttempts: 25}, s.o.Now()); err != nil {
			return err
		}
	}
	return nil
}

// releaseState is what the catalog says about a version's release.
type releaseState struct {
	Kind, State, ParentState string
	At, ParentAt             *time.Time
	Rule                     access.Rule
	ReleasedRule             access.Rule
	Released                 bool // a release completed before this read
}

func (st releaseState) published() bool {
	return st.State == "published" && st.ParentState == "published"
}

func (st releaseState) deleted() bool {
	return st.State == "deleted" || st.ParentState == "deleted"
}

// due is when the version itself opens.
func (st releaseState) due(now time.Time) time.Time {
	due := now
	for _, at := range []*time.Time{st.At, st.ParentAt} {
		if at != nil && at.After(due) {
			due = *at
		}
	}
	return due
}

func (s *Service) releaseStateOf(ctx context.Context, q querier, t versions.Target) (releaseState, error) {
	var st releaseState
	err := q.QueryRow(ctx, `SELECT c.kind,v.state,c.state,v.publish_at,c.publish_at,v.access,coalesce(v.released_access,v.access),v.released
 FROM `+s.t.versions+` v JOIN `+s.t.items+` c ON c.tenant_id=v.tenant_id AND c.id=v.content_id
 WHERE v.tenant_id=$1 AND v.id=$2`, s.o.Tenant, t.Version).Scan(&st.Kind, &st.State, &st.ParentState, &st.At, &st.ParentAt, &st.Rule, &st.ReleasedRule, &st.Released)
	if errors.Is(err, pgx.ErrNoRows) {
		return st, ErrNotFound
	}
	return st, err
}

// tightens reports whether next takes away a current audience or reduces its
// preview. Exact version keys grant access under every rule.
func tightens(previous, next access.Rule, kind kinds.Kind, now time.Time) bool {
	if next.Free(now) {
		return false
	}
	if previous.Free(now) {
		return true
	}
	tiers := next.AudienceTiers(now)
	for _, tier := range previous.AudienceTiers(now) {
		if !slices.Contains(tiers, tier) {
			return true
		}
	}
	channels := func(rule access.Rule) []string {
		var ids []string
		if rule.Level == access.ChannelLevel {
			ids = append(ids, rule.ChannelID)
		}
		for _, release := range rule.Releases {
			if release.Level == access.ChannelLevel && !release.At.After(now) {
				ids = append(ids, release.ChannelID)
			}
		}
		return ids
	}
	nextChannels := channels(next)
	for _, channel := range channels(previous) {
		if !slices.Contains(nextChannels, channel) {
			return true
		}
	}
	preview := func(rule access.Rule) int {
		if p := rule.Previewed(kind).Preview; p != nil {
			return p.Pages
		}
		return 0
	}
	return preview(previous) > preview(next)
}

// timing is st's access as released now (only elapsed audience releases)
// and its next deadline: its own due time or a later audience release.
func (st releaseState) timing(now time.Time) (access.Rule, *time.Time) {
	rule := st.Rule
	rule.Releases = nil
	var next *time.Time
	wake := func(at time.Time) {
		if st.published() && at.After(now) && (next == nil || at.Before(*next)) {
			next = &at
		}
	}
	wake(st.due(now))
	for _, release := range st.Rule.Releases {
		if release.At.After(now) {
			wake(release.At)
		} else {
			rule.Releases = append(rule.Releases, release)
		}
	}
	return rule, next
}

// releasePlan is where a version's files belong now, and what readers see
// once they are there.
type releasePlan struct {
	Want     map[string]string // a file's path (wantTrack, wantEditor) -> the area its blob belongs in
	View     releaseView
	Released bool       // the version has anything released
	Chapters []string   // chapters released by this plan
	Next     *time.Time // the next deadline that changes the plan
	Access   access.Rule
	Before   int  // pages the manifest served before this release
	Prior    bool // a release completed before Before was counted
}

// releaseView is what a version's readers are shown: its released pages
// with their chapters, the leading preview pages, and its playback.
type releaseView struct {
	Pages    pagesSnapshot
	Preview  int
	Playback playbackSnapshot
	Next     *time.Time      // the next deadline that releases more
	Served   map[string]bool // upload paths released
}

// withheld reports that m has nothing to release: a required upload is missing or failed.
// Pages that fail keep what they served before; any other kind has nothing left to serve.
func withheld(k *mediastore.RegisteredKind, m *mediastore.Manifest) bool {
	return len(k.Missing(m)) > 0 || k.Publish == nil && len(k.Unusable(m)) > 0
}

// planRelease decides the area of every file m references. Public preset
// outputs (covers) are always public. A live version releases each due
// chapter's ready pages and, once anything is released, its other ready
// uploads' outputs and its declared audio; all of it in private/, or public/
// when the version is free (pages of a locked version's preview too). A
// released upload's master of its own goes to private/ (downloads keep
// their quota); an original never moves, so the identity recipe's masters
// stay where they are. Everything else is internal.
func (s *Service) planRelease(ctx context.Context, q querier, k *mediastore.RegisteredKind, t versions.Target, st releaseState, m *mediastore.Manifest, countBefore bool) (*releasePlan, error) {
	now := s.o.Now()
	plan := &releasePlan{}
	plan.Access, plan.Next = st.timing(now)
	itemDue := st.due(now)
	live := st.published() && m.Deleted == nil && !itemDue.After(now)
	// A release without a required upload is withdrawn before planning pages or chapters.
	if live && withheld(k, m) {
		live = false
	}
	area := layout.AreaPrivate
	if st.Rule.Free(now) {
		area = layout.AreaPublic
	}
	served := map[string]bool{} // upload paths released
	kept := map[string]bool{}   // renditions served while their page's replacement processes
	sourceCount := 0
	if live && k.Publish != nil {
		pr, err := s.planPublishedPages(ctx, q, k, t, m, itemDue, now, countBefore)
		if err != nil {
			return nil, err
		}
		plan.View.Pages = pr.pages
		plan.Chapters = pr.chapters
		plan.Before = pr.before
		served, kept, sourceCount = pr.served, pr.kept, pr.sourceCount
		if pr.next != nil && (plan.Next == nil || pr.next.Before(*plan.Next)) {
			plan.Next = pr.next
		}
	}
	initial := live && (k.Publish == nil || len(plan.View.Pages.Pages) > 0 || sourceCount == 0 && len(imports(k, m)) == 0)
	if initial {
		for _, f := range m.Files {
			if f.IsUpload() && !f.Unattached && !f.Gone && f.Blob != "" && f.Fail() == nil && !k.IsPageUpload(f) && len(f.Pending) == 0 {
				served[f.Path] = true
			}
		}
	}
	var previewed map[string]bool
	plan.View.Preview, previewed = planPreviews(st, s.o.Kinds.Kinds[st.Kind], live, area, plan.View.Pages.Pages)
	plan.Want = assignWantAreas(k, m, area, served, kept, previewed)
	if k.Publish != nil && k.Publish.Playback != "" && initial {
		if tracks, err := tracksOf(k, m); err == nil {
			plan.View.Playback.Tracks = tracks
		}
	}
	plan.Released = initial || len(plan.View.Pages.Pages) > 0
	plan.View.Served = served
	return plan, nil
}

type plannedPages struct {
	pages       pagesSnapshot
	chapters    []string
	served      map[string]bool
	kept        map[string]bool
	next        *time.Time
	before      int
	sourceCount int
}

func (s *Service) planPublishedPages(ctx context.Context, q querier, k *mediastore.RegisteredKind, t versions.Target, m *mediastore.Manifest, itemDue, now time.Time, countBefore bool) (plannedPages, error) {
	groups, err := s.segments(ctx, q, []string{t.Version})
	if err != nil {
		return plannedPages{}, err
	}
	current := m.Clone()
	persistPageSelection(k, current)
	src := sourcePages(k, current)
	ordering := make([]page, 0, len(src))
	for _, f := range src {
		if media.PageIncluded(f) {
			ordering = append(ordering, page{Path: f.Path, Source: f.Key(), SourceHash: k.PageID(f)})
		}
	}
	segs := groups[t.Version]
	holds := standIns(segs, src)
	chapters, err := resolveChapterStarts(readableStarts(segs, src), ordering)
	if err != nil {
		return plannedPages{}, err
	}
	chapterByPos := make(map[int]*segment, len(chapters))
	for i := range chapters {
		chapterByPos[chapters[i].Position] = &chapters[i]
	}
	currentByPage := filesByPage(current)
	byPage := filesByPage(m)
	res := plannedPages{
		served:      map[string]bool{},
		kept:        map[string]bool{},
		sourceCount: len(src),
	}
	var beforePages map[string]page
	if countBefore {
		beforePages = make(map[string]page, len(src))
		for _, f := range src {
			if was, ok := servedPage(k, m, byPage[f.Path]); ok {
				beforePages[f.Path] = was
				res.before++
			}
		}
	}
	wake := func(at time.Time) {
		if at.After(now) && (res.next == nil || at.Before(*res.next)) {
			res.next = &at
		}
	}
	dueOf := func(chapter *segment) time.Time {
		if chapter != nil && chapter.ReleasedAt == nil && chapter.ReleaseAt != nil && chapter.ReleaseAt.After(itemDue) {
			return *chapter.ReleaseAt
		}
		return itemDue
	}
	for _, span := range spans(chapters, len(ordering)) {
		var chapter *segment
		if span.Segment != nil {
			chapter = chapterByPos[*span.Segment]
		}
		if due := dueOf(chapter); due.After(now) {
			wake(due)
			continue
		}
		pages, err := planSpanPages(k, m, current, ordering[span.Start:span.End], holds, currentByPage, byPage, beforePages, dueOf, now, wake, res.served, res.kept)
		if err != nil {
			return plannedPages{}, err
		}
		start := len(res.pages.Pages)
		res.pages.Pages = append(res.pages.Pages, pages...)
		if chapter != nil && len(pages) > 0 {
			g := *chapter
			g.Start, g.End = start, len(res.pages.Pages)
			if g.ReleasedAt == nil {
				g.ReleasedAt = &now
				res.chapters = append(res.chapters, chapter.ID)
			}
			res.pages.Segments = append(res.pages.Segments, g)
		}
	}
	return res, nil
}

func planSpanPages(
	k *mediastore.RegisteredKind,
	m, current *mediastore.Manifest,
	spanPages []page,
	holds map[string][]segment,
	currentByPage, byPage map[string][]media.File,
	beforePages map[string]page,
	dueOf func(*segment) time.Time,
	now time.Time,
	wake func(time.Time),
	served, kept map[string]bool,
) ([]page, error) {
	pages := make([]page, 0, len(spanPages))
	for _, p := range spanPages {
		held := false
		for _, h := range holds[p.Path] {
			if at := dueOf(&h); at.After(now) {
				held = true
				wake(at)
			}
		}
		if held {
			continue
		}
		// Each page releases once its renditions are ready; until
		// then, what an earlier release served of it stays served.
		part := current.WithFiles(currentByPage[p.Path])
		ready, err := pagesOf(k, part)
		if err != nil && !errors.Is(err, ErrNotReady) && !errors.Is(err, errFailed) {
			return nil, err
		}
		if err == nil && len(ready) == 1 {
			pages = append(pages, ready[0])
			served[p.Path] = true
			continue
		}
		was, ok := beforePages[p.Path]
		if !ok && beforePages == nil {
			was, ok = servedPage(k, m, byPage[p.Path])
		}
		if ok {
			pages = append(pages, was)
			for _, r := range was.Files {
				kept[r.Path] = true
			}
		}
	}
	return pages, nil
}

func planPreviews(st releaseState, kind kinds.Kind, live bool, area string, pages []page) (int, map[string]bool) {
	previewed := map[string]bool{}
	p := st.Rule.Previewed(kind).Preview
	if !live || area != layout.AreaPrivate || p == nil {
		return 0, previewed
	}
	count := min(p.Pages, len(pages))
	for _, pg := range pages[:count] {
		for _, r := range pg.Files {
			previewed[r.Path] = true
		}
	}
	return count, previewed
}

// targetArea decides the storage area of f's main blob. Areas are decided per
// file, not per blob: pages with identical bytes in different chapters
// reference the same hash in different areas.
func targetArea(k *mediastore.RegisteredKind, m *mediastore.Manifest, f media.File, area string, served, kept, previewed map[string]bool) string {
	// A kept page stays served, in the area the version's access gives it
	// now: a page served free does not stay public once the version locks.
	if kept[f.Path] {
		if previewed[f.Path] {
			return layout.AreaPublic
		}
		return area
	}
	if f.Gone || f.Blob == "" {
		return layout.AreaInternal
	}
	switch {
	case !f.IsUpload() && k.Area(f.Preset) == layout.AreaPublic:
		return layout.AreaPublic // a cover is always visible
	case f.IsUpload() && served[f.Path] && k.AudioUpload(f):
		return area
	case !f.IsUpload() && served[f.From] && f.Fail() == nil && k.ReaderOutput(m, f):
		if previewed[f.Path] {
			return layout.AreaPublic
		}
		return area
	default:
		return layout.AreaInternal
	}
}

func assignWantAreas(k *mediastore.RegisteredKind, m *mediastore.Manifest, area string, served, kept, previewed map[string]bool) map[string]string {
	want := make(map[string]string, len(m.Files))
	for _, f := range m.Files {
		if f.IsUpload() && !f.Gone && f.Master != nil && !f.Master.IsOriginal() && f.Master.Blob != "" {
			if served[f.Path] {
				want[wantMaster(f.Path)] = layout.AreaPrivate
			} else {
				want[wantMaster(f.Path)] = layout.AreaInternal
			}
		}
		to := targetArea(k, m, f, area, served, kept, previewed)
		if f.Blob != "" {
			want[f.Path] = to
		}
		if f.Track != nil && f.Track.Index != "" {
			if !f.Gone && f.Blob != "" && !f.IsUpload() && served[f.From] && f.Fail() == nil && k.ReaderOutput(m, f) {
				want[wantTrack(f.Path)] = to
			} else {
				want[wantTrack(f.Path)] = layout.AreaInternal
			}
		}
		if f.Editor != nil && f.Editor.Blob != "" {
			want[wantEditor(f.Path)] = layout.AreaInternal
		}
	}
	return want
}

// filesByPage groups m's files by page: an upload under its path, a
// derived file under its source's.
func filesByPage(m *mediastore.Manifest) map[string][]media.File {
	byPage := make(map[string][]media.File)
	for _, f := range m.Files {
		key := f.From
		if f.IsUpload() {
			key = f.Path
		}
		byPage[key] = append(byPage[key], f)
	}
	return byPage
}

// servedPage is the page in files as m serves it now: its renditions all in a
// served area.
func servedPage(k *mediastore.RegisteredKind, m *mediastore.Manifest, files []media.File) (page, bool) {
	files = slices.Clone(files)
	for i := range files {
		files[i].Pending = nil
		files[i].Failed = nil
	}
	pages, err := pagesOf(k, m.WithFiles(files))
	if err != nil || len(pages) != 1 {
		return page{}, false
	}
	for _, r := range pages[0].Files {
		if !layout.Served(layout.BlobArea(r.Blob)) {
			return page{}, false
		}
	}
	return pages[0], true
}

// zipUpload reports an uploaded ZIP: never a reader download, as it may
// hold pages of chapters not released yet.
func zipUpload(f media.File) bool {
	return f.Type == "application/zip" || f.Type == "application/x-zip-compressed" || strings.EqualFold(path.Ext(f.Path), ".zip")
}

// uploadStem is an upload's path without its extension, as Kind.Download
// and upload rules name it.
func uploadStem(p string) string { return strings.TrimSuffix(p, path.Ext(p)) }

// release moves t's files where planRelease wants them and records the
// outcome in the catalog. It returns the next deadline. A retry may follow
// an attempt that copied files and never named them.
func (s *Service) release(ctx context.Context, t versions.Target, retry bool) (time.Time, error) {
	st, err := s.releaseStateOf(ctx, s.o.Pool, t)
	if err != nil {
		return time.Time{}, err
	}
	k, err := s.releaseMedia(st.Kind)
	if err != nil {
		return time.Time{}, err
	}
	if st.deleted() {
		// The fence closes its files; its release stays for a restore.
		return time.Time{}, nil
	}
	var plan *releasePlan
	var op string
	if k == nil {
		// A kind without media: availability and audience alone.
		now := s.o.Now()
		plan = &releasePlan{Released: st.published() && !st.due(now).After(now)}
		plan.Access, plan.Next = st.timing(now)
	} else {
		ref, err := s.ref(st.Kind, t)
		if err != nil {
			return time.Time{}, err
		}
		m, _, err := s.m.Manifests.Get(ctx, ref)
		if errors.Is(err, mediastore.ErrNotFound) {
			m = &mediastore.Manifest{V: media.ManifestVersion, Files: []media.File{}}
		} else if err != nil {
			return time.Time{}, err
		}
		now := s.o.Now()
		processing := st.published() && !st.due(now).After(now) && k.Readiness(m).State == media.StateProcessing
		if processing {
			if !st.Released || !tightens(st.ReleasedRule, st.Rule, s.o.Kinds.Kinds[st.Kind], now) {
				// The manifest write that settles processing wakes the release.
				return time.Time{}, nil
			}
		}
		if plan, err = s.planRelease(ctx, s.o.Pool, k, t, st, m, true); err != nil {
			return time.Time{}, err
		}
		// Another job of this version may be releasing meanwhile: Before
		// compares only once a completed release preceded its manifest read.
		plan.Prior = st.Released
		if processing {
			// Apply the audience change to the existing release. New pages
			// and chapters still wait for processing.
			plan.Released, plan.Prior, plan.Chapters = true, false, nil
		}
		if retry {
			if err := s.collectOrphans(ctx, ref); err != nil {
				return time.Time{}, err
			}
		}
		var settling time.Time
		if op, settling, err = s.move(ctx, ref, m, plan.Want, processing); err != nil {
			return time.Time{}, err
		}
		if !settling.IsZero() {
			if plan.Next != nil && plan.Next.Before(settling) {
				return *plan.Next, nil
			}
			return settling, nil
		}
	}
	return s.completeRelease(ctx, k, t, plan, op)
}

// wantTrack and wantEditor key a file's track index and editor view in a
// release plan's Want.
func wantTrack(path string) string  { return path + "\x00track" }
func wantEditor(path string) string { return path + "\x00editor" }
func wantMaster(path string) string { return path + "\x00master" }

// move copies every file whose area differs from want into its area, then
// writes the manifest naming the copies; a copy no file names any more is
// retired. A destination whose delete is still settling waits until it is safe
// to use. During the processing hold, only withdrawals from public run.
// It returns the write's op ("" when nothing moved) and the next retry time
// (zero for none).
func (s *Service) move(ctx context.Context, ref contentref.ContentRef, m *mediastore.Manifest, want map[string]string, onlyWithdraw bool) (string, time.Time, error) {
	item, err := s.reg.Item(ref)
	if err != nil {
		return "", time.Time{}, err
	}
	var settling time.Time
	type change struct{ from, to string }
	changes := map[string]change{} // want key -> its blob's move
	copies := map[change]bool{}
	plan := func(key, blob string) {
		area, ok := want[key]
		from := layout.BlobArea(blob)
		if !ok || blob == "" || from == area || onlyWithdraw && from != layout.AreaPublic {
			return
		}
		to := layout.MoveRef(blob, area)
		if until, wait := s.m.Manifests.Settling(m, to, s.o.Now()); wait {
			if settling.IsZero() || until.Before(settling) {
				settling = until
			}
			return
		}
		c := change{blob, to}
		changes[key], copies[c] = c, true
	}
	for _, f := range m.Files {
		if f.Gone {
			continue
		}
		plan(f.Path, f.Blob)
		if f.Track != nil {
			plan(wantTrack(f.Path), f.Track.Index)
		}
		if f.Editor != nil {
			plan(wantEditor(f.Path), f.Editor.Blob)
		}
		if f.Master != nil && !f.Master.IsOriginal() {
			plan(wantMaster(f.Path), f.Master.Blob)
		}
	}
	if len(changes) == 0 {
		return "", settling, nil
	}
	store := s.m.Manifests.Store()
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(8)
	for c := range copies {
		g.Go(func() error {
			src, _ := item.Blob(c.from)
			dst, _ := item.Blob(c.to)
			if _, err := store.Copy(gctx, src, dst, media.CopyOptions{}); err != nil {
				return fmt.Errorf("versions: release %s: %w", src, err)
			}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return "", time.Time{}, errors.Join(err, s.collectOrphans(ctx, ref))
	}
	// A copy withdrawn to internal/, or leaving public/, would stay readable
	// until deleted: it is due at once. Any other copy a move replaces stays
	// an hour, for readers mid-read.
	immediate := map[string]bool{}
	for c := range copies {
		if layout.BlobArea(c.to) == layout.AreaInternal || layout.BlobArea(c.from) == layout.AreaPublic && layout.BlobArea(c.to) != layout.AreaPublic {
			immediate[c.from] = true
		}
	}
	op := uuidv7.NewString()
	out, err := s.m.Manifests.EditWith(ctx, ref, mediastore.EditOptions{Existing: true, Op: op, Grace: releaseLeftovers, GraceOf: func(blob string) time.Duration {
		if immediate[blob] {
			return -1
		}
		return 0
	}}, func(cur *mediastore.Manifest) error {
		changed := false
		apply := func(key string, blob *string) {
			if c, ok := changes[key]; ok && *blob == c.from {
				*blob, changed = c.to, true
			}
		}
		for i := range cur.Files {
			f := &cur.Files[i]
			if f.Gone {
				continue
			}
			apply(f.Path, &f.Blob)
			if f.Track != nil {
				track := *f.Track
				apply(wantTrack(f.Path), &track.Index)
				f.Track = &track
			}
			if f.Editor != nil {
				editor := *f.Editor
				apply(wantEditor(f.Path), &editor.Blob)
				f.Editor = &editor
			}
			if f.Master != nil && !f.Master.IsOriginal() {
				master := *f.Master
				apply(wantMaster(f.Path), &master.Blob)
				f.Master = &master
			}
		}
		if !changed {
			return mediastore.ErrUnchanged
		}
		return nil
	})
	// Copies the manifest does not name (a failed write, a plan changed
	// meanwhile) are orphans: a collection once they are a day old.
	named := map[string]bool{}
	if err == nil {
		for _, blob := range out.Blobs() {
			named[blob] = true
		}
	}
	for c := range copies {
		if !named[c.to] {
			return op, settling, errors.Join(err, s.collectOrphans(ctx, ref))
		}
	}
	return op, settling, err
}

// collectOrphans schedules ref's collection for when copies a release may
// have left unnamed are old enough to be collected.
func (s *Service) collectOrphans(ctx context.Context, ref contentref.ContentRef) error {
	client, err := s.bound()
	if err != nil {
		return err
	}
	return mediastore.RiverGC{Client: client}.ScheduleGC(ctx, ref, s.o.Now().Add(mediastore.OrphanAge+time.Hour))
}

// completeRelease records a release's outcome in the catalog: availability,
// released chapters, the access it was released under, and the fact.
func (s *Service) completeRelease(ctx context.Context, k *mediastore.RegisteredKind, t versions.Target, plan *releasePlan, op string) (time.Time, error) {
	completion, ok := s.o.Facets.(publicationCompletion)
	if !ok {
		return time.Time{}, errors.New("versions: catalog publication completion is not configured")
	}
	err := pgx.BeginFunc(ctx, s.o.Pool, func(tx pgx.Tx) error {
		if err := s.lockTarget(ctx, tx, t); err != nil {
			return err
		}
		var released bool
		if err := tx.QueryRow(ctx, `SELECT released FROM `+s.t.versions+` WHERE tenant_id=$1 AND id=$2`, s.o.Tenant, t.Version).Scan(&released); err != nil {
			return err
		}
		at := s.o.Now()
		if len(plan.Chapters) > 0 {
			if _, err := tx.Exec(ctx, `UPDATE `+s.t.segments+` SET released_at=coalesce(released_at,$4) WHERE tenant_id=$1 AND version_id=$2 AND id=ANY($3)`, s.o.Tenant, t.Version, plan.Chapters, at); err != nil {
				return err
			}
		}
		if k != nil && k.Publish != nil && released && plan.Prior && len(plan.View.Pages.Pages) > plan.Before {
			// More pages than the last release: cards mark the work updated.
			if _, err := tx.Exec(ctx, `UPDATE `+s.t.versions+` SET pages_added_at=now() WHERE tenant_id=$1 AND id=$2`, s.o.Tenant, t.Version); err != nil {
				return err
			}
		}
		accessChanged := false
		if plan.Released {
			tag, err := tx.Exec(ctx, `UPDATE `+s.t.versions+` SET released_access=$3 WHERE tenant_id=$1 AND id=$2
 AND released_access IS DISTINCT FROM $3::jsonb`, s.o.Tenant, t.Version, plan.Access)
			if err != nil {
				return err
			}
			accessChanged = tag.RowsAffected() > 0
		}
		switch {
		case plan.Released && !released:
			if err := completion.CompletePublicationTx(ctx, tx, t, at); err != nil {
				return err
			}
		case !plan.Released && released:
			if err := completion.WithdrawPublicationTx(ctx, tx, t, false); err != nil {
				return err
			}
		case accessChanged:
			// Listings follow the access the version is released under.
			if err := s.o.Facets.RefreshTx(ctx, tx, []string{t.Version}); err != nil {
				return err
			}
		}
		if op != "" || plan.Released != released || len(plan.Chapters) > 0 || accessChanged {
			id := op
			if id == "" {
				id = uuidv7.NewString()
			}
			return completion.PublicationCompletedTx(ctx, tx, t, id, plan.Chapters, plan.Released, at)
		}
		return nil
	})
	if err != nil || plan.Next == nil {
		return time.Time{}, err
	}
	return *plan.Next, nil
}

// releasedView is what t's readers see now: its plan's view. A deleted
// version shows them nothing, ErrNotFound: the release it keeps for a
// restore never becomes ready, so it is never ErrNotReady.
func (s *Service) releasedView(ctx context.Context, k *mediastore.RegisteredKind, t versions.Target) (*releaseView, *mediastore.Manifest, error) {
	st, err := s.releaseStateOf(ctx, s.o.Pool, t)
	if err != nil {
		return nil, nil, err
	}
	if st.deleted() {
		return nil, nil, ErrNotFound
	}
	ref, err := s.ref(st.Kind, t)
	if err != nil {
		return nil, nil, err
	}
	m, _, err := s.m.Manifests.Get(ctx, ref)
	if errors.Is(err, mediastore.ErrNotFound) {
		return nil, nil, ErrNotReady
	} else if err != nil {
		return nil, nil, err
	}
	plan, err := s.planRelease(ctx, s.o.Pool, k, t, st, m, false)
	if err != nil {
		return nil, nil, err
	}
	// Only what the manifest already serves is shown: a page the plan wants
	// released but has not moved yet is not readable.
	view := plan.View
	view.Next, view.Served = plan.Next, maps.Clone(plan.View.Served)
	view.Pages.Pages = slices.DeleteFunc(slices.Clone(view.Pages.Pages), func(p page) bool {
		return slices.ContainsFunc(p.Files, func(r rendition) bool { return !layout.Served(layout.BlobArea(r.Blob)) })
	})
	if len(view.Pages.Pages) != len(plan.View.Pages.Pages) {
		view.Pages.Segments = nil // boundaries no longer line up; the next release restores them
		view.Preview = min(view.Preview, len(view.Pages.Pages))
	}
	view.Playback.Tracks = slices.DeleteFunc(slices.Clone(view.Playback.Tracks), func(tr track) bool {
		return !layout.Served(layout.BlobArea(tr.File.Blob))
	})
	if !plan.Released {
		return nil, m, ErrNotReady
	}
	return &view, m, nil
}

// WakeRequiredReleases wakes the release of every released version whose
// kind requires an upload that is missing or failed: the next run withdraws
// it. client only inserts. It returns the versions woken and any per-version
// errors encountered during the sweep.
func (s *Service) WakeRequiredReleases(ctx context.Context, client *river.Client[pgx.Tx]) (int, error) {
	if s.reg == nil {
		return 0, nil
	}
	var kinds []string
	for kind := range s.o.Kinds.Kinds {
		k, err := s.releaseMedia(kind)
		if err != nil {
			return 0, err
		}
		if k != nil && slices.ContainsFunc(k.Uploads, func(u media.Upload) bool { return u.Required }) {
			kinds = append(kinds, kind)
		}
	}
	if len(kinds) == 0 {
		return 0, nil
	}
	rows, err := s.o.Pool.Query(ctx, `SELECT v.id,c.kind FROM `+s.t.versions+` v JOIN `+s.t.items+` c ON c.tenant_id=v.tenant_id AND c.id=v.content_id
 WHERE v.tenant_id=$1 AND v.released AND v.state<>'deleted' AND c.state<>'deleted' AND c.kind=ANY($2) ORDER BY v.id`, s.o.Tenant, kinds)
	if err != nil {
		return 0, err
	}
	type releaseTarget struct{ Version, Kind string }
	targets, err := pgx.CollectRows(rows, pgx.RowToStructByPos[releaseTarget])
	if err != nil {
		return 0, err
	}
	woken := 0
	var failures []error
	for _, t := range targets {
		ref, err := s.reg.Ref(t.Kind, t.Version)
		if err != nil {
			failures = append(failures, fmt.Errorf("release %s: media ref: %w", t.Version, err))
			continue
		}
		m, _, err := s.m.Manifests.Get(ctx, ref)
		if err != nil {
			failures = append(failures, fmt.Errorf("release %s: read manifest: %w", t.Version, err))
			continue
		}
		k, _ := s.reg.Kind(ref.ContentKind)
		if !withheld(k, m) {
			continue
		}
		if err := mediastore.Wake(ctx, client, nil, releaseArgs{Version: t.Version},
			river.InsertOpts{Queue: QueueFor(s.o.Tenant), MaxAttempts: 25}, s.o.Now()); err != nil {
			failures = append(failures, fmt.Errorf("release %s: wake: %w", t.Version, err))
			continue
		}
		woken++
	}
	return woken, errors.Join(failures...)
}
