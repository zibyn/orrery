package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/zibyn/orrery/internal/generation"
	"github.com/zibyn/orrery/internal/manifest"
)

func size(n int64) *int64 { return &n }

func digestOf(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// resourceMigrationVersion is the last schema before the drop: the Resource
// tables exist and sandbox_volumes carries mode and generation_id (000045).
const resourceMigrationVersion = 46

// resourceTables are the tables the drop migration removes.
var resourceTables = []string{
	"resources", "resource_versions", "resource_version_objects", "sandbox_resources", "uploads",
}

// resourceTableExists reports whether table is present in the schema.
func resourceTableExists(t *testing.T, ctx context.Context, pool *pgxpool.Pool, table string) bool {
	t.Helper()
	var exists bool
	if err := pool.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, table).Scan(&exists); err != nil {
		t.Fatal(err)
	}
	return exists
}

// dropResourceSchema runs the production ordering: the idempotent backfill
// first, then 000048 drops the Resource tables. Volumes and Generations
// remain. A Resource created after the manual backfill must still become a
// Volume, because Migrate re-runs the backfill before the drop.
func dropResourceSchema(t *testing.T, ctx context.Context, pool *pgxpool.Pool, dbDSN string, blobs generationStore) {
	t.Helper()
	var owner uuid.UUID
	if err := pool.QueryRow(ctx, `SELECT id FROM users LIMIT 1`).Scan(&owner); err != nil {
		t.Fatal(err)
	}
	resource, version := uuid.New(), uuid.New()
	address := "manifests/upgrade/" + resource.String()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	exec(`INSERT INTO resources (id, owner_id, name) VALUES ($1, $2, $3)`, resource, owner, "upgrade-"+resource.String())
	exec(`INSERT INTO resource_versions (id, resource_id, address, manifest_key, size, provenance, state)
		VALUES ($1, $2, $3, $3, 7, '{"source":"upload"}', 'ready')`, version, resource, address)
	exec(`UPDATE resources SET current_version_id = $2 WHERE id = $1`, resource, version)
	exec(`INSERT INTO resource_version_objects (version_id, sha256) VALUES ($1, $2)`, version, digestOf("upgrade"))
	data, err := manifest.Canonical(manifest.Manifest{Entries: []manifest.Entry{
		{Path: "upgrade.txt", Type: manifest.TypeFile, Size: size(7), SHA256: digestOf("upgrade")},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := blobs.PutManifest(ctx, owner.String(), address, data); err != nil {
		t.Fatal(err)
	}

	if err := Migrate(ctx, pool, dbDSN, "", blobs); err != nil {
		t.Fatal(err)
	}
	for _, table := range resourceTables {
		if resourceTableExists(t, ctx, pool, table) {
			t.Fatalf("%s still exists after the drop migration", table)
		}
	}
	var mode string
	var head *uuid.UUID
	if err := pool.QueryRow(ctx, `SELECT mode, head_generation_id FROM volumes WHERE id = $1`, resource).
		Scan(&mode, &head); err != nil {
		t.Fatalf("Resource created during the upgrade window has no Volume: %v", err)
	}
	if mode != VolumeModeReadOnly || head == nil || *head != version {
		t.Fatalf("upgrade-window Volume = %s head %v, want ro head %s", mode, head, version)
	}
	var generationVolume *uuid.UUID
	if err := pool.QueryRow(ctx, `SELECT volume_id FROM generations WHERE id = $1`, version).
		Scan(&generationVolume); err != nil {
		t.Fatalf("Resource version created during the upgrade window has no Generation: %v", err)
	}
	if generationVolume == nil || *generationVolume != resource {
		t.Fatalf("upgrade-window Generation volume = %v, want %s", generationVolume, resource)
	}
	var volumes, generations int
	if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM volumes), (SELECT count(*) FROM generations)`).
		Scan(&volumes, &generations); err != nil {
		t.Fatal(err)
	}
	if volumes == 0 || generations == 0 {
		t.Fatalf("Volumes/Generations = %d/%d after the drop, want the backfilled rows kept", volumes, generations)
	}
}

func TestMigrateResourcesToVolumes(t *testing.T) {
	dsn := os.Getenv("ORRERY_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("ORRERY_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	pool, dbDSN := scratchDatabaseAt(t, ctx, dsn, resourceMigrationVersion)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	user, sandbox := uuid.New(), uuid.New()
	exec(`INSERT INTO users (id, name) VALUES ($1, 'alice')`, user)
	exec(`INSERT INTO sandboxes (id, owner_id, name, snapshot_digest, cpu, memory, state)
		VALUES ($1, $2, 'sb', 'sha256:x', 1, 1024, 'ready')`, sandbox, user)

	resource, version := uuid.New(), uuid.New()
	exec(`INSERT INTO resources (id, owner_id, name) VALUES ($1, $2, 'dataset')`, resource, user)
	exec(`INSERT INTO resource_versions (id, resource_id, address, manifest_key, size, provenance, state)
		VALUES ($1, $2, 'addr', 'manifests/x/addr', 5, '{"source":"upload"}', 'ready')`, version, resource)
	exec(`UPDATE resources SET current_version_id = $2 WHERE id = $1`, resource, version)
	exec(`INSERT INTO resource_version_objects (version_id, sha256) VALUES ($1, $2)`, version, digestOf("hello"))
	exec(`INSERT INTO resource_version_objects (version_id, sha256) VALUES ($1, $2)`, version, digestOf("run"))
	// A version object the manifest does not name keeps the two sets distinct:
	// generation_objects must copy resource_version_objects, not the manifest files.
	exec(`INSERT INTO resource_version_objects (version_id, sha256) VALUES ($1, $2)`, version, digestOf("extra"))
	exec(`INSERT INTO sandbox_resources (sandbox_id, resource_version_id, mount) VALUES ($1, $2, 'data')`,
		sandbox, version)

	blobs := newFakeGenerationStore()
	data, err := manifest.Canonical(manifest.Manifest{Entries: []manifest.Entry{
		{Path: "a.txt", Type: manifest.TypeFile, Size: size(5), SHA256: digestOf("hello")},
		{Path: "bin", Type: manifest.TypeDir},
		{Path: "bin/run.sh", Type: manifest.TypeFile, Size: size(3), SHA256: digestOf("run"), Executable: true},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := blobs.PutManifest(ctx, user.String(), "addr", data); err != nil {
		t.Fatal(err)
	}

	if err := MigrateResourcesToVolumes(ctx, pool, blobs); err != nil {
		t.Fatal(err)
	}

	var name, mode, state string
	var head *uuid.UUID
	if err := pool.QueryRow(ctx, `SELECT name, mode, state, head_generation_id FROM volumes WHERE id = $1`, resource).
		Scan(&name, &mode, &state, &head); err != nil {
		t.Fatal(err)
	}
	if name != "dataset" || mode != VolumeModeReadOnly || state != "ready" || head == nil || *head != version {
		t.Fatalf("Volume = %s %s %s head %v, want dataset ro ready head %s", name, mode, state, head, version)
	}
	var kind string
	var volumeID *uuid.UUID
	if err := pool.QueryRow(ctx, `SELECT kind, volume_id FROM generations WHERE id = $1`, version).
		Scan(&kind, &volumeID); err != nil {
		t.Fatal(err)
	}
	if kind != "tree" || volumeID == nil || *volumeID != resource {
		t.Fatalf("Generation = %s volume %v, want tree of %s", kind, volumeID, resource)
	}
	got := map[string]bool{}
	rows, err := pool.Query(ctx, `SELECT sha256 FROM generation_objects WHERE generation_id = $1`, version)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var sha string
		if err := rows.Scan(&sha); err != nil {
			t.Fatal(err)
		}
		got[sha] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{digestOf("hello"): true, digestOf("run"): true, digestOf("extra"): true}
	if len(got) != len(want) {
		t.Fatalf("Generation objects = %v, want %v from resource_version_objects", got, want)
	}
	for sha := range want {
		if !got[sha] {
			t.Fatalf("Generation objects = %v, want %v from resource_version_objects", got, want)
		}
	}
	stored, err := blobs.GetGeneration(ctx, user.String(), version.String())
	if err != nil {
		t.Fatal(err)
	}
	tree, err := generation.Decode(stored)
	if err != nil {
		t.Fatal(err)
	}
	modes := map[string]uint32{}
	for _, entry := range tree.Entries {
		modes[entry.Path] = entry.Mode
	}
	if tree.Kind != generation.KindTree || modes["a.txt"] != 0o644 || modes["bin"] != 0o755 || modes["bin/run.sh"] != 0o755 {
		t.Fatalf("Generation tree = %s %v, want tree with 0644/0755 modes", tree.Kind, modes)
	}
	var path, mountMode string
	var pinned *uuid.UUID
	var held bool
	if err := pool.QueryRow(ctx, `SELECT path, mode, generation_id, held FROM sandbox_volumes WHERE sandbox_id = $1`, sandbox).
		Scan(&path, &mountMode, &pinned, &held); err != nil {
		t.Fatal(err)
	}
	if path != "/resources/data" || mountMode != VolumeModeReadOnly || pinned == nil || *pinned != version || held {
		t.Fatalf("Sandbox mount = %s %s generation %v held %v, want /resources/data ro %s false",
			path, mountMode, pinned, held, version)
	}
	dropResourceSchema(t, ctx, pool, dbDSN, blobs)
}

// A Resource whose name a live Volume already takes gets -resource, then
// -resource-2, and a second run creates nothing and a rollback leaves the
// pre-existing Volumes alone.
func TestMigrateResourcesToVolumesNamesAndRerun(t *testing.T) {
	dsn := os.Getenv("ORRERY_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("ORRERY_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	pool, dbDSN := scratchDatabaseAt(t, ctx, dsn, resourceMigrationVersion)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	user, sandbox := uuid.New(), uuid.New()
	exec(`INSERT INTO users (id, name) VALUES ($1, 'alice')`, user)
	exec(`INSERT INTO sandboxes (id, owner_id, name, snapshot_digest, cpu, memory, state)
		VALUES ($1, $2, 'sb', 'sha256:x', 1, 1024, 'stopped')`, sandbox, user)
	existing := []uuid.UUID{uuid.New(), uuid.New()}
	for i, name := range []string{"dataset", "dataset-resource"} {
		exec(`INSERT INTO volumes (id, owner_id, name, mode) VALUES ($1, $2, $3, 'rw')`, existing[i], user, name)
	}
	resource, version := uuid.New(), uuid.New()
	exec(`INSERT INTO resources (id, owner_id, name) VALUES ($1, $2, 'dataset')`, resource, user)
	exec(`INSERT INTO resource_versions (id, resource_id, address, manifest_key, size, provenance, state)
		VALUES ($1, $2, 'addr', 'manifests/x/addr', 5, '{"source":"upload"}', 'ready')`, version, resource)
	exec(`UPDATE resources SET current_version_id = $2 WHERE id = $1`, resource, version)
	exec(`INSERT INTO resource_version_objects (version_id, sha256) VALUES ($1, $2)`, version, digestOf("hello"))
	exec(`INSERT INTO sandbox_resources (sandbox_id, resource_version_id, mount) VALUES ($1, $2, 'data')`,
		sandbox, version)
	blobs := newFakeGenerationStore()
	data, err := manifest.Canonical(manifest.Manifest{})
	if err != nil {
		t.Fatal(err)
	}
	if err := blobs.PutManifest(ctx, user.String(), "addr", data); err != nil {
		t.Fatal(err)
	}

	count := func(table string) int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM `+table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	for run := 1; run <= 2; run++ {
		if err := MigrateResourcesToVolumes(ctx, pool, blobs); err != nil {
			t.Fatalf("run %d: %v", run, err)
		}
	}
	var name string
	if err := pool.QueryRow(ctx, `SELECT name FROM volumes WHERE id = $1`, resource).Scan(&name); err != nil {
		t.Fatal(err)
	}
	if name != "dataset-resource-2" {
		t.Fatalf("Volume name = %s, want dataset-resource-2", name)
	}
	if n := count("volumes"); n != 3 {
		t.Fatalf("Volumes = %d, want the two pre-existing and the migrated one", n)
	}
	if n := count("generations"); n != 1 {
		t.Fatalf("Generations = %d after two runs, want 1", n)
	}
	if n := count("sandbox_volumes"); n != 1 {
		t.Fatalf("sandbox_volumes = %d after two runs, want 1", n)
	}

	if err := RevertResourcesFromVolumes(ctx, pool, blobs); err != nil {
		t.Fatal(err)
	}
	if n := count("volumes"); n != 2 {
		t.Fatalf("Volumes after rollback = %d, want the two pre-existing", n)
	}
	if n := count("generations"); n != 0 {
		t.Fatalf("Generations after rollback = %d, want 0", n)
	}
	if n := count("sandbox_volumes"); n != 0 {
		t.Fatalf("sandbox_volumes after rollback = %d, want 0", n)
	}
	if err := MigrateResourcesToVolumes(ctx, pool, blobs); err != nil {
		t.Fatalf("run after rollback: %v", err)
	}
	if n := count("volumes"); n != 3 {
		t.Fatalf("Volumes after re-running the migration = %d, want 3", n)
	}
	dropResourceSchema(t, ctx, pool, dbDSN, blobs)
}

// The head is the current ready version, or the latest ready one when the
// current is unavailable; versions a build context references are retained and
// unreferenced history is not; a Resource without a ready version becomes an
// empty Volume. A build context keeps its contexts/<name> path.
func TestMigrateResourcesToVolumesHeadAndRetention(t *testing.T) {
	dsn := os.Getenv("ORRERY_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("ORRERY_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	pool, dbDSN := scratchDatabaseAt(t, ctx, dsn, resourceMigrationVersion)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	user, build := uuid.New(), uuid.New()
	exec(`INSERT INTO users (id, name) VALUES ($1, 'alice')`, user)
	exec(`INSERT INTO sandboxes (id, owner_id, name, kind, snapshot_digest, cpu, memory, state)
		VALUES ($1, $2, 'build-1', 'build', 'sha256:x', 1, 1024, 'ready')`, build, user)
	resource, empty := uuid.New(), uuid.New()
	exec(`INSERT INTO resources (id, owner_id, name) VALUES ($1, $2, 'snap')`, resource, user)
	exec(`INSERT INTO resources (id, owner_id, name) VALUES ($1, $2, 'empty')`, empty, user)
	currentResource := uuid.New()
	exec(`INSERT INTO resources (id, owner_id, name) VALUES ($1, $2, 'current')`, currentResource, user)
	version := func(resourceID uuid.UUID, state string, age int) uuid.UUID {
		id := uuid.New()
		exec(`INSERT INTO resource_versions (id, resource_id, address, manifest_key, size, provenance, state, created_at)
			VALUES ($1, $2, $1::uuid::text, 'manifests/x/' || $1::uuid, 0, '{"source":"upload"}', $3,
			        now() - make_interval(secs => $4))`, id, resourceID, state, age)
		exec(`INSERT INTO resource_version_objects (version_id, sha256) VALUES ($1, $2)`, id, digestOf(id.String()))
		return id
	}
	historical := version(resource, "ready", 50)
	referenced := version(resource, "ready", 40)
	olderReady := version(resource, "ready", 30)
	latestReady := version(resource, "ready", 10)
	unavailable := version(resource, "unavailable", 1)
	exec(`UPDATE resources SET current_version_id = $2 WHERE id = $1`, resource, unavailable)
	// The current version is ready but older than the newest ready one: the
	// head is the current pointer, not the latest ready version.
	currentHead := version(currentResource, "ready", 20)
	newerReady := version(currentResource, "ready", 5)
	exec(`UPDATE resources SET current_version_id = $2 WHERE id = $1`, currentResource, currentHead)
	version(empty, "pending", 1)
	exec(`INSERT INTO sandbox_resources (sandbox_id, resource_version_id, mount) VALUES ($1, $2, 'ctx')`,
		build, referenced)

	blobs := newFakeGenerationStore()
	for _, id := range []uuid.UUID{historical, referenced, olderReady, latestReady, unavailable, currentHead, newerReady} {
		data, err := manifest.Canonical(manifest.Manifest{})
		if err != nil {
			t.Fatal(err)
		}
		if err := blobs.PutManifest(ctx, user.String(), id.String(), data); err != nil {
			t.Fatal(err)
		}
	}
	if err := MigrateResourcesToVolumes(ctx, pool, blobs); err != nil {
		t.Fatal(err)
	}

	var head *uuid.UUID
	if err := pool.QueryRow(ctx, `SELECT head_generation_id FROM volumes WHERE id = $1`, resource).Scan(&head); err != nil {
		t.Fatal(err)
	}
	if head == nil || *head != latestReady {
		t.Fatalf("head = %v, want the latest ready version %s", head, latestReady)
	}
	var emptyHead *uuid.UUID
	if err := pool.QueryRow(ctx, `SELECT head_generation_id FROM volumes WHERE id = $1`, empty).Scan(&emptyHead); err != nil {
		t.Fatal(err)
	}
	if emptyHead != nil {
		t.Fatalf("empty Volume head = %v, want none", emptyHead)
	}
	var currentHeadID *uuid.UUID
	if err := pool.QueryRow(ctx, `SELECT head_generation_id FROM volumes WHERE id = $1`, currentResource).
		Scan(&currentHeadID); err != nil {
		t.Fatal(err)
	}
	if currentHeadID == nil || *currentHeadID != currentHead {
		t.Fatalf("current Volume head = %v, want the current ready version %s, not the newest ready %s",
			currentHeadID, currentHead, newerReady)
	}
	migrated := map[uuid.UUID]bool{}
	rows, err := pool.Query(ctx, `SELECT id FROM generations`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		migrated[id] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if !migrated[latestReady] || !migrated[referenced] || !migrated[currentHead] {
		t.Fatalf("Generations = %v, want the heads and the build context version", migrated)
	}
	if migrated[historical] || migrated[olderReady] || migrated[unavailable] || migrated[newerReady] {
		t.Fatalf("Generations = %v, want unreferenced history and the non-current versions left alone", migrated)
	}
	var path string
	var pinned *uuid.UUID
	var mountMode string
	if err := pool.QueryRow(ctx, `SELECT path, generation_id, mode FROM sandbox_volumes WHERE sandbox_id = $1`, build).
		Scan(&path, &pinned, &mountMode); err != nil {
		t.Fatal(err)
	}
	if path != "contexts/ctx" || pinned == nil || *pinned != referenced || mountMode != VolumeModeReadOnly {
		t.Fatalf("build context mount = %s %v %s, want contexts/ctx %s ro", path, pinned, mountMode, referenced)
	}
	dropResourceSchema(t, ctx, pool, dbDSN, blobs)
}
