package discoverystore

import (
	"testing"
	"time"

	"github.com/google/uuid"

	discovery "github.com/open-rails/contentkit/discovery"
	"github.com/open-rails/contentkit/internal/readingstore"
)

func TestBookmarkOutcomeAndUpdate(t *testing.T) {
	who := uuid.New()
	contentID := uuid.New()
	now := time.Date(2026, 12, 9, 14, 30, 0, 0, time.UTC)

	// Open produces Neutral with nil Position so existing bookmark position is not clobbered.
	openUpdate := buildBookmarkUpdate(who, now, "reader", discovery.ActivityEvent{
		Type:      discovery.ActivityOpen,
		ContentID: contentID.String(),
	})
	if openUpdate.Outcome != readingstore.OutcomeNeutral || openUpdate.Position != nil || openUpdate.Furthest != 0 {
		t.Fatalf("open update = %+v", openUpdate)
	}

	// Reader progress: page 5 of 20 -> Neutral (25%), page 10 of 20 -> Good (50%), page 20 of 20 -> Complete.
	if got := bookmarkOutcome("reader", discovery.ActivityEvent{Type: discovery.ActivityProgress, Furthest: 5, Current: 5, Length: 20}); got != readingstore.OutcomeNeutral {
		t.Fatalf("reader 5/20 = %d, want OutcomeNeutral", got)
	}
	if got := bookmarkOutcome("reader", discovery.ActivityEvent{Type: discovery.ActivityProgress, Furthest: 10, Current: 10, Length: 20}); got != readingstore.OutcomeGood {
		t.Fatalf("reader 10/20 = %d, want OutcomeGood", got)
	}
	if got := bookmarkOutcome("reader", discovery.ActivityEvent{Type: discovery.ActivityProgress, Furthest: 20, Current: 20, Length: 20}); got != readingstore.OutcomeComplete {
		t.Fatalf("reader 20/20 = %d, want OutcomeComplete", got)
	}

	// Player progress: 90% completes.
	if got := bookmarkOutcome("player", discovery.ActivityEvent{Type: discovery.ActivityProgress, Furthest: 90, Current: 90, Length: 100}); got != readingstore.OutcomeComplete {
		t.Fatalf("player 90/100 = %d, want OutcomeComplete", got)
	}
	if got := bookmarkOutcome("player", discovery.ActivityEvent{Type: discovery.ActivityProgress, Furthest: 89, Current: 89, Length: 100}); got != readingstore.OutcomeGood {
		t.Fatalf("player 89/100 = %d, want OutcomeGood", got)
	}

	// Progress update captures furthest and current position.
	prog := buildBookmarkUpdate(who, now, "reader", discovery.ActivityEvent{
		Type:      discovery.ActivityProgress,
		ContentID: contentID.String(),
		Furthest:  12,
		Current:   7,
		Length:    20,
	})
	if prog.Outcome != readingstore.OutcomeGood || prog.Furthest != 12 || prog.Position == nil || *prog.Position != 7 {
		t.Fatalf("progress update = %+v", prog)
	}
}
