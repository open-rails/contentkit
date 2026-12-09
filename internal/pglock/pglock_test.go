package pglock

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

type fakeServer struct {
	mu      sync.Mutex
	locks   map[string]*fakeConn
	waiters map[string][]chan struct{}
}

func newFakeServer() *fakeServer {
	return &fakeServer{
		locks:   map[string]*fakeConn{},
		waiters: map[string][]chan struct{}{},
	}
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
		srv.notifyLocked(key)
	}
}

func (srv *fakeServer) closeConn(c *fakeConn) {
	srv.mu.Lock()
	defer srv.mu.Unlock()
	for k, owner := range srv.locks {
		if owner == c {
			delete(srv.locks, k)
			srv.notifyLocked(k)
		}
	}
}

func (srv *fakeServer) notifyLocked(key string) {
	for _, ch := range srv.waiters[key] {
		close(ch)
	}
	delete(srv.waiters, key)
}

func (srv *fakeServer) lock(ctx context.Context, c *fakeConn, key string) error {
	for {
		srv.mu.Lock()
		if owner, ok := srv.locks[key]; !ok || owner == c {
			srv.locks[key] = c
			srv.mu.Unlock()
			return nil
		}
		ch := make(chan struct{})
		srv.waiters[key] = append(srv.waiters[key], ch)
		srv.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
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

func (c *fakeConn) Lock(ctx context.Context, key string) error {
	if c.closed.Load() {
		return errors.New("conn closed")
	}
	return c.srv.lock(ctx, c, key)
}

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

type panicDeadlineCtx struct{ context.Context }

func (panicDeadlineCtx) Deadline() (time.Time, bool) { panic("unexpected Deadline() call") }

func TestTryDoesNotCallDeadlineOnUncontendedAcquire(t *testing.T) {
	srv := newFakeServer()
	locks := newTestLocks(func(context.Context) (lockConn, error) {
		return &fakeConn{srv: srv}, nil
	})
	defer locks.Close()

	rel, ok, err := locks.Acquire(panicDeadlineCtx{context.Background()}, "uncontended", true)
	if err != nil || !ok {
		t.Fatalf("uncontended acquire failed: ok=%v err=%v", ok, err)
	}
	rel()
}

func TestConnectErrorClassification(t *testing.T) {
	for i, code := range []string{"53300", "53000", "53100", "53200", "53400", "28P01", "57P03", "08006"} {
		cause := &pgconn.PgError{Code: code, Message: "refused"}
		locks := newTestLocks(func(context.Context) (lockConn, error) {
			return nil, cause
		})
		_, ok, err := locks.Acquire(context.Background(), "k", true)
		wantContended := i < 5
		if ok || !errors.Is(err, cause) || errors.Is(err, ErrContended) != wantContended {
			t.Fatalf("code=%s: ok=%v err=%v wantContended=%v", code, ok, err, wantContended)
		}
	}
}

func TestLostSessionReconnects(t *testing.T) {
	srv := newFakeServer()
	var dials atomic.Int32
	var first *fakeConn
	locks := newTestLocks(func(context.Context) (lockConn, error) {
		c := &fakeConn{srv: srv}
		if dials.Add(1) == 1 {
			first = c
		}
		return c, nil
	})
	defer locks.Close()

	rel1, ok, err := locks.Acquire(context.Background(), "k1", false)
	if err != nil || !ok {
		t.Fatalf("initial acquire: ok=%v err=%v", ok, err)
	}
	// Simulate server terminating the shared backend.
	_ = first.Close(context.Background())

	// First try on the terminated connection observes the closed error and drops it.
	if _, ok, err := locks.Acquire(context.Background(), "k2", false); err == nil || ok {
		t.Fatalf("expected error on closed session, got ok=%v err=%v", ok, err)
	}
	// Next acquire dials a fresh session and succeeds.
	rel2, ok, err := locks.Acquire(context.Background(), "k2", false)
	if err != nil || !ok {
		t.Fatalf("reconnect acquire: ok=%v err=%v", ok, err)
	}
	if dials.Load() != 2 {
		t.Fatalf("dials = %d, want 2", dials.Load())
	}
	rel2()
	rel1()
}

func TestContendedKeyWaitsOnDedicatedConnectionAndTimesOut(t *testing.T) {
	srv := newFakeServer()
	var dials atomic.Int32
	locks := newTestLocks(func(context.Context) (lockConn, error) {
		dials.Add(1)
		return &fakeConn{srv: srv}, nil
	})
	defer locks.Close()

	rel1, ok, err := locks.Acquire(context.Background(), "hot", true)
	if err != nil || !ok {
		t.Fatalf("first acquire: ok=%v err=%v", ok, err)
	}
	// Contended waiter times out with ErrContended + DeadlineExceeded without
	// disturbing the shared session's lock.
	_, ok, err = locks.Acquire(context.Background(), "hot", true)
	if ok || !errors.Is(err, ErrContended) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("contended timeout: ok=%v err=%v", ok, err)
	}
	if srv.heldBy("hot") == nil {
		t.Fatal("shared lock lost after contended waiter timed out")
	}
	// A waiter succeeds as soon as the holder releases.
	got := make(chan func(), 1)
	errs := make(chan error, 1)
	go func() {
		rel, ok, err := locks.Acquire(context.Background(), "hot", true)
		if err != nil || !ok {
			errs <- err
			return
		}
		got <- rel
	}()
	time.Sleep(20 * time.Millisecond)
	rel1()
	select {
	case err := <-errs:
		t.Fatalf("waiter failed: %v", err)
	case rel2 := <-got:
		rel2()
	case <-time.After(time.Second):
		t.Fatal("waiter did not acquire after release")
	}
	if srv.heldBy("hot") != nil {
		t.Fatal("lock remained held after waiter released")
	}
}
