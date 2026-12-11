package contentkit

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	riverhelpers "github.com/open-rails/helpers/river"

	"github.com/open-rails/contentkit/entities"
	"github.com/open-rails/contentkit/internal/media/workqueue"
	"github.com/open-rails/contentkit/internal/migrations"
)

// ErrMigrationsRequired means a read-only startup check found storage that the
// host's explicit migration command must prepare before serving this version.
var ErrMigrationsRequired = errors.New("contentkit: database migrations required")

// configureStorage resolves only deployment identity and storage names. It is
// shared by runtime startup and explicit migration commands; it needs no auth,
// object store, billing client or content-model runtime.
func (e *Engine) configureStorage() error {
	resolved, scope, err := e.cfg.withScope()
	if err != nil {
		return err
	}
	resolved, err = resolved.withAccounts()
	if err != nil {
		return err
	}
	e.cfg, e.scope = resolved, scope
	c := &e.cfg
	e.schema = strings.TrimSpace(c.Database.Schema)
	if e.schema == "" {
		e.schema = DefaultSchema
	}
	e.riverSchema = strings.TrimSpace(c.Database.RiverSchema)
	if e.riverSchema == "" {
		e.riverSchema = e.schema + "_river"
	}
	for _, schema := range []string{e.schema, e.riverSchema} {
		if !schemaRE.MatchString(schema) || len(schema) > 63 {
			return fmt.Errorf("contentkit: schema %q is not a lower-case identifier", schema)
		}
	}
	if n := c.Accounts; n != nil {
		if !schemaRE.MatchString(n.Schema) || len(n.Schema) > 63 {
			return errors.New("contentkit: accounts require a valid schema")
		}
	}
	if c.Media != nil {
		media := *c.Media
		c.Media = &media
		if media.WorkerSchema == "" {
			media.WorkerSchema = e.schema + "_media_worker"
		}
		if err := workqueue.ValidSchema(media.WorkerSchema); err != nil {
			return err
		}
	}
	return e.schemas().distinct()
}

// Schemas are the PostgreSQL schemas an engine owns. Catalog and Accounts
// hold tables; River, MediaWorker and AccountWorker are River queues, each
// elected and worked on its own. An unconfigured queue is "".
type Schemas struct {
	Catalog, River, Accounts, MediaWorker, AccountWorker string
}

// Schemas resolves c's schema names, defaults included, refusing names that
// collide. A host sharing the database checks its own (its River schema,
// AuthKit's) against them.
func (c Config) Schemas() (Schemas, error) {
	e := Engine{cfg: c}
	if err := e.configureStorage(); err != nil {
		return Schemas{}, err
	}
	return e.schemas(), nil
}

func (e *Engine) schemas() Schemas {
	s := Schemas{Catalog: e.schema, River: e.riverSchema, Accounts: e.cfg.Accounts.Schema}
	if e.cfg.Media != nil {
		s.MediaWorker = e.cfg.Media.WorkerSchema
	}
	if a, ok := e.accountMediaStorage(); ok {
		s.AccountWorker = a.WorkerSchema
	}
	return s
}

// distinct refuses a queue schema that is another schema: queues sharing one
// share a River leader and each other's jobs. The catalog and account
// tables may share a schema.
func (s Schemas) distinct() error {
	named := []struct{ name, schema string }{{"Database.Schema", s.Catalog}, {"Accounts.Schema", s.Accounts},
		{"Database.RiverSchema", s.River}, {"Media.WorkerSchema", s.MediaWorker}, {"the account media queue", s.AccountWorker}}
	for i, q := range named[2:] {
		if q.schema == "" {
			continue
		}
		for _, other := range named[:i+2] {
			if other.schema == q.schema {
				return fmt.Errorf("contentkit: %s and %s are both schema %q", other.name, q.name, q.schema)
			}
		}
	}
	return nil
}

// MigrationOptions controls the explicit migration command. Runtime startup
// validation is unaffected and still requires every configured schema.
type MigrationOptions struct {
	// Scopes is the same app-bound provider used by Deps.Scopes. It is required
	// only when a configured fixed owner has auth_scope enabled. Migration
	// ensures those groups without changing their existing role assignments.
	Scopes entities.ScopeProvisioner
	// SkipQueues skips main River and media-worker queue migrations, matching
	// a host command's --skip-river option. Account/catalog migrations still run.
	SkipQueues bool
	explicit   bool
}

// MigratePostgres prepares all configured ContentKit PostgreSQL storage and
// records the configured scope binding. Call it from a host migration command,
// before New with Database.SkipMigrations=true. The flag never skips this
// explicit operation. Configured fixed owners and their authorization groups are
// provisioned using options.Scopes; no runtime or object-store client is started.
// The caller retains ownership of pool. The account inbox is AuthKit's, made
// by its Migrate; ContentKit neither migrates nor reads it.
func MigratePostgres(ctx context.Context, pool *pgxpool.Pool, cfg Config, options ...MigrationOptions) error {
	if ctx == nil {
		return errors.New("contentkit: migration context is required")
	}
	if pool == nil {
		return errors.New("contentkit: migration pool is required")
	}
	if len(options) > 1 {
		return errors.New("contentkit: at most one MigrationOptions value is supported")
	}
	var opt MigrationOptions
	if len(options) == 1 {
		opt = options[0]
	}
	e := &Engine{cfg: cfg, pool: pool}
	if err := e.configureStorage(); err != nil {
		return err
	}
	for _, kind := range e.cfg.Content.Kinds {
		if kind.Channel == nil || kind.Channel.Fixed == "" {
			continue
		}
		if err := e.cfg.Content.Validate(); err != nil {
			return err
		}

		if opt.Scopes == nil {
			return errors.New("contentkit: configured auth_scope owner requires MigrationOptions.Scopes")
		}
		if err := e.validateScopeBinding(opt.Scopes); err != nil {
			return err
		}
	}
	opt.explicit = true
	return e.migratePostgres(ctx, opt)
}

func (e *Engine) validateDatabase(ctx context.Context) error {
	required := migrationValidationError
	db := stdlib.OpenDBFromPool(e.pool)
	defer db.Close()
	if err := migrations.ValidatePostgres(ctx, db, e.schema, e.log); err != nil {
		return required(err)
	}
	accountSchema, _ := e.accountStorage()
	if err := migrations.ValidateAccounts(ctx, db, accountSchema, e.log); err != nil {
		return required(err)
	}
	if err := riverhelpers.ValidateMigrations(ctx, e.pool, riverhelpers.MigrationOptions{Schema: e.riverSchema, Logger: e.log}); err != nil {
		return required(err)
	}
	if account, ok := e.accountMediaStorage(); ok {
		if err := workqueue.Validate(ctx, e.pool, account.WorkerSchema, e.log); err != nil {
			return required(err)
		}
	}
	if m := e.cfg.Media; m != nil {
		if err := workqueue.Validate(ctx, e.pool, m.WorkerSchema, e.log); err != nil {
			return required(err)
		}
	}
	if err := e.avatarPlacement(ctx, false); err != nil {
		if errors.Is(err, ErrAvatarPlacement) {
			return err
		}
		return required(err)
	}
	if err := e.checkScope(ctx); err != nil {
		if errors.Is(err, ErrScopeConflict) {
			return err
		}
		return required(err)
	}
	return nil
}

// applyRiverMigrations applies River's schema migrations and ensures the
// partial schedule-due index exists so River's 5s JobScheduler loop does not
// sequentially scan river_job while delayed GC jobs sit scheduled.
func applyRiverMigrations(ctx context.Context, pool *pgxpool.Pool, schema string, log *slog.Logger) error {
	if err := riverhelpers.ApplyMigrations(ctx, pool, riverhelpers.MigrationOptions{Schema: schema, Logger: log}); err != nil {
		return err
	}
	_, err := pool.Exec(ctx, `CREATE INDEX IF NOT EXISTS river_job_schedule_due_idx ON `+
		pgx.Identifier{schema, "river_job"}.Sanitize()+
		` (scheduled_at, priority, id) WHERE state IN ('retryable', 'scheduled')`)
	return err
}

// Connectivity, cancellation, resource pressure and server shutdown are retryable
// validation failures; they are not evidence that migrations are missing. A
// diverged migration history is not fixed by migrating either.
func migrationValidationError(err error) error {
	if errors.Is(err, migrations.ErrHistoryDiverged) {
		return err
	}
	var network net.Error
	var connect *pgconn.ConnectError
	var pg *pgconn.PgError
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.As(err, &network) || errors.As(err, &connect) || errors.As(err, &pg) && (strings.HasPrefix(pg.Code, "08") || strings.HasPrefix(pg.Code, "53") || strings.HasPrefix(pg.Code, "57")) {
		return fmt.Errorf("contentkit: validate database migrations: %w", err)
	}
	return fmt.Errorf("%w; run the host migration command (contentkit.MigratePostgres): %w", ErrMigrationsRequired, err)
}
