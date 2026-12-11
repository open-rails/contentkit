package discoverystore

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"slices"
	"sync"
	"time"

	discovery "github.com/open-rails/contentkit/discovery"
	"golang.org/x/sync/singleflight"
)

// releasesTTL bounds how long anonymous /releases responses may lag behind a
// new publication or catalog edit. Signed-in actors (including editors) always
// bypass this cache.
const releasesTTL = 30 * time.Second

// releasesEntries bounds memory for cached DailyReleases payloads (~400 KB each
// on large catalogs, so 32 entries caps worst-case footprint at ~15-20 MB).
const releasesEntries = 32

const releasesLoadTimeout = 30 * time.Second

type releasesCache struct {
	mu      sync.Mutex
	entries map[[sha256.Size]byte]releasesEntry
	flight  singleflight.Group
}

type releasesEntry struct {
	releases discovery.DailyReleases
	until    time.Time
}

func canCacheReleases(o DailyReleasesOptions, q *sel) bool {
	if !o.Reader.Actor.Anonymous || o.Reader.Actor.ID != "" || o.Reader.Actor.Verified != nil {
		return false
	}
	if q.viewer != nil && q.viewer.Staff() {
		return false
	}
	return true
}

func releasesCacheKey(q *sel, from, through time.Time, loc *time.Location, o DailyReleasesOptions) ([sha256.Size]byte, error) {
	selKey, err := summaryCacheKey(q)
	if err != nil {
		return [sha256.Size]byte{}, err
	}
	var hidden map[string][]string
	if q.viewer != nil {
		rawHidden := q.viewer.HiddenContentFilters()
		if len(rawHidden) > 0 {
			hidden = make(map[string][]string, len(rawHidden))
			for k, vals := range rawHidden {
				cp := slices.Clone(vals)
				slices.Sort(cp)
				hidden[k] = cp
			}
		}
	}
	cardEntities := slices.Clone(o.CardEntities)
	slices.Sort(cardEntities)
	raw, err := json.Marshal(struct {
		SelKey       [sha256.Size]byte
		From         string
		Through      string
		TZ           string
		Language     string
		Host         string
		CardEntities []string
		Hidden       map[string][]string
	}{
		SelKey:       selKey,
		From:         from.Format(time.DateOnly),
		Through:      through.Format(time.DateOnly),
		TZ:           loc.String(),
		Language:     o.Reader.Language,
		Host:         o.Reader.Host,
		CardEntities: cardEntities,
		Hidden:       hidden,
	})
	if err != nil {
		return [sha256.Size]byte{}, err
	}
	return sha256.Sum256(raw), nil
}

func cloneDailyReleases(in discovery.DailyReleases) discovery.DailyReleases {
	out := in
	if in.Days != nil {
		out.Days = make([]discovery.ReleaseDay, len(in.Days))
		for i, d := range in.Days {
			d.Contents = slices.Clone(d.Contents)
			d.FilteredEntities = slices.Clone(d.FilteredEntities)
			out.Days[i] = d
		}
	}
	return out
}

func (c *releasesCache) getOrLoad(ctx context.Context, key [sha256.Size]byte, now func() time.Time, load func(context.Context) (discovery.DailyReleases, error)) (discovery.DailyReleases, error) {
	if got, ok := c.get(key, now()); ok {
		return got, nil
	}
	if err := ctx.Err(); err != nil {
		return discovery.DailyReleases{}, err
	}
	ch := c.flight.DoChan(string(key[:]), func() (any, error) {
		if got, ok := c.get(key, now()); ok {
			return got, nil
		}
		loadCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), releasesLoadTimeout)
		defer cancel()
		out, err := load(loadCtx)
		if err != nil {
			return nil, err
		}
		c.put(key, out, now())
		return out, nil
	})
	select {
	case <-ctx.Done():
		return discovery.DailyReleases{}, ctx.Err()
	case res := <-ch:
		if res.Err != nil {
			return discovery.DailyReleases{}, res.Err
		}
		return cloneDailyReleases(res.Val.(discovery.DailyReleases)), nil
	}
}

func (c *releasesCache) get(key [sha256.Size]byte, now time.Time) (discovery.DailyReleases, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if !ok || !now.Before(e.until) {
		return discovery.DailyReleases{}, false
	}
	return cloneDailyReleases(e.releases), true
}

func (c *releasesCache) put(key [sha256.Size]byte, rel discovery.DailyReleases, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = map[[sha256.Size]byte]releasesEntry{}
	}
	if len(c.entries) >= releasesEntries {
		for k, e := range c.entries {
			if !now.Before(e.until) || len(c.entries) >= releasesEntries {
				delete(c.entries, k)
			}
		}
	}
	c.entries[key] = releasesEntry{releases: cloneDailyReleases(rel), until: now.Add(releasesTTL)}
}
