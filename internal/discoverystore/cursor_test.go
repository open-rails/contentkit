package discoverystore

import (
	"errors"
	"strings"
	"testing"

	discovery "github.com/open-rails/contentkit/discovery"
)

func TestDecodeCursorAndOrderValues(t *testing.T) {
	const id = "0195f0c4-7a3e-7d2b-9c1a-3f4e5d6c7b8a"

	t.Run("valid cursors decode and validate by cast type", func(t *testing.T) {
		c := cursor{Sort: discovery.SortRandom, Value: "abc", ID: id, Seed: "0123456789abcdef"}.encode()
		got, err := decodeCursor(c, discovery.SortRandom)
		if err != nil || got.ID != id || got.Seed != "0123456789abcdef" {
			t.Fatalf("decodeCursor random: %+v, %v", got, err)
		}
		if !(order{cast: "bigint"}).cursorValue("42") {
			t.Fatal("bigint 42 rejected")
		}
		if !(order{cast: "float8"}).cursorValue("0.75") {
			t.Fatal("float8 0.75 rejected")
		}
		if !(order{cast: "timestamptz"}).cursorValue("2026-12-08T12:00:00Z") {
			t.Fatal("timestamptz valid timestamp rejected")
		}
	})

	t.Run("rejects malformed float8, timestamptz, bigint, and seed cursors", func(t *testing.T) {
		for _, badFloat := range []string{"", "not-a-float", "1e99999", "-1e500", "1e-500", "1.2.3"} {
			if (order{cast: "float8"}).cursorValue(badFloat) {
				t.Errorf("float8 accepted %q", badFloat)
			}
		}
		for _, badTS := range []string{"", "not-a-time", "0000-01-01T00:00:00Z", "2026-13-01T00:00:00Z"} {
			if (order{cast: "timestamptz"}).cursorValue(badTS) {
				t.Errorf("timestamptz accepted %q", badTS)
			}
		}
		for _, badInt := range []string{"", "abc", "99999999999999999999999999", "1.5"} {
			if (order{cast: "bigint"}).cursorValue(badInt) {
				t.Errorf("bigint accepted %q", badInt)
			}
		}
		badCursors := []struct {
			sort string
			raw  string
		}{
			{discovery.SortRandom, cursor{Sort: discovery.SortRandom, Value: "a", ID: id, Seed: strings.Repeat("a", 129)}.encode()},
			{discovery.SortRandom, cursor{Sort: discovery.SortRandom, Value: "a", ID: id, Seed: "not-hex-seed-000"}.encode()},
			{discovery.SortNewest, cursor{Sort: discovery.SortNewest, Value: "2026-01-01T00:00:00Z", ID: id, Seed: "0123456789abcdef"}.encode()},
			{discovery.SortNewest, strings.Repeat("A", maxCursorBytes+1)},
			{discovery.SortNewest, cursor{Sort: discovery.SortNewest, Value: "x\x00y", ID: id}.encode()},
		}
		for _, tc := range badCursors {
			if _, err := decodeCursor(tc.raw, tc.sort); !errors.Is(err, ErrInvalid) {
				t.Errorf("decodeCursor(%s) = %v, want ErrInvalid", tc.sort, err)
			}
		}
	})
}
