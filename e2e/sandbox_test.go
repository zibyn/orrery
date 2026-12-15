//go:build e2e

package e2e

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type sandboxView struct {
	ID       string            `json:"id"`
	Name     string            `json:"name"`
	Labels   map[string]string `json:"labels"`
	Runtime  string            `json:"runtime"`
	State    string            `json:"state"`
	Cause    *string           `json:"cause"`
	NodeID   *string           `json:"node_id"`
	Template string            `json:"template"`
	CPU      float64           `json:"cpu"`
	Memory   int64             `json:"memory"`
	GPU      *struct {
		Count int32 `json:"count"`
	} `json:"gpu"`
	QueuePosition *int64   `json:"queue_position"`
	BlockedBy     *string  `json:"blocked_reason"`
	Conditions    []string `json:"conditions"`
	CommitPending bool     `json:"commit_pending"`
}

// TestSandboxLifecycle is the "sandbox-lifecycle" acceptance scenario (#50):
// create → ready → stop → start → delete on a real containerd Node, with the
// container limits matching the request and the Sandbox's directory reclaimed.
func TestSandboxLifecycle(t *testing.T) {
	admin := adminToken(t)
	raiseSandboxQuota(t, admin, 10)

	suffix := time.Now().UnixNano()
	nodeName := fmt.Sprintf("e2e-sandbox-node-%d", suffix)
	state, dataRoot := enrollAgent(t, admin, nodeName)
	startAgent(t, state, dataRoot)
	waitForNodeReady(t, admin, nodeName)

	label := fmt.Sprintf("suite-%d", suffix)
	createBody := map[string]any{
		"name":      fmt.Sprintf("lifecycle-%d", suffix),
		"labels":    map[string]string{"suite": label},
		"cpu":       0.5,
		"memory":    128 << 20,
		"idle_stop": 0,
	}
	headers := map[string]string{
		"Authorization":   "Bearer " + admin,
		"Idempotency-Key": fmt.Sprintf("lifecycle-%d", suffix),
	}
	resp, data := request(t, http.MethodPost, "/api/v1/sandboxes", headers, nil, createBody)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create Sandbox: %d %s", resp.StatusCode, data)
	}
	var created sandboxView
	mustJSON(t, data, &created)
	if created.State != "pending" || created.CPU != 0.5 || created.Memory != 128<<20 {
		t.Fatalf("created Sandbox = %+v", created)
	}
	if created.Template == "" {
		t.Fatal("created Sandbox has no Template digest")
	}
	// A create without `template` resolves the default platform Template.
	platformName := os.Getenv("ORRERY_E2E_PLATFORM_TEMPLATE")
	if platformName == "" {
		t.Fatal("ORRERY_E2E_PLATFORM_TEMPLATE is not set; run ./scripts/e2e.sh")
	}
	platform := findTemplate(t, admin, platformName)
	if platform.CurrentVersionID == nil {
		t.Fatalf("platform Template %q has no current version", platformName)
	}
	platformVersion := getTemplateVersion(t, admin, platform.ID, *platform.CurrentVersionID)
	if platformVersion.Digest == nil {
		t.Fatalf("platform Template %q current version has no digest", platformName)
	}
	want := "/platform/" + platformName + "@" + *platformVersion.Digest
	if !strings.HasSuffix(created.Template, want) {
		t.Fatalf("created Sandbox template = %q, want the default platform Template suffix %q", created.Template, want)
	}

	// The same Idempotency-Key returns the existing Sandbox.
	if resp, data := request(t, http.MethodPost, "/api/v1/sandboxes", headers, nil, createBody); resp.StatusCode != http.StatusOK {
		t.Fatalf("idempotent create: %d %s, want 200", resp.StatusCode, data)
	}

	// api.md §1: ?wait_for=<state> blocks up to 60 seconds.
	status, data := call(t, http.MethodGet, "/api/v1/sandboxes/"+created.ID+"?wait_for=ready", admin, nil)
	if status != http.StatusOK {
		t.Fatalf("wait_for=ready: %d %s", status, data)
	}
	var ready sandboxView
	mustJSON(t, data, &ready)
	if ready.State != "ready" {
		t.Fatalf("wait_for=ready returned state %q (cause %v)", ready.State, ready.Cause)
	}
	if ready.NodeID == nil {
		t.Fatalf("ready Sandbox has no node_id: %+v", ready)
	}

	// The filters find it while it is running.
	status, data = call(t, http.MethodGet,
		"/api/v1/sandboxes?state=ready&label=suite="+label+"&node="+*ready.NodeID, admin, nil)
	if status != http.StatusOK {
		t.Fatalf("list Sandboxes: %d %s", status, data)
	}
	var list struct {
		Items []sandboxView `json:"items"`
	}
	mustJSON(t, data, &list)
	if len(list.Items) != 1 || list.Items[0].ID != created.ID {
		t.Fatalf("filtered list = %+v", list.Items)
	}

	// has_gpu filters on the request, not on what the Node happens to offer.
	if status, data = call(t, http.MethodGet,
		"/api/v1/sandboxes?label=suite="+label+"&has_gpu=true", admin, nil); status != http.StatusOK {
		t.Fatalf("list has_gpu=true: %d %s", status, data)
	}
	mustJSON(t, data, &list)
	if len(list.Items) != 0 {
		t.Fatalf("has_gpu=true returned %+v", list.Items)
	}
	if status, data = call(t, http.MethodGet,
		"/api/v1/sandboxes?label=suite="+label+"&has_gpu=false", admin, nil); status != http.StatusOK {
		t.Fatalf("list has_gpu=false: %d %s", status, data)
	}
	mustJSON(t, data, &list)
	if len(list.Items) != 1 || list.Items[0].ID != created.ID {
		t.Fatalf("has_gpu=false returned %+v", list.Items)
	}

	// Container limits are the request, read back from the cgroup (runtime.md
	// §9: cpu.max is quota/period in microseconds).
	assertLimit(t, created.ID, "cpu.max", "50000 100000")
	assertLimit(t, created.ID, "memory.max", fmt.Sprint(128<<20))
	assertLimit(t, created.ID, "pids.max", "2048")

	// stop → stopped
	status, data = call(t, http.MethodPost, "/api/v1/sandboxes/"+created.ID+"/stop", admin, nil)
	if status != http.StatusAccepted {
		t.Fatalf("stop: %d %s", status, data)
	}
	mustJSON(t, data, &created)
	status, data = call(t, http.MethodGet, "/api/v1/sandboxes/"+created.ID+"?wait_for=stopped", admin, nil)
	var stopped sandboxView
	if status != http.StatusOK {
		t.Fatalf("wait_for=stopped: %d %s", status, data)
	}
	mustJSON(t, data, &stopped)
	if stopped.State != "stopped" || stopped.Cause != nil {
		t.Fatalf("stopped Sandbox = %+v", stopped)
	}
	if running := containerRunning(created.ID); running {
		t.Fatal("the container still runs after stop")
	}

	// start → pending → ready again.
	status, data = call(t, http.MethodPost, "/api/v1/sandboxes/"+created.ID+"/start", admin, nil)
	if status != http.StatusAccepted {
		t.Fatalf("start: %d %s", status, data)
	}
	var started sandboxView
	mustJSON(t, data, &started)
	if started.State != "pending" {
		t.Fatalf("start state = %q, want pending", started.State)
	}
	status, data = call(t, http.MethodGet, "/api/v1/sandboxes/"+created.ID+"?wait_for=ready", admin, nil)
	if status != http.StatusOK {
		t.Fatalf("wait_for=ready after start: %d %s", status, data)
	}
	var restarted sandboxView
	mustJSON(t, data, &restarted)
	if restarted.State != "ready" {
		t.Fatalf("Sandbox did not return to ready: %+v", restarted)
	}
	assertLimit(t, created.ID, "cpu.max", "50000 100000")

	// delete → deleted; the Sandbox's directory goes with it.
	status, data = call(t, http.MethodDelete, "/api/v1/sandboxes/"+created.ID, admin, nil)
	if status != http.StatusAccepted {
		t.Fatalf("delete: %d %s", status, data)
	}
	waitForSandboxDeleted(t, created.ID, 60*time.Second)
	if pathExists(filepath.Join(dataRoot, "sandboxes", created.ID)) {
		t.Fatal("Sandbox directory still exists")
	}
}

// TestLimitsReadbackMismatch is the Runtime Provider contract's readback: the kernel keeps
// memory.max in whole pages, so a limit one byte past a page reads back
// differently and the creation fails instead of running with another limit.
func TestLimitsReadbackMismatch(t *testing.T) {
	admin := adminToken(t)
	raiseSandboxQuota(t, admin, 10)
	suffix := time.Now().UnixNano()
	nodeName := fmt.Sprintf("e2e-readback-node-%d", suffix)
	state, dataRoot := enrollAgent(t, admin, nodeName)
	startAgent(t, state, dataRoot)
	waitForNodeReady(t, admin, nodeName)

	status, data := call(t, http.MethodPost, "/api/v1/sandboxes", admin, map[string]any{
		"name": fmt.Sprintf("readback-%d", suffix), "cpu": 0.5, "memory": 128<<20 + 1, "idle_stop": 0,
	})
	if status != http.StatusCreated {
		t.Fatalf("create Sandbox: %d %s", status, data)
	}
	var sb sandboxView
	mustJSON(t, data, &sb)
	waitForFailed(t, admin, sb.ID, "runtime_create_failed")
}

func raiseSandboxQuota(t *testing.T, admin string, sandboxes int) {
	t.Helper()
	// Raise, never lower: tests share one admin User and deletions are
	// asynchronous, so a lower value would trip quota_exceeded on leftovers
	// from earlier tests.
	status, data := call(t, http.MethodGet, "/api/v1/users/me/quota", admin, nil)
	if status != http.StatusOK {
		t.Fatalf("get quota: %d %s", status, data)
	}
	var quota struct {
		Sandboxes struct {
			Limit int `json:"limit"`
		} `json:"sandboxes"`
	}
	mustJSON(t, data, &quota)
	if quota.Sandboxes.Limit > sandboxes {
		sandboxes = quota.Sandboxes.Limit
	}
	status, data = call(t, http.MethodGet, "/api/v1/users/me", admin, nil)
	if status != http.StatusOK {
		t.Fatalf("get me: %d %s", status, data)
	}
	var me struct {
		ID string `json:"id"`
	}
	mustJSON(t, data, &me)
	status, data = call(t, http.MethodPut, "/api/v1/users/"+me.ID+"/quota", admin, map[string]any{
		"gpus": 0, "sandboxes": sandboxes,
	})
	if status != http.StatusOK {
		t.Fatalf("raise quota: %d %s", status, data)
	}
}

func enrollAgent(t *testing.T, admin, name string) (state, dataRoot string) {
	t.Helper()
	status, data := call(t, http.MethodPost, "/api/v1/enrollment-packets", admin, nil)
	if status != http.StatusCreated {
		t.Fatalf("create Enrollment Packet: %d %s", status, data)
	}
	var packet struct {
		Packet string `json:"packet"`
	}
	mustJSON(t, data, &packet)
	state = filepath.Join(t.TempDir(), "identity.json")
	out, err := agentCommand(t, "enroll",
		"--server", nodeURL(), "--ca", nodeCA(),
		"--packet", packet.Packet, "--name", name, "--state", state).CombinedOutput()
	if err != nil {
		t.Fatalf("agent enroll: %v\n%s", err, out)
	}
	return state, t.TempDir()
}

// agentProcess is an Agent the test can stop and bring back with the same
// identity and data root.
type agentProcess struct {
	cmd *exec.Cmd
	log *lockedBuffer
}

// lockedBuffer is the Agent log, read while the exec copy goroutine writes it.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// capabilityReports counts the Control streams on which this Agent sent its
// Runtime Capabilities; admission places on the Node only after that.
func (p *agentProcess) capabilityReports() int {
	return strings.Count(p.log.String(), "capabilities reported")
}

// waitForCapabilityReport waits until the Agent has reported Runtime Capabilities on a
// stream after the before-th report, e.g. once the Control Plane restarted.
func (p *agentProcess) waitForCapabilityReport(t *testing.T, before int) {
	t.Helper()
	deadline := time.Now().Add(120 * time.Second)
	for p.capabilityReports() <= before {
		if time.Now().After(deadline) {
			t.Fatalf("the Agent never reported Runtime Capabilities on a new stream:\n%s", p.log.String())
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func startAgent(t *testing.T, state, dataRoot string) *agentProcess {
	t.Helper()
	return startAgentWith(t, state, dataRoot)
}

// startAgentWith adds Agent flags, such as a zero CPU reservation so a test
// can fill a Node exactly.
func startAgentWith(t *testing.T, state, dataRoot string, extra ...string) *agentProcess {
	t.Helper()
	args := append([]string{"--ca", nodeCA(), "--state", state, "--data-root", dataRoot}, extra...)
	p := &agentProcess{
		cmd: runAgentCommand(t, args...),
		log: &lockedBuffer{},
	}
	p.cmd.Stdout, p.cmd.Stderr = p.log, p.log
	if err := p.cmd.Start(); err != nil {
		t.Fatalf("start agent: %v", err)
	}
	t.Cleanup(func() {
		p.stop()
		if t.Failed() {
			t.Logf("agent log:\n%s", p.log.String())
		}
	})
	return p
}

func (p *agentProcess) stop() {
	if p.cmd.ProcessState != nil {
		return
	}
	_ = p.cmd.Process.Kill()
	_ = p.cmd.Wait()
}

func waitForNodeReady(t *testing.T, admin, name string) {
	t.Helper()
	deadline := time.Now().Add(90 * time.Second)
	for {
		status, data := call(t, http.MethodGet, "/api/v1/nodes?limit=100", admin, nil)
		if status != http.StatusOK {
			t.Fatalf("list Nodes: %d %s", status, data)
		}
		var list struct {
			Items []nodeView `json:"items"`
		}
		mustJSON(t, data, &list)
		for _, item := range list.Items {
			if item.Name == name && item.Status == "ready" {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("Node %q never became ready", name)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// waitForSandboxDeleted polls until the Sandbox is deleted and has no
// Allocation left.
func waitForSandboxDeleted(t *testing.T, id string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if psqlCount(t, fmt.Sprintf(
			"SELECT count(*) FROM sandboxes WHERE id = '%s' AND state = 'deleted'", id)) == "1" {
			if n := psqlCount(t, fmt.Sprintf(
				"SELECT count(*) FROM allocations WHERE sandbox_id = '%s'", id)); n != "0" {
				t.Fatalf("Allocation rows left after delete: %s", n)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("Sandbox %s was not deleted", id)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

func psqlCount(t *testing.T, query string) string {
	t.Helper()
	args := append(composeArgs(), "exec", "-T", "postgres",
		"psql", "-U", "orrery", "-d", "orrery", "-tAc", query)
	if len(composeArgs()) == 0 {
		t.Fatal("ORRERY_E2E_COMPOSE_FILE/PROJECT are not set; run make e2e")
	}
	out, err := exec.Command("docker", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("psql %q: %v\n%s", query, err, out)
	}
	return strings.TrimSpace(string(out))
}

// assertLimit reads a limit file from the Sandbox's cgroup on the Node host,
// at the container spec's cgroupsPath: the one readback that holds for runc
// and runsc, whose guest sees only the Sentry's emulated cgroupfs
// (runtime.md §9).
func assertLimit(t *testing.T, id, file, want string) {
	t.Helper()
	info, err := inspectSandboxRuntime(id)
	if err != nil {
		t.Fatalf("container info: %v\n%s", err, info)
	}
	var c struct {
		Spec struct {
			Linux struct {
				CgroupsPath string `json:"cgroupsPath"`
			} `json:"linux"`
		}
	}
	if err := json.Unmarshal(info, &c); err != nil || c.Spec.Linux.CgroupsPath == "" {
		t.Fatalf("container info has no cgroupsPath (%v):\n%s", err, info)
	}
	path := filepath.Join("/sys/fs/cgroup", c.Spec.Linux.CgroupsPath, file)
	out, err := nodeShell("cat " + shellQuote(path))
	if err != nil {
		t.Fatalf("read %s: %v\n%s", path, err, out)
	}
	if got := strings.TrimSpace(string(out)); got != want {
		t.Fatalf("%s = %q, want %q", path, got, want)
	}
}
