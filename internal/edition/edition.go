// Package edition is the one default-version rule: the version a reader of a
// language opens by default is the first live version by position serving
// that language, else the first live version (contentkit-ui defaultVersion).
// Cards, detail, covers and sitemaps all pick it this way.
package edition

import "fmt"

// Order is the rule as ORDER BY terms over the content_facets row aliased f,
// language an SQL text expression: live first, then serving language, then
// position and id. A content without live versions falls to its first.
func Order(f, language string) string {
	return fmt.Sprintf(`(%[3]s AND NOT %[1]s.deleted) DESC, (%[2]s = ANY(%[1]s.languages)) DESC, %[1]s.position, %[1]s.version_id`,
		f, language, Open(f, "now()"))
}

// Open is the SQL test that the content_facets row aliased f is open to its
// audience at the timestamptz expression at: released, from live_from or
// since an unknown time when that is null. Deletion is the caller's to test.
func Open(f, at string) string {
	return fmt.Sprintf(`(%[1]s.released AND (%[1]s.live_from IS NULL OR %[1]s.live_from <= %[2]s))`, f, at)
}
