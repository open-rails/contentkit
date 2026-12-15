package critical_test

import (
	"bytes"
	"context"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	ck "github.com/open-rails/contentkit"
	"github.com/open-rails/contentkit/catalog"
	"github.com/open-rails/contentkit/kinds"
	"github.com/open-rails/contentkit/media"
	"github.com/open-rails/contentkit/media/worker"
)

// A video upload whose meta says default_subs plays its first subtitle track
// by default: its master playlist marks that track DEFAULT=YES. Without it
// every subtitle track is the viewer's to turn on.
func TestMediaDefaultSubtitles(t *testing.T) {
	m := newResilientMedia(t, func(c *ck.Config) {
		c.Content.Kinds["clip"] = kinds.Kind{Route: "clips", Presentation: "player", Versions: kinds.VersionRules{Languages: "one", Hidden: true}}
		c.Media.Config.Kinds = append(c.Media.Config.Kinds, media.Kind{Name: "clip", KeepOriginals: true,
			Uploads: []media.Upload{{Path: "source", Types: []string{"video/mp4"}, MaxBytes: 10 << 20}},
			Private: []media.Private{{Name: "stream", From: "source", To: "streams/", HLS: &media.HLS{Ladder: []int{144}}}},
		})
	})
	config := m.config
	config.VideoCodecs = []media.Codec{media.CodecH264}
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
				t.Errorf("stop worker: %v", err)
			}
		case <-time.After(20 * time.Second):
			t.Error("worker did not stop")
		}
	})
	admin := m.app.engine.Client()
	dir := t.TempDir()
	subs := filepath.Join(dir, "subs.srt")
	must(t, os.WriteFile(subs, []byte("1\n00:00:00,000 --> 00:00:01,500\nfirst\n\n2\n00:00:01,500 --> 00:00:02,000\nsecond\n"), 0o600))
	source := filepath.Join(dir, "subtitled.mp4")
	hdrFFmpeg(t, "-f", "lavfi", "-i", "testsrc2=s=256x144:r=12:d=2", "-i", subs, "-map", "0:v", "-map", "1:s",
		"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-c:s", "mov_text", "-metadata:s:s:0", "language=eng", "-movflags", "+faststart", source)
	data, err := os.ReadFile(source)
	must(t, err)
	subtitles := regexp.MustCompile(`(?m)^#EXT-X-MEDIA:TYPE=SUBTITLES,.*$`)
	master := func(t *testing.T, meta map[string]any) ([]string, versionRef) {
		t.Helper()
		item, err := admin.PostContents(t.Context(), catalog.ContentInput{Kind: "clip", Versions: []catalog.VersionInput{{Languages: []string{"en"}, Text: map[string]catalog.VersionText{"en": {Title: "Subtitled"}}}}})
		must(t, err)
		ref := versionRef{Kind: "clip", ID: item.ID, Version: item.Versions[0].ID}
		_, err = admin.IngestMedia(t.Context(), http.DefaultClient, ref.Media(), uuid.NewString(), []ck.MediaFile{{Path: "source.mp4", Type: "video/mp4", Body: bytes.NewReader(data), Meta: meta}})
		must(t, err)
		waitForWithin(t, 2*time.Minute, func() bool {
			time.Sleep(50 * time.Millisecond)
			read := editorRead(t, admin, ref.Media())
			if read.Status != nil && read.Status.FailureCount != 0 {
				t.Fatalf("processing failed: %+v", read.Status.Failures)
			}
			return read.State == media.StateReady && len(read.HLS) == 1
		})
		playlist, err := admin.GetMediaHls(t.Context(), ref.Kind, ref.Version, "streams/master.m3u8", ck.GetMediaHlsQuery{Editor: true})
		must(t, err)
		if playlist.Status != http.StatusOK {
			t.Fatalf("master: %d %s", playlist.Status, playlist.Body)
		}
		return subtitles.FindAllString(string(playlist.Body), -1), ref
	}
	t.Run("CK-J12-S12_an_upload_that_says_so_plays_its_first_subtitle_track_by_default", func(t *testing.T) {
		tracks, ref := master(t, map[string]any{media.MetaDefaultSubs: true})
		if len(tracks) != 1 || !regexp.MustCompile(`DEFAULT=YES,AUTOSELECT=YES`).MatchString(tracks[0]) {
			t.Fatalf("subtitle tracks %q, want it on by default", tracks)
		}
		t.Run("editor_non_image_previews_download", func(t *testing.T) {
			_, err := admin.PostContentPublish(t.Context(), ref.ID, catalog.PublishInput{})
			must(t, err)
			awaitEditionPublication(t, m.app, admin, ref.ID, ref.Version)
			read := editorRead(t, admin, ref.Media())
			var original, captions bool
			for _, file := range read.Files {
				switch {
				case file.Upload && file.Type == "video/mp4":
					original = true
				case !file.Upload && file.Type == "text/vtt":
					captions = true
					if !strings.HasPrefix(file.URL, m.app.cfg.Media.BaseURL+"/") {
						t.Fatal("published captions did not use the gateway")
					}
				default:
					continue
				}
				req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, file.URL, nil)
				must(t, err)
				res, err := http.DefaultClient.Do(req)
				must(t, err)
				res.Body.Close()
				contentType, _, _ := mime.ParseMediaType(res.Header.Get("Content-Type"))
				disposition, _, _ := mime.ParseMediaType(res.Header.Get("Content-Disposition"))
				t.Logf("%s: status=%d Content-Type=%q Content-Disposition=%q", file.Path, res.StatusCode, res.Header.Get("Content-Type"), res.Header.Get("Content-Disposition"))
				if res.StatusCode != http.StatusOK || contentType != file.Type || disposition != "attachment" {
					t.Errorf("%s: want HTTP 200, Content-Type %s and attachment disposition", file.Path, file.Type)
				}
			}
			if !original || !captions {
				t.Fatal("expected both the editor source and the published WebVTT captions")
			}
		})
	})
	t.Run("CK-J12-S12_without_it_every_subtitle_track_is_off_by_default", func(t *testing.T) {
		tracks, _ := master(t, nil)
		if len(tracks) != 1 || !regexp.MustCompile(`DEFAULT=NO,`).MatchString(tracks[0]) {
			t.Fatalf("subtitle tracks %q, want one off by default", tracks)
		}
	})
}
