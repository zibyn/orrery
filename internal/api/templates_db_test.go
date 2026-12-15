package api

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/zibyn/orrery/internal/registry"
	"github.com/zibyn/orrery/internal/store"
)

// An import deleted while its copy was in flight still ends ready, so purge
// can find its digest, but never becomes current (#250).
func TestCommitImportLeavesATombstonedVersionNotCurrent(t *testing.T) {
	dsn := os.Getenv("ORRERY_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("ORRERY_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	pool, err := Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err := Migrate(ctx, pool, dsn, "", nil); err != nil {
		t.Fatal(err)
	}
	q := store.New(pool)
	s := &Server{pool: pool, q: q, log: slog.New(slog.DiscardHandler)}

	snap, err := q.CreateTemplate(ctx, store.CreateTemplateParams{ID: uuid.New(), Name: "imp-" + uuid.NewString()[:8]})
	if err != nil {
		t.Fatal(err)
	}
	importing := func() uuid.UUID {
		v, err := q.CreateTemplateVersion(ctx, store.CreateTemplateVersionParams{
			ID: uuid.New(), TemplateID: snap.ID, State: "building", Source: "import",
		})
		if err != nil {
			t.Fatal(err)
		}
		return v.ID
	}
	current := func() *uuid.UUID {
		got, err := q.GetTemplate(ctx, snap.ID)
		if err != nil {
			t.Fatal(err)
		}
		return got.CurrentVersionID
	}

	live := importing()
	if err := s.commitImport(ctx, live, snap.ID, "sha256:"+strings.Repeat("a", 64)); err != nil {
		t.Fatal(err)
	}
	if c := current(); c == nil || *c != live {
		t.Fatalf("current after a live import = %v, want %v", c, live)
	}

	deletedDigest := "sha256:" + strings.Repeat("b", 64)
	deleted := importing()
	if _, err := q.TombstoneTemplateVersion(ctx, store.TombstoneTemplateVersionParams{ID: deleted, TemplateID: snap.ID}); err != nil {
		t.Fatal(err)
	}
	if err := s.commitImport(ctx, deleted, snap.ID, deletedDigest); err != nil {
		t.Fatal(err)
	}
	if c := current(); c == nil || *c != live {
		t.Errorf("current after a tombstoned import = %v, want %v unchanged", c, live)
	}
	var state string
	var digest *string
	var tombstoned bool
	if err := pool.QueryRow(ctx, `SELECT state, digest, deleted_at IS NOT NULL FROM template_versions WHERE id = $1`,
		deleted).Scan(&state, &digest, &tombstoned); err != nil {
		t.Fatal(err)
	}
	if state != "ready" || digest == nil || *digest != deletedDigest || !tombstoned {
		t.Errorf("tombstoned import = state %s digest %v tombstoned %v, want ready, its digest, still tombstoned",
			state, digest, tombstoned)
	}
}

// purgeTestServer opens the test database, or skips without one.
func purgeTestServer(t *testing.T) (*Server, *store.Queries) {
	t.Helper()
	dsn := os.Getenv("ORRERY_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("ORRERY_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	pool, err := Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err := Migrate(ctx, pool, dsn, "", nil); err != nil {
		t.Fatal(err)
	}
	q := store.New(pool)
	return &Server{pool: pool, q: q, log: slog.New(slog.DiscardHandler)}, q
}

// readyVersion commits an import of digest into snap and returns its row.
func readyVersion(t *testing.T, s *Server, q *store.Queries, snap uuid.UUID, digest string) store.TemplateVersion {
	t.Helper()
	ctx := context.Background()
	v, err := q.CreateTemplateVersion(ctx, store.CreateTemplateVersionParams{
		ID: uuid.New(), TemplateID: snap, State: "building", Source: "import",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.commitImport(ctx, v.ID, snap, digest); err != nil {
		t.Fatal(err)
	}
	v, err = q.GetTemplateVersionByID(ctx, v.ID)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// A tombstoned version keeps its manifest and row while an import into the
// same Template is in flight: the import has no digest yet and may be copying
// the same one (#251).
func TestTemplateVersionGarbageWaitsForBuildingImport(t *testing.T) {
	s, q := purgeTestServer(t)
	ctx := context.Background()
	snap, err := q.CreateTemplate(ctx, store.CreateTemplateParams{ID: uuid.New(), Name: "gc-" + uuid.NewString()[:8]})
	if err != nil {
		t.Fatal(err)
	}
	digest := "sha256:" + strings.Repeat("c", 64)
	old := readyVersion(t, s, q, snap.ID, digest)
	readyVersion(t, s, q, snap.ID, "sha256:"+strings.Repeat("d", 64)) // takes current
	if _, err := q.TombstoneTemplateVersion(ctx, store.TombstoneTemplateVersionParams{ID: old.ID, TemplateID: snap.ID}); err != nil {
		t.Fatal(err)
	}
	inflight, err := q.CreateTemplateVersion(ctx, store.CreateTemplateVersionParams{
		ID: uuid.New(), TemplateID: snap.ID, State: "building", Source: "import",
	})
	if err != nil {
		t.Fatal(err)
	}
	repo := registry.Repo(snap.ID, platformName(snap))
	if removable, _, err := s.templateVersionGarbage(ctx, repo, old); err != nil || removable {
		t.Fatalf("garbage during an import = removable %v, err %v; want kept", removable, err)
	}
	if _, err := q.MarkTemplateVersionFailed(ctx, store.MarkTemplateVersionFailedParams{
		ID: inflight.ID, Cause: strPtr("import_failed"),
	}); err != nil {
		t.Fatal(err)
	}
	if removable, manifest, err := s.templateVersionGarbage(ctx, repo, old); err != nil || !removable || !manifest {
		t.Fatalf("garbage after the import = removable %v manifest %v, err %v; want both", removable, manifest, err)
	}
}

// A queued build Sandbox pins its base digest, so the version stays
// referenced until the build is done (#251).
func TestTemplateReferencesCountUnfinishedBuildSandbox(t *testing.T) {
	s, q := purgeTestServer(t)
	ctx := context.Background()
	owner := uuid.New()
	if _, err := s.pool.Exec(ctx, `INSERT INTO users (id, name) VALUES ($1, $2)`, owner, "u-"+owner.String()); err != nil {
		t.Fatal(err)
	}
	snap, err := q.CreateTemplate(ctx, store.CreateTemplateParams{ID: uuid.New(), Name: "ref-" + uuid.NewString()[:8]})
	if err != nil {
		t.Fatal(err)
	}
	base := readyVersion(t, s, q, snap.ID, "sha256:"+strings.Repeat("e", 64))
	readyVersion(t, s, q, snap.ID, "sha256:"+strings.Repeat("f", 64)) // base is no longer current
	repo := registry.Repo(snap.ID, platformName(snap))
	build := uuid.New()
	if _, err := q.CreateBuildSandbox(ctx, store.CreateBuildSandboxParams{
		ID: build, OwnerID: owner, Name: "build-" + build.String(),
		TemplateDigest: registry.Ref("registry.test", repo, *base.Digest), Cpu: 1, Memory: 1 << 30,
	}); err != nil {
		t.Fatal(err)
	}
	if removable, _, err := s.templateVersionGarbage(ctx, repo, base); err != nil || removable {
		t.Fatalf("garbage under a pending build = removable %v, err %v; want kept", removable, err)
	}
	if _, err := q.MarkBuildSandboxDone(ctx, build); err != nil {
		t.Fatal(err)
	}
	if removable, manifest, err := s.templateVersionGarbage(ctx, repo, base); err != nil || !removable || !manifest {
		t.Fatalf("garbage after the build = removable %v manifest %v, err %v; want both", removable, manifest, err)
	}
}

// A source registry that accepts the connection but never answers fails the
// import with unavailable once the resolve timeout passes, well before the
// client gives up (#255).
func TestImportResolveTimesOutAsUnavailable(t *testing.T) {
	s, q := purgeTestServer(t)
	s.cfg.RegistryPushAddr = "127.0.0.1:1"
	old := importResolveTimeout
	importResolveTimeout = 200 * time.Millisecond
	t.Cleanup(func() { importResolveTimeout = old })

	release := make(chan struct{})
	hung := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(hung.Close)
	t.Cleanup(func() { close(release) })

	ctx := context.Background()
	user, err := q.CreateMachineUser(ctx, store.CreateMachineUserParams{ID: uuid.New(), Name: "imp-" + uuid.NewString()})
	if err != nil {
		t.Fatal(err)
	}
	snap, err := q.CreateTemplate(ctx, store.CreateTemplateParams{ID: uuid.New(), OwnerID: &user.ID, Name: "imp-" + uuid.NewString()[:8]})
	if err != nil {
		t.Fatal(err)
	}
	ref := strings.TrimPrefix(hung.URL, "http://") + "/hung/image:latest"
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"import":{"ref":"`+ref+`"}}`))
	req.SetPathValue("id", snap.ID.String())
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		s.handleCreateTemplateVersion(rec, req, &principal{user: user})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("import still resolving after 5s")
	}
	var problem struct{ Code, Detail string }
	if err := json.Unmarshal(rec.Body.Bytes(), &problem); err != nil {
		t.Fatalf("decode %s: %v", rec.Body, err)
	}
	if rec.Code != http.StatusServiceUnavailable || problem.Code != "unavailable" || !strings.Contains(problem.Detail, "registry") {
		t.Fatalf("import = %d %s, want 503 unavailable naming the registry", rec.Code, rec.Body)
	}
}

// POST /templates accepts a description and every Template response carries
// description/default/default_gpu (api.md §3).
func TestTemplateCreateAndReadMetadata(t *testing.T) {
	a := newVolumeAPI(t)
	createdResp := a.do(http.MethodPost, "/templates", map[string]any{
		"name": "meta-" + uuid.NewString()[:8], "description": "runs the test suite",
	})
	createdResp.want(t, http.StatusCreated)
	created := want[map[string]any](t, createdResp, http.StatusCreated)
	if created["description"] != "runs the test suite" {
		t.Fatalf("created description = %v, want the submitted text", created["description"])
	}
	for _, field := range []string{"description", "default", "default_gpu"} {
		if _, ok := created[field]; !ok {
			t.Fatalf("created Template response lacks %q: %s", field, createdResp.body)
		}
	}
	if created["default"] != false || created["default_gpu"] != false {
		t.Fatalf("user Template roles = default %v, default_gpu %v; want false, false", created["default"], created["default_gpu"])
	}
	id, _ := created["id"].(string)
	name, _ := created["name"].(string)

	got := want[map[string]any](t, a.do(http.MethodGet, "/templates/"+id, nil), http.StatusOK)
	if got["description"] != "runs the test suite" || got["default"] != false || got["default_gpu"] != false {
		t.Fatalf("GET Template = %v, want the description and both roles false", got)
	}

	list := want[map[string]any](t, a.do(http.MethodGet, "/templates", nil), http.StatusOK)
	items, _ := list["items"].([]any)
	found := false
	for _, raw := range items {
		item, _ := raw.(map[string]any)
		if item["id"] != id {
			continue
		}
		found = true
		if item["name"] != name || item["description"] != "runs the test suite" ||
			item["default"] != false || item["default_gpu"] != false {
			t.Fatalf("listed Template = %v, want description and roles", item)
		}
	}
	if !found {
		t.Fatalf("created Template %s missing from GET /templates: %s", id, list)
	}
}

// description is trimmed and bounded to 1024 characters after trimming
// (api.md §3).
func TestTemplateDescriptionValidation(t *testing.T) {
	a := newVolumeAPI(t)
	create := func(description string) resp {
		return a.do(http.MethodPost, "/templates", map[string]any{
			"name": "desc-" + uuid.NewString()[:8], "description": description,
		})
	}

	trimmed := want[map[string]any](t, create("  padded text  "), http.StatusCreated)
	if trimmed["description"] != "padded text" {
		t.Fatalf("trimmed description = %q, want %q", trimmed["description"], "padded text")
	}
	empty := want[map[string]any](t, create("   "), http.StatusCreated)
	if empty["description"] != "" {
		t.Fatalf("whitespace-only description = %q, want empty", empty["description"])
	}
	atLimit := strings.Repeat("模", 1024) // characters, not bytes
	created := want[map[string]any](t, create(atLimit), http.StatusCreated)
	if created["description"] != atLimit {
		t.Fatalf("1024-character description was not stored unchanged")
	}
	tooLong := a.do(http.MethodPost, "/templates", map[string]any{
		"name": "desc-" + uuid.NewString()[:8], "description": strings.Repeat("x", 1025),
	})
	tooLong.want(t, http.StatusBadRequest)
	if code := problemCode(tooLong.body); code != "invalid_request" {
		t.Fatalf("overlong description problem = %q, want invalid_request", code)
	}
}

// Postgres text rejects zero bytes, so a NUL in the name or description is a
// request error, not a server failure (api.md §3).
func TestTemplateRejectsNULCharacters(t *testing.T) {
	a := newVolumeAPI(t)
	for _, tc := range []struct {
		name string
		body map[string]any
	}{
		{"description", map[string]any{"name": "nul-" + uuid.NewString()[:8], "description": "bad\x00description"}},
		{"name", map[string]any{"name": "nul\x00-" + uuid.NewString()[:8]}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := a.do(http.MethodPost, "/templates", tc.body)
			resp.want(t, http.StatusBadRequest)
			if code := problemCode(resp.body); code != "invalid_request" {
				t.Fatalf("NUL %s problem = %q, want invalid_request", tc.name, code)
			}
		})
	}
}

// Only a platform Template whose name matches the configured default or
// default_gpu role is marked true; user Templates are always false (api.md §3).
func TestTemplateDefaultRoles(t *testing.T) {
	a := newVolumeAPI(t)
	suffix := uuid.NewString()[:8]
	cpuName, gpuName, otherName := "cpu-"+suffix, "gpu-"+suffix, "other-"+suffix
	a.s.cfg.DefaultTemplate = cpuName
	a.s.cfg.DefaultGPUTemplate = gpuName

	create := func(owner *uuid.UUID, name string) string {
		t.Helper()
		id, err := uuid.NewV7()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := a.s.q.CreateTemplate(a.ctx, store.CreateTemplateParams{
			ID: id, OwnerID: owner, Name: name,
		}); err != nil {
			t.Fatal(err)
		}
		return id.String()
	}
	cpuID := create(nil, cpuName)
	gpuID := create(nil, gpuName)
	otherID := create(nil, otherName)
	userID := create(&a.user, cpuName)

	for _, tc := range []struct {
		name          string
		id            string
		def, defGPU   bool
	}{
		{"cpu default", cpuID, true, false},
		{"gpu default", gpuID, false, true},
		{"other platform", otherID, false, false},
		{"user with the default name", userID, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			item := want[map[string]any](t, a.do(http.MethodGet, "/templates/"+tc.id, nil), http.StatusOK)
			if item["default"] != tc.def || item["default_gpu"] != tc.defGPU {
				t.Fatalf("roles = default %v, default_gpu %v; want %v, %v", item["default"], item["default_gpu"], tc.def, tc.defGPU)
			}
		})
	}

	list := want[map[string]any](t, a.do(http.MethodGet, "/templates", nil), http.StatusOK)
	byID := map[string]map[string]any{}
	items, _ := list["items"].([]any)
	for _, raw := range items {
		item, _ := raw.(map[string]any)
		id, _ := item["id"].(string)
		byID[id] = item
	}
	for id, wantDef := range map[string][2]bool{
		cpuID: {true, false}, gpuID: {false, true}, otherID: {false, false}, userID: {false, false},
	} {
		item := byID[id]
		if item == nil {
			t.Fatalf("Template %s missing from list", id)
		}
		if item["default"] != wantDef[0] || item["default_gpu"] != wantDef[1] {
			t.Fatalf("listed Template %s roles = %v, %v; want %v, %v", id, item["default"], item["default_gpu"], wantDef[0], wantDef[1])
		}
	}
}

// platform_templates parses descriptions; startup import creates platform
// Templates with their description and updates an existing Template's
// description even when the current digest did not change (defaults.md).
func TestPlatformTemplateDescriptionSync(t *testing.T) {
	s, q := purgeTestServer(t)
	ctx := context.Background()
	suffix := uuid.NewString()[:8]
	updateName, createName := "update-"+suffix, "create-"+suffix
	digest := "sha256:" + strings.Repeat("a", 64)
	createdDigest := "sha256:" + strings.Repeat("b", 64)

	existingID, versionID := uuid.New(), uuid.New()
	if _, err := q.CreateTemplate(ctx, store.CreateTemplateParams{
		ID: existingID, Name: updateName, Description: "old description",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := q.CreateTemplateVersion(ctx, store.CreateTemplateVersionParams{
		ID: versionID, TemplateID: existingID, Digest: &digest, State: "ready", Source: "import",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := q.SetTemplateCurrentVersion(ctx, store.SetTemplateCurrentVersionParams{
		ID: existingID, VersionID: &versionID,
	}); err != nil {
		t.Fatal(err)
	}

	writeConfigYAML(t, `
database: {host: postgres, user: orrery, password: secret, name: orrery}
s3: {secret_key: s3-secret}
registry: {addr: registry.test}
platform_templates:
  - {name: `+updateName+`, ref: alpine@`+digest+`, description: "new description", default: true}
  - {name: `+createName+`, ref: 127.0.0.1:1/image@`+createdDigest+`, description: "created description"}
`+testOIDCYAML)
	cfg, err := LoadConfig(discardLogger())
	if err != nil {
		t.Fatalf("LoadConfig with descriptions: %v", err)
	}
	s.cfg = cfg
	s.importPlatformTemplates(ctx)

	got, err := q.GetTemplateIncludingDeleted(ctx, existingID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Description != "new description" {
		t.Fatalf("existing platform Template description = %q, want the configured one", got.Description)
	}
	if got.CurrentVersionID == nil || *got.CurrentVersionID != versionID {
		t.Fatalf("current version = %v, want the unchanged %s", got.CurrentVersionID, versionID)
	}
	versions, err := q.ListTemplateVersions(ctx, store.ListTemplateVersionsParams{
		TemplateID: existingID, Limit: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(versions) != 1 {
		t.Fatalf("versions after a digest-unchanged startup sync = %d, want the original one", len(versions))
	}

	// A second startup is idempotent as well.
	s.importPlatformTemplates(ctx)
	versions, err = q.ListTemplateVersions(ctx, store.ListTemplateVersionsParams{
		TemplateID: existingID, Limit: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(versions) != 1 {
		t.Fatalf("versions after a repeated startup sync = %d, want 1", len(versions))
	}

	created, err := q.GetPlatformTemplateByName(ctx, createName)
	if err != nil {
		t.Fatalf("configured platform Template was not created: %v", err)
	}
	if created.Description != "created description" {
		t.Fatalf("created platform Template description = %q, want the configured one", created.Description)
	}
}

// Sandbox creation accepts `template` (TemplateVersion id or Template name, own
// first then platform), resolves an omitted one from default_gpu/default, and
// returns the pin in the `template` field (api.md §3).
func TestSandboxTemplateFieldAndResolution(t *testing.T) {
	a := newVolumeAPI(t)
	a.s.cfg.RegistryAddr = "registry.test"
	suffix := uuid.NewString()[:8]
	defName, gpuName := "def-"+suffix, "gpu-"+suffix
	ownName, platName, sharedName := "own-"+suffix, "plat-"+suffix, "shared-"+suffix
	a.s.cfg.DefaultTemplate = defName
	a.s.cfg.DefaultGPUTemplate = gpuName
	if _, err := a.s.pool.Exec(a.ctx, `UPDATE users SET gpu_quota = 10 WHERE id = $1`, a.user); err != nil {
		t.Fatal(err)
	}
	type made struct {
		template store.Template
		version  store.TemplateVersion
		digest   string
	}
	makeTemplate := func(owner *uuid.UUID, name, letter string) made {
		t.Helper()
		id, err := uuid.NewV7()
		if err != nil {
			t.Fatal(err)
		}
		tpl, err := a.s.q.CreateTemplate(a.ctx, store.CreateTemplateParams{ID: id, OwnerID: owner, Name: name})
		if err != nil {
			t.Fatal(err)
		}
		digest := "sha256:" + strings.Repeat(letter, 64)
		vid, err := uuid.NewV7()
		if err != nil {
			t.Fatal(err)
		}
		ver, err := a.s.q.CreateTemplateVersion(a.ctx, store.CreateTemplateVersionParams{
			ID: vid, TemplateID: tpl.ID, Digest: &digest, State: "ready", Source: "import",
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := a.s.q.SetTemplateCurrentVersion(a.ctx, store.SetTemplateCurrentVersionParams{
			ID: tpl.ID, VersionID: &vid,
		}); err != nil {
			t.Fatal(err)
		}
		return made{tpl, ver, digest}
	}
	defTemplate := makeTemplate(nil, defName, "a")
	gpuTemplate := makeTemplate(nil, gpuName, "b")
	ownTemplate := makeTemplate(&a.user, ownName, "c")
	platTemplate := makeTemplate(nil, platName, "d")
	ownShared := makeTemplate(&a.user, sharedName, "e")
	makeTemplate(nil, sharedName, "f")

	pin := func(repo, digest string) string { return "registry.test/" + repo + "@" + digest }
	create := func(body map[string]any) map[string]any {
		t.Helper()
		body["cpu"] = 1
		body["memory"] = 1 << 20
		got := want[map[string]any](t, a.do(http.MethodPost, "/sandboxes", body), http.StatusCreated)
		if _, old := got["snapshot"]; old {
			t.Fatalf("Sandbox response still carries snapshot: %v", got)
		}
		return got
	}

	omitted := create(map[string]any{})
	if omitted["template"] != pin("platform/"+defName, defTemplate.digest) {
		t.Fatalf("omitted template = %v, want the default Template pin", omitted["template"])
	}
	byPlatformName := create(map[string]any{"template": platName})
	if byPlatformName["template"] != pin("platform/"+platName, platTemplate.digest) {
		t.Fatalf("platform Template by name = %v", byPlatformName["template"])
	}
	byOwnName := create(map[string]any{"template": ownName})
	if byOwnName["template"] != pin("templates/"+ownTemplate.template.ID.String(), ownTemplate.digest) {
		t.Fatalf("own Template by name = %v", byOwnName["template"])
	}
	bySharedName := create(map[string]any{"template": sharedName})
	if bySharedName["template"] != pin("templates/"+ownShared.template.ID.String(), ownShared.digest) {
		t.Fatalf("own Template takes precedence over platform Template with the same name: %v", bySharedName["template"])
	}
	byVersionID := create(map[string]any{"template": ownTemplate.version.ID.String()})
	if byVersionID["template"] != pin("templates/"+ownTemplate.template.ID.String(), ownTemplate.digest) {
		t.Fatalf("TemplateVersion id = %v", byVersionID["template"])
	}
	byGPUDefault := create(map[string]any{"gpu": map[string]any{"count": 1}})
	if byGPUDefault["template"] != pin("platform/"+gpuName, gpuTemplate.digest) {
		t.Fatalf("GPU default template = %v, want %s", byGPUDefault["template"], gpuName)
	}
	a.s.cfg.DefaultGPUTemplate = ""
	byGPUFallback := create(map[string]any{"gpu": map[string]any{"count": 1}})
	if byGPUFallback["template"] != pin("platform/"+defName, defTemplate.digest) {
		t.Fatalf("GPU without default_gpu = %v, want fallback to default", byGPUFallback["template"])
	}

	oldField := a.do(http.MethodPost, "/sandboxes", map[string]any{
		"cpu": 1, "memory": 1 << 20, "snapshot": ownTemplate.version.ID.String(),
	})
	oldField.want(t, http.StatusBadRequest)
	if code := problemCode(oldField.body); code != "invalid_request" {
		t.Fatalf("old snapshot field problem = %q, want invalid_request", code)
	}
}

// runtime: local rejects a template with 422 unsupported and the detail no
// longer mentions the old Snapshot name (api.md §3).
func TestSandboxLocalRejectsTemplate(t *testing.T) {
	a := newVolumeAPI(t)
	r := a.do(http.MethodPost, "/sandboxes", map[string]any{
		"runtime": "local", "template": "anything", "cpu": 1, "memory": 1 << 20,
	})
	r.want(t, http.StatusUnprocessableEntity)
	if code := problemCode(r.body); code != "unsupported" {
		t.Fatalf("problem code = %q, want unsupported", code)
	}
	if detail := problemDetail(r.body); strings.Contains(detail, "Snapshot") {
		t.Fatalf("detail still names Snapshot: %q", detail)
	}
}
