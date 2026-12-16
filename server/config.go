package server

import (
	"fmt"
	"strings"

	"github.com/goccy/go-yaml"

	contentkit "github.com/open-rails/contentkit"
)

// Secrets are read from the environment, never the config file: each
// variable, when set, fills its field.
var Secrets = []struct {
	Env  string
	Fill func(*Config, string)
}{
	{"CONTENTKIT_MEDIA_TOKEN_KEY", func(c *Config, v string) { media(c).Delivery.SigningKey = v }},
	{"CONTENTKIT_MEDIA_TOKEN_PREVIOUS_KEY", func(c *Config, v string) { media(c).Delivery.PreviousKey = v }},
	{"CONTENTKIT_AVATARS_KEY", func(c *Config, v string) { avatars(c).Key = v }},
	{"CONTENTKIT_S3_ACCESS_KEY_ID", func(c *Config, v string) { c.S3.AccessKeyID = v }},
	{"CONTENTKIT_S3_SECRET_ACCESS_KEY", func(c *Config, v string) { c.S3.SecretAccessKey = v }},
	{"CONTENTKIT_OPENRAILS_API_KEY", func(c *Config, v string) { c.OpenRails.APIKey = v }},
}

// retiredEnv lists removed environment variables that must fail loudly rather
// than being silently ignored.
var retiredEnv = map[string]string{
	"CONTENTKIT_CLICKHOUSE_PASSWORD": "ClickHouse behavioral telemetry was removed from ContentKit; configure it in user-intelligence instead",
}

// retiredConfigPaths lists removed YAML config keys that must fail loudly with
// an explicit refusal message.
var retiredConfigPaths = []struct {
	path   []string
	reason string
}{
	{[]string{"clickhouse"}, "ClickHouse behavioral telemetry was removed from ContentKit; configure it in user-intelligence instead"},
	{[]string{"engine", "clickhouse"}, "ClickHouse behavioral telemetry was removed from ContentKit; configure it in user-intelligence instead"},
	{[]string{"engine", "anonymous_retention"}, "anonymous behavioral tracking was removed from ContentKit; configure it in user-intelligence instead"},
	{[]string{"engine", "interactions", "feedback"}, "reaction feedback was removed from ContentKit; configure it in user-intelligence instead"},
	{[]string{"engine", "interactions", "anonymous", "reactions"}, "anonymous reactions were removed from ContentKit; anonymous behavioral signals live in user-intelligence"},
	{[]string{"engine", "interactions", "anonymous", "votes"}, "polls were removed from ContentKit; configure polls in user-intelligence instead"},
	{[]string{"engine", "interactions", "limits", "poll_vote"}, "polls were removed from ContentKit; configure polls in user-intelligence instead"},
	{[]string{"engine", "interactions", "limits", "anonymous_reaction"}, "anonymous reactions were removed from ContentKit; anonymous behavioral signals live in user-intelligence"},
	{[]string{"users_issuer"}, "users_issuer was removed; author lookup always uses authorization.issuer"},
	{[]string{"authorization", "app_group_id"}, "authorization.app_group_id was removed; the app group ID is derived from engine.scope.app_id"},
	{[]string{"authorization", "tenant_group_id"}, "authorization.tenant_group_id was removed; the tenant group ID is derived from engine.scope.tenant_id"},
}

func checkRetiredConfig(raw []byte) error {
	var doc map[string]any
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil // let yaml.Strict() report syntax/type errors
	}
	for _, r := range retiredConfigPaths {
		if hasKeyPath(doc, r.path) {
			return fmt.Errorf("server: config: retired key %q is not supported: %s", strings.Join(r.path, "."), r.reason)
		}
	}
	return nil
}

func hasKeyPath(m map[string]any, path []string) bool {
	cur := any(m)
	for _, seg := range path {
		next, ok := cur.(map[string]any)
		if !ok {
			return false
		}
		v, exists := next[seg]
		if !exists {
			return false
		}
		cur = v
	}
	return true
}

func media(c *Config) *contentkit.MediaConfig {
	if c.Engine.Media == nil {
		return &contentkit.MediaConfig{} // no media: the secret has nowhere to go
	}
	return c.Engine.Media
}

func avatars(c *Config) *contentkit.AvatarsConfig {
	if c.Engine.Accounts == nil || c.Engine.Accounts.Avatars == nil {
		return &contentkit.AvatarsConfig{} // no avatars: the secret has nowhere to go
	}
	return c.Engine.Accounts.Avatars
}

// Load reads a YAML config file, refusing retired and unknown fields, then
// fills the secrets from getenv.
func Load(raw []byte, getenv func(string) string) (Config, error) {
	if err := checkRetiredConfig(raw); err != nil {
		return Config{}, err
	}
	var c Config
	if err := yaml.UnmarshalWithOptions(raw, &c, yaml.Strict()); err != nil {
		return Config{}, fmt.Errorf("server: config: %w", err)
	}
	for env, reason := range retiredEnv {
		if getenv(env) != "" {
			return Config{}, fmt.Errorf("server: config: retired environment variable %s is set: %s", env, reason)
		}
	}
	for _, s := range Secrets {
		if v := getenv(s.Env); v != "" {
			s.Fill(&c, v)
		}
	}
	return c, nil
}
