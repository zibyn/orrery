//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/defaults"
	"github.com/moby/sys/mountinfo"
	"golang.org/x/sys/unix"
)

// This is deliberately opt-in, not a request to provision storage. The caller
// supplies a dedicated mounted XFS filesystem with project enforcement, a
// dedicated containerd at <path>/containerd.sock (all exported storage below
// that path), and the usual e2e Control Plane and binaries. The selected ready
// Snapshot must contain python3. No device, mount or quota-enable commands run.
func TestSandboxXFSSharedHardQuota(t *testing.T) {
	base := os.Getenv("ORRERY_TEST_XFS_PATH")
	if base == "" {
		t.Skip("real XFS quota NOT VERIFIED: ORRERY_TEST_XFS_PATH is not configured")
	}
	base = filepath.Clean(base)
	resolved, err := filepath.EvalSymlinks(base)
	if err != nil || !filepath.IsAbs(base) || resolved != base {
		t.Fatalf("dedicated XFS path must be an existing absolute non-symlink path: %s (%v)", base, err)
	}
	var stat unix.Statfs_t
	if err := unix.Statfs(base, &stat); err != nil || uint64(stat.Type) != 0x58465342 {
		t.Fatalf("configured test path is not XFS: %v", err)
	}
	if uint64(stat.Bavail)*uint64(stat.Bsize) < 512<<20 {
		t.Fatal("dedicated test filesystem needs at least 512 MiB free; refusing allocations")
	}
	mounts, err := mountinfo.GetMounts(nil)
	if err != nil {
		t.Fatal(err)
	}
	dedicated := false
	for _, m := range mounts {
		if m.Root == "/" && m.Mountpoint == base {
			dedicated = true
		}
	}
	if !dedicated {
		t.Fatal("test path must be the root mount of an explicitly provisioned dedicated XFS filesystem")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	socket := filepath.Join(base, "containerd.sock")
	client, err := containerd.New(socket, containerd.WithDefaultNamespace("orrery"))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	plugins, err := client.IntrospectionService().Plugins(ctx)
	if err != nil {
		t.Fatal(err)
	}
	snapshotRoot := ""
	for _, plugin := range plugins.Plugins {
		if plugin.InitErr != nil {
			continue
		}
		if plugin.Type == "io.containerd.snapshotter.v1" && plugin.ID == defaults.DefaultSnapshotter {
			snapshotRoot = plugin.Exports["root"]
		}
		if root := plugin.Exports["root"]; root != "" {
			rel, err := filepath.Rel(base, root)
			if err != nil || rel == ".." || strings.HasPrefix(rel, "../") {
				t.Fatalf("daemon storage %s is outside the dedicated test filesystem", root)
			}
			var st unix.Statfs_t
			if err := unix.Statfs(root, &st); err != nil || st.Fsid != stat.Fsid {
				t.Fatalf("daemon storage is not on the dedicated filesystem: %s", root)
			}
		}
	}
	if snapshotRoot == "" {
		t.Fatal("dedicated daemon did not export its snapshotter root")
	}
	snapshot := os.Getenv("ORRERY_TEST_XFS_SNAPSHOT")
	if snapshot == "" {
		t.Fatal("ORRERY_TEST_XFS_SNAPSHOT must select a provisioned ready Snapshot containing python3")
	}
	admin := adminToken(t)
	name := fmt.Sprintf("e2e-xfs-%d", time.Now().UnixNano())
	state, _ := enrollAgent(t, admin, name)
	root, err := os.MkdirTemp(base, "ticket03-agent-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	agent := startAgentWith(t, state, root, "--containerd", socket)
	waitForNodeReady(t, admin, name)
	node := findNode(t, admin, name)
	// Both owners use this explicitly provisioned Node, not an incidental fleet
	// member. Fail rather than silently testing another filesystem.
	status, nodesData := call(t, http.MethodGet, "/api/v1/nodes?limit=100", admin, nil)
	if status != 200 {
		t.Fatalf("list Nodes: %d %s", status, nodesData)
	}
	var nodes struct {
		Items []nodeView `json:"items"`
	}
	mustJSON(t, nodesData, &nodes)
	for _, n := range nodes.Items {
		if n.ID != node.ID && n.Status == "ready" {
			t.Fatal("XFS test requires an isolated fleet with only its dedicated Node ready")
		}
	}
	ownerA := userToken(t, "--name", name+"-a")
	ownerB := userToken(t, "--name", name+"-b")
	raiseSandboxQuota(t, admin, 10)
	makeSandbox := func(owner, suffix string) (string, string) {
		volume := createVolume(t, owner, name+suffix)
		id := createReadySandboxWith(t, owner, map[string]any{"name": name + suffix, "cpu": 0.5, "memory": 256 << 20, "disk": 32 << 20, "snapshot": snapshot, "idle_stop": 0, "volumes": []map[string]string{{"volume": volume, "path": "/data"}}})
		t.Cleanup(func() { deleteSandbox(t, owner, id) })
		return id, volume
	}
	a, _ := makeSandbox(ownerA, "-a")
	b, volumeB := makeSandbox(ownerB, "-b")
	for _, id := range []string{a, b} {
		if sb := getSandbox(t, admin, id); sb.NodeID == nil || *sb.NodeID != node.ID {
			t.Fatalf("Sandbox escaped dedicated Node: %+v", sb)
		}
	}
	// Every loop has a fixed byte bound. fsync forces actual allocated blocks;
	// a sparse truncate, stderr text or ENOSPC cannot satisfy this assertion.
	out, stderr, code := execInSandbox(t, ownerA, a, "python3", "-c", `import errno, os
os.makedirs('/workspace/nested', exist_ok=True)
os.makedirs('/data/nested', exist_ok=True)
with open('/workspace/nested/root', 'wb', buffering=0) as f:
    for _ in range(20):
        f.write(b'r' * (1<<20)); os.fsync(f.fileno())
try:
    with open('/data/nested/volume', 'wb', buffering=0) as f:
        for _ in range(20):
            f.write(b'v' * (1<<20)); os.fsync(f.fileno())
except OSError as e:
    assert e.errno == errno.EDQUOT, ('not project quota', e.errno)
    print('shared-project-edquot')
else:
    raise AssertionError('upperdir and Volume did not share the 32 MiB ceiling')`)
	if code != 0 || strings.TrimSpace(out) != "shared-project-edquot" {
		t.Fatalf("shared quota: exit=%d stdout=%q stderr=%q", code, out, stderr)
	}
	// A separate owner's project remains writable and committable at A's limit.
	execOutput(t, ownerB, b, `python3 -c "import os; a=open('/workspace/kept','wb'); a.write(b'b'*(4<<20)); a.flush(); os.fsync(a.fileno()); a.close(); a=open('/data/kept','wb'); a.write(b'b'*(4<<20)); a.flush(); os.fsync(a.fileno()); a.close()"`)
	if status, data := call(t, http.MethodPost, "/api/v1/sandboxes/"+b+"/commit", ownerB, nil); status != 202 {
		t.Fatalf("B commit: %d %s", status, data)
	}
	status, data := call(t, http.MethodGet, "/api/v1/sandboxes/"+b+"?wait_for=committed", ownerB, nil)
	var committed sandboxView
	mustJSON(t, data, &committed)
	if status != 200 || committed.CommitPending || committed.State != "ready" {
		t.Fatalf("B did not commit independently: %d %s", status, data)
	}
	status, data = call(t, http.MethodGet, "/api/v1/volumes/"+volumeB+"/files/content?path=kept", ownerB, nil)
	if status != 200 || len(data) != 4<<20 {
		t.Fatalf("B Volume commit: %d, bytes=%d", status, len(data))
	}
	// Same identity + live resourcefs, then stopped-cache replay. These writes
	// and reads fail if a restart drops or swaps the existing project identity.
	agent.stop()
	startAgentWith(t, state, root, "--containerd", socket)
	waitForNodeReady(t, admin, name)
	execOutput(t, ownerB, b, `test "$(wc -c < /workspace/kept)" = 4194304 && test "$(wc -c < /data/kept)" = 4194304`)
	if status, data := call(t, http.MethodPost, "/api/v1/sandboxes/"+b+"/stop", ownerB, nil); status != 202 {
		t.Fatalf("B stop: %d %s", status, data)
	}
	waitForSandboxState(t, ownerB, b, "stopped", 3*time.Minute)
	if status, data := call(t, http.MethodPost, "/api/v1/sandboxes/"+b+"/start", ownerB, nil); status != 202 {
		t.Fatalf("B restart: %d %s", status, data)
	}
	waitForSandboxReady(t, ownerB, b)
	execOutput(t, ownerB, b, `test "$(wc -c < /workspace/kept)" = 4194304 && test "$(wc -c < /data/kept)" = 4194304`)

	// Unknown pre-existing content must not be silently reparented, discarded
	// by the daemon, or made writable without the requested hard ceiling.
	foreignVolume := createVolume(t, ownerA, name+"-uncertain")
	foreignData := filepath.Join(root, "volumes", foreignVolume, "data")
	if err := os.MkdirAll(foreignData, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(foreignData, "unattributed"), []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	status, data = call(t, http.MethodPost, "/api/v1/sandboxes", ownerA, map[string]any{"cpu": 0.5, "memory": 256 << 20, "disk": 32 << 20, "snapshot": snapshot, "idle_stop": 0, "volumes": []map[string]string{{"volume": foreignVolume, "path": "/data"}}})
	var refused sandboxView
	mustJSON(t, data, &refused)
	if status != 201 {
		t.Fatalf("queue uncertain content: %d %s", status, data)
	}
	t.Cleanup(func() { deleteSandbox(t, ownerA, refused.ID) })
	failed := waitForSandboxState(t, ownerA, refused.ID, "failed", time.Minute)
	if failed.Cause == nil || *failed.Cause != "runtime_create_failed" {
		t.Fatalf("uncertain content did not fail closed: %+v", failed)
	}
	if kept, err := os.ReadFile(filepath.Join(foreignData, "unattributed")); err != nil || string(kept) != "keep" {
		t.Fatalf("uncertain content changed: %q, %v", kept, err)
	}
}
