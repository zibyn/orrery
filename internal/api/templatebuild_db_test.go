package api

import (
	"encoding/json"
	"maps"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	nodev1 "github.com/zibyn/orrery/gen/node/v1"
	"github.com/zibyn/orrery/internal/store"
)

// newBuildAPI is the Volume API harness with the build deployment limits set.
func newBuildAPI(t *testing.T) *volumeAPI {
	t.Helper()
	a := newVolumeAPI(t)
	a.s.cfg.RegistryAddr = "registry.test"
	a.s.cfg.BuildCPU = 1
	a.s.cfg.BuildMemory = 1 << 30
	a.s.cfg.BuildTimeout = time.Minute
	return a
}

// createTemplateFor creates a Template owned by the harness User.
func (a *volumeAPI) createTemplateFor(t *testing.T) store.Template {
	t.Helper()
	snap, err := a.s.q.CreateTemplate(a.ctx, store.CreateTemplateParams{
		ID: uuid.New(), OwnerID: &a.user, Name: "build-" + uuid.NewString()[:8],
	})
	if err != nil {
		t.Fatal(err)
	}
	return snap
}

// startBuildContexts posts a build whose named contexts are Volume references.
func (a *volumeAPI) startBuildContexts(templateID string, contexts map[string]string) resp {
	return a.do(http.MethodPost, "/templates/"+templateID+"/versions", map[string]any{
		"build": map[string]any{"dockerfile": "FROM scratch\nRUN true\n", "contexts": contexts},
	})
}

// buildTemplate derives the BuildTemplate the Reconciler would send for version.
func (a *volumeAPI) buildTemplate(t *testing.T, versionID uuid.UUID) *nodev1.BuildTemplate {
	t.Helper()
	rows, err := a.s.q.ListBuildRuns(a.ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if row.TemplateVersion.ID != versionID {
			continue
		}
		cmd, err := a.s.reconcile.buildCommand(a.ctx, row)
		if err != nil {
			t.Fatal(err)
		}
		return cmd
	}
	t.Fatalf("no build run for version %s", versionID)
	return nil
}

// buildCommand derives the BuildTemplate contexts the Reconciler would send for version.
func (a *volumeAPI) buildCommand(t *testing.T, versionID uuid.UUID) (contexts []struct {
	Name         string
	VolumeID     string
	GenerationID string
}) {
	t.Helper()
	cmd := a.buildTemplate(t, versionID)
	for _, c := range cmd.GetContexts() {
		contexts = append(contexts, struct {
			Name         string
			VolumeID     string
			GenerationID string
		}{c.GetName(), c.GetVolumeId(), c.GetGenerationId()})
	}
	return contexts
}

// A build context names a Volume: the build pins that Volume's head Generation
// read-only at contexts/<name> and hands it to the Agent as the named context.
func TestBuildContextPinsVolumeGeneration(t *testing.T) {
	a := newBuildAPI(t)
	volume := a.createVolumeMode("assets", VolumeModeReadOnly)
	head := a.commitVolume(volume.ID, a.fixtureTree())

	snap := a.createTemplateFor(t)
	version := want[templateVersionDTO](t, a.startBuildContexts(snap.ID.String(), map[string]string{"ctx": "assets"}), http.StatusCreated)
	if version.BuildSandboxID == nil {
		t.Fatalf("build version = %+v, want build_sandbox_id", version)
	}

	mounts, err := a.s.q.ListSandboxVolumeMounts(a.ctx, uuid.MustParse(*version.BuildSandboxID))
	if err != nil {
		t.Fatal(err)
	}
	if len(mounts) != 1 {
		t.Fatalf("build sandbox Volumes = %+v, want one context mount", mounts)
	}
	mount := mounts[0]
	if mount.Path != "contexts/ctx" || mount.Mode != VolumeModeReadOnly {
		t.Fatalf("context mount = %+v, want path contexts/ctx mode ro", mount)
	}
	if mount.GenerationID == nil || *mount.GenerationID != head {
		t.Fatalf("context Generation = %v, want the pinned head %s", mount.GenerationID, head)
	}

	contexts := a.buildCommand(t, uuid.MustParse(version.ID))
	if len(contexts) != 1 {
		t.Fatalf("BuildTemplate contexts = %+v, want one", contexts)
	}
	if contexts[0].Name != "ctx" || contexts[0].VolumeID != volume.ID || contexts[0].GenerationID != head.String() {
		t.Fatalf("BuildTemplate context = %+v, want ctx/%s/%s", contexts[0], volume.ID, head)
	}
}

// A build context accepts a read-only Volume even while Sandboxes read it, and
// a write-only Volume only while no Sandbox holds it.
func TestBuildContextAdmissionModes(t *testing.T) {
	a := newBuildAPI(t)
	snap := a.createTemplateFor(t)

	ro := a.createVolumeMode("shared", VolumeModeReadOnly)
	a.commitVolume(ro.ID, a.fixtureTree())
	a.createSandbox(mountReq{ro.ID, "/data"}).want(t, http.StatusCreated)
	a.startBuildContexts(snap.ID.String(), map[string]string{"ctx": "shared"}).want(t, http.StatusCreated)

	rw := a.createVolumeMode("exclusive", VolumeModeReadWrite)
	a.commitVolume(rw.ID, a.fixtureTree())
	a.createSandbox(mountReq{rw.ID, "/rw"}).want(t, http.StatusCreated)
	held := a.startBuildContexts(snap.ID.String(), map[string]string{"ctx": "exclusive"})
	held.want(t, http.StatusConflict)
	if code := problemCode(held.body); code != "conflict" {
		t.Fatalf("held write-only context problem = %q, want conflict: %s", code, held.body)
	}

	// An unheld write-only Volume is safe: the build pins its head.
	a.createVolumeMode("free", VolumeModeReadWrite)
	a.startBuildContexts(snap.ID.String(), map[string]string{"ctx": "free"}).want(t, http.StatusCreated)
}

// A build keeps the Generation it pinned when it was admitted; a later write
// moves only the next build's pin.
func TestBuildContextPinsGenerationAgainstLaterWrites(t *testing.T) {
	a := newBuildAPI(t)
	volume := a.createVolumeMode("data", VolumeModeReadOnly)
	head1 := a.commitVolume(volume.ID, a.fixtureTree())
	snap := a.createTemplateFor(t)
	first := want[templateVersionDTO](t, a.startBuildContexts(snap.ID.String(), map[string]string{"ctx": "data"}), http.StatusCreated)

	head2 := a.commitVolume(volume.ID, a.fixtureTree())
	if contexts := a.buildCommand(t, uuid.MustParse(first.ID)); contexts[0].GenerationID != head1.String() {
		t.Fatalf("running build reads Generation %s, want the pinned %s", contexts[0].GenerationID, head1)
	}

	second := want[templateVersionDTO](t, a.startBuildContexts(snap.ID.String(), map[string]string{"ctx": "data"}), http.StatusCreated)
	if contexts := a.buildCommand(t, uuid.MustParse(second.ID)); contexts[0].GenerationID != head2.String() {
		t.Fatalf("next build reads Generation %s, want the new head %s", contexts[0].GenerationID, head2)
	}
}

// `resource[@version]` is gone: an '@' is part of the Volume name, so a name
// that only resolved before by splitting the suffix is now not found.
func TestBuildContextRejectsVersionSuffix(t *testing.T) {
	a := newBuildAPI(t)
	a.createVolumeMode("assets", VolumeModeReadOnly)
	snap := a.createTemplateFor(t)
	r := a.startBuildContexts(snap.ID.String(), map[string]string{"ctx": "assets@" + uuid.NewString()})
	r.want(t, http.StatusNotFound)
}

// A build with a base receives the effective Dockerfile as FROM base followed
// by the user's steps; the base digest still pins the resolved Template.
func TestBuildComposesBaseFromBeforeSteps(t *testing.T) {
	a := newBuildAPI(t)
	baseVersionID := a.readyTemplateVersion(a.user)
	snap := a.createTemplateFor(t)
	steps := "RUN true\nCOPY . /app\n"
	version := want[templateVersionDTO](t, a.do(http.MethodPost, "/templates/"+snap.ID.String()+"/versions", map[string]any{
		"build": map[string]any{"dockerfile": steps, "base": baseVersionID},
	}), http.StatusCreated)

	cmd := a.buildTemplate(t, uuid.MustParse(version.ID))
	if got := cmd.GetDockerfile(); got != "FROM base\n"+steps {
		t.Fatalf("BuildTemplate.Dockerfile = %q, want FROM base + steps", got)
	}
	baseVersion, err := a.s.q.GetTemplateVersionByID(a.ctx, uuid.MustParse(baseVersionID))
	if err != nil {
		t.Fatal(err)
	}
	baseTemplate, err := a.s.q.GetTemplate(a.ctx, baseVersion.TemplateID)
	if err != nil {
		t.Fatal(err)
	}
	wantDigest := "registry.test/templates/" + baseTemplate.ID.String() + "@sha256:" + strings.Repeat("a", 64)
	if got := cmd.GetBaseDigest(); got != wantDigest {
		t.Fatalf("BuildTemplate.BaseDigest = %q, want %q", got, wantDigest)
	}
}

// Without a base the user's Dockerfile is sent unchanged and no base digest is set.
func TestBuildWithoutBaseSendsDockerfileUnchanged(t *testing.T) {
	a := newBuildAPI(t)
	snap := a.createTemplateFor(t)
	dockerfile := "FROM scratch\nRUN true\n"
	version := want[templateVersionDTO](t, a.do(http.MethodPost, "/templates/"+snap.ID.String()+"/versions", map[string]any{
		"build": map[string]any{"dockerfile": dockerfile},
	}), http.StatusCreated)

	cmd := a.buildTemplate(t, uuid.MustParse(version.ID))
	if got := cmd.GetDockerfile(); got != dockerfile {
		t.Fatalf("BuildTemplate.Dockerfile = %q, want %q", got, dockerfile)
	}
	if got := cmd.GetBaseDigest(); got != "" {
		t.Fatalf("BuildTemplate.BaseDigest = %q, want empty", got)
	}
}

// Every RUN --mount=type=secret id must be mapped and every mapping must be
// referenced; mismatches fail before Secret resolution.
func TestBuildRejectsSecretMappingMismatch(t *testing.T) {
	a := newBuildAPI(t)
	snap := a.createTemplateFor(t)
	a.do(http.MethodPut, "/secrets/token", map[string]string{"value": "s3cret"}).want(t, http.StatusCreated)
	withSecret := "FROM scratch\nRUN --mount=type=secret,id=token cat /run/secrets/token\n"
	tests := []struct {
		name  string
		build map[string]any
	}{
		{"missing mapping", map[string]any{"dockerfile": withSecret}},
		{"empty mapping value", map[string]any{"dockerfile": withSecret, "secrets": map[string]string{"token": ""}}},
		{"unreferenced mapping", map[string]any{"dockerfile": withSecret, "secrets": map[string]string{"token": "token", "extra": "token"}}},
		{"mapping without reference", map[string]any{"dockerfile": "FROM scratch\n", "secrets": map[string]string{"token": "token"}}},
		{"invalid referenced id", map[string]any{"dockerfile": "FROM scratch\nRUN --mount=type=secret,id=base true\n", "secrets": map[string]string{"base": "token"}}},
		{"nonexistent Secret", map[string]any{"dockerfile": withSecret, "secrets": map[string]string{"token": "missing"}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := a.do(http.MethodPost, "/templates/"+snap.ID.String()+"/versions", map[string]any{"build": tc.build})
			r.want(t, http.StatusBadRequest)
			if code := problemCode(r.body); code != "invalid_request" {
				t.Fatalf("problem code = %q, want invalid_request: %s", code, r.body)
			}
		})
	}
}

// BuildTemplate.Secrets carries only the referenced mappings, decrypted by the
// Control Plane; the Audit Record keeps the distinct Secret names.
func TestBuildSendsReferencedSecretsAndAuditsNames(t *testing.T) {
	a := newBuildAPI(t)
	snap := a.createTemplateFor(t)
	a.do(http.MethodPut, "/secrets/token", map[string]string{"value": "s3cret"}).want(t, http.StatusCreated)
	a.do(http.MethodPut, "/secrets/npm-token", map[string]string{"value": "npm-val"}).want(t, http.StatusCreated)
	dockerfile := "FROM scratch\nRUN --mount=type=secret,id=token --mount=type=secret,target=/root/.npmrc,id=npm cat /run/secrets/token\n"
	version := want[templateVersionDTO](t, a.do(http.MethodPost, "/templates/"+snap.ID.String()+"/versions", map[string]any{
		"build": map[string]any{
			"dockerfile": dockerfile,
			"secrets":    map[string]string{"token": "token", "npm": "npm-token"},
		},
	}), http.StatusCreated)

	cmd := a.buildTemplate(t, uuid.MustParse(version.ID))
	got := map[string]string{}
	for _, secret := range cmd.GetSecrets() {
		got[secret.GetId()] = secret.GetValue()
	}
	wantSecrets := map[string]string{"token": "s3cret", "npm": "npm-val"}
	if !maps.Equal(got, wantSecrets) {
		t.Fatalf("BuildTemplate.Secrets = %v, want %v", got, wantSecrets)
	}

	var raw []byte
	if err := a.s.pool.QueryRow(a.ctx,
		`SELECT detail FROM audit_records WHERE target_type = 'template' AND target_id = $1 AND action = 'template.version.create' ORDER BY id DESC LIMIT 1`,
		snap.ID.String(),
	).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var detail struct {
		Secrets []string `json:"secrets"`
	}
	if err := json.Unmarshal(raw, &detail); err != nil {
		t.Fatal(err)
	}
	if strings.Join(detail.Secrets, ",") != "npm-token,token" {
		t.Fatalf("audit secrets = %v, want [npm-token token]", detail.Secrets)
	}
}

// base and FROM must not both appear, one of them must, and the detail names
// the violated rule.
func TestBuildRejectsBaseFromMismatch(t *testing.T) {
	a := newBuildAPI(t)
	baseVersionID := a.readyTemplateVersion(a.user)
	snap := a.createTemplateFor(t)
	tests := []struct {
		name   string
		build  map[string]any
		detail string
	}{
		{"base with FROM", map[string]any{"dockerfile": "FROM base\nRUN true\n", "base": baseVersionID}, "must not contain FROM"},
		{"no base with no FROM", map[string]any{"dockerfile": "RUN true\n"}, "must contain at least one FROM"},
		{"blank dockerfile", map[string]any{"dockerfile": " \n"}, "dockerfile is required"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := a.do(http.MethodPost, "/templates/"+snap.ID.String()+"/versions", map[string]any{"build": tc.build})
			r.want(t, http.StatusBadRequest)
			if code := problemCode(r.body); code != "invalid_request" {
				t.Fatalf("problem code = %q, want invalid_request: %s", code, r.body)
			}
			if detail := problemDetail(r.body); !strings.Contains(detail, tc.detail) {
				t.Fatalf("problem detail = %q, want containing %q", detail, tc.detail)
			}
		})
	}
}
