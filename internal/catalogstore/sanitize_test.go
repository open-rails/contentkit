package catalogstore

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestStripTagsSanitizeHTML(t *testing.T) {
	s := stripTags{}
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{
			name: "plain text",
			raw:  "  Hello world  ",
			want: "Hello world",
		},
		{
			name: "basic tags stripped",
			raw:  "<p>Hello <b>world</b>!</p>",
			want: "Hello world!",
		},
		{
			name: "nested script tag bypass",
			raw:  "<scr<script>ipt>alert(1)</scr</script>ipt>",
			want: "ipt&gt;alert(1)ipt&gt;",
		},
		{
			name: "unclosed img tag at EOF",
			raw:  "safe <img src=x onerror=alert(1)",
			want: "safe",
		},
		{
			name: "unclosed tag only",
			raw:  "<img src=x onerror=alert(1)",
			want: "",
		},
		{
			name: "script and style bodies stripped",
			raw:  "<script>alert('xss')</script><style>body{display:none}</style><p>visible</p>",
			want: "visible",
		},
		{
			name: "comment and svg onload stripped",
			raw:  "<!-- comment --><svg/onload=alert(1)>clean",
			want: "clean",
		},
		{
			name: "entity-encoded tags stay escaped",
			raw:  "&lt;script&gt;alert(1)&lt;/script&gt;",
			want: "&lt;script&gt;alert(1)&lt;/script&gt;",
		},
		{
			name: "raw angle brackets escaped",
			raw:  "1 < 2 and 3 > 2",
			want: "1 &lt; 2 and 3 &gt; 2",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := s.SanitizeHTML(context.Background(), tc.raw)
			if err != nil {
				t.Fatalf("SanitizeHTML error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("SanitizeHTML(%q) = %q, want %q", tc.raw, got, tc.want)
			}
			if strings.ContainsAny(got, "<>") {
				t.Fatalf("SanitizeHTML(%q) left raw angle bracket in %q", tc.raw, got)
			}
		})
	}
}

func TestHandleEventsInvalidQuery(t *testing.T) {
	w := httptest.NewRecorder()
	(&Store{}).handleEvents(w, httptest.NewRequest(http.MethodGet, "/events?after=%zz", nil))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d (body: %s)", w.Code, http.StatusBadRequest, w.Body.String())
	}
}
