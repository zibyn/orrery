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
	"syscall"
	"testing"
	"time"
)

type nodeView struct {
	ID            string           `json:"id"`
	Name          string           `json:"name"`
	Status        string           `json:"status"`
	RuntimeHealth *string          `json:"runtime_health"`
	Capabilities  map[string]any   `json:"capabilities"`
	Hardware      map[string]any   `json:"hardware"`
	GPUs          []map[string]any `json:"gpus"`
}

// TestEnrollNode is the "enroll-node" acceptance scenario (#39 M1 item 2):
// redeem a Packet, report Runtime Capabilities, become schedulable, and refuse
// a second redemption of the same Packet.
func TestEnrollNode(t *testing.T) {
	admin := adminToken(t)
	suffix := time.Now().UnixNano()
	name := fmt.Sprintf("e2e-node-%d", suffix)

	status, data := call(t, http.MethodPost, "/api/v1/enrollment-packets", admin, nil)
	if status != http.StatusCreated {
		t.Fatalf("create Enrollment Packet: %d %s", status, data)
	}
	var packet struct {
		ID        string `json:"id"`
		Packet    string `json:"packet"`
		ExpiresAt string `json:"expires_at"`
	}
	mustJSON(t, data, &packet)
	if !strings.HasPrefix(packet.Packet, "ore_") || packet.ExpiresAt == "" {
		t.Fatalf("Enrollment Packet = %+v", packet)
	}

	state := filepath.Join(t.TempDir(), "identity.json")
	enrolled := agentCommand(t, "enroll",
		"--server", nodeURL(), "--ca", nodeCA(),
		"--packet", packet.Packet, "--name", name, "--state", state)
	out, err := enrolled.CombinedOutput()
	if err != nil {
		t.Fatalf("agent enroll: %v\n%s", err, out)
	}
	raw, err := os.ReadFile(state)
	if err != nil {
		t.Fatalf("identity was not written: %v", err)
	}
	if !bytes.Contains(raw, []byte("orn_")) {
		t.Fatalf("identity does not hold a Node Token: %s", raw)
	}

	// The Packet is single-use.
	again := agentCommand(t, "enroll",
		"--server", nodeURL(), "--ca", nodeCA(),
		"--packet", packet.Packet, "--name", name+"-again",
		"--state", filepath.Join(t.TempDir(), "identity.json"))
	if out, err := again.CombinedOutput(); err == nil {
		t.Fatalf("second redemption of the same Packet succeeded:\n%s", out)
	}

	node := findNode(t, admin, name)

	agent := runAgentCommand(t, "--ca", nodeCA(), "--state", state)
	var agentLog bytes.Buffer
	agent.Stdout, agent.Stderr = &agentLog, &agentLog
	if err := agent.Start(); err != nil {
		t.Fatalf("start agent: %v", err)
	}
	defer func() {
		_ = agent.Process.Signal(syscall.SIGTERM)
		done := make(chan struct{})
		go func() { _ = agent.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			_ = agent.Process.Kill()
		}
	}()

	deadline := time.Now().Add(90 * time.Second)
	for {
		status, data = call(t, http.MethodGet, "/api/v1/nodes/"+node.ID, admin, nil)
		if status != http.StatusOK {
			t.Fatalf("get Node: %d %s", status, data)
		}
		var current nodeView
		mustJSON(t, data, &current)
		if current.Status == "ready" {
			if current.RuntimeHealth == nil || *current.RuntimeHealth != "healthy" {
				t.Fatalf("ready Node runtime_health = %v", current.RuntimeHealth)
			}
			if current.Capabilities == nil {
				t.Fatal("ready Node has no Capabilities")
			}
			if got := current.Capabilities["runtime_provider"]; got != "containerd" {
				t.Fatalf("runtime_provider = %v, want containerd", got)
			}
			// The Node reports the host's cards: none on a CPU-only host.
			if want := hostGPUCount(); len(current.GPUs) != want {
				t.Fatalf("Node reports %d GPUs, the host has %d: %v", len(current.GPUs), want, current.GPUs)
			}
			break
		}
		if time.Now().After(deadline) {
			caps, _ := json.Marshal(current.Capabilities)
			t.Fatalf("Node never became ready (last status %q, health %v, capabilities %s)\nagent log:\n%s",
				current.Status, current.RuntimeHealth, caps, agentLog.String())
		}
		time.Sleep(500 * time.Millisecond)
	}

	listStatus, listData := call(t, http.MethodGet, "/api/v1/nodes?limit=100", admin, nil)
	if listStatus != http.StatusOK {
		t.Fatalf("list Nodes: %d %s", listStatus, listData)
	}
	var list struct {
		Items []nodeView `json:"items"`
	}
	mustJSON(t, listData, &list)
	found := false
	for _, item := range list.Items {
		if item.ID == node.ID {
			found = true
		}
	}
	if !found {
		t.Fatalf("GET /nodes does not contain %s", node.ID)
	}
}

func findNode(t *testing.T, admin, name string) nodeView {
	t.Helper()
	status, data := call(t, http.MethodGet, "/api/v1/nodes?limit=100", admin, nil)
	if status != http.StatusOK {
		t.Fatalf("list Nodes: %d %s", status, data)
	}
	var list struct {
		Items []nodeView `json:"items"`
	}
	mustJSON(t, data, &list)
	for _, item := range list.Items {
		if item.Name == name {
			return item
		}
	}
	t.Fatalf("Node %q not found after enrollment", name)
	return nodeView{}
}

func agentCommand(t *testing.T, args ...string) *exec.Cmd {
	t.Helper()
	return exec.Command(agentPath(t), args...)
}

// runAgentCommand includes ORRERY_E2E_ISOLATION's Isolation Runtime unless
// the test names a --runtime, ORRERY_E2E_BUILDKIT's endpoint unless the test
// names one, and a data root of its own unless the test passes one.
func runAgentCommand(t *testing.T, args ...string) *exec.Cmd {
	t.Helper()
	args = append([]string{"run"}, args...)
	hasRoot := false
	hasRuntime := false
	hasBuildkit := false
	for _, arg := range args {
		if arg == "--data-root" {
			hasRoot = true
		}
		if arg == "--runtime" {
			hasRuntime = true
		}
		if strings.HasPrefix(arg, "--buildkit") {
			hasBuildkit = true
		}
	}
	if isolation := os.Getenv("ORRERY_E2E_ISOLATION"); isolation != "" && !hasRuntime {
		args = append(args, "--isolation", isolation)
	}
	// A containerd Node builds only against a standalone buildkitd (#167).
	if buildkit := os.Getenv("ORRERY_E2E_BUILDKIT"); buildkit != "" && !hasBuildkit {
		args = append(args, "--buildkit", buildkit)
	}
	if !hasRoot {
		args = append(args, "--data-root", t.TempDir())
	}
	for i, arg := range args {
		if arg == "--data-root" && i+1 < len(args) {
			control, presign := ensureResourceFS(t, args[i+1])
			args = append(args, "--resourcefs-socket", control, "--presign-socket", presign)
			break
		}
	}
	return exec.Command(agentPath(t), args...)
}

var (
	resourceFSMu      sync.Mutex
	resourceFSDaemons = map[string]*exec.Cmd{}
)

// ensureResourceFS runs one orrery-resourcefs per data root, as install.sh
// runs one per Node (runtime.md §11). It outlives Agent restarts within the
// test; its mounts are detached when the test ends.
func ensureResourceFS(t *testing.T, dataRoot string) (control, presign string) {
	t.Helper()
	control, presign = filepath.Join(dataRoot, "rfs.sock"), filepath.Join(dataRoot, "presign.sock")
	resourceFSMu.Lock()
	defer resourceFSMu.Unlock()
	if resourceFSDaemons[dataRoot] != nil {
		return control, presign
	}
	log := &lockedBuffer{}
	startResourceFS(t, dataRoot, log)
	t.Cleanup(func() {
		resourceFSMu.Lock()
		cmd := resourceFSDaemons[dataRoot]
		delete(resourceFSDaemons, dataRoot)
		resourceFSMu.Unlock()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		mounts, _ := filepath.Glob(filepath.Join(dataRoot, "resources", "*"))
		// A Volume stays mounted when its Agent dies before stopping the Sandbox (a lost Node).
		volumes, _ := filepath.Glob(filepath.Join(dataRoot, "volumes", "*", "mnt"))
		for _, mount := range append(mounts, volumes...) {
			_ = syscall.Unmount(mount, syscall.MNT_DETACH)
		}
		if t.Failed() {
			t.Logf("resourcefs log:\n%s", log.String())
		}
	})
	return control, presign
}

// startResourceFS starts dataRoot's daemon; resourceFSMu is held.
func startResourceFS(t *testing.T, dataRoot string, log *lockedBuffer) {
	t.Helper()
	cmd := exec.Command(agentPath(t), "resourcefs", "--data-root", dataRoot,
		"--socket", filepath.Join(dataRoot, "rfs.sock"), "--presign-socket", filepath.Join(dataRoot, "presign.sock"))
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Start(); err != nil {
		t.Fatalf("start resourcefs: %v", err)
	}
	resourceFSDaemons[dataRoot] = cmd
}

// killResourceFS kills dataRoot's daemon with SIGKILL and starts another, as
// systemd restarts orrery-resourcefs after a crash: the Volume mounts the
// dead one served stay dead until their Sandboxes restart (runtime.md §17).
func killResourceFS(t *testing.T, dataRoot string) {
	t.Helper()
	resourceFSMu.Lock()
	defer resourceFSMu.Unlock()
	cmd := resourceFSDaemons[dataRoot]
	if cmd == nil {
		t.Fatalf("no resourcefs runs for %s", dataRoot)
	}
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	startResourceFS(t, dataRoot, cmd.Stdout.(*lockedBuffer))
}

func agentPath(t *testing.T) string {
	t.Helper()
	if v := os.Getenv("ORRERY_E2E_AGENT"); v != "" {
		return v
	}
	t.Fatal("ORRERY_E2E_AGENT is not set; run make e2e")
	return ""
}

func nodeURL() string {
	if v := os.Getenv("ORRERY_E2E_NODE_URL"); v != "" {
		return v
	}
	return "127.0.0.1:18081"
}

func nodeCA() string {
	if v := os.Getenv("ORRERY_E2E_NODE_CA"); v != "" {
		return v
	}
	return ".e2e/tls/server.crt"
}
