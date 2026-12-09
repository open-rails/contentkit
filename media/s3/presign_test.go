package s3_test

import (
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/open-rails/contentkit/media"
	"github.com/open-rails/contentkit/media/layout"
	medias3 "github.com/open-rails/contentkit/media/s3"
)

func TestPresignEditorGetSetsAttachmentAndNoStore(t *testing.T) {
	store, err := medias3.New(medias3.Config{
		Bucket:          "media",
		Endpoint:        "http://rgw.internal:80",
		PublicEndpoint:  "https://s3.example.com",
		AccessKeyID:     "key",
		SecretAccessKey: "secret",
		UsePathStyle:    true,
		Capabilities:    &media.Capabilities{},
	})
	if err != nil {
		t.Fatal(err)
	}
	folder := layout.Prefix("gallery", "0190a000-0000-7000-8000-000000000003")
	key := folder + layout.AreaInternal + "/" + strings.Repeat("a", 64)

	req, err := store.PresignEditorGet(t.Context(), key, 2*time.Minute)
	if err != nil {
		t.Fatalf("PresignEditorGet failed: %v", err)
	}
	u, err := url.Parse(req.URL)
	if err != nil {
		t.Fatalf("parse signed URL: %v", err)
	}
	q := u.Query()
	if got := q.Get("response-cache-control"); got != "private, no-store" {
		t.Fatalf("response-cache-control = %q, want %q", got, "private, no-store")
	}
	if got := q.Get("response-content-disposition"); got != "attachment" {
		t.Fatalf("response-content-disposition = %q, want %q", got, "attachment")
	}
	if u.Host != "s3.example.com" {
		t.Fatalf("signed host = %q, want s3.example.com", u.Host)
	}
	if _, err := store.PresignEditorGet(t.Context(), folder+layout.ManifestName, time.Minute); err == nil {
		t.Fatal("expected manifest key to be rejected")
	}
	if _, err := store.PresignEditorGet(t.Context(), key, 6*time.Minute); err == nil {
		t.Fatal("expected TTL > 5m to be rejected")
	}
}
