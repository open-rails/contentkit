package rankings

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

// store holds encoded ranking snapshots and similar lists, shared through Redis
// or per process.
type store interface {
	get(ctx context.Context, key string) ([]byte, bool, error)
	// set stores value for ttl; 0 keeps it without expiry.
	set(ctx context.Context, key string, value []byte, ttl time.Duration) error
	del(ctx context.Context, keys ...string) error
}

type redisStore struct {
	rdb    redis.UniversalClient
	prefix string
}

func (r *redisStore) get(ctx context.Context, key string) ([]byte, bool, error) {
	b, err := r.rdb.Get(ctx, r.prefix+key).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, false, nil
	}
	return b, err == nil, err
}

func (r *redisStore) set(ctx context.Context, key string, value []byte, ttl time.Duration) error {
	return r.rdb.Set(ctx, r.prefix+key, value, ttl).Err()
}

func (r *redisStore) del(ctx context.Context, keys ...string) error {
	if len(keys) == 0 {
		return nil
	}
	prefixed := make([]string, len(keys))
	for i, k := range keys {
		prefixed[i] = r.prefix + k
	}
	return r.rdb.Del(ctx, prefixed...).Err()
}

type memoryEntry struct {
	value   []byte
	expires time.Time
}

type memoryStore struct {
	mu   sync.Mutex
	now  func() time.Time
	data map[string]memoryEntry
}

func newMemoryStore(now func() time.Time) *memoryStore {
	return &memoryStore{now: now, data: map[string]memoryEntry{}}
}

func (m *memoryStore) get(_ context.Context, key string) ([]byte, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.data[key]
	if !ok || !e.expires.IsZero() && !m.now().Before(e.expires) {
		delete(m.data, key)
		return nil, false, nil
	}
	return e.value, true, nil
}

func (m *memoryStore) set(_ context.Context, key string, value []byte, ttl time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	for k, e := range m.data {
		if !e.expires.IsZero() && !now.Before(e.expires) {
			delete(m.data, k)
		}
	}
	e := memoryEntry{value: value}
	if ttl > 0 {
		e.expires = now.Add(ttl)
	}
	m.data[key] = e
	return nil
}

func (m *memoryStore) del(_ context.Context, keys ...string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, k := range keys {
		delete(m.data, k)
	}
	return nil
}

// Ranking is one ranked list, in pushed rank_order: the contents or entities of
// a snapshot. A list shows them in order, then everything outside the snapshot
// in the list's own fallback order (newest first for contents, count desc for
// entities).
type Ranking struct {
	// Version names this snapshot version so a cursor carrying it keeps paging
	// stably across concurrent updates while cached.
	Version   string
	UpdatedAt time.Time
	// Ready is false when no snapshot exists for the requested key(s).
	Ready bool
	IDs   []string
	Stats []Stat

	positions *positions
}

type positions struct {
	once  sync.Once
	index map[string]int
}

// Stat is one entry's pushed score.
type Stat struct {
	Score float64
}

// Position is id's place in r; false when r does not rank it.
func (r *Ranking) Position(id string) (int, bool) {
	if r == nil || r.positions == nil {
		return 0, false
	}
	p := r.positions
	p.once.Do(func() {
		p.index = make(map[string]int, len(r.IDs))
		for i, id := range r.IDs {
			p.index[id] = i
		}
	})
	i, ok := p.index[id]
	return i, ok
}

const rankingMagic = "CKR2"

func encodeRanking(r *Ranking) []byte {
	var b bytes.Buffer
	b.WriteString(rankingMagic)
	ready := byte(0)
	if r.Ready {
		ready = 1
	}
	b.WriteByte(ready)
	_ = binary.Write(&b, binary.LittleEndian, r.UpdatedAt.UnixMilli())
	_ = binary.Write(&b, binary.LittleEndian, uint32(len(r.IDs)))
	for i, id := range r.IDs {
		u := uuid.MustParse(id)
		b.Write(u[:])
		_ = binary.Write(&b, binary.LittleEndian, r.Stats[i].Score)
	}
	return b.Bytes()
}

const entryBytes = 16 + 8

func decodeRanking(data []byte, version string) (*Ranking, error) {
	bad := fmt.Errorf("rankings: cached ranking %s is malformed", version)
	head := len(rankingMagic) + 1 + 8 + 4
	if len(data) < head || string(data[:len(rankingMagic)]) != rankingMagic {
		return nil, bad
	}
	r := &Ranking{Version: version, Ready: data[len(rankingMagic)] == 1, positions: &positions{}}
	p := len(rankingMagic) + 1
	r.UpdatedAt = time.UnixMilli(int64(binary.LittleEndian.Uint64(data[p:]))).UTC()
	n := int(binary.LittleEndian.Uint32(data[p+8:]))
	p = head
	if len(data) != head+n*entryBytes {
		return nil, bad
	}
	r.IDs, r.Stats = make([]string, n), make([]Stat, n)
	for i := range n {
		u, _ := uuid.FromBytes(data[p : p+16])
		r.IDs[i] = u.String()
		r.Stats[i] = Stat{Score: math.Float64frombits(binary.LittleEndian.Uint64(data[p+16:]))}
		p += entryBytes
	}
	return r, nil
}

// localCache keeps decoded rankings in process.
type localCache struct {
	mu      sync.Mutex
	entries map[string]*Ranking
	order   []string
}

const localEntries = 64

func (c *localCache) get(key string) *Ranking {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.entries[key]
}

func (c *localCache) put(key string, r *Ranking) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = map[string]*Ranking{}
	}
	if _, ok := c.entries[key]; !ok {
		c.order = append(c.order, key)
	}
	c.entries[key] = r
	for len(c.order) > localEntries {
		delete(c.entries, c.order[0])
		c.order = c.order[1:]
	}
}

func (c *localCache) clear() {
	c.mu.Lock()
	c.entries = nil
	c.order = nil
	c.mu.Unlock()
}
