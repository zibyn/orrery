package api

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"


	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/zibyn/orrery/internal/store"
)

// The migration that drops passwords refuses while a password User is not yet
// linked to Polaris, so a deployment cannot switch before
// orrery-polaris-migrate has run.
func TestMigrateRefusesUnlinkedPasswordUsers(t *testing.T) {
	dsn := os.Getenv("ORRERY_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("ORRERY_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	// The schema as the release before the switch left it.
	pool, dbDSN := scratchDatabaseAt(t, ctx, dsn, dropPasswordsVersion-2)
	id := uuid.New()
	if _, err := pool.Exec(ctx, `INSERT INTO users (id, name, login_type, password_hash) VALUES ($1, 'alice', 'password', 'x')`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO users (id, name, login_type) VALUES ($1, 'ci', 'none')`, uuid.New()); err != nil {
		t.Fatal(err)
	}

	err := Migrate(ctx, pool, dbDSN, "https://polaris.test", nil)
	if err == nil || !strings.Contains(err.Error(), "orrery-polaris-migrate") || !strings.Contains(err.Error(), "alice") {
		t.Fatalf("Migrate with an unlinked password User = %v, want a refusal naming alice and the script", err)
	}

	if _, err := pool.Exec(ctx, `UPDATE users SET oidc_issuer = 'https://polaris.test', oidc_subject = 'sub-alice' WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(ctx, pool, dbDSN, "https://polaris.test", nil); err != nil {
		t.Fatalf("Migrate once every password User is linked: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO users (id, name) VALUES ($1, 'bot')`, uuid.New()); err != nil {
		t.Fatalf("a machine User without a login type: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO users (id, name, oidc_issuer) VALUES ($1, 'half', 'https://polaris.test')`, uuid.New()); err == nil {
		t.Fatal("a User with an issuer but no subject was accepted")
	}
}

// A User still linked to a previous issuer would log in to Polaris as a new,
// empty User, so the password drop refuses them too (#255).
func TestMigrateRefusesUsersOnAnotherIssuer(t *testing.T) {
	dsn := os.Getenv("ORRERY_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("ORRERY_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	pool, dbDSN := scratchDatabaseAt(t, ctx, dsn, dropPasswordsVersion-2)
	id := uuid.New()
	if _, err := pool.Exec(ctx, `INSERT INTO users (id, name, login_type, oidc_issuer, oidc_subject) VALUES ($1, 'bob', 'oidc', 'https://old', 'sub-bob')`, id); err != nil {
		t.Fatal(err)
	}
	// Neither a machine User nor a deleted one ever logs in.
	if _, err := pool.Exec(ctx, `INSERT INTO users (id, name, login_type, oidc_issuer, oidc_subject) VALUES ($1, 'ci', 'none', 'https://old', 'sub-ci')`, uuid.New()); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO users (id, name, login_type, oidc_issuer, oidc_subject, deleted_at) VALUES ($1, 'gone', 'oidc', 'https://old', 'sub-gone', now())`, uuid.New()); err != nil {
		t.Fatal(err)
	}

	err := Migrate(ctx, pool, dbDSN, "https://polaris.test", nil)
	if err == nil || !strings.Contains(err.Error(), "(bob)") {
		t.Fatalf("Migrate with a User on another issuer = %v, want a refusal naming only bob", err)
	}
	// Login compares the issuer byte for byte, so a trailing slash differs.
	if err := Migrate(ctx, pool, dbDSN, "https://old/", nil); err == nil {
		t.Fatal("Migrate accepted an issuer differing only by a trailing slash")
	}
	if err := Migrate(ctx, pool, dbDSN, "https://old", nil); err != nil {
		t.Fatalf("Migrate with every User on the configured issuer: %v", err)
	}
}

// migrateDatabase applies the SQL migrations up or down to version, without
// the Resource backfill (which needs the object store). Tests that assert on
// the Resource schema use it to stop before the drop.
func migrateDatabase(t *testing.T, dbDSN string, version uint) {
	t.Helper()
	src, err := iofs.New(store.Migrations, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	m, err := migrate.NewWithSourceInstance("iofs", src, migrateDSN(dbDSN))
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close() //nolint:errcheck // test cleanup
	if err := m.Migrate(version); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		t.Fatalf("migrate to %d: %v", version, err)
	}
}

// The drop migration's down recreates the Resource tables (empty), so a
// rollback can run the release's code (db.go).
func TestDropResourceSchemaDown(t *testing.T) {
	dsn := os.Getenv("ORRERY_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("ORRERY_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	pool, dbDSN := scratchDatabaseAt(t, ctx, dsn, resourceMigrationVersion)
	if err := Migrate(ctx, pool, dbDSN, "", nil); err != nil {
		t.Fatalf("migrate to the drop: %v", err)
	}
	for _, table := range resourceTables {
		if resourceTableExists(t, ctx, pool, table) {
			t.Fatalf("%s exists after the drop", table)
		}
	}
	migrateDatabase(t, dbDSN, resourceMigrationVersion)
	for _, table := range resourceTables {
		if !resourceTableExists(t, ctx, pool, table) {
			t.Fatalf("%s was not recreated by the down migration", table)
		}
	}
}

// Migration 000054 renames Snapshots to Templates, keeps every row and makes
// the description default to an empty string; its down migration reverses the
// rename with the data intact.
func TestTemplateRenameMigration(t *testing.T) {
	dsn := os.Getenv("ORRERY_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("ORRERY_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	pool, dbDSN := scratchDatabaseAt(t, ctx, dsn, 53)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	owner, templateID, versionID, sandboxID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	exec(`INSERT INTO users (id, name) VALUES ($1, 'alice')`, owner)
	exec(`INSERT INTO snapshots (id, owner_id, name) VALUES ($1, $2, 'base')`, templateID, owner)
	digest := "sha256:" + strings.Repeat("a", 64)
	exec(`INSERT INTO snapshot_versions (id, snapshot_id, digest, state, source)
		VALUES ($1, $2, $3, 'ready', 'import')`, versionID, templateID, digest)
	exec(`UPDATE snapshots SET current_version_id = $2 WHERE id = $1`, templateID, versionID)
	exec(`INSERT INTO sandboxes (id, owner_id, name, snapshot_digest, cpu, memory, state)
		VALUES ($1, $2, 'sb', $3, 1, 1024, 'stopped')`, sandboxID, owner, digest)

	if err := Migrate(ctx, pool, dbDSN, "", nil); err != nil {
		t.Fatalf("migrate to head: %v", err)
	}

	// Existing rows survive with an empty description.
	var description, name string
	if err := pool.QueryRow(ctx, `SELECT name, description FROM templates WHERE id = $1`, templateID).
		Scan(&name, &description); err != nil {
		t.Fatalf("read migrated Template: %v", err)
	}
	if name != "base" || description != "" {
		t.Fatalf("migrated Template = %q description %q, want base and empty", name, description)
	}
	var gotTemplateID uuid.UUID
	if err := pool.QueryRow(ctx, `SELECT template_id FROM template_versions WHERE id = $1`, versionID).
		Scan(&gotTemplateID); err != nil {
		t.Fatalf("read migrated TemplateVersion: %v", err)
	}
	if gotTemplateID != templateID {
		t.Fatalf("migrated TemplateVersion template_id = %s, want %s", gotTemplateID, templateID)
	}
	var gotDigest string
	if err := pool.QueryRow(ctx, `SELECT template_digest FROM sandboxes WHERE id = $1`, sandboxID).
		Scan(&gotDigest); err != nil {
		t.Fatalf("read migrated Sandbox: %v", err)
	}
	if gotDigest != digest {
		t.Fatalf("migrated Sandbox template_digest = %q, want %q", gotDigest, digest)
	}
	if exists := tableExists(t, ctx, pool, "snapshots"); exists {
		t.Fatal("snapshots still exists after the rename")
	}
	if exists := tableExists(t, ctx, pool, "snapshot_versions"); exists {
		t.Fatal("snapshot_versions still exists after the rename")
	}

	// Every relation on the renamed tables carries the new prefix, and no old
	// name remains.
	for _, query := range []string{
		`SELECT conname FROM pg_constraint WHERE conrelid IN ('templates'::regclass, 'template_versions'::regclass)`,
		`SELECT indexname FROM pg_indexes WHERE tablename IN ('templates', 'template_versions')`,
	} {
		rows, err := pool.Query(ctx, query)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var rel string
			if err := rows.Scan(&rel); err != nil {
				t.Fatal(err)
			}
			if strings.HasPrefix(rel, "snapshot") {
				t.Errorf("relation retained the old name %q", rel)
			}
			if !strings.HasPrefix(rel, "templates_") && !strings.HasPrefix(rel, "template_versions_") {
				t.Errorf("relation %q lacks the templates_ / template_versions_ prefix", rel)
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
	}

	// The down migration restores the old names and keeps the rows.
	migrateDatabase(t, dbDSN, 53)
	if !tableExists(t, ctx, pool, "snapshots") || !tableExists(t, ctx, pool, "snapshot_versions") {
		t.Fatal("down migration did not restore snapshots and snapshot_versions")
	}
	if tableExists(t, ctx, pool, "templates") || tableExists(t, ctx, pool, "template_versions") {
		t.Fatal("down migration left templates or template_versions behind")
	}
	var restoredSnapshotID uuid.UUID
	if err := pool.QueryRow(ctx, `SELECT snapshot_id FROM snapshot_versions WHERE id = $1`, versionID).
		Scan(&restoredSnapshotID); err != nil {
		t.Fatalf("read rolled-back TemplateVersion: %v", err)
	}
	if restoredSnapshotID != templateID {
		t.Fatalf("rolled-back snapshot_id = %s, want %s", restoredSnapshotID, templateID)
	}
	var restoredDigest string
	if err := pool.QueryRow(ctx, `SELECT snapshot_digest FROM sandboxes WHERE id = $1`, sandboxID).
		Scan(&restoredDigest); err != nil {
		t.Fatalf("read rolled-back Sandbox: %v", err)
	}
	if restoredDigest != digest {
		t.Fatalf("rolled-back snapshot_digest = %q, want %q", restoredDigest, digest)
	}
	rows, err := pool.Query(ctx, `SELECT indexname FROM pg_indexes WHERE tablename = 'snapshots'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	foundOwnerName := false
	for rows.Next() {
		var index string
		if err := rows.Scan(&index); err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(index, "templates_") {
			t.Errorf("down migration left index %q", index)
		}
		if index == "snapshots_owner_name" {
			foundOwnerName = true
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if !foundOwnerName {
		t.Fatal("down migration did not restore snapshots_owner_name")
	}
}

func tableExists(t *testing.T, ctx context.Context, pool *pgxpool.Pool, table string) bool {
	t.Helper()
	var exists bool
	if err := pool.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, table).Scan(&exists); err != nil {
		t.Fatal(err)
	}
	return exists
}

// scratchDatabaseAt creates a throwaway database migrated to version, so a
// migration test can seed the schema a release before left and then Migrate.
func scratchDatabaseAt(t *testing.T, ctx context.Context, dsn string, version uint) (*pgxpool.Pool, string) {
	t.Helper()
	admin, err := Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	name := "migrate_test_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if a, err := Open(context.Background(), dsn); err == nil {
			a.Exec(context.Background(), "DROP DATABASE "+name+" WITH (FORCE)") //nolint:errcheck
			a.Close()
		}
	})
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.Database = name
	dbDSN := fmt.Sprintf("postgres://%s:%s@%s:%d/%s?sslmode=disable",
		cfg.ConnConfig.User, cfg.ConnConfig.Password, cfg.ConnConfig.Host, cfg.ConnConfig.Port, name)
	src, err := iofs.New(store.Migrations, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	m, err := migrate.NewWithSourceInstance("iofs", src, migrateDSN(dbDSN))
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Migrate(version); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		t.Fatal(err)
	}
	m.Close()
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool, dbDSN
}
