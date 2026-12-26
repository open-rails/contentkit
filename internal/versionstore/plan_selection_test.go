package versionstore

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"testing"
	"time"

	"github.com/open-rails/contentkit/access"
	mediastore "github.com/open-rails/contentkit/internal/mediastore"
	"github.com/open-rails/contentkit/kinds"
	"github.com/open-rails/contentkit/media"
	"github.com/open-rails/contentkit/media/layout"
)

func TestReleaseAccessTightening(t *testing.T) {
	now := time.Now()
	public := access.Rule{Level: access.Public}
	buy := access.Rule{Level: access.PPV}
	members := access.Rule{Level: access.ChannelLevel, ChannelID: "members"}
	tiers := access.Rule{Level: access.TierLevel, Tiers: []string{"gold", "silver"}}
	gold := access.Rule{Level: access.TierLevel, Tiers: []string{"gold"}}
	timed := access.Rule{Level: access.PPV, Releases: []access.Release{
		{Level: access.ChannelLevel, ChannelID: "members", At: now},
	}}
	preview := access.Rule{Level: access.PPV, Preview: &access.Preview{Pages: 2}}
	for _, tc := range []struct {
		name      string
		from, to  access.Rule
		withdraws bool
	}{
		{"free to paid", public, buy, true},
		{"public to members", public, members, true},
		{"one tier removed", tiers, gold, true},
		{"one tier added", gold, tiers, false},
		{"members moved to an elapsed release", members, timed, false},
		{"elapsed members release removed", timed, buy, true},
		{"preview removed", preview, buy, true},
		{"paid opened to everyone", buy, public, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tightens(tc.from, tc.to, kinds.Kind{}, now); got != tc.withdraws {
				t.Fatalf("access tightening = %v, want %v", got, tc.withdraws)
			}
		})
	}
}

func testBlob(seed string) string {
	sum := sha256.Sum256([]byte(seed))
	return layout.AreaInternal + "/" + hex.EncodeToString(sum[:])
}

func testRegisteredKind(t *testing.T) *mediastore.RegisteredKind {
	t.Helper()
	reg, err := mediastore.NewRegistry(media.Config{
		Scope:   layout.Scope{TenantID: "00000000-0000-0000-0000-000000000001", AppID: "00000000-0000-0000-0000-000000000002"},
		BaseURL: "https://media.example.com",
		Kinds: []media.Kind{{
			Name:     "comic",
			Versions: true,
			Uploads: []media.Upload{
				{Path: "cover.png", Types: []string{"image/png"}, MaxBytes: 1 << 20},
				{Path: "pages/{name}", Types: []string{"image/png"}, MaxBytes: 1 << 20},
				{Path: "audio/{name}", Types: []string{"audio/wav"}, MaxBytes: 1 << 20},
			},
			Private: []media.Private{
				{Name: "reader", From: "pages/{name}", To: "reader/{name}.webp", Image: &media.Image{Width: 1200, Quality: 80}},
			},
			Public: []media.Public{
				{Name: media.CoverPreset, From: "cover.png", To: "cover.webp", Image: media.Image{Width: 600, Quality: 80}},
			},
			Publish: &media.Publish{
				Pages:      "pages/{name}",
				Renditions: []string{"reader"},
				Playback:   "audio/{name}",
			},
		}},
	}, mediastore.Hooks{})
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	k, err := reg.Kind("comic")
	if err != nil {
		t.Fatalf("Kind: %v", err)
	}
	return k
}

func TestResolveChapterStartsRejectsEmptyStartPage(t *testing.T) {
	pages := []page{{Path: "pages/01.png", SourceHash: "h1"}, {Path: "pages/02.png", SourceHash: "h2"}}
	_, err := resolveChapterStarts([]segment{{Position: 0, Start: 0, End: 2}}, pages)
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected ErrInvalid for empty start_page, got %v", err)
	}
}

func TestSelectionOfDedupBeforeSpreadCoverage(t *testing.T) {
	k := testRegisteredKind(t)
	dupSpreadBlob := testBlob("same-spread")
	single3Blob := testBlob("single-3")
	single4Blob := testBlob("single-4")
	single1Blob := testBlob("single-1")

	m := &mediastore.Manifest{
		V: media.ManifestVersion,
		Files: []media.File{
			// Surviving spread 1-2
			{Path: "pages/01-02.png", Blob: dupSpreadBlob, Type: "image/png", Meta: map[string]any{"page": map[string]any{
				"source_name": "01-02.png",
				"span":        map[string]any{"from": 1, "to": 2},
			}}},
			// Single 1 covered by surviving spread 1-2
			{Path: "pages/01.png", Blob: single1Blob, Type: "image/png", Meta: map[string]any{"page": map[string]any{
				"source_name": "01.png",
				"span":        map[string]any{"from": 1, "to": 1},
			}}},
			// Duplicate spread 3-4 (byte-identical to 01-02.png): dedup rejects it BEFORE spread coverage
			{Path: "pages/03-04.png", Blob: dupSpreadBlob, Type: "image/png", Meta: map[string]any{"page": map[string]any{
				"source_name": "03-04.png",
				"span":        map[string]any{"from": 3, "to": 4},
			}}},
			// Singles 3 and 4 must stay included because 03-04.png was already rejected as duplicate
			{Path: "pages/03.png", Blob: single3Blob, Type: "image/png", Meta: map[string]any{"page": map[string]any{
				"source_name": "03.png",
				"span":        map[string]any{"from": 3, "to": 3},
			}}},
			{Path: "pages/04.png", Blob: single4Blob, Type: "image/png", Meta: map[string]any{"page": map[string]any{
				"source_name": "04.png",
				"span":        map[string]any{"from": 4, "to": 4},
			}}},
		},
	}

	sel := selectionOf(k, m)
	byPath := map[string]selectedPage{}
	for _, p := range sel.Pages {
		byPath[p.Path] = p
	}
	if !byPath["pages/01-02.png"].Included {
		t.Fatalf("expected 01-02.png included, got %+v", byPath["pages/01-02.png"])
	}
	if byPath["pages/01.png"].Included || byPath["pages/01.png"].Decision.Reason != "covered_by_joined_page" {
		t.Fatalf("expected 01.png covered_by_joined_page, got %+v", byPath["pages/01.png"])
	}
	if byPath["pages/03-04.png"].Included || byPath["pages/03-04.png"].Decision.Reason != "duplicate" {
		t.Fatalf("expected 03-04.png rejected as duplicate, got %+v", byPath["pages/03-04.png"])
	}
	if !byPath["pages/03.png"].Included || !byPath["pages/04.png"].Included {
		t.Fatalf("expected singles 03 and 04 kept when duplicate spread rejected: 03=%+v 04=%+v", byPath["pages/03.png"], byPath["pages/04.png"])
	}
	if sel.Selected != 3 {
		t.Fatalf("expected 3 selected pages, got %d", sel.Selected)
	}
}

func TestCurrentPathsKeepsThePagesOwnFileWhenACoverHasTheSameBytes(t *testing.T) {
	shared := testBlob("same-bytes")
	reader := media.File{Path: "reader/renamed.webp", From: "pages/renamed.png", Preset: "reader", Blob: shared}
	cover := media.File{Path: "cover.webp", From: "cover.png", Preset: media.CoverPreset, Blob: shared}
	for _, files := range [][]media.File{{reader, cover}, {cover, reader}} {
		pages := []page{{Files: []rendition{{Preset: "reader", Path: "reader/01.webp", Blob: shared}}}}
		if !currentPaths(pages, &mediastore.Manifest{Files: files}) || pages[0].Files[0].Path != reader.Path {
			t.Fatalf("page file resolved to %q, want its own %q", pages[0].Files[0].Path, reader.Path)
		}
	}
	pages := []page{{Files: []rendition{{Preset: "reader", Blob: shared}}}}
	if currentPaths(pages, &mediastore.Manifest{Files: []media.File{{Path: "reader/01.webp", Preset: "reader", Blob: testBlob("other")}}}) {
		t.Fatal("a page resolved after its bytes were gone")
	}
}

func TestTracksOfSkipsFailedAudioAndIgnoresLegacyM4A(t *testing.T) {
	k := testRegisteredKind(t)
	goodBlob := testBlob("good-wav")
	failedBlob := testBlob("failed-wav")
	legacyM4ABlob := testBlob("legacy-m4a")

	m := &mediastore.Manifest{
		V: media.ManifestVersion,
		Files: []media.File{
			{Path: "audio/good.wav", Blob: goodBlob, Type: "audio/wav", Size: 128, Dur: 1.5},
			{Path: "audio/failed.wav", Blob: failedBlob, Type: "audio/wav", Size: 128, Failed: &media.Failure{Of: failedBlob + ".", Code: "corrupt"}},
			{Path: "audio/good/audio.m4a", From: "audio/good.wav", Blob: legacyM4ABlob, Type: "audio/mp4", Size: 64, Dur: 1.5},
		},
	}

	tracks, err := tracksOf(k, m)
	if err != nil {
		t.Fatalf("tracksOf: %v", err)
	}
	if len(tracks) != 1 {
		t.Fatalf("expected 1 track (failed audio skipped), got %+v", tracks)
	}
	if tracks[0].File.Path != "audio/good.wav" || tracks[0].File.Blob != goodBlob {
		t.Fatalf("expected original audio/good.wav (ignoring legacy /audio.m4a), got %+v", tracks[0].File)
	}
}

func TestAssignWantAreas(t *testing.T) {
	k := testRegisteredKind(t)
	p1 := testBlob("p1")
	r1 := testBlob("r1")
	r2 := testBlob("r2")
	cov := testBlob("cov")
	aud := testBlob("aud")
	m1 := testBlob("m1")
	ed1 := testBlob("ed1")

	m := &mediastore.Manifest{
		V: media.ManifestVersion,
		Files: []media.File{
			{Path: "pages/01.png", Blob: p1, Type: "image/png", Master: &media.Master{Blob: m1, Of: p1, Recipe: "webp-q90"}, Editor: &media.EditorImage{Blob: ed1, FP: "fp1"}},
			{Path: "reader/01.webp", From: "pages/01.png", Preset: "reader", Blob: r1, Type: "image/webp"},
			{Path: "reader/02.webp", From: "pages/02.png", Preset: "reader", Blob: r2, Type: "image/webp"},
			{Path: "cover.webp", From: "cover.png", Preset: media.CoverPreset, Blob: cov, Type: "image/webp"},
			{Path: "audio/voice.wav", Blob: aud, Type: "audio/wav"},
		},
	}

	want := assignWantAreas(
		k, m, layout.AreaPrivate,
		map[string]bool{"pages/01.png": true, "audio/voice.wav": true},
		map[string]bool{"reader/02.webp": true},
		map[string]bool{"reader/01.webp": true},
	)
	if got := want["cover.webp"]; got != layout.AreaPublic {
		t.Fatalf("cover area = %q, want public", got)
	}
	if got := want["reader/01.webp"]; got != layout.AreaPublic {
		t.Fatalf("previewed reader output = %q, want public", got)
	}
	if got := want["reader/02.webp"]; got != layout.AreaPrivate {
		t.Fatalf("kept reader output = %q, want private", got)
	}
	if got := want["audio/voice.wav"]; got != layout.AreaPrivate {
		t.Fatalf("served audio = %q, want private", got)
	}
	if got := want[wantMaster("pages/01.png")]; got != layout.AreaPrivate {
		t.Fatalf("served master = %q, want private", got)
	}
	if got := want[wantEditor("pages/01.png")]; got != layout.AreaInternal {
		t.Fatalf("editor view = %q, want internal", got)
	}
	if got := want["pages/01.png"]; got != layout.AreaInternal {
		t.Fatalf("page original = %q, want internal", got)
	}
}
