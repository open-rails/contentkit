package critical_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"testing"

	ck "github.com/open-rails/contentkit"
	"github.com/open-rails/contentkit/content"
)

// The latest feed reads a bounded page of comments and keeps those the reader
// may see. A page whose comments are all hidden still continues, so later
// visible comments load, and the feed ends only when none is left.
func TestLatestCommentsContinuation(t *testing.T) {
	w := newWorld(t, func(c *ck.Config) { c.Interactions.Limits.Disabled = true })
	a := w.apps[0]
	admin := a.engine.Client()
	shown, hidden := publishedArticle(t, a, "Shown thread"), publishedArticle(t, a, "Unpublished thread")
	_, token := w.person(t, 0)
	writer := a.client(token)
	// Newest first: second, three hidden, first.
	first := postComment(t, writer, shown.ID, "First visible comment")
	for i := range 3 {
		postComment(t, writer, hidden.ID, fmt.Sprintf("Hidden comment %d", i+1))
	}
	second := postComment(t, writer, shown.ID, "Second visible comment")
	_, err := admin.PostContentUnpublish(t.Context(), hidden.ID)
	must(t, err)
	awaitDuePublications(t, a)
	want := []string{second.ID, first.ID}
	reader, readerToken := w.person(t, 0)
	ids := func(page content.FeedPage) []string {
		out := []string{}
		for _, it := range page.Items {
			out = append(out, it.ID)
		}
		return out
	}

	t.Run("CK-J20-S13_a_hidden_page_continues_to_later_visible_comments", func(t *testing.T) {
		public := a.client("")
		var got [][]string
		for cursor := ""; ; {
			if len(got) > 10 {
				t.Fatalf("latest feed never ended: %v", got)
			}
			page, err := public.GetCommentsLatest(t.Context(), ck.GetCommentsLatestQuery{Limit: 2, Cursor: cursor})
			must(t, err)
			got = append(got, ids(page))
			if cursor = page.Next; cursor == "" {
				break
			}
		}
		// Pages read second and a hidden one, two hidden ones, then first.
		if want := [][]string{{second.ID}, {}, {first.ID}}; !reflect.DeepEqual(got, want) {
			t.Fatalf("latest pages %v, want %v", got, want)
		}
		// A page that reads every comment left ends the feed.
		page, err := public.GetCommentsLatest(t.Context(), ck.GetCommentsLatestQuery{Limit: 5})
		must(t, err)
		if page.Next != "" || !reflect.DeepEqual(ids(page), want) {
			t.Fatalf("exhausting page %+v, want %v and no next", page, want)
		}
		page, err = public.GetCommentsLatest(t.Context(), ck.GetCommentsLatestQuery{Limit: 4})
		must(t, err)
		if page.Next == "" || !reflect.DeepEqual(ids(page), want[:1]) {
			t.Fatalf("a page with a comment left after it %+v, want %v and a next", page, want[:1])
		}
		_, err = public.GetCommentsLatest(t.Context(), ck.GetCommentsLatestQuery{Cursor: "not-a-position"})
		requireError(t, err, 400, "invalid_request")
	})
	t.Run("CK-J20-S13_the_shipped_hook_loads_past_a_hidden_page", func(t *testing.T) {
		if _, err := os.Stat(".browser-dist/index.html"); err != nil {
			t.Fatal("build the shipped UI and critical browser harness before this selected test")
		}
		base, err := url.Parse(a.server.URL)
		must(t, err)
		mux := http.NewServeMux()
		mux.Handle("/content/", httputil.NewSingleHostReverseProxy(base))
		mux.Handle("/", http.FileServer(http.Dir(".browser-dist")))
		server := httptest.NewServer(mux)
		defer server.Close()
		fixture, err := json.Marshal(map[string]any{"url": server.URL, "alice": reader.ID, "aliceToken": readerToken, "pageSize": 2, "expected": want})
		must(t, err)
		command := exec.CommandContext(t.Context(), "node", "browser/driver.mjs", "CK-J20-S13")
		command.Env = append(os.Environ(), "CONTENTKIT_BROWSER_FIXTURE="+string(fixture))
		output, err := command.CombinedOutput()
		if err != nil {
			t.Fatalf("latest comments browser: %v\n%s", err, output)
		}
		var receipt struct{ Scenario, Status string }
		must(t, json.Unmarshal([]byte(strings.TrimSpace(string(output))), &receipt))
		if receipt.Scenario != "CK-J20-S13" || receipt.Status != "passed" {
			t.Fatalf("latest comments scenario did not execute: %s", output)
		}
	})
}
