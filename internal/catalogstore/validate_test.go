package catalogstore

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/open-rails/contentkit/catalog"
)

func TestSegmentCountLimit(t *testing.T) {
	segs := make([]catalog.SegmentInput, 1000)
	for i := range segs {
		segs[i] = catalog.SegmentInput{StartPage: fmt.Sprintf("p%d.png", i)}
	}
	if _, err := (&Store{}).prepareVersionText(context.Background(), catalog.VersionInput{Segments: &segs}); err != nil {
		t.Fatal(err)
	}
	segs = append(segs, catalog.SegmentInput{StartPage: "p1000.png"})
	_, err := (&Store{}).prepareVersionText(context.Background(), catalog.VersionInput{Segments: &segs})
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "segments") {
		t.Fatalf("expected invalid segments error, got %v", err)
	}
}
