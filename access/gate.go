package access

// Item is one independently accessible version, named by its own id: the
// entitlement boundary.
type Item struct {
	Version string
	// Rule is the version's effective rule (Effective).
	Rule Rule
}
