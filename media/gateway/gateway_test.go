package gateway

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestGatewayDrainsErrorBodiesForKeepAlive(t *testing.T) {
	var newConns atomic.Int32
	var upstreamStatus atomic.Int32
	upstreamStatus.Store(http.StatusNotFound)

	upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			// Fence absent -> 404.
			w.WriteHeader(http.StatusNotFound)
			return
		}
		code := int(upstreamStatus.Load())
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(code)
		_, _ = w.Write([]byte("<Error><Code>NoSuchKey</Code><Message>" + strings.Repeat("x", 512) + "</Message></Error>"))
	}))
	upstream.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			newConns.Add(1)
		}
	}
	upstream.Start()
	t.Cleanup(upstream.Close)

	h, err := New(Config{
		Routes:          []Route{{Host: "media.example", Bucket: "b1"}},
		Endpoint:        upstream.URL,
		AccessKeyID:     "ak",
		SecretAccessKey: "sk",
	})
	if err != nil {
		t.Fatal(err)
	}

	target := "/v1/gallery/0190a000-0000-7000-8000-000000000001/public/" + strings.Repeat("a", 64)
	cases := []struct {
		upstream int
		want     int
	}{
		{http.StatusNotFound, http.StatusNotFound},
		{http.StatusForbidden, http.StatusNotFound},
		{http.StatusInternalServerError, http.StatusBadGateway},
		{http.StatusPreconditionFailed, http.StatusPreconditionFailed},
		{http.StatusRequestedRangeNotSatisfiable, http.StatusRequestedRangeNotSatisfiable},
	}

	for range 2 {
		for _, tc := range cases {
			upstreamStatus.Store(int32(tc.upstream))
			req := httptest.NewRequest(http.MethodGet, "http://media.example"+target, nil)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("upstream %d -> status %d, want %d", tc.upstream, rec.Code, tc.want)
			}
		}
	}

	// Sequential requests over HTTP/1.1 must reuse the single keep-alive connection.
	if got := newConns.Load(); got != 1 {
		t.Fatalf("opened %d upstream connections across 10 error requests, want 1 (keep-alive reuse)", got)
	}
}

func TestGatewayHostIndexedCORSAndFenceHeaders(t *testing.T) {
	var headSawRange, getSawRange atomic.Bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			if r.Header.Get("Range") != "" {
				headSawRange.Store(true)
			}
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Header.Get("Range") != "" {
			getSawRange.Store(true)
		}
		w.Header().Set("Content-Type", "image/webp")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("img"))
	}))
	defer upstream.Close()

	h, err := New(Config{
		Routes: []Route{{
			Host:    "media.example",
			Bucket:  "b1",
			Origins: []string{"https://app.example"},
		}},
		Endpoint:        upstream.URL,
		AccessKeyID:     "ak",
		SecretAccessKey: "sk",
	})
	if err != nil {
		t.Fatal(err)
	}

	// OPTIONS preflight resolves CORS by host without requiring path parsing.
	req := httptest.NewRequest(http.MethodOptions, "http://MEDIA.EXAMPLE:443/v1/anything", nil)
	req.Header.Set("Origin", "https://app.example")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("OPTIONS status = %d, want 204", rec.Code)
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "https://app.example" {
		t.Fatalf("ACAO = %q, want https://app.example", got)
	}

	// Disallowed origin gets no ACAO header.
	req = httptest.NewRequest(http.MethodOptions, "http://media.example/v1/anything", nil)
	req.Header.Set("Origin", "https://evil.example")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("disallowed origin got ACAO = %q", got)
	}

	// Fence HEAD must not inherit client Range headers; object GET must forward Range.
	target := "/v1/gallery/0190a000-0000-7000-8000-000000000001/public/" + strings.Repeat("a", 64)
	req = httptest.NewRequest(http.MethodGet, "http://media.example"+target, nil)
	req.Header.Set("Origin", "https://app.example")
	req.Header.Set("Range", "bytes=0-1")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET status = %d, want 200", rec.Code)
	}
	if headSawRange.Load() {
		t.Fatal("fence HEAD inherited client Range header")
	}
	if !getSawRange.Load() {
		t.Fatal("object GET did not forward client Range header")
	}
}
