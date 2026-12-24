package httpapi

import (
	"context"
	"net/http"
	"net/netip"
	"net/url"
)

type requestStateKey struct{}

// RequestState bundles per-request edge state installed once by Engine.dispatch,
// avoiding separate context.WithValue clones and repeated RemoteAddr parsing.
type RequestState struct {
	SentURL    *url.URL
	ClientAddr netip.Addr
	ClientIP   string
	EditorRead bool
	Memo       any
}

// WithRequestState binds rs to ctx.
func WithRequestState(ctx context.Context, rs *RequestState) context.Context {
	return context.WithValue(ctx, requestStateKey{}, rs)
}

// RequestStateFrom returns the RequestState installed on ctx, or nil.
func RequestStateFrom(ctx context.Context) *RequestState {
	if ctx == nil {
		return nil
	}
	rs, _ := ctx.Value(requestStateKey{}).(*RequestState)
	return rs
}

// AsSent is r with the URL recorded by WithRequestState before a module's
// router strips its prefix, for authenticating it: a sender proof (a DPoP
// proof's htu) names the URL as the client sent it. It is r itself when none
// was recorded.
func AsSent(r *http.Request) *http.Request {
	rs := RequestStateFrom(r.Context())
	if rs == nil || rs.SentURL == nil || rs.SentURL == r.URL {
		return r
	}
	sent := new(http.Request)
	*sent = *r
	sent.URL = rs.SentURL
	return sent
}
