package pglock

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeServer struct {
	mu    sync.Mutex
	locks map[string]*fakeConn
}

func newFakeServer() *fakeServer {
	return &fakeServer{locks: map[string]*fakeConn{}}
}

func (srv *fakeServer) tryLock(c *fakeConn, key string) bool {
	srv.mu.Lock()
	defer srv.mu.Unlock()
	if owner, ok := srv.locks[key]; ok && owner != c {
		return false
	}
	srv.locks[key] = c
	return true
}

func (srv *fakeServer) unlock(c *fakeConn, key string) {
	srv.mu.Lock()
	defer srv.mu.Unlock()
	if srv.locks[key] == c {
		delete(srv.locks, key)
	}
}

func (srv *fakeServer) closeConn(c *fakeConn) {
	srv.mu.Lock()
	defer srv.mu.Unlock()
	for k, owner := range srv.locks {
		if owner == c {
			delete(srv.locks, k)
		}
	}
}

func (srv *fakeServer) heldBy(key string) *fakeConn {
	srv.mu.Lock()
	defer srv.mu.Unlock()
	return srv.locks[key]
}

type fakeConn struct {
	srv    *fakeServer
	closed atomic.Bool

	onTryLock func(ctx context.Context, key string) (bool, error)
	onUnlock  func(ctx context.Context, key string) error
	onPing    func(ctx context.Context) error
	onClose   func()
}

func (c *fakeConn) TryLock(ctx context.Context, key string) (bool, error) {
	if c.onTryLock != nil {
		return c.onTryLock(ctx, key)
	}
	if c.closed.Load() {
		return false, errors.New("conn closed")
	}
	return c.srv.tryLock(c, key), nil
}

// Lock is the waiting path, which tests/critical covers on real Postgres.
func (c *fakeConn) Lock(context.Context, string) error { return errors.New("unexpected Lock") }

func (c *fakeConn) Unlock(ctx context.Context, key string) error {
	if c.onUnlock != nil {
		return c.onUnlock(ctx, key)
	}
	if c.closed.Load() {
		return errors.New("conn closed")
	}
	c.srv.unlock(c, key)
	return nil
}

func (c *fakeConn) Ping(ctx context.Context) error {
	if c.onPing != nil {
		return c.onPing(ctx)
	}
	if c.closed.Load() {
		return errors.New("conn closed")
	}
	return nil
}

func (c *fakeConn) IsClosed() bool { return c.closed.Load() }

func (c *fakeConn) Close(context.Context) error {
	if c.closed.Swap(true) {
		return nil
	}
	c.srv.closeConn(c)
	if c.onClose != nil {
		c.onClose()
	}
	return nil
}

func newTestLocks(dial func(context.Context) (lockConn, error)) *Locks {
	return &Locks{
		dialFunc:       dial,
		connSem:        make(chan struct{}, 1),
		held:           map[string]bool{},
		pendingUnlock:  map[string]bool{},
		pingEvery:      25 * time.Millisecond,
		opTimeout:      250 * time.Millisecond,
		connectTimeout: 250 * time.Millisecond,
	}
}

func TestUnlockErrorPreservesOtherActiveLocks(t *testing.T) {
	srv := newFakeServer()
	var failUnlockA atomic.Bool
	failUnlockA.Store(true)

	var shared *fakeConn
	locks := newTestLocks(func(context.Context) (lockConn, error) {
		c := &fakeConn{srv: srv}
		c.onUnlock = func(_ context.Context, key string) error {
			if key == "a" && failUnlockA.Load() {
				return errors.New("transient unlock error")
			}
			srv.unlock(c, key)
			return nil
		}
		if shared == nil {
			shared = c
		}
		return c, nil
	})
	defer locks.Close()

	relA, ok, err := locks.Acquire(context.Background(), "a", false)
	if err != nil || !ok {
		t.Fatalf("acquire a: ok=%v err=%v", ok, err)
	}
	relB, ok, err := locks.Acquire(context.Background(), "b", false)
	if err != nil || !ok {
		t.Fatalf("acquire b: ok=%v err=%v", ok, err)
	}

	// Releasing "a" fails on a live connection while "b" is still held.
	// The shared connection MUST stay open so "b" is never silently dropped.
	relA()
	if shared.IsClosed() {
		t.Fatal("shared connection was closed while key b was still held")
	}
	if srv.heldBy("b") != shared {
		t.Fatal("key b was lost on the server after key a unlock error")
	}

	// Because "a" is still held on the shared session, try-locking "a" must
	// not re-enter it while the unlock is still failing.
	if rel, ok, err := locks.Acquire(context.Background(), "a", false); err != nil || ok {
		if rel != nil {
			rel()
		}
		t.Fatalf("re-entered pending-unlock key a: ok=%v err=%v", ok, err)
	}

	// Once the transient failure clears, keepAlive (or the next call) retries
	// unlocking "a" without ever closing the shared session or dropping "b".
	failUnlockA.Store(false)
	deadline := time.Now().Add(time.Second)
	for srv.heldBy("a") != nil && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if srv.heldBy("a") != nil {
		t.Fatal("pending unlock for key a was not retried and cleared")
	}
	if shared.IsClosed() || srv.heldBy("b") != shared {
		t.Fatal("key b was disturbed while retrying pending unlock for a")
	}

	relB()
	if srv.heldBy("b") != nil {
		t.Fatal("key b remained held after release")
	}
}

func TestUnlockErrorClosesSessionOnceLastActiveLockReleases(t *testing.T) {
	srv := newFakeServer()
	var shared *fakeConn
	locks := newTestLocks(func(context.Context) (lockConn, error) {
		c := &fakeConn{srv: srv}
		c.onUnlock = func(_ context.Context, key string) error {
			if key == "a" {
				return errors.New("permanent unlock error")
			}
			srv.unlock(c, key)
			return nil
		}
		if shared == nil {
			shared = c
		}
		return c, nil
	})
	defer locks.Close()

	relA, ok, err := locks.Acquire(context.Background(), "a", false)
	if err != nil || !ok {
		t.Fatalf("acquire a: ok=%v err=%v", ok, err)
	}
	relB, ok, err := locks.Acquire(context.Background(), "b", false)
	if err != nil || !ok {
		t.Fatalf("acquire b: ok=%v err=%v", ok, err)
	}

	relA()
	if shared.IsClosed() {
		t.Fatal("shared connection closed while b was still active")
	}

	// Releasing the last active lock ("b") while "a" still cannot be unlocked
	// must close the shared session so "a" is guaranteed released on Postgres.
	relB()
	if !shared.IsClosed() {
		t.Fatal("shared connection was not closed after last active lock released with pending unlock")
	}
	if srv.heldBy("a") != nil || srv.heldBy("b") != nil {
		t.Fatal("server still holds locks after shared session closed")
	}
}

func TestAcquireRespectsCallerContextWhileSharedSessionBusy(t *testing.T) {
	srv := newFakeServer()
	inTry := make(chan struct{})
	unblockTry := make(chan struct{})

	locks := newTestLocks(func(context.Context) (lockConn, error) {
		c := &fakeConn{srv: srv}
		c.onTryLock = func(ctx context.Context, key string) (bool, error) {
			if key == "slow" {
				close(inTry)
				<-unblockTry
			}
			return srv.tryLock(c, key), nil
		}
		return c, nil
	})
	defer locks.Close()

	// Already-cancelled context must fail immediately without dialing.
	cancelledCtx, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	if _, ok, err := locks.Acquire(cancelledCtx, "x", false); !errors.Is(err, context.Canceled) || ok {
		t.Fatalf("cancelled ctx: ok=%v err=%v", ok, err)
	}

	// Start a slow TryLock holding connSem.
	doneSlow := make(chan func(), 1)
	go func() {
		rel, ok, err := locks.Acquire(context.Background(), "slow", false)
		if err != nil || !ok {
			t.Errorf("slow acquire failed: ok=%v err=%v", ok, err)
			doneSlow <- nil
			return
		}
		doneSlow <- rel
	}()
	<-inTry

	// Another goroutine with a short timeout must unblock promptly rather than
	// stalling behind the shared session's I/O.
	shortCtx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, ok, err := locks.Acquire(shortCtx, "other", false)
	if !errors.Is(err, context.DeadlineExceeded) || ok {
		t.Fatalf("short ctx while busy: ok=%v err=%v", ok, err)
	}
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Fatalf("blocked too long waiting on busy shared session: %v", elapsed)
	}

	close(unblockTry)
	if rel := <-doneSlow; rel != nil {
		rel()
	}
}
