package discoverystore

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/authkit/auth"

	"github.com/open-rails/contentkit/access"
	"github.com/open-rails/contentkit/contentref"
	discovery "github.com/open-rails/contentkit/discovery"
	entitlement "github.com/open-rails/contentkit/internal/entitlement"
	"github.com/open-rails/contentkit/internal/readingstore"
	"github.com/open-rails/contentkit/internal/resolve"
	"github.com/open-rails/contentkit/internal/subject"
)

// History statuses of /me/history.
const (
	historySeen       = "seen"
	historyInProgress = "in_progress"
	historyCompleted  = "completed"
)

// Completion and progress thresholds for synchronous reading_state bookmarks.
const (
	goodFraction     = 0.3
	completeFraction = 0.9
)

// historyStatus is the reading_state predicate (alias r) of a status.
func historyStatus(status string) (string, error) {
	switch status {
	case "", historySeen:
		return "true", nil
	case historyInProgress:
		return "r.best_outcome < " + strconv.Itoa(int(readingstore.OutcomeComplete)), nil
	case historyCompleted:
		return "r.best_outcome = " + strconv.Itoa(int(readingstore.OutcomeComplete)), nil
	}
	return "", fmt.Errorf("%w: status %q is seen, in_progress or completed", ErrInvalid, status)
}

// reads is subject's reads of status over reading_state r.
func (s *Service) reads(who uuid.UUID, status string) (string, pgx.NamedArgs, error) {
	pred, err := historyStatus(status)
	if err != nil {
		return "", nil, err
	}
	return "r.app_id = @h_app AND r.subject = @h_subject AND r.last_seen_at IS NOT NULL AND " + pred, pgx.NamedArgs{"h_app": s.app(), "h_subject": who}, nil
}

// History pages the contents the signed-in reader opened, most recent
// first, by cursor or numbered page. Only what the reader's listing shows
// (current domain, publication, preferences and access) takes a place, so
// pages are full and agree with the summary's total.
func (s *Service) History(ctx context.Context, o discovery.HistoryOptions) (discovery.ContentPage, error) {
	ctx = entitlement.WithMemo(ctx)
	empty := discovery.ContentPage{Contents: []discovery.Card{}}
	if !o.Actor.Member() {
		return empty, fmt.Errorf("%w: history belongs to a signed-in reader", ErrInvalid)
	}
	who, ok := subject.Account(o.Actor.AccountID())
	if !ok {
		return empty, nil
	}
	read, readArgs, err := s.reads(who, o.Status)
	if err != nil {
		return empty, err
	}
	limit := pageLimit(o.Limit, 24)
	offset, err := pageOffset(o.Page, limit, o.Cursor, "")
	if err != nil {
		return empty, err
	}
	afterAt, afterID, err := decodeTimeCursor(o.Cursor)
	if err != nil || o.Cursor != "" && (afterAt == nil || uuid.Validate(afterID) != nil) {
		return empty, fmt.Errorf("%w: cursor", ErrInvalid)
	}
	q, err := s.compileKnown(ctx, o.Reader, Filter{Kind: o.Kind})
	if err != nil {
		return empty, err
	}
	args := maps.Clone(q.args)
	maps.Copy(args, readArgs)
	args["h_limit"], args["h_offset"] = limit+1, offset
	after := ""
	if afterAt != nil {
		after = " AND (r.last_seen_at, r.content_id) < (@h_after_at::timestamptz, @h_after_id::uuid)"
		args["h_after_at"], args["h_after_id"] = *afterAt, afterID
	}
	// The reader's reads lead: their recent index ends the scan at the page.
	rows, err := s.o.Pool.Query(ctx, fmt.Sprintf(`SELECT r.content_id::text, r.last_seen_at FROM %s r
 WHERE %s%s AND EXISTS (SELECT 1 FROM %s f WHERE f.content_id = r.content_id::text AND %s)
 ORDER BY r.last_seen_at DESC, r.content_id DESC LIMIT @h_limit OFFSET @h_offset`, s.t.reading, read, after, s.t.facets, q.predicate()), args)
	if err != nil {
		return empty, err
	}
	type seen struct {
		id string
		at time.Time
	}
	got, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (seen, error) {
		var x seen
		err := r.Scan(&x.id, &x.at)
		return x, err
	})
	if err != nil {
		return empty, err
	}
	next := ""
	if len(got) > limit {
		got = got[:limit]
		next = encodeTimeCursor(&got[limit-1].at, got[limit-1].id)
	}
	ids := make([]string, len(got))
	for i, x := range got {
		ids[i] = x.id
	}
	picks, err := s.pickAmong(ctx, q, ids)
	if err != nil {
		return empty, err
	}
	cards, err := s.cards(ctx, q, picks, cardOptions{chips: o.CardEntities})
	if err != nil {
		return empty, err
	}
	out := discovery.ContentPage{Contents: cards, NextCursor: next}
	if o.Summary && o.Cursor == "" {
		sort, err := s.parseSort(ctx, discovery.SortNewest, Filter{Kind: o.Kind})
		if err != nil {
			return empty, err
		}
		selection := func(selected *sel) *sel {
			// Per facet: probe reading_state's primary key in its own type.
			return selected.with(fmt.Sprintf(`EXISTS (SELECT 1 FROM %s r WHERE %s AND r.content_id = f.content_id::uuid)`, s.t.reading, read), readArgs)
		}
		out.Summary, err = s.listingSummary(ctx, Filter{Kind: o.Kind}, q, sort, &summaryCandidates{selection: selection})
		if err != nil {
			return empty, err
		}
	}
	return out, nil
}

// ForgetHistory clears the signed-in reader's reading of one content item,
// one kind or everything in PostgreSQL reading_state. Hidden items stay hidden.
func (s *Service) ForgetHistory(ctx context.Context, actor access.Actor, kind, contentID string) error {
	if !actor.Member() {
		return fmt.Errorf("%w: history belongs to a signed-in reader", ErrInvalid)
	}
	who, ok := subject.Account(actor.AccountID())
	if !ok {
		return nil
	}
	if kind != "" {
		if _, ok := s.o.Kinds.Kinds[kind]; !ok {
			return fmt.Errorf("%w: kind %q is not configured", ErrInvalid, kind)
		}
	}
	var ids []uuid.UUID
	if contentID != "" {
		kinds, err := s.kindsOf(ctx, []string{contentID})
		if err != nil {
			return err
		}
		k, ok := kinds[contentID]
		if !ok || (kind != "" && kind != k) {
			return ErrNotFound
		}
		ids = []uuid.UUID{uuid.MustParse(contentID)}
	}
	subjects := []uuid.UUID{who}
	if contentID == "" && kind != "" {
		rows, err := s.o.Pool.Query(ctx, `SELECT r.content_id FROM `+s.t.reading+` r JOIN `+s.t.items+` c ON c.tenant_id = $1 AND c.id = r.content_id::text
 WHERE r.app_id = $2 AND r.subject = ANY($3) AND c.kind = $4`, s.o.Tenant, s.app(), subjects, kind)
		if err != nil {
			return err
		}
		if ids, err = pgx.CollectRows(rows, pgx.RowTo[uuid.UUID]); err != nil {
			return err
		}
		if ids == nil {
			ids = []uuid.UUID{}
		}
	}
	return s.o.Reading.Forget(ctx, subjects, ids)
}

func (s *Service) kindsOf(ctx context.Context, ids []string) (map[string]string, error) {
	rows, err := s.o.Pool.Query(ctx, `SELECT id, kind FROM `+s.t.items+` WHERE tenant_id = $1 AND id = ANY($2)`, s.o.Tenant, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var id, kind string
		if err := rows.Scan(&id, &kind); err != nil {
			return nil, err
		}
		out[id] = kind
	}
	return out, rows.Err()
}

// maxActiveMS bounds one progress report: five active minutes, with slack
// for a report delayed by a hidden tab.
const maxActiveMS = 6 * 60 * 1000

// maxLength bounds a gallery's pages or a video's seconds.
const maxLength = 1 << 20

// maxSurface bounds a surface name.
const maxSurface = 64

// playerOverrunMS is how far a player's timeline may run past the probed
// duration: an audio track a few frames longer.
const playerOverrunMS = 2000

type length struct {
	kind       string
	durationMS int64
}

// lengths are content ids' kinds and their longest live version's duration;
// zero when unknown.
func (s *Service) lengths(ctx context.Context, ids []string) (map[string]length, error) {
	rows, err := s.o.Pool.Query(ctx, `SELECT c.id, c.kind, coalesce(max(v.duration_ms), 0) FROM `+s.t.items+` c
 LEFT JOIN `+s.t.versions+` v ON v.tenant_id = c.tenant_id AND v.content_id = c.id AND v.state <> 'deleted' WHERE c.tenant_id = $1 AND c.id = ANY($2) GROUP BY c.id, c.kind`, s.o.Tenant, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]length{}
	for rows.Next() {
		var id string
		var l length
		if err := rows.Scan(&id, &l.kind, &l.durationMS); err != nil {
			return nil, err
		}
		out[id] = l
	}
	return out, rows.Err()
}

// bookmarkOutcome classifies a synchronous reading bookmark update from event
// type and progress fraction.
func bookmarkOutcome(presentation string, e discovery.ActivityEvent) int16 {
	if e.Type != discovery.ActivityProgress || e.Length == 0 {
		return readingstore.OutcomeNeutral
	}
	if presentation == "player" {
		if float64(e.Furthest) >= float64(e.Length)*completeFraction {
			return readingstore.OutcomeComplete
		}
	} else if e.Furthest >= e.Length {
		return readingstore.OutcomeComplete
	}
	if float64(e.Furthest) >= float64(e.Length)*goodFraction {
		return readingstore.OutcomeGood
	}
	return readingstore.OutcomeNeutral
}

// buildBookmarkUpdate builds a readingstore.StateUpdate from a validated
// ActivityEvent for immediate synchronous PostgreSQL persistence.
func buildBookmarkUpdate(who uuid.UUID, now time.Time, presentation string, e discovery.ActivityEvent) readingstore.StateUpdate {
	utc := now.UTC()
	day := time.Date(utc.Year(), utc.Month(), utc.Day(), 0, 0, 0, 0, time.UTC)
	u := readingstore.StateUpdate{
		Subject:   who,
		ContentID: uuid.MustParse(e.ContentID),
		Day:       day,
		LastSeen:  utc,
		Outcome:   bookmarkOutcome(presentation, e),
	}
	if e.Type == discovery.ActivityProgress {
		u.Furthest = e.Furthest
		if e.Current > 0 {
			pos := e.Current
			u.Position = &pos
		}
	}
	return u
}

// RecordActivity synchronously upserts a signed-in reader's opens and progress
// reports into PostgreSQL reading_state so Continue and History reflect
// progress immediately. Content that does not exist or is invisible is skipped.
func (s *Service) RecordActivity(r *http.Request, actor access.Actor, in discovery.Activity) error {
	if !actor.Member() {
		return auth.ErrForbidden
	}
	if len(in.Events) == 0 || len(in.Events) > discovery.MaxActivityEvents {
		return fmt.Errorf("%w: 1-%d events", ErrInvalid, discovery.MaxActivityEvents)
	}
	who, ok := subject.Account(actor.AccountID())
	if !ok {
		return nil
	}
	ids := make([]string, 0, len(in.Events))
	for _, e := range in.Events {
		if err := contentref.ValidateID(e.ContentID); err != nil {
			return fmt.Errorf("%w: content_id: %w", ErrInvalid, err)
		}
		switch e.Type {
		case discovery.ActivityOpen:
			if e.RequestID != "" && uuid.Validate(e.RequestID) != nil || len(e.Surface) > maxSurface || e.Position > 1<<16-1 {
				return fmt.Errorf("%w: an open's request_id is a UUID, its surface at most %d bytes and its position at most 65535", ErrInvalid, maxSurface)
			}
		case discovery.ActivityProgress:
			if e.ActiveMS > maxActiveMS || e.Length > maxLength || e.Furthest > e.Length || e.Current > e.Length {
				return fmt.Errorf("%w: progress is at most %d active ms since the last report, within its length of at most %d", ErrInvalid, maxActiveMS, maxLength)
			}
		default:
			return fmt.Errorf("%w: type %q is open or progress", ErrInvalid, e.Type)
		}
		ids = append(ids, e.ContentID)
	}
	targets, err := s.lengths(r.Context(), ids)
	if err != nil {
		return err
	}
	refs := make([]contentref.ContentRef, 0, len(targets))
	for id, target := range targets {
		if _, configured := s.o.Kinds.Kinds[target.kind]; configured {
			refs = append(refs, contentref.New(s.o.Tenant, target.kind, id))
		}
	}
	var resolved map[contentref.ContentKey]resolve.Resolution
	if len(refs) > 0 {
		if resolved, err = s.o.Resolver.Resolve(r.Context(), refs, actor); err != nil {
			return err
		}
	}
	now := s.o.Now()
	updates := make([]readingstore.StateUpdate, 0, len(in.Events))
	for _, e := range in.Events {
		target, ok := targets[e.ContentID]
		config, configured := s.o.Kinds.Kinds[target.kind]
		if !ok || !configured {
			continue
		}
		res := resolved[contentref.New(s.o.Tenant, target.kind, e.ContentID).Key()]
		if !res.Visible {
			continue
		}
		if e.Type == discovery.ActivityProgress && !res.Accessible && !res.Editor {
			continue
		}
		if e.Type == discovery.ActivityProgress && config.Presentation == "player" && target.durationMS > 0 {
			// A player's timeline may run up to two seconds past the probed
			// duration (a longer audio track), not further.
			if bound := (target.durationMS + playerOverrunMS + 999) / 1000; int64(max(e.Furthest, e.Current, e.Length)) > bound {
				return fmt.Errorf("%w: progress of %s is past its duration", ErrInvalid, e.ContentID)
			}
		}
		updates = append(updates, buildBookmarkUpdate(who, now, config.Presentation, e))
	}
	if len(updates) == 0 {
		return nil
	}
	return s.o.Reading.Merge(r.Context(), updates)
}

// SetHidden hides a content item from every list the signed-in reader is
// served, or shows it again, immediately in PostgreSQL reading_state.
func (s *Service) SetHidden(r *http.Request, actor access.Actor, contentID string, hidden bool) error {
	if err := contentref.ValidateID(contentID); err != nil {
		return fmt.Errorf("%w: content id: %w", ErrInvalid, err)
	}
	if !actor.Member() {
		return auth.ErrForbidden
	}
	who, ok := subject.Account(actor.AccountID())
	if !ok {
		return nil
	}
	kinds, err := s.kindsOf(r.Context(), []string{contentID})
	if err != nil {
		return err
	}
	kind, found := kinds[contentID]
	if !found {
		return ErrNotFound
	}
	id := uuid.MustParse(contentID)
	res, err := resolve.One(r.Context(), s.o.Resolver, contentref.New(s.o.Tenant, kind, contentID), actor)
	if err != nil {
		return err
	}
	if !res.Visible {
		if hidden {
			return ErrNotFound
		}
		var wasHidden bool
		if err := s.o.Pool.QueryRow(r.Context(), `SELECT EXISTS (SELECT 1 FROM `+s.t.reading+` WHERE app_id = $1 AND subject = $2 AND content_id = $3 AND hidden)`, s.app(), who, id).Scan(&wasHidden); err != nil {
			return err
		}
		if !wasHidden {
			return ErrNotFound
		}
	}
	return s.o.Reading.SetHidden(r.Context(), who, id, hidden)
}

// subjectKey is a signed-in reader's recent-search subject.
func (s *Service) subjectKey(actor access.Actor) (string, bool) {
	if actor.Member() {
		return actor.AccountID(), true
	}
	return "", false
}

// Continue pages the signed-in reader's items started but not finished, most
// recent first, each card with its position: not finished, hidden or disliked.
// The reader's filters and access apply.
func (s *Service) Continue(ctx context.Context, o discovery.ContinueOptions) (discovery.ContentPage, error) {
	empty := discovery.ContentPage{Contents: []discovery.Card{}}
	if !o.Actor.Member() {
		return empty, auth.ErrForbidden
	}
	who, known := s.reader(o.Reader)
	if !known {
		return empty, nil
	}
	if o.Kind != "" {
		if _, ok := s.o.Kinds.Kinds[o.Kind]; !ok {
			return empty, fmt.Errorf("%w: kind %q is not configured", ErrInvalid, o.Kind)
		}
	}
	offset := 0
	if o.Cursor != "" {
		n, err := strconv.Atoi(o.Cursor)
		if err != nil || n < 0 {
			return empty, fmt.Errorf("%w: cursor", ErrInvalid)
		}
		offset = n
	}
	limit := pageLimit(o.Limit, 24)
	q, err := s.compile(ctx, o.Reader, Filter{Kind: o.Kind})
	if err != nil {
		return empty, err
	}
	args := maps.Clone(q.args)
	args["c_app"], args["c_subject"], args["c_user"] = s.app(), who, who.String()
	args["c_neutral"], args["c_good"] = readingstore.OutcomeNeutral, readingstore.OutcomeGood
	args["c_limit"], args["c_offset"] = limit+1, offset
	rows, err := s.o.Pool.Query(ctx, fmt.Sprintf(`SELECT r.content_id::text FROM %s r
 WHERE r.app_id = @c_app AND r.subject = @c_subject AND r.best_outcome IN (@c_neutral, @c_good) AND NOT r.hidden
  AND NOT EXISTS (SELECT 1 FROM %s x WHERE x.tenant_id = @d_tenant AND x.content_id = r.content_id::text AND x.value < 0 AND x.user_id = @c_user)
  AND EXISTS (SELECT 1 FROM %s f WHERE f.content_id = r.content_id::text AND %s)
 ORDER BY r.last_seen_at DESC, r.content_id LIMIT @c_limit OFFSET @c_offset`, s.t.reading, s.t.reactions, s.t.facets, q.predicate()), args)
	if err != nil {
		return empty, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return empty, err
	}
	next := ""
	if len(ids) > limit {
		ids, next = ids[:limit], strconv.Itoa(offset+limit)
	}
	picks, err := s.pickAmong(ctx, q, ids)
	if err != nil {
		return empty, err
	}
	cards, err := s.cards(ctx, q, picks, cardOptions{chips: o.CardEntities})
	return discovery.ContentPage{Contents: cards, NextCursor: next}, err
}
