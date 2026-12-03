package kinds

import (
	"fmt"
	"github.com/goccy/go-yaml"
)

// UnmarshalYAML keeps the shared policy strict even inside permissively decoded
// app configuration. Retired per-content-kind domain blocks are rejected.
func (c *Config) UnmarshalYAML(data []byte) error {
	type plain Config
	var next plain
	if err := yaml.UnmarshalWithOptions(data, &next, yaml.Strict()); err != nil {
		return fmt.Errorf("%w: YAML: %w", ErrInvalid, err)
	}
	*c = Config(next)
	return nil
}

// DecodeContentFilters reads an isolated YAML or JSON policy block. Hosts can
// pass their root config's content_filters section directly without copying
// the policy model or weakening its strict unknown-field validation.
func DecodeContentFilters(data []byte) (ContentFilters, error) {
	var policy ContentFilters
	if err := yaml.Unmarshal(data, &policy); err != nil {
		return ContentFilters{}, err
	}
	return policy, nil
}

// UnmarshalYAML remains strict when an app uses a permissive outer decoder.
func (c *ContentFilters) UnmarshalYAML(data []byte) error {
	type plain ContentFilters
	var next plain
	if err := yaml.UnmarshalWithOptions(data, &next, yaml.Strict()); err != nil {
		return fmt.Errorf("%w: content_filters YAML: %w", ErrInvalid, err)
	}
	policy := ContentFilters(next)
	if err := policy.validateDomains(); err != nil {
		return err
	}
	*c = policy
	return nil
}

// UnmarshalYAML keeps flat entity references strict even when decoded alone.
func (f *ContentFilter) UnmarshalYAML(data []byte) error {
	type plain ContentFilter
	var next plain
	if err := yaml.UnmarshalWithOptions(data, &next, yaml.Strict()); err != nil {
		return fmt.Errorf("%w: content filter YAML: %w", ErrInvalid, err)
	}
	*f = ContentFilter(next)
	return nil
}

// retiredEntityKindKeys are removed entity kind keys and what replaced them.
var retiredEntityKindKeys = map[string]string{"version_level": "use membership_scopes: [version]"}

// UnmarshalYAML refuses a removed key by name, under this package's decoder
// and a host's yaml.v3 alike; the decoder's strictness still applies.
func (k *EntityKind) UnmarshalYAML(unmarshal func(any) error) error {
	var keys map[string]any
	if err := unmarshal(&keys); err != nil {
		return err
	}
	for key, hint := range retiredEntityKindKeys {
		if _, ok := keys[key]; ok {
			return fmt.Errorf("%w: entity kind key %s was removed: %s", ErrInvalid, key, hint)
		}
	}
	type plain EntityKind
	var next plain
	if err := unmarshal(&next); err != nil {
		return err
	}
	*k = EntityKind(next)
	return nil
}
