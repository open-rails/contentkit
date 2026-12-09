package mediastore

import (
	"fmt"
	"testing"
)

func TestProgressLimiterPerActorAndGlobalCaps(t *testing.T) {
	lim := newProgressLimiter(maxProgressStreamsPerActor, maxProgressStreamsGlobal)

	// One actor can open up to maxProgressStreamsPerActor concurrent streams.
	releases := make([]func(), 0, maxProgressStreamsPerActor)
	for i := range maxProgressStreamsPerActor {
		rel, ok := lim.acquire("a:actor-1")
		if !ok {
			t.Fatalf("acquire %d for actor-1 failed", i)
		}
		releases = append(releases, rel)
	}
	if _, ok := lim.acquire("a:actor-1"); ok {
		t.Fatal("expected actor-1 past per-actor cap to be rejected")
	}

	// Another actor can still acquire.
	relOther, ok := lim.acquire("a:actor-2")
	if !ok {
		t.Fatal("expected actor-2 to acquire while actor-1 is at cap")
	}
	relOther()

	// Releasing one slot for actor-1 frees capacity (and double-release is a no-op).
	releases[0]()
	releases[0]()
	relAgain, ok := lim.acquire("a:actor-1")
	if !ok {
		t.Fatal("expected actor-1 to acquire after releasing a slot")
	}
	relAgain()
	for _, rel := range releases[1:] {
		rel()
	}

	// Global cap across many actors.
	small := newProgressLimiter(2, 5)
	var all []func()
	for i := range 5 {
		rel, ok := small.acquire(fmt.Sprintf("a:u-%d", i))
		if !ok {
			t.Fatalf("global acquire %d failed", i)
		}
		all = append(all, rel)
	}
	if _, ok := small.acquire("a:u-overflow"); ok {
		t.Fatal("expected global cap overflow to be rejected")
	}
	all[0]()
	rel, ok := small.acquire("a:u-overflow")
	if !ok {
		t.Fatal("expected acquire after global release to succeed")
	}
	rel()
	for _, r := range all[1:] {
		r()
	}
}
