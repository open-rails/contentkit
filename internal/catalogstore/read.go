package catalogstore

import (
	"context"
	"encoding/json"
	"slices"
	"time"

	"github.com/open-rails/contentkit/access"
	catalog "github.com/open-rails/contentkit/catalog"
	"github.com/open-rails/contentkit/contentref"
	"github.com/open-rails/contentkit/contenturl"
	"github.com/open-rails/contentkit/entities"
	entitystore "github.com/open-rails/contentkit/internal/entitystore"
	"github.com/open-rails/contentkit/internal/resolve"
	urlstore "github.com/open-rails/contentkit/internal/urlstore"
	"github.com/open-rails/contentkit/kinds"
	"github.com/open-rails/contentkit/media/versions"
)

// Contents reads content items as v sees them (spec §4): an item the viewer
// may not see, or that does not exist, is nil. Text is in the viewer's
// language, else the site's first language, else the first it has. Editors
// also get every language's text and every version.
func (s *Store) Contents(ctx context.Context, v *Viewer, ids []string) ([]*catalog.Content, error) {
	return s.contents(ctx, v, ids, "")
}

// Content reads a single content item directly for o (without an HTTP request).
// When meta is true, body inline-image URL signing and viewer standing lookups
// are skipped for lightweight SSR metadata reads.
func (s *Store) Content(ctx context.Context, o catalog.ViewerOptions, id, preferVersion string, meta bool) (*catalog.Content, error) {
	v, err := s.directViewer(ctx, o)
	if err != nil {
		return nil, err
	}
	v.prefer = preferVersion
	v.meta = meta
	got, err := s.Contents(ctx, v, []string{id})
	if err != nil {
		return nil, err
	}
	if got[0] == nil {
		return nil, ErrNotFound
	}
	if !meta {
		if err := s.fillStanding(ctx, v.actor, got); err != nil {
			return nil, err
		}
	}
	return got[0], nil
}

// contents is Contents; a non-empty vid limits the items' versions to those
// with that ID or version code.
func (s *Store) contents(ctx context.Context, v *Viewer, ids []string, vid string) ([]*catalog.Content, error) {
	if v.management {
		ctx = resolve.WithEditorRead(ctx)
	}
	out := make([]*catalog.Content, len(ids))
	views, err := v.decide(ctx, ids, true)
	if err != nil {
		return nil, err
	}
	var visible []string
	for _, id := range ids {
		if iv := views[id]; iv != nil && iv.visible && !slices.Contains(visible, id) {
			visible = append(visible, id)
		}
	}
	if len(visible) == 0 {
		return out, nil
	}
	items, err := s.readItems(ctx, visible)
	if err != nil {
		return nil, err
	}
	anyEditor, anyReader := false, false
	for _, id := range visible {
		if views[id].editor {
			anyEditor = true
		} else {
			anyReader = true
		}
	}
	reader := map[string][]catalog.Segment{}
	versions, err := s.readVersions(ctx, visible, vid, reader, anyEditor, anyReader)
	if err != nil {
		return nil, err
	}
	if vid != "" {
		// A specific edition must not inherit another edition's permission to
		// disclose the body or locked metadata through the aggregate verdict.
		for id, iv := range views {
			selected := *iv
			selected.versions = slices.DeleteFunc(slices.Clone(iv.versions), func(row facetRow) bool {
				return versions[row.versionID] == nil
			})
			selected.visible = iv.visible && len(selected.versions) > 0
			views[id] = &selected
		}
		visible = slices.DeleteFunc(visible, func(id string) bool { return !views[id].visible })
		if len(visible) == 0 {
			return out, nil
		}
	}
	creators, err := s.readCreators(ctx, visible)
	if err != nil {
		return nil, err
	}
	links, err := s.links(ctx, items)
	if err != nil {
		return nil, err
	}
	var entityIDs []string
	for _, id := range visible {
		for _, r := range views[id].versions {
			for _, g := range r.entityIDs {
				if !slices.Contains(entityIDs, g) {
					entityIDs = append(entityIDs, g)
				}
			}
		}
	}
	built := map[string]*catalog.Content{}
	for _, id := range visible {
		iv, it := views[id], items[id]
		if it == nil {
			continue
		}
		c := &catalog.Content{ID: id, Kind: it.kind, State: it.state, Comments: it.comments, PublishAt: it.publishAt, PublishedAt: it.publishedAt,
			Access: it.access, Restrictions: it.restrictions, Attributes: map[string]any{}, ChannelID: it.ownerEntity, Creators: orEmpty(creators[id]),
			Entities: []catalog.EntitySummary{}, Versions: []catalog.Version{}, Editor: iv.editor, Revision: it.revision, CreatedAt: it.createdAt,
			UpdatedAt: it.updatedAt, DeletedAt: it.deletedAt}
		c.Live = v.itemLive(iv)
		c.Decision = bundle(iv)
		if l, ok := links[id]; ok {
			page := urlstore.Prefix(s.cfg.Languages, v.language)
			c.Code, c.Slug, c.Slugs = string(l.Code), l.SlugFor(page), l.Slugs
			if route := s.cfg.Kinds[it.kind].Route; route != "" {
				c.Path = urlstore.Path(s.cfg.Languages, page, route, l.Code, c.Slug)
			}
		}
		for _, r := range iv.versions {
			ver, ok := versions[r.versionID]
			if !ok {
				continue
			}
			out := *ver
			out.Live = v.live(r) && !r.deleted && !r.contentDeleted
			out.Decision = iv.decisions[r.versionID]
			s.resolveVersionText(it.kind, &out, v.language)
			if !out.Decision.Allowed && !iv.editor {
				out.Body = ""
			}
			if !iv.editor {
				out.Text, out.Access, out.Revision = nil, nil, 0
				if out.State != "deleted" && !(v.management && iv.readRestricted) { // no reader is served a deleted one
					out.State = ""
				}
				out.Publication = nil
				out.Segments = append([]catalog.Segment{}, reader[out.ID]...)
				for i := range out.Segments {
					out.Segments[i].StartPage = ""
				}
			}
			out.Segments = released(out.Segments)
			s.lockVersion(it.kind, &out)
			c.Versions = append(c.Versions, out)
		}
		// An edition asked for discloses the item's attributes by its own
		// verdict, never a sibling's.
		disclose := c.Decision
		if selected, asked := pickVersion(c.Versions, v.language, v.prefer, iv.editor || iv.readRestricted); selected != nil {
			c.SelectedVersionID = selected.ID
			c.Title, c.Description, c.Body, c.Language = selected.Title, selected.Description, selected.Body, selected.Language
			c.OriginalTitle, c.OriginalLanguage = selected.OriginalTitle, selected.OriginalLanguage
			c.Decision = selected.Decision
			if asked {
				disclose = bundle(&itemView{editor: iv.editor, versions: slices.DeleteFunc(slices.Clone(iv.versions), func(r facetRow) bool { return r.versionID != selected.ID }), decisions: iv.decisions})
			}
		}
		if s.shows(it.kind, disclose, kinds.ShowAttributes) {
			c.Attributes = it.attributes
		}
		if s.shows(it.kind, disclose, kinds.ShowViews) {
			c.Views = it.views
		}
		built[id] = c
	}
	if err := s.fillCovers(ctx, built); err != nil {
		return nil, err
	}
	names, err := s.entitySummaries(ctx, entityIDs, v.language, v.management && v.staffWrite)
	if err != nil {
		return nil, err
	}
	scopes, err := s.entityScopes(ctx, visible)
	if err != nil {
		return nil, err
	}
	type resolvedReader interface {
		NamedURLsForResolution(ctx context.Context, ref contentref.ContentRef, actor access.Actor, res resolve.Resolution, names []string) (map[string]string, error)
	}
	var resolvedMedia resolvedReader
	if s.media != nil && s.media.Reader != nil {
		resolvedMedia, _ = s.media.Reader.(resolvedReader)
	}
	for id, c := range built {
		iv := views[id]
		// Each edition resolves only its own private image references.
		for i := range c.Versions {
			edition := &c.Versions[i]
			names := imageNames(edition.Body)
			if v.export || v.meta || len(names) == 0 || s.media == nil || s.media.Reader == nil {
				continue
			}
			ref, err := s.media.Registry.Ref(c.Kind, edition.ID)
			if err != nil {
				return nil, err
			}
			var urls map[string]string
			if resolvedMedia != nil {
				res := resolve.Resolution{
					Ref:            ref,
					Visible:        true,
					Accessible:     edition.Decision.Allowed,
					Editor:         iv.editor,
					ReadRestricted: iv.readRestricted,
				}
				urls, err = resolvedMedia.NamedURLsForResolution(ctx, ref, v.actor, res, names)
			} else {
				urls, err = s.media.Reader.NamedURLs(ctx, ref, v.actor, names)
			}
			if err != nil {
				s.log.WarnContext(ctx, "catalog: edition body image URLs unavailable", "content", id, "version", edition.ID, "err", err)
				continue
			}
			edition.Images = urls
			edition.Body = resolveBody(edition.Body, urls)
			if edition.ID == c.SelectedVersionID {
				c.Images = urls
				c.Body = edition.Body
			}
		}
		if s.shows(c.Kind, c.Decision, kinds.ShowEntities) {
			c.Entities = scopedEntities(scopes[entityScope{content: id}], names)
		}
		for i := range c.Versions {
			ver := &c.Versions[i]
			ver.Entities = []catalog.EntitySummary{}
			if s.shows(c.Kind, ver.Decision, kinds.ShowEntities) {
				ver.Entities = scopedEntities(scopes[entityScope{content: id, version: ver.ID}], names)
			}
		}
	}
	if err := s.fillOwners(ctx, v.language, built); err != nil {
		return nil, err
	}
	if !v.management || !v.staffWrite {
		if err := s.redactInternalEntities(ctx, built); err != nil {
			return nil, err
		}
	}
	for i, id := range ids {
		out[i] = built[id]
	}
	return out, nil
}

// itemLive reports whether any of an item's visible versions is live.
func (v *Viewer) itemLive(iv *itemView) bool {
	return slices.ContainsFunc(iv.versions, func(r facetRow) bool { return v.live(r) && !r.deleted && !r.contentDeleted })
}

// fillOwners attaches the items' owner entities' cards, avatars and covers
// resolved, in one call.
func (s *Store) fillOwners(ctx context.Context, language string, built map[string]*catalog.Content) error {
	if s.channels == nil {
		return nil
	}
	var ids []string
	for _, c := range built {
		if c.ChannelID != "" && !slices.Contains(ids, c.ChannelID) {
			ids = append(ids, c.ChannelID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	cards, err := s.channels.Cards(ctx, ids, language)
	if err != nil {
		return err
	}
	for _, c := range built {
		for i := range cards {
			if string(cards[i].ID) == c.ChannelID {
				c.Channel = &cards[i]
			}
		}
	}
	return nil
}

// shows reports whether a viewer decided d sees property p of content of
// kind: all of what they open, of the rest what the kind's locked view shows.
func (s *Store) shows(kind string, d catalog.Decision, p string) bool {
	return d.Allowed || s.cfg.Kinds[kind].LockedView().Shows(p)
}

// lockVersion withholds from a version its viewer does not open what its
// kind's locked view hides.
func (s *Store) lockVersion(kind string, v *catalog.Version) {
	if !s.shows(kind, v.Decision, kinds.ShowCover) {
		v.Cover = nil
	}
	if !s.shows(kind, v.Decision, kinds.ShowDescription) {
		v.Description = ""
	}
	if !s.shows(kind, v.Decision, kinds.ShowAttributes) {
		v.Attributes = map[string]any{}
	}
	if !s.shows(kind, v.Decision, kinds.ShowLength) {
		v.Pages, v.DurationMS, v.Segments = nil, nil, []catalog.Segment{}
	}
}

// fillCovers resolves every version's cover in one call; a content's is its
// selected edition's.
func (s *Store) fillCovers(ctx context.Context, built map[string]*catalog.Content) error {
	var asked []versions.CoverOf
	var at []*catalog.Version
	for id, c := range built {
		for i := range c.Versions {
			if v := &c.Versions[i]; v.Cover != nil {
				asked, at = append(asked, versions.CoverOf{Kind: c.Kind, ID: id, Version: v.ID, Image: v.Cover.Image, CoverKnown: true}), append(at, v)
			}
		}
	}
	if len(asked) > 0 && s.media != nil {
		got, err := s.media.Versions.Covers(ctx, asked)
		if err != nil {
			return err
		}
		for i, v := range at {
			v.Cover.Renditions, v.Cover.URL = got[i], coverURL(got[i])
			if len(got[i]) == 0 && v.Cover.Image == "" {
				v.Cover = nil
			}
		}
	}
	for _, c := range built {
		i := slices.IndexFunc(c.Versions, func(v catalog.Version) bool { return v.ID == c.SelectedVersionID })
		if i >= 0 && c.Versions[i].Cover != nil {
			cover := *c.Versions[i].Cover
			c.Cover = &cover
		}
	}
	return nil
}

// bundle is the viewer's access to an item's body: allowed when they edit it
// or open any of its versions, else its first version's paywall.
func bundle(iv *itemView) catalog.Decision {
	if iv.editor {
		return catalog.Decision{Allowed: true}
	}
	for _, r := range iv.versions {
		if iv.decisions[r.versionID].Allowed {
			return catalog.Decision{Allowed: true}
		}
	}
	if len(iv.versions) == 0 {
		return catalog.Decision{}
	}
	return iv.decisions[iv.versions[0].versionID]
}

func compare(a, b string) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// released projects durable completion. Chapters release independently; the
// clock never grants access while their storage publication is unfinished.
func released(ss []catalog.Segment) []catalog.Segment {
	out := make([]catalog.Segment, len(ss))
	for i, sg := range ss {
		sg.Released = sg.ReleasedAt != nil
		out[i] = sg
	}
	return out
}

type itemRow struct {
	kind, state, ownerEntity          string
	comments                          string
	access                            access.Rule
	restrictions                      []string
	attributes                        map[string]any
	publishAt, publishedAt, deletedAt *time.Time
	createdAt, updatedAt              *time.Time
	revision                          int64
	views                             *int64
}

func (s *Store) readItems(ctx context.Context, ids []string) (map[string]*itemRow, error) {
	rows, err := s.reader(ctx).Query(ctx, `SELECT c.id, c.kind, c.state, coalesce(c.owner_entity_id, ''),
 c.access, c.restrictions, c.attributes, c.publish_at, c.published_at, c.deleted_at, c.created_at, c.updated_at,
 c.revision, c.comments, vc.legacy_views + vc.measured_views
 FROM `+s.t.items+` c LEFT JOIN `+s.t.views+` vc ON vc.tenant_id = c.tenant_id AND vc.content_id = c.id
 WHERE c.tenant_id = $1 AND c.id = ANY($2)`, s.tenant, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]*itemRow{}
	for rows.Next() {
		var id string
		var r itemRow
		var access, attrs []byte
		if err := rows.Scan(&id, &r.kind, &r.state, &r.ownerEntity, &access, &r.restrictions,
			&attrs, &r.publishAt, &r.publishedAt, &r.deletedAt, &r.createdAt, &r.updatedAt, &r.revision, &r.comments, &r.views); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(access, &r.access); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(attrs, &r.attributes); err != nil {
			return nil, err
		}
		out[id] = &r
	}
	return out, rows.Err()
}

func (s *Store) readCreators(ctx context.Context, ids []string) (map[string][]catalog.Creator, error) {
	rows, err := s.reader(ctx).Query(ctx, `SELECT content_id, user_id, role, position FROM `+s.t.creators+`
 WHERE tenant_id = $1 AND content_id = ANY($2) ORDER BY content_id, position, user_id`, s.tenant, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]catalog.Creator{}
	for rows.Next() {
		var id string
		var c catalog.Creator
		if err := rows.Scan(&id, &c.UserID, &c.Role, &c.Position); err != nil {
			return nil, err
		}
		out[id] = append(out[id], c)
	}
	return out, rows.Err()
}

// readVersions reads every version of the items with its text and segments,
// or with a non-empty vid only those with that ID or version code.
// reader receives each released version's released chapters, independent
// of the author's pending chapter markers; it never leaves the store
// directly. Their page spans are the reader plan's.
func (s *Store) readVersions(ctx context.Context, ids []string, vid string, reader map[string][]catalog.Segment, includeEditor, includeReader bool) (map[string]*catalog.Version, error) {
	pubCol := "NULL::jsonb"
	if includeEditor {
		pubCol = `CASE WHEN v.released THEN jsonb_build_object('id','','state','completed','scheduled_at',v.published_at,'completed_at',v.published_at)
      WHEN v.state='published' THEN jsonb_build_object('id','','state','pending','scheduled_at',
        greatest(coalesce(v.publish_at,v.updated_at),coalesce((SELECT c.publish_at FROM ` + s.t.items + ` c WHERE c.tenant_id=v.tenant_id AND c.id=v.content_id),v.updated_at))) END`
	}
	readerSegCol := "NULL::jsonb"
	if includeReader {
		readerSegCol = `(SELECT jsonb_agg(jsonb_build_object('id',g.id,'position',g.position,'title',g.title,'start',coalesce(g.start_index,0),'end',coalesce(g.end_index,0),
   'release_at',g.release_at,'released_at',g.released_at) ORDER BY g.position)
  FROM ` + s.t.segments + ` g WHERE g.tenant_id=v.tenant_id AND g.version_id=v.id AND g.released_at IS NOT NULL AND v.released)`
	}
	q := `SELECT id, code, revision, position, languages, traits, label, state, publish_at, published_at, access, attributes,
 pages, duration_ms, width, height, has_audio, ordinal, coalesce(cover->>'image', ''),coalesce(original_title,''),coalesce(original_language,''),
 ` + pubCol + `,
 ` + readerSegCol + `
 FROM ` + s.t.versions + ` v WHERE tenant_id = $1 AND content_id = ANY($2)`
	args := []any{s.tenant, ids}
	if vid != "" {
		code, _ := urlstore.ParseVersionCode(vid)
		q += ` AND (id = $3 OR code = $4)`
		args = append(args, vid, string(code))
	}
	rows, err := s.reader(ctx).Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	out := map[string]*catalog.Version{}
	var vids []string
	for rows.Next() {
		v := &catalog.Version{Segments: []catalog.Segment{}, Cover: &catalog.Cover{}}
		var access, attrs, publication, readerSegments []byte
		if err := rows.Scan(&v.ID, &v.Code, &v.Revision, &v.Position, &v.Languages, &v.Traits, &v.Label, &v.State, &v.PublishAt, &v.PublishedAt, &access, &attrs,
			&v.Pages, &v.DurationMS, &v.Width, &v.Height, &v.HasAudio, &v.Ordinal, &v.Cover.Image, &v.OriginalTitle, &v.OriginalLanguage, &publication, &readerSegments); err != nil {
			rows.Close()
			return nil, err
		}
		if access != nil {
			if err := json.Unmarshal(access, &v.Access); err != nil {
				rows.Close()
				return nil, err
			}
		}
		if publication != nil {
			if err := json.Unmarshal(publication, &v.Publication); err != nil {
				rows.Close()
				return nil, err
			}
		}
		if readerSegments != nil {
			var segments []catalog.Segment
			if err := json.Unmarshal(readerSegments, &segments); err != nil {
				rows.Close()
				return nil, err
			}
			reader[v.ID] = segments
		}
		if err := json.Unmarshal(attrs, &v.Attributes); err != nil {
			rows.Close()
			return nil, err
		}
		out[v.ID] = v
		vids = append(vids, v.ID)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows, err = s.reader(ctx).Query(ctx, `SELECT version_id, language, title, description,slug,body,sort_key,aliases FROM `+s.t.versionText+` WHERE tenant_id = $1 AND version_id = ANY($2)`, s.tenant, vids)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var vid, l string
		var t catalog.VersionText
		if err := rows.Scan(&vid, &l, &t.Title, &t.Description, &t.Slug, &t.Body, &t.SortKey, &t.Aliases); err != nil {
			rows.Close()
			return nil, err
		}
		v := out[vid]
		if v.Text == nil {
			v.Text = map[string]catalog.VersionText{}
		}
		v.Text[l] = t
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if !includeEditor {
		return out, nil
	}
	rows, err = s.reader(ctx).Query(ctx, `SELECT version_id, id, position, title, coalesce(start_index, 0), coalesce(end_index, 0), release_at, coalesce(start_page, ''), released_at FROM `+s.t.segments+`
 WHERE tenant_id = $1 AND version_id = ANY($2) ORDER BY version_id, position`, s.tenant, vids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var vid string
		var sg catalog.Segment
		if err := rows.Scan(&vid, &sg.ID, &sg.Position, &sg.Title, &sg.Start, &sg.End, &sg.ReleaseAt, &sg.StartPage, &sg.ReleasedAt); err != nil {
			return nil, err
		}
		out[vid].Segments = append(out[vid].Segments, sg)
	}
	return out, rows.Err()
}

// links are the items' content codes and slugs.
func (s *Store) links(ctx context.Context, items map[string]*itemRow) (map[string]contenturl.Link, error) {
	var kinds, ids []string
	for id, it := range items {
		kinds, ids = append(kinds, it.kind), append(ids, id)
	}
	rows, err := s.reader(ctx).Query(ctx, `SELECT c.content_id, c.code, c.slug, c.slugs FROM `+s.qs+`.content_codes c
 JOIN unnest($2::text[], $3::text[]) AS r(kind, id) ON c.content_kind = r.kind AND c.content_id = r.id WHERE c.tenant_id = $1`, s.tenant, kinds, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]contenturl.Link{}
	for rows.Next() {
		var id, code string
		var l contenturl.Link
		var slugs []byte
		if err := rows.Scan(&id, &code, &l.Slug, &slugs); err != nil {
			return nil, err
		}
		l.Code = contenturl.Code(code)
		if err := json.Unmarshal(slugs, &l.Slugs); err != nil {
			return nil, err
		}
		out[id] = l
	}
	return out, rows.Err()
}

// groupSummaries names the active entities among ids in language, with their
// pages' paths, as entity cards do.
func (s *Store) entitySummaries(ctx context.Context, ids []string, language string, management bool) (map[string]catalog.EntitySummary, error) {
	out := map[string]catalog.EntitySummary{}
	if len(ids) == 0 || s.entities == nil {
		return out, nil
	}
	gids := make([]entities.EntityID, len(ids))
	for i, id := range ids {
		gids[i] = entities.EntityID(id)
	}
	cards, err := s.entities.Cards(ctx, gids, entitystore.CardOptions{Language: language, IncludeInternal: management, NamesOnly: true})
	if err != nil {
		return nil, err
	}
	for _, g := range cards {
		out[string(g.ID)] = catalog.EntitySummary{ID: string(g.ID), Kind: g.Kind, Slug: g.Slug, Name: g.Name, Code: g.Code, Path: g.Path}
	}
	return out, nil
}
