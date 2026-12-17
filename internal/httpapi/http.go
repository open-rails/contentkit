package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"time"
)

// ErrorBody is ContentKit's flat error shape for standard error responses.
type ErrorBody struct {
	Error      string `json:"error"`
	Code       string `json:"code"`
	RetryAfter int    `json:"retry_after,omitempty"`
}

// WriteJSON sets Content-Type: application/json, writes status, and encodes v
// when non-nil. For 204 No Content it writes only the status header.
func WriteJSON(w http.ResponseWriter, status int, v any) {
	if status == http.StatusNoContent {
		w.WriteHeader(status)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if v != nil {
		_ = json.NewEncoder(w).Encode(v)
	}
}

// WriteError writes a flat {"error", "code"} JSON error body with
// Cache-Control: private, no-store.
func WriteError(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Cache-Control", NoStore)
	WriteJSON(w, status, ErrorBody{Error: msg, Code: code})
}

// WriteErrorRetry writes a flat JSON error body, setting Retry-After and
// retry_after when retry > 0, with Cache-Control: private, no-store.
func WriteErrorRetry(w http.ResponseWriter, status int, code, msg string, retry time.Duration) {
	body := ErrorBody{Error: msg, Code: code}
	if retry > 0 {
		body.RetryAfter = max(1, int(math.Ceil(retry.Seconds())))
		w.Header().Set("Retry-After", strconv.Itoa(body.RetryAfter))
	}
	w.Header().Set("Cache-Control", NoStore)
	WriteJSON(w, status, body)
}

// WriteErrorBody writes a module-specific error body with Cache-Control:
// private, no-store.
func WriteErrorBody(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Cache-Control", NoStore)
	WriteJSON(w, status, body)
}

// DecodeJSON decodes a single strict JSON value from r.Body up to maxBytes,
// disallowing unknown fields and trailing tokens. The returned error carries
// a safe, human-readable message from BodyError.
func DecodeJSON(w http.ResponseWriter, r *http.Request, maxBytes int64, dst any) error {
	return decodeJSONReader(http.MaxBytesReader(w, r.Body, maxBytes), dst, false)
}

// DecodeJSONNoNUL is DecodeJSON that also refuses \u0000 escapes, which
// PostgreSQL text cannot hold.
func DecodeJSONNoNUL(w http.ResponseWriter, r *http.Request, maxBytes int64, dst any) error {
	return decodeJSONReader(http.MaxBytesReader(w, r.Body, maxBytes), dst, true)
}

// DecodeJSONBytes decodes a single strict JSON value from raw bytes,
// disallowing unknown fields and trailing tokens.
func DecodeJSONBytes(raw []byte, dst any) error {
	return decodeJSONReader(bytes.NewReader(raw), dst, false)
}

func decodeJSONReader(rc io.Reader, dst any, rejectNUL bool) error {
	var body bytes.Buffer
	if rejectNUL {
		rc = io.TeeReader(rc, &body)
	}
	dec := json.NewDecoder(rc)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return errors.New(BodyError(err))
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("the body holds more than one JSON value")
	}
	if rejectNUL && hasNULEscape(body.Bytes()) {
		return errors.New("the body holds a NUL character")
	}
	return nil
}

// hasNULEscape finds a \u0000 escape in valid JSON. Each backslash skips the
// byte it escapes, so an escaped backslash followed by u0000 is not one.
func hasNULEscape(body []byte) bool {
	for i := 0; i < len(body); i++ {
		if body[i] != '\\' {
			continue
		}
		if bytes.HasPrefix(body[i:], []byte(`\u0000`)) {
			return true
		}
		i++
	}
	return false
}

// StatusWriter records the response status, any withheld error cause, and
// optional authenticated staff attribution for AccessLog.
type StatusWriter struct {
	http.ResponseWriter
	Status int
	Cause  error
	Actor  string
	Staff  bool
}

func (w *StatusWriter) WriteHeader(code int) {
	w.Status = code
	w.ResponseWriter.WriteHeader(code)
}

// Unwrap lets http.ResponseController reach the underlying connection.
func (w *StatusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// SetCause attaches err to an enclosing StatusWriter so AccessLog can log it
// without putting internal details on the wire.
func SetCause(w http.ResponseWriter, err error) {
	if sw, ok := Writer[*StatusWriter](w); ok {
		sw.Cause = err
	}
}

// SetActor records the authenticated actor ID on an enclosing StatusWriter so
// AccessLog attributes mutating staff requests cleanly.
func SetActor(w http.ResponseWriter, actorID string, staff bool) {
	if sw, ok := Writer[*StatusWriter](w); ok {
		sw.Actor = actorID
		sw.Staff = staff
	}
}

func isMutatingMethod(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	}
	return false
}

// AccessLog logs each request at DEBUG, mutating staff requests at INFO with
// their authenticated actor, and any 5xx response at ERROR with its recorded
// cause.
func AccessLog(log *slog.Logger, name string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sw := &StatusWriter{ResponseWriter: w, Status: http.StatusOK}
		start := time.Now()
		next.ServeHTTP(sw, r)
		attrs := []any{"method", r.Method, "path", r.URL.Path, "status", sw.Status, "duration", time.Since(start)}
		staffMutation := sw.Staff && isMutatingMethod(r.Method)
		if sw.Actor != "" && staffMutation {
			attrs = append(attrs, "actor", sw.Actor)
		}
		if sw.Cause != nil {
			attrs = append(attrs, "err", sw.Cause.Error())
		}
		if sw.Status >= http.StatusInternalServerError {
			log.Error(name+" request failed", attrs...)
			return
		}
		if staffMutation && sw.Actor != "" {
			log.Info(name+" request", attrs...)
			return
		}
		log.Debug(name+" request", attrs...)
	})
}
