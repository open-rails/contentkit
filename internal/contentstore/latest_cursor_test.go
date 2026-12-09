package contentstore

import (
	"strings"
	"testing"
	"time"
)

func TestLatestCursorRoundTripAndValidation(t *testing.T) {
	const id = "0195f0c4-7a3e-7d2b-9c1a-3f4e5d6c7b8a"
	ts := time.Date(2026, 12, 8, 12, 34, 56, 789000, time.UTC)

	t.Run("visible tail uses plain timeCursor", func(t *testing.T) {
		cur := latestCursor(&ts, id, 0)
		if cur != timeCursor(&ts, id) {
			t.Fatalf("got %q, want %q", cur, timeCursor(&ts, id))
		}
		gotAt, gotID, gotSkip, err := parseLatestCursor(cur)
		if err != nil || gotAt == nil || !gotAt.Equal(ts) || gotID != id || gotSkip != 0 {
			t.Fatalf("parseLatestCursor(%q) = %v, %q, %d, %v", cur, gotAt, gotID, gotSkip, err)
		}
	})

	t.Run("hidden tail anchors on visible comment plus skip offset", func(t *testing.T) {
		cur := latestCursor(&ts, id, 3)
		if !strings.HasPrefix(cur, timeCursor(&ts, id)+":3") {
			t.Fatalf("got %q", cur)
		}
		gotAt, gotID, gotSkip, err := parseLatestCursor(cur)
		if err != nil || gotAt == nil || !gotAt.Equal(ts) || gotID != id || gotSkip != 3 {
			t.Fatalf("parseLatestCursor(%q) = %v, %q, %d, %v", cur, gotAt, gotID, gotSkip, err)
		}
	})

	t.Run("undated visible comment with skip offset", func(t *testing.T) {
		cur := latestCursor(nil, id, 2)
		if cur != ":"+id+":2" {
			t.Fatalf("got %q", cur)
		}
		gotAt, gotID, gotSkip, err := parseLatestCursor(cur)
		if err != nil || gotAt != nil || gotID != id || gotSkip != 2 {
			t.Fatalf("parseLatestCursor(%q) = %v, %q, %d, %v", cur, gotAt, gotID, gotSkip, err)
		}
	})

	t.Run("all-hidden first page uses skip-only cursor with no UUID or timestamp", func(t *testing.T) {
		cur := latestCursor(nil, "", 4)
		if cur != "::4" {
			t.Fatalf("got %q, want ::4", cur)
		}
		gotAt, gotID, gotSkip, err := parseLatestCursor(cur)
		if err != nil || gotAt != nil || gotID != "" || gotSkip != 4 {
			t.Fatalf("parseLatestCursor(%q) = %v, %q, %d, %v", cur, gotAt, gotID, gotSkip, err)
		}
	})

	t.Run("skip past maxCommentOffset terminates pagination", func(t *testing.T) {
		if cur := latestCursor(&ts, id, maxCommentOffset+1); cur != "" {
			t.Fatalf("expected empty cursor past maxCommentOffset, got %q", cur)
		}
		if cur := latestCursor(nil, "", maxCommentOffset+1); cur != "" {
			t.Fatalf("expected empty skip-only cursor past maxCommentOffset, got %q", cur)
		}
	})

	t.Run("rejects malformed cursors", func(t *testing.T) {
		bad := []string{
			"not-a-position",
			"9223372036854775807:" + id,
			":" + strings.ToUpper(id),
			"0:x",
			"::0",
			"::-1",
			"::01",
			"::abc",
			"::10001",
			timeCursor(&ts, id) + ":0",
			timeCursor(&ts, id) + ":-2",
			timeCursor(&ts, id) + ":10001",
			timeCursor(&ts, id) + ":1:2",
		}
		for _, cur := range bad {
			if _, _, _, err := parseLatestCursor(cur); err == nil {
				t.Errorf("parseLatestCursor(%q) accepted invalid cursor", cur)
			}
		}
	})
}
