package catalogstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	catalog "github.com/open-rails/contentkit/catalog"
	"github.com/open-rails/helpers/eventlog"
	eventpg "github.com/open-rails/helpers/eventlog/postgres"
)

var (
	ErrEventCursorInvalid = errors.New("catalog: invalid event cursor")
)

var (
	ErrEventCursorExpired = errors.New("catalog: event cursor expired; resync current state")
)

// ListEvents preserves the catalog wire format over the shared paging engine.
func (s *Store) ListEvents(ctx context.Context, query catalog.EventQuery) (catalog.EventPage, error) {
	page, err := s.EventReader().ListEvents(ctx, eventlog.Query{After: query.After, Limit: query.Limit, Types: query.Types})
	result := catalog.EventPage{Events: []catalog.EventRecord{}, NextCursor: page.NextCursor, HasMore: page.HasMore, RetentionSeconds: page.RetentionSeconds}
	if err != nil {
		switch {
		case errors.Is(err, eventlog.ErrInvalidQuery), errors.Is(err, eventlog.ErrInvalidCursor):
			return result, fmt.Errorf("%w: %w", ErrEventCursorInvalid, err)
		case errors.Is(err, eventlog.ErrExpiredCursor):
			return result, fmt.Errorf("%w: %w", ErrEventCursorExpired, err)
		default:
			return result, err
		}
	}
	for _, e := range page.Events {
		var fact eventPayload
		if err := json.Unmarshal(e.Data, &fact); err != nil {
			return result, err
		}
		result.Events = append(result.Events, catalog.EventRecord{ID: e.ID, Version: e.Version, Type: e.Type, Kind: fact.Kind, ContentID: fact.ContentID, VersionID: fact.VersionID,
			EntityID: fact.EntityID, MergedInto: fact.MergedInto, OccurredAt: e.OccurredAt, RecordedAt: e.RecordedAt, Source: e.Source, Scope: e.Scope, Data: e.Data})
	}
	return result, nil
}

// EventReader is bound to this store's app. Public callers use Client.EventReader,
// which retains the client's authorization and transport behavior.
func (s *Store) EventReader() eventlog.Reader {
	if s.eventLog != nil {
		return s.eventLog
	}
	store, err := eventpg.New(s.pool, eventpg.Config{Schema: s.schema, Source: "contentkit", Scope: s.tenant, Retention: s.eventRetention, Now: s.now})
	if err != nil {
		return eventlog.ReaderFunc(func(context.Context, eventlog.Query) (eventlog.Page, error) { return eventlog.Page{}, err })
	}
	return store
}

// PruneEvents bounds maintenance while reads independently enforce retention.
func (s *Store) PruneEvents(ctx context.Context) (int, error) {
	store := s.eventLog
	if store == nil {
		var err error
		store, err = eventpg.New(s.pool, eventpg.Config{Schema: s.schema, Source: "contentkit", Scope: s.tenant, Retention: s.eventRetention, Now: s.now})
		if err != nil {
			return 0, err
		}
	}
	const (
		batchSize = 10_000
		pause     = 250 * time.Millisecond
		budget    = 2 * time.Minute
	)
	pruneCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	total := 0
	for pruneCtx.Err() == nil {
		count, err := store.Prune(pruneCtx, batchSize)
		total += int(count)
		if err != nil {
			if ctx.Err() == nil && pruneCtx.Err() != nil && errors.Is(err, context.DeadlineExceeded) {
				// The run budget ended mid-batch; the next run continues.
				return total, nil
			}
			return total, err
		}
		if count < batchSize {
			return total, nil
		}
		// Pause between batches so catalog writers waiting on the stream row lock get through.
		select {
		case <-pruneCtx.Done():
		case <-time.After(pause):
		}
	}
	return total, ctx.Err()
}
