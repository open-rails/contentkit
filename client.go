package contentkit

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/open-rails/contentkit/discovery"
	"github.com/open-rails/contentkit/internal/endpoint"
	"github.com/open-rails/contentkit/internal/gate"
)

// inprocessBase is the base URL of the in-process transport; no request
// leaves the process.
const inprocessBase = "http://contentkit.inprocess"

// Client is the typed Go client of the HTTP surface: one method per route
// (client_gen.go, generated from the route catalog), named by its verb and
// path (PATCH /v1/entities/{id} is PatchEntity). Engine.Client makes one over
// the in-process transport, acting as the host; NewClient one for a remote
// ContentKit. It is safe for concurrent use.
type Client struct {
	hc   *http.Client
	base string
	err  error // a refused base: every call fails with it
}

// Client is the engine's in-process client, acting as the host itself:
// holding the Engine is the authority, so it sends no credential, holds
// every staff permission and is held to no per-viewer read or interaction
// limit. Routes for a signed-in person (tier user) refuse it.
func (e *Engine) Client() *Client {
	if e.erasureRecovery {
		return &Client{hc: &http.Client{Transport: erasureRecoveryTransport{}}, base: inprocessBase}
	}
	return &Client{hc: &http.Client{Transport: inprocess{e.inproc}}, base: inprocessBase}
}

// VisitorClient acts as an anonymous visitor at ip and host. Host selects the
// configured content-filter domain. No request leaves the process.
func (e *Engine) VisitorClient(ip netip.Addr, host string) *Client {
	if e.erasureRecovery {
		return &Client{hc: &http.Client{Transport: erasureRecoveryTransport{}}, base: inprocessBase}
	}
	return &Client{hc: &http.Client{Transport: visitorTransport{e.inproc, ip, host}}, base: inprocessBase}
}

type visitorTransport struct {
	h    http.Handler
	ip   netip.Addr
	host string
}

func (t visitorTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	r := req.Clone(req.Context())
	r.RequestURI = r.URL.RequestURI()
	r.Host = t.host
	r.RemoteAddr = netip.AddrPortFrom(t.ip, 0).String()
	return serveInProcess(t.h, r)
}

type erasureRecoveryTransport struct{}

func (erasureRecoveryTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, ErrErasureReplayRequired
}

// NewClient is a client of the ContentKit served at base, the host's prefix
// ("https://example.com/api/contentkit"). hc carries the caller's
// credentials (its Transport sets Authorization); nil is
// http.DefaultClient, anonymous.
//
// base must be https, or http to a loopback host: a call to another plain
// http base fails without sending anything. Redirects are never followed, so
// a credential never leaves base; a 3xx answer is an *Error.
func NewClient(base string, hc *http.Client) *Client {
	if hc == nil {
		hc = http.DefaultClient
	}
	own := *hc
	own.CheckRedirect = noRedirects
	c := &Client{hc: &own, base: strings.TrimRight(base, "/")}
	if _, err := endpoint.Secure(c.base); err != nil {
		c.err = fmt.Errorf("contentkit: NewClient base: %w", err)
	}
	return c
}

func noRedirects(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// PutRankingSnapshot atomically replaces the ranking snapshot for key via
// PUT /v1/rankings/{key}. An empty slice clears the snapshot.
func (c *Client) PutRankingSnapshot(ctx context.Context, key string, items []discovery.RankingSnapshotItem) error {
	return c.PutRanking(ctx, key, discovery.RankingSnapshotInput{Items: items})
}

// Error is a refused call: the route's status and stable code
// (docs/api/routes.md) and a message for people.
type Error struct {
	Status  int
	Code    string
	Message string
	// RetryAfter is the server's minimum delay before another attempt.
	RetryAfter time.Duration
	// Details retains structured validation information without coupling the
	// client to one module's error type.
	Details   json.RawMessage
	Blobs     []string
	Field     string
	RequestID string
	Retryable bool
}

func (e *Error) Error() string {
	return fmt.Sprintf("contentkit: %d %s: %s", e.Status, e.Code, e.Message)
}

// Reply is a success a generated method leaves undecoded: a stream, or a
// route answering several body types (Status says which).
type Reply struct {
	Status int
	Header http.Header
	Body   []byte
}

// Decode decodes the JSON body into v.
func (r *Reply) Decode(v any) error { return json.Unmarshal(r.Body, v) }

func (c *Client) call(ctx context.Context, method, path string, query url.Values, in, out any) error {
	res, err := c.do(ctx, method, path, query, in)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if out == nil || res.StatusCode == http.StatusNoContent {
		return nil
	}
	return json.NewDecoder(res.Body).Decode(out)
}

func (c *Client) raw(ctx context.Context, method, path string, query url.Values, in any) (*Reply, error) {
	res, err := c.do(ctx, method, path, query, in)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, err
	}
	return &Reply{Status: res.StatusCode, Header: res.Header, Body: b}, nil
}

// do sends one request; a status of 300 or more is an *Error.
func (c *Client) do(ctx context.Context, method, path string, query url.Values, in any) (*http.Response, error) {
	return c.doHeaders(ctx, method, path, query, in, nil)
}

func (c *Client) doHeaders(ctx context.Context, method, path string, query url.Values, in any, headers http.Header) (*http.Response, error) {
	if c.err != nil {
		return nil, c.err
	}
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(b)
	}
	target := c.base + path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return nil, err
	}
	for key, values := range headers {
		req.Header[key] = values
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.hc.Do(req)
	if err != nil {
		return nil, err
	}
	if res.StatusCode >= 300 {
		defer res.Body.Close()
		var reply struct {
			Error      string          `json:"error"`
			Code       string          `json:"code"`
			RetryAfter int             `json:"retry_after"`
			Details    json.RawMessage `json:"details"`
			Blobs      []string        `json:"blobs"`
			Field      string          `json:"field"`
			RequestID  string          `json:"request_id"`
			Retryable  bool            `json:"retryable"`
		}
		_ = json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&reply)
		wait := max(time.Duration(reply.RetryAfter)*time.Second, retryAfter(res.Header))
		if reply.RequestID == "" {
			reply.RequestID = res.Header.Get("X-Request-ID")
		}
		if reply.Error == "" {
			reply.Error = http.StatusText(res.StatusCode)
		}
		return nil, &Error{Status: res.StatusCode, Code: reply.Code, Message: reply.Error,
			RetryAfter: max(wait, 0), Details: reply.Details, Blobs: reply.Blobs,
			Field: reply.Field, RequestID: reply.RequestID, Retryable: reply.Retryable}
	}
	return res, nil
}

func retryAfter(header http.Header) time.Duration {
	h := header.Get("Retry-After")
	if seconds, err := strconv.Atoi(h); err == nil && seconds > 0 {
		return time.Duration(seconds) * time.Second
	}
	if until, err := http.ParseTime(h); err == nil {
		return max(time.Until(until), 0)
	}
	return 0
}

// expand fills a route path's wildcards: pairs of "{name}" and its escaped
// value.
func expand(path string, pairs ...string) string {
	for i := 0; i+1 < len(pairs); i += 2 {
		path = strings.Replace(path, pairs[i], pairs[i+1], 1)
	}
	return path
}

// escapePath escapes each segment of a trailing {name...} value.
func escapePath(p string) string {
	segs := strings.Split(p, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	return strings.Join(segs, "/")
}

// inprocess serves a request with the engine's handlers, as the host.
type inprocess struct{ h http.Handler }

func (t inprocess) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	r := req.Clone(gate.AsHost(req.Context()))
	r.RequestURI, r.RemoteAddr = r.URL.RequestURI(), "127.0.0.1:0"
	return serveInProcess(t.h, r)
}

func serveInProcess(h http.Handler, r *http.Request) (*http.Response, error) {
	if err := r.Context().Err(); err != nil {
		return nil, err
	}
	if r.Body == nil {
		r.Body = http.NoBody
	}
	if r.Header.Get("Accept") == "text/event-stream" {
		return streamInProcess(h, r)
	}
	w := &recorder{header: http.Header{}, status: http.StatusOK}
	if err := serveRecovered(h, w, r); err != nil {
		return nil, err
	}
	return &http.Response{Status: http.StatusText(w.status), StatusCode: w.status, Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header: w.header, Body: io.NopCloser(&w.body), ContentLength: int64(w.body.Len()), Request: r}, nil
}

// serveRecovered serves r in the caller's goroutine, a panic its error: the
// routes answer one 500, and an aborted answer (http.ErrAbortHandler) has no
// connection here to abort.
func serveRecovered(h http.Handler, w http.ResponseWriter, r *http.Request) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("contentkit: in-process %s %s: handler panicked: %v", r.Method, r.URL.Path, p)
		}
	}()
	h.ServeHTTP(w, r)
	return nil
}

type recorder struct {
	header http.Header
	status int
	wrote  bool
	body   bytes.Buffer
}

func (r *recorder) Header() http.Header { return r.header }

func (r *recorder) WriteHeader(status int) {
	if !r.wrote {
		r.status, r.wrote = status, true
	}
}

func (r *recorder) Write(b []byte) (int, error) {
	r.WriteHeader(http.StatusOK)
	return r.body.Write(b)
}
