package video

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/open-rails/contentkit/media"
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
