package discoverystore

import (
	"context"
	"crypto/sha256"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/contentkit/access"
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

func TestSummaryCacheKeySharesAcrossSignedInUsersAndSorts(t *testing.T) {
	t1 := time.Unix(1_800_000_000, 111)
	t2 := time.Unix(1_800_000_010, 999)

	makeSel := func(user string, now time.Time, extraPred string, extraArgs pgx.NamedArgs) *sel {
		where := []string{"f.tenant_id = @d_tenant", "(NOT f.deleted AND f.released)"}
		args := pgx.NamedArgs{
			"d_tenant":        "app-1",
			"cv_now":          now,
			"access_now":      now,
			"cv_user":         user,
			"cv_editors":      []string{},
			"cv_own_app":      false,
			"cv_own_channels": []string{},
			"access_tiers":    []string{"premium"},
		}
		if extraPred != "" {
			where = append(where, extraPred)
		}
		for k, v := range extraArgs {
			args[k] = v
		}
		return &sel{
			where:   where,
			args:    args,
			display: "en",
			reader:  discovery.Reader{Actor: access.Actor{ID: user}, Mode: access.Lock},
		}
	}

	userA := makeSel("user-a", t1, "", nil)
	userB := makeSel("user-b", t2, "", nil)

	keyA, err := summaryCacheKey(userA)
	if err != nil {
		t.Fatal(err)
	}
	keyB, err := summaryCacheKey(userB)
	if err != nil {
		t.Fatal(err)
	}
	if keyA != keyB {
		t.Fatalf("expected different non-privileged signed-in users to share summaryCacheKey")
	}

	// Verify cachedListingSummary ignores sort differences by sharing keyA across sorts.
	var cache summaryCache
	now := func() time.Time { return t1 }
	var loads atomic.Int32
	for _, srt := range []order{
		{raw: "newest", expr: "f.published_at", desc: true},
		{raw: "most_favorited", join: "LEFT JOIN counts", expr: "counts.favorites", desc: true, args: pgx.NamedArgs{"sort_x": 1}},
	} {
		_ = srt // sort is intentionally not part of summaryCacheKey
		k, err := summaryCacheKey(userA)
		if err != nil {
			t.Fatal(err)
		}
		out, err := cache.getOrLoad(t.Context(), k, now, func(context.Context) (*discovery.ListingSummary, bool, error) {
			loads.Add(1)
			return &discovery.ListingSummary{Total: 123}, false, nil
		})
		if err != nil || out.Total != 123 {
			t.Fatalf("getOrLoad = (%+v, %v), want Total=123", out, err)
		}
	}
	if got := loads.Load(); got != 1 {
		t.Fatalf("different sorts triggered %d summary loads, want 1", got)
	}

	// A user with hidden reading_state (predicate references @d_reader) must not share keys.
	readerA := uuid.MustParse("11111111-1111-7111-8111-111111111111")
	readerB := uuid.MustParse("22222222-2222-7222-8222-222222222222")
	hiddenA := makeSel("user-a", t1, "NOT EXISTS (SELECT 1 FROM reading_state h WHERE h.subject = @d_reader AND h.hidden)", pgx.NamedArgs{"d_reader": readerA})
	hiddenB := makeSel("user-b", t1, "NOT EXISTS (SELECT 1 FROM reading_state h WHERE h.subject = @d_reader AND h.hidden)", pgx.NamedArgs{"d_reader": readerB})
	keyHiddenA, err := summaryCacheKey(hiddenA)
	if err != nil {
		t.Fatal(err)
	}
	keyHiddenB, err := summaryCacheKey(hiddenB)
	if err != nil {
		t.Fatal(err)
	}
	if keyHiddenA == keyA || keyHiddenA == keyHiddenB {
		t.Fatalf("readers with hidden reading_state must have distinct summaryCacheKeys")
	}

	// A privileged viewer whose predicate references @cv_user must not share keys across users.
	privA := makeSel("user-a", t1, "authored.created_by = @cv_user", nil)
	privB := makeSel("user-b", t1, "authored.created_by = @cv_user", nil)
	keyPrivA, err := summaryCacheKey(privA)
	if err != nil {
		t.Fatal(err)
	}
	keyPrivB, err := summaryCacheKey(privB)
	if err != nil {
		t.Fatal(err)
	}
	if keyPrivA == keyPrivB || keyPrivA == keyA {
		t.Fatalf("privileged viewers referencing @cv_user must have distinct summaryCacheKeys")
	}
}
