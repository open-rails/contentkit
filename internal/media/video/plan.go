package video

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"time"

	mediastore "github.com/open-rails/contentkit/internal/mediastore"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"

	"github.com/open-rails/contentkit/contentref"
	"github.com/open-rails/contentkit/internal/media/workqueue"
	"github.com/open-rails/contentkit/media"
)

const (
	maxVideoChunksPerRun = 5000
	// maxCodedSide caps both coded and SAR-scaled display dimensions per axis
	// so crafted headers cannot force huge decoder frame allocations.
	maxCodedSide = 16384
)

// encodeRun is one stage of an upload's encode preset: its rung, encoded in
// bounded chunks, then assembled and published. File is the upload's path,
// Source its blob and Spec the preset and fingerprint (runSpec).
type encodeRun struct {
	ID          string
	Ref         contentref.ContentRef
	File        string
	Source      string
	SourceKey   string
	SourceETag  string
	Spec        string
	Rung        int
	Class       media.VideoJobClass
	State       string
	Probe       probeResult
	Passthrough media.Codec
}

type encodeChunk struct {
	Ordinal int
	StartMS int64
	EndMS   int64
	Output  map[string]string // rendition name to temporary object key
}

func (c WorkerConfig) runTable() string {
	return pgx.Identifier{c.Schema, "encode_run"}.Sanitize()
}

func (c WorkerConfig) chunkTable() string {
	return pgx.Identifier{c.Schema, "encode_chunk"}.Sanitize()
}

func (c WorkerConfig) jobTable() string {
	return pgx.Identifier{c.Schema, "river_job"}.Sanitize()
}

// videoFamily are the presets the video plan produces.
func videoFamily(p *media.Private) bool { return isEncode(p) || p.Subtitles != nil }

// planVideo probes stale sources and prepares durable conversion checkpoints.
// It also converts subtitles and refreshes generated frames.
func (c WorkerConfig) planVideo(ctx context.Context, args workqueue.DerivativeArgs) error {
	e := c.Encoder
	item, err := e.ms.Registry().Item(args.Ref)
	if err != nil {
		return river.JobCancel(err)
	}
	man, _, err := e.ms.Get(ctx, args.Ref)
	if errors.Is(err, mediastore.ErrNotFound) {
		return nil
	} else if err != nil {
		return err
	}
	var errs []error
	// settle records one upload's result; false once the item is Full (the
	// rest would be produced only to be refused).
	settle := func(f media.File, err error) bool {
		errs = append(errs, e.settle(ctx, item, f, err))
		return !errors.Is(err, mediastore.ErrManifestTooLarge)
	}
	for _, f := range man.Files {
		if !f.IsUpload() || f.Gone || f.Blob == "" || f.Fail() != nil || !item.Kind().MasterCurrent(f) {
			continue
		}
		var encode []*media.Private
		for _, p := range item.Kind().PrivateFor(f.Path) {
			if args.Preset != "" && p.Name != args.Preset || !videoFamily(p) || !e.todo(man, f, p) {
				continue
			}
			if p.Subtitles == nil {
				encode = append(encode, p)
			} else if !settle(f, e.subtitle(ctx, item, f, p)) {
				return errors.Join(errs...)
			}
		}
		if len(encode) > 0 && !settle(f, c.planUpload(ctx, item, f, encode, args.Class)) {
			return errors.Join(errs...)
		}
	}
	if args.Preset == "" {
		errs = append(errs, e.grabFrames(ctx, item))
	}
	return errors.Join(errs...)
}

// force marks preset's outputs (every preset of family when "") stale and
// pending, and clears their uploads' failures, so they are redone.
func (e *Encoder) force(ctx context.Context, item mediastore.Item, preset string, family func(*media.Private) bool) error {
	_, err := e.ms.EditExisting(ctx, item.Ref(), func(m *mediastore.Manifest) error {
		for _, f := range slices.Clone(m.Files) {
			if !f.IsUpload() || f.Gone || f.Blob == "" {
				continue
			}
			for _, p := range item.Kind().PrivateFor(f.Path) {
				if preset != "" && p.Name != preset || !family(p) {
					continue
				}
				for j := range m.Files {
					if o := &m.Files[j]; o.From == f.Path && o.Preset == p.Name {
						o.FP = ""
					}
				}
				m.AddPending(f.Path, p.Name)
				m.Files[m.Find(f.Path)].Failed = nil
			}
		}
		return nil
	})
	if errors.Is(err, mediastore.ErrNotFound) {
		return nil
	}
	return err
}

// planUpload probes upload f and records the runs of its stale encode
// presets. An MP4 at a rung an HLS run of this plan encodes in H.264 is
// remuxed by that run.
func (c WorkerConfig) planUpload(ctx context.Context, item mediastore.Item, f media.File, presets []*media.Private, class media.VideoJobClass) error {
	e := c.Encoder
	in := mediastore.Input(f) // renditions derive from the master
	key, _ := item.Blob(in.Blob)
	obj, err := e.store.Head(ctx, key)
	if errors.Is(err, mediastore.ErrNotFound) {
		return errStale
	} else if err != nil {
		return err
	}
	url, err := e.store.PresignGet(ctx, key, 2*time.Hour)
	if err != nil {
		return err
	}
	pr, err := c.probeSource(ctx, item.Ref(), in, url.URL)
	if err != nil {
		return err
	}
	k := item.Kind()
	u, _ := k.UploadOf(f.Path)
	limits := u.Video.Limits()
	pr.MaxFPS = limits.MaxFPS
	pl, err := newPlan(pr)
	if err != nil {
		return invalidSource(err)
	}
	// Plan from the manifest measured returns, not the caller's snapshot: the
	// item's encodes run outside the plan lock, so it can predate a publish.
	fresh, err := e.measured(ctx, item, f, pl, presets)
	if err != nil {
		return err
	}
	f, _ = fresh.Get(f.Path)
	if err := checkLimits(pl, k.PrivateFor(f.Path), e.c.Codecs, limits); err != nil {
		return &PermanentError{err}
	}
	for _, p := range presets {
		if p.HLS == nil {
			continue
		}
		st, err := stages(p, pl)
		if err != nil {
			return &PermanentError{err}
		}
		fp := e.fp(p, f)
		done := stagesDone(fresh.Outputs(f.Path, p.Name), k.OutputPath(p, f.Path), fp, st, e.c.Codecs)
		if done == len(st) {
			if err := e.refreshSubs(ctx, item, f, p, pl, url.URL); err != nil {
				return err
			}
			continue
		}
		if err := c.planRuns(ctx, item, f, p, fp, obj, pr, pl, st, done, class); err != nil {
			return err
		}
	}
	return nil
}

// probeSource probes upload f's source and scans its video packets, or
// reuses the probe a run of the same blob recorded.
func (c WorkerConfig) probeSource(ctx context.Context, ref contentref.ContentRef, f media.File, url string) (probeResult, error) {
	var pr probeResult
	refJSON, err := json.Marshal(ref)
	if err != nil {
		return pr, err
	}
	var raw []byte
	err = c.Pool.QueryRow(ctx, `SELECT probe FROM `+c.runTable()+`
WHERE ref = $1 AND file_name = $2 AND source_name = $3 AND probe ? 'packets' ORDER BY created_at DESC LIMIT 1`, refJSON, f.Path, f.Blob).Scan(&raw)
	if err == nil && json.Unmarshal(raw, &pr) == nil && pr.Version == probeVersion {
		return pr, nil
	} else if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return pr, err
	}
	if pr, err = probeRemote(ctx, url); err != nil {
		if ctx.Err() != nil {
			return pr, ctx.Err()
		}
		if storageRead(err) {
			return pr, err
		}
		return pr, invalidSource(err)
	}
	pl, err := newPlan(pr)
	if err != nil {
		return pr, invalidSource(err)
	}
	scan, err := scanPackets(ctx, url, pl.video, remoteInputOptions(sourceDemuxers))
	switch {
	case ctx.Err() != nil:
		return pr, ctx.Err()
	case errors.Is(err, context.DeadlineExceeded):
		return pr, fmt.Errorf("media/video: reading the source's packets took over %s", scanTimeout)
	case err != nil:
		if storageRead(err) {
			return pr, err
		}
		return pr, invalidSource(fmt.Errorf("unreadable video packets: %w", err))
	}
	pr.Packets = &scan
	if pl.color.hdr() {
		if pr.Frame, err = firstFrame(ctx, url, pl.video, remoteInputOptions(sourceDemuxers)); err != nil {
			if ctx.Err() != nil {
				return pr, ctx.Err()
			}
			if storageRead(err) {
				return pr, err
			}
			return pr, invalidSource(fmt.Errorf("unreadable first frame: %w", err))
		}
	}
	pr.Version = probeVersion
	return pr, nil
}

// invalidSource is the permanent failure of a source that is not a readable
// video; a refusal with its own code (video_over_budget) keeps it.
func invalidSource(err error) error {
	if mediastore.AsImageError(err) != nil {
		return &PermanentError{err}
	}
	return &PermanentError{&media.UploadError{Code: media.CodeInvalid, Message: err.Error()}}
}

// exceedsFrameLimits reports whether a w×h frame exceeds per-side or pixel-area
// limits using overflow-safe arithmetic.
func exceedsFrameLimits(w, h, maxPixels int) bool {
	if w <= 0 || h <= 0 || w > maxCodedSide || h > maxCodedSide {
		return true
	}
	if maxPixels > 0 && int64(w) > int64(maxPixels)/int64(h) {
		return true
	}
	return false
}

// checkLimits refuses a source past its upload's limits: its running time,
// its coded or displayed frame size, or the encode its presets plan.
func checkLimits(pl plan, presets []*media.Private, codecs []media.Codec, l media.VideoLimits) error {
	if pl.duration > l.MaxSeconds {
		return &media.ImageError{Code: media.CodeVideoTooLong, Message: fmt.Sprintf("the video runs %.0f seconds; videos may run at most %.0f", pl.duration, l.MaxSeconds),
			Details: media.ErrorDetails{Seconds: math.Round(pl.duration), MaxSeconds: l.MaxSeconds}}
	}
	if pl.stream.Width > 0 && pl.stream.Height > 0 && exceedsFrameLimits(pl.stream.Width, pl.stream.Height, l.MaxPixels) {
		return &media.ImageError{Code: media.CodeVideoTooLarge, Message: fmt.Sprintf("the video is %dx%d px; videos may have at most %d pixels", pl.stream.Width, pl.stream.Height, l.MaxPixels),
			Details: media.ErrorDetails{Width: pl.stream.Width, Height: pl.stream.Height, MaxPixels: l.MaxPixels}}
	}
	if exceedsFrameLimits(pl.width, pl.height, l.MaxPixels) {
		return &media.ImageError{Code: media.CodeVideoTooLarge, Message: fmt.Sprintf("the video is %dx%d px; videos may have at most %d pixels", pl.width, pl.height, l.MaxPixels),
			Details: media.ErrorDetails{Width: pl.width, Height: pl.height, MaxPixels: l.MaxPixels}}
	}
	if w := work(pl, presets, codecs); w > l.MaxWork {
		return &media.ImageError{Code: media.CodeVideoOverBudget, Message: fmt.Sprintf("encoding the video would take %.3g pixel-frames; at most %.3g", w, l.MaxWork)}
	}
	return nil
}

// work is the encode presets plan for a source: the sum over their rungs
// and codecs of output pixels × output frames.
func work(pl plan, presets []*media.Private, codecs []media.Codec) float64 {
	var px float64
	for _, p := range presets {
		if !isEncode(p) {
			continue
		}
		n := len(codecs)
		st, _ := stages(p, pl) // an aspect refusal is the plan's
		for _, r := range st {
			px += float64(r.w * r.h * n)
		}
	}
	return px * pl.duration * pl.fps
}

// planRuns sizes a preset's stages into chunks and records them.
func (c WorkerConfig) planRuns(ctx context.Context, item mediastore.Item, f media.File, p *media.Private, fp string, obj media.Object,
	pr probeResult, pl plan, st []rung, done int, class media.VideoJobClass) error {
	codecs := c.Encoder.codecs(p)
	bounds := make([][][2]int64, len(st))
	for i, stage := range st {
		var err error
		if bounds[i], err = chunkBounds(pl, []rung{stage}, len(codecs), c.ChunkTarget); err != nil {
			return &PermanentError{err}
		}
	}
	// The top rung is copied from a source compliant in one of the codecs
	// when it fits one chunk (the chunk checks its packets).
	var passthrough media.Codec
	if src := media.Codec(pl.stream.CodecName); p.HLS != nil && len(st) > 1 && len(bounds[len(bounds)-1]) == 1 &&
		src == media.CodecH264 && slices.Contains(codecs, src) {
		codec, ok, why := passthroughCandidate(pl, st[len(st)-1])
		if ok && slices.Contains(codecs, codec) {
			passthrough = codec
		} else {
			c.Logger.DebugContext(ctx, "media/video: no passthrough", "ref", item.Ref().String(), "path", f.Path, "codec", codec, "reason", why)
		}
	}
	key, _ := item.Blob(mediastore.Input(f).Blob)
	return c.insertRuns(ctx, item.Ref(), f.Path, f.Blob, key, obj.ETag, runSpec(p, fp), class, pr, st, bounds, done, passthrough)
}

// measured records the upload's display size and duration, and marks the
// presets it produces pending while their outputs are stale (a deploy's
// recipe change makes outputs stale with nothing pending). Current outputs
// are never re-marked: a plan's snapshot can predate the publish that
// settled them, and nothing would clear the mark again. It returns the
// manifest it wrote.
func (e *Encoder) measured(ctx context.Context, item mediastore.Item, f media.File, pl plan, presets []*media.Private) (*mediastore.Manifest, error) {
	return e.ms.EditExisting(ctx, item.Ref(), func(m *mediastore.Manifest) error {
		if _, err := current(m, f.Path, f.Blob); err != nil {
			return err
		}
		g := &m.Files[m.Find(f.Path)]
		g.W, g.H, g.Dur, g.Range = pl.width, pl.height, math.Round(pl.duration*1000)/1000, pl.color.dynamicRange()
		for _, p := range presets {
			if e.todo(m, *g, p) {
				m.AddPending(f.Path, p.Name)
			}
		}
		return nil
	})
}

// noOutput records that preset p has no output from upload f (an MP4 rung
// above the source).
func (e *Encoder) noOutput(ctx context.Context, item mediastore.Item, f media.File, p *media.Private) error {
	_, err := e.ms.EditExisting(ctx, item.Ref(), func(m *mediastore.Manifest) error {
		if _, err := current(m, f.Path, f.Blob); err != nil {
			return err
		}
		return m.SetOutputs(f.Path, p.Name, nil)
	})
	return err
}

// refreshSubs settles an HLS preset whose renditions are current: its
// source text tracks are extracted again when their cleaning changed, and
// its pending mark cleared.
func (e *Encoder) refreshSubs(ctx context.Context, item mediastore.Item, f media.File, p *media.Private, pl plan, src string) error {
	to, sub := item.Kind().OutputPath(p, f.Path), subsFP(f, p.HLS)
	man, _, err := e.ms.Get(ctx, item.Ref())
	if err != nil {
		return err
	}
	outs := man.Outputs(f.Path, p.Name)
	stale := slices.ContainsFunc(outs, func(o media.File) bool { return trackKind(o) == media.TrackSubs && o.FP != sub })
	if g, ok := man.Get(f.Path); !stale && ok && !slices.Contains(g.Pending, p.Name) {
		return nil
	}
	var subs []media.File
	if stale {
		dir, err := os.MkdirTemp(e.c.TempDir, tempPattern)
		if err != nil {
			return err
		}
		defer os.RemoveAll(dir)
		pl.audio = nil
		if err := ladder(ctx, src, dir, pl, pass{enc: encoding{threads: e.c.Threads}}, nil); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			e.c.Logger.WarnContext(ctx, "media/video: source subtitles unreadable", "ref", item.Ref().String(), "path", f.Path, "error", err)
			pl.subs = nil
		} else if pl.subs, err = keepSubs(ctx, e.c.Logger, dir, pl.subs); err != nil {
			return err
		}
		if subs, err = e.subsOutputs(ctx, item, dir, to, sub, pl.subs); err != nil {
			return err
		}
	}
	fp := e.fp(p, f)
	return e.publish(ctx, item, subs, func(m *mediastore.Manifest) error {
		g, err := current(m, f.Path, f.Blob)
		if err != nil {
			return err
		}
		next := slices.DeleteFunc(m.Outputs(g.Path, p.Name), func(o media.File) bool { return stale && trackKind(o) == media.TrackSubs })
		next = append(next, subs...)
		orderHLS(next, e.c.Codecs)
		if slices.ContainsFunc(next, func(o media.File) bool { return trackKind(o) != media.TrackSubs && o.FP != fp }) {
			return errStale
		}
		return m.SetOutputs(g.Path, p.Name, next)
	})
}

// subsOutputs stores a pass's kept text tracks (dir/s{i}.vtt) as outputs.
func (e *Encoder) subsOutputs(ctx context.Context, item mediastore.Item, dir, to, fp string, subs []track) ([]media.File, error) {
	var out []media.File
	for i, s := range subs {
		blob, size, err := e.put(ctx, item, outputArea(item), filepath.Join(dir, fmt.Sprintf("s%d.vtt", i)), "text/vtt", nil)
		if err != nil {
			return nil, err
		}
		out = append(out, media.File{Path: subsPath(to, s.id), Blob: blob, Type: "text/vtt", Size: size, FP: fp,
			Track: &media.Track{Kind: media.TrackSubs, ID: s.id, Lang: s.lang, Label: s.label, Forced: s.forced}})
	}
	return out, nil
}

// emptyTail reports a last chunk in which no frame starts: a container's
// duration past its last frame's start. Its encode would be an empty
// segment, so it belongs to the chunk before. A scan without the last
// frame's start (an older run's) says so of a chunk past the video's end
// or shorter than a segment.
func (p plan) emptyTail(startMS, endMS int64) bool {
	switch {
	case p.lastStart >= 0 && p.videoEnd > 0:
		return p.lastStart*1000 < float64(startMS)+1
	case p.videoEnd > 0 && p.videoEnd*1000 <= float64(startMS):
		return true
	}
	return endMS-startMS < segmentSeconds*1000
}

func chunkBounds(p plan, rungs []rung, codecs int, target time.Duration) ([][2]int64, error) {
	var pixelFactor float64
	for _, r := range rungs {
		pixelFactor += float64(r.w*r.h) / (1920 * 1080)
	}
	cost := math.Max(0.25, pixelFactor*float64(codecs)*p.fps/30)
	seconds := min(240.0, max(8.0, target.Seconds()/cost))
	step := max(int64(segmentSeconds*1000), int64(seconds/segmentSeconds)*segmentSeconds*1000)
	if p.duration > float64(math.MaxInt64)/1000 {
		return nil, fmt.Errorf("video duration exceeds the supported range")
	}
	end := max(int64(1), int64(math.Ceil(p.duration*1000)))
	count := (end-1)/step + 1
	if count > maxVideoChunksPerRun {
		return nil, fmt.Errorf("video needs %d chunks, above the %d-chunk limit", count, maxVideoChunksPerRun)
	}
	bounds := make([][2]int64, 0, int(count))
	for start := int64(0); start < end; start += step {
		bounds = append(bounds, [2]int64{start, min(start+step, end)})
	}
	for n := len(bounds); n > 1 && p.emptyTail(bounds[n-1][0], bounds[n-1][1]); n-- {
		bounds[n-2][1] = end
		bounds = bounds[:n-1]
	}
	return bounds, nil
}

func (c WorkerConfig) insertRuns(ctx context.Context, ref contentref.ContentRef, file, source, key, etag, spec string, class media.VideoJobClass, pr probeResult, stages []rung, bounds [][][2]int64, done int, passthrough media.Codec) error {
	probeJSON, err := json.Marshal(pr)
	if err != nil {
		return err
	}
	refJSON, err := json.Marshal(ref)
	if err != nil {
		return err
	}
	tx, err := c.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var spent []string // chunk renditions no run needs, deleted once committed
	insertChunks := func(id string, bounds [][2]int64) error {
		for ordinal, bound := range bounds {
			if _, err := tx.Exec(ctx, `INSERT INTO `+c.chunkTable()+`
  (run_id, ordinal, start_ms, end_ms) VALUES ($1, $2, $3, $4)
ON CONFLICT (run_id, ordinal) DO NOTHING`, id, ordinal, bound[0], bound[1]); err != nil {
				return err
			}
		}
		return nil
	}
	for i, stage := range stages {
		var copyCodec media.Codec
		if i == len(stages)-1 {
			copyCodec = passthrough
		}
		var id string
		err := tx.QueryRow(ctx, `INSERT INTO `+c.runTable()+`
  (tenant_id, ref, file_name, source_name, source_key, source_etag, spec, rung, class, probe, passthrough_codec)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
ON CONFLICT (ref, file_name, source_name, source_etag, spec, rung) DO NOTHING
RETURNING id::text`, ref.TenantID, refJSON, file, source, key, etag, spec, stage.n, string(class), probeJSON, string(copyCodec)).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			if err := tx.QueryRow(ctx, `SELECT id::text FROM `+c.runTable()+`
WHERE ref = $1 AND file_name = $2 AND source_name = $3 AND source_etag = $4 AND spec = $5 AND rung = $6`,
				refJSON, file, source, etag, spec, stage.n).Scan(&id); err != nil {
				return err
			}
		} else if err != nil {
			return err
		} else if i >= done {
			if err := insertChunks(id, bounds[i]); err != nil {
				return err
			}
		}
		var state string
		// Serialize reopening with other planners before inspecting or resetting chunks.
		if err := tx.QueryRow(ctx, `SELECT state FROM `+c.runTable()+` WHERE id = $1 FOR UPDATE`, id).Scan(&state); err != nil {
			return err
		}
		if i < done && state != "complete" {
			// Its stage is published (an assembly that stopped short of
			// finishing the run): its chunks are spent.
			keys, err := c.chunkKeys(ctx, tx, id)
			if err != nil {
				return err
			}
			spent = append(spent, keys...)
			if _, err := tx.Exec(ctx, `UPDATE `+c.runTable()+`
SET state = 'complete', updated_at = now() WHERE id = $1`, id); err != nil {
				return err
			}
		} else if i >= done && (state == "cancelled" || state == "complete") {
			// A rung adopted from existing outputs was recorded without chunks.
			var chunked bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM `+c.chunkTable()+` WHERE run_id = $1)`, id).Scan(&chunked); err != nil {
				return err
			}
			if !chunked {
				if err := insertChunks(id, bounds[i]); err != nil {
					return err
				}
			}
			// A host's cancellation leaves the run's chunks to whoever reopens it.
			keys, err := c.chunkKeys(ctx, tx, id)
			if err != nil {
				return err
			}
			spent = append(spent, keys...)
			if _, err := tx.Exec(ctx, `UPDATE `+c.chunkTable()+`
SET state = 'planned', output = NULL, finished_at = NULL WHERE run_id = $1`, id); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE `+c.runTable()+`
SET state = 'planned', class = $2, updated_at = now() WHERE id = $1`, id, string(class)); err != nil {
				return err
			}
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	return c.Encoder.deleteScratch(ctx, spent)
}

func (c WorkerConfig) loadRun(ctx context.Context, id string) (encodeRun, error) {
	var run encodeRun
	var refJSON, probeJSON []byte
	err := c.Pool.QueryRow(ctx, `SELECT id::text, ref, file_name, source_name, source_key, source_etag,
  spec, rung, class, state, probe, passthrough_codec FROM `+c.runTable()+` WHERE id = $1`, id).Scan(
		&run.ID, &refJSON, &run.File, &run.Source, &run.SourceKey, &run.SourceETag,
		&run.Spec, &run.Rung, &run.Class, &run.State, &probeJSON, &run.Passthrough)
	if err != nil {
		return run, err
	}
	if err := json.Unmarshal(refJSON, &run.Ref); err != nil {
		return run, err
	}
	return run, json.Unmarshal(probeJSON, &run.Probe)
}

// nextChunk reads only the next unfinished range. Successful checkpoints are
// loaded together only for assembly, even for a video with thousands of ranges.
func (c WorkerConfig) nextChunk(ctx context.Context, id string) (encodeChunk, bool, error) {
	var ch encodeChunk
	err := c.Pool.QueryRow(ctx, `SELECT ordinal, start_ms, end_ms FROM `+c.chunkTable()+`
 WHERE run_id = $1 AND state = 'planned' ORDER BY ordinal LIMIT 1`, id).Scan(&ch.Ordinal, &ch.StartMS, &ch.EndMS)
	if errors.Is(err, pgx.ErrNoRows) {
		return ch, false, nil
	}
	return ch, err == nil, err
}

func (c WorkerConfig) chunks(ctx context.Context, id string) ([]encodeChunk, error) {
	rows, err := c.Pool.Query(ctx, `SELECT ordinal, start_ms, end_ms, output FROM `+c.chunkTable()+`
WHERE run_id = $1 ORDER BY ordinal`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var chunks []encodeChunk
	for rows.Next() {
		var ch encodeChunk
		var raw []byte
		if err := rows.Scan(&ch.Ordinal, &ch.StartMS, &ch.EndMS, &raw); err != nil {
			return nil, err
		}
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &ch.Output); err != nil {
				return nil, err
			}
		}
		chunks = append(chunks, ch)
	}
	return chunks, rows.Err()
}
