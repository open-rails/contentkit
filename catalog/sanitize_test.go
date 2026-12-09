package catalog

import (
	"context"
	"strings"
	"testing"
)

func TestDefaultHTMLSanitizerPreservesSafeProse(t *testing.T) {
	sanitize := DefaultHTMLSanitizer()

	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "empty and whitespace",
			in:   "   \n\t  ",
			want: "",
		},
		{
			name: "headings and paragraphs",
			in:   `<h1>Title</h1><h2>Sub</h2><p>Hello <strong>bold</strong>, <b>b</b>, <em>em</em>, <i>i</i>, <u>u</u>, <s>s</s>, <del>del</del>.</p>`,
			want: `<h1>Title</h1><h2>Sub</h2><p>Hello <strong>bold</strong>, <b>b</b>, <em>em</em>, <i>i</i>, <u>u</u>, <s>s</s>, <del>del</del>.</p>`,
		},
		{
			name: "lists blockquote code hr br",
			in:   `<blockquote><p>Quote<br>line</p></blockquote><pre><code>x &lt; y &amp;&amp; y &gt; z</code></pre><hr><ul><li>One</li></ul><ol><li>Two</li></ol>`,
			want: `<blockquote><p>Quote<br>line</p></blockquote><pre><code>x &lt; y &amp;&amp; y &gt; z</code></pre><hr><ul><li>One</li></ul><ol><li>Two</li></ol>`,
		},
		{
			name: "h3 through h6",
			in:   `<h3>3</h3><h4>4</h4><h5>5</h5><h6>6</h6>`,
			want: `<h3>3</h3><h4>4</h4><h5>5</h5><h6>6</h6>`,
		},
		{
			name: "safe links",
			in:   `<a href="https://example.com/a?x=1&y=2" title="Docs">https</a> <a href="http://example.org">http</a> <a href="mailto:hi@example.com">mail</a> <a href="/relative/path">rel</a>`,
			want: `<a href="https://example.com/a?x=1&amp;y=2" title="Docs">https</a> <a href="http://example.org">http</a> <a href="mailto:hi@example.com">mail</a> <a href="/relative/path">rel</a>`,
		},
		{
			name: "safe images including contentkit inline ref",
			in:   `<img src="https://cdn.example.com/a.png" alt="Cover &amp; art" title="Art"><img src="/img/b.webp" alt="B"><img src="contentkit:i-01234567-89ab-cdef-0123-456789abcdef" alt="Inline">`,
			want: `<img src="https://cdn.example.com/a.png" alt="Cover &amp; art" title="Art"><img src="/img/b.webp" alt="B"><img src="contentkit:i-01234567-89ab-cdef-0123-456789abcdef" alt="Inline">`,
		},
		{
			name: "unwraps benign containers while escaping text",
			in:   `<div class="x"><span style="color:red">1 &lt; 2 &amp; 3 &gt; 0</span></div>`,
			want: `1 &lt; 2 &amp; 3 &gt; 0`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := sanitize(tc.in); got != tc.want {
				t.Fatalf("SanitizeHTML() =\n  %q\nwant:\n  %q", got, tc.want)
			}
		})
	}
}

func TestSanitizeHTMLStripsActiveContentAndUnsafeURLs(t *testing.T) {
	cases := []struct {
		name      string
		in        string
		want      string
		forbidSub []string
	}{
		{
			name:      "script tag and body removed",
			in:        `<p>Hello</p><script>alert("xss")</script><p>World</p>`,
			want:      `<p>Hello</p><p>World</p>`,
			forbidSub: []string{"script", "alert"},
		},
		{
			name:      "style tag and body removed",
			in:        `<style>body { background: url(javascript:alert(1)); }</style><p>Safe</p>`,
			want:      `<p>Safe</p>`,
			forbidSub: []string{"style", "background", "javascript"},
		},
		{
			name:      "iframe object embed removed",
			in:        `<iframe src="https://evil.example">fallback</iframe><object data="x"></object><embed src="y"><p>ok</p>`,
			want:      `<p>ok</p>`,
			forbidSub: []string{"iframe", "object", "embed", "fallback"},
		},
		{
			name:      "svg with onload and nested script removed",
			in:        `<svg onload="alert(1)"><script>alert(2)</script><circle r="10"/></svg><p>clean</p>`,
			want:      `<p>clean</p>`,
			forbidSub: []string{"svg", "onload", "alert", "circle"},
		},
		{
			name:      "javascript data vbscript hrefs stripped",
			in:        `<a href="javascript:alert(1)" onclick="alert(2)">js</a> <a href="&#106;avascript:alert(1)">ent</a> <a href="java&#x09;script:alert(1)">tab</a> <a href="data:text/html,<script>alert(1)</script>">data</a> <a href="vbscript:msgbox(1)">vb</a> <a href="//evil.com/x">proto-rel</a>`,
			want:      `<a>js</a> <a>ent</a> <a>tab</a> <a>data</a> <a>vb</a> <a>proto-rel</a>`,
			forbidSub: []string{"javascript:", "data:", "vbscript:", "onclick", "evil.com"},
		},
		{
			name:      "unsafe image src and onerror stripped",
			in:        `<img src="https://cdn.example.com/ok.png" onerror="alert(1)" onload="alert(2)" alt="ok"><img src="javascript:alert(1)" alt="bad"><img src="data:image/svg+xml,<svg onload=alert(1)>" alt="data"><img src="mailto:x@y.com" alt="mail"><img src="//evil.com/x.png" alt="proto"><img src="contentkit:not-a-uuid" alt="badref">`,
			want:      `<img src="https://cdn.example.com/ok.png" alt="ok">`,
			forbidSub: []string{"onerror", "onload", "javascript:", "data:", "mailto:", "evil.com", "not-a-uuid"},
		},
		{
			name:      "nested malformed script tag neutralized",
			in:        `<scr<script>ipt>alert(1)</script>`,
			forbidSub: []string{"<script", "</script", "<scr"},
		},
		{
			name:      "double open angle script neutralized",
			in:        `<<script>alert(1)</script>ok`,
			want:      `&lt;ok`,
			forbidSub: []string{"<script", "alert"},
		},
		{
			name:      "html comments stripped",
			in:        `<!-- <script>alert(1)</script> --><p>visible</p>`,
			want:      `<p>visible</p>`,
			forbidSub: []string{"<!--", "script", "alert"},
		},
		{
			name:      "mathml mXSS vector stripped",
			in:        `<math><mtext><img src=x onerror=alert(1)></mtext></math><p>safe</p>`,
			want:      `<p>safe</p>`,
			forbidSub: []string{"math", "mtext", "onerror", "alert"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := SanitizeHTML(tc.in)
			if tc.want != "" && got != tc.want {
				t.Fatalf("SanitizeHTML() =\n  %q\nwant:\n  %q", got, tc.want)
			}
			lower := strings.ToLower(got)
			for _, bad := range tc.forbidSub {
				if strings.Contains(lower, strings.ToLower(bad)) {
					t.Fatalf("SanitizeHTML() output %q still contains forbidden substring %q", got, bad)
				}
			}
		})
	}
}

func TestDefaultBodySanitizerImplementsInterface(t *testing.T) {
	var s HTMLSanitizer = DefaultBodySanitizer()
	got, err := s.SanitizeHTML(context.Background(), `<p>Hello <script>alert(1)</script><strong>world</strong></p>`)
	if err != nil {
		t.Fatalf("SanitizeHTML() error: %v", err)
	}
	want := `<p>Hello <strong>world</strong></p>`
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}
