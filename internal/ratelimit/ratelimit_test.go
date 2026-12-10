package ratelimit

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

func TestExpireClearsTail(t *testing.T) {
	backing := []event{
		{at: 100, member: "old-a"},
		{at: 200, member: "old-b"},
		{at: 500, member: "live-c"},
	}
	kept := expire(backing, 300)
	if len(kept) != 1 || kept[0].member != "live-c" {
		t.Fatalf("expire kept = %+v, want [live-c]", kept)
	}
	for i := len(kept); i < len(backing); i++ {
		if backing[i] != (event{}) {
			t.Fatalf("backing[%d] = %+v, want zeroed tail slot", i, backing[i])
		}
	}
}

func TestMemoryPerShardCap(t *testing.T) {
	now := time.UnixMilli(1_800_000_000_000)
	l, err := New(Options{
		Windows: []Window{{Limit: 5, Per: time.Hour}},
		Now:     func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	// Insert maxKeys + 200 distinct live keys all hashing to shard 0.
	inserted := 0
	for i := 0; inserted < maxKeys+200; i++ {
		k := fmt.Sprintf("k-%d", i)
		if fnv32(k)%shards != 0 {
			continue
		}
		ok, _ := l.Allow(ctx, k)
		if !ok {
			t.Fatalf("Allow(%s) = false, want true", k)
		}
		inserted++
	}
	s := &l.local.shards[0]
	s.mu.Lock()
	got := len(s.keys)
	s.mu.Unlock()
	if got > maxKeys {
		t.Fatalf("shard 0 keys = %d, exceeds maxKeys=%d", got, maxKeys)
	}
	if got >= maxKeys-100 {
		t.Fatalf("shard 0 keys = %d, expected prune to shed live keys below cap", got)
	}
}

func TestMemorySweepAndCompact(t *testing.T) {
	now := time.UnixMilli(1_800_000_000_000)
	l, err := New(Options{
		Windows: []Window{{Limit: 5, Per: 10 * time.Second}},
		Now:     func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	// Populate > compactMinKeys keys on shard 0.
	var shard0Keys []string
	for i := 0; len(shard0Keys) < compactMinKeys*2; i++ {
		k := fmt.Sprintf("sweep-%d", i)
		if fnv32(k)%shards == 0 {
			shard0Keys = append(shard0Keys, k)
		}
	}
	for _, k := range shard0Keys {
		if ok, _ := l.Allow(ctx, k); !ok {
			t.Fatalf("Allow(%s) = false", k)
		}
	}

	// Keep 4 keys alive just before expiry, then advance past the original keys' TTL and sweepInterval.
	now = now.Add(8 * time.Second)
	for _, k := range shard0Keys[:4] {
		if ok, _ := l.Allow(ctx, k); !ok {
			t.Fatalf("Allow(%s) refresh = false", k)
		}
	}
	now = now.Add(5 * time.Second) // t+13s: original keys expired (>10s), 4 refreshed keys still live (5s old), sweepInterval (10s) elapsed.
	if ok, _ := l.Allow(ctx, shard0Keys[0]); !ok {
		t.Fatalf("Allow(%s) trigger sweep = false", shard0Keys[0])
	}
	s := &l.local.shards[0]
	s.mu.Lock()
	gotLen, gotPeak := len(s.keys), s.peakKeys
	s.mu.Unlock()
	if gotLen != 4 {
		t.Fatalf("after partial expiry sweep, len(keys) = %d, want 4", gotLen)
	}
	if gotPeak != 4 {
		t.Fatalf("after compaction, peakKeys = %d, want 4", gotPeak)
	}

	// Advance past all keys' TTL and trigger sweep on shard 0 with a new key.
	now = now.Add(20 * time.Second)
	if ok, _ := l.Allow(ctx, shard0Keys[1]); !ok {
		t.Fatalf("Allow(%s) after full expiry = false", shard0Keys[1])
	}
	s.mu.Lock()
	gotLen, gotPeak = len(s.keys), s.peakKeys
	s.mu.Unlock()
	if gotLen != 1 || gotPeak != 1 {
		t.Fatalf("after full expiry sweep, len=%d peak=%d, want 1/1", gotLen, gotPeak)
	}
}

type stubRedisHook struct {
	fail atomic.Bool
}

func (h *stubRedisHook) DialHook(next redis.DialHook) redis.DialHook {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		return nil, errors.New("stub hook should intercept pipelines")
	}
}

func (h *stubRedisHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if h.fail.Load() {
			return errors.New("redis down")
		}
		return nil
	}
}

func (h *stubRedisHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		if h.fail.Load() {
			return errors.New("redis down")
		}
		for _, cmd := range cmds {
			switch c := cmd.(type) {
			case *redis.IntCmd:
				c.SetVal(1)
			case *redis.ZSliceCmd:
				c.SetVal(nil)
			case *redis.BoolCmd:
				c.SetVal(true)
			}
		}
		return nil
	}
}

func TestRedisRecoveryResetsLocalFallback(t *testing.T) {
	hook := &stubRedisHook{}
	hook.fail.Store(true)
	rdb := redis.NewClient(&redis.Options{Addr: "127.0.0.1:0", MaxRetries: -1})
	rdb.AddHook(hook)
	t.Cleanup(func() { _ = rdb.Close() })

	now := time.UnixMilli(1_800_000_000_000)
	l, err := New(Options{
		Windows: []Window{{Limit: 5, Per: time.Minute}},
		Redis:   rdb,
		Prefix:  "test:",
		Now:     func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()

	// Redis is down: requests fall back to l.local.
	for i := range 20 {
		ok, _ := l.Allow(ctx, fmt.Sprintf("user-%d", i))
		if !ok {
			t.Fatalf("fallback Allow(user-%d) = false", i)
		}
	}
	if !l.local.hasKeys.Load() {
		t.Fatal("expected local fallback to hold keys during Redis outage")
	}

	// Redis recovers after redisBackoff: next Allow uses Redis and resets l.local.
	hook.fail.Store(false)
	now = now.Add(redisBackoff + time.Millisecond)
	ok, _ := l.Allow(ctx, "user-recovered")
	if !ok {
		t.Fatal("recovered Allow = false")
	}
	if l.local.hasKeys.Load() {
		t.Fatal("expected local.hasKeys to be false after Redis recovery")
	}
	for i := range l.local.shards {
		s := &l.local.shards[i]
		s.mu.Lock()
		n, peak, nonNil := len(s.keys), s.peakKeys, s.keys != nil
		s.mu.Unlock()
		if n != 0 || peak != 0 || nonNil {
			t.Fatalf("shard %d not cleared after Redis recovery: len=%d peak=%d nonNil=%v", i, n, peak, nonNil)
		}
	}
}
