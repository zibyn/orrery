package api

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zibyn/orrery/internal/generation"
	"github.com/zibyn/orrery/internal/manifest"
	"github.com/zibyn/orrery/internal/objectstore"
)

// lockResourceTables pauses Resource writes while the backfill runs: every
// INSERT, UPDATE and DELETE takes ROW EXCLUSIVE, which SHARE conflicts with,
// so the migration converts one snapshot and no Resource or Sandbox mount
// changes underneath it. A second run catches what was created between runs.
const lockResourceTables = `LOCK TABLE resources, resource_versions, resource_version_objects, sandbox_resources IN SHARE MODE`

// migrationResource is one Resource the backfill turns into a Volume.
type migrationResource struct {
	id      uuid.UUID
	ownerID uuid.UUID
	name    string
	current *uuid.UUID
}

// migrationVersion is a ResourceVersion whose content becomes a Generation.
type migrationVersion struct {
	id        uuid.UUID
	address   *string
	size      int64
	createdAt pgtype.Timestamptz
}

// MigrateResourcesToVolumes turns every Resource into a read-only Volume of its
// owner: the current ready version becomes the head Generation, the versions a
// Sandbox (or build context) references become retained Generations, and every
// sandbox_resources row becomes a read-only sandbox_volumes mount.
//
// It is idempotent and re-runnable: Volume and Generation ids are the
// Resource's and version's ids, so a re-run finds its own rows instead of
// duplicating them. Ticket 08 re-runs it before dropping the Resource tables.
func MigrateResourcesToVolumes(ctx context.Context, pool *pgxpool.Pool, store generationStore) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin Resource migration: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
	if _, err := tx.Exec(ctx, lockResourceTables); err != nil {
		return fmt.Errorf("lock Resource tables: %w", err)
	}
	resources, err := listResourcesToMigrate(ctx, tx)
	if err != nil {
		return err
	}
	for _, resource := range resources {
		if err := migrateResource(ctx, tx, store, resource); err != nil {
			return err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit Resource migration: %w", err)
	}
	return nil
}

// RevertResourcesFromVolumes undoes the backfill, for rollback and the
// migration fixture: it deletes the Volumes, Generations and mounts the
// backfill created and leaves the Resource tables untouched. A Resource id is
// never a Volume a user created, so the derived ids identify its rows.
func RevertResourcesFromVolumes(ctx context.Context, pool *pgxpool.Pool, store generationStore) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin Resource migration rollback: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
	if _, err := tx.Exec(ctx, lockResourceTables); err != nil {
		return fmt.Errorf("lock Resource tables: %w", err)
	}
	rows, err := tx.Query(ctx, `SELECT id, owner_id FROM generations WHERE volume_id IN (SELECT id FROM resources)`)
	if err != nil {
		return fmt.Errorf("list migrated Generations: %w", err)
	}
	type ownerGeneration struct{ id, ownerID uuid.UUID }
	generations, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (ownerGeneration, error) {
		var g ownerGeneration
		return g, row.Scan(&g.id, &g.ownerID)
	})
	if err != nil {
		return fmt.Errorf("list migrated Generations: %w", err)
	}
	for _, g := range generations {
		if err := store.DeleteGeneration(ctx, g.ownerID.String(), g.id.String()); err != nil {
			return fmt.Errorf("delete Generation %s: %w", g.id, err)
		}
	}
	for _, statement := range []string{
		`DELETE FROM sandbox_volumes WHERE volume_id IN (SELECT id FROM resources)`,
		`UPDATE volumes SET head_generation_id = NULL WHERE id IN (SELECT id FROM resources)`,
		`DELETE FROM generations WHERE volume_id IN (SELECT id FROM resources)`,
		`DELETE FROM volumes WHERE id IN (SELECT id FROM resources)`,
	} {
		if _, err := tx.Exec(ctx, statement); err != nil {
			return fmt.Errorf("roll back Resource migration: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit Resource migration rollback: %w", err)
	}
	return nil
}

func listResourcesToMigrate(ctx context.Context, tx pgx.Tx) ([]migrationResource, error) {
	rows, err := tx.Query(ctx, `
		SELECT r.id, r.owner_id, r.name, r.current_version_id
		FROM resources r
		WHERE r.deleted_at IS NULL
		   OR EXISTS (
		       SELECT 1 FROM sandbox_resources sr
		       JOIN resource_versions rv ON rv.id = sr.resource_version_id
		       WHERE rv.resource_id = r.id
		   )
		ORDER BY r.id`)
	if err != nil {
		return nil, fmt.Errorf("list Resources: %w", err)
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (migrationResource, error) {
		var r migrationResource
		return r, row.Scan(&r.id, &r.ownerID, &r.name, &r.current)
	})
}

func migrateResource(ctx context.Context, tx pgx.Tx, store generationStore, r migrationResource) error {
	head, err := headResourceVersion(ctx, tx, r)
	if err != nil {
		return err
	}
	versions, err := referencedResourceVersions(ctx, tx, r.id)
	if err != nil {
		return err
	}
	// The head may also be referenced; convert each version once.
	if head != nil {
		versions = append([]migrationVersion{*head}, versions...)
	}
	// The Volume exists before its Generations: generations.volume_id names it.
	if err := ensureResourceVolume(ctx, tx, r); err != nil {
		return err
	}
	sequence, err := nextVolumeSequence(ctx, tx, r.id)
	if err != nil {
		return err
	}
	seen := make(map[uuid.UUID]bool, len(versions))
	for _, version := range versions {
		if seen[version.id] || version.address == nil {
			continue
		}
		seen[version.id] = true
		created, err := ensureResourceGeneration(ctx, tx, store, r, version, sequence)
		if err != nil {
			return err
		}
		if created {
			sequence++
		}
	}
	// A Resource with no ready version keeps an empty Volume: leave the head
	// alone rather than clearing one an earlier run set.
	if head != nil && head.address != nil {
		if _, err := tx.Exec(ctx,
			`UPDATE volumes SET head_generation_id = $2, updated_at = now() WHERE id = $1`, r.id, head.id); err != nil {
			return fmt.Errorf("set Volume %s head: %w", r.id, err)
		}
	}
	// Every sandbox_resources row becomes a read-only mount; a build context
	// keeps its contexts/<name> path, a Sandbox its /resources/<mount>.
	if _, err := tx.Exec(ctx, `
		INSERT INTO sandbox_volumes (sandbox_id, volume_id, path, held, mode, generation_id)
		SELECT sr.sandbox_id, $1,
		       CASE s.kind WHEN 'build' THEN 'contexts/' ELSE '/resources/' END || sr.mount,
		       false, 'ro', CASE WHEN rv.address IS NOT NULL THEN rv.id END
		FROM sandbox_resources sr
		JOIN sandboxes s ON s.id = sr.sandbox_id
		JOIN resource_versions rv ON rv.id = sr.resource_version_id
		WHERE rv.resource_id = $1
		ON CONFLICT (sandbox_id, path) DO NOTHING`, r.id); err != nil {
		return fmt.Errorf("mount Resource %s versions: %w", r.id, err)
	}
	return nil
}

// headResourceVersion is the version the Volume head should read: the current
// version when it is ready, else the latest ready one. A Resource with no
// ready version has none.
func headResourceVersion(ctx context.Context, tx pgx.Tx, r migrationResource) (*migrationVersion, error) {
	rows, err := tx.Query(ctx, `
		SELECT id, address, size, created_at
		FROM resource_versions
		WHERE resource_id = $1 AND state = 'ready'
		ORDER BY COALESCE(id = $2, false) DESC, created_at DESC, id DESC
		LIMIT 1`, r.id, r.current)
	if err != nil {
		return nil, fmt.Errorf("read Resource %s head version: %w", r.id, err)
	}
	versions, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (migrationVersion, error) {
		var v migrationVersion
		return v, row.Scan(&v.id, &v.address, &v.size, &v.createdAt)
	})
	if err != nil {
		return nil, fmt.Errorf("read Resource %s head version: %w", r.id, err)
	}
	if len(versions) == 0 {
		return nil, nil
	}
	return &versions[0], nil
}

func referencedResourceVersions(ctx context.Context, tx pgx.Tx, resourceID uuid.UUID) ([]migrationVersion, error) {
	rows, err := tx.Query(ctx, `
		SELECT DISTINCT rv.id, rv.address, rv.size, rv.created_at
		FROM sandbox_resources sr
		JOIN resource_versions rv ON rv.id = sr.resource_version_id
		WHERE rv.resource_id = $1
		ORDER BY rv.id`, resourceID)
	if err != nil {
		return nil, fmt.Errorf("read Resource %s referenced versions: %w", resourceID, err)
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (migrationVersion, error) {
		var v migrationVersion
		return v, row.Scan(&v.id, &v.address, &v.size, &v.createdAt)
	})
}

func ensureResourceVolume(ctx context.Context, tx pgx.Tx, r migrationResource) error {
	var exists bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM volumes WHERE id = $1)`, r.id).Scan(&exists); err != nil {
		return fmt.Errorf("find Volume %s: %w", r.id, err)
	}
	if exists {
		return nil
	}
	name, err := freeVolumeName(ctx, tx, r.ownerID, r.name)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO volumes (id, owner_id, name, mode, state) VALUES ($1, $2, $3, 'ro', 'ready')`,
		r.id, r.ownerID, name); err != nil {
		return fmt.Errorf("create Volume %s: %w", r.id, err)
	}
	return nil
}

// freeVolumeName keeps the Resource name unless a live Volume of the owner
// already takes it; then it appends -resource, -resource-2, and so on.
func freeVolumeName(ctx context.Context, tx pgx.Tx, ownerID uuid.UUID, name string) (string, error) {
	live := func(candidate string) (bool, error) {
		var taken bool
		err := tx.QueryRow(ctx, `
			SELECT EXISTS (SELECT 1 FROM volumes
			WHERE owner_id = $1 AND name = $2 AND state <> 'deleted')`, ownerID, candidate).Scan(&taken)
		return taken, err
	}
	if taken, err := live(name); err != nil {
		return "", fmt.Errorf("resolve Volume name: %w", err)
	} else if !taken {
		return name, nil
	}
	for n := 1; ; n++ {
		candidate := fmt.Sprintf("%s-resource", name)
		if n > 1 {
			candidate = fmt.Sprintf("%s-resource-%d", name, n)
		}
		if taken, err := live(candidate); err != nil {
			return "", fmt.Errorf("resolve Volume name: %w", err)
		} else if !taken {
			return candidate, nil
		}
	}
}

func nextVolumeSequence(ctx context.Context, tx pgx.Tx, volumeID uuid.UUID) (int64, error) {
	var sequence int64
	if err := tx.QueryRow(ctx,
		`SELECT COALESCE(MAX(seq), 0) + 1 FROM generations WHERE volume_id = $1`, volumeID).Scan(&sequence); err != nil {
		return 0, fmt.Errorf("read Volume %s generation sequence: %w", volumeID, err)
	}
	return sequence, nil
}

// ensureResourceGeneration writes the version's content as a kind=tree
// Generation at the id the version already has, and reports whether it
// created one (a re-run finds it and skips).
func ensureResourceGeneration(ctx context.Context, tx pgx.Tx, store generationStore, r migrationResource, version migrationVersion, sequence int64) (bool, error) {
	var exists bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM generations WHERE id = $1)`, version.id).Scan(&exists); err != nil {
		return false, fmt.Errorf("find Generation %s: %w", version.id, err)
	}
	if exists {
		return false, nil
	}
	raw, err := store.GetManifest(ctx, r.ownerID.String(), *version.address)
	if err != nil {
		return false, fmt.Errorf("read Resource version %s manifest: %w", version.id, err)
	}
	var decoded manifest.Manifest
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return false, fmt.Errorf("decode Resource version %s manifest: %w", version.id, err)
	}
	resourceManifest, err := manifest.Normalize(decoded)
	if err != nil {
		return false, fmt.Errorf("decode Resource version %s manifest: %w", version.id, err)
	}
	data, err := generation.Encode(resourceTree(resourceManifest, versionMtime(version)))
	if err != nil {
		return false, fmt.Errorf("encode Generation %s: %w", version.id, err)
	}
	if err := store.PutGeneration(ctx, r.ownerID.String(), version.id.String(), data); err != nil {
		return false, fmt.Errorf("store Generation %s: %w", version.id, err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO generations (id, owner_id, sandbox_id, seq, kind, manifest_key, size, volume_id)
		VALUES ($1, $2, NULL, $3, 'tree', $4, $5, $6)`,
		version.id, r.ownerID, sequence, objectstore.GenerationKey(r.ownerID.String(), version.id.String()),
		version.size, r.id); err != nil {
		return false, fmt.Errorf("create Generation %s: %w", version.id, err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO generation_objects (generation_id, sha256)
		SELECT $1, sha256 FROM resource_version_objects WHERE version_id = $1
		ON CONFLICT DO NOTHING`, version.id); err != nil {
		return false, fmt.Errorf("link Generation %s objects: %w", version.id, err)
	}
	return true, nil
}

// resourceTree is the version's Resource manifest as a Volume tree: full
// permission bits, owner root, and the version's commit time as mtime.
func resourceTree(m manifest.Manifest, mtime time.Time) generation.Manifest {
	entries := make([]generation.Entry, 0, len(m.Entries))
	for _, entry := range m.Entries {
		mode := volumeEntryMode(entry)
		entry.Executable = false
		entries = append(entries, generation.Entry{
			Entry: entry, Mode: mode, Mtime: mtime.UnixNano(),
		})
	}
	return generation.Manifest{Kind: generation.KindTree, Entries: entries}
}

func versionMtime(version migrationVersion) time.Time {
	if version.createdAt.Valid {
		return version.createdAt.Time
	}
	return time.Now()
}
