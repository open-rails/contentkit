// Package gate builds ContentKit's route gates from the host's auth. It asks
// the auth.Authenticator who a request is, at most once, builds the
// access.Actor from the Verified, enforces the route's tier (httpapi.Tier)
// and answers every refusal with the status and challenge authkit/auth's
// Refuse gives, in ContentKit's error body.
package gate

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"reflect"
	"strings"
	"sync"

	"github.com/open-rails/authkit/auth"

	"github.com/open-rails/contentkit/access"
	"github.com/open-rails/contentkit/internal/httpapi"
	"github.com/open-rails/contentkit/internal/locationpolicy"
	"github.com/open-rails/contentkit/internal/readerprefs"
	"github.com/open-rails/contentkit/internal/resolve"
	"github.com/open-rails/contentkit/internal/subject"
)

// Gate guards one module's routes.
type Gate struct {
	Auth auth.Authenticator
	// Then wraps each route inside the gate, after the actor is bound.
	Then func(http.Handler) http.Handler
	Log  *slog.Logger

	headersOnce    sync.Once
	allowedHeaders []string
}

// ScopedActor is the resolved source actor and target-tenant audience account
// for a verified credential.
type ScopedActor struct {
	ActorID   string
	AccountID string
}

// ScopedCheck identifies one permission check in app scope (Channel == "")
// or a channel's stored authorization scope.
type ScopedCheck struct {
	Channel    string
	Permission string
}

// ScopedAuthorization is the fixed app policy every engine Authenticator
// carries. It receives the provider's original verified credential, never an
// identity reconstructed from request data.
type ScopedAuthorization interface {
	ResolveScopedActor(context.Context, auth.Verified) (ScopedActor, error)
	Authorize(context.Context, auth.Verified, string, string) (bool, error)
}

// BatchScopedAuthorization is optionally implemented by ScopedAuthorization
// providers to evaluate multiple checks in one batched round-trip.
type BatchScopedAuthorization interface {
	AuthorizeBatch(context.Context, auth.Verified, []ScopedCheck) ([]bool, error)
}

// RequestScoper is an optional capability on an Authenticator to attach
// request-scoped memoization state to ctx before authentication and
// authorization run. State lives only for a single HTTP request.
type RequestScoper interface {
	WithRequest(context.Context) context.Context
}

// Check refuses a missing Authenticator, typed nil pointers included.
func Check(a auth.Authenticator) error {
	if isNil(a) {
		return errors.New("an auth.Authenticator is required")
	}
	return nil
}

// policy is a's app authorization; without one nothing is admitted.
func policy(a auth.Authenticator) (ScopedAuthorization, error) {
	if p, ok := a.(ScopedAuthorization); ok {
		return p, nil
	}
	return nil, errors.Join(auth.ErrUnavailable, fault(fmt.Sprintf("%T carries no app authorization", a)))
}

// CanBatch evaluates checks for actor in one batched round-trip for all
// uncached (channel, permission) pairs, caching every resolved result on the
// request's lazy memo. An error never grants.
func CanBatch(ctx context.Context, a auth.Authenticator, actor access.Actor, checks []ScopedCheck) ([]bool, error) {
	out := make([]bool, len(checks))
	if len(checks) == 0 || actor.Anonymous {
		return out, nil
	}
	if _, ok := actor.Verified.(hostVerified); ok {
		for i, c := range checks {
			out[i] = c.Permission != ""
		}
		return out, nil
	}
	p, err := policy(a)
	if err != nil {
		return nil, err
	}
	return authorizeBatch(ctx, p, actor.Verified, checks)
}

// Can reports whether actor holds perm, an access.Permission's name, as
// staff of the app. It is the one place a staff permission is checked. An
// error never grants.
func Can(ctx context.Context, a auth.Authenticator, actor access.Actor, perm string) (bool, error) {
	if perm == "" || actor.Anonymous {
		return false, nil
	}
	res, err := CanBatch(ctx, a, actor, []ScopedCheck{{Permission: perm}})
	if err != nil {
		return false, err
	}
	return res[0], nil
}

// ChannelEditor checks current capabilities in a channel AuthKit group in one
// batched call. Owner attribution and a missing group never grant authority.
// Staff are the caller's to admit. An error never grants.
func ChannelEditor(ctx context.Context, a auth.Authenticator, actor access.Actor, scope string, perms ...string) (bool, error) {
	if actor.Anonymous || scope == "" || len(perms) == 0 {
		return false, nil
	}
	checks := make([]ScopedCheck, len(perms))
	for i, perm := range perms {
		checks[i] = ScopedCheck{Channel: scope, Permission: perm}
	}
	res, err := CanBatch(ctx, a, actor, checks)
	if err != nil {
		return false, err
	}
	for _, ok := range res {
		if ok {
			return true, nil
		}
	}
	return false, nil
}

func isNil(v any) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Pointer, reflect.Map, reflect.Func, reflect.Interface, reflect.Slice, reflect.Chan:
		return rv.IsNil()
	}
	return false
}

type actorKey struct{}

type hostKey struct{}

// HostSubject is the actor id of the engine's own in-process client.
const HostSubject = "contentkit"

// AsHost marks ctx as a request of the engine's in-process client: the gate
// admits it as the host application holding every permission, with no
// credential. Only in-process code can set it; nothing on the wire does.
func AsHost(ctx context.Context) context.Context { return context.WithValue(ctx, hostKey{}, true) }

// hostVerified is the in-process host's authority: holding the Engine is it.
type hostVerified struct{}

func (hostVerified) Identity() auth.Identity {
	return auth.Identity{Subject: HostSubject, SubjectKind: auth.SubjectApplication}
}

func (hostVerified) Can(context.Context, auth.Scope, string) (bool, error) { return true, nil }

// Host is the engine's own actor, holding every permission: what its
// in-process client acts as, and its own cascades.
func Host() access.Actor {
	return access.Actor{ID: HostSubject, Kind: auth.SubjectApplication, Verified: hostVerified{}}
}

// IsHost recognizes the engine's in-process authority by its private verified
// type, never by a caller-supplied subject name.
func IsHost(a access.Actor) bool {
	_, ok := a.Verified.(hostVerified)
	return ok
}

type domainKey struct{}

// Domain is the request host the gate bound to ctx: it picks the domain whose
// scope every read applies (kinds.Config.DomainFor). "" outside a request.
func Domain(ctx context.Context) string {
	s, _ := ctx.Value(domainKey{}).(string)
	return s
}

// InRequest reports whether ctx is a request the gate admitted.
func InRequest(ctx context.Context) bool {
	_, ok := ctx.Value(actorKey{}).(access.Actor)
	return ok
}

// Actor is the actor the gate bound to ctx; anonymous when none was.
func Actor(ctx context.Context) access.Actor {
	if a, ok := ctx.Value(actorKey{}).(access.Actor); ok {
		return a
	}
	return access.Actor{Anonymous: true}
}

// WithDirectRequest binds host and actor to ctx for direct in-process Engine
// read calls so downstream stores apply the same domain and location
// boundaries as HTTP requests.
func WithDirectRequest(ctx context.Context, host string, actor access.Actor) context.Context {
	ctx = context.WithValue(ctx, actorKey{}, actor)
	ctx = context.WithValue(ctx, domainKey{}, host)
	return ctx
}

var defaultCredentialHeaders = []string{"Authorization"}

func (g *Gate) credentialHeaders() []string {
	g.headersOnce.Do(func() {
		if h, ok := g.Auth.(auth.Headers); ok {
			g.allowedHeaders = h.AllowedHeaders()
		} else {
			g.allowedHeaders = defaultCredentialHeaders
		}
	})
	return g.allowedHeaders
}

// Guard is an httpapi.Guard: it binds the request's actor and admits it by
// s's tier before next serves it.
func (g *Gate) Guard(s httpapi.Spec, next http.Handler) http.Handler {
	if g.Then != nil {
		next = g.Then(next)
	}
	scoper, hasScoper := g.Auth.(RequestScoper)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var a access.Actor
		var presented bool
		if s.Auth == httpapi.Open {
			a = anonymous(r)
			if s.Cache.Public() {
				presented = g.presented(r)
			}
		} else {
			if hasScoper {
				r = r.WithContext(scoper.WithRequest(r.Context()))
			}
			var err error
			if a, err = g.actor(r); err != nil {
				g.refuse(w, r, s, err)
				return
			}
			// On non-Open routes, an anonymous actor was returned only when
			// g.actor already proved !g.presented(r); a signed-in actor has
			// a.Anonymous == false.
			presented = !a.Anonymous
		}
		if (s.Auth == httpapi.User || s.Auth == httpapi.Person || s.Auth == httpapi.Staff || s.Auth == httpapi.Editor) && a.Anonymous {
			g.refuse(w, r, s, auth.ErrUnauthenticated)
			return
		}
		switch s.Auth {
		case httpapi.Person:
			if !a.Person() {
				g.refuse(w, r, s, auth.ErrForbidden)
				return
			}
		case httpapi.User:
			if !a.Member() {
				g.refuse(w, r, s, auth.ErrForbidden)
				return
			}
		case httpapi.Staff:
			ok, err := Can(r.Context(), g.Auth, a, s.Perm)
			if err == nil && !ok {
				err = auth.ErrForbidden
			}
			if err != nil {
				g.refuse(w, r, s, err)
				return
			}
		}
		ctx := context.WithValue(context.WithValue(r.Context(), actorKey{}, a), domainKey{}, r.Host)
		if s.Management && !resolve.EditorRead(ctx) {
			ctx = resolve.WithEditorRead(ctx)
		}
		if a.Anonymous {
			ctx = readerprefs.WithHeader(ctx, r.Header.Values(readerprefs.Header))
			ctx = subject.WithBrowser(ctx, r.Header.Get(subject.Header))
		}
		cw := &cacheWriter{ResponseWriter: w, ctx: ctx, shared: s.Cache.Public() && a.Anonymous && !presented}
		directive := httpapi.NoStore
		if cw.shared {
			directive = s.Cache.Directive()
		}
		w.Header().Set("Cache-Control", directive)
		for _, h := range s.Cache.Vary {
			w.Header().Add("Vary", h)
		}
		next.ServeHTTP(cw, r.WithContext(ctx))
		if !cw.wrote {
			cw.decide(http.StatusOK)
		}
	})
}

// cacheWriter settles the route's caching when the answer starts: shared
// caches keep only a success the visitor's location did not shape. A
// handler may set a stricter directive; a shared one it set without the
// route declaring it is refused.
type cacheWriter struct {
	http.ResponseWriter
	ctx context.Context
	// shared: the route is cacheable and the request anonymous.
	shared bool
	wrote  bool
}

func (w *cacheWriter) decide(status int) {
	w.wrote = true
	h := w.Header()
	raw := h.Get("Cache-Control")
	if raw == httpapi.NoStore {
		return
	}
	cc := strings.ToLower(raw)
	if strings.Contains(cc, "private") || strings.Contains(cc, "no-store") {
		return
	}
	if w.shared && (status >= 200 && status < 300 || status == http.StatusNotModified) && !locationpolicy.Varies(w.ctx) {
		return
	}
	h.Set("Cache-Control", httpapi.NoStore)
}

func (w *cacheWriter) WriteHeader(status int) {
	if !w.wrote {
		w.decide(status)
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *cacheWriter) Write(b []byte) (int, error) {
	if !w.wrote {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(b)
}

func (w *cacheWriter) ReadFrom(r io.Reader) (int64, error) {
	if !w.wrote {
		w.WriteHeader(http.StatusOK)
	}
	return io.Copy(w.ResponseWriter, r)
}

func (w *cacheWriter) FlushError() error {
	if !w.wrote {
		w.WriteHeader(http.StatusOK)
	}
	return http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *cacheWriter) Flush() { _ = w.FlushError() }

func (w *cacheWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// anonymous is a caller without a credential, keyed by its address.
func anonymous(r *http.Request) access.Actor {
	return access.Actor{Anonymous: true, IP: clientIP(r)}
}

// clientIP is the client's address: the parsed IP from Engine.dispatch's
// RequestState, falling back to RemoteAddr when invoked standalone.
func clientIP(r *http.Request) string {
	if rs := httpapi.RequestStateFrom(r.Context()); rs != nil && rs.ClientIP != "" {
		return rs.ClientIP
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// fault is a provider misbehaving or missing a capability: logged at ERROR,
// answered 503.
type fault string

func (f fault) Error() string { return string(f) }

// actor asks the Authenticator who r is: anonymous when it carries no
// credential, else the Verified's subject and target-tenant account.
func (g *Gate) actor(r *http.Request) (access.Actor, error) {
	if host, _ := r.Context().Value(hostKey{}).(bool); host {
		return Host(), nil
	}
	v, err := g.authenticate(r)
	switch {
	case err == nil:
	case errors.Is(err, auth.ErrUnauthenticated) && !g.presented(r):
		return anonymous(r), nil
	default:
		return access.Actor{}, err
	}
	id, err := identity(v)
	switch {
	case err != nil:
		return access.Actor{}, err
	case strings.TrimSpace(id.Subject) == "":
		return access.Actor{}, errors.Join(auth.ErrUnavailable, fault(fmt.Sprintf("%T: the Identity names no subject", v)))
	case id.SubjectKind != auth.SubjectUser && id.SubjectKind != auth.SubjectApplication:
		return access.Actor{}, errors.Join(auth.ErrUnavailable, fault(fmt.Sprintf("%T: the Identity's subject kind %q is neither a user nor an application", v, id.SubjectKind)))
	}
	p, err := policy(g.Auth)
	if err != nil {
		return access.Actor{}, err
	}
	if strings.TrimSpace(id.Issuer) == "" {
		return access.Actor{}, errors.Join(auth.ErrUnavailable, fault("scoped identity names no issuer"))
	}
	m := &memo{v: v}
	resolved, err := resolveScopedActor(r.Context(), p, m)
	if err != nil {
		return access.Actor{}, err
	}
	if strings.TrimSpace(resolved.ActorID) == "" {
		return access.Actor{}, errors.Join(auth.ErrUnavailable, fault("app authorization returned an empty actor ID"))
	}
	a := access.Actor{
		ID:        resolved.ActorID,
		AccountID: resolved.AccountID,
		Kind:      id.SubjectKind,
		IP:        clientIP(r),
		Verified:  m,
	}
	if id.Invoker != (auth.Invoker{}) && !id.SelfInvoked() {
		a.Invoker = id.Invoker
	}
	return a, nil
}

func resolveScopedActor(ctx context.Context, a ScopedAuthorization, v auth.Verified) (resolved ScopedActor, err error) {
	var memoized *memo
	if m, wrapped := v.(*memo); wrapped {
		memoized = m
		m.mu.Lock()
		if m.actorOK {
			resolved = m.actor
			m.mu.Unlock()
			return resolved, nil
		}
		m.mu.Unlock()
		v = m.v
	}
	defer func() {
		if p := recover(); p != nil {
			resolved, err = ScopedActor{}, errors.Join(auth.ErrUnavailable, fault(fmt.Sprintf("app authorization ResolveScopedActor panicked: %v", p)))
		}
	}()
	resolved, err = a.ResolveScopedActor(ctx, v)
	if err == nil && memoized != nil {
		memoized.mu.Lock()
		memoized.actor, memoized.actorOK = resolved, true
		memoized.mu.Unlock()
	}
	return resolved, err
}

func authorizeBatch(ctx context.Context, a ScopedAuthorization, v auth.Verified, checks []ScopedCheck) (out []bool, err error) {
	out = make([]bool, len(checks))
	var memoized *memo
	if m, wrapped := v.(*memo); wrapped {
		memoized = m
		v = m.v
	}
	// Resolve cached hits and deduplicate uncached (channel, perm) keys.
	var uncached []ScopedCheck
	var uncachedKeyIdx map[scopedKey]int
	pendingAt := make([]int, len(checks)) // index into uncached, or -1 if already resolved

	if memoized != nil {
		memoized.mu.Lock()
		for i, c := range checks {
			if c.Permission == "" {
				pendingAt[i] = -1
				continue
			}
			key := scopedKey{channel: c.Channel, perm: c.Permission}
			if cached, hit := memoized.scoped[key]; hit {
				out[i] = cached
				pendingAt[i] = -1
				continue
			}
			if idx, dup := uncachedKeyIdx[key]; dup {
				pendingAt[i] = idx
				continue
			}
			if uncachedKeyIdx == nil {
				uncachedKeyIdx = make(map[scopedKey]int, len(checks))
			}
			idx := len(uncached)
			uncachedKeyIdx[key] = idx
			uncached = append(uncached, c)
			pendingAt[i] = idx
		}
		memoized.mu.Unlock()
	} else {
		for i, c := range checks {
			if c.Permission == "" {
				pendingAt[i] = -1
				continue
			}
			key := scopedKey{channel: c.Channel, perm: c.Permission}
			if idx, dup := uncachedKeyIdx[key]; dup {
				pendingAt[i] = idx
				continue
			}
			if uncachedKeyIdx == nil {
				uncachedKeyIdx = make(map[scopedKey]int, len(checks))
			}
			idx := len(uncached)
			uncachedKeyIdx[key] = idx
			uncached = append(uncached, c)
			pendingAt[i] = idx
		}
	}

	if len(uncached) == 0 {
		return out, nil
	}

	var results []bool
	func() {
		defer func() {
			if p := recover(); p != nil {
				results, err = nil, errors.Join(auth.ErrUnavailable, fault(fmt.Sprintf("app authorization Authorize panicked: %v", p)))
			}
		}()
		if ba, ok := a.(BatchScopedAuthorization); ok {
			results, err = ba.AuthorizeBatch(ctx, v, uncached)
			return
		}
		results = make([]bool, len(uncached))
		for i, c := range uncached {
			var ok bool
			ok, err = a.Authorize(ctx, v, c.Channel, c.Permission)
			if err != nil {
				return
			}
			results[i] = ok
		}
	}()
	if err != nil {
		return nil, err
	}
	if len(results) != len(uncached) {
		return nil, errors.Join(auth.ErrUnavailable, fault("app authorization AuthorizeBatch returned mismatched length"))
	}
	if memoized != nil {
		memoized.mu.Lock()
		if memoized.scoped == nil {
			memoized.scoped = make(map[scopedKey]bool, len(uncached))
		}
		for i, c := range uncached {
			memoized.scoped[scopedKey{channel: c.Channel, perm: c.Permission}] = results[i]
		}
		memoized.mu.Unlock()
	}
	for i, idx := range pendingAt {
		if idx >= 0 {
			out[i] = results[idx]
		}
	}
	return out, nil
}

// presented reports a credential in r: any header the Authenticator's
// credentials travel in (auth.Headers), else Authorization.
func (g *Gate) presented(r *http.Request) bool {
	for _, n := range g.credentialHeaders() {
		if r.Header.Get(n) != "" {
			return true
		}
	}
	return false
}

func (g *Gate) authenticate(r *http.Request) (v auth.Verified, err error) {
	defer func() {
		if p := recover(); p != nil {
			v, err = nil, errors.Join(auth.ErrUnavailable, fault(fmt.Sprintf("%T.Authenticate panicked: %v", g.Auth, p)))
		}
	}()
	v, err = g.Auth.Authenticate(httpapi.AsSent(r))
	if err == nil && isNil(v) {
		return nil, errors.Join(auth.ErrUnavailable, fault(fmt.Sprintf("%T.Authenticate returned neither a Verified nor an error", g.Auth)))
	}
	return v, err
}

func identity(v auth.Verified) (id auth.Identity, err error) {
	defer func() {
		if p := recover(); p != nil {
			err = errors.Join(auth.ErrUnavailable, fault(fmt.Sprintf("%T.Identity panicked: %v", v, p)))
		}
	}()
	return v.Identity(), nil
}

// refuse answers err as auth.Refuse says, in ContentKit's error body. Logs
// never carry credentials, nor the provider's text below an outage.
func (g *Gate) refuse(w http.ResponseWriter, r *http.Request, s httpapi.Spec, err error) {
	ref := auth.Refuse(r, err)
	for name, values := range ref.Header {
		w.Header()[name] = values
	}
	code, msg := httpapi.CodeUnavailable, "authentication is unavailable; retry"
	switch ref.Status {
	case http.StatusUnauthorized:
		code, msg = httpapi.CodeUnauthorized, "authentication required"
	case http.StatusForbidden:
		code, msg = httpapi.CodeForbidden, "forbidden"
	}
	log := g.Log
	if log == nil {
		log = slog.Default()
	}
	attrs := []any{"route", string(s.Module) + " " + s.Key(), "tier", string(s.Auth), "status", ref.Status}
	var f fault
	switch {
	case errors.As(err, &f):
		log.ErrorContext(r.Context(), "contentkit: auth provider fault", append(attrs, "fault", f.Error())...)
	case ref.Status >= http.StatusInternalServerError:
		log.WarnContext(r.Context(), "contentkit: route gate could not decide", append(attrs, "err", err.Error())...)
	default:
		log.DebugContext(r.Context(), "contentkit: route gate refused", attrs...)
	}
	httpapi.WriteError(w, ref.Status, code, msg)
}

// memo is the request's Verified, lazily remembering each resolved ScopedActor
// and (channel, perm) authorization check so the gate and handlers ask once.
type memo struct {
	v       auth.Verified
	mu      sync.Mutex
	scoped  map[scopedKey]bool
	actor   ScopedActor
	actorOK bool
}

type scopedKey struct {
	channel string
	perm    string
}

var _ access.Entitled = (*memo)(nil)

func (m *memo) Identity() auth.Identity { return m.v.Identity() }

// Entitlements forwards the token's entitlement claims (access.Entitled).
func (m *memo) Entitlements() []string {
	if e, ok := m.v.(access.Entitled); ok {
		return e.Entitlements()
	}
	return nil
}
