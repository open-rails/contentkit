package contentkit

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/netip"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/open-rails/contentkit/catalog"
	"github.com/open-rails/contentkit/internal/locationpolicy"
)

func TestExportAndVisibilityErasureRecoveryRefused(t *testing.T) {
	e := &Engine{erasureRecovery: true}
	if _, err := e.ExportCatalogPage(t.Context(), ExportCatalogQuery{}); !errors.Is(err, ErrErasureReplayRequired) {
		t.Fatalf("ExportCatalogPage err = %v, want ErrErasureReplayRequired", err)
	}
	if _, err := e.ExportCatalogByIDs(t.Context(), []string{"item-1"}); !errors.Is(err, ErrErasureReplayRequired) {
		t.Fatalf("ExportCatalogByIDs err = %v, want ErrErasureReplayRequired", err)
	}
	if _, err := e.ListUpdatedContentCountsSince(t.Context(), UpdatedContentCountsQuery{}); !errors.Is(err, ErrErasureReplayRequired) {
		t.Fatalf("ListUpdatedContentCountsSince err = %v, want ErrErasureReplayRequired", err)
	}
	if _, err := e.ViewerVisibility(t.Context(), ViewerVisibilityInput{Host: "main.invalid"}); !errors.Is(err, ErrErasureReplayRequired) {
		t.Fatalf("ViewerVisibility err = %v, want ErrErasureReplayRequired", err)
	}
}

func TestExportOnlyCatalogFieldsStayOffHTTPWire(t *testing.T) {
	item := catalog.Content{
		ID:     "item-1",
		Kind:   "video",
		Counts: &catalog.ContentCounts{Likes: 10, Dislikes: 1, Favorites: 5, Rating: 0.6},
		Entities: []catalog.EntitySummary{
			{ID: "e1", Kind: "tag", Slug: "action", Name: "Action", Names: map[string]string{"en": "Action", "ja": "アクション"}},
		},
	}
	raw, err := json.Marshal(item)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if _, ok := decoded["counts"]; ok {
		t.Fatalf("catalog.Content unexpectedly serialized export-only counts: %s", string(raw))
	}
	ents := decoded["entities"].([]any)
	first := ents[0].(map[string]any)
	if _, ok := first["names"]; ok {
		t.Fatalf("catalog.EntitySummary unexpectedly serialized export-only names: %s", string(raw))
	}
}

func TestViewerVisibilityFailClosedOnPoolError(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	geo, err := locationpolicy.Open("", log)
	if err != nil {
		t.Fatal(err)
	}
	defer geo.Close()
	pool, err := pgxpool.New(t.Context(), "postgres://localhost/unused")
	if err != nil {
		t.Fatal(err)
	}
	pool.Close()
	e := &Engine{
		cfg:    Config{Scope: &Scope{}},
		schema: DefaultSchema,
		geo:    geo,
		pool:   pool,
		log:    log,
	}
	if _, err := e.ViewerVisibility(t.Context(), ViewerVisibilityInput{IP: "203.0.113.45", Host: "main.invalid"}); err == nil {
		t.Fatal("ViewerVisibility failed open on closed pool; want error")
	}
}

func TestParseVisitorIP(t *testing.T) {
	for _, tc := range []struct {
		raw       string
		wantValid bool
		wantAddr  string
		wantText  string
	}{
		{"203.0.113.45", true, "203.0.113.45", "203.0.113.45"},
		{" 203.0.113.45:443 ", true, "203.0.113.45", "203.0.113.45"},
		{"::ffff:203.0.113.45", true, "203.0.113.45", "203.0.113.45"},
		{"[2001:db8::1]:8443", true, "2001:db8::1", "2001:db8::1"},
		{"", false, "", ""},
		{"not-an-ip", false, "", "not-an-ip"},
	} {
		t.Run(tc.raw, func(t *testing.T) {
			addr, text := parseVisitorIP(tc.raw)
			if addr.IsValid() != tc.wantValid {
				t.Fatalf("parseVisitorIP(%q) valid=%v, want %v", tc.raw, addr.IsValid(), tc.wantValid)
			}
			if tc.wantValid && addr != netip.MustParseAddr(tc.wantAddr) {
				t.Fatalf("parseVisitorIP(%q) addr=%v, want %s", tc.raw, addr, tc.wantAddr)
			}
			if text != tc.wantText {
				t.Fatalf("parseVisitorIP(%q) text=%q, want %q", tc.raw, text, tc.wantText)
			}
		})
	}
}

func TestSortedUniqueStrings(t *testing.T) {
	if got := sortedUniqueStrings(nil); got == nil || len(got) != 0 {
		t.Fatalf("sortedUniqueStrings(nil) = %#v, want non-nil empty slice", got)
	}
	in := []string{"z", "a", "m", "a", "z"}
	got := sortedUniqueStrings(in)
	if !slices.Equal(got, []string{"a", "m", "z"}) {
		t.Fatalf("sortedUniqueStrings = %v, want [a m z]", got)
	}
	if !slices.Equal(in, []string{"z", "a", "m", "a", "z"}) {
		t.Fatalf("sortedUniqueStrings mutated input: %v", in)
	}
}
