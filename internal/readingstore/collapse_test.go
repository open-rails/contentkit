package readingstore

import (
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestCollapse(t *testing.T) {
	who, item, other := uuid.New(), uuid.New(), uuid.New()
	day := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	p := func(v uint32) *uint32 { return &v }
	got := collapse([]StateUpdate{
		{Subject: who, ContentID: item, Day: day.AddDate(0, 0, 1), LastSeen: day.Add(30 * time.Hour), Outcome: OutcomeNeutral, Furthest: 9, Position: p(9)},
		{Subject: who, ContentID: other, Day: day, LastSeen: day.Add(time.Hour), Outcome: OutcomeBounce},
		{Subject: who, ContentID: item, Day: day, LastSeen: day.Add(2 * time.Hour), Outcome: OutcomeComplete, Furthest: 4, Position: p(4)},
	})
	if len(got) != 2 {
		t.Fatalf("collapse kept %d updates", len(got))
	}
	a := got[0]
	if !a.Day.Equal(day) || !a.LastSeen.Equal(day.Add(30*time.Hour)) || a.Outcome != OutcomeComplete || a.Furthest != 9 || a.Position == nil || *a.Position != 9 {
		t.Fatalf("collapsed = %+v (position %v)", a, *a.Position)
	}

	updates := []StateUpdate{
		{Subject: who, ContentID: item, Day: day.AddDate(0, 0, 3), LastSeen: day.Add(73 * time.Hour)},
		{Subject: who, ContentID: item, Day: day, LastSeen: day.Add(time.Hour), Position: p(10)},
		{Subject: who, ContentID: item, Day: day.AddDate(0, 0, 2), LastSeen: day.Add(49 * time.Hour), Position: p(2)},
	}
	for _, order := range [][3]int{{0, 1, 2}, {0, 2, 1}, {1, 0, 2}, {1, 2, 0}, {2, 0, 1}, {2, 1, 0}} {
		got := collapse([]StateUpdate{updates[order[0]], updates[order[1]], updates[order[2]]})
		if len(got) != 1 || got[0].Position == nil || *got[0].Position != 2 {
			t.Fatalf("collapse in order %v = %+v, want one update at position 2", order, got)
		}
	}
}
