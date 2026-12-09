package catalog

import (
	"context"
	"net/url"
	"regexp"
	"strings"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

// HTMLSanitizerFunc adapts a pure HTML sanitization function to HTMLSanitizer.
type HTMLSanitizerFunc func(raw string) string

// SanitizeHTML implements HTMLSanitizer.
func (f HTMLSanitizerFunc) SanitizeHTML(_ context.Context, raw string) (string, error) {
	if f == nil {
		return "", nil
	}
	return f(raw), nil
}

// DefaultHTMLSanitizer returns ContentKit's default safe-prose HTML sanitizer
// function. It allowlists basic prose tags and safe URL schemes while
// stripping active content, event handlers, and unsafe URLs.
func DefaultHTMLSanitizer() func(string) string {
	return SanitizeHTML
}

// DefaultBodySanitizer returns DefaultHTMLSanitizer adapted to HTMLSanitizer
// for wiring Deps.BodySanitizer.
func DefaultBodySanitizer() HTMLSanitizer {
	return HTMLSanitizerFunc(SanitizeHTML)
}

var allowedTags = map[string]bool{
	"p":          true,
	"br":         true,
	"strong":     true,
	"b":          true,
	"em":         true,
	"i":          true,
	"u":          true,
	"s":          true,
	"del":        true,
	"blockquote": true,
	"pre":        true,
	"code":       true,
	"ul":         true,
	"ol":         true,
	"li":         true,
	"h1":         true,
	"h2":         true,
	"h3":         true,
	"h4":         true,
	"h5":         true,
	"h6":         true,
	"hr":         true,
	"a":          true,
	"img":        true,
}

var voidTags = map[string]bool{
	"br":  true,
	"hr":  true,
	"img": true,
}

// dropSubtreeTags are elements whose tags AND descendant contents are removed
// completely rather than unwrapped as text.
var dropSubtreeTags = map[string]bool{
	"script":   true,
	"style":    true,
	"iframe":   true,
	"object":   true,
	"embed":    true,
	"svg":      true,
	"math":     true,
	"noscript": true,
	"template": true,
	"head":     true,
	"title":    true,
	"textarea": true,
	"xmp":      true,
	"applet":   true,
	"noframes": true,
	"noembed":  true,
	"form":     true,
	"input":    true,
	"button":   true,
	"select":   true,
	"option":   true,
	"audio":    true,
	"video":    true,
	"source":   true,
}

var inlineImageRefRE = regexp.MustCompile(`^` + regexp.QuoteMeta(ImageScheme) + `i-[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// SanitizeHTML parses raw as an HTML5 body fragment and re-emits only
// allowlisted prose tags, validated URLs, safe alt/title attributes, and
// HTML-escaped text nodes.
func SanitizeHTML(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	bodyCtx := &html.Node{
		Type:     html.ElementNode,
		DataAtom: atom.Body,
		Data:     "body",
	}
	nodes, err := html.ParseFragment(strings.NewReader(raw), bodyCtx)
	if err != nil {
		// Fail closed if the parser ever refuses input.
		return html.EscapeString(strings.TrimSpace(raw))
	}
	var b strings.Builder
	for _, n := range nodes {
		renderSanitizedNode(&b, n)
	}
	return strings.TrimSpace(b.String())
}

func renderSanitizedNode(b *strings.Builder, n *html.Node) {
	switch n.Type {
	case html.TextNode:
		b.WriteString(html.EscapeString(n.Data))
	case html.ElementNode:
		// Drop all foreign-namespace elements (SVG, MathML) and their subtrees.
		if n.Namespace != "" {
			return
		}
		tag := strings.ToLower(n.Data)
		if dropSubtreeTags[tag] {
			return
		}
		if !allowedTags[tag] {
			// Unwrap unknown non-active container tags (e.g. div, span) so safe
			// inner prose survives while the tag itself is removed.
			for c := n.FirstChild; c != nil; c = c.NextSibling {
				renderSanitizedNode(b, c)
			}
			return
		}
		attrs, ok := sanitizeAttributes(tag, n.Attr)
		if !ok {
			return
		}
		b.WriteByte('<')
		b.WriteString(tag)
		for _, a := range attrs {
			b.WriteByte(' ')
			b.WriteString(a.Key)
			b.WriteString(`="`)
			b.WriteString(html.EscapeString(a.Val))
			b.WriteByte('"')
		}
		b.WriteByte('>')
		if voidTags[tag] {
			return
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			renderSanitizedNode(b, c)
		}
		b.WriteString("</")
		b.WriteString(tag)
		b.WriteByte('>')
	}
}

func sanitizeAttributes(tag string, rawAttrs []html.Attribute) ([]html.Attribute, bool) {
	var out []html.Attribute
	seen := make(map[string]bool, len(rawAttrs))
	hasValidSrc := false

	for _, a := range rawAttrs {
		if a.Namespace != "" {
			continue
		}
		key := strings.ToLower(a.Key)
		if key == "" || strings.HasPrefix(key, "on") || seen[key] {
			continue
		}
		switch tag {
		case "a":
			switch key {
			case "href":
				if cleaned, ok := sanitizeLinkURL(a.Val); ok {
					seen[key] = true
					out = append(out, html.Attribute{Key: key, Val: cleaned})
				}
			case "title":
				seen[key] = true
				out = append(out, html.Attribute{Key: key, Val: a.Val})
			}
		case "img":
			switch key {
			case "src":
				if cleaned, ok := sanitizeImageURL(a.Val); ok {
					seen[key] = true
					hasValidSrc = true
					out = append(out, html.Attribute{Key: key, Val: cleaned})
				}
			case "alt", "title":
				seen[key] = true
				out = append(out, html.Attribute{Key: key, Val: a.Val})
			}
		default:
			if key == "title" {
				seen[key] = true
				out = append(out, html.Attribute{Key: key, Val: a.Val})
			}
		}
	}

	// Drop <img> tags without a valid safe src rather than emitting broken markup.
	if tag == "img" && !hasValidSrc {
		return nil, false
	}
	return out, true
}

func hasASCIIControl(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

func isSafeRelativePath(s string) bool {
	return strings.HasPrefix(s, "/") && !strings.HasPrefix(s, "//") && !strings.HasPrefix(s, `/\`)
}

func sanitizeLinkURL(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" || hasASCIIControl(s) {
		return "", false
	}
	if isSafeRelativePath(s) {
		return s, true
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", false
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
		if u.Host == "" {
			return "", false
		}
		return s, true
	case "mailto":
		if u.Opaque == "" && u.Path == "" {
			return "", false
		}
		return s, true
	default:
		return "", false
	}
}

func sanitizeImageURL(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" || hasASCIIControl(s) {
		return "", false
	}
	if inlineImageRefRE.MatchString(s) {
		return s, true
	}
	if isSafeRelativePath(s) {
		return s, true
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", false
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
		if u.Host == "" {
			return "", false
		}
		return s, true
	default:
		return "", false
	}
}
