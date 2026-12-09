package contentkit

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	riverhelpers "github.com/open-rails/helpers/river"

	"github.com/open-rails/contentkit/entities"
	"github.com/open-rails/contentkit/internal/media/workqueue"
	"github.com/open-rails/contentkit/internal/migrations"
	"github.com/open-rails/contentkit/kinds"
)

const defaultAccountSchema = "contentkit_accounts"

// MigrationConfig is the focused PostgreSQL migration and schema-validation
// configuration. Hosts can migrate or validate ContentKit's PostgreSQL schemas
// without constructing a full runtime Config (delivery, interactions, media
// presets, or content filters).
type MigrationConfig struct {
	// Pool is the PostgreSQL connection pool to migrate or validate. Required.
	Pool *pgxpool.Pool
	// Scope optionally binds the deployment's tenant and app identity. When
	// set, MigratePostgresWithConfig and ValidatePostgresWithConfig also manage
	// scope bindings, outcome seeding, fixed channel owners, avatar placement,
	// and tenant account media queues. When nil, only the PostgreSQL catalog,
	// account, and configured queue schemas are migrated or validated.
	Scope *Scope
	// Schema holds ContentKit's catalog tables. Empty defaults to DefaultSchema ("contentkit").
	Schema string
	// RiverSchema holds ContentKit's River job queue tables. Empty defaults to
	// Schema + "_river".
	RiverSchema string
	// AccountSchema holds shared tenant account metadata. Empty defaults to
	// "contentkit_accounts".
	AccountSchema string
	// MediaWorkerSchema optionally names the media worker queue schema to
	// migrate or validate (e.g. Schema + "_media_worker").
	MediaWorkerSchema string
	// Avatars optionally configures tenant avatar placement and (for the
	// primary app) the tenant account media queue. Requires Scope and
	// MediaWorkerSchema.
	Avatars *AvatarsConfig
	// Content optionally supplies structural content kinds whose fixed channel
	// owners should be initialized during MigratePostgresWithConfig.
	Content kinds.Config
	// Scopes provisions fixed channel authorization groups during
	// MigratePostgresWithConfig when Content declares fixed channel owners.
	Scopes entities.ScopeProvisioner
	// SkipQueues skips River and media-worker queue migrations or validation.
	// Catalog and account migrations still run.
	SkipQueues bool
	// Logger receives migration/validation messages; nil uses slog.Default().
	Logger *slog.Logger
}

type resolvedMigrationConfig struct {
	pool              *pgxpool.Pool
	schema            string
	riverSchema       string
	accountSchema     string
	mediaWorkerSchema string
	log               *slog.Logger
	engine            *Engine
}

func (c MigrationConfig) resolve(forMigrate bool) (resolvedMigrationConfig, error) {
	if c.Pool == nil {
		return resolvedMigrationConfig{}, errors.New("contentkit: migration pool is required")
	}
	schema := strings.TrimSpace(c.Schema)
	if schema == "" {
		schema = DefaultSchema
	}
	if !schemaRE.MatchString(schema) || len(schema) > 63 {
		return resolvedMigrationConfig{}, fmt.Errorf("contentkit: schema %q is not a lower-case identifier", schema)
	}
	accountSchema := strings.TrimSpace(c.AccountSchema)
	if accountSchema == "" {
		accountSchema = defaultAccountSchema
	}
	if !schemaRE.MatchString(accountSchema) || len(accountSchema) > 63 {
		return resolvedMigrationConfig{}, fmt.Errorf("contentkit: account schema %q is not a lower-case identifier", accountSchema)
	}
	riverSchema := strings.TrimSpace(c.RiverSchema)
	if riverSchema == "" {
		riverSchema = schema + "_river"
	}
	if !schemaRE.MatchString(riverSchema) || len(riverSchema) > 63 {
		return resolvedMigrationConfig{}, fmt.Errorf("contentkit: river schema %q is not a lower-case identifier", riverSchema)
	}
	mediaWorkerSchema := strings.TrimSpace(c.MediaWorkerSchema)
	if mediaWorkerSchema != "" {
		if err := workqueue.ValidSchema(mediaWorkerSchema); err != nil {
			return resolvedMigrationConfig{}, err
		}
	}
	if err := (Schemas{
		Catalog:     schema,
		Accounts:    accountSchema,
		River:       riverSchema,
		MediaWorker: mediaWorkerSchema,
	}).distinct(); err != nil {
		return resolvedMigrationConfig{}, err
	}

	logger := c.Logger
	if logger == nil {
		logger = slog.Default()
	}

	if c.Scope == nil {
		if c.Avatars != nil {
			return resolvedMigrationConfig{}, errors.New("contentkit: MigrationConfig.Avatars requires Scope")
		}
		for _, kind := range c.Content.Kinds {
			if kind.Channel != nil && kind.Channel.Fixed != "" {
				return resolvedMigrationConfig{}, errors.New("contentkit: MigrationConfig.Content fixed channel owners require Scope")
			}
		}
		return resolvedMigrationConfig{
			pool:              c.Pool,
			schema:            schema,
			riverSchema:       riverSchema,
			accountSchema:     accountSchema,
			mediaWorkerSchema: mediaWorkerSchema,
			log:               logger,
		}, nil
	}

	if c.Avatars != nil && mediaWorkerSchema == "" {
		return resolvedMigrationConfig{}, errors.New("contentkit: MigrationConfig.Avatars requires MediaWorkerSchema")
	}

	full := Config{
		Scope: c.Scope,
		Database: DatabaseConfig{
			Schema:      schema,
			RiverSchema: riverSchema,
		},
		Accounts: &AccountsConfig{
			Schema:  accountSchema,
			Avatars: c.Avatars,
		},
		Content: c.Content,
	}
	if mediaWorkerSchema != "" {
		full.Media = &MediaConfig{WorkerSchema: mediaWorkerSchema}
	}
	e := &Engine{cfg: full, pool: c.Pool, log: logger}
	if err := e.configureStorage(); err != nil {
		return resolvedMigrationConfig{}, err
	}
	if forMigrate {
		for _, kind := range e.cfg.Content.Kinds {
			if kind.Channel == nil || kind.Channel.Fixed == "" {
				continue
			}
			if err := e.cfg.Content.Validate(); err != nil {
				return resolvedMigrationConfig{}, err
			}
			if c.Scopes == nil {
				return resolvedMigrationConfig{}, errors.New("contentkit: configured auth_scope owner requires MigrationConfig.Scopes")
			}
			if err := e.validateScopeBinding(c.Scopes); err != nil {
				return resolvedMigrationConfig{}, err
			}
		}
	}

	return resolvedMigrationConfig{
		pool:              c.Pool,
		schema:            e.schema,
		riverSchema:       e.riverSchema,
		accountSchema:     e.cfg.Accounts.Schema,
		mediaWorkerSchema: mediaWorkerSchema,
		log:               logger,
		engine:            e,
	}, nil
}

// MigratePostgresWithConfig applies ContentKit's PostgreSQL migrations using
// the focused MigrationConfig instead of a full runtime Config.
func MigratePostgresWithConfig(ctx context.Context, cfg MigrationConfig) error {
	if ctx == nil {
		return errors.New("contentkit: migration context is required")
	}
	resolved, err := cfg.resolve(true)
	if err != nil {
		return err
	}
	if resolved.engine != nil {
		return resolved.engine.migratePostgres(ctx, MigrationOptions{
			Scopes:     cfg.Scopes,
			SkipQueues: cfg.SkipQueues,
			explicit:   true,
		})
	}

	db := stdlib.OpenDBFromPool(resolved.pool)
	defer db.Close()
	if err := migrations.ApplyPostgres(ctx, db, resolved.schema, resolved.log); err != nil {
		return err
	}
	if err := migrations.ApplyAccounts(ctx, db, resolved.accountSchema, resolved.log); err != nil {
		return err
	}
	if cfg.SkipQueues {
		return nil
	}
	if err := riverhelpers.ApplyMigrations(ctx, resolved.pool, riverhelpers.MigrationOptions{
		Schema: resolved.riverSchema,
		Logger: resolved.log,
	}); err != nil {
		return fmt.Errorf("contentkit: River migrations: %w", err)
	}
	if resolved.mediaWorkerSchema != "" {
		if err := workqueue.Migrate(ctx, resolved.pool, resolved.mediaWorkerSchema, resolved.log); err != nil {
			return fmt.Errorf("contentkit: media worker queue migrations: %w", err)
		}
	}
	return nil
}

// ValidatePostgresWithConfig performs read-only validation of ContentKit's
// PostgreSQL schemas using the focused MigrationConfig.
func ValidatePostgresWithConfig(ctx context.Context, cfg MigrationConfig) error {
	if ctx == nil {
		return errors.New("contentkit: migration context is required")
	}
	resolved, err := cfg.resolve(false)
	if err != nil {
		return err
	}
	if resolved.engine != nil {
		if !cfg.SkipQueues {
			return resolved.engine.validateDatabase(ctx)
		}
		e := resolved.engine
		db := stdlib.OpenDBFromPool(e.pool)
		defer db.Close()
		if err := migrations.ValidatePostgres(ctx, db, e.schema, e.log); err != nil {
			return migrationValidationError(err)
		}
		accountSchema, _ := e.accountStorage()
		if err := migrations.ValidateAccounts(ctx, db, accountSchema, e.log); err != nil {
			return migrationValidationError(err)
		}
		if err := e.avatarPlacement(ctx, false); err != nil {
			if errors.Is(err, ErrAvatarPlacement) {
				return err
			}
			return migrationValidationError(err)
		}
		if err := e.checkScope(ctx); err != nil {
			if errors.Is(err, ErrScopeConflict) {
				return err
			}
			return migrationValidationError(err)
		}
		return nil
	}

	db := stdlib.OpenDBFromPool(resolved.pool)
	defer db.Close()
	if err := migrations.ValidatePostgres(ctx, db, resolved.schema, resolved.log); err != nil {
		return migrationValidationError(err)
	}
	if err := migrations.ValidateAccounts(ctx, db, resolved.accountSchema, resolved.log); err != nil {
		return migrationValidationError(err)
	}
	if cfg.SkipQueues {
		return nil
	}
	if err := riverhelpers.ValidateMigrations(ctx, resolved.pool, riverhelpers.MigrationOptions{
		Schema: resolved.riverSchema,
		Logger: resolved.log,
	}); err != nil {
		return migrationValidationError(err)
	}
	if resolved.mediaWorkerSchema != "" {
		if err := workqueue.Validate(ctx, resolved.pool, resolved.mediaWorkerSchema, resolved.log); err != nil {
			return migrationValidationError(err)
		}
	}
	return nil
}
