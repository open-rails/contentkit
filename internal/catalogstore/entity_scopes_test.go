package catalogstore

import (
	"encoding/json"
	"maps"
	"testing"

	catalog "github.com/open-rails/contentkit/catalog"
)

func TestScopedEntitiesPosition(t *testing.T) {
	pos2 := 2
	pos0 := 0
	names := map[string]catalog.EntitySummary{
		"s1": {ID: "s1", Kind: "season", Slug: "season-1", Name: "Season 1", Names: map[string]string{"en": "Season 1", "ja": "シーズン1"}},
		"s0": {ID: "s0", Kind: "season", Slug: "season-0", Name: "Season 0"},
		"t1": {ID: "t1", Kind: "tag", Slug: "action", Name: "Action"},
	}

	got := scopedEntities([]scopedMember{
		{entity: "t1", role: ""},
		{entity: "s1", role: "episode", position: &pos2},
		{entity: "s0", role: "", position: &pos0},
		{entity: "missing", role: "", position: &pos2},
	}, names)

	if len(got) != 3 {
		t.Fatalf("len(got) = %d, want 3: %+v", len(got), got)
	}
	// Deterministic (Kind, Slug, Role) order: season/season-0, season/season-1, tag/action.
	if got[0].Slug != "season-0" || got[0].Position == nil || *got[0].Position != 0 {
		t.Fatalf("got[0] = %+v, want season-0 with position 0", got[0])
	}
	if got[1].Slug != "season-1" || got[1].Role != "episode" || got[1].Position == nil || *got[1].Position != 2 {
		t.Fatalf("got[1] = %+v, want season-1 role=episode with position 2", got[1])
	}
	if got[2].Slug != "action" || got[2].Position != nil {
		t.Fatalf("got[2] = %+v, want action with nil position", got[2])
	}

	// Mutating original pointer or Names map must not alias the returned EntitySummary.
	pos2 = 99
	names["s1"].Names["ja"] = "mutated"
	if *got[1].Position != 2 {
		t.Fatalf("got[1].Position aliased input pointer: got %d, want 2", *got[1].Position)
	}
	if !maps.Equal(got[1].Names, map[string]string{"en": "Season 1", "ja": "シーズン1"}) {
		t.Fatalf("got[1].Names aliased input map: %+v", got[1].Names)
	}

	// Verify JSON serialization omits nil position, keeps 0 / positive positions,
	// and never writes export-only Names on the HTTP wire.
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	var decoded []map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if v, ok := decoded[0]["position"]; !ok || v != float64(0) {
		t.Fatalf("decoded[0] position = (%v, %v), want (0, true)", v, ok)
	}
	if v, ok := decoded[1]["position"]; !ok || v != float64(2) {
		t.Fatalf("decoded[1] position = (%v, %v), want (2, true)", v, ok)
	}
	if _, ok := decoded[1]["names"]; ok {
		t.Fatalf("decoded[1] unexpectedly serialized export-only names field: %+v", decoded[1])
	}
	if _, ok := decoded[2]["position"]; ok {
		t.Fatalf("decoded[2] unexpectedly included position key: %+v", decoded[2])
	}
}
