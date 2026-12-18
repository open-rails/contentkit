package contentkit

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/open-rails/authkit/auth"

	"github.com/open-rails/contentkit/internal/gate"
	"github.com/open-rails/contentkit/internal/httpapi"
	mediastore "github.com/open-rails/contentkit/internal/mediastore"
	"github.com/open-rails/contentkit/media"
	"github.com/open-rails/contentkit/media/layout"
	"github.com/open-rails/helpers/eventlog"
)

type avatarTestAuth struct{ subject string }

func (a avatarTestAuth) Authenticate(_ *http.Request) (auth.Verified, error) {
	if a.subject == "" {
		return nil, auth.ErrUnauthenticated
	}
	return avatarTestVerified{subject: a.subject}, nil
}

func (a avatarTestAuth) ResolveScopedActor(_ context.Context, v auth.Verified) (gate.ScopedActor, error) {
	sub := v.Identity().Subject
	return gate.ScopedActor{ActorID: sub, AccountID: sub}, nil
}

func (a avatarTestAuth) Authorize(_ context.Context, _ auth.Verified, _, _ string) (bool, error) {
	return false, nil
}

type avatarTestVerified struct{ subject string }

func (v avatarTestVerified) Identity() auth.Identity {
	return auth.Identity{Issuer: "https://auth.example", Subject: v.subject, SubjectKind: auth.SubjectUser}
}

func (v avatarTestVerified) Can(context.Context, auth.Scope, string) (bool, error) {
	return false, nil
}

type fakeAvatarEventReader struct{}

func (fakeAvatarEventReader) ListEvents(context.Context, eventlog.Query) (eventlog.Page, error) {
	return eventlog.Page{NextCursor: "1"}, nil
}

func TestAvatarForwardCommitPolicy(t *testing.T) {
	const (
		alice  = "0195f0c4-7a3e-7d2b-9c1a-3f4e5d6c7b8a"
		victim = "0195f0c4-7a3e-7d2b-9c1a-3f4e5d6c7b8b"
		key    = "primary-avatars-secret"
	)

	var hits atomic.Int32
	var lastAuth string
	var lastBody []byte
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		lastAuth = r.Header.Get("Authorization")
		lastBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"files":[]}`))
	}))
	defer primary.Close()

	mediaBase, err := url.Parse("https://media.secondary.example")
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	fw := &avatarForward{
		kind:    "user",
		primary: primary.URL,
		key:     key,
		media:   mediaBase,
		gate:    &gate.Gate{Auth: avatarTestAuth{subject: alice}, Log: log},
		commits: mediastore.NewCommitLimiter(mediastore.RateLimit{Disabled: true}),
		client:  primary.Client(),
		log:     log,
	}
	h := fw.wrap(httpapi.Upload, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	}))

	post := func(path, raw string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(raw))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}

	t.Run("rejects cross-user OpCopy and privileged ops without reaching primary", func(t *testing.T) {
		cases := []struct {
			name   string
			body   string
			status int
			code   string
		}{
			{
				name:   "cross-user OpCopy steals victim original",
				body:   `{"ref":{"kind":"user","id":"` + alice + `"},"operation_id":"op-1","ops":[{"op":"copy","from":{"id":"` + victim + `","path":"avatar.png"},"to":"avatar.png"}]}`,
				status: http.StatusForbidden,
				code:   httpapi.CodeForbidden,
			},
			{
				name:   "cross-kind OpCopy",
				body:   `{"ref":{"kind":"user","id":"` + alice + `"},"operation_id":"op-1","ops":[{"op":"copy","from":{"kind":"article","id":"` + alice + `","path":"avatar.png"},"to":"avatar.png"}]}`,
				status: http.StatusForbidden,
				code:   httpapi.CodeForbidden,
			},
			{
				name:   "OpCopy missing from",
				body:   `{"ref":{"kind":"user","id":"` + alice + `"},"operation_id":"op-1","ops":[{"op":"copy","to":"avatar.png"}]}`,
				status: http.StatusBadRequest,
				code:   httpapi.CodeInvalidRequest,
			},
			{
				name:   "OpFrame rejected",
				body:   `{"ref":{"kind":"user","id":"` + alice + `"},"operation_id":"op-1","ops":[{"op":"frame","path":"avatar.png","from":{"kind":"video","id":"` + victim + `","path":"source.mp4"}}]}`,
				status: http.StatusForbidden,
				code:   httpapi.CodeForbidden,
			},
			{
				name:   "OpRegenerate with Force true rejected",
				body:   `{"ref":{"kind":"user","id":"` + alice + `"},"operation_id":"op-1","ops":[{"op":"regenerate","force":true}]}`,
				status: http.StatusForbidden,
				code:   httpapi.CodeForbidden,
			},
			{
				name:   "OpRemove with Takedown true rejected",
				body:   `{"ref":{"kind":"user","id":"` + alice + `"},"operation_id":"op-1","ops":[{"op":"remove","path":"avatar.png","takedown":true}]}`,
				status: http.StatusForbidden,
				code:   httpapi.CodeForbidden,
			},
			{
				name:   "unknown JSON field rejected",
				body:   `{"ref":{"kind":"user","id":"` + alice + `"},"operation_id":"op-1","ops":[],"exempt":true}`,
				status: http.StatusBadRequest,
				code:   httpapi.CodeInvalidRequest,
			},
			{
				name:   "trailing JSON rejected",
				body:   `{"ref":{"kind":"user","id":"` + alice + `"},"operation_id":"op-1","ops":[]}{"extra":1}`,
				status: http.StatusBadRequest,
				code:   httpapi.CodeInvalidRequest,
			},
			{
				name:   "different ref id rejected",
				body:   `{"ref":{"kind":"user","id":"` + victim + `"},"operation_id":"op-1","ops":[{"op":"put","path":"avatar.png","blob":"u-1"}]}`,
				status: http.StatusForbidden,
				code:   httpapi.CodeForbidden,
			},
			{
				name:   "unknown op rejected",
				body:   `{"ref":{"kind":"user","id":"` + alice + `"},"operation_id":"op-1","ops":[{"op":"directory","path":"x"}]}`,
				status: http.StatusForbidden,
				code:   httpapi.CodeForbidden,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				before := hits.Load()
				w := post("/commit", tc.body)
				if w.Code != tc.status {
					t.Fatalf("status = %d, want %d (body: %s)", w.Code, tc.status, w.Body.String())
				}
				if got := errorBody(t, w).Code; got != tc.code {
					t.Fatalf("code = %q, want %q", got, tc.code)
				}
				if hits.Load() != before {
					t.Fatalf("refused request reached primary")
				}
			})
		}
	})

	t.Run("allows normal self-avatar commits and re-marshals validated body", func(t *testing.T) {
		raw := `{
			"ref": {"kind": "user", "id": "` + alice + `"},
			"operation_id": "op-self-1",
			"ops": [
				{"op": "put", "path": "avatar.png", "blob": "u-123"},
				{"op": "edit", "path": "avatar.png", "edit": {"rotate": 90}},
				{"op": "copy", "from": {"id": "` + alice + `", "path": "avatar.png"}, "to": "avatar.png"},
				{"op": "regenerate"},
				{"op": "remove", "path": "avatar.png"}
			]
		}`
		before := hits.Load()
		w := post("/commit", raw)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body: %s)", w.Code, w.Body.String())
		}
		if hits.Load() != before+1 {
			t.Fatalf("primary hits = %d, want %d", hits.Load(), before+1)
		}
		if lastAuth != "Bearer "+key {
			t.Fatalf("primary auth = %q", lastAuth)
		}
		if bytes.Equal(lastBody, []byte(raw)) {
			t.Fatalf("expected re-marshaled canonical JSON, got raw whitespace-preserved input")
		}
		var forwardedCommit media.CommitBody
		if err := json.Unmarshal(lastBody, &forwardedCommit); err != nil {
			t.Fatalf("forwarded body invalid JSON: %v", err)
		}
		if forwardedCommit.Ref.ID != alice || len(forwardedCommit.Ops) != 5 {
			t.Fatalf("unexpected forwarded commit: %+v", forwardedCommit)
		}
	})

	t.Run("presign rejects unknown fields and forwards validated self presign", func(t *testing.T) {
		before := hits.Load()
		w := post("/presign", `{"ref":{"kind":"user","id":"`+alice+`"},"path":"avatar.png","type":"image/png","size":1024,"sha256":"abc","bogus":1}`)
		if w.Code != http.StatusBadRequest || errorBody(t, w).Code != httpapi.CodeInvalidRequest {
			t.Fatalf("unknown presign field: status %d, %s", w.Code, w.Body.String())
		}
		if hits.Load() != before {
			t.Fatal("invalid presign reached primary")
		}

		w = post("/presign", `{"ref":{"kind":"user","id":"`+alice+`"},"path":"avatar.png","type":"image/png","size":1024,"sha256":"abc"}`)
		if w.Code != http.StatusOK || hits.Load() != before+1 {
			t.Fatalf("valid presign failed: status %d, hits %d, %s", w.Code, hits.Load(), w.Body.String())
		}
	})
}

func TestAvatarForwardReadLimit(t *testing.T) {
	const alice, bob = "0195f0c4-7a3e-7d2b-9c1a-3f4e5d6c7b8a", "0195f0c4-7a3e-7d2b-9c1a-3f4e5d6c7b8b"
	var hits atomic.Int32
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = io.WriteString(w, `{"files":[]}`)
	}))
	defer primary.Close()
	reg, err := mediastore.NewRegistry(media.Config{Scope: layout.Scope{TenantID: alice, AppID: bob},
		BaseURL: "https://media.secondary.example"}, mediastore.Hooks{})
	if err != nil {
		t.Fatal(err)
	}
	authn := &avatarTestAuth{}
	e := &Engine{cfg: Config{Media: &MediaConfig{}, Scope: &Scope{}}, auth: authn, log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		media: &engineMedia{reg: reg, limit: mediastore.RateLimit{Burst: 1, PerSecond: 0.01}}}
	fw, err := newAvatarForward(e, Deps{}, media.Kind{Name: "user"}, &AvatarsConfig{Primary: primary.URL})
	if err != nil {
		t.Fatal(err)
	}
	h := fw.wrap(httpapi.Media, nil)
	for _, tc := range []struct {
		person string
		status int
	}{{alice, http.StatusOK}, {alice, http.StatusTooManyRequests}, {bob, http.StatusOK}} {
		authn.subject = tc.person
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/user/"+tc.person, nil))
		if w.Code != tc.status {
			t.Fatalf("read for %s: status %d, want %d (body: %s)", tc.person, w.Code, tc.status, w.Body.String())
		}
		if tc.status == http.StatusTooManyRequests && (w.Header().Get("Retry-After") == "" || errorBody(t, w).Code != httpapi.CodeRateLimited) {
			t.Fatalf("rate limit response: headers %v, body %s", w.Header(), w.Body.String())
		}
	}
	if got := hits.Load(); got != 2 {
		t.Fatalf("primary hits = %d, want 2", got)
	}
}

func TestAvatarForwardProgressStream(t *testing.T) {
	const (
		alice = "0195f0c4-7a3e-7d2b-9c1a-3f4e5d6c7b8a"
		bob   = "0195f0c4-7a3e-7d2b-9c1a-3f4e5d6c7b8b"
		key   = "primary-avatars-secret"
	)
	type recordedReq struct {
		path  string
		query url.Values
		auth  string
	}
	var (
		mu       sync.Mutex
		recorded []recordedReq
		local    atomic.Int32
	)
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		recorded = append(recorded, recordedReq{path: r.URL.Path, query: r.URL.Query(), auth: r.Header.Get("Authorization")})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("status") == "1" {
			_, _ = io.WriteString(w, `{"access":"none","state":"ready","status":{"state":"ready"},"files":[]}`)
			return
		}
		_, _ = io.WriteString(w, `{"files":[]}`)
	}))
	defer primary.Close()

	reg, err := mediastore.NewRegistry(media.Config{Scope: layout.Scope{TenantID: alice, AppID: bob},
		BaseURL: "https://media.secondary.example"}, mediastore.Hooks{})
	if err != nil {
		t.Fatal(err)
	}
	authn := &avatarTestAuth{subject: alice}
	e := &Engine{cfg: Config{Media: &MediaConfig{}, Scope: &Scope{}}, auth: authn, log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		media: &engineMedia{reg: reg, limit: mediastore.RateLimit{Burst: 1, PerSecond: 0.01}}}
	fw, err := newAvatarForward(e, Deps{}, media.Kind{Name: "user"}, &AvatarsConfig{Primary: primary.URL, Key: key})
	if err != nil {
		t.Fatal(err)
	}
	fw.events = fakeAvatarEventReader{}
	h := fw.wrap(httpapi.Media, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		local.Add(1)
		w.WriteHeader(http.StatusTeapot)
	}))
	secondary := httptest.NewServer(h)
	defer secondary.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, secondary.URL+"/user/"+alice+"?status=1", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept", "text/event-stream")
	resp, err := secondary.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "text/event-stream" {
		_ = resp.Body.Close()
		t.Fatalf("self stream: status=%d ct=%q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	scan := bufio.NewScanner(resp.Body)
	var eventName, eventData string
	for scan.Scan() {
		line := scan.Text()
		if line == "" {
			break
		}
		if v, ok := strings.CutPrefix(line, "event: "); ok {
			eventName = v
		}
		if v, ok := strings.CutPrefix(line, "data: "); ok {
			eventData = v
		}
	}
	cancel()
	_ = resp.Body.Close()
	if err := scan.Err(); err != nil {
		t.Fatalf("reading stream: %v", err)
	}
	if eventName != "snapshot" {
		t.Fatalf("first event = %q, want snapshot (data: %s)", eventName, eventData)
	}
	var snap media.ReadResult
	if err := json.Unmarshal([]byte(eventData), &snap); err != nil {
		t.Fatalf("snapshot data: %v (%s)", err, eventData)
	}
	if snap.State != "ready" || snap.Status == nil || snap.Status.State != "ready" {
		t.Fatalf("snapshot = %+v", snap)
	}
	mu.Lock()
	if len(recorded) != 1 || recorded[0].path != "/v1/media/user/"+alice || recorded[0].query.Get("status") != "1" || recorded[0].auth != "Bearer "+key {
		t.Fatalf("primary requests after stream = %+v", recorded)
	}
	mu.Unlock()
	if local.Load() != 0 {
		t.Fatalf("fallback hit %d times", local.Load())
	}

	plainResp, err := secondary.Client().Get(secondary.URL + "/user/" + alice)
	if err != nil {
		t.Fatal(err)
	}
	_ = plainResp.Body.Close()
	if plainResp.StatusCode != http.StatusOK {
		t.Fatalf("self plain read: status=%d, want 200", plainResp.StatusCode)
	}
	mu.Lock()
	if len(recorded) != 2 || recorded[1].query.Get("status") != "" {
		t.Fatalf("primary requests after plain read = %+v", recorded)
	}
	mu.Unlock()

	authn.subject = bob
	otherReq, err := http.NewRequest(http.MethodGet, secondary.URL+"/user/"+alice+"?status=1", nil)
	if err != nil {
		t.Fatal(err)
	}
	otherReq.Header.Set("Accept", "text/event-stream")
	otherResp, err := secondary.Client().Do(otherReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = otherResp.Body.Close()
	mu.Lock()
	total := len(recorded)
	mu.Unlock()
	if otherResp.StatusCode != http.StatusForbidden || total != 2 || local.Load() != 0 {
		t.Fatalf("other stream: status=%d primary=%d local=%d", otherResp.StatusCode, total, local.Load())
	}
}
