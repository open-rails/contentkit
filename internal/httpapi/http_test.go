package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type testConn struct {
	http.ResponseWriter
	read    time.Time
	flushed bool
}

func (c *testConn) SetReadDeadline(at time.Time) error { c.read = at; return nil }
func (c *testConn) FlushError() error                  { c.flushed = true; return nil }

// StatusWriter leaves the underlying connection reachable via ResponseController.
func TestStatusWriterReachesTheConnection(t *testing.T) {
	at := time.Now().Add(time.Hour)
	c := &testConn{ResponseWriter: httptest.NewRecorder()}
	rc := http.NewResponseController(&StatusWriter{ResponseWriter: c})
	if err := rc.SetReadDeadline(at); err != nil || !c.read.Equal(at) {
		t.Fatalf("SetReadDeadline: %v", err)
	}
	if err := rc.Flush(); err != nil || !c.flushed {
		t.Fatalf("Flush: %v", err)
	}
}

func TestWriteErrorAndRetry(t *testing.T) {
	w := httptest.NewRecorder()
	WriteError(w, http.StatusNotFound, CodeNotFound, "not found")
	if w.Code != http.StatusNotFound || w.Header().Get("Cache-Control") != NoStore || w.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("unexpected response: %d %v", w.Code, w.Header())
	}
	var body ErrorBody
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Code != CodeNotFound || body.Error != "not found" || body.RetryAfter != 0 {
		t.Fatalf("unexpected body: %+v", body)
	}

	w2 := httptest.NewRecorder()
	WriteErrorRetry(w2, http.StatusTooManyRequests, CodeRateLimited, "slow down", 1500*time.Millisecond)
	if w2.Code != http.StatusTooManyRequests || w2.Header().Get("Retry-After") != "2" || w2.Header().Get("Cache-Control") != NoStore {
		t.Fatalf("unexpected retry response: %d %v", w2.Code, w2.Header())
	}
	var body2 ErrorBody
	if err := json.Unmarshal(w2.Body.Bytes(), &body2); err != nil {
		t.Fatal(err)
	}
	if body2.RetryAfter != 2 {
		t.Fatalf("expected retry_after=2, got %+v", body2)
	}
}

func TestDecodeJSON(t *testing.T) {
	type payload struct {
		Name string `json:"name"`
	}
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"name":"ok"}`))
	var got payload
	if err := DecodeJSON(nil, req, 1024, &got); err != nil || got.Name != "ok" {
		t.Fatalf("valid decode: got=%+v err=%v", got, err)
	}

	// Rejects unknown fields
	req = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"name":"ok","extra":1}`))
	if err := DecodeJSON(nil, req, 1024, &got); err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Fatalf("expected unknown field error, got %v", err)
	}

	// Rejects trailing JSON tokens
	req = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"name":"ok"}{"name":"two"}`))
	if err := DecodeJSON(nil, req, 1024, &got); err == nil || !strings.Contains(err.Error(), "more than one JSON value") {
		t.Fatalf("expected trailing value error, got %v", err)
	}

	// Rejects \u0000 in DecodeJSONNoNUL while allowing escaped backslash + u0000
	req = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"name":"a\u0000b"}`))
	if err := DecodeJSONNoNUL(nil, req, 1024, &got); err == nil || !strings.Contains(err.Error(), "NUL") {
		t.Fatalf("expected NUL error, got %v", err)
	}
	req = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"name":"a\\u0000b"}`))
	if err := DecodeJSONNoNUL(nil, req, 1024, &got); err != nil {
		t.Fatalf("escaped backslash before u0000 should pass: %v", err)
	}
}

type wrappedResponseWriter struct {
	http.ResponseWriter
}

func (w *wrappedResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func TestAccessLogStaffMutationActorAttribution(t *testing.T) {
	run := func(method string, status int, actor string, staff bool, cause error, wrap bool) []map[string]any {
		var buf bytes.Buffer
		log := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
		h := AccessLog(log, "content", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if wrap {
				w = &wrappedResponseWriter{ResponseWriter: w}
			}
			if actor != "" {
				SetActor(w, actor, staff)
			}
			if cause != nil {
				SetCause(w, cause)
			}
			w.WriteHeader(status)
		}))
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(method, "/comments/123/restore", nil))
		var records []map[string]any
		for line := range strings.Lines(buf.String()) {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			var rec map[string]any
			if err := json.Unmarshal([]byte(line), &rec); err != nil {
				t.Fatalf("unmarshal log %q: %v", line, err)
			}
			records = append(records, rec)
		}
		return records
	}

	t.Run("mutating staff request logs actor at INFO through wrapped writer", func(t *testing.T) {
		recs := run(http.MethodPost, http.StatusOK, "mod-42", true, nil, true)
		if len(recs) != 1 {
			t.Fatalf("got %d log records, want 1", len(recs))
		}
		rec := recs[0]
		if rec["level"] != "INFO" || rec["msg"] != "content request" || rec["actor"] != "mod-42" {
			t.Fatalf("unexpected record: %+v", rec)
		}
	})

	t.Run("5xx mutating staff request logs actor and err at ERROR", func(t *testing.T) {
		recs := run(http.MethodDelete, http.StatusInternalServerError, "mod-99", true, errors.New("db down"), false)
		if len(recs) != 1 {
			t.Fatalf("got %d log records, want 1", len(recs))
		}
		rec := recs[0]
		if rec["level"] != "ERROR" || rec["msg"] != "content request failed" || rec["actor"] != "mod-99" || rec["err"] != "db down" {
			t.Fatalf("unexpected record: %+v", rec)
		}
	})

	t.Run("read-only staff GET stays DEBUG without actor", func(t *testing.T) {
		recs := run(http.MethodGet, http.StatusOK, "mod-42", true, nil, false)
		if len(recs) != 1 {
			t.Fatalf("got %d log records, want 1", len(recs))
		}
		rec := recs[0]
		if rec["level"] != "DEBUG" || rec["msg"] != "content request" {
			t.Fatalf("unexpected record: %+v", rec)
		}
		if _, has := rec["actor"]; has {
			t.Fatalf("GET should not include actor, got %+v", rec)
		}
	})

	t.Run("non-staff mutation stays DEBUG without actor", func(t *testing.T) {
		recs := run(http.MethodPost, http.StatusCreated, "user-7", false, nil, false)
		if len(recs) != 1 {
			t.Fatalf("got %d log records, want 1", len(recs))
		}
		rec := recs[0]
		if rec["level"] != "DEBUG" {
			t.Fatalf("unexpected record: %+v", rec)
		}
		if _, has := rec["actor"]; has {
			t.Fatalf("non-staff mutation should not include actor, got %+v", rec)
		}
	})
}

func TestCommentAuthorDeletedErrorCodeRegistered(t *testing.T) {
	ec, ok := LookupErrorCode("comment_author_deleted")
	if !ok {
		t.Fatal("comment_author_deleted error code not registered")
	}
	if ec.Status != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", ec.Status)
	}
}
