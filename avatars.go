package contentkit

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/open-rails/contentkit/content"
	mediastore "github.com/open-rails/contentkit/internal/mediastore"

	"github.com/open-rails/contentkit/internal/gate"
	"github.com/open-rails/contentkit/internal/httpapi"
	"github.com/open-rails/contentkit/internal/ratelimit"
	"github.com/open-rails/contentkit/media"
	"github.com/open-rails/contentkit/media/layout"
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
		accounts, err := mediastore.NewPGCache(e.pool, schema, out.reg, mediastore.CacheOptions{})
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
	kind    string
	primary string // the primary's API base
	key     string
	media   *url.URL // this site's media host, where read URLs are rehosted
	gate    *gate.Gate
	reads   *ratelimit.Limiter
	commits mediastore.CommitLimiter
	client  *http.Client
	log     *slog.Logger
}

// forwardTimeout bounds one forwarded call.
const forwardTimeout = 30 * time.Second

func newAvatarForward(e *Engine, deps Deps, kind media.Kind, a *AvatarsConfig) (*avatarForward, error) {
	base, err := url.Parse(e.media.reg.Config().BaseURL)
	if err != nil || base.Scheme == "" || base.Host == "" {
		return nil, errors.New("contentkit: Config.Accounts.Avatars.Primary needs Config.Media.BaseURL, the media host avatars are shown at")
	}
	c := e.cfg.Media.CommitLimit
	return &avatarForward{kind: kind.Name, primary: strings.TrimRight(a.Primary, "/"), key: a.Key, media: base,
		gate: &gate.Gate{Auth: e.auth, Log: e.log}, client: &http.Client{Timeout: forwardTimeout, CheckRedirect: noRedirects}, log: e.log,
		reads: mediastore.NewReadLimiter(e.media.limit, e.log),
		commits: mediastore.NewCommitLimiter(mediastore.RateLimit{
			PerSecond: c.PerSecond, Burst: c.Burst, Disabled: c.Disabled, Redis: deps.Redis,
			KeyPrefix: "contentkit:media:commit:" + e.cfg.Scope.AppID.String() + ":",
		})}, nil
}

type forwardKey struct{}

// forwarded is what a request to forward names: its module's path and the
// avatar's person.
type forwarded struct {
	path   string
	person string
	body   []byte
}

// wrap serves module's avatar requests by forwarding them and passes every
// other request to next.
func (f *avatarForward) wrap(module httpapi.Module, next http.Handler) http.Handler {
	forward := f.gate.Guard(httpapi.Spec{Module: module, Auth: httpapi.User}, http.HandlerFunc(f.serve))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fw, ok, err := f.match(module, r)
		switch {
		case err != nil:
			fail(w, http.StatusBadRequest, httpapi.CodeInvalidRequest, httpapi.BodyError(err), 0)
		case ok:
			forward.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), forwardKey{}, fw)))
		case next != nil:
			next.ServeHTTP(w, r)
		default:
			fail(w, http.StatusNotFound, httpapi.CodeNotFound, httpapi.Message(httpapi.CodeNotFound), 0)
		}
	})
}

// maxForwardBody bounds a presign or commit body read to find its item.
const maxForwardBody = 1 << 20

// match reports an avatar request: a presign or commit of the avatar kind,
// or a read of an avatar item. It restores the body it reads.
func (f *avatarForward) match(module httpapi.Module, r *http.Request) (forwarded, bool, error) {
	switch {
	case module == httpapi.Upload && r.Method == http.MethodPost && (r.URL.Path == "/presign" || r.URL.Path == "/commit"):
		body, err := io.ReadAll(io.LimitReader(r.Body, maxForwardBody+1))
		if err != nil {
			return forwarded{}, false, err
		}
		r.Body = io.NopCloser(io.MultiReader(bytes.NewReader(body), r.Body))
		var b struct {
			Ref media.RefBody `json:"ref"`
		}
		if len(body) > maxForwardBody || json.NewDecoder(bytes.NewReader(body)).Decode(&b) != nil || b.Ref.Kind != f.kind {
			return forwarded{}, false, nil
		}
		return forwarded{path: module.Prefix() + r.URL.Path, person: b.Ref.ID, body: body}, true, nil
	case module == httpapi.Media && r.Method == http.MethodGet:
		p := strings.Split(strings.TrimPrefix(r.URL.Path, "/"), "/")
		if len(p) != 2 || p[0] != f.kind {
			return forwarded{}, false, nil
		}
		return forwarded{path: module.Prefix() + r.URL.Path, person: p[1]}, true, nil
	}
	return forwarded{}, false, nil
}

// serve forwards one avatar request of a signed-in person.
func (f *avatarForward) serve(w http.ResponseWriter, r *http.Request) {
	fw := r.Context().Value(forwardKey{}).(forwarded)
	actor := gate.Actor(r.Context())
	if !actor.Member() || fw.person == "" || actor.AccountID() != fw.person {
		fail(w, http.StatusForbidden, httpapi.CodeForbidden, "a person edits only their own avatar", 0)
		return
	}
	switch {
	case r.Method == http.MethodGet && f.reads != nil:
		if ok, wait := f.reads.Allow(r.Context(), "a:"+actor.AccountID()); !ok {
			fail(w, http.StatusTooManyRequests, httpapi.CodeRateLimited, httpapi.Message(httpapi.CodeRateLimited), wait)
			return
		}
	case strings.HasSuffix(fw.path, "/commit"):
		sanitized, status, code, msg := f.validateCommit(fw.body, fw.person)
		if status != 0 {
			fail(w, status, code, msg, 0)
			return
		}
		fw.body = sanitized
		if ok, wait := f.commits.Allow(r.Context(), actor.AccountID()); !ok {
			fail(w, http.StatusTooManyRequests, httpapi.CodeRateLimited, httpapi.Message(httpapi.CodeRateLimited), wait)
			return
		}
	case strings.HasSuffix(fw.path, "/presign"):
		sanitized, status, code, msg := f.validatePresign(fw.body, fw.person)
		if status != 0 {
			fail(w, status, code, msg, 0)
			return
		}
		fw.body = sanitized
	}
	target := f.primary + fw.path
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	var body io.Reader
	if fw.body != nil {
		body = bytes.NewReader(fw.body)
	}
	req, err := http.NewRequestWithContext(r.Context(), r.Method, target, body)
	if err != nil {
		fail(w, http.StatusInternalServerError, httpapi.CodeInternal, httpapi.Message(httpapi.CodeInternal), 0)
		return
	}
	req.Header.Set("Authorization", "Bearer "+f.key)
	for _, h := range []string{"Content-Type", "Accept-Language"} {
		if v := r.Header.Get(h); v != "" {
			req.Header.Set(h, v)
		}
	}
	if fw.body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := f.client.Do(req)
	if err != nil {
		f.log.WarnContext(r.Context(), "contentkit: the avatar primary is unreachable", "err", err)
		fail(w, http.StatusServiceUnavailable, httpapi.CodeUnavailable, unavailable, 5*time.Second)
		return
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		fail(w, http.StatusServiceUnavailable, httpapi.CodeUnavailable, unavailable, 5*time.Second)
		return
	}
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		// The person passed this site's check: the primary refused the key.
		f.log.ErrorContext(r.Context(), "contentkit: the avatar primary refused Config.Accounts.Avatars.Key", "status", resp.StatusCode)
		fail(w, http.StatusServiceUnavailable, httpapi.CodeUnavailable, unavailable, 5*time.Second)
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

// decodeStrictJSON decodes a single JSON value while rejecting unknown fields
// and trailing tokens.
func decodeStrictJSON(raw []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		if err == nil {
			return errors.New("unexpected trailing JSON data")
		}
		return err
	}
	return nil
}

// validatePresign strictly decodes a forwarded avatar presign body, binds it
// to person, and re-marshals the validated struct so raw unvalidated bytes are
// never forwarded with the primary's root:avatars:write key.
func (f *avatarForward) validatePresign(raw []byte, person string) ([]byte, int, string, string) {
	var presign media.PresignBody
	if err := decodeStrictJSON(raw, &presign); err != nil {
		return nil, http.StatusBadRequest, httpapi.CodeInvalidRequest, httpapi.BodyError(err)
	}
	if presign.Ref.Kind != f.kind || presign.Ref.ID != person {
		return nil, http.StatusForbidden, httpapi.CodeForbidden, "a person edits only their own avatar"
	}
	out, err := json.Marshal(presign)
	if err != nil {
		return nil, http.StatusInternalServerError, httpapi.CodeInternal, httpapi.Message(httpapi.CodeInternal)
	}
	return out, 0, "", ""
}

// validateCommit strictly decodes a forwarded avatar commit body, enforces a
// self-edit op allowlist (blocking cross-user OpCopy, OpFrame, forced
// regenerate, and takedown sweeps), and re-marshals the validated struct.
func (f *avatarForward) validateCommit(raw []byte, person string) ([]byte, int, string, string) {
	var commit media.CommitBody
	if err := decodeStrictJSON(raw, &commit); err != nil {
		return nil, http.StatusBadRequest, httpapi.CodeInvalidRequest, httpapi.BodyError(err)
	}
	if commit.Ref.Kind != f.kind || commit.Ref.ID != person {
		return nil, http.StatusForbidden, httpapi.CodeForbidden, "a person edits only their own avatar"
	}
	for _, op := range commit.Ops {
		switch op.Op {
		case media.OpPut, media.OpEdit, media.OpMove, media.OpRename, media.OpAttach, media.OpMeta:
			if op.From != nil {
				return nil, http.StatusForbidden, httpapi.CodeForbidden, "a person edits only their own avatar"
			}
			if op.Force {
				return nil, http.StatusForbidden, httpapi.CodeForbidden, "forced regenerate requires staff authority"
			}
			if op.Takedown {
				return nil, http.StatusForbidden, httpapi.CodeForbidden, "takedown requires staff authority"
			}
		case media.OpCopy:
			if op.From == nil {
				return nil, http.StatusBadRequest, httpapi.CodeInvalidRequest, "copy op requires from"
			}
			if op.From.ID != person || (op.From.Kind != "" && op.From.Kind != f.kind) {
				return nil, http.StatusForbidden, httpapi.CodeForbidden, "a person copies only from their own avatar"
			}
			if op.Force {
				return nil, http.StatusForbidden, httpapi.CodeForbidden, "forced regenerate requires staff authority"
			}
			if op.Takedown {
				return nil, http.StatusForbidden, httpapi.CodeForbidden, "takedown requires staff authority"
			}
		case media.OpRemove:
			if op.Takedown {
				return nil, http.StatusForbidden, httpapi.CodeForbidden, "takedown requires staff authority"
			}
		case media.OpRegenerate:
			if op.Force {
				return nil, http.StatusForbidden, httpapi.CodeForbidden, "forced regenerate requires staff authority"
			}
		case media.OpFrame:
			return nil, http.StatusForbidden, httpapi.CodeForbidden, "frame op is not allowed on forwarded avatar commits"
		default:
			return nil, http.StatusForbidden, httpapi.CodeForbidden, "op is not allowed on forwarded avatar commits"
		}
	}
	out, err := json.Marshal(commit)
	if err != nil {
		return nil, http.StatusInternalServerError, httpapi.CodeInternal, httpapi.Message(httpapi.CodeInternal)
	}
	return out, 0, "", ""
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

// fail answers the media modules' error body; retry > 0 sets retry_after.
func fail(w http.ResponseWriter, status int, code, msg string, retry time.Duration) {
	out := media.ErrorReply{Error: msg, Code: code}
	if retry > 0 {
		out.RetryAfter = int(math.Ceil(retry.Seconds()))
		w.Header().Set("Retry-After", strconv.Itoa(out.RetryAfter))
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(out)
}
