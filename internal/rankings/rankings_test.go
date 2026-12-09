package rankings

import (
	"context"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/contentkit/discovery"
)

func TestValidKeyAndParseWindow(t *testing.T) {
	for _, good := range []string{"week", "30d", "popular_week", "gallery:week:en", "popular.day-1"} {
		if got, err := ValidKey(good); err != nil || got != good {
			t.Fatalf("ValidKey(%q) = (%q, %v), want (%q, nil)", good, got, err, good)
		}
	}
	for _, bad := range []string{"", "   ", "bad key", "a/b", "a?b", string(make([]byte, 129))} {
		if _, err := ValidKey(bad); err == nil {
			t.Fatalf("ValidKey(%q) succeeded, want error", bad)
		}
	}
	if w, err := ParseWindow(""); err != nil || w != DefaultWindow {
		t.Fatalf("ParseWindow(\"\") = (%q, %v), want (%q, nil)", w, err, DefaultWindow)
	}
}

func TestNormalizeSnapshotInput(t *testing.T) {
	id1, id2 := uuid.NewString(), uuid.NewString()

	items, err := NormalizeSnapshotInput(discovery.RankingSnapshotInput{
		Items: []discovery.RankingSnapshotItem{
			{ContentID: id1, Score: 9.5},
			{ContentID: id2, Score: 2.0},
		},
	})
	if err != nil {
		t.Fatalf("NormalizeSnapshotInput(items): %v", err)
	}
	if len(items) != 2 || items[0].ContentID != id1 || items[0].Score != 9.5 || items[1].ContentID != id2 {
		t.Fatalf("unexpected items: %+v", items)
	}

	fromIDs, err := NormalizeSnapshotInput(discovery.RankingSnapshotInput{ContentIDs: []string{id2, id1}})
	if err != nil {
		t.Fatalf("NormalizeSnapshotInput(content_ids): %v", err)
	}
	if len(fromIDs) != 2 || fromIDs[0].ContentID != id2 || fromIDs[1].ContentID != id1 || fromIDs[0].Score <= fromIDs[1].Score {
		t.Fatalf("unexpected content_ids normalization: %+v", fromIDs)
	}

	// Empty snapshot clears the key cleanly.
	empty, err := NormalizeSnapshotInput(discovery.RankingSnapshotInput{})
	if err != nil || len(empty) != 0 {
		t.Fatalf("empty input = (%+v, %v), want empty nil", empty, err)
	}

	// Reject supplying both items and content_ids.
	if _, err := NormalizeSnapshotInput(discovery.RankingSnapshotInput{
		Items:      []discovery.RankingSnapshotItem{{ContentID: id1}},
		ContentIDs: []string{id1},
	}); err == nil {
		t.Fatal("expected error when both items and content_ids are provided")
	}

	// Reject invalid UUID.
	if _, err := NormalizeSnapshotInput(discovery.RankingSnapshotInput{
		Items: []discovery.RankingSnapshotItem{{ContentID: "not-a-uuid"}},
	}); err == nil {
		t.Fatal("expected error for invalid UUID")
	}

	// Reject duplicate content IDs.
	if _, err := NormalizeSnapshotInput(discovery.RankingSnapshotInput{
		Items: []discovery.RankingSnapshotItem{{ContentID: id1}, {ContentID: id1}},
	}); err == nil {
		t.Fatal("expected error for duplicate content_id")
	}

	// Reject non-finite score.
	for _, bad := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		if _, err := NormalizeSnapshotInput(discovery.RankingSnapshotInput{
			Items: []discovery.RankingSnapshotItem{{ContentID: id1, Score: bad}},
		}); err == nil {
			t.Fatalf("expected error for score %v", bad)
		}
	}
}

func TestCandidateKeysPrecedence(t *testing.T) {
	got := CandidateKeys(Site{Domain: "main", Language: "en"}, List{Kind: "gallery"}, "week")
	want := []string{
		"gallery:week:main:en",
		"gallery:week:main",
		"gallery:week:en",
		"gallery:week",
		"gallery:popular_week",
		"gallery:popular:week",
		"week",
		"popular_week",
		"popular:week",
		"popular",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("CandidateKeys = %v, want %v", got, want)
	}

	ent := CandidateKeys(Site{Language: "en"}, List{Kind: "artist", Entities: true}, "30d")
	wantEnt := []string{"entities:artist:30d:en", "entities:artist:30d", "entities:artist"}
	if !slices.Equal(ent, wantEnt) {
		t.Fatalf("CandidateKeys(entities) = %v, want %v", ent, wantEnt)
	}
}

func TestEncodeDecodeRankingRoundTrip(t *testing.T) {
	id1, id2 := uuid.NewString(), uuid.NewString()
	now := time.Now().UTC().Truncate(time.Millisecond)
	in := &Ranking{
		Version:   "v1",
		UpdatedAt: now,
		Ready:     true,
		IDs:       []string{id1, id2},
		Stats:     []Stat{{Score: 42.5}, {Score: 0}},
		positions: &positions{},
	}
	out, err := decodeRanking(encodeRanking(in), "v1")
	if err != nil {
		t.Fatalf("decodeRanking: %v", err)
	}
	if !out.Ready || !out.UpdatedAt.Equal(now) || !slices.Equal(out.IDs, in.IDs) || out.Stats[0].Score != 42.5 || out.Stats[1].Score != 0 {
		t.Fatalf("round-trip mismatch: got %+v, want %+v", out, in)
	}
	if pos, ok := out.Position(id2); !ok || pos != 1 {
		t.Fatalf("Position(id2) = (%d, %v), want (1, true)", pos, ok)
	}
}

type fakeLister struct {
	admitted map[string]bool
	rest     []Row
}

func (f fakeLister) Admit(_ context.Context, ids []string) ([]string, error) {
	var out []string
	for _, id := range ids {
		if f.admitted[id] {
			out = append(out, id)
		}
	}
	return out, nil
}

func (f fakeLister) Rest(_ context.Context, after string, n int) ([]Row, error) {
	start := 0
	if after != "" {
		for i, r := range f.rest {
			if r.Key == after {
				start = i + 1
				break
			}
		}
	}
	if start >= len(f.rest) {
		return nil, nil
	}
	return f.rest[start:min(start+n, len(f.rest))], nil
}

func TestPageOrdersSnapshotThenFallback(t *testing.T) {
	id1, id2, id3, id4 := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	r := &Ranking{
		Version:   "snap-1",
		Ready:     true,
		IDs:       []string{id3, id1},
		Stats:     []Stat{{Score: 10}, {Score: 5}},
		positions: &positions{},
	}
	l := fakeLister{
		admitted: map[string]bool{id1: true, id2: true, id3: true, id4: true},
		rest:     []Row{{ID: id4, Key: "k4"}, {ID: id3, Key: "k3"}, {ID: id2, Key: "k2"}, {ID: id1, Key: "k1"}},
	}

	page1, next1, err := Page(context.Background(), r, l, Cursor{}, 2, 0)
	if err != nil {
		t.Fatalf("page1: %v", err)
	}
	if !slices.Equal(page1, []string{id3, id1}) || next1 == nil {
		t.Fatalf("page1 = (%v, %v), want ([%s %s], non-nil)", page1, next1, id3, id1)
	}

	page2, next2, err := Page(context.Background(), r, l, *next1, 2, 0)
	if err != nil {
		t.Fatalf("page2: %v", err)
	}
	// id3 and id1 already ranked; fallback emits id4 then id2 cleanly with zero duplicates.
	if !slices.Equal(page2, []string{id4, id2}) || next2 != nil {
		t.Fatalf("page2 = (%v, %v), want ([%s %s], nil)", page2, next2, id4, id2)
	}

	// Empty snapshot falls straight back to deterministic rest order with zero error.
	emptyPage, _, err := Page(context.Background(), &Ranking{}, l, Cursor{}, 4, 0)
	if err != nil {
		t.Fatalf("empty snapshot: %v", err)
	}
	if !slices.Equal(emptyPage, []string{id4, id3, id2, id1}) {
		t.Fatalf("emptyPage = %v, want fallback order", emptyPage)
	}
}
