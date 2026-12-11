package video

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/open-rails/contentkit/media"
)

var cpuTest = encoding{encoders: map[media.Codec]string{media.CodecAV1: "libsvtav1", media.CodecH264: "libx264"}, threads: 1, preset: "ultrafast", topPreset: "ultrafast"}

var tailRung = rung{n: 144, w: 256, h: 144}

// encodeBound encodes tailRung over bound b as encodeChunk does and checks its
// playlists as a chunk's upload does; it returns the AV1 seconds.
func encodeBound(t *testing.T, src string, pl plan, b [2]int64) (float64, error) {
	return encodeBoundCodecs(t, src, pl, b, []media.Codec{media.CodecAV1, media.CodecH264})
}

func encodeBoundCodecs(t *testing.T, src string, pl plan, b [2]int64, codecs []media.Codec) (float64, error) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "chunk")
	must(t, os.Mkdir(dir, 0o755))
	ps := pass{rung: tailRung, codecs: codecs, noTracks: true,
		start: float64(b[0]) / 1000, duration: float64(b[1]-b[0]) / 1000, enc: cpuTest}
	if err := ladder(context.Background(), src, dir, pl, ps, nil); err != nil {
		return 0, err
	}
	var seconds float64
	for _, c := range ps.codecs {
		name := filepath.Join(dir, renditionName(tailRung.n, c))
		st, err := os.Stat(name + ".mp4")
		must(t, err)
		p, err := parsePlaylist(name+".m3u8", st.Size())
		if err != nil {
			return 0, err
		}
		if c == codecs[0] {
			for _, s := range p.segments {
				seconds += s.Seconds
			}
		}
	}
	return seconds, nil
}

// scanned is src's plan with its packet scan, as planUpload makes it.
func scanned(t *testing.T, src string) plan {
	t.Helper()
	pr, err := probe(context.Background(), src)
	must(t, err)
	pl, err := newPlan(pr)
	must(t, err)
	scan, err := scanPackets(context.Background(), src, pl.video, inputOptions(sourceDemuxers))
	must(t, err)
	pr.Packets = &scan
	pl, err = newPlan(pr)
	must(t, err)
	return pl
}

func tailBounds(t *testing.T, pl plan) [][2]int64 {
	t.Helper()
	bounds, err := chunkBounds(pl, []rung{tailRung}, 2, 5*time.Minute)
	must(t, err)
	return bounds
}

// A last chunk in which no frame starts is encoded as an empty segment the
// chunk upload refuses (legacy uploads whose container runs a few
// milliseconds, or up to the probe's 1% tolerance, past the last frame's
// start). It joins the chunk before; a last chunk with frames stays.
func TestEmptyTailJoinsTheChunkBefore(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "tail.mp4")
	// 576 frames at 2.3976 fps: the last starts at 239.82 s and ends at 240.24 s.
	ffmpeg(t, "-f", "lavfi", "-i", "testsrc2=s=256x144:r=2400/1001", "-frames:v", "576", "-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", src)
	pl := scanned(t, src)
	if math.Abs(pl.lastStart-239.823) > 0.01 || math.Abs(pl.videoEnd-240.24) > 0.01 {
		t.Fatalf("scan: last frame at %.3f, end %.3f", pl.lastStart, pl.videoEnd)
	}
	if b := tailBounds(t, pl); len(b) != 1 || b[0] != [2]int64{0, 240240} {
		t.Fatalf("bounds %v; want one chunk to 240240 ms", b)
	}
	if _, err := encodeBound(t, src, pl, [2]int64{240000, 240240}); err == nil || !strings.Contains(err.Error(), `segment duration "0.000000"`) {
		t.Fatalf("the frameless tail on its own: %v", err)
	}
	if got, err := encodeBound(t, src, pl, [2]int64{0, 240240}); err != nil || math.Abs(got-240.24) > 0.5 {
		t.Fatalf("encoded %.3f s of 240.24: %v", got, err)
	}

	t.Run("a declared duration seconds past the last frame", func(t *testing.T) {
		long := pl
		long.duration = 245 // within newPlan's tolerance of 1 s or 1%
		if b := tailBounds(t, long); len(b) != 1 || b[0] != [2]int64{0, 245000} {
			t.Fatalf("bounds %v; want one chunk to 245000 ms", b)
		}
		if _, err := encodeBound(t, src, long, [2]int64{240000, 245000}); err == nil {
			t.Fatal("the frameless tail encoded on its own")
		}
	})

	t.Run("a sparse source", func(t *testing.T) {
		// A frame every 7 s: the last starts at 238 s, the video ends at 245 s.
		sparse := filepath.Join(dir, "sparse.mp4")
		ffmpeg(t, "-f", "lavfi", "-i", "testsrc2=s=256x144:r=1/7", "-frames:v", "35", "-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", sparse)
		sp := sourcePlan(t, sparse) // newPlan refuses under a frame a second; the bounds do not depend on it
		scan, err := scanPackets(context.Background(), sparse, sp.video, inputOptions(sourceDemuxers))
		must(t, err)
		sp.videoEnd, sp.lastStart = scan.End, *scan.Last
		b := tailBounds(t, sp)
		if len(b) != 1 || b[0] != [2]int64{0, 245000} {
			t.Fatalf("bounds %v; want one chunk to 245000 ms", b)
		}
		// SVT-AV1 v2.3.0 SIGFPEs on sub-1fps inputs (which newPlan already refuses);
		// verify the merged chunk encodes cleanly through HLS with H.264.
		if _, err := encodeBoundCodecs(t, sparse, sp, [2]int64{240000, 245000}, []media.Codec{media.CodecH264}); err == nil {
			t.Fatal("the frameless tail encoded on its own")
		}
		if _, err := encodeBoundCodecs(t, sparse, sp, b[0], []media.Codec{media.CodecH264}); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("a last chunk with frames stays", func(t *testing.T) {
		more := filepath.Join(dir, "more.mp4")
		ffmpeg(t, "-f", "lavfi", "-i", "testsrc2=s=256x144:r=2400/1001", "-frames:v", "578", "-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", more)
		// Its last frame starts at 240.66 s.
		if b := tailBounds(t, scanned(t, more)); len(b) != 2 || b[1] != [2]int64{240000, 241075} {
			t.Fatalf("bounds %v", b)
		}
	})

	t.Run("an older run's scan without its last frame", func(t *testing.T) {
		old := pl
		old.lastStart = -1
		if !old.emptyTail(240000, 240240) || !old.emptyTail(240240, 245000) || old.emptyTail(236000, 240240) {
			t.Fatal("an older scan's tail rule")
		}
	})
}

// A 4:2:0 source whose H.264 VUI declares the identity (GBR) matrix: SVT-AV1
// refuses to encode it so tagged, no 4:2:0 rendition is GBR, and its top
// rung is not copied with the tag the encoded rungs clear.
func TestIdentityMatrixSourceEncodes(t *testing.T) {
	src := filepath.Join(t.TempDir(), "gbr.mp4")
	ffmpeg(t, "-f", "lavfi", "-i", "testsrc2=s=256x144:r=12:d=2", "-c:v", "libx264", "-preset", "veryfast", "-pix_fmt", "yuv420p", "-x264-params", "colormatrix=GBR", src)
	pl := sourcePlan(t, src)
	if pl.color.matrix != "gbr" || pl.stream.Profile != "High" {
		t.Fatalf("source matrix %q profile %q", pl.color.matrix, pl.stream.Profile)
	}
	if args := strings.Join(ladderArgs(src, "/d", pl, pass{rung: tailRung, codecs: []media.Codec{media.CodecAV1}, enc: cpuTest}), " "); !strings.Contains(args, "setsar=1,setparams=colorspace=unknown[v0]") {
		t.Fatalf("filter keeps the identity matrix: %s", args)
	}
	dir := t.TempDir()
	must(t, ladder(context.Background(), src, dir, pl, pass{rung: tailRung, codecs: []media.Codec{media.CodecAV1, media.CodecH264}, noTracks: true, enc: cpuTest}, nil))
	for _, c := range []media.Codec{media.CodecAV1, media.CodecH264} {
		if s := probeFile(t, filepath.Join(dir, renditionName(144, c)+".mp4")).Streams[0]; s.Matrix == "gbr" {
			t.Fatalf("%s rendition declares the identity matrix", c)
		}
	}
	if _, ok, why := passthroughCandidate(pl, tailRung); ok || !strings.Contains(why, "identity matrix") {
		t.Fatalf("passthrough of the GBR-tagged source: %v %q", ok, why)
	}
	untagged := pl
	untagged.color.matrix = ""
	if _, ok, why := passthroughCandidate(untagged, tailRung); !ok {
		t.Fatalf("the same source untagged is no candidate: %s", why)
	}
}

// A source whose packets average under its declared rate is encoded at the
// measured rate (video 651: 47.67161345… fps). SVT-AV1 2.3 SIGFPEs on such a
// rate's long fraction once its bitrate cap is set, so the plan rounds it.
func TestMeasuredRateEncodesInAV1(t *testing.T) {
	src := filepath.Join(t.TempDir(), "src.mp4")
	ffmpeg(t, "-f", "lavfi", "-i", "testsrc2=s=256x144:r=120", "-t", "10", "-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", src)
	pr, err := probe(context.Background(), src)
	must(t, err)
	last := 9.99
	pr.Packets = &packetScan{Count: 477, End: 10.005954, Last: &last} // 47.6716163… a second
	pl, err := newPlan(pr)
	must(t, err)
	if pl.fps != 47.672 || !pl.limitFPS {
		t.Fatalf("fps %v (limited %v); want 47.672", pl.fps, pl.limitFPS)
	}
	if _, err := encodeBoundCodecs(t, src, pl, [2]int64{0, 10006}, []media.Codec{media.CodecAV1}); err != nil {
		t.Fatal(err)
	}
}
