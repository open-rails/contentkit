package contentkit

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/open-rails/authkit/auth"
	"github.com/open-rails/contentkit/access"
	"github.com/open-rails/contentkit/content"
	"github.com/open-rails/contentkit/contentref"
	"github.com/open-rails/contentkit/internal/gate"
	"github.com/open-rails/contentkit/internal/httpapi"
	mediastore "github.com/open-rails/contentkit/internal/mediastore"
	"github.com/open-rails/contentkit/internal/ratelimit"
	"github.com/open-rails/contentkit/media"
	"github.com/open-rails/contentkit/media/layout"
	"github.com/open-rails/helpers/eventlog"
)

// engineAvatars is how the engine shows people's avatars (Config.Accounts.Avatars),
// and on a site that is not the primary, forwards their writes to it.
type engineAvatars struct {
	images  content.Avatars      // people's current avatars, from the tenant's account item cache
	reg     *mediastore.Registry // the avatar kind's registry
	kind    string
	preset  string
	forward *avatarForward // nil on the primary
}

// rule is the content model's avatar preset, with its default image.
func (a *engineAvatars) rule(ctx context.Context) *media.PresetRule {
	for _, r := range a.reg.PresetRulesWithDefaults(ctx) {
		if r.Kind == a.kind && r.Name == a.preset {
			return &r
		}
	}
	return nil
}

// newAvatars builds Config.Accounts.Avatars over the engine's media.
func (e *Engine) newAvatars(deps Deps) (*engineAvatars, error) {
	a := e.cfg.avatars
	if a == nil {
		return nil, nil
	}
	kind, preset := a.kind()
	kind.Account = true
	out := &engineAvatars{images: e.media.cache, reg: e.media.reg, kind: kind.Name, preset: preset}
	if a.Primary != "" {
		// Its media host serves the primary's files: URLs are built at it.
		// The primary records avatars and the kind's defaults in the
		// tenant's account item cache, which this site reads.
		var err error
		if out.reg, err = mediastore.NewRegistry(media.Config{Scope: e.media.reg.Config().Scope, BaseURL: e.media.reg.Config().BaseURL,
			Kinds: []media.Kind{kind}, Avatars: media.Avatars{Kind: kind.Name, Preset: preset}}, mediastore.Hooks{}); err != nil {
			return nil, fmt.Errorf("contentkit: Config.Accounts.Avatars: %w", err)
		}
		schema, _ := e.accountStorage()
		accounts, err := mediastore.NewPGCache(e.pool, schema, out.reg, mediastore.CacheOptions{ReadPool: e.readPool})
		if err != nil {
			return nil, err
		}
		out.reg.ReadAccountDefaults(accounts)
		out.images = accounts
		if out.forward, err = newAvatarForward(e, deps, kind, a); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// avatarForward sends a non-primary site's people's avatar uploads, edits
// and editor reads to the primary's routes, as a holder of
// root:avatars:write there. A person reaches only their own avatar, within
// this site's read and commit limits. Nothing is kept here: no journal row, bucket
// object or worker job. Tokens stay with their own site; the browser's
// only cross-site request is the presigned PUT to the primary's bucket.
type avatarForward struct {
	kind     string
	tenantID string
	primary  string // the primary's API base
	key      string
	media    *url.URL // this site's media host, where read URLs are rehosted
	gate     *gate.Gate
	reads    *ratelimit.Limiter
	commits  mediastore.CommitLimiter
	events   eventlog.Reader
	streams  *mediastore.ProgressStreams
	client   *http.Client
	log      *slog.Logger
}

// forwardTimeout bounds one forwarded call.
const forwardTimeout = 30 * time.Second

// maxForwardBody bounds a presign or commit body decode.
const maxForwardBody = 1 << 20

func newAvatarForward(e *Engine, deps Deps, kind media.Kind, a *AvatarsConfig) (*avatarForward, error) {
	base, err := url.Parse(e.media.reg.Config().BaseURL)
	if err != nil || base.Scheme == "" || base.Host == "" {
		return nil, errors.New("contentkit: Config.Accounts.Avatars.Primary needs Config.Media.BaseURL, the media host avatars are shown at")
	}
	var events eventlog.Reader
	if e.pool != nil {
		if events, err = e.AccountMediaEvents(); err != nil {
			return nil, err
		}
	}
	c := e.cfg.Media.CommitLimit
	return &avatarForward{kind: kind.Name, tenantID: e.media.reg.Config().Scope.TenantID, primary: strings.TrimRight(a.Primary, "/"), key: a.Key, media: base,
		gate: &gate.Gate{Auth: e.auth, Log: e.log}, client: &http.Client{Timeout: forwardTimeout, CheckRedirect: noRedirects}, log: e.log,
		reads: mediastore.NewReadLimiter(e.media.limit, e.log),
		commits: mediastore.NewCommitLimiter(mediastore.RateLimit{
			PerSecond: c.PerSecond, Burst: c.Burst, Disabled: c.Disabled, Redis: deps.Redis,
			KeyPrefix: "contentkit:media:commit:" + e.cfg.Scope.AppID.String() + ":",
		}),
		events:  events,
		streams: mediastore.NewProgressStreams()}, nil
}

// forwardPresign handles an already-decoded presign request for the avatar kind.
func (f *avatarForward) forwardPresign(w http.ResponseWriter, r *http.Request, actor access.Actor, b media.PresignBody) bool {
	if b.Ref.Kind != f.kind {
		return false
	}
	if !f.allowSelf(w, actor, b.Ref.ID) {
		return true
	}
	body, err := json.Marshal(b)
	if err != nil {
		httpapi.WriteError(w, http.StatusInternalServerError, httpapi.CodeInternal, httpapi.Message(httpapi.CodeInternal))
		return true
	}
	f.relay(w, r, httpapi.Upload.Prefix()+"/presign", body)
	return true
}

// forwardCommit handles an already-decoded commit request for the avatar kind.
func (f *avatarForward) forwardCommit(w http.ResponseWriter, r *http.Request, actor access.Actor, b media.CommitBody) bool {
	if b.Ref.Kind != f.kind {
		return false
	}
	if !f.allowSelf(w, actor, b.Ref.ID) {
		return true
	}
	if status, code, msg := f.validateCommit(b, b.Ref.ID); status != 0 {
		httpapi.WriteError(w, status, code, msg)
		return true
	}
	if ok, wait := f.commits.Allow(r.Context(), actor.AccountID); !ok {
		httpapi.WriteErrorRetry(w, http.StatusTooManyRequests, httpapi.CodeRateLimited, httpapi.Message(httpapi.CodeRateLimited), wait)
		return true
	}
	body, err := json.Marshal(b)
	if err != nil {
		httpapi.WriteError(w, http.StatusInternalServerError, httpapi.CodeInternal, httpapi.Message(httpapi.CodeInternal))
		return true
	}
	f.relay(w, r, httpapi.Upload.Prefix()+"/commit", body)
	return true
}

// wrap serves module's avatar requests by forwarding them and passes every
// other request to next. Upload routes decode their JSON body once without
// buffering and re-decoding r.Body.
func (f *avatarForward) wrap(module httpapi.Module, next http.Handler) http.Handler {
	fallback := func(w http.ResponseWriter, r *http.Request) {
		if next != nil {
			next.ServeHTTP(w, r)
			return
		}
		httpapi.WriteError(w, http.StatusNotFound, httpapi.CodeNotFound, httpapi.Message(httpapi.CodeNotFound))
	}
	guard := func(h http.HandlerFunc) http.Handler {
		return f.gate.Guard(httpapi.Spec{Module: module, Auth: httpapi.User}, h)
	}
	switch module {
	case httpapi.Media:
		serveRead := guard(func(w http.ResponseWriter, r *http.Request) {
			person := strings.Split(strings.TrimPrefix(r.URL.Path, "/"), "/")[1]
			actor := gate.Actor(r.Context())
			if !f.allowSelf(w, actor, person) {
				return
			}
			if acceptsProgress(r) {
				f.serveProgress(w, r, module, actor, person)
				return
			}
			if f.reads != nil {
				if ok, wait := f.reads.Allow(r.Context(), "a:"+actor.AccountID); !ok {
					httpapi.WriteErrorRetry(w, http.StatusTooManyRequests, httpapi.CodeRateLimited, httpapi.Message(httpapi.CodeRateLimited), wait)
					return
				}
			}
			f.relay(w, r, module.Prefix()+r.URL.Path, nil)
		})
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet {
				p := strings.Split(strings.TrimPrefix(r.URL.Path, "/"), "/")
				if len(p) == 2 && p[0] == f.kind {
					serveRead.ServeHTTP(w, r)
					return
				}
			}
			fallback(w, r)
		})
	case httpapi.Upload:
		servePresign := guard(func(w http.ResponseWriter, r *http.Request) {
			var b media.PresignBody
			if err := httpapi.DecodeJSON(w, r, maxForwardBody, &b); err != nil {
				httpapi.WriteError(w, http.StatusBadRequest, httpapi.CodeInvalidRequest, err.Error())
				return
			}
			if !f.forwardPresign(w, r, gate.Actor(r.Context()), b) {
				if body, err := json.Marshal(b); err == nil {
					r.Body = io.NopCloser(bytes.NewReader(body))
				}
				fallback(w, r)
			}
		})
		serveCommit := guard(func(w http.ResponseWriter, r *http.Request) {
			var b media.CommitBody
			if err := httpapi.DecodeJSON(w, r, maxForwardBody, &b); err != nil {
				httpapi.WriteError(w, http.StatusBadRequest, httpapi.CodeInvalidRequest, err.Error())
				return
			}
			if !f.forwardCommit(w, r, gate.Actor(r.Context()), b) {
				if body, err := json.Marshal(b); err == nil {
					r.Body = io.NopCloser(bytes.NewReader(body))
				}
				fallback(w, r)
			}
		})
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost {
				switch r.URL.Path {
				case "/presign":
					servePresign.ServeHTTP(w, r)
					return
				case "/commit":
					serveCommit.ServeHTTP(w, r)
					return
				}
			}
			fallback(w, r)
		})
	default:
		return http.HandlerFunc(fallback)
	}
}

func (f *avatarForward) allowSelf(w http.ResponseWriter, actor access.Actor, person string) bool {
	if !actor.Member() || person == "" || actor.AccountID != person {
		httpapi.WriteError(w, http.StatusForbidden, httpapi.CodeForbidden, "a person edits only their own avatar")
		return false
	}
	return true
}

func acceptsProgress(r *http.Request) bool {
	for _, part := range strings.Split(r.Header.Get("Accept"), ",") {
		if strings.TrimSpace(strings.SplitN(part, ";", 2)[0]) == "text/event-stream" {
			return true
		}
	}
	return false
}

func (f *avatarForward) serveProgress(w http.ResponseWriter, r *http.Request, module httpapi.Module, actor access.Actor, person string) {
	authorize := func(ctx context.Context) error {
		live, err := gate.LiveActor(ctx, f.gate.Auth, actor)
		if err != nil {
			return err
		}
		if !live.Member() || person == "" || live.AccountID != person {
			return auth.ErrForbidden
		}
		actor = live
		return nil
	}
	if err := authorize(r.Context()); err != nil {
		refusal := auth.Refuse(r, err)
		for key, values := range refusal.Header {
			w.Header()[key] = values
		}
		code := httpapi.CodeUnavailable
		switch refusal.Status {
		case http.StatusUnauthorized:
			code = httpapi.CodeUnauthorized
		case http.StatusForbidden:
			code = httpapi.CodeForbidden
		}
		httpapi.WriteError(w, refusal.Status, code, http.StatusText(refusal.Status))
		return
	}
	release, ok := f.streams.Acquire("a:" + person)
	if !ok {
		w.Header().Set("Retry-After", "5")
		httpapi.WriteError(w, http.StatusTooManyRequests, media.CodeRate, "too many concurrent progress streams")
		return
	}
	defer release()
	ref := contentref.ContentRef{TenantID: f.tenantID, ContentKind: f.kind, ContentID: person}
	snapshot := func(ctx context.Context) (*media.ReadResult, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.primary+module.Prefix()+r.URL.Path+"?status=1", nil)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", media.ErrUnavailable, err)
		}
		req.Header.Set("Authorization", "Bearer "+f.key)
		if v := r.Header.Get("Accept-Language"); v != "" {
			req.Header.Set("Accept-Language", v)
		}
		resp, err := f.client.Do(req)
		if err != nil {
			f.log.WarnContext(ctx, "contentkit: the avatar primary is unreachable", "err", err)
			return nil, fmt.Errorf("%w: %w", media.ErrUnavailable, err)
		}
		defer resp.Body.Close()
		switch resp.StatusCode {
		case http.StatusNotFound:
			return nil, mediastore.ErrNotVisible
		case http.StatusUnauthorized, http.StatusForbidden:
			f.log.ErrorContext(ctx, "contentkit: the avatar primary refused Config.Accounts.Avatars.Key", "status", resp.StatusCode)
			return nil, fmt.Errorf("%w: avatar primary status %d", media.ErrUnavailable, resp.StatusCode)
		case http.StatusOK:
		default:
			return nil, fmt.Errorf("%w: avatar primary status %d", media.ErrUnavailable, resp.StatusCode)
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, maxForwardBody+1))
		if err != nil {
			return nil, fmt.Errorf("%w: %w", media.ErrUnavailable, err)
		}
		if len(body) > maxForwardBody {
			return nil, fmt.Errorf("%w: avatar status response exceeds limit", media.ErrUnavailable)
		}
		var rr media.ReadResult
		if err := json.Unmarshal(body, &rr); err != nil {
			return nil, fmt.Errorf("%w: %w", media.ErrUnavailable, err)
		}
		return &media.ReadResult{Access: media.AccessNone, State: rr.State, Status: rr.Status, Files: []media.FileInfo{}}, nil
	}
	if err := mediastore.ServeProgress(w, r, ref, f.events, authorize, snapshot); err != nil && r.Context().Err() == nil {
		f.log.DebugContext(r.Context(), "contentkit: avatar progress stream ended", "err", err)
	}
}

// relay forwards one validated avatar request to the primary site.
func (f *avatarForward) relay(w http.ResponseWriter, r *http.Request, forwardPath string, payload []byte) {
	target := f.primary + forwardPath
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	var body io.Reader
	if payload != nil {
		body = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(r.Context(), r.Method, target, body)
	if err != nil {
		httpapi.WriteError(w, http.StatusInternalServerError, httpapi.CodeInternal, httpapi.Message(httpapi.CodeInternal))
		return
	}
	req.Header.Set("Authorization", "Bearer "+f.key)
	for _, h := range []string{"Content-Type", "Accept-Language"} {
		if v := r.Header.Get(h); v != "" {
			req.Header.Set(h, v)
		}
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := f.client.Do(req)
	if err != nil {
		f.log.WarnContext(r.Context(), "contentkit: the avatar primary is unreachable", "err", err)
		httpapi.WriteErrorRetry(w, http.StatusServiceUnavailable, httpapi.CodeUnavailable, unavailable, 5*time.Second)
		return
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		httpapi.WriteErrorRetry(w, http.StatusServiceUnavailable, httpapi.CodeUnavailable, unavailable, 5*time.Second)
		return
	}
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		// The person passed this site's check: the primary refused the key.
		f.log.ErrorContext(r.Context(), "contentkit: the avatar primary refused Config.Accounts.Avatars.Key", "status", resp.StatusCode)
		httpapi.WriteErrorRetry(w, http.StatusServiceUnavailable, httpapi.CodeUnavailable, unavailable, 5*time.Second)
		return
	case resp.StatusCode == http.StatusOK && r.Method == http.MethodGet:
		out = f.rehost(out)
	}
	for _, h := range []string{"Content-Type", "Cache-Control", "Retry-After"} {
		if v := resp.Header.Get(h); v != "" {
			w.Header().Set(h, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(out)
}

// validateCommit enforces the self-edit op allowlist on a decoded avatar
// commit (blocking cross-user OpCopy, OpFrame, forced regenerate, and takedown
// sweeps).
func (f *avatarForward) validateCommit(commit media.CommitBody, person string) (int, string, string) {
	if commit.Ref.Kind != f.kind || commit.Ref.ID != person {
		return http.StatusForbidden, httpapi.CodeForbidden, "a person edits only their own avatar"
	}
	for _, op := range commit.Ops {
		if op.Force {
			return http.StatusForbidden, httpapi.CodeForbidden, "forced regenerate requires staff authority"
		}
		if op.Takedown {
			return http.StatusForbidden, httpapi.CodeForbidden, "takedown requires staff authority"
		}
		switch op.Op {
		case media.OpPut, media.OpEdit, media.OpMove, media.OpRename, media.OpAttach, media.OpMeta:
			if op.From != nil {
				return http.StatusForbidden, httpapi.CodeForbidden, "a person edits only their own avatar"
			}
		case media.OpCopy:
			if op.From == nil {
				return http.StatusBadRequest, httpapi.CodeInvalidRequest, "copy op requires from"
			}
			if op.From.ID != person || (op.From.Kind != "" && op.From.Kind != f.kind) {
				return http.StatusForbidden, httpapi.CodeForbidden, "a person copies only from their own avatar"
			}
		case media.OpRemove, media.OpRegenerate:
		case media.OpFrame:
			return http.StatusForbidden, httpapi.CodeForbidden, "frame op is not allowed on forwarded avatar commits"
		default:
			return http.StatusForbidden, httpapi.CodeForbidden, "op is not allowed on forwarded avatar commits"
		}
	}
	return 0, "", ""
}

// rehost moves a read's file URLs to this site's media host, which serves
// the primary's files: the gateway's same-site resource policy keeps
// another site's from loading in this site's pages.
func (f *avatarForward) rehost(body []byte) []byte {
	var r media.ReadResult
	if err := json.Unmarshal(body, &r); err != nil {
		return body
	}
	at := func(u *string) {
		p, err := url.Parse(*u)
		if err == nil && p.IsAbs() && strings.HasPrefix(p.Path, layout.URLPrefix) {
			p.Scheme, p.Host = f.media.Scheme, f.media.Host
			*u = p.String()
		}
	}
	for i := range r.Files {
		at(&r.Files[i].URL)
		at(&r.Files[i].EditorURL)
	}
	for i := range r.Public {
		for j := range r.Public[i].Renditions {
			at(&r.Public[i].Renditions[j].URL)
		}
	}
	out, err := json.Marshal(r)
	if err != nil {
		return body
	}
	return out
}

// unavailable is a forward's message while the primary can't serve it.
const unavailable = "avatars are unavailable; retry"
