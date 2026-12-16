package httpapi

import (
	"context"
	"net/http"
	"net/netip"
	"net/url"
)

type sentURLKey struct{}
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

// KeepSentURL records r's URL before a module's router strips its prefix: a
// sender proof (a DPoP proof's htu) names the URL as the client sent it.
func KeepSentURL(r *http.Request) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), sentURLKey{}, r.URL))
}

// AsSent is r with the URL recorded by WithRequestState or KeepSentURL, for
// authenticating it; r itself when none was recorded.
func AsSent(r *http.Request) *http.Request {
	var u *url.URL
	if rs := RequestStateFrom(r.Context()); rs != nil && rs.SentURL != nil {
		u = rs.SentURL
	} else {
		u, _ = r.Context().Value(sentURLKey{}).(*url.URL)
	}
	if u == nil || u == r.URL {
		return r
	}
	sent := new(http.Request)
	*sent = *r
	sent.URL = u
	return sent
}
