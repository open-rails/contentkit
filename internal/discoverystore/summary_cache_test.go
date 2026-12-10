package discoverystore

import (
	"context"
	"crypto/sha256"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	discovery "github.com/open-rails/contentkit/discovery"
	"github.com/open-rails/contentkit/entities"
)

func TestSummaryCacheSingleflightDeduplicates(t *testing.T) {
	var cache summaryCache
	key := sha256.Sum256([]byte("test-key"))
	now := func() time.Time { return time.Unix(1_800_000_000, 0) }

	started := make(chan struct{})
	release := make(chan struct{})
	var loads atomic.Int32

	load := func(ctx context.Context) (*discovery.ListingSummary, bool, error) {
		if loads.Add(1) == 1 {
			close(started)
		}
		<-release
		return &discovery.ListingSummary{
			Total: 42,
			FilteredEntities: []discovery.ReleaseFilteredEntity{
				{Entity: entities.EntityCard{ID: "e-1", Name: "Hidden"}, Count: 3},
			},
		}, false, nil
	}

	const workers = 12
	var wg sync.WaitGroup
	results := make([]*discovery.ListingSummary, workers)
	errs := make([]error, workers)

	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx], errs[idx] = cache.getOrLoad(t.Context(), key, now, load)
		}(i)
	}

	<-started
	time.Sleep(15 * time.Millisecond)
	close(release)
	wg.Wait()

	if got := loads.Load(); got != 1 {
		t.Fatalf("concurrent cache misses invoked loader %d times, want 1", got)
	}
	for i := range workers {
		if errs[i] != nil {
			t.Fatalf("worker %d err = %v", i, errs[i])
		}
		if results[i].Total != 42 || len(results[i].FilteredEntities) != 1 || results[i].FilteredEntities[0].Count != 3 {
			t.Fatalf("worker %d summary = %+v", i, results[i])
		}
	}

	// Mutating one caller's FilteredEntities must not affect other callers or cached copies.
	results[0].FilteredEntities[0].Count = 999
	if results[1].FilteredEntities[0].Count != 3 {
		t.Fatalf("caller mutation leaked to peer caller: %d", results[1].FilteredEntities[0].Count)
	}
	cached, err := cache.getOrLoad(t.Context(), key, now, func(context.Context) (*discovery.ListingSummary, bool, error) {
		t.Fatal("expected cache hit")
		return nil, false, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if cached.FilteredEntities[0].Count != 3 {
		t.Fatalf("caller mutation leaked into cache: %d", cached.FilteredEntities[0].Count)
	}
}

func TestSummaryCacheSingleflightCallerCancelIsolated(t *testing.T) {
	var cache summaryCache
	key := sha256.Sum256([]byte("cancel-key"))
	now := func() time.Time { return time.Unix(1_800_000_000, 0) }

	started := make(chan struct{})
	release := make(chan struct{})
	var loads atomic.Int32

	load := func(ctx context.Context) (*discovery.ListingSummary, bool, error) {
		if loads.Add(1) == 1 {
			close(started)
		}
		select {
		case <-release:
			return &discovery.ListingSummary{Total: 7}, false, nil
		case <-ctx.Done():
			return nil, false, ctx.Err()
		}
	}

	ctx1, cancel1 := context.WithCancel(t.Context())
	errCh1 := make(chan error, 1)
	go func() {
		_, err := cache.getOrLoad(ctx1, key, now, load)
		errCh1 <- err
	}()
	<-started

	resCh2 := make(chan *discovery.ListingSummary, 1)
	errCh2 := make(chan error, 1)
	go func() {
		out, err := cache.getOrLoad(t.Context(), key, now, load)
		resCh2 <- out
		errCh2 <- err
	}()
	time.Sleep(15 * time.Millisecond)

	// Cancel caller 1; caller 2 must still receive the shared result.
	cancel1()
	if err := <-errCh1; !errors.Is(err, context.Canceled) {
		t.Fatalf("caller 1 err = %v, want context.Canceled", err)
	}
	close(release)
	if err := <-errCh2; err != nil {
		t.Fatalf("caller 2 err = %v, want nil", err)
	}
	if out := <-resCh2; out == nil || out.Total != 7 {
		t.Fatalf("caller 2 summary = %+v, want Total=7", out)
	}
	if got := loads.Load(); got != 1 {
		t.Fatalf("loads = %d, want 1", got)
	}
}

func TestSummaryCacheSkipsUnknownEntries(t *testing.T) {
	var cache summaryCache
	key := sha256.Sum256([]byte("unknown-key"))
	now := func() time.Time { return time.Unix(1_800_000_000, 0) }
	var loads atomic.Int32

	for range 2 {
		out, err := cache.getOrLoad(t.Context(), key, now, func(context.Context) (*discovery.ListingSummary, bool, error) {
			loads.Add(1)
			return &discovery.ListingSummary{Total: 5}, true, nil
		})
		if err != nil || out.Total != 5 {
			t.Fatalf("getOrLoad = (%+v, %v), want Total=5", out, err)
		}
	}
	if got := loads.Load(); got != 2 {
		t.Fatalf("unknown summary was cached: loads = %d, want 2", got)
	}
}
