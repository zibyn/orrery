//go:build e2e

package e2e

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type templateView struct {
	ID               string  `json:"id"`
	OwnerID          *string `json:"owner_id"`
	Name             string  `json:"name"`
	Description      string  `json:"description"`
	Default          bool    `json:"default"`
	DefaultGPU       bool    `json:"default_gpu"`
	CurrentVersionID *string `json:"current_version_id"`
}

type templateVersionView struct {
	ID          string          `json:"id"`
	TemplateID  string          `json:"template_id"`
	Digest      *string         `json:"digest"`
	State       string          `json:"state"`
	Cause       *string         `json:"cause"`
	Source      string          `json:"source"`
	BuildExecID *string         `json:"build_exec_id"`
	Provenance  json.RawMessage `json:"provenance"`
}

// TestTemplateImport is the "template-import" acceptance scenario (#88): an
// alpine RepoDigest imported into a Template becomes runnable, proving the
// Agent pulls from the platform registry with the HelloAck credential. It also
// imports from the platform registry itself with an auth_secret and runs that:
// authorize source, copy, pull with the deployment credential. Both imports
// share one Node.
func TestTemplateImport(t *testing.T) {
	admin := adminToken(t)
	raiseSandboxQuota(t, admin, 100)
	alpineRef := os.Getenv("ORRERY_E2E_ALPINE_REF")
	if alpineRef == "" {
		t.Fatal("ORRERY_E2E_ALPINE_REF is not set; run ./scripts/e2e.sh")
	}
	addr := os.Getenv("ORRERY_E2E_REGISTRY_ADDR")
	credential := os.Getenv("ORRERY_E2E_REGISTRY_CREDENTIAL")
	if addr == "" || credential == "" {
		t.Fatal("ORRERY_E2E_REGISTRY_ADDR and ORRERY_E2E_REGISTRY_CREDENTIAL are not set; run ./scripts/e2e.sh")
	}
	suffix := time.Now().UnixNano()
	name := fmt.Sprintf("e2e-import-%d", suffix)
	template := createTestTemplate(t, admin, name)

	version := importIntoTemplate(t, admin, template.ID, alpineRef, "")
	version = waitForTemplateVersion(t, admin, template.ID, version.ID, "ready", 2*time.Minute)
	if version.Digest == nil || !strings.HasPrefix(*version.Digest, "sha256:") {
		t.Fatalf("ready version digest = %v", version.Digest)
	}
	if version.Source != "import" {
		t.Fatalf("version source = %q", version.Source)
	}

	dockerConfig, digestRef := pushUniqueImage(t, addr, credential, suffix)
	secretName := fmt.Sprintf("e2e-import-auth-%d", suffix)
	if status, data := call(t, http.MethodPut, "/api/v1/secrets/"+secretName, admin,
		map[string]string{"value": credential}); status != http.StatusOK && status != http.StatusCreated {
		t.Fatalf("create auth Secret: %d %s", status, data)
	}
	private := createTestTemplate(t, admin, fmt.Sprintf("e2e-private-%d", suffix))
	privateVersion := importIntoTemplate(t, admin, private.ID, digestRef, secretName)
	waitForTemplateVersion(t, admin, private.ID, privateVersion.ID, "ready", 2*time.Minute)

	// Only the platform registry can serve the private image now.
	imageID := strings.TrimSpace(dockerCLI(t, dockerConfig, "image", "inspect", digestRef, "--format", "{{.Id}}"))
	dockerCLI(t, dockerConfig, "image", "rm", "-f", imageID)

	nodeName := fmt.Sprintf("e2e-import-node-%d", suffix)
	state, dataRoot := enrollAgent(t, admin, nodeName)
	startAgent(t, state, dataRoot)
	waitForNodeReady(t, admin, nodeName)

	created := createSandbox(t, admin, map[string]any{
		"name":      fmt.Sprintf("import-%d", suffix),
		"cpu":       0.5,
		"memory":    128 << 20,
		"idle_stop": 0,
		"template":  name,
	})
	ready := waitForSandboxState(t, admin, created.ID, "ready", 3*time.Minute)
	if !strings.Contains(ready.Template, "@sha256:") {
		t.Fatalf("Sandbox template = %q, want a pinned digest reference", ready.Template)
	}
	deleteSandbox(t, admin, created.ID)

	created = createSandbox(t, admin, map[string]any{
		"name":      fmt.Sprintf("private-%d", suffix),
		"cpu":       0.5,
		"memory":    128 << 20,
		"idle_stop": 0,
		"template":  private.Name,
	})
	waitForSandboxState(t, admin, created.ID, "ready", 3*time.Minute)
	deleteSandbox(t, admin, created.ID)

	// Platform Templates are read-only through the API (api.md §3).
	platformName := os.Getenv("ORRERY_E2E_PLATFORM_TEMPLATE")
	if platformName != "" {
		platform := findTemplate(t, admin, platformName)
		if platform.OwnerID != nil {
			t.Fatalf("platform Template %q has owner %v", platformName, platform.OwnerID)
		}
		if status, data := call(t, http.MethodDelete, "/api/v1/templates/"+platform.ID, admin, nil); status != http.StatusForbidden {
			t.Fatalf("delete platform Template = %d %s, want 403", status, data)
		}
		if status, data := call(t, http.MethodPost, "/api/v1/templates/"+platform.ID+"/versions", admin,
			map[string]any{"import": map[string]any{"ref": alpineRef}}); status != http.StatusForbidden {
			t.Fatalf("mutate platform Template = %d %s, want 403", status, data)
		}
	}
}

// TestTemplateMetadata checks the metadata exposed by the API: a platform
// Template's description and default/default_gpu roles, and a user Template's
// description read back from create, detail and list.
func TestTemplateMetadata(t *testing.T) {
	admin := adminToken(t)
	platformName := os.Getenv("ORRERY_E2E_PLATFORM_TEMPLATE")
	if platformName == "" {
		t.Fatal("ORRERY_E2E_PLATFORM_TEMPLATE is not set; run ./scripts/e2e.sh")
	}
	platform := findTemplate(t, admin, platformName)
	if platform.OwnerID != nil {
		t.Fatalf("platform Template %q has owner %v", platformName, platform.OwnerID)
	}
	if platform.Description == "" {
		t.Fatalf("platform Template %q has no description", platformName)
	}
	if !platform.Default {
		t.Fatalf("platform Template %q default = false, want true", platformName)
	}

	// The GPU default exists when the deployment configures a GPU image.
	gpuName := envOr("ORRERY_E2E_GPU_TEMPLATE", "cuda")
	if gpuName != platformName {
		for _, tpl := range listTemplates(t, admin) {
			if tpl.Name != gpuName {
				continue
			}
			if tpl.Description == "" {
				t.Fatalf("GPU platform Template %q has no description", gpuName)
			}
			if !tpl.DefaultGPU {
				t.Fatalf("GPU platform Template %q default_gpu = false, want true", gpuName)
			}
			if tpl.Default {
				t.Fatalf("GPU platform Template %q default = true, want false", gpuName)
			}
		}
	}

	suffix := time.Now().UnixNano()
	name := fmt.Sprintf("e2e-metadata-%d", suffix)
	description := fmt.Sprintf("e2e metadata template %d", suffix)
	status, data := call(t, http.MethodPost, "/api/v1/templates", admin, map[string]string{
		"name": name, "description": description,
	})
	if status != http.StatusCreated {
		t.Fatalf("create Template with description: %d %s", status, data)
	}
	var created templateView
	mustJSON(t, data, &created)
	t.Cleanup(func() { _, _ = call(t, http.MethodDelete, "/api/v1/templates/"+created.ID, admin, nil) })
	if created.Description != description {
		t.Fatalf("created description = %q, want %q", created.Description, description)
	}
	if created.Default || created.DefaultGPU {
		t.Fatalf("user Template default/default_gpu = %v/%v, want false/false", created.Default, created.DefaultGPU)
	}

	status, data = call(t, http.MethodGet, "/api/v1/templates/"+created.ID, admin, nil)
	if status != http.StatusOK {
		t.Fatalf("get Template: %d %s", status, data)
	}
	var detail templateView
	mustJSON(t, data, &detail)
	if detail.Description != description {
		t.Fatalf("detail description = %q, want %q", detail.Description, description)
	}
	if listed := findTemplate(t, admin, name); listed.Description != description {
		t.Fatalf("listed description = %q, want %q", listed.Description, description)
	}
}

// TestTemplateDeleteGuard is the "template-delete-guard" scenario: current
// versions and versions a stopped Sandbox pins cannot be deleted; deleting the
// Template writes a tombstone and hides it.
func TestTemplateDeleteGuard(t *testing.T) {
	admin := adminToken(t)
	raiseSandboxQuota(t, admin, 100)
	addr := os.Getenv("ORRERY_E2E_REGISTRY_ADDR")
	credential := os.Getenv("ORRERY_E2E_REGISTRY_CREDENTIAL")
	platformName := os.Getenv("ORRERY_E2E_PLATFORM_TEMPLATE")
	if addr == "" || credential == "" || platformName == "" {
		t.Fatal("the registry and platform Template environment is not set; run ./scripts/e2e.sh")
	}
	suffix := time.Now().UnixNano()
	template := createTestTemplate(t, admin, fmt.Sprintf("e2e-guard-%d", suffix))

	// Import from the platform registry rather than Docker Hub: the second
	// import must not depend on an upstream pull rate limit.
	secretName := fmt.Sprintf("e2e-guard-auth-%d", suffix)
	if status, data := call(t, http.MethodPut, "/api/v1/secrets/"+secretName, admin,
		map[string]string{"value": credential}); status != http.StatusOK && status != http.StatusCreated {
		t.Fatalf("create auth Secret: %d %s", status, data)
	}
	platform := findTemplate(t, admin, platformName)
	if platform.CurrentVersionID == nil {
		t.Fatalf("platform Template %q has no current version", platformName)
	}
	platformVersion := getTemplateVersion(t, admin, platform.ID, *platform.CurrentVersionID)
	if platformVersion.Digest == nil {
		t.Fatalf("platform TemplateVersion %s has no digest", platformVersion.ID)
	}
	sourceRef := fmt.Sprintf("%s/platform/%s@%s", addr, platformName, *platformVersion.Digest)

	first := importIntoTemplate(t, admin, template.ID, sourceRef, secretName)
	first = waitForTemplateVersion(t, admin, template.ID, first.ID, "ready", 2*time.Minute)
	if status, data := call(t, http.MethodDelete,
		"/api/v1/templates/"+template.ID+"/versions/"+first.ID, admin, nil); status != http.StatusConflict {
		t.Fatalf("delete current version = %d %s, want 409", status, data)
	}

	nodeName := fmt.Sprintf("e2e-guard-node-%d", suffix)
	state, dataRoot := enrollAgent(t, admin, nodeName)
	startAgent(t, state, dataRoot)
	waitForNodeReady(t, admin, nodeName)
	created := createSandbox(t, admin, map[string]any{
		"name":      fmt.Sprintf("guard-%d", suffix),
		"cpu":       0.5,
		"memory":    128 << 20,
		"idle_stop": 0,
		"template":  template.Name,
	})
	waitForSandboxState(t, admin, created.ID, "ready", 3*time.Minute)
	if status, data := call(t, http.MethodPost, "/api/v1/sandboxes/"+created.ID+"/stop", admin, nil); status != http.StatusAccepted {
		t.Fatalf("stop Sandbox: %d %s", status, data)
	}
	waitForSandboxState(t, admin, created.ID, "stopped", 2*time.Minute)

	// A new import takes the current pointer, so the pinned version is no
	// longer current but is still referenced by the stopped Sandbox.
	second := importIntoTemplate(t, admin, template.ID, sourceRef, secretName)
	waitForTemplateVersion(t, admin, template.ID, second.ID, "ready", 2*time.Minute)
	if status, data := call(t, http.MethodDelete,
		"/api/v1/templates/"+template.ID+"/versions/"+first.ID, admin, nil); status != http.StatusConflict {
		t.Fatalf("delete a version referenced by a stopped Sandbox = %d %s, want 409", status, data)
	}
	if status, data := call(t, http.MethodDelete,
		"/api/v1/templates/"+template.ID+"/versions/"+second.ID, admin, nil); status != http.StatusConflict {
		t.Fatalf("delete the current version = %d %s, want 409", status, data)
	}

	if status, data := call(t, http.MethodDelete, "/api/v1/templates/"+template.ID, admin, nil); status != http.StatusAccepted {
		t.Fatalf("delete Template: %d %s", status, data)
	}
	if status, _ := call(t, http.MethodGet, "/api/v1/templates/"+template.ID, admin, nil); status != http.StatusNotFound {
		t.Fatalf("tombstoned Template is still visible (status %d)", status)
	}
	if status, _ := call(t, http.MethodGet, "/api/v1/templates/"+template.ID+"/versions/"+first.ID, admin, nil); status != http.StatusNotFound {
		t.Fatalf("versions of a tombstoned Template are still visible (status %d)", status)
	}
	deleteSandbox(t, admin, created.ID)
}

// TestTemplateVersionDeletePurge (#151): deleting a TemplateVersion writes a
// tombstone that hides it, and purge then removes its registry manifest unless
// another version of the same Template shares the digest.
func TestTemplateVersionDeletePurge(t *testing.T) {
	admin := adminToken(t)
	addr := os.Getenv("ORRERY_E2E_REGISTRY_ADDR")
	credential := os.Getenv("ORRERY_E2E_REGISTRY_CREDENTIAL")
	platformName := os.Getenv("ORRERY_E2E_PLATFORM_TEMPLATE")
	if addr == "" || credential == "" || platformName == "" {
		t.Fatal("the registry and platform Template environment is not set; run ./scripts/e2e.sh")
	}
	suffix := time.Now().UnixNano()
	template := createTestTemplate(t, admin, fmt.Sprintf("e2e-version-purge-%d", suffix))

	secretName := fmt.Sprintf("e2e-version-purge-auth-%d", suffix)
	if status, data := call(t, http.MethodPut, "/api/v1/secrets/"+secretName, admin,
		map[string]string{"value": credential}); status != http.StatusOK && status != http.StatusCreated {
		t.Fatalf("create auth Secret: %d %s", status, data)
	}
	platform := findTemplate(t, admin, platformName)
	if platform.CurrentVersionID == nil {
		t.Fatalf("platform Template %q has no current version", platformName)
	}
	platformVersion := getTemplateVersion(t, admin, platform.ID, *platform.CurrentVersionID)
	platformRef := fmt.Sprintf("%s/platform/%s@%s", addr, platformName, *platformVersion.Digest)
	_, uniqueRef := pushUniqueImage(t, addr, credential, suffix)

	first := importIntoTemplate(t, admin, template.ID, uniqueRef, secretName)
	first = waitForTemplateVersion(t, admin, template.ID, first.ID, "ready", 2*time.Minute)
	second := importIntoTemplate(t, admin, template.ID, platformRef, secretName)
	second = waitForTemplateVersion(t, admin, template.ID, second.ID, "ready", 2*time.Minute)
	third := importIntoTemplate(t, admin, template.ID, platformRef, secretName)
	third = waitForTemplateVersion(t, admin, template.ID, third.ID, "ready", 2*time.Minute)
	if *first.Digest == *second.Digest || *second.Digest != *third.Digest {
		t.Fatalf("digests = %s, %s, %s; want the first distinct and the last two equal",
			*first.Digest, *second.Digest, *third.Digest)
	}
	repo := "templates/" + template.ID
	if got := registryManifestStatus(t, addr, repo, *first.Digest); got != http.StatusOK {
		t.Fatalf("manifest of the first version before delete = %d, want 200", got)
	}

	for _, v := range []templateVersionView{first, second} {
		if status, data := call(t, http.MethodDelete,
			"/api/v1/templates/"+template.ID+"/versions/"+v.ID, admin, nil); status != http.StatusAccepted {
			t.Fatalf("delete TemplateVersion %s = %d %s, want 202", v.ID, status, data)
		}
		if status, _ := call(t, http.MethodGet,
			"/api/v1/templates/"+template.ID+"/versions/"+v.ID, admin, nil); status != http.StatusNotFound {
			t.Fatalf("tombstoned TemplateVersion %s is still visible (status %d)", v.ID, status)
		}
	}
	status, data := call(t, http.MethodGet, "/api/v1/templates/"+template.ID+"/versions", admin, nil)
	if status != http.StatusOK {
		t.Fatalf("list TemplateVersions: %d %s", status, data)
	}
	var page struct {
		Items []templateVersionView `json:"items"`
	}
	mustJSON(t, data, &page)
	if len(page.Items) != 1 || page.Items[0].ID != third.ID {
		t.Fatalf("listed versions = %+v, want only %s", page.Items, third.ID)
	}

	deadline := time.Now().Add(time.Minute)
	for registryManifestStatus(t, addr, repo, *first.Digest) != http.StatusNotFound {
		if time.Now().After(deadline) {
			t.Fatalf("manifest %s@%s was never purged", repo, *first.Digest)
		}
		time.Sleep(500 * time.Millisecond)
	}
	// The third version still uses the second's digest.
	if got := registryManifestStatus(t, addr, repo, *second.Digest); got != http.StatusOK {
		t.Fatalf("manifest shared with the current version = %d, want 200", got)
	}
}

// TestTemplateDeletePurgesSharedManifest (#152): two versions of a deleted
// Template that share a digest must not keep each other's manifest alive once
// both rows are gone.
func TestTemplateDeletePurgesSharedManifest(t *testing.T) {
	admin := adminToken(t)
	addr := os.Getenv("ORRERY_E2E_REGISTRY_ADDR")
	credential := os.Getenv("ORRERY_E2E_REGISTRY_CREDENTIAL")
	if addr == "" || credential == "" {
		t.Fatal("the registry environment is not set; run ./scripts/e2e.sh")
	}
	suffix := time.Now().UnixNano()
	secretName := fmt.Sprintf("e2e-shared-purge-auth-%d", suffix)
	if status, data := call(t, http.MethodPut, "/api/v1/secrets/"+secretName, admin,
		map[string]string{"value": credential}); status != http.StatusOK && status != http.StatusCreated {
		t.Fatalf("create auth Secret: %d %s", status, data)
	}
	_, sourceRef := pushUniqueImage(t, addr, credential, suffix)
	template := createTestTemplate(t, admin, fmt.Sprintf("e2e-shared-purge-%d", suffix))
	first := importIntoTemplate(t, admin, template.ID, sourceRef, secretName)
	first = waitForTemplateVersion(t, admin, template.ID, first.ID, "ready", 2*time.Minute)
	second := importIntoTemplate(t, admin, template.ID, sourceRef, secretName)
	second = waitForTemplateVersion(t, admin, template.ID, second.ID, "ready", 2*time.Minute)
	if *first.Digest != *second.Digest {
		t.Fatalf("digests = %s, %s; want equal", *first.Digest, *second.Digest)
	}
	repo := "templates/" + template.ID
	if got := registryManifestStatus(t, addr, repo, *first.Digest); got != http.StatusOK {
		t.Fatalf("manifest before delete = %d, want 200", got)
	}

	if status, data := call(t, http.MethodDelete, "/api/v1/templates/"+template.ID, admin, nil); status != http.StatusAccepted {
		t.Fatalf("delete Template: %d %s", status, data)
	}
	deadline := time.Now().Add(time.Minute)
	for registryManifestStatus(t, addr, repo, *first.Digest) != http.StatusNotFound {
		if time.Now().After(deadline) {
			t.Fatalf("shared manifest %s@%s was never purged", repo, *first.Digest)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// pushUniqueImage builds an alpine image carrying a marker, pushes it to the
// platform registry, and returns the Docker config dir and its digest ref.
func pushUniqueImage(t *testing.T, addr, credential string, suffix int64) (string, string) {
	t.Helper()
	dockerConfig := t.TempDir()
	if err := os.WriteFile(filepath.Join(dockerConfig, "config.json"), []byte(credential), 0o600); err != nil {
		t.Fatal(err)
	}
	buildDir := t.TempDir()
	dockerfile := fmt.Sprintf("FROM alpine:3.22\nRUN echo %d > /e2e-private-marker\n", suffix)
	if err := os.WriteFile(filepath.Join(buildDir, "Dockerfile"), []byte(dockerfile), 0o644); err != nil {
		t.Fatal(err)
	}
	sourceRef := fmt.Sprintf("%s/templates/e2e-private-%d:test", addr, suffix)
	dockerCLI(t, dockerConfig, "build", "-t", sourceRef, buildDir)
	dockerCLI(t, dockerConfig, "push", sourceRef)
	digests := dockerCLI(t, dockerConfig, "image", "inspect", sourceRef,
		"--format", "{{range .RepoDigests}}{{println .}}{{end}}")
	for _, line := range strings.Split(digests, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), addr+"/") && strings.Contains(line, "@sha256:") {
			return dockerConfig, strings.TrimSpace(line)
		}
	}
	t.Fatalf("pushed image has no registry digest: %q", digests)
	return "", ""
}

// registryManifestStatus HEADs a manifest in the platform registry.
func registryManifestStatus(t *testing.T, host, repo, digest string) int {
	t.Helper()
	req, err := http.NewRequest(http.MethodHead, "http://"+host+"/v2/"+repo+"/manifests/"+digest, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept", "application/vnd.oci.image.index.v1+json, application/vnd.oci.image.manifest.v1+json, "+
		"application/vnd.docker.distribution.manifest.list.v2+json, application/vnd.docker.distribution.manifest.v2+json")
	if auth := registryAuthHeader(host); auth != "" {
		req.Header.Set("Authorization", auth)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("HEAD manifest %s@%s: %v", repo, digest, err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

func createTestTemplate(t *testing.T, token, name string) templateView {
	t.Helper()
	status, data := call(t, http.MethodPost, "/api/v1/templates", token, map[string]string{"name": name})
	if status != http.StatusCreated {
		t.Fatalf("create Template: %d %s", status, data)
	}
	var tpl templateView
	mustJSON(t, data, &tpl)
	return tpl
}

func importIntoTemplate(t *testing.T, token, templateID, ref, authSecret string) templateVersionView {
	t.Helper()
	payload := map[string]any{"ref": ref}
	if authSecret != "" {
		payload["auth_secret"] = authSecret
	}
	status, data := call(t, http.MethodPost, "/api/v1/templates/"+templateID+"/versions", token,
		map[string]any{"import": payload})
	if status != http.StatusCreated {
		t.Fatalf("import %s: %d %s", ref, status, data)
	}
	var version templateVersionView
	mustJSON(t, data, &version)
	return version
}

func getTemplateVersion(t *testing.T, token, templateID, versionID string) templateVersionView {
	t.Helper()
	status, data := call(t, http.MethodGet, "/api/v1/templates/"+templateID+"/versions/"+versionID, token, nil)
	if status != http.StatusOK {
		t.Fatalf("get TemplateVersion: %d %s", status, data)
	}
	var version templateVersionView
	mustJSON(t, data, &version)
	return version
}

func waitForTemplateVersion(t *testing.T, token, templateID, versionID, want string, timeout time.Duration) templateVersionView {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		version := getTemplateVersion(t, token, templateID, versionID)
		if version.State == want {
			return version
		}
		if version.State == "failed" || version.State == "cancelled" {
			cause := ""
			if version.Cause != nil {
				cause = *version.Cause
			}
			t.Fatalf("TemplateVersion ended %s (cause %s), want %s", version.State, cause, want)
		}
		if time.Now().After(deadline) {
			t.Fatalf("TemplateVersion %s never became %s (state %q)", versionID, want, version.State)
		}
		time.Sleep(250 * time.Millisecond)
	}
}

func listTemplates(t *testing.T, token string) []templateView {
	t.Helper()
	var all []templateView
	cursor := ""
	for {
		path := "/api/v1/templates?limit=200"
		if cursor != "" {
			path += "&cursor=" + cursor
		}
		status, data := call(t, http.MethodGet, path, token, nil)
		if status != http.StatusOK {
			t.Fatalf("list Templates: %d %s", status, data)
		}
		var page struct {
			Items      []templateView `json:"items"`
			NextCursor *string        `json:"next_cursor"`
		}
		mustJSON(t, data, &page)
		all = append(all, page.Items...)
		if page.NextCursor == nil {
			return all
		}
		cursor = *page.NextCursor
	}
}

func findTemplate(t *testing.T, token, name string) templateView {
	t.Helper()
	for _, tpl := range listTemplates(t, token) {
		if tpl.Name == name {
			return tpl
		}
	}
	t.Fatalf("Template %q not found", name)
	return templateView{}
}

// dockerCLI runs a Docker CLI command with the deployment credential as its
// config.json, and returns its output.
func dockerCLI(t *testing.T, configDir string, args ...string) string {
	t.Helper()
	cmd := runDocker(configDir, args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("docker %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return string(out)
}

func runDocker(configDir string, args ...string) *exec.Cmd {
	cmd := exec.Command("docker", args...)
	cmd.Env = append(os.Environ(), "DOCKER_CONFIG="+configDir)
	return cmd
}
