// Package migrations owns ContentKit's PostgreSQL and ClickHouse migrations.
package migrations

import (
	"cmp"
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/open-rails/contentkit/internal/search"
	"github.com/open-rails/migratekit"
)

//go:embed postgres/*.sql clickhouse/*.sql accounts/*.sql
var files embed.FS

// Postgres installs ContentKit's tables in its own schema.
var Postgres fs.FS = mustSubFS("postgres")

// ClickHouse installs the signal-plane tables in the selected database.
var ClickHouse fs.FS = mustSubFS("clickhouse")

// Accounts installs ContentKit metadata in the shared tenant account schema.
// It is a separate lineage because apps can use different catalog schemas.
var Accounts fs.FS = mustSubFS("accounts")

func mustSubFS(dir string) fs.FS {
	sub, err := fs.Sub(files, dir)
	if err != nil {
		panic(err)
	}
	return sub
}

// ApplyPostgres applies ContentKit's catalog migrations in schema (contentkit.New calls it).
func ApplyPostgres(ctx context.Context, db *sql.DB, schema string, log *slog.Logger) error {
	steps, err := lineage(Postgres, schema)
	if err != nil {
		return fmt.Errorf("contentkit: catalog schema: %w", err)
	}
	return Apply(ctx, db, log, "contentkit", schema, steps)
}

// ApplyAccounts installs account metadata without moving inbox rows or media objects.
func ApplyAccounts(ctx context.Context, db *sql.DB, schema string, log *slog.Logger) error {
	steps, err := lineage(Accounts, schema)
	if err != nil {
		return fmt.Errorf("contentkit: account schema: %w", err)
	}
	return Apply(ctx, db, log, "contentkit-accounts", schema, steps)
}

// ValidatePostgres checks the catalog lineage without creating its schema or
// migration ledger. Runtime credentials only need read access to the ledger.
func ValidatePostgres(ctx context.Context, db *sql.DB, schema string, log *slog.Logger) error {
	steps, err := lineage(Postgres, schema)
	if err != nil {
		return err
	}
	return Validate(ctx, db, log, "contentkit", schema, steps)
}

// ValidateAccounts is the read-only counterpart of ApplyAccounts.
func ValidateAccounts(ctx context.Context, db *sql.DB, schema string, log *slog.Logger) error {
	steps, err := lineage(Accounts, schema)
	if err != nil {
		return err
	}
	return Validate(ctx, db, log, "contentkit-accounts", schema, steps)
}

func lineage(fsys fs.FS, schema string) ([]migratekit.Migration, error) {
	if _, err := search.QuoteSchema(schema); err != nil {
		return nil, err
	}
	return migratekit.Load(fsys, ".")
}

// Apply applies steps, the ledger app's migrations, in schema under
// MigrateKit's lock. Released migrations are immutable. A schema a newer
// release migrated further is left exactly as it is: nothing is applied and
// the ledger is not written.
func Apply(ctx context.Context, db *sql.DB, log *slog.Logger, app, schema string, steps []migratekit.Migration) error {
	if db == nil {
		return errors.New("contentkit: DB is required")
	}
	newer, err := history(ctx, db, app, schema, steps)
	if err != nil {
		return err
	}
	if len(newer) > 0 {
		report(ctx, log, app, schema, newer)
		return nil
	}
	if err := migratekit.NewPostgres(db, app).WithSchema(schema).WithImmutableMigrations().ApplyMigrations(ctx, steps); err != nil {
		return fmt.Errorf("contentkit: apply %s migrations in %s: %w", app, schema, err)
	}
	return nil
}

// Validate is the read-only counterpart of Apply: every step is applied, or
// the schema is a newer release's.
func Validate(ctx context.Context, db *sql.DB, log *slog.Logger, app, schema string, steps []migratekit.Migration) error {
	newer, err := history(ctx, db, app, schema, steps)
	if err != nil {
		return err
	}
	if len(newer) > 0 {
		report(ctx, log, app, schema, newer)
		return nil
	}
	return migratekit.NewPostgres(db, app).WithSchema(schema).ValidateAllApplied(ctx, steps)
}

// ErrHistoryDiverged means a schema's ledger records migrations this release
// does not continue. Migrating cannot fix it, so it is never
// ErrMigrationsRequired.
var ErrHistoryDiverged = errors.New("contentkit: schema's migration history diverges from this release's")

// Releases roll out one at a time and roll back, so a release keeps running
// on a schema a newer one migrated further (expand/contract). A migration that
// removes or changes what an older release may use is a contract migration:
// its name ends in contractSuffix, and it ships a release after no code uses
// what it removes.
const contractSuffix = "_contract.up.sql"

// baselineRelease is the release whose baselines replaced every earlier chain.
const baselineRelease = "0.147.0"

// history compares app's ledger in schema with steps. Through this release's
// newest number it records only steps, byte for byte; the rest are still to
// apply. Anything numbered after it is a newer release's, returned in order,
// and then every step must be recorded. A fresh database has no ledger.
func history(ctx context.Context, db *sql.DB, app, schema string, steps []migratekit.Migration) ([]migratekit.AppliedRecord, error) {
	records, err := migratekit.NewPostgres(db, app).WithSchema(schema).AppliedRecords(ctx)
	var pgerr *pgconn.PgError
	if errors.As(err, &pgerr) && pgerr.Code == "42P01" {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	shipped := make(map[int64]migratekit.Migration, len(steps))
	var first, newest int64
	for _, step := range steps {
		seq, err := migratekit.Sequence(step.Name)
		if err != nil {
			return nil, err
		}
		shipped[seq] = step
		if first == 0 || seq < first {
			first = seq
		}
		newest = max(newest, seq)
	}
	type row struct {
		seq int64
		migratekit.AppliedRecord
	}
	rows := make([]row, 0, len(records))
	for key, record := range records {
		seq, err := strconv.ParseInt(key, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("contentkit: %s ledger key %q in %s: %w", app, key, schema, err)
		}
		rows = append(rows, row{seq, record})
	}
	slices.SortFunc(rows, func(a, b row) int { return cmp.Compare(a.seq, b.seq) })
	rebuild := fmt.Sprintf("rebuild it: drop the schema, DELETE FROM public.migrations WHERE app = '%s' AND schema = '%s', and migrate (docs/migration.md)", app, schema)
	var newer []migratekit.AppliedRecord
	for _, r := range rows {
		if r.seq > newest {
			newer = append(newer, r.AppliedRecord)
			continue
		}
		if step, ok := shipped[r.seq]; ok && (r.Filename == "" || r.Filename == step.Name) && r.Digest == migratekit.ContentDigest(step.Content) {
			continue
		}
		// Released migrations never change, and the baselines replaced every
		// earlier chain: another first migration is an earlier chain's, and
		// any later one an unreleased build's, changed since it ran.
		if r.seq == first {
			return nil, fmt.Errorf("%w: schema %q was built before %s's baselines: its %s ledger records migration %s with other content than this release's; %s",
				ErrHistoryDiverged, schema, baselineRelease, app, recorded(r.seq, r.Filename), rebuild)
		}
		return nil, fmt.Errorf("%w: schema %q applied an edited migration: its %s ledger records migration %s, which this release does not ship byte for byte; %s",
			ErrHistoryDiverged, schema, app, recorded(r.seq, r.Filename), rebuild)
	}
	if len(newer) == 0 {
		return nil, nil
	}
	for _, step := range steps {
		seq, _ := migratekit.Sequence(step.Name)
		if _, ok := records[strconv.FormatInt(seq, 10)]; !ok {
			return nil, fmt.Errorf("%w: schema %q records %s migrations of a newer release (%s) but not this release's %s, so that release does not continue this one; run a release at least as new as the schema",
				ErrHistoryDiverged, schema, app, filenames(newer), step.Name)
		}
	}
	return newer, nil
}

// report logs the migrations a newer release applied, contract ones as a warning.
func report(ctx context.Context, log *slog.Logger, app, schema string, newer []migratekit.AppliedRecord) {
	if log == nil {
		log = slog.Default()
	}
	var contracts, others []migratekit.AppliedRecord
	for _, r := range newer {
		if strings.HasSuffix(r.Filename, contractSuffix) {
			contracts = append(contracts, r)
		} else {
			others = append(others, r)
		}
	}
	if len(contracts) > 0 {
		log.WarnContext(ctx, "contentkit: schema has contract migrations from a newer release; this release runs only if it no longer uses what they removed",
			"ledger", app, "schema", schema, "migrations", filenames(contracts))
	}
	if len(others) > 0 {
		log.InfoContext(ctx, "contentkit: schema carries migrations from a newer release; this release applies nothing",
			"ledger", app, "schema", schema, "migrations", filenames(others))
	}
}

func recorded(seq int64, filename string) string {
	if filename == "" {
		return strconv.FormatInt(seq, 10)
	}
	return fmt.Sprintf("%d (%s)", seq, filename)
}

func filenames(records []migratekit.AppliedRecord) string {
	names := make([]string, len(records))
	for i, r := range records {
		names[i] = cmp.Or(r.Filename, r.Key)
	}
	return strings.Join(names, ", ")
}
