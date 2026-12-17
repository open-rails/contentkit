package contentstore

import (
	"net/http"

	"github.com/open-rails/contentkit/internal/httpapi"
)

// The content module's routes are declared in each resource's file; this
// registers them in the catalog in the order they are documented.
func init() {
	httpapi.Register(httpapi.Content, configRoutes)
	httpapi.Register(httpapi.Content, commentRoutes())
	httpapi.Register(httpapi.Content, reactionRoutes())
	httpapi.Register(httpapi.Content, favoriteRoutes())
	httpapi.Register(httpapi.Content, banRoutes())
	httpapi.Register(httpapi.Content, moderationRoutes)
	httpapi.Register(httpapi.Content, commentReportModerationRoutes)
	httpapi.Register(httpapi.Content, ruleRoutes)
	httpapi.Register(httpapi.Content, locationRoutes)
	httpapi.Register(httpapi.Content, accountRoutes)
}

var sortParam = httpapi.Text("sort", "likes (most liked), best (Wilson lower bound) or newest (the default)")

// Handler returns the content routes, each behind its tier's gate over
// Options.Auth: the engine's content route group (/v1). Each request
// runs in an access.WithMemo context, so a Gate resolver reads billing at
// most once per request.
func (rt *Runtime) Handler() http.Handler {
	mux := http.NewServeMux()
	g := func(s httpapi.Spec, next http.Handler) http.Handler {
		staff := s.Auth == httpapi.Staff || s.Auth == httpapi.Person || (s.Auth == httpapi.Editor && !s.Reader)
		return rt.guard.Guard(s, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if staff {
				if a := rt.actor(r.Context()); !a.Anonymous && a.ID != "" {
					httpapi.SetActor(w, a.ID, true)
				}
			}
			next.ServeHTTP(w, r)
		}))
	}
	httpapi.Mount(mux, g, rt, configRoutes)
	httpapi.Mount(mux, g, rt.comments, commentRoutes())
	httpapi.Mount(mux, g, rt.reactions, reactionRoutes())
	httpapi.Mount(mux, g, rt.favorites, favoriteRoutes())
	httpapi.Mount(mux, g, rt, banRoutes())
	httpapi.Mount(mux, g, rt, moderationRoutes)
	httpapi.Mount(mux, g, rt.comments, commentReportModerationRoutes)
	httpapi.Mount(mux, g, rt, ruleRoutes)
	httpapi.Mount(mux, g, rt, locationRoutes)
	httpapi.Mount(mux, g, rt, accountRoutes)
	return httpapi.AccessLog(rt.log, "content", mux)
}
