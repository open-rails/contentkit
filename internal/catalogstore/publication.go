package catalogstore

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	catalog "github.com/open-rails/contentkit/catalog"
	"github.com/open-rails/contentkit/media/versions"
)

// PublicationScheduler admits every content kind through the same durable request.
type PublicationScheduler interface {
	SchedulePublicationTx(context.Context, pgx.Tx, []versions.Target) error
}

// BindPublication installs the engine's publication service independently of media.
// Bind it before accepting content writes.
func (s *Store) BindPublication(p PublicationScheduler) error {
	if p == nil {
		return errors.New("catalog: publication scheduler is required")
	}
	s.publicationMu.Lock()
	defer s.publicationMu.Unlock()
	if s.publication != nil {
		return errors.New("catalog: publication scheduler already bound")
	}
	s.publication = p
	return nil
}

func (s *Store) schedulePublicationTx(ctx context.Context, tx pgx.Tx, targets []versions.Target) error {
	if len(targets) == 0 {
		return nil
	}
	s.publicationMu.RLock()
	p := s.publication
	s.publicationMu.RUnlock()
	if p == nil {
		return errors.New("catalog: publication scheduler is not bound")
	}
	return p.SchedulePublicationTx(ctx, tx, targets)
}

// CompletePublicationTx records actual availability after the publisher has
// committed its completed release in this transaction. Chapter/request
// idempotency belongs to that set; this method records first-publication facts
// (published, published_at and their events) only on a row's own first
// publication, never over an imported one, and refreshes URLs and discovery atomically.
func (s *Store) CompletePublicationTx(ctx context.Context, tx pgx.Tx, target versions.Target, at time.Time) error {
	if tx == nil || target.Content == "" || target.Version == "" || at.IsZero() || at.After(s.now()) {
		return invalid("publication completion needs a transaction, version and actual completion time")
	}
	var kind, parentState, state string
	var released, parentPublished, versionPublished bool
	var parentAt, versionAt *time.Time
	if err := tx.QueryRow(ctx, `SELECT kind,state,publish_at,published FROM `+s.t.items+`
 WHERE tenant_id=$1 AND id=$2 FOR UPDATE`, s.tenant, target.Content).
		Scan(&kind, &parentState, &parentAt, &parentPublished); err != nil {
		return missing(err)
	}
	if err := tx.QueryRow(ctx, `SELECT state,publish_at,published,released FROM `+s.t.versions+`
 WHERE tenant_id=$1 AND id=$2 FOR UPDATE`, s.tenant, target.Version).
		Scan(&state, &versionAt, &versionPublished, &released); err != nil {
		return missing(err)
	}
	if parentState != catalog.StatePublished || state != catalog.StatePublished ||
		!released && (parentAt != nil && parentAt.After(at) || versionAt != nil && versionAt.After(at)) {
		return ErrConflict
	}
	// Completion is a publication fact, not an edit: updated_at and the
	// revision editors save against stay the record's own.
	const first = `published=true,published_at=CASE WHEN published THEN published_at ELSE $3::timestamptz END`
	if _, err := tx.Exec(ctx, `UPDATE `+s.t.versions+` SET released=true,`+first+` WHERE tenant_id=$1 AND id=$2`,
		s.tenant, target.Version, at); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE `+s.t.items+` SET `+first+` WHERE tenant_id=$1 AND id=$2`, s.tenant, target.Content, at); err != nil {
		return err
	}
	var events []catalog.Event
	if !parentPublished {
		events = append(events, catalog.Event{Type: catalog.EventContentPublished, Kind: kind, ContentID: target.Content, OccurredAt: at})
	}
	if !versionPublished {
		events = append(events, catalog.Event{Type: catalog.EventVersionPublished, Kind: kind, ContentID: target.Content, VersionID: target.Version, OccurredAt: at})
	}
	if err := s.emit(ctx, tx, events...); err != nil {
		return err
	}
	ids := []string{target.Content}
	if err := s.putCodes(ctx, tx, ids); err != nil {
		return err
	}
	return s.RefreshFacets(ctx, tx, ids)
}

// WithdrawPublicationTx updates current availability after the publisher has
// withdrawn files and committed the remaining active release set. A chapter
// withdrawal leaves other released chapters visible. Historical dates remain.
func (s *Store) WithdrawPublicationTx(ctx context.Context, tx pgx.Tx, target versions.Target, hasReleased bool) error {
	if tx == nil || target.Content == "" || target.Version == "" {
		return invalid("publication withdrawal needs a transaction and version")
	}
	var parent string
	if err := tx.QueryRow(ctx, `SELECT id FROM `+s.t.items+` WHERE tenant_id=$1 AND id=$2 FOR UPDATE`, s.tenant, target.Content).Scan(&parent); err != nil {
		return missing(err)
	}
	// Withdrawal is release bookkeeping, not an edit: the revision stays.
	tag, err := tx.Exec(ctx, `UPDATE `+s.t.versions+` SET released=$3,updated_at=clock_timestamp()
 WHERE tenant_id=$1 AND id=$2`, s.tenant, target.Version, hasReleased)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	ids := []string{target.Content}
	if err := s.putCodes(ctx, tx, ids); err != nil {
		return err
	}
	return s.RefreshFacets(ctx, tx, ids)
}

func missing(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

// PublicationCompletedTx records a meaningful release in its own
// transaction: id is the release's manifest write (or a fresh id when the
// release moved no file), at its actual time.
func (s *Store) PublicationCompletedTx(ctx context.Context, tx pgx.Tx, target versions.Target, id string, chapters []string, released bool, at time.Time) error {
	if tx == nil || id == "" || at.IsZero() || at.After(s.now()) {
		return invalid("publication fact requires the release transaction and actual time")
	}
	var kind string
	if err := tx.QueryRow(ctx, `SELECT kind FROM `+s.t.items+` WHERE tenant_id=$1 AND id=$2`, s.tenant, target.Content).Scan(&kind); err != nil {
		return missing(err)
	}
	return s.emit(ctx, tx, catalog.Event{Type: catalog.EventPublicationCompleted, Kind: kind, ContentID: target.Content,
		VersionID: target.Version, OccurredAt: at, PublicationID: id, ChapterIDs: slices.Clone(chapters), Released: &released})
}
