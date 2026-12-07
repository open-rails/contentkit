package contentstore

import (
	"reflect"
	"strings"
	"testing"

	"github.com/open-rails/contentkit/contentref"
)

func TestKeyWhere(t *testing.T) {
	unversioned := contentref.ContentKey{TenantID: "t1", ContentKind: "gallery", ContentID: "c1"}
	pred, args, next := keyWhere(unversioned, 2)
	wantPred := "tenant_id = $2 AND content_kind = $3 AND content_id = $4 AND content_version_id IS NULL"
	if pred != wantPred || next != 5 || !reflect.DeepEqual(args, []any{"t1", "gallery", "c1"}) {
		t.Fatalf("unversioned: got (%q, %v, %d)", pred, args, next)
	}

	versioned := contentref.ContentKey{TenantID: "t1", ContentKind: "gallery", ContentID: "c1", ContentVersionID: "v1"}
	pred, args, next = keyWhere(versioned, 1)
	wantPred = "tenant_id = $1 AND content_kind = $2 AND content_id = $3 AND content_version_id = $4"
	if pred != wantPred || next != 5 || !reflect.DeepEqual(args, []any{"t1", "gallery", "c1", "v1"}) {
		t.Fatalf("versioned: got (%q, %v, %d)", pred, args, next)
	}
}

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
		cid   = "22222222-2222-2222-2222-222222222222"
		vid   = "33333333-3333-3333-3333-333333333333"
		uid   = "44444444-4444-4444-4444-444444444444"
	)
	unversioned := contentref.ContentKey{TenantID: appID, ContentKind: "gallery", ContentID: cid}
	pred, args, next, ok := favoriteWhere(unversioned, uid, 1)
	if !ok || strings.Contains(pred, "IS NOT DISTINCT FROM") || !strings.Contains(pred, "content_version_id IS NULL") || next != 5 || !reflect.DeepEqual(args, []any{appID, "gallery", cid, uid}) {
		t.Fatalf("unversioned favoriteWhere: got (%q, %v, %d, %v)", pred, args, next, ok)
	}

	versioned := contentref.ContentKey{TenantID: appID, ContentKind: "gallery", ContentID: cid, ContentVersionID: vid}
	pred, args, next, ok = favoriteWhere(versioned, uid, 1)
	if !ok || !strings.Contains(pred, "content_version_id = $4::uuid AND user_id = $5") || next != 6 || !reflect.DeepEqual(args, []any{appID, "gallery", cid, vid, uid}) {
		t.Fatalf("versioned favoriteWhere: got (%q, %v, %d, %v)", pred, args, next, ok)
	}

	if _, _, _, ok := favoriteWhere(contentref.ContentKey{TenantID: appID, ContentKind: "gallery", ContentID: "not-a-uuid"}, uid, 1); ok {
		t.Fatalf("expected non-UUID content ID to be rejected")
	}
}
