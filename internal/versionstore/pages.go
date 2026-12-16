package versionstore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/contentkit/access"
	"github.com/open-rails/contentkit/contentref"
	mediastore "github.com/open-rails/contentkit/internal/mediastore"
	"github.com/open-rails/contentkit/internal/uuidv7"
	"github.com/open-rails/contentkit/media"
	versions "github.com/open-rails/contentkit/media/versions"
)

type pageDecision struct {
	Reason     string   `json:"reason"`
	Confidence string   `json:"confidence"`
	Related    []string `json:"related,omitempty"`
}

// selectedPage is one retained source and the automatic or restored choice.
type selectedPage struct {
	ID           string
	Path         string
	SourceName   string
	SourceSHA256 string
	ArchiveSHA   string
	UploadIndex  int
	SourceIndex  int
	Span         *versions.PageSpan
	Included     bool
	Mode         string
	Decision     pageDecision
	Flags        []string
	Analysis     *media.PageAnalysis
}

type pageSelection struct {
	Pages    []selectedPage
	Selected int
}

type pageMetadata struct {
	Name          string              `json:"name,omitempty"`
	SourceName    string              `json:"source_name,omitempty"`
	SourceEntry   string              `json:"source_entry,omitempty"`
	ArchiveSHA256 string              `json:"archive_sha256,omitempty"`
	SourceIndex   int                 `json:"source_index,omitempty"`
	UploadIndex   int                 `json:"upload_index,omitempty"`
	SourceSHA256  string              `json:"source_sha256,omitempty"`
	Span          *versions.PageSpan  `json:"span,omitempty"`
	Mode          string              `json:"mode,omitempty"`
	Flags         []string            `json:"flags,omitempty"`
	Included      *bool               `json:"included,omitempty"`
	Decision      *pageDecision       `json:"decision,omitempty"`
	OverrideAt    string              `json:"override_at,omitempty"`
	Analysis      *media.PageAnalysis `json:"analysis,omitempty"`
}

func pageMeta(f media.File) pageMetadata {
	var out pageMetadata
	b, err := json.Marshal(f.Meta["page"])
	if err == nil {
		_ = json.Unmarshal(b, &out)
	}
	return out
}

// writePageMeta preserves fields owned by the native analyzer or a newer writer.
func writePageMeta(f *media.File, value pageMetadata) {
	fields := map[string]any{}
	old, _ := json.Marshal(f.Meta["page"])
	_ = json.Unmarshal(old, &fields)
	if fields == nil {
		fields = map[string]any{}
	}
	b, _ := json.Marshal(value)
	var next map[string]any
	_ = json.Unmarshal(b, &next)
	for _, key := range []string{"mode", "override_at"} {
		delete(fields, key)
	}
	maps.Copy(fields, next)
	f.Meta = maps.Clone(f.Meta)
	if f.Meta == nil {
		f.Meta = map[string]any{}
	}
	f.Meta["page"] = fields
}

func pageID(k *mediastore.RegisteredKind, f media.File) string {
	return k.PageID(f)
}

// pageName is display/path metadata only. Page identity is the original hash.
// It is always one clean file name, whatever an earlier writer stored: it
// names a download's ZIP entries.
func pageName(k *mediastore.RegisteredKind, f media.File) string {
	if n := mediastore.CleanName(pageMeta(f).Name); n != "" {
		return n
	}
	if name := k.NameOf(f.Path); name != "" {
		return name
	}
	return strings.TrimSuffix(path.Base(f.Path), path.Ext(f.Path))
}

func sourcePages(k *mediastore.RegisteredKind, m *mediastore.Manifest) []media.File {
	var out []media.File
	for _, f := range m.Files {
		if k.IsPageUpload(f) && !f.Unattached {
			out = append(out, f)
		}
	}
	return out
}

func selectionOf(k *mediastore.RegisteredKind, m *mediastore.Manifest) pageSelection {
	pages := buildSelectedPages(k, sourcePages(k, m))
	deduplicatePages(pages)
	applySpreadCoverage(pages)
	ensureNonEmptySelection(pages)
	selected := 0
	for i := range pages {
		sort.Strings(pages[i].Flags)
		pages[i].Flags = slices.Compact(pages[i].Flags)
		if pages[i].Included {
			selected++
		}
	}
	return pageSelection{Pages: pages, Selected: selected}
}

func buildSelectedPages(k *mediastore.RegisteredKind, files []media.File) []selectedPage {
	pages := make([]selectedPage, 0, len(files))
	for _, f := range files {
		meta := pageMeta(f)
		name := meta.SourceName
		if name == "" {
			name = path.Base(f.Path)
		}
		mode := meta.Mode
		if mode == "" {
			mode = "auto"
		}
		entry := selectedPage{
			ID:           pageID(k, f),
			Path:         f.Path,
			SourceName:   name,
			SourceSHA256: pageDigest(f),
			ArchiveSHA:   meta.ArchiveSHA256,
			UploadIndex:  meta.UploadIndex,
			SourceIndex:  meta.SourceIndex,
			Span:         meta.Span,
			Included:     true,
			Mode:         mode,
			Decision:     pageDecision{Reason: "kept", Confidence: "high"},
			Flags:        slices.Clone(meta.Flags),
			Analysis:     meta.Analysis,
		}
		if entry.Flags == nil {
			entry.Flags = []string{}
		}
		if a := entry.Analysis; a != nil && a.SourceSHA256 == entry.SourceSHA256 && a.Recipe == media.PageAnalysisRecipe {
			entry.Flags = append(entry.Flags, a.Flags...)
			if a.Status != "complete" {
				entry.Flags = append(entry.Flags, "analysis_"+a.Status)
			}
			if a.Blank == "suspected" {
				entry.Flags = append(entry.Flags, "possibly_blank")
			}
			if a.Blank == "blank" && (a.Confidence == "exact" || a.Confidence == "high") {
				entry.Included = false
				entry.Decision = pageDecision{Reason: "blank", Confidence: a.Confidence}
			}
		} else {
			entry.Flags = append(entry.Flags, "analysis_unavailable")
		}
		switch mode {
		case "exclude":
			entry.Included = false
			entry.Decision = pageDecision{Reason: "manual_exclude", Confidence: "exact"}
		case "include":
			entry.Included = true
			entry.Decision = pageDecision{Reason: "manual_include", Confidence: "exact"}
		}
		pages = append(pages, entry)
	}
	return pages
}

// deduplicatePages resolves byte and pixel duplicates before spread coverage,
// preferring joined spreads over singles so rejected duplicate spreads never
// cover singles in the first place.
func deduplicatePages(pages []selectedPage) {
	order := make([]int, len(pages))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(i, j int) bool {
		a, b := pages[order[i]], pages[order[j]]
		aj, bj := isJoinedSpan(a.Span), isJoinedSpan(b.Span)
		if aj != bj {
			return aj
		}
		if c := naturalCompare(a.SourceName, b.SourceName); c != 0 {
			return c < 0
		}
		return a.ID < b.ID
	})
	seen := make(map[string]int, len(pages))
	for _, i := range order {
		p := &pages[i]
		if !p.Included {
			continue
		}
		keys := pageContentKeys(p)
		duplicate := -1
		for _, key := range keys {
			if prior, ok := seen[key]; ok {
				duplicate = prior
				break
			}
		}
		if duplicate >= 0 && p.Mode == "auto" {
			p.Included = false
			p.Decision = pageDecision{Reason: "duplicate", Confidence: "exact", Related: []string{pages[duplicate].ID}}
			continue
		}
		for _, key := range keys {
			seen[key] = i
		}
	}
}

func pageContentKeys(p *selectedPage) []string {
	keys := make([]string, 0, 2)
	if p.SourceSHA256 != "" {
		keys = append(keys, "bytes:"+p.SourceSHA256)
	}
	if a := p.Analysis; a != nil && a.Recipe == media.PageAnalysisRecipe && a.Status == "complete" && a.SourceSHA256 == p.SourceSHA256 && a.PixelSHA256 != "" {
		keys = append(keys, "pixels:"+a.PixelSHA256)
	}
	return keys
}

func isJoinedSpan(span *versions.PageSpan) bool {
	return span != nil && span.To > span.From
}

// applySpreadCoverage hides auto single pages covered by surviving joined
// spreads and flags overlapping joined spread ranges.
func applySpreadCoverage(pages []selectedPage) {
	var joins []int
	for i := range pages {
		if isJoinedSpan(pages[i].Span) {
			joins = append(joins, i)
		}
	}
	if len(joins) == 0 {
		return
	}
	for i := range pages {
		p := &pages[i]
		if !p.Included || p.Mode != "auto" || p.Span == nil || p.Span.From != p.Span.To {
			continue
		}
		for _, j := range joins {
			join := &pages[j]
			if join.Included && p.Span.From >= join.Span.From && p.Span.To <= join.Span.To {
				p.Included = false
				p.Decision = pageDecision{Reason: "covered_by_joined_page", Confidence: "high", Related: []string{join.ID}}
				break
			}
		}
	}
	for xi, i := range joins {
		a := &pages[i]
		for _, j := range joins[xi+1:] {
			b := &pages[j]
			if a.Span.From <= b.Span.To && b.Span.From <= a.Span.To {
				a.Flags = append(a.Flags, "overlapping_joined_ranges")
				b.Flags = append(b.Flags, "overlapping_joined_ranges")
			}
		}
	}
}

// ensureNonEmptySelection retains one source in reading order for blank-only
// submissions rather than creating an unpublishable gallery.
func ensureNonEmptySelection(pages []selectedPage) {
	if len(pages) == 0 || slices.ContainsFunc(pages, func(p selectedPage) bool { return p.Included }) {
		return
	}
	for i := range pages {
		if pages[i].Mode == "auto" {
			pages[i].Included = true
			pages[i].Decision = pageDecision{Reason: "empty_selection_fallback", Confidence: "possible"}
			return
		}
	}
}

// pageEditorAuth authorizes an editor for a published version's page notices
// without loading its manifest.
func (s *Service) pageEditorAuth(ctx context.Context, actor access.Actor, t versions.Target) (*mediastore.RegisteredKind, contentref.ContentRef, error) {
	v, err := s.one(ctx, t)
	if err != nil {
		return nil, contentref.ContentRef{}, err
	}
	k, err := s.published(v)
	if err != nil {
		return nil, contentref.ContentRef{}, err
	}
	res, err := s.decide(ctx, actor, v.Kind, []versions.Target{t})
	if err != nil {
		return nil, contentref.ContentRef{}, err
	}
	if !res[t].Editor {
		return nil, contentref.ContentRef{}, ErrForbidden
	}
	ref, err := s.ref(k.Name, t)
	if err != nil {
		return nil, contentref.ContentRef{}, err
	}
	return k, ref, nil
}

// noticePageReason names an automatic removal for editors.
var noticePageReason = map[string]string{"blank": "blank", "duplicate": "duplicate", "covered_by_joined_page": "spread"}

// noticesOf derives the version's notices from its current selection; a
// changed selection is a new notice, so a dismissal never hides it. starts
// labels a removed page still named as a chapter's start, by file path.
func noticesOf(k *mediastore.RegisteredKind, m *mediastore.Manifest, starts map[string]int) []versions.PageNotice {
	sel := selectionOf(k, m)
	var out []versions.PageNotice
	var removed []versions.NoticePage
	var paths []string
	for _, p := range sel.Pages {
		if reason := noticePageReason[p.Decision.Reason]; reason != "" && !p.Included && p.Mode == "auto" {
			removed = append(removed, versions.NoticePage{ID: p.ID, SourceName: p.SourceName, Reason: reason})
			paths = append(paths, p.Path)
		}
	}
	if len(removed) > 0 {
		id := "removed-" + revisionOfInput(removed)[:16]
		for i := range removed {
			removed[i].Chapter = starts[paths[i]]
		}
		out = append(out, versions.PageNotice{ID: id, Kind: "removed", Pages: removed})
	}
	archives := map[string][]versions.NoticePage{}
	var order []string
	for _, p := range sel.Pages {
		if p.ArchiveSHA == "" || p.UploadIndex == 0 || p.SourceIndex == 0 {
			continue
		}
		if _, ok := archives[p.ArchiveSHA]; !ok {
			order = append(order, p.ArchiveSHA)
		}
		archives[p.ArchiveSHA] = append(archives[p.ArchiveSHA], versions.NoticePage{ID: p.ID, SourceName: p.SourceName, From: p.UploadIndex, To: p.SourceIndex})
	}
	for _, sha := range order {
		pages := archives[sha]
		if !slices.ContainsFunc(pages, func(p versions.NoticePage) bool { return p.From != p.To }) {
			continue
		}
		slices.SortFunc(pages, func(a, b versions.NoticePage) int { return a.To - b.To })
		out = append(out, versions.PageNotice{ID: "reordered-" + revisionOfInput(pages)[:16], Kind: "reordered", Pages: pages})
	}
	return out
}

// PageNotices returns a version's undismissed notices to its editors only.
func (s *Service) PageNotices(ctx context.Context, actor access.Actor, t versions.Target) (versions.PageNotices, error) {
	k, ref, err := s.pageEditorAuth(ctx, actor, t)
	if err != nil {
		return versions.PageNotices{}, err
	}
	m, _, err := s.m.Manifests.Get(ctx, ref)
	if errors.Is(err, mediastore.ErrNotFound) {
		// A new, authorized version has no manifest until its first upload.
		return versions.PageNotices{Notices: []versions.PageNotice{}}, nil
	}
	if err != nil {
		return versions.PageNotices{}, err
	}
	return s.pageNoticesFor(ctx, actor, k, ref, t, m)
}

func (s *Service) pageNoticesFor(ctx context.Context, actor access.Actor, k *mediastore.RegisteredKind, ref contentref.ContentRef, t versions.Target, m *mediastore.Manifest) (versions.PageNotices, error) {
	dismissed, err := s.dismissedNotices(ctx, t)
	if err != nil {
		return versions.PageNotices{}, err
	}
	segments, err := s.segments(ctx, s.o.Pool, []string{t.Version})
	if err != nil {
		return versions.PageNotices{}, err
	}
	starts := make(map[string]int, len(segments[t.Version]))
	for _, g := range segments[t.Version] {
		starts[g.StartPage] = g.Position + 1
	}
	out := versions.PageNotices{Notices: []versions.PageNotice{}}
	for _, n := range noticesOf(k, m, starts) {
		if !dismissed[n.ID] {
			out.Notices = append(out.Notices, n)
		}
	}
	if len(out.Notices) == 0 || s.m.Reader == nil {
		return out, nil
	}
	byPath := map[string]string{}
	for _, f := range sourcePages(k, m) {
		byPath[f.Path] = pageID(k, f)
	}
	previews := map[string]string{}
	for offset := 0; ; {
		read, e := s.m.Reader.Read(ctx, ref, actor, media.ReadOptions{Editor: true, Offset: offset, Limit: 200})
		if e != nil {
			return versions.PageNotices{}, e
		}
		if read.Cookie != nil {
			out.Cookie = read.Cookie
		}
		for _, f := range read.Files {
			if id, ok := byPath[f.Path]; ok && f.EditorURL != "" {
				previews[id] = f.EditorURL
			}
			if id, ok := byPath[f.From]; ok && strings.HasPrefix(f.Type, "image/") && previews[id] == "" {
				previews[id] = f.URL
			}
		}
		// Read includes all metadata; only its effective Limit gets URLs.
		if read.Limit <= 0 || read.Limit >= read.Total-offset || len(read.Files) == 0 {
			break
		}
		offset += read.Limit
	}
	for i := range out.Notices {
		for j := range out.Notices[i].Pages {
			out.Notices[i].Pages[j].PreviewURL = previews[out.Notices[i].Pages[j].ID]
		}
	}
	return out, nil
}

// DismissPageNotice hides a current notice; dismissing again is a no-op.
func (s *Service) DismissPageNotice(ctx context.Context, actor access.Actor, t versions.Target, id string) error {
	k, ref, err := s.pageEditorAuth(ctx, actor, t)
	if err != nil {
		return err
	}
	m, _, err := s.m.Manifests.Get(ctx, ref)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(noticesOf(k, m, nil), func(n versions.PageNotice) bool { return n.ID == id }) {
		return ErrNotFound
	}
	return s.dismissNotice(ctx, t, id)
}

// RestorePageNotice puts a removed notice's pages back where they were (an
// excluded source keeps its place) and clears the notice. The manifest
// records when, not who: media stores no account id for erasure to find.
// The notice is read under the lock; a retried restore that already
// succeeded, its notice gone and recorded as cleared, answers the notices.
func (s *Service) RestorePageNotice(ctx context.Context, actor access.Actor, t versions.Target, id string) (versions.PageNotices, error) {
	k, ref, err := s.pageEditorAuth(ctx, actor, t)
	if err != nil {
		return versions.PageNotices{}, err
	}
	unlock, err := s.lockSource(ctx, t)
	if err != nil {
		return versions.PageNotices{}, err
	}
	defer unlock()
	m, _, err := s.m.Manifests.Get(ctx, ref)
	if err != nil {
		return versions.PageNotices{}, err
	}
	notices := noticesOf(k, m, nil)
	i := slices.IndexFunc(notices, func(n versions.PageNotice) bool { return n.ID == id })
	if i < 0 {
		dismissed, err := s.dismissedNotices(ctx, t)
		if err != nil {
			return versions.PageNotices{}, err
		}
		if dismissed[id] {
			return s.pageNoticesFor(ctx, actor, k, ref, t, m)
		}
		return versions.PageNotices{}, ErrNotFound
	}
	if notices[i].Kind != "removed" {
		return versions.PageNotices{}, fmt.Errorf("%w: only removed pages can be restored", ErrInvalid)
	}
	restore := make(map[string]bool, len(notices[i].Pages))
	for _, p := range notices[i].Pages {
		restore[p.ID] = true
	}
	m = m.Clone()
	for i, f := range m.Files {
		if !k.IsPageUpload(f) || f.Unattached || !restore[pageID(k, f)] {
			continue
		}
		meta := pageMeta(f)
		meta.Mode = "include"
		meta.OverrideAt = s.o.Now().UTC().Format(time.RFC3339Nano)
		meta.Name = pageName(k, f) // the commit refuses a name that is not clean
		writePageMeta(&m.Files[i], meta)
	}
	persistPageSelection(k, m)
	var ops []media.Op
	for _, f := range m.Files {
		if !k.IsPageUpload(f) || f.Unattached || !restore[pageID(k, f)] {
			continue
		}
		blob := f.Blob
		if f.Staged != "" {
			blob = f.Staged
		}
		ops = append(ops, media.Op{Op: media.OpPut, Path: f.Path, Blob: blob, Edit: f.Edit, Meta: f.Meta, SourceName: pageMeta(f).SourceName})
	}
	if len(ops) > 0 {
		m, err = s.m.Uploads.Commit(ctx, system, ref, uuidv7.NewString(), ops)
		if err != nil {
			return versions.PageNotices{}, err
		}
	}
	if err = s.dismissNotice(ctx, t, id); err != nil {
		return versions.PageNotices{}, err
	}
	return s.pageNoticesFor(ctx, actor, k, ref, t, m)
}

func (s *Service) dismissedNotices(ctx context.Context, t versions.Target) (map[string]bool, error) {
	rows, err := s.o.Pool.Query(ctx, `SELECT notice_id FROM `+pgxIdent(s.o.Schema, "content_page_notice_dismissals")+` WHERE tenant_id=$1 AND version_id=$2`, s.o.Tenant, t.Version)
	if err != nil {
		return nil, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	out := make(map[string]bool, len(ids))
	for _, id := range ids {
		out[id] = true
	}
	return out, err
}

func (s *Service) dismissNotice(ctx context.Context, t versions.Target, id string) error {
	_, err := s.o.Pool.Exec(ctx, `INSERT INTO `+pgxIdent(s.o.Schema, "content_page_notice_dismissals")+` (tenant_id,version_id,notice_id) VALUES($1,$2,$3) ON CONFLICT DO NOTHING`, s.o.Tenant, t.Version, id)
	return err
}

func persistPageSelection(k *mediastore.RegisteredKind, m *mediastore.Manifest) bool {
	r := selectionOf(k, m)
	byPath := make(map[string]selectedPage, len(r.Pages))
	for _, p := range r.Pages {
		byPath[p.Path] = p
	}
	changed := false
	for i, f := range m.Files {
		if p, ok := byPath[f.Path]; ok {
			meta := pageMeta(f)
			if meta.Included != nil && *meta.Included == p.Included && meta.Decision != nil && reflect.DeepEqual(*meta.Decision, p.Decision) {
				continue
			}
			meta.Included = &p.Included
			meta.Decision = &p.Decision
			writePageMeta(&m.Files[i], meta)
			changed = true
		}
	}
	return changed
}

// preparePageSelection allocates display names and persists the derived page
// selection for page uploads. It returns changed == false when the manifest
// already reflects the computed names and selection.
func (s *Service) preparePageSelection(ctx context.Context, k *mediastore.RegisteredKind, t versions.Target) (bool, error) {
	unlock, err := s.lockSource(ctx, t)
	if err != nil {
		return false, err
	}
	defer unlock()
	ref, err := s.ref(k.Name, t)
	if err != nil {
		return false, err
	}
	changed := false
	_, err = s.m.Manifests.EditExisting(ctx, ref, func(m *mediastore.Manifest) error {
		taken := map[string]bool{}
		for _, f := range sourcePages(k, m) {
			if name := pageMeta(f).Name; name != "" {
				taken[name] = true
			}
		}
		mutated := false
		for i, f := range m.Files {
			if !k.IsPageUpload(f) || f.Unattached {
				continue
			}
			meta := pageMeta(f)
			if meta.Name != "" {
				continue
			}
			name, span, flags := plannedPageName(path.Base(f.Path), taken)
			meta.Name = name
			meta.Span = span
			meta.Flags = append(meta.Flags, flags...)
			writePageMeta(&m.Files[i], meta)
			mutated = true
		}
		if persistPageSelection(k, m) {
			mutated = true
		}
		if !mutated {
			return mediastore.ErrUnchanged
		}
		changed = true
		return nil
	})
	return changed, err
}

// plannedPageName keeps the source filename independently of order and hash
// identity. Printed ranges remain metadata for joined-page detection.
func plannedPageName(source string, taken map[string]bool) (string, *versions.PageSpan, []string) {
	stem := mediastore.CleanName(strings.TrimSuffix(path.Base(source), path.Ext(source)))
	name := mediastore.UniquePageName(stem, taken)
	_, from, to, numeric := mediastore.CanonicalPageName(source)
	var span *versions.PageSpan
	if numeric {
		span = &versions.PageSpan{From: from, To: to}
	}
	var flags []string
	if !numeric {
		flags = append(flags, "unusual_source_name")
	}
	if name != stem {
		flags = append(flags, "duplicate_source_name")
	}
	return name, span, flags
}

// revisionOfInput is separate from signed URLs, whose expiry must not create
// optimistic edit conflicts.
func revisionOfInput(v any) string {
	b, _ := json.Marshal(v)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
