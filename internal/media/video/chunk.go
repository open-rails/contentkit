package video

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"time"

	mediastore "github.com/open-rails/contentkit/internal/mediastore"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"golang.org/x/sync/errgroup"

	"github.com/open-rails/contentkit/internal/media/workqueue"
	"github.com/open-rails/contentkit/media"
)

// encodeChunk checkpoints one bounded range; its owning video job resumes it.
func (c WorkerConfig) encodeChunk(ctx context.Context, run encodeRun, ch encodeChunk, jobID int64) error {
	e := c.Encoder
	if ch.Output != nil {
		return nil
	}
	w, ok, err := c.current(ctx, run)
	if err != nil {
		return err
	}
	if !ok {
		return c.cancelRun(ctx, run.ID)
	}
	r := slices.IndexFunc(w.stages, func(r rung) bool { return r.n == run.Rung })
	if r < 0 {
		return c.cancelRun(ctx, run.ID)
	}
	if ch.Ordinal > 0 && w.pl.emptyTail(ch.StartMS, ch.EndMS) {
		return c.foldTail(ctx, run.ID, ch)
	}
	url, err := e.store.PresignGet(ctx, w.key, 2*time.Hour)
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp(e.c.TempDir, tempPattern)
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	progress := newProgress(ctx, c.report(jobID), e.c.ProgressInterval, time.Now, nil)
	fp := progress.file(run.File)
	defer progress.done(run.File)
	fp.probed(float64(ch.EndMS-ch.StartMS)/1000, dir)
	codecs := e.codecs(w.p)
	ps := pass{rung: w.stages[r], codecs: slices.Clone(codecs), noTracks: true,
		start: float64(ch.StartMS) / 1000, duration: float64(ch.EndMS-ch.StartMS) / 1000,
		enc: encoding{encoders: maps.Clone(e.encoders), threads: e.c.Threads, preset: e.c.Preset, topPreset: e.c.TopPreset}, observe: e.c.ObserveEncode}
	// The top rung copies a compliant source, on the segments of the rung below.
	if run.Passthrough != "" && r > 0 && r == len(w.stages)-1 {
		lower, err := w.rendition(ctx, e, w.stages[r-1].n, run.Passthrough)
		if err != nil {
			return err
		}
		if lower != nil {
			name := renditionName(run.Rung, run.Passthrough)
			path := filepath.Join(dir, name+".mp4")
			copyErr := copyRungRemote(ctx, url.URL, dir, w.pl, name)
			valid := false
			if copyErr == nil && sameSegments(dir, name, lower.Segments) {
				if copied, err := probe(ctx, path); err == nil {
					if cp, err := newPlan(copied); err == nil {
						codec, ok, _ := passthroughable(ctx, path, cp, w.stages[r])
						valid = ok && codec == run.Passthrough
					}
				}
			}
			if valid {
				ps.codecs = slices.DeleteFunc(ps.codecs, func(codec media.Codec) bool { return codec == run.Passthrough })
			} else {
				if ctx.Err() != nil {
					return snoozeOnShutdown(ctx, ctx.Err())
				}
				e.c.Logger.DebugContext(ctx, "media/video: chunk passthrough unavailable", "run", run.ID, "chunk", ch.Ordinal, "error", copyErr)
				if err := removeRendition(dir, name); err != nil {
					return err
				}
			}
		}
	}
	if len(ps.codecs) > 0 {
		err = ladder(ctx, url.URL, dir, w.pl, ps, fp)
	}
	if err != nil && ctx.Err() == nil {
		cpu := false
		for codec, encoder := range ps.enc.encoders {
			if encoder == nvencEncoders[codec] {
				ps.enc.encoders[codec], cpu = cpuEncoders[codec], true
			}
		}
		if cpu {
			e.c.Logger.WarnContext(ctx, "media/video: NVENC failed; encoding on the CPU", "run", run.ID, "error", err)
			for _, codec := range ps.codecs {
				if err := removeRendition(dir, renditionName(run.Rung, codec)); err != nil {
					return err
				}
			}
			err = ladder(ctx, url.URL, dir, w.pl, ps, fp)
		}
	}
	if err != nil {
		return snoozeOnShutdown(ctx, err)
	}
	fp.set(media.PhaseUploading)
	output := make(map[string]string)
	for _, codec := range codecs {
		name := renditionName(run.Rung, codec)
		path := filepath.Join(dir, name+".mp4")
		st, err := os.Stat(path)
		if err != nil {
			return err
		}
		if _, err := parsePlaylist(filepath.Join(dir, name+".m3u8"), st.Size()); err != nil {
			return err
		}
		key, err := e.putChunk(ctx, w.item, run.ID, ch.Ordinal, name, path)
		if err != nil {
			return snoozeOnShutdown(ctx, err)
		}
		output[name] = key
	}
	ch.Output = output
	return c.completeChunk(ctx, run, ch)
}

// runWork is a run's current state: its upload, preset and probed plan.
type runWork struct {
	item   mediastore.Item
	man    *mediastore.Manifest
	f      media.File
	p      *media.Private
	fp     string
	pl     plan
	stages []rung
	key    string // the source: the upload's master where the manifest has it now
}

// current loads a run's work; false when the run is superseded: the folder,
// the upload's blob or the preset's fingerprint (which covers its master)
// changed, or the source is gone. The source is read where the manifest
// names it: a release moves a master of its own to private/ mid-run.
func (c WorkerConfig) current(ctx context.Context, run encodeRun) (runWork, bool, error) {
	e := c.Encoder
	var w runWork
	var err error
	if w.item, err = e.ms.Registry().Item(run.Ref); err != nil {
		return w, false, river.JobCancel(err)
	}
	w.man, _, err = e.ms.Get(ctx, run.Ref)
	if errors.Is(err, mediastore.ErrNotFound) {
		return w, false, nil
	} else if err != nil {
		return w, false, err
	}
	var ok bool
	if w.f, ok = w.man.Get(run.File); !ok || w.f.Blob != run.Source || w.f.Gone {
		return w, false, nil
	}
	if w.p, w.fp, ok = e.runPreset(w.item.Kind(), w.f, run.Spec); !ok {
		return w, false, nil
	}
	if w.key, err = w.item.Blob(mediastore.Input(w.f).Blob); err != nil {
		return w, false, nil
	}
	if _, err := e.store.Head(ctx, w.key); errors.Is(err, mediastore.ErrNotFound) {
		return w, false, nil
	} else if err != nil {
		return w, false, err
	}
	if w.pl, err = newPlan(run.Probe); err != nil {
		return w, false, river.JobCancel(err)
	}
	if w.stages, err = stages(w.p, w.pl); err != nil {
		return w, false, river.JobCancel(err)
	}
	return w, true, nil
}

// to is the preset's output path.
func (w runWork) to() string { return w.item.Kind().OutputPath(w.p, w.f.Path) }

// rendition is the published rendition of rung n in codec c with the
// run's fingerprint and its segments, or nil.
func (w runWork) rendition(ctx context.Context, e *Encoder, n int, c media.Codec) (*media.TrackIndex, error) {
	o, ok := w.man.Get(renditionPath(w.to(), n, c))
	if !ok || o.FP != w.fp || o.From != w.f.Path || o.Track == nil {
		return nil, nil
	}
	idx, err := e.readIndex(ctx, w.item, o.Track.Index)
	return &idx, err
}

func snoozeOnShutdown(ctx context.Context, err error) error {
	if errors.Is(ctx.Err(), context.Canceled) && !errors.Is(context.Cause(ctx), river.ErrJobCancelledRemotely) {
		return river.JobSnooze(0)
	}
	return err
}

func (c WorkerConfig) overTenantShare(ctx context.Context, tenant string) (bool, error) {
	var own, running int
	var otherWaiting bool
	err := c.Pool.QueryRow(ctx, `SELECT
  (SELECT count(*) FROM `+c.jobTable()+` WHERE kind = $1 AND state = 'running' AND args->'ref'->>'tenant_id' = $2),
  (SELECT count(*) FROM `+c.jobTable()+` WHERE kind = $1 AND state = 'running'),
  EXISTS (SELECT 1 FROM `+c.jobTable()+` WHERE kind = $1
    AND (state = 'available' OR state IN ('retryable', 'scheduled') AND scheduled_at <= now())
    AND args->'ref'->>'tenant_id' IS DISTINCT FROM $2)`,
		(workqueue.DerivativeArgs{}).Kind(), tenant).Scan(&own, &running, &otherWaiting)
	if err != nil {
		return false, err
	}
	return otherWaiting && own > max(1, running/2), nil
}

// putChunk stores a chunk's rendition as the run's scratch in the item's
// tmp/ until its rung is assembled (dropChunks); the bucket's lifecycle
// expires what a killed run leaves.
func (e *Encoder) putChunk(ctx context.Context, item mediastore.Item, runID string, ordinal int, name, path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	size, err := io.Copy(h, f)
	if err != nil {
		return "", err
	}
	sum := h.Sum(nil)
	key, err := item.Scratch(runID, fmt.Sprintf("%d-%s-%s.mp4", ordinal, name, hex.EncodeToString(sum[:16])))
	if err != nil {
		return "", err
	}
	if obj, err := e.store.Head(ctx, key); err == nil && obj.Size == size {
		return key, nil
	} else if err != nil && !errors.Is(err, mediastore.ErrNotFound) {
		return "", err
	}
	opts := media.PutOptions{ContentType: "video/mp4", ChecksumSHA256: sum}
	caps, err := e.store.Capabilities(ctx)
	if err != nil {
		return "", err
	}
	if caps.ConditionalPut {
		opts.IfNoneMatch = "*"
	}
	_, err = e.store.Put(ctx, key, io.NewSectionReader(f, 0, size), size, opts)
	if errors.Is(err, mediastore.ErrPreconditionFailed) {
		return key, nil
	}
	return key, err
}

func (c WorkerConfig) completeChunk(ctx context.Context, run encodeRun, ch encodeChunk) error {
	output, err := json.Marshal(ch.Output)
	if err != nil {
		return err
	}
	_, err = c.Pool.Exec(ctx, `UPDATE `+c.chunkTable()+` SET state = 'done', output = $3, finished_at = now()
 WHERE run_id = $1 AND ordinal = $2 AND EXISTS (
 SELECT 1 FROM `+c.runTable()+` WHERE id = $1 AND state IN ('planned', 'encoding'))`, run.ID, ch.Ordinal, output)
	return snoozeOnShutdown(ctx, err)
}

// foldTail joins an empty last chunk (emptyTail), planned before
// chunkBounds joined it, to the chunk before, which is encoded again over
// both.
func (c WorkerConfig) foldTail(ctx context.Context, runID string, ch encodeChunk) error {
	tx, err := c.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var state string
	if err := tx.QueryRow(ctx, `SELECT state FROM `+c.runTable()+` WHERE id = $1 FOR UPDATE`, runID).Scan(&state); err != nil {
		return err
	}
	if state != "planned" && state != "encoding" {
		return nil
	}
	var raw []byte
	err = tx.QueryRow(ctx, `UPDATE `+c.chunkTable()+` p SET end_ms = $3, state = 'planned', output = NULL, finished_at = NULL
FROM `+c.chunkTable()+` old WHERE p.run_id = $1 AND p.ordinal = $2 - 1 AND old.run_id = p.run_id AND old.ordinal = p.ordinal
  AND NOT EXISTS (SELECT 1 FROM `+c.chunkTable()+` WHERE run_id = $1 AND ordinal > $2)
RETURNING old.output`, runID, ch.Ordinal, ch.EndMS).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	} else if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM `+c.chunkTable()+` WHERE run_id = $1 AND ordinal = $2`, runID, ch.Ordinal); err != nil {
		return err
	}
	var spent map[string]string
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &spent); err != nil {
			return err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	return c.Encoder.deleteScratch(ctx, slices.Sorted(maps.Values(spent)))
}

// cancelRun ends a superseded run, deleting its chunks first so a failed
// DELETE leaves the run for the next attempt to cancel again.
func (c WorkerConfig) cancelRun(ctx context.Context, id string) error {
	if err := c.dropChunks(ctx, id); err != nil {
		return err
	}
	_, err := c.Pool.Exec(ctx, `UPDATE `+c.runTable()+`
SET state = 'cancelled', updated_at = now() WHERE id = $1 AND state != 'complete'`, id)
	return err
}

// dropChunks deletes the chunk renditions a run recorded. Their rows keep
// the keys: deleting again is harmless.
func (c WorkerConfig) dropChunks(ctx context.Context, id string) error {
	keys, err := c.chunkKeys(ctx, c.Pool, id)
	if err != nil {
		return err
	}
	return c.Encoder.deleteScratch(ctx, keys)
}

// chunkKeys lists the chunk renditions a run recorded.
func (c WorkerConfig) chunkKeys(ctx context.Context, q interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}, id string) ([]string, error) {
	rows, err := q.Query(ctx, `SELECT output FROM `+c.chunkTable()+` WHERE run_id = $1 AND output IS NOT NULL ORDER BY ordinal`, id)
	if err != nil {
		return nil, err
	}
	outputs, err := pgx.CollectRows(rows, pgx.RowTo[map[string]string])
	if err != nil {
		return nil, err
	}
	var keys []string
	for _, o := range outputs {
		keys = append(keys, slices.Sorted(maps.Values(o))...)
	}
	return keys, nil
}

// deleteScratch deletes scratch keys, a few at a time; an absent one is
// deleted.
func (e *Encoder) deleteScratch(ctx context.Context, keys []string) error {
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(scratchDeletes)
	for _, key := range keys {
		g.Go(func() error {
			if err := e.store.Delete(gctx, key); err != nil && !errors.Is(err, mediastore.ErrNotFound) {
				return err
			}
			return nil
		})
	}
	return g.Wait()
}

const scratchDeletes = 8

// removeRendition removes a rendition's files from a failed pass.
func removeRendition(dir, v string) error {
	for _, f := range []string{v + ".mp4", v + ".m3u8"} {
		if err := os.Remove(filepath.Join(dir, f)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}
