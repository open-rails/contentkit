// Package workqueue is the host's side of the media worker (media/worker):
// the River schema it drains in the host database, insert-only enqueueing and
// cancelling of its jobs, and processing progress for the read API. It needs
// neither ffmpeg nor libvips, so hosts that only presign, commit and read link
// it instead of the worker.
package workqueue

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"math"
	"regexp"
	"time"

	mediastore "github.com/open-rails/contentkit/internal/mediastore"
	"github.com/open-rails/contentkit/internal/migrations"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	riverhelpers "github.com/open-rails/helpers/river"
	"github.com/open-rails/migratekit"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivertype"

	"github.com/open-rails/contentkit/contentref"
	"github.com/open-rails/contentkit/media"
)

// The worker's jobs live in their own River schema in the host database, so
// the heavy worker never joins (or wins leadership of) the host's River
// client. Each host names its schema (e.g. "doujins_media_worker"): hosts
// sharing a database must not share one, or one host's worker takes the
// other's jobs. Queue names are fixed within a schema.
const (
	IngestQueue     = "media_ingest"      // staged placement and ZIP expansion before renditions
	DerivativeQueue = "media_derivatives" // image and video outputs for one media item
	MaxAttempts     = 5
	// MaxRescues bounds the attempts River rescued after a hard kill. A
	// crash may be another job's in the same process, so rescues spend none
	// of MaxAttempts, but work that keeps killing its worker still fails.
	MaxRescues = 10
	// River counts a rescued hard kill before Work can restore the attempt.
	// Workers enforce MaxAttempts and MaxRescues inside Work instead.
	riverMaxAttempts      = 32767
	DerivativeMaxAttempts = riverMaxAttempts
)

//go:embed migrations/*.sql
var migrationFiles embed.FS

// ledgerApp is the worker storage's migratekit identity.
const ledgerApp = "contentkit-media-worker"

var schemaName = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`)

// ValidSchema requires a lowercase Postgres identifier for the worker's schema.
func ValidSchema(schema string) error {
	if !schemaName.MatchString(schema) {
		return fmt.Errorf("media/workqueue: schema %q must be a lowercase identifier (e.g. \"doujins_media_worker\")", schema)
	}
	return nil
}

// Migrate creates the worker schema and applies River and video-run migrations.
// Hosts run it in their explicit migration step; Validate is read-only. A
// schema a newer release migrated further is left as it is.
func Migrate(ctx context.Context, pool *pgxpool.Pool, schema string, log *slog.Logger) error {
	if err := ValidSchema(schema); err != nil {
		return err
	}
	if err := riverhelpers.ApplyMigrations(ctx, pool, riverhelpers.MigrationOptions{Schema: schema}); err != nil {
		return err
	}
	if _, err := pool.Exec(ctx, `CREATE INDEX IF NOT EXISTS river_job_schedule_due_idx ON `+jobs(schema)+
		` (scheduled_at, priority, id) WHERE state IN ('retryable', 'scheduled')`); err != nil {
		return err
	}
	scripts, err := fs.Sub(migrationFiles, "migrations")
	if err != nil {
		return err
	}
	baseline, err := migratekit.Load(scripts, ".")
	if err != nil {
		return fmt.Errorf("media/workqueue: load migrations: %w", err)
	}
	db := stdlib.OpenDBFromPool(pool)
	defer db.Close()
	return migrations.Apply(ctx, db, log, ledgerApp, schema, baseline)
}

// jobs is the schema's river_job table.
func jobs(schema string) string { return pgx.Identifier{schema, "river_job"}.Sanitize() }

// IngestArgs places an item's staged uploads (media.Manifests.Place), then
// enqueues its processing: media.ProcessJob's fields.
type IngestArgs struct {
	Ref    contentref.ContentRef `json:"ref"`
	Preset string                `json:"preset,omitempty"`
	Force  bool                  `json:"force,omitempty"`
	Class  media.VideoJobClass   `json:"class,omitempty"`
	After  int64                 `json:"after,omitempty"` // the running job this one follows
}

func (IngestArgs) Kind() string { return "contentkit_media_ingest" }

func (a IngestArgs) FollowUp(id int64) river.JobArgs { a.After = id; return a }

// DerivativeArgs generates all configured image/video outputs for one media
// item. Video conversion can yield the same job between durable chunks.
type DerivativeArgs struct {
	Ref    contentref.ContentRef `json:"ref"`
	Preset string                `json:"preset,omitempty"`
	Force  bool                  `json:"force,omitempty"`
	Editor bool                  `json:"editor,omitempty"`
	Class  media.VideoJobClass   `json:"class,omitempty"`
	After  int64                 `json:"after,omitempty"`
}

func (DerivativeArgs) Kind() string                      { return "contentkit_media_derivatives" }
func (a DerivativeArgs) FollowUp(id int64) river.JobArgs { a.After = id; return a }

var ProcessingKinds = []string{DerivativeArgs{}.Kind()}

// Queue is the host's insert-only client for the worker's jobs; it is the
// uploads' media.ProcessQueue.
type Queue struct {
	client  *river.Client[pgx.Tx]
	pool    *pgxpool.Pool
	kinds   *mediastore.Registry
	schema  string
	account *Queue
}

var _ mediastore.ProcessQueue = (*Queue)(nil)

// New is the host's queue into its worker schema (see ValidSchema).
func New(pool *pgxpool.Pool, kinds *mediastore.Registry, schema string) (*Queue, error) {
	if pool == nil || kinds == nil {
		return nil, errors.New("media/workqueue: Queue needs a pool and a Registry")
	}
	if err := ValidSchema(schema); err != nil {
		return nil, err
	}
	c, err := river.NewClient(riverpgxv5.New(pool), &river.Config{Schema: schema})
	if err != nil {
		return nil, err
	}
	return &Queue{client: c, pool: pool, kinds: kinds, schema: schema}, nil
}

// Schema is the worker schema the queue inserts into.
func (q *Queue) Schema() string { return q.schema }

// Enqueue asks the worker to process job: one derivative job handles every producer family of the
// kind (or selected preset). Ingest runs first for staged uploads. Equal pending
// work coalesces; a running attempt receives a follow-up for newer changes.
func (q *Queue) Enqueue(ctx context.Context, job mediastore.ProcessJob) error {
	q = q.forRef(job.Ref)
	return q.enqueue(ctx, q.client.Insert, job)
}

// EnqueueTx enqueues in the host's transaction.
func (q *Queue) EnqueueTx(ctx context.Context, tx pgx.Tx, job mediastore.ProcessJob) error {
	q = q.forRef(job.Ref)
	return q.enqueue(ctx, func(ctx context.Context, args river.JobArgs, o *river.InsertOpts) (*rivertype.JobInsertResult, error) {
		return q.client.InsertTx(ctx, tx, args, o)
	}, job)
}

// Families are the producer families a kind's presets (or one preset) use.
type Families struct{ Image, Video bool }

// FamiliesOf maps k's presets (only preset, when set) to producer families.
func FamiliesOf(k *mediastore.RegisteredKind, preset string) Families {
	var f Families
	for _, p := range k.Private {
		if preset != "" && p.Name != preset {
			continue
		}
		f.Image = f.Image || p.Image != nil
		f.Video = f.Video || p.HLS != nil || p.Subtitles != nil
	}
	for _, p := range k.Public {
		f.Image = f.Image || preset == "" || p.Name == preset
	}
	for _, u := range k.Uploads {
		f.Video = f.Video || u.Frames != "" && preset == ""
	}
	return f
}

func (q *Queue) enqueue(ctx context.Context, insert mediastore.InsertFunc, job mediastore.ProcessJob) error {
	if job.Class != "" && job.Class != media.VideoBackfill {
		return fmt.Errorf("media/workqueue: invalid video job class %q", job.Class)
	}
	item, err := q.kinds.Item(job.Ref)
	if err != nil {
		return err
	}
	opts := DerivativeInsertOpts(job.Class)
	if job.Place {
		opts.Queue, opts.MaxAttempts = IngestQueue, riverMaxAttempts
		return mediastore.InsertOnce(ctx, insert, IngestArgs{Ref: job.Ref, Preset: job.Preset, Force: job.Force, Class: job.Class}, *opts)
	}
	f := FamiliesOf(item.Kind(), job.Preset)
	if !f.Image && !f.Video && !job.Editor && item.Kind().Master.Identity() {
		return nil
	}
	return mediastore.InsertOnce(ctx, insert, DerivativeArgs{Ref: job.Ref, Preset: job.Preset, Force: job.Force, Editor: job.Editor, Class: job.Class}, *opts)
}

// DerivativeInsertOpts keep interactive uploads ahead of backfills.
func DerivativeInsertOpts(class media.VideoJobClass) *river.InsertOpts {
	priority := 1
	if class == media.VideoBackfill {
		priority = 4
	}
	return &river.InsertOpts{Queue: DerivativeQueue, Priority: priority, MaxAttempts: DerivativeMaxAttempts}
}

// Cancel cancels ref's queued and running image and video jobs, every stage.
// Running workers stop cooperatively after commit; cancellation alone does
// not fence writes already in flight. It returns how many jobs it cancelled.
func (q *Queue) Cancel(ctx context.Context, ref contentref.ContentRef) (int, error) {
	q = q.forRef(ref)
	var count int
	err := pgx.BeginFunc(ctx, q.pool, func(tx pgx.Tx) error {
		var err error
		count, err = q.CancelTx(ctx, tx, ref)
		return err
	})
	return count, err
}

// CancelTx cancels jobs and encode runs in the caller's transaction. River's
// cancellation notification is delivered only after commit. A recovery
// receipt and replacement EnqueueTx can be written in this same transaction.
func (q *Queue) CancelTx(ctx context.Context, tx pgx.Tx, ref contentref.ContentRef) (int, error) {
	q = q.forRef(ref)
	match, err := RefMatch(ref)
	if err != nil {
		return 0, err
	}
	refJSON, err := json.Marshal(ref)
	if err != nil {
		return 0, err
	}
	// Lock runs in a stable order before cancelling their owning jobs.
	runs := pgx.Identifier{q.schema, "encode_run"}.Sanitize()
	if _, err := tx.Exec(ctx, `WITH targets AS MATERIALIZED (
SELECT id FROM `+runs+`
WHERE ref = $1 AND state IN ('planned', 'encoding', 'assembling')
ORDER BY file_name, source_name, source_etag, spec, rung, id FOR UPDATE
)
UPDATE `+runs+` AS r SET state = 'cancelled', updated_at = now()
FROM targets WHERE r.id = targets.id`, refJSON); err != nil {
		return 0, err
	}
	rows, err := tx.Query(ctx, `SELECT id FROM `+jobs(q.schema)+`
WHERE kind = ANY($1) AND args @> $2 AND args->'ref' = $2::jsonb->'ref' AND state IN ('available', 'pending', 'retryable', 'running', 'scheduled')
ORDER BY id`,
		[]string{IngestArgs{}.Kind(), DerivativeArgs{}.Kind()}, match)
	if err != nil {
		return 0, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return 0, err
	}
	for _, id := range ids {
		if _, err := q.client.JobCancelTx(ctx, tx, id); err != nil && !errors.Is(err, river.ErrNotFound) {
			return 0, err
		}
	}
	return len(ids), nil
}

// RefMatch is the jsonb a job query matches ref's jobs by: args contain it,
// and args' ref equals its ref exactly (a content's item is not its versions').
func RefMatch(ref contentref.ContentRef) ([]byte, error) {
	return json.Marshal(map[string]any{"ref": ref})
}

// Progress lives on the running video job's row (metadata.contentkit_progress):
// no extra table, it dies with the job, and a job River rescues from a dead
// worker stops being read as running.
const progressKey = "contentkit_progress"

// SetProgress records a running job's per-file progress (the worker's reports).
func SetProgress(ctx context.Context, pool *pgxpool.Pool, schema string, id int64, files map[string]media.EncodeProgress) error {
	b, err := json.Marshal(files)
	if err != nil {
		return err
	}
	_, err = pool.Exec(ctx, `UPDATE `+jobs(schema)+` SET metadata = jsonb_set(metadata, '{`+progressKey+`}', $2) WHERE id = $1 AND state = 'running'`, id, b)
	return err
}

// ClearProgress drops a finished job's progress.
func ClearProgress(ctx context.Context, pool *pgxpool.Pool, schema string, id int64) error {
	_, err := pool.Exec(ctx, `UPDATE `+jobs(schema)+` SET metadata = metadata - '`+progressKey+`' WHERE id = $1`, id)
	return err
}

// stalledAfter marks a running job's progress stale: reports come at least
// every few seconds while ffmpeg or a transfer runs.
const stalledAfter = time.Minute

// NewProgressSource reads job and per-rung progress from the host's worker
// schema for media.ReaderOptions.Progress.
func NewProgressSource(pool *pgxpool.Pool, schema string) (mediastore.ProgressSource, error) {
	if err := ValidSchema(schema); err != nil {
		return nil, err
	}
	return &progressSource{pool: pool, now: time.Now, sql: `
SELECT j.state, j.metadata->'` + progressKey + `',
  CASE WHEN j.state = 'available' THEN 1 + (SELECT count(*) FROM ` + jobs(schema) + ` a
    WHERE a.state = 'available' AND a.queue = j.queue AND (a.priority, a.scheduled_at, a.id) < (j.priority, j.scheduled_at, j.id)) END
FROM ` + jobs(schema) + ` j
WHERE j.kind = ANY($1) AND j.args @> $2 AND j.args->'ref' = $2::jsonb->'ref'
  AND j.state IN ('available', 'pending', 'retryable', 'running', 'scheduled')
ORDER BY j.id`, runSQL: `
SELECT DISTINCT ON (r.file_name) r.file_name, r.state,
  (SELECT count(*) FROM ` + pgx.Identifier{schema, "encode_run"}.Sanitize() + ` prior
    WHERE prior.ref = r.ref AND prior.file_name = r.file_name AND prior.source_name = r.source_name
      AND prior.source_etag = r.source_etag AND prior.spec = r.spec AND prior.rung <= r.rung),
  (SELECT count(*) FROM ` + pgx.Identifier{schema, "encode_run"}.Sanitize() + ` all_rungs
    WHERE all_rungs.ref = r.ref AND all_rungs.file_name = r.file_name AND all_rungs.source_name = r.source_name
      AND all_rungs.source_etag = r.source_etag AND all_rungs.spec = r.spec),
  COALESCE((SELECT sum(end_ms - start_ms) FROM ` + pgx.Identifier{schema, "encode_chunk"}.Sanitize() + `
    WHERE run_id = r.id AND state = 'done'), 0),
  COALESCE((SELECT max(end_ms) FROM ` + pgx.Identifier{schema, "encode_chunk"}.Sanitize() + `
    WHERE run_id = r.id), 0),
  EXISTS (SELECT 1 FROM ` + jobs(schema) + ` j WHERE j.kind = $2 AND j.args @> $3 AND j.args->'ref' = $1::jsonb AND j.state = 'running')
FROM ` + pgx.Identifier{schema, "encode_run"}.Sanitize() + ` r
WHERE r.ref = $1 AND r.state IN ('planned', 'encoding', 'assembling')
ORDER BY r.file_name, r.rung`}, nil
}

type progressSource struct {
	pool   *pgxpool.Pool
	now    func() time.Time
	sql    string
	runSQL string
}

func (s *progressSource) EncodeProgress(ctx context.Context, ref contentref.ContentRef) (media.EncodeStatus, error) {
	var st media.EncodeStatus
	match, err := RefMatch(ref)
	if err != nil {
		return st, err
	}
	now := s.now()
	if err := s.loadJobProgress(ctx, match, now, &st); err != nil {
		return st, err
	}
	if err := s.loadRunProgress(ctx, ref, match, now, &st); err != nil {
		return st, err
	}
	return st, nil
}

func (s *progressSource) loadJobProgress(ctx context.Context, match []byte, now time.Time, st *media.EncodeStatus) error {
	rows, err := s.pool.Query(ctx, s.sql, ProcessingKinds, match)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var state string
		var raw []byte
		var position *int64
		if err := rows.Scan(&state, &raw, &position); err != nil {
			return err
		}
		if state == "running" {
			mergeRunningProgress(st, raw, now)
			continue
		}
		mergeQueuedProgress(st, position, now)
	}
	return rows.Err()
}

func mergeRunningProgress(st *media.EncodeStatus, raw []byte, now time.Time) {
	// Duplicate video jobs may be running; each reports its own files.
	var files map[string]media.EncodeProgress
	if len(raw) == 0 || json.Unmarshal(raw, &files) != nil {
		return
	}
	for n, p := range files {
		if now.Sub(time.UnixMilli(p.At)) > stalledAfter {
			p.Stalled, p.ETA, p.Speed = true, 0, 0
		}
		if n == media.ItemProgressKey {
			if st.Item == nil {
				st.Item = &p
			}
			continue
		}
		if _, ok := st.Files[n]; ok {
			continue
		}
		if st.Files == nil {
			st.Files = map[string]media.EncodeProgress{}
		}
		st.Files[n] = p
	}
}

func mergeQueuedProgress(st *media.EncodeStatus, position *int64, now time.Time) {
	q := media.EncodeProgress{Phase: media.PhaseQueued, At: now.UnixMilli()}
	if position != nil {
		q.QueuePosition = int(*position)
	}
	if st.Queued == nil || q.QueuePosition > 0 && (st.Queued.QueuePosition == 0 || q.QueuePosition < st.Queued.QueuePosition) {
		st.Queued = &q
	}
}

func (s *progressSource) loadRunProgress(ctx context.Context, ref contentref.ContentRef, match []byte, now time.Time, st *media.EncodeStatus) error {
	refJSON, err := json.Marshal(ref)
	if err != nil {
		return err
	}
	runs, err := s.pool.Query(ctx, s.runSQL, refJSON, (DerivativeArgs{}).Kind(), match)
	if err != nil {
		return err
	}
	defer runs.Close()
	for runs.Next() {
		var name, state string
		var stage, stages, doneMS, totalMS int64
		var running bool
		if err := runs.Scan(&name, &state, &stage, &stages, &doneMS, &totalMS, &running); err != nil {
			return err
		}
		mergeRunProgress(st, name, state, stage, stages, doneMS, totalMS, running, now)
	}
	return runs.Err()
}

func mergeRunProgress(st *media.EncodeStatus, name, state string, stage, stages, doneMS, totalMS int64, running bool, now time.Time) {
	phase := media.PhaseQueued
	switch {
	case state == "assembling":
		phase = media.PhasePublishing
	case running:
		phase = media.PhaseEncoding
	}
	p := media.EncodeProgress{Phase: phase, At: now.UnixMilli(), Stage: int(stage), Stages: int(stages)}
	if totalMS > 0 {
		p.SegmentsTotal = int((totalMS + 3999) / 4000)
		p.SegmentsDone = min(p.SegmentsTotal, int(doneMS/4000))
		p.Percent = min(99, 100*float64(doneMS)/float64(totalMS))
	}
	if live, ok := st.Files[name]; ok {
		overlayLiveProgress(&p, live, doneMS, totalMS)
	}
	if st.Files == nil {
		st.Files = make(map[string]media.EncodeProgress)
	}
	st.Files[name] = p
}

func overlayLiveProgress(p *media.EncodeProgress, live media.EncodeProgress, doneMS, totalMS int64) {
	p.Phase, p.At, p.Speed, p.ETA, p.Stalled = live.Phase, live.At, live.Speed, live.ETA, live.Stalled
	if totalMS <= 0 {
		return
	}
	activeMS := min(max(0, totalMS-doneMS), int64(live.SegmentsDone)*4000)
	p.SegmentsDone = min(p.SegmentsTotal, int((doneMS+activeMS)/4000))
	if doneMS+activeMS == totalMS {
		p.SegmentsDone = p.SegmentsTotal
	}
	p.Percent = min(99, 100*float64(doneMS+activeMS)/float64(totalMS))
	if live.Phase == media.PhaseEncoding && live.Speed > 0 {
		p.ETA = math.Ceil(float64(totalMS-doneMS-activeMS) / 1000 / live.Speed)
	}
}

// NewWithAccounts routes account jobs to the shared tenant queue schema.
func NewWithAccounts(pool *pgxpool.Pool, kinds *mediastore.Registry, schema, accounts string) (*Queue, error) {
	q, err := New(pool, kinds, schema)
	if err != nil {
		return nil, err
	}
	if accounts != "" && accounts != schema {
		q.account, err = New(pool, kinds, accounts)
	}
	return q, err
}
func (q *Queue) forRef(ref contentref.ContentRef) *Queue {
	if q.account != nil && q.kinds.IsAccount(ref) {
		return q.account
	}
	return q
}

// NewProgressSourceWithAccounts reads the same queue selected for writes.
func NewProgressSourceWithAccounts(pool *pgxpool.Pool, reg *mediastore.Registry, schema, accounts string) (mediastore.ProgressSource, error) {
	app, err := NewProgressSource(pool, schema)
	if err != nil || accounts == "" || accounts == schema {
		return app, err
	}
	account, err := NewProgressSource(pool, accounts)
	if err != nil {
		return nil, err
	}
	return routedProgress{reg, app, account}, nil
}

type routedProgress struct {
	reg          *mediastore.Registry
	app, account mediastore.ProgressSource
}

func (r routedProgress) EncodeProgress(ctx context.Context, ref contentref.ContentRef) (media.EncodeStatus, error) {
	if r.reg.IsAccount(ref) {
		return r.account.EncodeProgress(ctx, ref)
	}
	return r.app.EncodeProgress(ctx, ref)
}
