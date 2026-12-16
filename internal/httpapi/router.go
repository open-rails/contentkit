package httpapi

import (
	"net/http"
	"strings"
)

// Router is a startup-compiled matcher over the registered route catalog.
// Lookup resolves (method, path) to the module handler (already StripPrefix-wrapped)
// and matched Spec in a single zero-allocation traversal.
type Router struct {
	root routeNode
}

type routeNode struct {
	literals map[string]*routeNode
	param    *routeNode
	wildcard *routeLeaf
	leaf     *routeLeaf
}

type routeLeaf struct {
	byMethod    map[string]compiledRoute
	fallback    compiledRoute
	hasFallback bool
}

type compiledRoute struct {
	spec    Spec
	handler http.Handler
}

// NewRouter compiles every registered catalog route once against the mounted
// modules under prefix. Routes whose module is absent from modules still occupy
// their literal path in the tree with a nil handler so they resolve to 404
// without falling through to a less-specific wildcard.
func NewRouter(prefix string, modules map[Module]http.Handler) *Router {
	strip := make(map[Module]http.Handler, len(modules))
	for m, h := range modules {
		if h != nil {
			strip[m] = http.StripPrefix(prefix+m.Prefix(), h)
		}
	}
	r := &Router{}
	for _, m := range Modules {
		h := strip[m]
		for _, s := range registered[m] {
			r.insert(s, h)
		}
	}
	return r
}

func (r *Router) insert(s Spec, h http.Handler) {
	trimmed := strings.Trim(s.FullPath(), "/")
	if trimmed == "" {
		return
	}
	cur := &r.root
	rest := trimmed
	for {
		seg, next, hasSlash := strings.Cut(rest, "/")
		if strings.HasSuffix(seg, "...}") {
			if cur.wildcard == nil {
				cur.wildcard = &routeLeaf{byMethod: map[string]compiledRoute{}}
			}
			cur.wildcard.add(s, h)
			return
		}
		if strings.HasPrefix(seg, "{") {
			if cur.param == nil {
				cur.param = &routeNode{}
			}
			cur = cur.param
		} else {
			if cur.literals == nil {
				cur.literals = map[string]*routeNode{}
			}
			child := cur.literals[seg]
			if child == nil {
				child = &routeNode{}
				cur.literals[seg] = child
			}
			cur = child
		}
		if !hasSlash {
			if cur.leaf == nil {
				cur.leaf = &routeLeaf{byMethod: map[string]compiledRoute{}}
			}
			cur.leaf.add(s, h)
			return
		}
		rest = next
	}
}

func (l *routeLeaf) add(s Spec, h http.Handler) {
	cr := compiledRoute{spec: s, handler: h}
	l.byMethod[s.Method] = cr
	if !l.hasFallback {
		l.fallback = cr
		l.hasFallback = true
	}
}

func (l *routeLeaf) matchMethod(method string) (compiledRoute, bool) {
	if cr, ok := l.byMethod[method]; ok {
		return cr, true
	}
	if method == http.MethodHead {
		if cr, ok := l.byMethod[GET]; ok {
			return cr, true
		}
	}
	return compiledRoute{}, false
}

// Lookup resolves method and prefix-stripped path.
// On an exact route match it returns (handler, spec, true) — handler may be nil
// if that module is not mounted.
// When the path matches a route for a different HTTP method, it returns that
// module's handler with matched=false so the module's router answers 405.
func (r *Router) Lookup(method, path string) (http.Handler, Spec, bool) {
	trimmed := strings.Trim(path, "/")
	if trimmed == "" {
		return nil, Spec{}, false
	}
	if cr, ok := matchNode(&r.root, trimmed, method, true); ok {
		return cr.handler, cr.spec, true
	}
	if cr, ok := matchNode(&r.root, trimmed, "", false); ok {
		return cr.handler, Spec{}, false
	}
	return nil, Spec{}, false
}

func matchNode(n *routeNode, rest, method string, requireMethod bool) (compiledRoute, bool) {
	seg, next, hasSlash := strings.Cut(rest, "/")
	if !hasSlash {
		if child := n.literals[seg]; child != nil && child.leaf != nil {
			if cr, ok := matchLeaf(child.leaf, method, requireMethod); ok {
				return cr, true
			}
		}
		if n.param != nil && n.param.leaf != nil {
			if cr, ok := matchLeaf(n.param.leaf, method, requireMethod); ok {
				return cr, true
			}
		}
		if n.wildcard != nil {
			if cr, ok := matchLeaf(n.wildcard, method, requireMethod); ok {
				return cr, true
			}
		}
		return compiledRoute{}, false
	}
	if child := n.literals[seg]; child != nil {
		if cr, ok := matchNode(child, next, method, requireMethod); ok {
			return cr, true
		}
	}
	if n.param != nil {
		if cr, ok := matchNode(n.param, next, method, requireMethod); ok {
			return cr, true
		}
	}
	if n.wildcard != nil {
		if cr, ok := matchLeaf(n.wildcard, method, requireMethod); ok {
			return cr, true
		}
	}
	return compiledRoute{}, false
}

func matchLeaf(l *routeLeaf, method string, requireMethod bool) (compiledRoute, bool) {
	if requireMethod {
		return l.matchMethod(method)
	}
	if l.hasFallback {
		return l.fallback, true
	}
	return compiledRoute{}, false
}
