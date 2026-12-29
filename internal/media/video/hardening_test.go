package video

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/open-rails/contentkit/internal/media/workqueue"
	"github.com/open-rails/contentkit/internal/mediastore"
	"github.com/open-rails/contentkit/internal/pglock"
	"github.com/open-rails/contentkit/media"
	"github.com/open-rails/contentkit/media/layout"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
)

func testProbeResult(width, height int, sar string) probeResult {
	var p probeResult
	p.Format.Duration = "10.0"
	p.Format.StartTime = "0.0"
	p.Format.FormatName = "mov,mp4,m4a,3gp,3g2,mj2"
	p.Streams = []probeStream{{
		Index:      0,
		CodecType:  "video",
		CodecName:  "h264",
		Profile:    "High",
		Level:      41,
		Width:      width,
		Height:     height,
		SAR:        sar,
		PixFmt:     "yuv420p",
		FieldOrder: "progressive",
		StartTime:  "0.0",
		AvgRate:    "30/1",
		Rate:       "30/1",
	}}
	return p
}

func TestVideoSARAndCodedPixelLimits(t *testing.T) {
	limits := media.DefaultVideoLimits // MaxPixels = 8192 * 4320 = 35,389,440

	t.Run("rejects extreme SAR decompression bomb 65536x2000 SAR 1:20", func(t *testing.T) {
		if _, err := newPlan(testProbeResult(65536, 2000, "1:20")); err == nil {
			t.Fatal("expected 65536x2000 with SAR 1:20 to be rejected")
		}
	})

	t.Run("rejects int64 overflow and extreme SAR ratios", func(t *testing.T) {
		for _, sar := range []string{
			"999999999999999999999:1",
			"1:999999999999999999999",
			"9223372036854775807:1",
			"1:9223372036854775807",
			"9:1",
			"1:9",
			"-1:1",
			"bad",
		} {
			if _, err := newPlan(testProbeResult(1920, 1080, sar)); err == nil {
				t.Fatalf("expected SAR %q to be rejected", sar)
			}
		}
	})

	t.Run("accepts unspecified and standard anamorphic SAR", func(t *testing.T) {
		for _, sar := range []string{"", "N/A", "0:1", "1:1", "4:3", "16:15", "8:9", "1:8", "8:1"} {
			pl, err := newPlan(testProbeResult(1920, 1080, sar))
			if err != nil {
				t.Fatalf("SAR %q unexpectedly rejected: %v", sar, err)
			}
			if sar == "4:3" && pl.width != 2560 {
				t.Fatalf("SAR 4:3 display width = %d, want 2560", pl.width)
			}
		}
	})

	t.Run("rejects coded frame exceeding MaxPixels even when SAR shrinks display", func(t *testing.T) {
		// Coded 12000x3000 = 36,000,000 > 35,389,440; SAR 1:2 shrinks display to 6000x3000 = 18,000,000.
		pl, err := newPlan(testProbeResult(12000, 3000, "1:2"))
		if err != nil {
			t.Fatalf("newPlan failed: %v", err)
		}
		err = checkLimits(pl, nil, nil, limits)
		var ie *media.ImageError
		if !errors.As(err, &ie) || ie.Code != media.CodeVideoTooLarge {
			t.Fatalf("checkLimits(12000x3000 SAR 1:2) = %v, want CodeVideoTooLarge", err)
		}
	})

	t.Run("rejects coded frame exceeding per-side cap even with SAR 1:8", func(t *testing.T) {
		// Coded 65536x2000 exceeds maxCodedSide (16384) and MaxPixels; SAR 1:8 shrinks display to 8192x2000.
		pl, err := newPlan(testProbeResult(65536, 2000, "1:8"))
		if err != nil {
			t.Fatalf("newPlan failed: %v", err)
		}
		err = checkLimits(pl, nil, nil, limits)
		var ie *media.ImageError
		if !errors.As(err, &ie) || ie.Code != media.CodeVideoTooLarge {
			t.Fatalf("checkLimits(65536x2000 SAR 1:8) = %v, want CodeVideoTooLarge", err)
		}
	})

	t.Run("rejects SAR-expanded display frame exceeding MaxPixels", func(t *testing.T) {
		// Coded 4000x4000 = 16M <= 35.39M, but SAR 4:1 makes display 16000x4000 = 64M > 35.39M.
		pl, err := newPlan(testProbeResult(4000, 4000, "4:1"))
		if err != nil {
			t.Fatalf("newPlan failed: %v", err)
		}
		err = checkLimits(pl, nil, nil, limits)
		var ie *media.ImageError
		if !errors.As(err, &ie) || ie.Code != media.CodeVideoTooLarge {
			t.Fatalf("checkLimits(4000x4000 SAR 4:1) = %v, want CodeVideoTooLarge", err)
		}
	})

	t.Run("exceedsFrameLimits is overflow-safe", func(t *testing.T) {
		if !exceedsFrameLimits(math.MaxInt32, math.MaxInt32, limits.MaxPixels) {
			t.Fatal("expected MaxInt32 x MaxInt32 to exceed limits without overflowing")
		}
		if exceedsFrameLimits(3840, 2160, limits.MaxPixels) {
			t.Fatal("expected 3840x2160 to fit within default limits")
		}
	})
}

func TestPassthroughRejects180RotationAndFlippedMatrix(t *testing.T) {
	top := rung{n: 1080, w: 1920, h: 1080}

	t.Run("unrotated and identity display matrix allowed", func(t *testing.T) {
		pr := testProbeResult(1920, 1080, "1:1")
		pr.Streams[0].SideData = []sideData{{
			Type: "Display Matrix",
			DisplayMatrix: "\n00000000:        65536           0           0\n" +
				"00000001:            0       65536           0\n" +
				"00000002:            0           0  1073741824\n",
			Rotation: 0,
		}}
		pl, err := newPlan(pr)
		if err != nil {
			t.Fatal(err)
		}
		if rotated(pl.stream) || hasDisplayTransform(pl.stream) {
			t.Fatal("identity display matrix should not be flagged as transformed")
		}
		if _, ok, why := passthroughCandidate(pl, top); !ok {
			t.Fatalf("passthroughCandidate rejected unrotated stream: %s", why)
		}
	})

	for _, tc := range []struct {
		name      string
		mutate    func(*probeStream)
		wantSwap  bool
		wantBlock bool
	}{
		{
			name:      "180 degree side data rotation",
			mutate:    func(s *probeStream) { s.SideData = []sideData{{Type: "Display Matrix", Rotation: 180}} },
			wantSwap:  false,
			wantBlock: true,
		},
		{
			name:      "-180 degree rotate tag",
			mutate:    func(s *probeStream) { s.Tags.Rotate = "-180" },
			wantSwap:  false,
			wantBlock: true,
		},
		{
			name:      "90 degree rotation",
			mutate:    func(s *probeStream) { s.SideData = []sideData{{Type: "Display Matrix", Rotation: 90}} },
			wantSwap:  true,
			wantBlock: true,
		},
		{
			name: "horizontal flip display matrix with rotation 0",
			mutate: func(s *probeStream) {
				s.SideData = []sideData{{
					Type: "Display Matrix",
					DisplayMatrix: "\n00000000:       -65536           0           0\n" +
						"00000001:            0       65536           0\n" +
						"00000002:            0           0  1073741824\n",
					Rotation: 0,
				}}
			},
			wantSwap:  false,
			wantBlock: true,
		},
		{
			name: "vertical flip display matrix with rotation 0",
			mutate: func(s *probeStream) {
				s.SideData = []sideData{{
					Type: "Display Matrix",
					DisplayMatrix: "\n00000000:        65536           0           0\n" +
						"00000001:            0      -65536           0\n" +
						"00000002:            0           0  1073741824\n",
					Rotation: 0,
				}}
			},
			wantSwap:  false,
			wantBlock: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pr := testProbeResult(1920, 1080, "1:1")
			tc.mutate(&pr.Streams[0])
			pl, err := newPlan(pr)
			if err != nil {
				t.Fatal(err)
			}
			if got := rotated(pl.stream); got != tc.wantSwap {
				t.Fatalf("rotated = %v, want %v", got, tc.wantSwap)
			}
			if got := hasDisplayTransform(pl.stream); got != tc.wantBlock {
				t.Fatalf("hasDisplayTransform = %v, want %v", got, tc.wantBlock)
			}
			if _, ok, _ := passthroughCandidate(pl, top); ok == tc.wantBlock {
				t.Fatalf("passthroughCandidate ok = %v, want %v", ok, !tc.wantBlock)
			}
		})
	}
}

func TestParsePacketScanGuardsNaNAndInf(t *testing.T) {
	input := strings.Join([]string{
		"N/A,N/A,0.04",
		"NaN,N/A,0.04",
		"+Inf,N/A,0.04",
		"10.0,N/A,NaN",
		"10.5,N/A,+Inf",
		"11.0,N/A,-1.0",
		"11.5,N/A,0.5",
		"11.9,11.8,0.1,",
	}, "\n") + "\n"
	scan, err := parsePacketScan(strings.NewReader(input))
	if err != nil {
		t.Fatalf("parsePacketScan failed: %v", err)
	}
	if scan.Count != 5 || scan.demuxed != 8 {
		t.Fatalf("Count = %d of %d, want 5 of 8", scan.Count, scan.demuxed)
	}
	if math.IsNaN(scan.Start) || math.IsInf(scan.Start, 0) || scan.Start != 10.0 {
		t.Fatalf("Start = %v, want 10.0", scan.Start)
	}
	if math.IsNaN(scan.End) || math.IsInf(scan.End, 0) || scan.End != 12.0 {
		t.Fatalf("End = %v, want 12.0", scan.End)
	}
}

func TestLimitedBufferEnforcesCap(t *testing.T) {
	lb := &limitedBuffer{limit: 16}
	if _, err := lb.Write([]byte("0123456789abcdef")); err != nil {
		t.Fatalf("write up to limit failed: %v", err)
	}
	if _, err := lb.Write([]byte("x")); !errors.Is(err, errCommandOutputTooLarge) {
		t.Fatalf("write past limit = %v, want errCommandOutputTooLarge", err)
	}
}

func TestRemoteInputOptionsHardened(t *testing.T) {
	opts := remoteInputOptions(sourceDemuxers)
	if idx := slices.Index(opts, "-protocol_whitelist"); idx < 0 || idx+1 >= len(opts) {
		t.Fatalf("missing -protocol_whitelist in %v", opts)
	} else if strings.Contains(opts[idx+1], "crypto") {
		t.Fatalf("remoteInputOptions still allows crypto protocol: %q", opts[idx+1])
	}
	if !slices.Contains(opts, "-rw_timeout") {
		t.Fatalf("missing -rw_timeout in %v", opts)
	}
}

func TestMediaToolsRejectTruncatedReads(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	messages := []string{"Stream ends prematurely at 4096, should be 8192", "Error during demuxing: Input/output error", "Error during demuxing: Server returned 5XX Server Error reply"}
	script := `#!/bin/sh
printf '%s\n' "$TOOL_DIAGNOSTIC" >&2
if [ "$TOOL_MORE_STDERR" = 1 ]; then
	printf '%20000s\n' '' >&2
fi
exit 0
`
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		must(t, os.WriteFile(filepath.Join(dir, tool), []byte(script), 0o700))
	}
	for _, tc := range []struct {
		name string
		call func() error
	}{
		{"encode without progress", func() error { return run(t.Context(), io.Discard, "ffmpeg") }},
		{"probe", func() error { _, err := command(t.Context(), "ffprobe"); return err }},
		{"encode with progress", func() error {
			_, _, err := ffmpegProgressTail(t.Context(), func(float64) {})
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TOOL_MORE_STDERR", "0")
			for _, warning := range []string{"an ordinary warning", "Error during demuxing: Invalid data found when processing input"} {
				t.Setenv("TOOL_DIAGNOSTIC", warning)
				must(t, tc.call())
			}
			for _, message := range messages {
				t.Setenv("TOOL_DIAGNOSTIC", message)
				for _, more := range []string{"0", "1"} {
					t.Setenv("TOOL_MORE_STDERR", more)
					err := tc.call()
					if err == nil || !strings.Contains(err.Error(), message) || !storageRead(err) {
						t.Errorf("exit 0 with %q (more stderr=%s) returned %v, want a storage read error with the diagnostic", message, more, err)
					}
				}
			}
		})
	}
}

// Packed-bitstream AVI (video 651, DivX) gives most packets a decode time
// only: they are placed by it, so the rate and the end are the stream's.
func TestPacketScanPlacesPacketsByDecodeTime(t *testing.T) {
	var b strings.Builder
	for i := range 3000 {
		pts := "N/A"
		if i >= 2000 && i%100 == 0 {
			pts = strconv.FormatFloat(float64(i)/30, 'f', 6, 64)
		}
		fmt.Fprintf(&b, "%s,%.6f,0.008342\n", pts, float64(i)/30)
	}
	scan, err := parsePacketScan(strings.NewReader(b.String()))
	if err != nil {
		t.Fatal(err)
	}
	if fps := float64(scan.Count) / (scan.End - scan.Start); scan.Count != 3000 || scan.Start != 0 || math.Abs(fps-30) > 0.1 || math.Abs(scan.End-99.975) > 0.01 {
		t.Fatalf("scan %+v: %.3f packets a second", scan, fps)
	}
}

func TestEncodeLoopLeavesFailedRunForRegeneration(t *testing.T) {
	dsn := os.Getenv("CONTENTKIT_TEST_URL")
	if dsn == "" {
		t.Skip("CONTENTKIT_TEST_URL is required for the video worker integration test")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	must(t, err)
	t.Cleanup(pool.Close)
	schema := "ck_video_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, err := pool.Exec(ctx, "DROP SCHEMA IF EXISTS "+pgx.Identifier{schema}.Sanitize()+" CASCADE")
		if err != nil {
			t.Error(err)
		}
	})
	must(t, workqueue.Migrate(ctx, pool, schema, slog.Default()))
	locks := pglock.New(pool.Config())
	t.Cleanup(locks.Close)

	reg, err := mediastore.NewRegistry(media.Config{
		Scope: layout.Scope{TenantID: uuid.NewString(), AppID: uuid.NewString()},
		Kinds: []media.Kind{{
			Name:    "clip",
			Uploads: []media.Upload{{Path: "source", Types: []string{"video/mp4"}, MaxBytes: 1 << 20}},
			Private: []media.Private{{Name: "stream", From: "source", To: "streams/", HLS: &media.HLS{Ladder: []int{144}}}},
		}},
	}, mediastore.Hooks{})
	must(t, err)
	id, err := uuid.NewV7()
	must(t, err)
	ref, err := reg.Ref("clip", id.String())
	must(t, err)
	item, err := reg.Item(ref)
	must(t, err)
	f := media.File{Path: "source.mp4", Type: "video/mp4", Blob: "internal/" + strings.Repeat("a", 64)}
	key, err := item.Blob(f.Blob)
	must(t, err)
	m := &mediastore.Manifest{V: media.ManifestVersion, Files: []media.File{f}}
	m.SetFailed(f.Path, errors.New("previous attempt failed"))
	data, err := json.Marshal(m)
	must(t, err)
	store := &encodeLoopTestStore{manifest: data, manifestKey: item.ManifestKey(), sourceKey: key}
	ms, err := mediastore.NewManifests(store, reg, mediastore.ManifestOptions{})
	must(t, err)
	encoder := &Encoder{c: Config{Codecs: []media.Codec{media.CodecH264}}, ms: ms, store: store}
	c := WorkerConfig{Encoder: encoder, Pool: pool, Schema: schema, Locks: locks}
	p := item.Kind().PrivateFor(f.Path)[0]
	pr := testProbeResult(256, 144, "1:1")
	pl, err := newPlan(pr)
	must(t, err)
	rungs, err := stages(p, pl)
	must(t, err)
	spec := runSpec(p, encoder.fp(p, f))
	must(t, c.insertRuns(ctx, ref, f.Path, f.Blob, "etag", spec, pr, rungs, [][][2]int64{{{0, 5000}, {5000, 10000}}}, 0, ""))
	_, err = pool.Exec(ctx, "UPDATE "+c.chunkTable()+" SET state = 'done' WHERE ordinal = 0")
	must(t, err)

	job := &river.Job[workqueue.DerivativeArgs]{
		JobRow: &rivertype.JobRow{Metadata: []byte(`{"contentkit_video_initialized":true}`)},
		Args:   workqueue.DerivativeArgs{Ref: ref, Preset: p.Name},
	}
	err = c.Run(ctx, job)
	var state string
	must(t, pool.QueryRow(ctx, "SELECT state FROM "+c.runTable()).Scan(&state))
	if err != nil || state != "planned" {
		t.Fatalf("failed upload advanced run to %q, worker returned %v; want planned work kept for regeneration", state, err)
	}
	must(t, pool.QueryRow(ctx, "SELECT state FROM "+c.chunkTable()+" WHERE ordinal = 0").Scan(&state))
	if state != "done" {
		t.Fatalf("completed checkpoint became %q", state)
	}
}

type encodeLoopTestStore struct {
	media.Store
	manifest               []byte
	manifestKey, sourceKey string
}

func (s *encodeLoopTestStore) Get(_ context.Context, key string, _ media.GetOptions) (io.ReadCloser, media.Object, error) {
	if key != s.manifestKey {
		return nil, media.Object{}, mediastore.ErrNotFound
	}
	return io.NopCloser(bytes.NewReader(s.manifest)), media.Object{Key: key, ETag: "manifest"}, nil
}

func (s *encodeLoopTestStore) Head(_ context.Context, key string) (media.Object, error) {
	if key != s.sourceKey {
		return media.Object{}, mediastore.ErrNotFound
	}
	return media.Object{Key: key, ETag: "etag"}, nil
}

func (s *encodeLoopTestStore) PresignGet(context.Context, string, time.Duration) (media.PresignedRequest, error) {
	return media.PresignedRequest{}, errors.New("worker tried to open the failed upload for encoding")
}
