//go:build e2e

package e2e

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"
)

// TestTemplateBuildRun is the "template-build-run" acceptance scenario (#89):
// a Template builds on the Node's host build API from a platform base, a
// Volume-backed named context and a Secret; the build log is readable
// through /execs/{id}/output, the build's RUN lands in a orrery-build-*.slice,
// the result runs a Sandbox, and the build does not count toward User Quota.
// A failing Dockerfile ends the version failed.
func TestTemplateBuildRun(t *testing.T) {
	admin := adminToken(t)
	raiseSandboxQuota(t, admin, 100)
	platformName := os.Getenv("ORRERY_E2E_PLATFORM_TEMPLATE")
	if platformName == "" {
		t.Fatal("ORRERY_E2E_PLATFORM_TEMPLATE is not set; run ./scripts/e2e.sh")
	}
	suffix := time.Now().UnixNano()

	nodeName := fmt.Sprintf("e2e-build-node-%d", suffix)
	state, dataRoot := enrollAgent(t, admin, nodeName)
	// The build ceiling is 4 CPU (defaults.md) and CI runners have exactly
	// four, so the default 1-CPU reserve for the host would leave the build
	// Sandbox infeasible forever.
	startAgentWith(t, state, dataRoot, "--reserve-cpu", "0")
	waitForNodeReady(t, admin, nodeName)

	// A Volume-backed named context: a Sandbox writes the tree, and its stop
	// commits the head and releases the Volume for the build.
	volumeName := fmt.Sprintf("build-ctx-%d", suffix)
	volumeID := createVolume(t, admin, volumeName)
	contextValue := fmt.Sprintf("context-%d\n", suffix)
	writerBody := func(name string) map[string]any {
		return map[string]any{
			"name": name, "cpu": 0.5, "memory": 128 << 20, "idle_stop": 0,
			"volumes": []map[string]string{{"volume": volumeName, "path": "/data"}},
		}
	}
	writer := createReadySandboxWith(t, admin, writerBody(volumeName+"-w1"))
	t.Cleanup(func() { deleteSandbox(t, admin, writer) })
	execOutput(t, admin, writer, fmt.Sprintf("printf %%s %s > /data/probe.txt\n", shellQuote(contextValue)))
	if status, data := call(t, http.MethodPost, "/api/v1/sandboxes/"+writer+"/stop", admin, nil); status != http.StatusAccepted {
		t.Fatalf("stop context writer: %d %s", status, data)
	}
	waitForSandboxState(t, admin, writer, "stopped", 3*time.Minute)

	// A build Secret. It must appear in the build log nowhere.
	secretName := fmt.Sprintf("build-secret-%d", suffix)
	secretValue := fmt.Sprintf("build-secret-value-%d", suffix)
	if status, data := call(t, http.MethodPut, "/api/v1/secrets/"+secretName, admin,
		map[string]string{"value": secretValue}); status != http.StatusOK && status != http.StatusCreated {
		t.Fatalf("create build Secret: %d %s", status, data)
	}

	quotaBefore := myQuota(t, admin)
	template := createTestTemplate(t, admin, fmt.Sprintf("e2e-build-%d", suffix))

	// Base and FROM are mutually exclusive, and Secrets must match the
	// Dockerfile references exactly; each mismatch is rejected before a build
	// starts.
	for _, tc := range []struct {
		name  string
		build map[string]any
	}{
		{"base with FROM", map[string]any{"dockerfile": "FROM base\nRUN true\n", "base": platformName}},
		{"secret id not mapped", map[string]any{"dockerfile": "FROM scratch\nRUN --mount=type=secret,id=token true\n"}},
		{"secret mapping not referenced", map[string]any{
			"dockerfile": "FROM scratch\nRUN true\n",
			"secrets":    map[string]string{"token": secretName},
		}},
	} {
		status, data := call(t, http.MethodPost, "/api/v1/templates/"+template.ID+"/versions", admin,
			map[string]any{"build": tc.build})
		if status != http.StatusBadRequest {
			t.Fatalf("%s: status = %d, want 400: %s", tc.name, status, data)
		}
		requireProblemCode(t, data, "invalid_request")
	}

	dockerfile := "COPY --from=ctx probe.txt /ctxfile\n" +
		"RUN --mount=type=bind,from=ctx,target=/c cat /c/probe.txt > /runctx\n" +
		"RUN --mount=type=secret,id=token cat /ctxfile /runctx > /probe && " +
		"cat /run/secrets/token >> /probe && echo >> /probe && " +
		"cat /proc/self/cgroup >> /probe && sleep 10\n"
	version := startBuild(t, admin, template.ID, map[string]any{
		"dockerfile": dockerfile,
		"base":       platformName,
		"contexts":   map[string]string{"ctx": volumeName},
		"secrets":    map[string]string{"token": secretName},
	})
	if version.Source != "build" || version.BuildExecID == nil {
		t.Fatalf("build version = %+v, want source build with build_exec_id", version)
	}

	// runtime.md §12: the RUN must land in the build's limited slice. The
	// build's own /proc/self/cgroup is namespaced (cgroupns=private), so the
	// proof is the host cgroup tree while the RUN is alive.
	if path, cpuMax, memoryMax, ok := waitForBuildCgroup(t, version.ID, 2*time.Minute); !ok {
		node := findNode(t, admin, nodeName)
		got := getTemplateVersion(t, admin, template.ID, version.ID)
		t.Fatalf("no live process under orrery-build-%s.slice; node=%+v version=%+v", version.ID, node, got)
	} else {
		t.Logf("build RUN observed in %s", path)
		// The slice carries the deployment build limits (defaults.md: 4 CPU +
		// 8 GiB), so a RUN cannot exceed them.
		if cpuMax != "400000 100000" {
			t.Fatalf("build slice cpu.max = %q, want 400000 100000", cpuMax)
		}
		if memoryMax != "8589934592" {
			t.Fatalf("build slice memory.max = %q, want 8589934592", memoryMax)
		}
	}

	stdout, stderr, _, result := followExec(t, admin, *version.BuildExecID, 5*time.Minute)
	log := string(stdout) + string(stderr)
	if result.Type != "result" || result.Cause != "exited" {
		t.Fatalf("build Exec result = %+v, want exited", result)
	}
	if strings.Contains(log, secretValue) {
		t.Fatal("the build log leaked the Secret value")
	}
	if !strings.Contains(log, "context-") {
		// The context was copied by the build; the log itself need not show
		// it, so this is only a sanity hint when BuildKit echoed the step.
		tail := log
		if len(tail) > 1500 {
			tail = tail[len(tail)-1500:]
		}
		t.Logf("build log did not echo the context; log tail: %s", tail)
	}

	ready := waitForTemplateVersion(t, admin, template.ID, version.ID, "ready", 5*time.Minute)
	if ready.Digest == nil {
		t.Fatal("ready build has no digest")
	}
	var provenance struct {
		FromDigests []string `json:"from_digests"`
		Contexts    []struct {
			Name         string `json:"name"`
			VolumeID     string `json:"volume_id"`
			GenerationID string `json:"generation_id"`
		} `json:"contexts"`
	}
	if err := json.Unmarshal(ready.Provenance, &provenance); err != nil {
		t.Fatalf("decode build provenance: %v", err)
	}
	if len(provenance.FromDigests) == 0 {
		t.Fatalf("build provenance has no FROM digests: %s", ready.Provenance)
	}
	if len(provenance.Contexts) != 1 || provenance.Contexts[0].Name != "ctx" ||
		provenance.Contexts[0].VolumeID != volumeID || provenance.Contexts[0].GenerationID == "" {
		t.Fatalf("build provenance contexts = %+v", provenance.Contexts)
	}

	// The build holds an Allocation but never counts toward User Quota.
	quotaAfter := myQuota(t, admin)
	if quotaAfter.Sandboxes.Used != quotaBefore.Sandboxes.Used ||
		quotaAfter.GPUs.Used != quotaBefore.GPUs.Used {
		t.Fatalf("build changed User Quota: before %+v, after %+v", quotaBefore, quotaAfter)
	}

	// Run the built Template: the probe carries the context, the secret once,
	// and the cgroup line.
	created := createSandbox(t, admin, map[string]any{
		"name": fmt.Sprintf("build-run-%d", suffix), "cpu": 0.5, "memory": 128 << 20,
		"idle_stop": 0, "template": template.Name,
	})
	sb := waitForSandboxState(t, admin, created.ID, "ready", 5*time.Minute)
	probe, _, code := execInSandbox(t, admin, sb.ID, "cat", "/probe")
	if code != 0 {
		t.Fatalf("cat /probe exited %d: %q", code, probe)
	}
	if !strings.Contains(probe, contextValue) {
		t.Fatalf("/probe = %q, want the context %q", probe, contextValue)
	}
	if got := strings.Count(probe, secretValue); got != 1 {
		t.Fatalf("/probe contains the Secret %d times, want exactly once: %q", got, probe)
	}
	if !regexp.MustCompile(`(?m)^[0-9]+::`).MatchString(probe) {
		t.Fatalf("/probe has no cgroup line: %q", probe)
	}

	// The image config and history must not carry the Secret. (The probe
	// layer deliberately contains it; that is what the RUN wrote.) Read the
	// config blob through the platform registry, independent of the local
	// image store.
	config := registryImageConfig(t, sb.Template)
	if strings.Contains(config, secretValue) {
		t.Fatal("the built image config or history leaks the Secret value")
	}

	// Free the Node before the next build: its 0.5 CPU would make a 4-CPU
	// build infeasible on a four-core CI runner (defaults.md's build ceiling).
	deleteSandbox(t, admin, created.ID)

	// A failing Dockerfile ends the version failed and leaves the current
	// pointer on the successful build.
	failing := startBuild(t, admin, template.ID, map[string]any{
		"dockerfile": "RUN exit 1\n", "base": platformName,
	})
	failed := waitForTemplateTerminal(t, admin, template.ID, failing.ID, 5*time.Minute)
	if failed.State != "failed" || failed.Cause == nil || *failed.Cause != "build_failed" {
		t.Fatalf("failing build = state %q cause %v, want failed/build_failed", failed.State, failed.Cause)
	}
	current := findTemplate(t, admin, template.Name)
	if current.CurrentVersionID == nil || *current.CurrentVersionID != version.ID {
		t.Fatalf("current version = %v, want the successful build %s", current.CurrentVersionID, version.ID)
	}

	// A Volume write after the first build moves the head; the next build pins
	// the new Generation, while the first build kept the one it pinned.
	writer2 := createReadySandboxWith(t, admin, writerBody(volumeName+"-w2"))
	t.Cleanup(func() { deleteSandbox(t, admin, writer2) })
	execOutput(t, admin, writer2, "printf 'changed' > /data/probe.txt\n")
	if status, data := call(t, http.MethodPost, "/api/v1/sandboxes/"+writer2+"/stop", admin, nil); status != http.StatusAccepted {
		t.Fatalf("stop second context writer: %d %s", status, data)
	}
	waitForSandboxState(t, admin, writer2, "stopped", 3*time.Minute)
	second := startBuild(t, admin, template.ID, map[string]any{
		"dockerfile": "COPY --from=ctx probe.txt /ctxfile\nRUN cat /ctxfile > /probe2\n",
		"base":       platformName,
		"contexts":   map[string]string{"ctx": volumeName},
	})
	secondReady := waitForTemplateVersion(t, admin, template.ID, second.ID, "ready", 5*time.Minute)
	var secondProvenance struct {
		Contexts []struct {
			GenerationID string `json:"generation_id"`
		} `json:"contexts"`
	}
	if err := json.Unmarshal(secondReady.Provenance, &secondProvenance); err != nil {
		t.Fatalf("decode second build provenance: %v", err)
	}
	firstGeneration := provenance.Contexts[0].GenerationID
	if len(secondProvenance.Contexts) != 1 || secondProvenance.Contexts[0].GenerationID == "" ||
		secondProvenance.Contexts[0].GenerationID == firstGeneration {
		t.Fatalf("second build Generation = %+v, want a new head, not %s", secondProvenance.Contexts, firstGeneration)
	}
}

// TestTemplateBuildSurvivesTemplateDelete: deleting a Template only writes a
// tombstone (api.md §3), so a build still running under it must finish and
// release its Exec instead of rolling back when the current pointer cannot
// move.
func TestTemplateBuildSurvivesTemplateDelete(t *testing.T) {
	admin := adminToken(t)
	platformName := os.Getenv("ORRERY_E2E_PLATFORM_TEMPLATE")
	if platformName == "" {
		t.Fatal("ORRERY_E2E_PLATFORM_TEMPLATE is not set; run ./scripts/e2e.sh")
	}
	suffix := time.Now().UnixNano()
	nodeName := fmt.Sprintf("e2e-build-delete-node-%d", suffix)
	state, dataRoot := enrollAgent(t, admin, nodeName)
	startAgentWith(t, state, dataRoot, "--reserve-cpu", "0")
	waitForNodeReady(t, admin, nodeName)

	template := createTestTemplate(t, admin, fmt.Sprintf("e2e-build-delete-%d", suffix))
	version := startBuild(t, admin, template.ID, map[string]any{
		"dockerfile": fmt.Sprintf("RUN echo %d > /probe && sleep 10\n", suffix),
		"base":       platformName,
	})
	if version.BuildExecID == nil {
		t.Fatalf("build version = %+v, want build_exec_id", version)
	}
	if _, _, _, ok := waitForBuildCgroup(t, version.ID, 2*time.Minute); !ok {
		t.Fatalf("build RUN for %s never started", version.ID)
	}

	if status, data := call(t, http.MethodDelete, "/api/v1/templates/"+template.ID, admin, nil); status != http.StatusAccepted {
		t.Fatalf("delete Template: %d %s", status, data)
	}

	// A failed build also ends its Exec "exited", and the tombstoned version is
	// 404, so the outcome is read from the audit trail.
	stdout, stderr, _, result := followExec(t, admin, *version.BuildExecID, 3*time.Minute)
	if result.Type != "result" {
		t.Fatalf("build Exec result after Template delete = %+v; log: %s%s", result, stdout, stderr)
	}
	cli := newCLIRunner(t, admin)
	deadline := time.Now().Add(30 * time.Second)
	for {
		var built auditList
		mustJSON(t, cli.run(t, "", "audit", "list", "--action", "template.version.build", "--target", template.ID), &built)
		if len(built.Items) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no template.version.build record for %s after Template delete; log: %s%s", template.ID, stdout, stderr)
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// startBuild posts a build request and returns the created version.
func startBuild(t *testing.T, admin, templateID string, build map[string]any) templateVersionView {
	t.Helper()
	status, data := call(t, http.MethodPost, "/api/v1/templates/"+templateID+"/versions", admin,
		map[string]any{"build": build})
	if status != http.StatusCreated {
		t.Fatalf("start build: %d %s", status, data)
	}
	var version templateVersionView
	mustJSON(t, data, &version)
	return version
}

// waitForTemplateTerminal waits for a terminal state without insisting on
// ready (the build-failure assertion).
func waitForTemplateTerminal(t *testing.T, admin, templateID, versionID string, timeout time.Duration) templateVersionView {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		version := getTemplateVersion(t, admin, templateID, versionID)
		if version.State != "building" {
			return version
		}
		if time.Now().After(deadline) {
			t.Fatalf("TemplateVersion %s never reached a terminal state", versionID)
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// waitForBuildCgroup reports a non-empty cgroup.procs under the build's slice
// on the Node host. The BuildKit daemon may nest it under the system root or,
// for an unprivileged Agent, under the user manager's hierarchy.
func waitForBuildCgroup(t *testing.T, versionID string, timeout time.Duration) (path, cpuMax, memoryMax string, ok bool) {
	t.Helper()
	script := `root=$(find /sys/fs/cgroup -type d -name ` + shellQuote("orrery-build-"+versionID+".slice") + ` -print -quit 2>/dev/null)
[ -n "$root" ] || exit 1
procs=$(find "$root" -name cgroup.procs -exec grep -q . {} \; -print -quit)
[ -n "$procs" ] || exit 1
echo "$procs"; cat "$root/cpu.max" "$root/memory.max"`
	deadline := time.Now().Add(timeout)
	for {
		if out, err := nodeShell(script); err == nil {
			if lines := strings.Split(strings.TrimSpace(string(out)), "\n"); len(lines) == 3 {
				return lines[0], lines[1], lines[2], true
			}
		}
		if time.Now().After(deadline) {
			return "", "", "", false
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// registryImageConfig fetches the built image's config blob (including its
// history) through the platform registry. It does not depend on the local
// image store.
func registryImageConfig(t *testing.T, ref string) string {
	t.Helper()
	name, digest, ok := strings.Cut(ref, "@")
	if !ok {
		t.Fatalf("%q is not a digest reference", ref)
	}
	host, repo, ok := strings.Cut(name, "/")
	if !ok {
		t.Fatalf("%q has no repository", ref)
	}
	auth := registryAuthHeader(host)
	manifest := registryGet(t, host, "/v2/"+repo+"/manifests/"+digest, auth,
		"application/vnd.oci.image.index.v1+json, application/vnd.oci.image.manifest.v1+json, "+
			"application/vnd.docker.distribution.manifest.list.v2+json, "+
			"application/vnd.docker.distribution.manifest.v2+json")
	var index struct {
		Manifests []struct {
			Digest   string `json:"digest"`
			Platform struct {
				OS           string `json:"os"`
				Architecture string `json:"architecture"`
			} `json:"platform"`
		} `json:"manifests"`
	}
	if json.Unmarshal([]byte(manifest), &index) == nil && len(index.Manifests) > 0 {
		chosen := ""
		for _, entry := range index.Manifests {
			if entry.Platform.OS == "linux" && entry.Platform.Architecture == "amd64" {
				chosen = entry.Digest
				break
			}
		}
		if chosen == "" {
			t.Fatalf("image index has no linux/amd64 manifest: %s", manifest)
		}
		manifest = registryGet(t, host, "/v2/"+repo+"/manifests/"+chosen, auth,
			"application/vnd.oci.image.manifest.v1+json, "+
				"application/vnd.docker.distribution.manifest.v2+json")
	}
	var image struct {
		Config struct {
			Digest string `json:"digest"`
		} `json:"config"`
	}
	if err := json.Unmarshal([]byte(manifest), &image); err != nil || image.Config.Digest == "" {
		t.Fatalf("decode image manifest: %v\n%s", err, manifest)
	}
	return registryGet(t, host, "/v2/"+repo+"/blobs/"+image.Config.Digest, auth, "*/*")
}

func registryAuthHeader(host string) string {
	raw := os.Getenv("ORRERY_E2E_REGISTRY_CREDENTIAL")
	if raw == "" {
		return ""
	}
	var doc struct {
		Auths map[string]struct {
			Auth string `json:"auth"`
		} `json:"auths"`
	}
	if json.Unmarshal([]byte(raw), &doc) != nil {
		return ""
	}
	entry, ok := doc.Auths[host]
	if !ok || entry.Auth == "" {
		return ""
	}
	return "Basic " + entry.Auth
}

func registryGet(t *testing.T, host, path, auth, accept string) string {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, "http://"+host+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept", accept)
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s: %s: %s", path, resp.Status, body)
	}
	return string(body)
}

// TestTemplateBuildNeedsBuildkit: a containerd Node has no built-in BuildKit,
// so without --buildkit it reports template_build unsupported (runtime.md §12,
// the containerd provider).
func TestTemplateBuildNeedsBuildkit(t *testing.T) {
	admin := adminToken(t)
	nodeName := fmt.Sprintf("e2e-no-buildkit-node-%d", time.Now().UnixNano())
	state, dataRoot := enrollAgent(t, admin, nodeName)
	startAgentWith(t, state, dataRoot, "--buildkit=")
	waitForNodeReady(t, admin, nodeName)
	if got := capabilityValues(findNode(t, admin, nodeName))["template_build"]; got != "unsupported" {
		t.Fatalf("template_build = %q, want unsupported without --buildkit", got)
	}
}
