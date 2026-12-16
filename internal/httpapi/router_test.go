package httpapi

import (
	"net/http"
	"testing"
)

func TestRouterLookupAndZeroAlloc(t *testing.T) {
	noop := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	r := &Router{}
	routes := []Spec{
		{Method: GET, Path: "/contents", Module: Discovery, Auth: Public},
		{Method: POST, Path: "/contents", Module: Contents, Auth: Editor, Perm: "root:content:write", Management: true},
		{Method: GET, Path: "/contents/{id}", Module: Contents, Auth: Public},
		{Method: GET, Path: "/comments/latest", Module: Content, Auth: Public},
		{Method: GET, Path: "/comments/{cid}/replies", Module: Content, Auth: Public},
		{Method: PATCH, Path: "/comments/{cid}", Module: Content, Auth: Editor, Perm: "root:comments:moderate", Reader: true},
		{Method: GET, Path: "/{kind}/{id}/hls/{path...}", Module: Media, Auth: Public},
		{Method: GET, Path: "/manage/{kind}", Module: Contents, Auth: Editor, Perm: "root:content:write", Management: true},
		{Method: GET, Path: "/manage/entities", Module: Entities, Auth: Staff, Perm: "root:entities:write", Management: true},
		{Method: GET, Path: "/manage/entities/{id}", Module: Entities, Auth: Staff, Perm: "root:entities:write", Management: true},
	}
	for _, s := range routes {
		r.insert(s, noop)
	}

	cases := []struct {
		method      string
		path        string
		wantMatched bool
		wantHandler bool
		wantModule  Module
		wantPath    string
	}{
		{GET, "/v1/contents", true, true, Discovery, "/contents"},
		{http.MethodHead, "/v1/contents", true, true, Discovery, "/contents"},
		{POST, "/v1/contents", true, true, Contents, "/contents"},
		{DELETE, "/v1/contents", false, true, "", ""}, // 405 routed to module
		{GET, "/v1/contents/abc", true, true, Contents, "/contents/{id}"},
		{GET, "/v1/comments/latest", true, true, Content, "/comments/latest"},
		// Backtrack from literal "latest" into param "{cid}" for "/replies"
		{GET, "/v1/comments/latest/replies", true, true, Content, "/comments/{cid}/replies"},
		{PATCH, "/v1/comments/123", true, true, Content, "/comments/{cid}"},
		{GET, "/v1/media/article/1/hls/master.m3u8", true, true, Media, "/{kind}/{id}/hls/{path...}"},
		{GET, "/v1/media/article/1/hls/a/b/seg.m3u8", true, true, Media, "/{kind}/{id}/hls/{path...}"},
		{GET, "/v1/media/article/1/hls", false, false, "", ""},
		// Literal "entities" beats param "{kind}"
		{GET, "/v1/manage/entities", true, true, Entities, "/manage/entities"},
		{GET, "/v1/manage/article", true, true, Contents, "/manage/{kind}"},
		{GET, "/v1/manage/entities/e1", true, true, Entities, "/manage/entities/{id}"},
		{GET, "/v1/nowhere", false, false, "", ""},
		{GET, "/", false, false, "", ""},
	}
	for _, tc := range cases {
		h, spec, matched := r.Lookup(tc.method, tc.path)
		if matched != tc.wantMatched || (h != nil) != tc.wantHandler {
			t.Fatalf("%s %s: got matched=%v handler=%v, want matched=%v handler=%v", tc.method, tc.path, matched, h != nil, tc.wantMatched, tc.wantHandler)
		}
		if matched && (spec.Module != tc.wantModule || spec.Path != tc.wantPath) {
			t.Fatalf("%s %s: got (%s %s), want (%s %s)", tc.method, tc.path, spec.Module, spec.Path, tc.wantModule, tc.wantPath)
		}
	}

	// Verify zero heap allocations per Lookup call.
	allocs := testing.AllocsPerRun(100, func() {
		h, _, matched := r.Lookup(GET, "/v1/media/article/1/hls/sub/master.m3u8")
		if !matched || h == nil {
			t.Fatal("expected match")
		}
	})
	if allocs != 0 {
		t.Fatalf("Lookup allocated %.1f times, want 0", allocs)
	}
}
