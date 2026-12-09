// Package pglock holds Postgres session advisory locks on direct sessions of
// their own, outside the holder's pool: the work may use every connection of
// that pool, which may be a transaction pooler. A free key is taken on one
// session shared by every lock a Locks holds; only a key someone already holds
// is waited for on a connection of its own, so extra connections follow
// contention, not the number of locks held.
package pglock

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	// A lock's session ends itself once idle this long, so a holder whose
	// client vanished without closing the connection (a dead node or a dropped
	// tunnel) frees the lock instead of blocking every waiter until TCP gives
	// up. A live holder pings well within it.
	idleLimit = 2 * time.Minute
	pingEvery = idleLimit / 4
	// Non-blocking shared-session statements (try-lock, unlock, ping) run with
	// a bounded timeout well below idleLimit so a stalled socket cannot pin
	// the shared session for nearly two minutes.
	opTimeout      = pingEvery
	connectTimeout = 15 * time.Second
)

// ErrContended asks callers to retry through their existing request or job path.
var ErrContended = errors.New("pglock: acquisition budget expired; retry")

type lockConn interface {
	TryLock(ctx context.Context, key string) (bool, error)
	Lock(ctx context.Context, key string) error
	Unlock(ctx context.Context, key string) error
	Ping(ctx context.Context) error
	IsClosed() bool
	Close(ctx context.Context) error
}

type pgxLockConn struct {
	conn *pgx.Conn
}

func (c *pgxLockConn) TryLock(ctx context.Context, key string) (bool, error) {
	var ok bool
	err := c.conn.QueryRow(ctx, "SELECT pg_try_advisory_lock(hashtextextended($1, 0))", key).Scan(&ok)
	return ok, err
}

func (c *pgxLockConn) Lock(ctx context.Context, key string) error {
	_, err := c.conn.Exec(ctx, "SELECT pg_advisory_lock(hashtextextended($1, 0))", key)
	return err
}

func (c *pgxLockConn) Unlock(ctx context.Context, key string) error {
	_, err := c.conn.Exec(ctx, "SELECT pg_advisory_unlock(hashtextextended($1, 0))", key)
	return err
}

func (c *pgxLockConn) Ping(ctx context.Context) error {
	_, err := c.conn.Exec(ctx, "SELECT 1")
	return err
}

func (c *pgxLockConn) IsClosed() bool {
	return c.conn.IsClosed()
}

func (c *pgxLockConn) Close(ctx context.Context) error {
	return c.conn.Close(ctx)
}

// Locks takes one process's advisory locks on sessions dialed from a direct
// (unpooled) configuration.
type Locks struct {
	cfg      *pgxpool.Config
	dialFunc func(context.Context) (lockConn, error)

	// connSem serializes wire I/O on the shared session without holding mu.
	connSem chan struct{}

	// mu protects only in-memory shared-session state and is never held across
	// network I/O.
	mu            sync.Mutex
	conn          lockConn
	keepAliveStop chan struct{}
	// held are the keys actively held on conn by callers. Advisory locks are
	// re-entrant within a session, so another goroutine wanting one waits on
	// its own connection.
	held map[string]bool
	// pendingUnlock are keys released by their caller whose pg_advisory_unlock
	// failed on a live conn while other keys remained held. Keeping conn open
	// preserves every active caller's lock while keepAlive and future calls
	// retry unlocking them (or close conn once no active lock remains).
	pendingUnlock map[string]bool

	pingEvery      time.Duration
	opTimeout      time.Duration
	connectTimeout time.Duration
}

// New dials lock sessions from cfg, which must reach Postgres directly: a
// transaction pooler would end a lock's session with its first statement.
func New(cfg *pgxpool.Config) *Locks {
	cfg = cfg.Copy()
	if cfg.ConnConfig.RuntimeParams == nil {
		cfg.ConnConfig.RuntimeParams = map[string]string{}
	}
	cfg.ConnConfig.RuntimeParams["idle_session_timeout"] = strconv.FormatInt(idleLimit.Milliseconds(), 10)
	l := &Locks{
		cfg:            cfg,
		connSem:        make(chan struct{}, 1),
		held:           map[string]bool{},
		pendingUnlock:  map[string]bool{},
		pingEvery:      pingEvery,
		opTimeout:      opTimeout,
		connectTimeout: connectTimeout,
	}
	l.dialFunc = l.dialPGX
	return l
}

func (s *Locks) dialPGX(ctx context.Context) (lockConn, error) {
	cc := s.cfg.ConnConfig.Copy()
	if s.cfg.BeforeConnect != nil {
		if err := s.cfg.BeforeConnect(ctx, cc); err != nil {
			return nil, err
		}
	}
	conn, err := pgx.ConnectConfig(ctx, cc)
	if err != nil {
		return nil, err
	}
	if s.cfg.AfterConnect != nil {
		if err := s.cfg.AfterConnect(ctx, conn); err != nil {
			_ = conn.Close(context.WithoutCancel(ctx))
			return nil, err
		}
	}
	return &pgxLockConn{conn: conn}, nil
}

// Close closes the shared lock session, if any.
func (s *Locks) Close() {
	s.connSem <- struct{}{}
	defer func() { <-s.connSem }()
	s.mu.Lock()
	toClose := s.dropSessionLocked()
	s.mu.Unlock()
	if toClose != nil {
		s.closeConn(toClose)
	}
}

// Acquire locks key against every other holder, in this process or another.
// Without wait it returns ok=false while anyone else holds key; with it, it
// waits in Postgres's queue for key, where Postgres detects deadlocks.
func (s *Locks) Acquire(ctx context.Context, key string, wait bool) (release func(), ok bool, err error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	conn, ok, err := s.try(ctx, key)
	if err != nil {
		return nil, false, err
	}
	if ok {
		var once sync.Once
		return func() { once.Do(func() { s.release(key, conn) }) }, true, nil
	}
	if !wait {
		return nil, false, nil
	}
	return s.waitFor(ctx, key)
}

// try takes key on the shared session unless this process already holds it
// there, connecting first when there is no session. It returns the connection
// that took the lock. Waiting for the shared-session turn and dialing respect
// ctx; once a try-lock statement is on the wire, it runs under opTimeout so
// caller cancellation cannot cause pgx to close the shared connection and drop
// every other holder's lock.
func (s *Locks) try(ctx context.Context, key string) (lockConn, bool, error) {
	s.mu.Lock()
	alreadyHeld := s.held[key]
	s.mu.Unlock()
	if alreadyHeld {
		return nil, false, nil
	}

	select {
	case s.connSem <- struct{}{}:
	case <-ctx.Done():
		return nil, false, ctx.Err()
	}
	defer func() { <-s.connSem }()

	if err := ctx.Err(); err != nil {
		return nil, false, err
	}

	s.mu.Lock()
	if s.held[key] {
		s.mu.Unlock()
		return nil, false, nil
	}
	conn := s.conn
	hasPending := conn != nil && len(s.pendingUnlock) > 0
	s.mu.Unlock()

	if hasPending {
		s.flushPending(conn)
		s.mu.Lock()
		if s.held[key] || s.pendingUnlock[key] {
			s.mu.Unlock()
			return nil, false, nil
		}
		conn = s.conn
		s.mu.Unlock()
	}

	if conn == nil {
		// Propagate cancellation from ctx without calling ctx.Deadline(), which
		// keeps try() isolated from waiter deadline semantics.
		dialCtx, cancel := context.WithTimeout(context.Background(), s.connectTimeout)
		stopCancel := context.AfterFunc(ctx, cancel)
		newConn, err := s.dialFunc(dialCtx)
		stopCancel()
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return nil, false, ctx.Err()
			}
			if errors.Is(dialCtx.Err(), context.DeadlineExceeded) {
				err = errors.Join(ErrContended, err)
			}
			return nil, false, connectError(err)
		}
		stop := make(chan struct{})
		s.mu.Lock()
		s.conn = newConn
		s.keepAliveStop = stop
		s.mu.Unlock()
		go s.keepAlive(newConn, stop)
		conn = newConn
	}

	opCtx, cancel := context.WithTimeout(context.Background(), s.opTimeout)
	ok, err := conn.TryLock(opCtx, key)
	cancel()
	if err != nil {
		s.forgetIfClosed(conn)
		return nil, false, err
	}
	if ok {
		s.mu.Lock()
		if s.conn == conn {
			s.held[key] = true
		}
		s.mu.Unlock()
	}
	return conn, ok, nil
}

func (s *Locks) release(key string, conn lockConn) {
	s.connSem <- struct{}{}
	defer func() { <-s.connSem }()

	s.mu.Lock()
	// A lock taken on a session that has since closed already ended with it.
	if s.conn != conn {
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()

	opCtx, cancel := context.WithTimeout(context.Background(), s.opTimeout)
	err := conn.Unlock(opCtx, key)
	cancel()

	var toClose lockConn
	s.mu.Lock()
	if s.conn != conn {
		s.mu.Unlock()
		return
	}
	delete(s.held, key)
	if err != nil {
		if conn.IsClosed() {
			s.dropSessionLocked()
			s.mu.Unlock()
			return
		}
		// Never close a live shared session while other callers hold active
		// locks on it: mark key pending so it cannot be re-entered here and
		// retry unlocking it until it succeeds or the last active lock ends.
		s.pendingUnlock[key] = true
	}
	hasPending := len(s.pendingUnlock) > 0
	s.mu.Unlock()

	if hasPending {
		s.flushPending(conn)
		s.mu.Lock()
		if s.conn == conn && len(s.held) == 0 && len(s.pendingUnlock) > 0 {
			toClose = s.dropSessionLocked()
		}
		s.mu.Unlock()
	}
	if toClose != nil {
		s.closeConn(toClose)
	}
}

// flushPending retries pg_advisory_unlock for any released keys whose earlier
// unlock failed on a live shared session. Caller must hold s.connSem.
func (s *Locks) flushPending(conn lockConn) {
	s.mu.Lock()
	if s.conn != conn || len(s.pendingUnlock) == 0 {
		s.mu.Unlock()
		return
	}
	keys := make([]string, 0, len(s.pendingUnlock))
	for k := range s.pendingUnlock {
		keys = append(keys, k)
	}
	s.mu.Unlock()

	for _, k := range keys {
		opCtx, cancel := context.WithTimeout(context.Background(), s.opTimeout)
		err := conn.Unlock(opCtx, k)
		cancel()

		s.mu.Lock()
		if s.conn != conn {
			s.mu.Unlock()
			return
		}
		if err == nil {
			delete(s.pendingUnlock, k)
			s.mu.Unlock()
			continue
		}
		if conn.IsClosed() {
			s.dropSessionLocked()
			s.mu.Unlock()
			return
		}
		s.mu.Unlock()
	}
}

func (s *Locks) keepAlive(conn lockConn, stop <-chan struct{}) {
	t := time.NewTicker(s.pingEvery)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
		}
		select {
		case <-stop:
			return
		case s.connSem <- struct{}{}:
		}
		done := s.keepAliveTick(conn)
		<-s.connSem
		if done {
			return
		}
	}
}

func (s *Locks) keepAliveTick(conn lockConn) bool {
	s.mu.Lock()
	if s.conn != conn {
		s.mu.Unlock()
		return true
	}
	if len(s.held) == 0 {
		toClose := s.dropSessionLocked()
		s.mu.Unlock()
		if toClose != nil {
			s.closeConn(toClose)
		}
		return true
	}
	hasPending := len(s.pendingUnlock) > 0
	s.mu.Unlock()

	if hasPending {
		s.flushPending(conn)
		s.mu.Lock()
		if s.conn != conn {
			s.mu.Unlock()
			return true
		}
		if len(s.held) == 0 {
			toClose := s.dropSessionLocked()
			s.mu.Unlock()
			if toClose != nil {
				s.closeConn(toClose)
			}
			return true
		}
		s.mu.Unlock()
	}

	opCtx, cancel := context.WithTimeout(context.Background(), s.opTimeout)
	err := conn.Ping(opCtx)
	cancel()
	if err != nil {
		return s.forgetIfClosed(conn)
	}
	return false
}

// forgetIfClosed drops the session's connection if an error closed it, with
// every lock it held. A failed query on a live connection leaves its locks
// held, and closing it would end every one of them.
func (s *Locks) forgetIfClosed(conn lockConn) bool {
	if !conn.IsClosed() {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conn != conn {
		return true
	}
	s.dropSessionLocked()
	return true
}

func (s *Locks) dropSessionLocked() lockConn {
	conn := s.conn
	if s.keepAliveStop != nil {
		close(s.keepAliveStop)
		s.keepAliveStop = nil
	}
	s.conn = nil
	clear(s.held)
	clear(s.pendingUnlock)
	return conn
}

func (s *Locks) closeConn(conn lockConn) {
	ctx, cancel := context.WithTimeout(context.Background(), s.connectTimeout)
	defer cancel()
	_ = conn.Close(ctx)
}

// waitFor waits for key on a connection of its own, which then holds it;
// release closes the connection, which ends the lock.
func (s *Locks) waitFor(ctx context.Context, key string) (release func(), ok bool, err error) {
	// Reuse the 15-second connect budget for connect plus queueing, well below
	// media's one-minute settlement and 30-minute publication deadlines.
	waitCtx, cancel := context.WithTimeout(ctx, s.connectTimeout)
	defer cancel()
	conn, err := s.dialFunc(waitCtx)
	if err != nil {
		if errors.Is(waitCtx.Err(), context.DeadlineExceeded) {
			err = errors.Join(ErrContended, err)
		}
		return nil, false, connectError(err)
	}
	if err := conn.Lock(waitCtx, key); err != nil {
		s.closeConn(conn)
		if errors.Is(waitCtx.Err(), context.DeadlineExceeded) {
			err = errors.Join(ErrContended, err)
		}
		return nil, false, err
	}
	kaCtx, kaCancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(s.pingEvery)
		defer t.Stop()
		for {
			select {
			case <-kaCtx.Done():
				return
			case <-t.C:
				pingCtx, cancel := context.WithTimeout(kaCtx, s.opTimeout)
				_ = conn.Ping(pingCtx)
				cancel()
			}
		}
	}()
	var once sync.Once
	return func() {
		once.Do(func() {
			kaCancel()
			<-done
			s.closeConn(conn)
		})
	}, true, nil
}

// Resource refusals leave acquisition to the caller's existing retry path.
func connectError(err error) error {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		switch pe.Code {
		case "53300", "53000", "53100", "53200", "53400":
			return errors.Join(ErrContended, err)
		}
	}
	return err
}
