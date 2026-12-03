package catalogstore

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/open-rails/contentkit/catalog"
)

type conn struct {
	http.ResponseWriter
	read    time.Time
	flushed bool
}

func (c *conn) SetReadDeadline(at time.Time) error { c.read = at; return nil }
func (c *conn) FlushError() error                  { c.flushed = true; return nil }

// The access log's status writer leaves the connection reachable.
func TestStatusWriterReachesTheConnection(t *testing.T) {
	at := time.Now().Add(time.Hour)
	c := &conn{ResponseWriter: httptest.NewRecorder()}
	rc := http.NewResponseController(&statusWriter{ResponseWriter: c})
	if err := rc.SetReadDeadline(at); err != nil || !c.read.Equal(at) {
		t.Fatalf("SetReadDeadline: %v", err)
	}
	if err := rc.Flush(); err != nil || !c.flushed {
		t.Fatalf("Flush: %v", err)
	}
}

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
