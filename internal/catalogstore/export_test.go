package catalogstore

import (
	"slices"
	"testing"
	"time"

	"github.com/open-rails/contentkit/kinds"
)

func TestValidateExportQuery(t *testing.T) {
	s := &Store{
		cfg: kinds.Config{
			Languages: []string{"en", "ja"},
			Kinds: map[string]kinds.Kind{
				"gallery": {Route: "galleries", Presentation: "reader", Versions: kinds.VersionRules{Languages: "one"}},
				"video":   {Route: "videos", Presentation: "player", Versions: kinds.VersionRules{Languages: "one"}},
			},
		},
	}

	limit, ks, err := s.validateExportQuery(ExportQuery{})
	if err != nil {
		t.Fatalf("default query failed: %v", err)
	}
	if limit != defaultExportLimit || len(ks) != 0 || ks == nil {
		t.Fatalf("default query = (%d, %#v), want (%d, [])", limit, ks, defaultExportLimit)
	}

	limit, ks, err = s.validateExportQuery(ExportQuery{
		Limit: 200,
		Kinds: []string{" video ", "gallery", "video"},
	})
	if err != nil {
		t.Fatalf("valid query failed: %v", err)
	}
	if limit != 200 || !slices.Equal(ks, []string{"gallery", "video"}) {
		t.Fatalf("valid query = (%d, %v), want (200, [gallery video])", limit, ks)
	}

	for _, tc := range []struct {
		name string
		q    ExportQuery
	}{
		{"negative limit", ExportQuery{Limit: -1}},
		{"limit above max", ExportQuery{Limit: maxExportLimit + 1}},
		{"unknown kind", ExportQuery{Kinds: []string{"article"}}},
		{"empty kind", ExportQuery{Kinds: []string{""}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := s.validateExportQuery(tc.q); err == nil {
				t.Fatalf("expected error for %+v", tc.q)
			}
		})
	}
}

func TestExportViewerDefaults(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	s := &Store{cfg: kinds.Config{Languages: []string{"en", "ja"}}}
	v := s.exportViewer(now)
	if !v.management || !v.staff || !v.staffWrite || !v.export {
		t.Fatalf("exportViewer flags: management=%v staff=%v staffWrite=%v export=%v", v.management, v.staff, v.staffWrite, v.export)
	}
	if v.language != "en" || !v.now.Equal(now) {
		t.Fatalf("exportViewer language=%q now=%v", v.language, v.now)
	}
	if len(v.policies) != 0 || !v.locations.Empty() || len(v.hidden) != 0 {
		t.Fatalf("exportViewer should bypass domain/location/hidden policies")
	}
}

func TestSortedUnique(t *testing.T) {
	if got := sortedUnique(nil); got == nil || len(got) != 0 {
		t.Fatalf("sortedUnique(nil) = %#v, want non-nil empty slice", got)
	}
	in := []string{"c", "a", "b", "a", "c"}
	got := sortedUnique(in)
	if !slices.Equal(got, []string{"a", "b", "c"}) {
		t.Fatalf("sortedUnique = %v, want [a b c]", got)
	}
	if !slices.Equal(in, []string{"c", "a", "b", "a", "c"}) {
		t.Fatalf("sortedUnique mutated input slice: %v", in)
	}
}
