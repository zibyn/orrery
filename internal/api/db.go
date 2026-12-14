package api

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/pgx/v5"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/zibyn/orrery/internal/store"
)

// migrationLockID is an arbitrary fixed advisory lock id, so two Control
// Plane processes starting together serialize their migrations.
const migrationLockID int64 = 0x4F5252455259 // "ORRERY"

func Open(ctx context.Context, dsn string) (*pgxpool.Pool, error) {
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping database: %w", err)
	}
	return pool, nil
}

// The Resource backfill reads the Resource tables, so it runs after the last
// migration that still creates them and before the one that drops them.
const (
	resourceTablesVersion = 46
	resourceDropVersion   = 48
)

// Migrate runs forward-only migrations under pg_advisory_xact_lock. There are
// no down migrations: rollback is restoring a backup.
//
// Migrating to resourceTablesVersion, backfilling every Resource into a
// read-only Volume, and only then applying resourceDropVersion is what keeps
// the drop from destroying the data: the backfill reads the Resource tables
// and their manifests from the object store. A database already past the drop
// skips both steps.
func Migrate(ctx context.Context, pool *pgxpool.Pool, dsn, issuer string, generations generationStore) error {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("acquire migration connection: %w", err)
	}
	defer conn.Release()

	tx, err := conn.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin migration lock transaction: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // released with the lock either way
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", migrationLockID); err != nil {
		return fmt.Errorf("acquire migration lock: %w", err)
	}

	src, err := iofs.New(store.Migrations, "migrations")
	if err != nil {
		return fmt.Errorf("read embedded migrations: %w", err)
	}
	m, err := migrate.NewWithSourceInstance("iofs", src, migrateDSN(dsn))
	if err != nil {
		return fmt.Errorf("open migrations: %w", err)
	}
	defer m.Close()
	if err := refuseUnlinkedUsers(ctx, m, pool, issuer); err != nil {
		return err
	}
	version, _, err := m.Version()
	if errors.Is(err, migrate.ErrNilVersion) {
		version, err = 0, nil
	}
	if err != nil {
		return fmt.Errorf("read migration version: %w", err)
	}
	if version < resourceTablesVersion {
		if err := m.Migrate(resourceTablesVersion); err != nil && !errors.Is(err, migrate.ErrNoChange) {
			return fmt.Errorf("migrate to the Resource tables: %w", err)
		}
	}
	if version < resourceDropVersion {
		if err := migrateResourcesBeforeDrop(ctx, pool, generations); err != nil {
			return err
		}
	}
	if err := m.Up(); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		return fmt.Errorf("migrate: %w", err)
	}
	return tx.Commit(ctx)
}

// migrateResourcesBeforeDrop re-runs the idempotent Resource backfill so the
// drop never discards a Resource created since the last start. A fresh
// database has no Resources, so it needs no object store: the check happens
// before the store is required.
func migrateResourcesBeforeDrop(ctx context.Context, pool *pgxpool.Pool, generations generationStore) error {
	var remaining bool
	if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM resources)`).Scan(&remaining); err != nil {
		return fmt.Errorf("check for Resources: %w", err)
	}
	if !remaining {
		return nil
	}
	if generations == nil {
		return errors.New("migrate: Resources remain but object storage is not configured, so they cannot become Volumes; configure S3 before upgrading")
	}
	return MigrateResourcesToVolumes(ctx, pool, generations)
}

// dropPasswordsVersion is the migration that drops password_hash and
// login_type.
const dropPasswordsVersion = 29

// refuseUnlinkedUsers stops the password drop while a User who logs in is not
// linked to Polaris, or is linked to another issuer than the configured one
// (compared byte for byte, as login does): it would come out of the migration as a machine User and
// its person would log in as a new, empty one. Checked here rather than in the
// SQL, because a failed migration leaves the schema dirty.
func refuseUnlinkedUsers(ctx context.Context, m *migrate.Migrate, pool *pgxpool.Pool, issuer string) error {
	version, _, err := m.Version()
	if errors.Is(err, migrate.ErrNilVersion) || (err == nil && version >= dropPasswordsVersion) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read migration version: %w", err)
	}
	rows, err := pool.Query(ctx, `SELECT name FROM users
		WHERE (deleted_at IS NULL AND login_type <> 'none' AND (oidc_issuer IS NULL OR oidc_subject IS NULL OR oidc_issuer <> $1))
		   OR ((oidc_issuer IS NULL) <> (oidc_subject IS NULL))
		ORDER BY name`, issuer)
	if err != nil {
		return fmt.Errorf("check unlinked Users: %w", err)
	}
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return fmt.Errorf("check unlinked Users: %w", err)
	}
	if len(names) > 0 {
		return fmt.Errorf("migrate: %d User(s) are not linked to Polaris issuer %q (%s); run orrery-polaris-migrate from this release's image before starting the server (docs/polaris-migration.md)",
			len(names), issuer, strings.Join(names, ", "))
	}
	return nil
}

func migrateDSN(dsn string) string {
	switch {
	case strings.HasPrefix(dsn, "postgres://"):
		return "pgx5://" + strings.TrimPrefix(dsn, "postgres://")
	case strings.HasPrefix(dsn, "postgresql://"):
		return "pgx5://" + strings.TrimPrefix(dsn, "postgresql://")
	default:
		return dsn
	}
}
