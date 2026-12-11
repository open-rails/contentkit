package discoverystore

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/open-rails/contentkit/access"
	discovery "github.com/open-rails/contentkit/discovery"
)

func TestReleasesCacheCoalescesAndRespectsTTL(t *testing.T) {
	var cache releasesCache
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	key := [32]byte{1, 2, 3}
	var loads atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})

	var wg sync.WaitGroup
	results := make([]discovery.DailyReleases, 2)
	errs := make([]error, 2)
	for i := range 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx], errs[idx] = cache.getOrLoad(context.Background(), key, clock, func(context.Context) (discovery.DailyReleases, error) {
				if loads.Add(1) == 1 {
					close(started)
				}
				<-release
				return discovery.DailyReleases{
					TimeZone: "UTC",
					Days: []discovery.ReleaseDay{
						{Date: "2026-12-10", Contents: []discovery.Card{{ID: "c1"}}},
					},
				}, nil
			})
		}(i)
	}
	<-started
	time.Sleep(15 * time.Millisecond)
	close(release)
	wg.Wait()

	if loads.Load() != 1 {
		t.Fatalf("expected singleflight to coalesce concurrent loads into 1, got %d", loads.Load())
	}
	for i, err := range errs {
		if err != nil {
			t.Fatalf("caller %d err = %v", i, err)
		}
		if len(results[i].Days) != 1 || len(results[i].Days[0].Contents) != 1 || results[i].Days[0].Contents[0].ID != "c1" {
			t.Fatalf("caller %d unexpected result: %+v", i, results[i])
		}
	}

	// Mutating a returned slice must not mutate the cached entry.
	results[0].Days[0].Contents[0].ID = "mutated"
	cached, err := cache.getOrLoad(context.Background(), key, clock, func(context.Context) (discovery.DailyReleases, error) {
		loads.Add(1)
		return discovery.DailyReleases{}, nil
	})
	if err != nil || loads.Load() != 1 || cached.Days[0].Contents[0].ID != "c1" {
		t.Fatalf("expected isolated cache hit (loads=%d, id=%q, err=%v)", loads.Load(), cached.Days[0].Contents[0].ID, err)
	}

	// Advancing past releasesTTL expires the cached entry.
	now = now.Add(releasesTTL + time.Second)
	refreshed, err := cache.getOrLoad(context.Background(), key, clock, func(context.Context) (discovery.DailyReleases, error) {
		loads.Add(1)
		return discovery.DailyReleases{
			TimeZone: "UTC",
			Days:     []discovery.ReleaseDay{{Date: "2026-12-10", Contents: []discovery.Card{{ID: "c2"}}}},
		}, nil
	})
	if err != nil || loads.Load() != 2 || refreshed.Days[0].Contents[0].ID != "c2" {
		t.Fatalf("expected reload after TTL (loads=%d, err=%v, res=%+v)", loads.Load(), err, refreshed)
	}
}

func TestCanCacheReleasesRejectsSignedInActors(t *testing.T) {
	q := &sel{}
	anon := DailyReleasesOptions{Reader: discovery.Reader{Actor: access.Actor{Anonymous: true}}}
	if !canCacheReleases(anon, q) {
		t.Fatalf("expected pure anonymous actor to be cacheable")
	}
	signedIn := DailyReleasesOptions{Reader: discovery.Reader{Actor: access.Actor{ID: "user-1"}}}
	if canCacheReleases(signedIn, q) {
		t.Fatalf("expected signed-in actor to bypass releases cache")
	}
	notAnon := DailyReleasesOptions{Reader: discovery.Reader{Actor: access.Actor{Anonymous: false}}}
	if canCacheReleases(notAnon, q) {
		t.Fatalf("expected non-anonymous actor to bypass releases cache")
	}
}
