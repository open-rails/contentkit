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

// encodeChunks encodes each chunk of rung r as encodeChunk does and checks
// its playlists as a chunk's upload does; it returns the seconds encoded.
func encodeChunks(t *testing.T, src string, pl plan, r rung, bounds [][2]int64) float64 {
	t.Helper()
	var seconds float64
	for i, b := range bounds {
		dir := filepath.Join(t.TempDir(), "chunk")
		must(t, os.Mkdir(dir, 0o755))
		ps := pass{rung: r, codecs: []media.Codec{media.CodecAV1, media.CodecH264}, noTracks: true,
			start: float64(b[0]) / 1000, duration: float64(b[1]-b[0]) / 1000, enc: cpuTest}
		if err := ladder(context.Background(), src, dir, pl, ps, nil); err != nil {
			t.Fatalf("chunk %d %v: %v", i, b, err)
		}
		for _, c := range ps.codecs {
			name := filepath.Join(dir, renditionName(r.n, c))
			st, err := os.Stat(name + ".mp4")
			must(t, err)
			p, err := parsePlaylist(name+".m3u8", st.Size())
			if err != nil {
				t.Fatalf("chunk %d %v: %v", i, b, err)
			}
			if c == media.CodecAV1 {
				for _, s := range p.segments {
					seconds += s.Seconds
				}
			}
		}
	}
	return seconds
}

// A container that runs a few milliseconds past a chunk boundary while its
// last frame starts before it (legacy 23.976 fps uploads) once got a last
// chunk with no frame, encoded as an empty segment the upload refused.
func TestShortTailJoinsTheChunkBefore(t *testing.T) {
	src := filepath.Join(t.TempDir(), "tail.mp4")
	// 576 frames at 2.3976 fps: the last starts at 239.82 s and ends at 240.24 s.
	ffmpeg(t, "-f", "lavfi", "-i", "testsrc2=s=256x144:r=2400/1001", "-frames:v", "576", "-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", src)
	pl := sourcePlan(t, src)
	r := rung{n: 144, w: 256, h: 144}
	bounds, err := chunkBounds(pl, []rung{r}, 2, 5*time.Minute)
	must(t, err)
	if len(bounds) != 1 || bounds[0] != [2]int64{0, 240240} {
		t.Fatalf("bounds %v; want one chunk to 240240 ms", bounds)
	}
	if got := encodeChunks(t, src, pl, r, bounds); math.Abs(got-240.24) > 0.5 {
		t.Fatalf("encoded %.3f s of 240.24", got)
	}
	// Longer tails stay chunks of their own.
	pl.duration = 244.5
	bounds, err = chunkBounds(pl, []rung{r}, 2, 5*time.Minute)
	must(t, err)
	if len(bounds) != 2 || bounds[1] != [2]int64{240000, 244500} {
		t.Fatalf("bounds %v", bounds)
	}
}

// A 4:2:0 source whose H.264 VUI declares the identity (GBR) matrix: SVT-AV1
// refuses to encode it so tagged, and no 4:2:0 rendition is GBR.
func TestIdentityMatrixSourceEncodes(t *testing.T) {
	src := filepath.Join(t.TempDir(), "gbr.mp4")
	ffmpeg(t, "-f", "lavfi", "-i", "testsrc2=s=256x144:r=12:d=2", "-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-x264-params", "colormatrix=GBR", src)
	pl := sourcePlan(t, src)
	if pl.color.matrix != "gbr" {
		t.Fatalf("source matrix %q", pl.color.matrix)
	}
	r := rung{n: 144, w: 256, h: 144}
	if args := strings.Join(ladderArgs(src, "/d", pl, pass{rung: r, codecs: []media.Codec{media.CodecAV1}, enc: cpuTest}), " "); !strings.Contains(args, "setsar=1,setparams=colorspace=unknown[v0]") {
		t.Fatalf("filter keeps the identity matrix: %s", args)
	}
	dir := t.TempDir()
	must(t, ladder(context.Background(), src, dir, pl, pass{rung: r, codecs: []media.Codec{media.CodecAV1, media.CodecH264}, noTracks: true, enc: cpuTest}, nil))
	for _, c := range []media.Codec{media.CodecAV1, media.CodecH264} {
		if s := probeFile(t, filepath.Join(dir, renditionName(144, c)+".mp4")).Streams[0]; s.Matrix == "gbr" {
			t.Fatalf("%s rendition declares the identity matrix", c)
		}
	}
}
