package mediastore

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/open-rails/authkit/auth"
	"github.com/open-rails/contentkit/access"
	"github.com/open-rails/contentkit/contentref"
	"github.com/open-rails/contentkit/internal/clientaddr"
	entitlement "github.com/open-rails/contentkit/internal/entitlement"
	"github.com/open-rails/contentkit/internal/gate"
	"github.com/open-rails/contentkit/internal/httpapi"
	"github.com/open-rails/contentkit/internal/ratelimit"
	"github.com/open-rails/contentkit/internal/resolve"
	media "github.com/open-rails/contentkit/media"
	"github.com/open-rails/helpers/eventlog"
)

// HandlerOptions configure the read API.
type HandlerOptions struct {
	// Auth says who a request is (authkit/auth; AuthKit's
	// ak.Authenticator()): the viewer is anonymous without a credential.
	// Required.
	Auth   auth.Authenticator
	Logger *slog.Logger
	// Limit is the per-viewer rate limit (default 2/s, burst 120, per
	// process; set Limit.Redis to share it across replicas): every read,
	// playlist and download counts.
	// Viewers are keyed by Actor.ID, anonymous ones by their address; the
	// engine's in-process client and forwarded avatar reads are exempt.
	Limit RateLimit
	// Events selects the retained processing log for this physical item.
	Events func(contentref.ContentRef) (eventlog.Reader, error)
}

// Handler serves the read API: the engine's media route group (/v1/media).
// It panics without
// HandlerOptions.Auth. Errors are ErrorReply: 400 invalid_request, 404 not_found
// (also for what the viewer may not see), 429 rate_limited (Retry-After: too
// many requests, or too many items opened this hour), 503 unavailable, 500
// internal_error (a resolver error denies this way). The routes are readRoutes.
//
// Every response is "private, no-store"; playlists carry the item cookie
// like reads. Responses that sign URLs log the viewer, item, access and expiry.
// Each request runs in an access.WithMemo context.
func (r *Reader) Handler(o HandlerOptions) http.Handler {
	log := o.Logger
	if log == nil {
		log = slog.Default()
	}
	if err := gate.Check(o.Auth); err != nil {
		panic("media: HandlerOptions.Auth: " + err.Error())
	}
	mux := http.NewServeMux()
	g := &gate.Gate{Auth: o.Auth, Log: log, Then: limited(o, r.reg.Config().Avatars.Kind, log)}
	httpapi.Mount(mux, g.Guard, readHandler{r: r, o: o, log: log, streams: newProgressLimiter(maxProgressStreamsPerActor, maxProgressStreamsGlobal)}, readRoutes)
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if acceptsProgress(req) {
			mux.ServeHTTP(w, req)
			return
		}
		mux.ServeHTTP(w, req.WithContext(entitlement.WithMemo(req.Context())))
	})
}

type readHandler struct {
	r       *Reader
	o       HandlerOptions
	log     *slog.Logger
	streams *progressLimiter
}

func (h readHandler) read(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Add("Vary", "Accept")
	if acceptsProgress(req) {
		h.progress(w, req)
		return
	}
	start := time.Now()
	res, g, err := h.r.serveRead(req, h.o)
	if err != nil {
		fail(w, req, h.log, err)
		return
	}
	if res.Cookie != nil {
		http.SetCookie(w, res.Cookie)
	}
	writeJSON(w, http.StatusOK, res)
	if g != nil {
		g.logIssued(req, h.log)
	}
	h.log.Debug("media read", "path", req.URL.Path, "duration", time.Since(start))
}

// presets lists the preset rules with their default images: the same for
// every viewer, so cacheable.
func (h readHandler) presets(w http.ResponseWriter, req *http.Request) {
	writeJSON(w, http.StatusOK, h.r.reg.PresetRulesWithDefaults(req.Context()))
}

func (h readHandler) playlist(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	if req.URL.Query().Has("editor") {
		req = req.WithContext(resolve.WithEditorRead(req.Context()))
	}
	ref, actor, err := h.r.requestRef(req, h.o)
	var g *Grant
	if err == nil {
		g, err = h.r.Grant(req.Context(), ref, actor)
	}
	var body []byte
	contentType := media.HLSContentType
	if err == nil {
		p := req.PathValue("path")
		switch {
		case strings.HasSuffix(p, "/master.m3u8") || p == "master.m3u8":
			q := req.URL.Query()
			body, err = g.MasterPlaylist(strings.TrimSuffix(p, "master.m3u8"), MasterOptions{Audio: queryList(q, "audio"), Subs: queryList(q, "subs")})
		case strings.HasSuffix(p, "/sprite.vtt") || p == "sprite.vtt":
			body, err = g.SpriteVTT(req.Context(), strings.TrimSuffix(p, "sprite.vtt"))
			contentType = media.VTTContentType
		case strings.HasSuffix(p, ".m3u8"):
			body, err = g.MediaPlaylist(req.Context(), strings.TrimSuffix(p, ".m3u8"))
		default:
			err = ErrNotAllowed
		}
	}
	if err != nil {
		fail(w, req, h.log, err)
		return
	}
	if c := g.Cookie(); c != nil {
		http.SetCookie(w, c)
	}
	g.logIssued(req, h.log)
	w.Header().Set("Content-Type", contentType)
	_, _ = w.Write(body)
}

func (r *Reader) serveRead(req *http.Request, o HandlerOptions) (*media.ReadResult, *Grant, error) {
	ref, actor, err := r.requestRef(req, o)
	if err != nil {
		return nil, nil, err
	}
	q := req.URL.Query()
	opts := media.ReadOptions{Prefix: q.Get("prefix"), Paths: q["path"], Download: q.Has("download"), Editor: q.Has("editor"), Status: q.Has("status")}
	for _, p := range []struct {
		name string
		dst  *int
	}{{"offset", &opts.Offset}, {"limit", &opts.Limit}} {
		if s := q.Get(p.name); s != "" {
			n, err := strconv.Atoi(s)
			if err != nil || n < 0 {
				return nil, nil, ErrInvalidRequest
			}
			*p.dst = n
		}
	}
	return r.read(req.Context(), ref, actor, opts)
}

func (r *Reader) requestRef(req *http.Request, o HandlerOptions) (contentref.ContentRef, access.Actor, error) {
	actor := gate.Actor(req.Context())
	ref, err := r.reg.Ref(req.PathValue("kind"), req.PathValue("id"))
	if err != nil {
		return ref, actor, ErrNotVisible
	}
	return ref, actor, nil
}

func fail(w http.ResponseWriter, req *http.Request, log *slog.Logger, err error) {
	status, code, msg := http.StatusInternalServerError, "internal_error", "internal error"
	var limit *media.LimitError
	switch {
	case errors.As(err, &limit):
		log.Warn("media issuance rate limited", "path", req.URL.Path, "retry_after", limit.RetryAfter.String())
		w.Header().Set("Retry-After", strconv.Itoa(max(1, int(math.Ceil(limit.RetryAfter.Seconds())))))
		status, code, msg = http.StatusTooManyRequests, "rate_limited", "too many items opened; try again later"
	case errors.Is(err, ErrNotVisible), errors.Is(err, ErrNotAllowed):
		status, code, msg = http.StatusNotFound, "not_found", "not found"
	case errors.Is(err, ErrInvalidRequest):
		status, code, msg = http.StatusBadRequest, "invalid_request", "invalid request"
	case errors.Is(err, media.ErrUnavailable):
		status, code, msg = http.StatusServiceUnavailable, "unavailable", "media storage is unavailable"
	case errors.Is(err, ErrEditorReadUnsupported):
		status, code, msg = http.StatusServiceUnavailable, "unavailable", "editor media delivery is unavailable"
	default:
		log.Error("media read failed", "path", req.URL.Path, "err", err.Error())
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, status, media.ErrorReply{Error: msg, Code: code})
}

// limited applies HandlerOptions.Limit to every route, inside its gate.
func limited(o HandlerOptions, avatarKind string, log *slog.Logger) func(http.Handler) http.Handler {
	lim := NewReadLimiter(o.Limit, log)
	if lim == nil {
		return nil
	}
	return func(next http.Handler) http.Handler { return limit(lim, next, o.Auth, avatarKind, log) }
}

func limit(lim *ratelimit.Limiter, next http.Handler, authn auth.Authenticator, avatarKind string, log *slog.Logger) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		actor := gate.Actor(req.Context())
		if gate.IsHost(actor) {
			next.ServeHTTP(w, req) // the engine's own client is no viewer
			return
		}
		// The forwarding app counts these reads against each person's allowance.
		if req.Method == http.MethodGet && req.Pattern == "GET /{kind}/{id}" && req.PathValue("kind") == avatarKind &&
			actor.Kind == auth.SubjectApplication && actor.Verified.Identity().Credential.Kind == auth.CredentialAPIKey {
			if ok, err := gate.Can(req.Context(), authn, actor, access.AvatarsWrite.String()); err == nil && ok {
				next.ServeHTTP(w, req)
				return
			}
		}
		if ok, wait := lim.Allow(req.Context(), viewerKey(actor)); !ok {
			log.Warn("media read rate limited", "viewer", actor.ID, "anonymous", actor.Anonymous, "path", req.URL.Path)
			w.Header().Set("Retry-After", strconv.Itoa(max(1, int(math.Ceil(wait.Seconds())))))
			w.Header().Set("Cache-Control", "no-store")
			writeJSON(w, http.StatusTooManyRequests, media.ErrorReply{Error: "too many requests", Code: media.CodeRate})
			return
		}
		next.ServeHTTP(w, req)
	})
}

// viewerKey is the key limits count a viewer under: the actor's id, else
// its address's key (an IPv6 address counts as its /64), "" when it has
// neither.
func viewerKey(a access.Actor) string {
	switch {
	case !a.Anonymous && a.ID != "":
		return "a:" + a.ID
	case a.IP == "":
		return ""
	}
	return "ip:" + clientaddr.Key(a.IP)
}

// logIssued records the URLs a grant signed for its viewer.
func (g *Grant) logIssued(req *http.Request, log *slog.Logger) {
	access := media.AccessNone
	if g.Full() {
		access = media.AccessFull
	} else if g.inspectionRead {
		access = media.AccessPartial
	}
	if access == media.AccessNone {
		return
	}
	attrs := []any{"viewer", g.actor.ID, "anonymous", g.actor.Anonymous, "ref", g.Item.Ref().String(),
		"path", req.URL.Path, "access", access, "editor", g.Editor(), "expires", g.Expires.Unix()}
	if g.item != "" {
		sum := sha256.Sum256([]byte(g.item))
		attrs = append(attrs, "token", hex.EncodeToString(sum[:6]))
	}
	log.Info("media urls signed", attrs...)
}

// queryList is a comma-separated query filter; nil when the parameter is absent.
func queryList(q map[string][]string, name string) []string {
	vs, ok := q[name]
	if !ok {
		return nil
	}
	out := []string{}
	for _, v := range vs {
		for _, s := range strings.Split(v, ",") {
			if s = strings.TrimSpace(s); s != "" {
				out = append(out, s)
			}
		}
	}
	return out
}
