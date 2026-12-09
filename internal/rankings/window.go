package rankings

import (
	"fmt"
	"regexp"
	"strings"
)

// DefaultWindow is the ranking window/key used by popular listings when none
// is specified.
const DefaultWindow = "week"

const maxKeyLen = 128

var validKeyRE = regexp.MustCompile(`^[a-zA-Z0-9._:-]+$`)

// ValidKey validates a ranking snapshot key or popular window parameter.
func ValidKey(raw string) (string, error) {
	key := strings.TrimSpace(raw)
	if key == "" || len(key) > maxKeyLen || !validKeyRE.MatchString(key) {
		return "", fmt.Errorf("%w: ranking key must be 1-%d characters matching [a-zA-Z0-9._:-]", ErrInvalid, maxKeyLen)
	}
	return key, nil
}

// ParseWindow validates a popular listing's window/key parameter, defaulting
// empty to DefaultWindow.
func ParseWindow(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return DefaultWindow, nil
	}
	return ValidKey(raw)
}
