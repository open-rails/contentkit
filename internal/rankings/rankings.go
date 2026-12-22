// Package rankings stores and serves externally pushed ranking snapshots from
// PostgreSQL (ranking_snapshots) with optional Redis caching, plus pure
// PostgreSQL entity/tag similarity (Similar).
package rankings

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/open-rails/contentkit/discovery"
	"github.com/open-rails/contentkit/kinds"
)

// ErrInvalid is a request the rankings refuse.
var ErrInvalid = errors.New("rankings: invalid request")

// Site is a request's domain and language.
type Site struct{ Domain, Language string }

// List names a ranked list: a content kind's or an entity kind's.
type List struct {
	Kind     string
	Entities bool
}

// Options configure an Engine.
type Options struct {
	Pool *pgxpool.Pool
	// ReadPool is an optional read-only replica pool for snapshot and similarity
	// reads. Nil falls back to Pool.
	ReadPool *pgxpool.Pool
	Schema   string
	Tenant   string
	Kinds    kinds.Config
	// Redis shares ranking snapshots and similar lists across replicas; nil
	// keeps them per process.
	Redis  redis.UniversalClient
	Logger *slog.Logger
	Now    func() time.Time
}

// Engine serves pushed ranking snapshots and similar lists for one tenant.
type Engine struct {
	o     Options
	store store
	local localCache
	sizes sync.Map
}

// snapshotCacheTTL bounds cached snapshot payloads in Redis/memory; cursor
// pinned versions are also kept for supersededTTL so paging stays stable.
const (
	snapshotCacheTTL = 5 * time.Minute
	supersededTTL    = 2 * time.Hour
	genKey           = "snap:gen"
)

// New validates o.
func New(o Options) (*Engine, error) {
	if o.Pool == nil || strings.TrimSpace(o.Schema) == "" || strings.TrimSpace(o.Tenant) == "" {
		return nil, errors.New("rankings: Pool, Schema and Tenant are required")
	}
	if len(o.Kinds.Languages) == 0 {
		return nil, errors.New("rankings: Kinds needs a language")
	}
	if o.ReadPool == nil {
		o.ReadPool = o.Pool
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	e := &Engine{o: o}
	if o.Redis != nil {
		e.store = &redisStore{rdb: o.Redis, prefix: "contentkit:" + o.Tenant + ":"}
	} else {
		e.store = newMemoryStore(o.Now)
	}
	return e, nil
}

// Site is a request's site: the domain its host selects and language, else
// the first configured language.
func (e *Engine) Site(host, language string) Site {
	domain, _ := e.o.Kinds.DomainFor(host)
	if language = strings.TrimSpace(language); language == "" {
		language = e.o.Kinds.Languages[0]
	}
	return Site{Domain: domain.Name, Language: language}
}

// NormalizeSnapshotInput validates a push payload and returns the ordered items
// ready to persist.
func NormalizeSnapshotInput(in discovery.RankingSnapshotInput) ([]discovery.RankingSnapshotItem, error) {
	if len(in.Items) > 0 && len(in.ContentIDs) > 0 {
		return nil, fmt.Errorf("%w: provide either items or content_ids, not both", ErrInvalid)
	}
	if len(in.ContentIDs) > 0 {
		items := make([]discovery.RankingSnapshotItem, len(in.ContentIDs))
		for i, id := range in.ContentIDs {
			items[i] = discovery.RankingSnapshotItem{ContentID: id, Score: float64(len(in.ContentIDs) - i)}
		}
		return ValidateSnapshotItems(items)
	}
	return ValidateSnapshotItems(in.Items)
}

// ValidateSnapshotItems validates items for a ranking snapshot push.
func ValidateSnapshotItems(items []discovery.RankingSnapshotItem) ([]discovery.RankingSnapshotItem, error) {
	if len(items) > discovery.MaxRankingSnapshotItems {
		return nil, fmt.Errorf("%w: at most %d items per ranking snapshot", ErrInvalid, discovery.MaxRankingSnapshotItems)
	}
	seen := make(map[uuid.UUID]struct{}, len(items))
	out := make([]discovery.RankingSnapshotItem, len(items))
	for i, item := range items {
		id, err := uuid.Parse(strings.TrimSpace(item.ContentID))
		if err != nil {
			return nil, fmt.Errorf("%w: items[%d].content_id must be a valid UUID", ErrInvalid, i)
		}
		if _, dup := seen[id]; dup {
			return nil, fmt.Errorf("%w: duplicate content_id %s in ranking snapshot", ErrInvalid, id)
		}
		if math.IsNaN(item.Score) || math.IsInf(item.Score, 0) {
			return nil, fmt.Errorf("%w: items[%d].score must be finite", ErrInvalid, i)
		}
		seen[id] = struct{}{}
		out[i] = discovery.RankingSnapshotItem{ContentID: id.String(), Score: item.Score}
	}
	return out, nil
}

// PutSnapshot atomically replaces (app_id, key) rows in ranking_snapshots and
// invalidates cached snapshots across replicas.
func (e *Engine) PutSnapshot(ctx context.Context, rawKey string, items []discovery.RankingSnapshotItem) error {
	key, err := ValidKey(rawKey)
	if err != nil {
		return err
	}
	validated, err := ValidateSnapshotItems(items)
	if err != nil {
		return err
	}
	now := e.now()
	table := e.table("ranking_snapshots")
	// DELETE needs a fresh snapshot after waiting for the previous writer.
	err = pgx.BeginTxFunc(ctx, e.o.Pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`,
			"contentkit:rankings:"+e.o.Schema+"\x1f"+e.o.Tenant+"\x1f"+key); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM `+table+` WHERE app_id = $1 AND ranking_key = $2`, e.o.Tenant, key); err != nil {
			return err
		}
		if len(validated) == 0 {
			return nil
		}
		ids := make([]uuid.UUID, len(validated))
		orders := make([]int32, len(validated))
		scores := make([]float64, len(validated))
		for i, item := range validated {
			ids[i] = uuid.MustParse(item.ContentID)
			orders[i] = int32(i)
			scores[i] = item.Score
		}
		_, err := tx.Exec(ctx, `INSERT INTO `+table+` (app_id, ranking_key, content_id, rank_order, score, updated_at)
SELECT $1, $2, u.content_id, u.rank_order, u.score, $6
FROM unnest($3::uuid[], $4::int[], $5::float8[]) AS u(content_id, rank_order, score)`,
			e.o.Tenant, key, ids, orders, scores, now)
		return err
	})
	if err != nil {
		return fmt.Errorf("rankings: put snapshot %q: %w", key, err)
	}
	e.invalidateSnapshots(ctx)
	return nil
}

// CandidateKeys returns the snapshot keys consulted for (site, list, window) in
// precedence order, most specific first.
func CandidateKeys(site Site, list List, window string) []string {
	var raw []string
	if list.Entities {
		prefix := "entities:" + list.Kind
		if site.Domain != "" && site.Language != "" {
			raw = append(raw, prefix+":"+window+":"+site.Domain+":"+site.Language)
		}
		if site.Domain != "" {
			raw = append(raw, prefix+":"+window+":"+site.Domain)
		}
		if site.Language != "" {
			raw = append(raw, prefix+":"+window+":"+site.Language)
		}
		raw = append(raw, prefix+":"+window, prefix)
	} else {
		if list.Kind != "" {
			if site.Domain != "" && site.Language != "" {
				raw = append(raw, list.Kind+":"+window+":"+site.Domain+":"+site.Language)
			}
			if site.Domain != "" {
				raw = append(raw, list.Kind+":"+window+":"+site.Domain)
			}
			if site.Language != "" {
				raw = append(raw, list.Kind+":"+window+":"+site.Language)
			}
			raw = append(raw, list.Kind+":"+window)
			if !strings.HasPrefix(window, "popular") {
				raw = append(raw, list.Kind+":popular_"+window, list.Kind+":popular:"+window)
			}
		}
		raw = append(raw, window)
		if !strings.HasPrefix(window, "popular") {
			raw = append(raw, "popular_"+window, "popular:"+window)
		}
		if window == DefaultWindow {
			raw = append(raw, "popular")
		}
	}
	out := make([]string, 0, len(raw))
	for _, k := range raw {
		if k != "" && !slices.Contains(out, k) {
			out = append(out, k)
		}
	}
	return out
}

// Ranking returns the highest-precedence non-empty snapshot for (site, list,
// window), or an empty unready Ranking when none exists. When version is set, a
// cached snapshot of that version is returned first so cursor pagination stays
// stable across snapshot replacements.
func (e *Engine) Ranking(ctx context.Context, site Site, window string, list List, version string) (*Ranking, error) {
	if err := e.checkList(list); err != nil {
		return nil, err
	}
	w, err := ParseWindow(window)
	if err != nil {
		return nil, err
	}
	if version != "" {
		if r, err := e.loadCached(ctx, versionKey(version), version); err == nil && r != nil {
			return r, nil
		}
	}
	candidates := CandidateKeys(site, list, w)
	gen := e.snapshotGen(ctx)
	cacheKey := snapshotCacheKey(gen, candidates)
	if r, err := e.loadCached(ctx, cacheKey, cacheKey); err == nil && r != nil {
		return r, nil
	}
	r, err := e.loadSnapshotFromDB(ctx, candidates)
	if err != nil {
		return nil, err
	}
	if r.Ready {
		r.Version = cacheKey
		encoded := encodeRanking(r)
		e.local.put(cacheKey, r)
		if err := e.store.set(ctx, cacheKey, encoded, snapshotCacheTTL); err != nil {
			e.o.Logger.WarnContext(ctx, "rankings: cache write failed; serving snapshot directly", "err", err)
		} else {
			_ = e.store.set(ctx, versionKey(r.Version), encoded, supersededTTL)
		}
	}
	return r, nil
}

func (e *Engine) loadSnapshotFromDB(ctx context.Context, candidates []string) (*Ranking, error) {
	if len(candidates) == 0 {
		return &Ranking{}, nil
	}
	table := e.table("ranking_snapshots")
	rows, err := e.o.ReadPool.Query(ctx, `WITH chosen AS (
 SELECT ranking_key FROM `+table+`
 WHERE app_id = $1 AND ranking_key = ANY($2::text[])
 GROUP BY ranking_key
 ORDER BY array_position($2::text[], ranking_key)
 LIMIT 1
)
SELECT s.content_id::text, s.score, s.updated_at
FROM `+table+` s
JOIN chosen c ON c.ranking_key = s.ranking_key
WHERE s.app_id = $1
ORDER BY s.rank_order ASC, s.content_id ASC`, e.o.Tenant, candidates)
	if err != nil {
		return nil, fmt.Errorf("rankings: read snapshot: %w", err)
	}
	defer rows.Close()
	r := &Ranking{positions: &positions{}}
	for rows.Next() {
		var id string
		var score float64
		var updatedAt time.Time
		if err := rows.Scan(&id, &score, &updatedAt); err != nil {
			return nil, fmt.Errorf("rankings: scan snapshot: %w", err)
		}
		r.IDs = append(r.IDs, id)
		r.Stats = append(r.Stats, Stat{Score: score})
		if updatedAt.After(r.UpdatedAt) {
			r.UpdatedAt = updatedAt.UTC()
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("rankings: read snapshot: %w", err)
	}
	r.Ready = len(r.IDs) > 0
	return r, nil
}

func (e *Engine) checkList(l List) error {
	if l.Entities {
		if _, ok := e.o.Kinds.EntityKinds[l.Kind]; !ok {
			return fmt.Errorf("%w: entity kind %q is not configured", ErrInvalid, l.Kind)
		}
		return nil
	}
	if _, ok := e.o.Kinds.Kinds[l.Kind]; !ok {
		return fmt.Errorf("%w: kind %q is not configured", ErrInvalid, l.Kind)
	}
	return nil
}

func (e *Engine) snapshotGen(ctx context.Context) string {
	raw, ok, err := e.store.get(ctx, genKey)
	if err != nil || !ok || len(raw) == 0 {
		return "0"
	}
	return string(raw)
}

func (e *Engine) invalidateSnapshots(ctx context.Context) {
	e.local.clear()
	nonce := make([]byte, 8)
	_, _ = rand.Read(nonce)
	gen := hex.EncodeToString(nonce)
	if err := e.store.set(ctx, genKey, []byte(gen), 0); err != nil {
		e.o.Logger.WarnContext(ctx, "rankings: failed to bump snapshot generation in cache", "err", err)
	}
}

func snapshotCacheKey(gen string, candidates []string) string {
	h := sha256.New()
	for _, k := range candidates {
		h.Write([]byte(k))
		h.Write([]byte{0})
	}
	return "snap:" + gen + ":" + hex.EncodeToString(h.Sum(nil))[:16]
}

func versionKey(version string) string { return "ver:" + version }

func (e *Engine) loadCached(ctx context.Context, key, version string) (*Ranking, error) {
	if r := e.local.get(key); r != nil {
		return r, nil
	}
	data, ok, err := e.store.get(ctx, key)
	if err != nil || !ok {
		return nil, err
	}
	r, err := decodeRanking(data, version)
	if err != nil {
		return nil, err
	}
	e.local.put(key, r)
	return r, nil
}

func (e *Engine) table(name string) string { return pgx.Identifier{e.o.Schema, name}.Sanitize() }

func (e *Engine) now() time.Time { return e.o.Now().UTC() }

// Now is the engine's clock.
func (e *Engine) Now() time.Time { return e.now() }
