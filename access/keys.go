package access

import (
	"errors"
	"fmt"
	"strings"

	"github.com/open-rails/contentkit/contentref"
)

// KeyKind says what an entitlement key grants.
type KeyKind uint8

const (
	KeyVersion KeyKind = iota + 1 // <tenant>:content:<version id>: one version
	KeyChannel                    // <tenant>:group:<id>: a channel membership named by an explicit rule
	KeyTier                       // <tier>: a tier from config, such as premium
)

const (
	contentNamespace = "content"
)

const (
	// Existing billing products and purchases retain this opaque namespace.
	channelNamespace = "group"
)

const (
	maxTenant = 64
)

const (
	// MaxKeyBytes bounds a key: <tenant>:content:<version id>.
	MaxKeyBytes = maxTenant + len(":content:") + 36
)

// ErrNotContentKey is a string outside the key grammar.
var ErrNotContentKey = errors.New("access: not a content key")

// Key is an entitlement key ContentKit gives meaning to. OpenRails stores keys
// opaquely; construct them here, never by hand. The zero Key is invalid.
type Key struct {
	kind   KeyKind
	tenant string
	id     string // the version, channel or tier
}

// VersionKey is the key of one version, named by its own id alone.
func VersionKey(tenant, version string) (Key, error) { return makeKey(KeyVersion, tenant, version) }

// ChannelKey is the key of channel id.
func ChannelKey(tenant, id string) (Key, error) { return makeKey(KeyChannel, tenant, id) }

// TierKey is a tier's key, its bare name: ^[a-z][a-z0-9_-]{0,62}$.
func TierKey(name string) (Key, error) {
	if !ValidTier(name) {
		return Key{}, fmt.Errorf("%w: tier %q must match [a-z][a-z0-9_-]{0,62}", ErrNotContentKey, name)
	}
	return Key{kind: KeyTier, id: name}, nil
}

// ContentPrefix is the keyspace of a tenant's version keys.
func ContentPrefix(tenant string) string { return tenant + ":" + contentNamespace + ":" }

// ChannelPrefix is the keyspace of a tenant's channel keys.
func ChannelPrefix(tenant string) string { return tenant + ":" + channelNamespace + ":" }

// ParseKey parses a key string. Anything outside the grammar is
// ErrNotContentKey, a bare string that is not a valid tier name included.
func ParseKey(s string) (Key, error) {
	if len(s) > MaxKeyBytes {
		return Key{}, fmt.Errorf("%w: longer than %d bytes", ErrNotContentKey, MaxKeyBytes)
	}
	tenant, rest, ok := strings.Cut(s, ":")
	if !ok {
		return TierKey(s)
	}
	ns, id, ok := strings.Cut(rest, ":")
	switch {
	case !ok:
		return Key{}, fmt.Errorf("%w: %q", ErrNotContentKey, s)
	case ns == channelNamespace:
		return ChannelKey(tenant, id)
	case ns != contentNamespace:
		return Key{}, fmt.Errorf("%w: namespace %q", ErrNotContentKey, ns)
	}
	return VersionKey(tenant, id)
}

// Kind returns what the key grants; 0 for the zero Key.
func (k Key) Kind() KeyKind { return k.kind }

// Tenant is the tenant of a version or channel key.
func (k Key) Tenant() string { return k.tenant }

// Version is the version id of a version key.
func (k Key) Version() string {
	if k.kind == KeyVersion {
		return k.id
	}
	return ""
}

// Channel is the channel id of a channel key.
func (k Key) Channel() string {
	if k.kind == KeyChannel {
		return k.id
	}
	return ""
}

// Tier is the name of a tier key.
func (k Key) Tier() string {
	if k.kind == KeyTier {
		return k.id
	}
	return ""
}

// String is the key as OpenRails stores it; "" for the zero Key.
func (k Key) String() string {
	switch k.kind {
	case KeyVersion:
		return ContentPrefix(k.tenant) + k.id
	case KeyChannel:
		return ChannelPrefix(k.tenant) + k.id
	case KeyTier:
		return k.id
	}
	return ""
}

// MarshalText refuses the zero Key.
func (k Key) MarshalText() ([]byte, error) {
	if k.kind == 0 {
		return nil, fmt.Errorf("%w: zero Key", ErrNotContentKey)
	}
	return []byte(k.String()), nil
}

// UnmarshalText parses with ParseKey.
func (k *Key) UnmarshalText(b []byte) error {
	parsed, err := ParseKey(string(b))
	if err != nil {
		return err
	}
	*k = parsed
	return nil
}

func makeKey(kind KeyKind, tenant, id string) (Key, error) {
	if !ValidTenant(tenant) {
		return Key{}, fmt.Errorf("%w: tenant %q must match [a-z0-9_-]{1,64}", ErrNotContentKey, tenant)
	}
	if err := contentref.ValidateID(id); err != nil {
		return Key{}, fmt.Errorf("%w: %w", ErrNotContentKey, err)
	}
	return Key{kind: kind, tenant: tenant, id: id}, nil
}

// ValidTenant reports a tenant id usable in keys: [a-z0-9_-]{1,64}.
func ValidTenant(s string) bool {
	if s == "" || len(s) > maxTenant {
		return false
	}
	for i := 0; i < len(s); i++ {
		if c := s[i]; !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

// ValidTier reports a tier name usable in keys: [a-z][a-z0-9_-]{0,62}.
func ValidTier(s string) bool {
	return len(s) <= 63 && s != "" && s[0] >= 'a' && s[0] <= 'z' && ValidTenant(s)
}
