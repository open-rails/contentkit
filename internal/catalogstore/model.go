package catalogstore

import (
	"bytes"
	"context"
	"errors"
	"regexp"
	"slices"
	"strings"

	catalog "github.com/open-rails/contentkit/catalog"
	"github.com/open-rails/contentkit/internal/urlstore"
	"golang.org/x/net/html"
)

var (
	ErrInvalid = errors.New("catalog: invalid request")
)

var (
	ErrNotFound = errors.New("catalog: not found")
)

var (
	ErrForbidden = errors.New("catalog: forbidden")
)

var (
	ErrConflict = errors.New("catalog: conflict")
)

// DefaultVersion is the version a reader of language opens by default, the
// one rule cards and contentkit-ui's defaultVersion follow (internal/edition):
// the first live version serving language, else the first live one, else
// the first; vs in position order. Nil when vs is empty.
func DefaultVersion(vs []catalog.Version, language string) *catalog.Version {
	rank := func(v *catalog.Version) int {
		r := 0
		if v.Live {
			r += 2
		}
		if language != "" && slices.Contains(v.Languages, language) {
			r++
		}
		return r
	}
	var best *catalog.Version
	for i := range vs {
		if best == nil || rank(&vs[i]) > rank(best) {
			best = &vs[i]
		}
	}
	return best
}

// pickVersion is the version a viewer opens among vs: prefer (a version id or
// code, the page's ?v=) when it is undeleted and live, or the viewer edits or
// inspects it; else DefaultVersion. asked reports prefer chose it.
func pickVersion(vs []catalog.Version, language, prefer string, privileged bool) (picked *catalog.Version, asked bool) {
	if prefer != "" {
		code, _ := urlstore.ParseVersionCode(prefer)
		for i := range vs {
			v := &vs[i]
			if (v.ID == prefer || code != "" && v.Code == string(code)) && v.State != "deleted" && (v.Live || privileged) {
				return v, true
			}
		}
	}
	return DefaultVersion(vs, language), false
}

var imageRefRe = regexp.MustCompile(catalog.ImageScheme + `(i-[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})`)

// ImageRef is the body reference to an inline image name ("i-{uuid}").
func ImageRef(name string) string { return catalog.ImageScheme + name }

func imageNames(body string) []string {
	var out []string
	seen := map[string]bool{}
	for _, m := range imageRefRe.FindAllStringSubmatch(body, -1) {
		if !seen[m[1]] {
			seen[m[1]] = true
			out = append(out, m[1])
		}
	}
	return out
}

func resolveBody(body string, urls map[string]string) string {
	if len(urls) == 0 {
		return body
	}
	return imageRefRe.ReplaceAllStringFunc(body, func(ref string) string {
		if u, ok := urls[ref[len(catalog.ImageScheme):]]; ok {
			return u
		}
		return ref
	})
}

type stripTags struct{}

func (stripTags) SanitizeHTML(_ context.Context, raw string) (string, error) {
	z := html.NewTokenizer(strings.NewReader(raw))
	var b strings.Builder
	skip := 0
	for {
		switch z.Next() {
		case html.ErrorToken:
			return strings.TrimSpace(b.String()), nil
		case html.StartTagToken:
			name, _ := z.TagName()
			if skipBodyTag(name) {
				skip++
			}
		case html.EndTagToken:
			name, _ := z.TagName()
			if skipBodyTag(name) && skip > 0 {
				skip--
			}
		case html.TextToken:
			if skip == 0 {
				b.WriteString(html.EscapeString(z.Token().Data))
			}
		}
	}
}

func skipBodyTag(name []byte) bool {
	return bytes.Equal(name, []byte("script")) || bytes.Equal(name, []byte("style"))
}
