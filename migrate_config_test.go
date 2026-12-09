package contentkit

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/open-rails/contentkit/kinds"
)

func TestMigrationConfigValidationErrors(t *testing.T) {
	dummyPool := new(pgxpool.Pool)
	longSchema := strings.Repeat("a", 64)
	longPrefix := strings.Repeat("a", 58) // + "_river" = 64 chars

	validScope := &Scope{
		TenantID: NewTenantID(),
		AppID:    NewAppID(),
	}

	t.Run("nil context", func(t *testing.T) {
		var nilCtx context.Context
		if err := MigratePostgresWithConfig(nilCtx, MigrationConfig{Pool: dummyPool}); err == nil {
			t.Fatal("MigratePostgresWithConfig(nil ctx) expected error")
		}
		if err := ValidatePostgresWithConfig(nilCtx, MigrationConfig{Pool: dummyPool}); err == nil {
			t.Fatal("ValidatePostgresWithConfig(nil ctx) expected error")
		}
	})

	cases := []struct {
		name    string
		cfg     MigrationConfig
		wantSub string
	}{
		{
			name:    "nil pool",
			cfg:     MigrationConfig{Schema: "contentkit"},
			wantSub: "migration pool is required",
		},
		{
			name:    "invalid catalog schema uppercase",
			cfg:     MigrationConfig{Pool: dummyPool, Schema: "ContentKit"},
			wantSub: "not a lower-case identifier",
		},
		{
			name:    "invalid catalog schema punctuation",
			cfg:     MigrationConfig{Pool: dummyPool, Schema: "bad-schema;drop"},
			wantSub: "not a lower-case identifier",
		},
		{
			name:    "catalog schema too long",
			cfg:     MigrationConfig{Pool: dummyPool, Schema: longSchema},
			wantSub: "not a lower-case identifier",
		},
		{
			name:    "derived river schema too long",
			cfg:     MigrationConfig{Pool: dummyPool, Schema: longPrefix},
			wantSub: "not a lower-case identifier",
		},
		{
			name:    "invalid account schema",
			cfg:     MigrationConfig{Pool: dummyPool, AccountSchema: "123_accounts"},
			wantSub: "account schema",
		},
		{
			name:    "invalid river schema",
			cfg:     MigrationConfig{Pool: dummyPool, RiverSchema: "River-Queue"},
			wantSub: "river schema",
		},
		{
			name:    "invalid media worker schema",
			cfg:     MigrationConfig{Pool: dummyPool, MediaWorkerSchema: "Bad-Worker"},
			wantSub: "schema",
		},
		{
			name: "colliding catalog and river schemas",
			cfg: MigrationConfig{
				Pool:        dummyPool,
				Schema:      "app_ck",
				RiverSchema: "app_ck",
			},
			wantSub: "both schema",
		},
		{
			name: "colliding river and media worker schemas",
			cfg: MigrationConfig{
				Pool:              dummyPool,
				Schema:            "app_ck",
				RiverSchema:       "app_ck_jobs",
				MediaWorkerSchema: "app_ck_jobs",
			},
			wantSub: "both schema",
		},
		{
			name: "avatars without scope",
			cfg: MigrationConfig{
				Pool:              dummyPool,
				MediaWorkerSchema: "app_ck_media",
				Avatars:           &AvatarsConfig{},
			},
			wantSub: "Avatars requires Scope",
		},
		{
			name: "avatars with scope but without media worker schema",
			cfg: MigrationConfig{
				Pool:    dummyPool,
				Scope:   validScope,
				Avatars: &AvatarsConfig{},
			},
			wantSub: "Avatars requires MediaWorkerSchema",
		},
		{
			name: "zero scope rejected",
			cfg: MigrationConfig{
				Pool:  dummyPool,
				Scope: &Scope{},
			},
			wantSub: "nonzero TenantID and AppID",
		},
		{
			name: "fixed channel owner without scope",
			cfg: MigrationConfig{
				Pool: dummyPool,
				Content: kinds.Config{
					Kinds: map[string]kinds.Kind{
						"post": {Channel: &kinds.ChannelPolicy{Fixed: "blog"}},
					},
				},
			},
			wantSub: "fixed channel owners require Scope",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := MigratePostgresWithConfig(context.Background(), tc.cfg)
			if err == nil {
				t.Fatalf("MigratePostgresWithConfig() expected error containing %q, got nil", tc.wantSub)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("MigratePostgresWithConfig() error = %q, want substring %q", err.Error(), tc.wantSub)
			}

			verr := ValidatePostgresWithConfig(context.Background(), tc.cfg)
			if verr == nil {
				t.Fatalf("ValidatePostgresWithConfig() expected error containing %q, got nil", tc.wantSub)
			}
			if !strings.Contains(verr.Error(), tc.wantSub) {
				t.Fatalf("ValidatePostgresWithConfig() error = %q, want substring %q", verr.Error(), tc.wantSub)
			}
		})
	}
}

func TestMigrationConfigResolveDefaults(t *testing.T) {
	dummyPool := new(pgxpool.Pool)

	t.Run("minimal defaults without scope", func(t *testing.T) {
		res, err := (MigrationConfig{Pool: dummyPool}).resolve(true)
		if err != nil {
			t.Fatalf("resolve() unexpected error: %v", err)
		}
		if res.schema != DefaultSchema {
			t.Fatalf("schema = %q, want %q", res.schema, DefaultSchema)
		}
		if res.riverSchema != DefaultSchema+"_river" {
			t.Fatalf("riverSchema = %q, want %q", res.riverSchema, DefaultSchema+"_river")
		}
		if res.accountSchema != defaultAccountSchema {
			t.Fatalf("accountSchema = %q, want %q", res.accountSchema, defaultAccountSchema)
		}
		if res.engine != nil {
			t.Fatal("expected nil engine when Scope is nil")
		}
	})

	t.Run("scoped config resolves engine storage", func(t *testing.T) {
		scope := &Scope{TenantID: NewTenantID(), AppID: NewAppID()}
		res, err := (MigrationConfig{
			Pool:              dummyPool,
			Scope:             scope,
			Schema:            "site_ck",
			AccountSchema:     "site_accounts",
			MediaWorkerSchema: "site_media_worker",
			Avatars:           &AvatarsConfig{},
		}).resolve(true)
		if err != nil {
			t.Fatalf("resolve() unexpected error: %v", err)
		}
		if res.engine == nil {
			t.Fatal("expected non-nil engine when Scope is set")
		}
		if res.schema != "site_ck" || res.riverSchema != "site_ck_river" || res.accountSchema != "site_accounts" {
			t.Fatalf("unexpected resolved schemas: %+v", res)
		}
	})
}
