package critical_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	ck "github.com/open-rails/contentkit"
	"github.com/open-rails/contentkit/catalog"
	"github.com/open-rails/contentkit/kinds"
	"github.com/open-rails/contentkit/media"
	"github.com/open-rails/contentkit/media/worker"
)

// Shapes of legacy uploads that once failed every attempt: a container that
// runs past its last frame's start into a new chunk (its chunk held no frame
// and was encoded as an empty segment), and a 4:2:0 H.264 source whose VUI
// declares the identity matrix (SVT-AV1 refuses it).
func TestMediaLegacyVideoSources(t *testing.T) {
	m := newResilientMedia(t, func(c *ck.Config) {
		c.Content.Kinds["clip"] = kinds.Kind{Route: "clips", Presentation: "player", Versions: kinds.VersionRules{Languages: "one", Hidden: true}}
		c.Media.Config.Kinds = append(c.Media.Config.Kinds, media.Kind{Name: "clip", KeepOriginals: true,
			Uploads: []media.Upload{{Path: "source", Types: []string{"video/mp4"}, MaxBytes: 32 << 20}},
			Private: []media.Private{{Name: "stream", From: "source", To: "streams/", HLS: &media.HLS{Ladder: []int{144}}}},
		})
	})
	config := m.config
	config.VideoCodecs = []media.Codec{media.CodecAV1, media.CodecH264}
	config.VideoEncoder, config.Preset, config.TopPreset = "cpu", "ultrafast", "ultrafast"
	config.TempDir = t.TempDir()
	processor, err := worker.New(t.Context(), config)
	must(t, err)
	run, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- processor.Run(run) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("stop codec worker: %v", err)
			}
		case <-time.After(20 * time.Second):
			t.Error("codec worker did not stop")
		}
	})
	client := m.app.engine.Client()

	for _, tc := range []struct {
		name     string
		source   []string // ffmpeg arguments before the output
		seconds  float64  // the source's video duration
		noMatrix string   // a matrix no rendition may declare
	}{
		{"CK-J12-S13_a_container_running_past_its_last_frame_into_a_new_chunk_converts",
			// 576 frames at 2.3976 fps end at 240.24 s; the last starts at 239.82 s,
			// before the 240 s chunk boundary.
			[]string{"-f", "lavfi", "-i", "testsrc2=size=256x144:rate=2400/1001", "-frames:v", "576", "-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p"}, 240.24, ""},
		{"CK-J12-S13_a_yuv420_source_tagged_with_the_identity_matrix_converts",
			[]string{"-f", "lavfi", "-i", "testsrc2=size=256x144:rate=12", "-t", "2", "-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-x264-params", "colormatrix=GBR"}, 2, "gbr"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := filepath.Join(t.TempDir(), "source.mp4")
			args := append(append([]string{"-nostdin", "-v", "error", "-threads", "1"}, tc.source...), "-an", "-movflags", "+faststart", source)
			if output, err := exec.CommandContext(t.Context(), "ffmpeg", args...).CombinedOutput(); err != nil {
				t.Fatalf("generate source: %v\n%s", err, output)
			}
			data, err := os.ReadFile(source)
			must(t, err)
			item, err := client.PostContents(t.Context(), catalog.ContentInput{Kind: "clip", Versions: []catalog.VersionInput{{Languages: []string{"en"}, Text: map[string]catalog.VersionText{"en": {Title: "Legacy source"}}}}})
			must(t, err)
			if len(item.Versions) != 1 {
				t.Fatal("clip has no unique default version")
			}
			ref := versionRef{Kind: "clip", ID: item.ID, Version: item.Versions[0].ID}
			_, err = client.IngestMedia(t.Context(), http.DefaultClient, ref.Media(), uuid.NewString(), []ck.MediaFile{{Path: "source.mp4", Type: "video/mp4", Body: bytes.NewReader(data)}})
			must(t, err)
			ready := errors.New("media processing complete")
			watch, stopWatch := context.WithTimeout(t.Context(), 3*time.Minute)
			defer stopWatch()
			err = client.WatchMedia(watch, ref.Media(), "", func(update ck.MediaProgress) error {
				if update.Read == nil || update.Read.Status == nil {
					return nil
				}
				status := update.Read.Status
				if status.FailureCount != 0 {
					return fmt.Errorf("processing failed: %+v", status.Failures)
				}
				if status.State == media.StateReady && status.Uploads.Total > 0 {
					return ready
				}
				return nil
			})
			if !errors.Is(err, ready) {
				t.Fatalf("observe processing: %v", err)
			}
			read, err := client.GetMedia(t.Context(), ref.Kind, ref.Version, ck.GetMediaQuery{Editor: true, Limit: 64})
			must(t, err)
			codecs := map[string]bool{}
			for _, file := range read.Files {
				if file.Upload || file.Type != "video/mp4" {
					continue
				}
				response, err := http.Get(file.URL)
				must(t, err)
				body, err := io.ReadAll(io.LimitReader(response.Body, 32<<20))
				response.Body.Close()
				must(t, err)
				if response.StatusCode != 200 || len(body) == 0 {
					t.Fatalf("delivered rendition %s: HTTP%d, %d bytes", file.Path, response.StatusCode, len(body))
				}
				local := filepath.Join(t.TempDir(), "rendition.mp4")
				must(t, os.WriteFile(local, body, 0600))
				output, err := exec.CommandContext(t.Context(), "ffprobe", "-v", "error", "-show_entries", "stream=codec_name,color_space:format=duration", "-of", "json", local).CombinedOutput()
				if err != nil {
					t.Fatalf("probe delivered rendition %s: %v\n%s", file.Path, err, output)
				}
				var probe struct {
					Streams []struct {
						Codec  string `json:"codec_name"`
						Matrix string `json:"color_space"`
					} `json:"streams"`
					Format struct {
						Duration string `json:"duration"`
					} `json:"format"`
				}
				must(t, json.Unmarshal(output, &probe))
				if len(probe.Streams) != 1 {
					t.Fatalf("delivered rendition %s streams %+v", file.Path, probe.Streams)
				}
				s := probe.Streams[0]
				codecs[s.Codec] = true
				if tc.noMatrix != "" && s.Matrix == tc.noMatrix {
					t.Fatalf("delivered %s rendition declares the %s matrix", s.Codec, s.Matrix)
				}
				if d, err := strconv.ParseFloat(probe.Format.Duration, 64); err != nil || d < tc.seconds-0.5 {
					t.Fatalf("delivered %s rendition runs %q s of %.2f", s.Codec, probe.Format.Duration, tc.seconds)
				}
			}
			if !codecs["av1"] || !codecs["h264"] {
				t.Fatalf("delivered video codecs %v; want av1 and h264", codecs)
			}
		})
	}
}
