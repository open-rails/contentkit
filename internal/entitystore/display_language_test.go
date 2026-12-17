package entitystore

import (
	"testing"

	entities "github.com/open-rails/contentkit/entities"
)

func TestCompileDisplayLanguageSeparatesCountsFromDisplay(t *testing.T) {
	s := testEntityStore()

	t.Run("display_language only keeps counts across all languages", func(t *testing.T) {
		q, err := s.compile(ListOptions{
			Kind:            "tag",
			ContentKind:     "gallery",
			DisplayLanguage: "de",
			Sort:            entities.SortCount,
		}, nil, readScope{}, false)
		if err != nil {
			t.Fatalf("compile: %v", err)
		}
		if got := q.args["language"]; got != "de" {
			t.Fatalf("language arg = %v, want de", got)
		}
		if got := q.args["count_language"]; got != "" {
			t.Fatalf("count_language arg = %v, want empty (all languages)", got)
		}
		if q.pathLang != "de" {
			t.Fatalf("pathLang = %q, want de", q.pathLang)
		}
	})

	t.Run("language alone scopes both display and counts", func(t *testing.T) {
		q, err := s.compile(ListOptions{
			Kind:        "tag",
			ContentKind: "gallery",
			Language:    "de",
			Sort:        entities.SortCount,
		}, nil, readScope{}, false)
		if err != nil {
			t.Fatalf("compile: %v", err)
		}
		if got := q.args["language"]; got != "de" {
			t.Fatalf("language arg = %v, want de", got)
		}
		if got := q.args["count_language"]; got != "de" {
			t.Fatalf("count_language arg = %v, want de", got)
		}
		if q.pathLang != "de" {
			t.Fatalf("pathLang = %q, want de", q.pathLang)
		}
	})

	t.Run("language and display_language set independently", func(t *testing.T) {
		q, err := s.compile(ListOptions{
			Kind:            "tag",
			ContentKind:     "gallery",
			Language:        "en",
			DisplayLanguage: "de",
			Sort:            entities.SortName,
		}, nil, readScope{}, false)
		if err != nil {
			t.Fatalf("compile: %v", err)
		}
		if got := q.args["language"]; got != "de" {
			t.Fatalf("language arg = %v, want de", got)
		}
		if got := q.args["count_language"]; got != "en" {
			t.Fatalf("count_language arg = %v, want en", got)
		}
		if q.pathLang != "de" {
			t.Fatalf("pathLang = %q, want de", q.pathLang)
		}
	})

	t.Run("invalid display_language rejected", func(t *testing.T) {
		_, err := s.compile(ListOptions{
			Kind:            "tag",
			DisplayLanguage: "not-a-valid-lang!!!",
		}, nil, readScope{}, false)
		if err == nil {
			t.Fatalf("expected error for invalid display_language")
		}
	})
}
