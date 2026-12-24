package contentstore

import (
	"reflect"
	"strings"
	"testing"

	"github.com/open-rails/contentkit/contentref"
)

func TestThreadWhere(t *testing.T) {
	unversioned := contentref.ContentKey{TenantID: "t1", ContentKind: "gallery", ContentID: "c1"}
	pred, args, next := threadWhere(unversioned, "u1", "")
	if strings.Contains(pred, "IS NOT DISTINCT FROM") || strings.Contains(pred, "language") {
		t.Fatalf("unexpected predicate for empty language: %s", pred)
	}
	if next != 5 || !reflect.DeepEqual(args, []any{"t1", "gallery", "c1", "u1"}) {
		t.Fatalf("empty language args: got (%v, %d)", args, next)
	}

	pred, args, next = threadWhere(unversioned, "u1", "en")
	if !strings.HasSuffix(pred, " AND language = $5") || next != 6 || !reflect.DeepEqual(args, []any{"t1", "gallery", "c1", "u1", "en"}) {
		t.Fatalf("with language: got (%q, %v, %d)", pred, args, next)
	}

	versioned := contentref.ContentKey{TenantID: "t1", ContentKind: "gallery", ContentID: "c1", ContentVersionID: "v1"}
	pred, args, next = threadWhere(versioned, "u1", "ja")
	if !strings.Contains(pred, "content_version_id = $4") || !strings.HasSuffix(pred, " AND language = $6") || next != 7 || !reflect.DeepEqual(args, []any{"t1", "gallery", "c1", "v1", "u1", "ja"}) {
		t.Fatalf("versioned with language: got (%q, %v, %d)", pred, args, next)
	}
}

func TestFavoriteWhere(t *testing.T) {
	const (
		appID = "11111111-1111-1111-1111-111111111111"
		uid   = "44444444-4444-4444-4444-444444444444"
	)
	if _, _, _, ok := favoriteWhere(contentref.ContentKey{TenantID: appID, ContentKind: "gallery", ContentID: "not-a-uuid"}, uid, 1); ok {
		t.Fatalf("expected non-UUID content ID to be rejected")
	}
}
