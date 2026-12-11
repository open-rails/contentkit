package discoverystore

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/open-rails/contentkit/access"
	discovery "github.com/open-rails/contentkit/discovery"
	"golang.org/x/sync/singleflight"
)

// summaryTTL bounds how long a list's counts may miss a catalog change: an
// edit, a publication or content going live on schedule.
const summaryTTL = time.Minute

const summaryEntries = 4096

const summaryLoadTimeout = 30 * time.Second

// summaryCache keeps a list's selection counts, so its numbered pages and
// repeat views share one count. A key is the compiled selection: its SQL and
// arguments, the viewer's included.
type summaryCache struct {
	mu      sync.Mutex
	entries map[[sha256.Size]byte]summaryEntry
	flight  singleflight.Group
}

type summaryEntry struct {
	summary discovery.ListingSummary
	until   time.Time
}

// clockArgs are the selection's arguments that change every request.
var clockArgs = []string{"cv_now", "ci_now", "d_published_now", "access_now"}

func summaryCacheKey(q *sel) ([sha256.Size]byte, error) {
	pred := q.predicate()
	args := maps.Clone(q.args)
	for _, k := range clockArgs {
		delete(args, k)
	}
	if !strings.Contains(pred, "@cv_user") {
		delete(args, "cv_user")
		delete(args, "cv_editors")
		delete(args, "cv_own_app")
		delete(args, "cv_own_channels")
	}
	if !strings.Contains(pred, "@d_reader") {
		delete(args, "d_reader")
		if !strings.Contains(pred, "@d_app") {
			delete(args, "d_app")
		}
	}
	var staff bool
	if q.viewer != nil {
		staff = q.viewer.Staff()
	}
	raw, err := json.Marshal(struct {
		Predicate string
		Args      map[string]any
		Display   string
		Mode      access.Mode
		Staff     bool
	}{pred, args, q.display, q.reader.Mode, staff})
	if err != nil {
		return [sha256.Size]byte{}, err
	}
	return sha256.Sum256(raw), nil
}

func (s *Service) cachedListingSummary(ctx context.Context, filter Filter, q *sel, sort order) (*discovery.ListingSummary, error) {
	key, err := summaryCacheKey(q)
	if err != nil {
		return nil, err
	}
	return s.summaries.getOrLoad(ctx, key, s.o.Now, func(loadCtx context.Context) (*discovery.ListingSummary, bool, error) {
		return s.settledListingSummary(loadCtx, filter, q, sort, nil)
	})
}

func (c *summaryCache) getOrLoad(ctx context.Context, key [sha256.Size]byte, now func() time.Time, load func(context.Context) (*discovery.ListingSummary, bool, error)) (*discovery.ListingSummary, error) {
	if got, ok := c.get(key, now()); ok {
		return &got, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ch := c.flight.DoChan(string(key[:]), func() (any, error) {
		if got, ok := c.get(key, now()); ok {
			return got, nil
		}
		// Detach caller cancellation so one disconnected client does not abort
		// a shared summary scan for concurrent callers on the same key.
		loadCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), summaryLoadTimeout)
		defer cancel()
		out, unknown, err := load(loadCtx)
		if err != nil {
			return nil, err
		}
		if !unknown {
			c.put(key, *out, now())
		}
		return *out, nil
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case res := <-ch:
		if res.Err != nil {
			return nil, res.Err
		}
		got := res.Val.(discovery.ListingSummary)
		got.FilteredEntities = slices.Clone(got.FilteredEntities)
		return &got, nil
	}
}

func (c *summaryCache) get(key [sha256.Size]byte, now time.Time) (discovery.ListingSummary, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if !ok || !now.Before(e.until) {
		return discovery.ListingSummary{}, false
	}
	out := e.summary
	out.FilteredEntities = slices.Clone(e.summary.FilteredEntities)
	return out, true
}

func (c *summaryCache) put(key [sha256.Size]byte, summary discovery.ListingSummary, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = map[[sha256.Size]byte]summaryEntry{}
	}
	if len(c.entries) >= summaryEntries {
		for k, e := range c.entries {
			if !now.Before(e.until) || len(c.entries) >= summaryEntries {
				delete(c.entries, k)
			}
		}
	}
	summary.FilteredEntities = slices.Clone(summary.FilteredEntities)
	c.entries[key] = summaryEntry{summary: summary, until: now.Add(summaryTTL)}
}
