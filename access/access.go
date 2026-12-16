// Package access is ContentKit's access model: the Actor; the key grammar
// (<tenant>:content:<version id>, <tenant>:group:<id> and configured tiers); rules stored on content, versions and entities; the
// Gate deciding versions from one billing read per request, its listing
// Filter and SQL over content_facets; and the Billing dependency.
package access

import (
	"github.com/open-rails/authkit/auth"
)

// Actor is the caller. ContentKit's routes build it from the host's
// auth.Authenticator: the Verified's Identity, or anonymous when the request
// carries no credential.
type Actor struct {
	ID string // the subject (auth.Identity.Subject); empty when Anonymous
	// AccountID is the actor's audience account in the engine's tenant.
	// Empty for applications, anonymous callers, and cross-tenant operators
	// without an account in this tenant.
	AccountID string
	// Kind is the subject's kind: a person (auth.SubjectUser) or an
	// application (auth.SubjectApplication).
	Kind auth.SubjectKind
	// Invoker is who acts on the subject's behalf; zero when the subject acts
	// for itself.
	Invoker auth.Invoker
	// IP is the client's address: the request's RemoteAddr, or the client a
	// trusted proxy forwarded (Config.TrustedProxies). It keys an anonymous
	// actor's votes and limits, an IPv6 address by its /64.
	IP        string
	Anonymous bool
	// Verified is the request's verified credential, kept for that request
	// alone. Nil for an anonymous actor.
	Verified auth.Verified
}

// Person reports a signed-in person: a subject that is not an application.
func (a Actor) Person() bool {
	return !a.Anonymous && a.ID != "" && a.Kind != auth.SubjectApplication
}

// Member reports a person with an account in the engine's tenant.
func (a Actor) Member() bool { return a.Person() && a.AccountID != "" }

// Entitled is an optional capability of an actor's auth.Verified: the
// entitlement claims its verified token carries. The Gate answers a tier in
// kinds.Config.TokenClaims from them without a billing read, so a refund
// keeps such a tier until the token expires.
type Entitled interface {
	Entitlements() []string
}
