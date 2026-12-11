//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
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
	a, volumeA := makeSandbox(ownerA, "-a")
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

	// /usage reports the project meter that enforced the ceiling, not an
	// Allocation or the node disk. A hit its 32 MiB ceiling in two places.
	usageA := waitForSandboxUsage(t, ownerA, a, func(u usageView) bool {
		return u.DiskBytes != nil && *u.DiskBytes >= 24<<20
	}, time.Minute)
	if got := *usageA.DiskBytes; got > 32<<20 {
		t.Fatalf("A disk_bytes = %d, want at most the 32 MiB project ceiling", got)
	}
	if slices.Contains(usageA.Unavailable, "disk") {
		t.Fatalf("A unavailable = %v, want a disk reading", usageA.Unavailable)
	}

	// A full Sandbox still commits and stops, and its ceiling survives the
	// restart because it is the same persisted project.
	if status, data := call(t, http.MethodPost, "/api/v1/sandboxes/"+a+"/stop", ownerA, nil); status != 202 {
		t.Fatalf("A stop at its ceiling: %d %s", status, data)
	}
	waitForSandboxState(t, ownerA, a, "stopped", 3*time.Minute)
	if status, data := call(t, http.MethodPost, "/api/v1/sandboxes/"+a+"/start", ownerA, nil); status != 202 {
		t.Fatalf("A restart: %d %s", status, data)
	}
	waitForSandboxReady(t, ownerA, a)
	// The stopped Volume cache left the project, so refill it: the same
	// persisted ceiling, not a fresh unlimited project, must reject the write.
	out, stderr, code = execInSandbox(t, ownerA, a, "python3", "-c", `import errno, os
try:
    with open('/data/over-limit', 'wb', buffering=0) as f:
        for _ in range(20):
            f.write(b'z' * (1<<20)); os.fsync(f.fileno())
except OSError as e:
    assert e.errno == errno.EDQUOT, ('not project quota', e.errno)
    print('restart-limit')
else:
    raise AssertionError('hard limit was lost across stop/start')`)
	if code != 0 || strings.TrimSpace(out) != "restart-limit" {
		t.Fatalf("restarted ceiling: exit=%d stdout=%q stderr=%q", code, out, stderr)
	}
	if usage := waitForSandboxUsage(t, ownerA, a, func(u usageView) bool {
		return u.DiskBytes != nil && *u.DiskBytes >= 24<<20
	}, time.Minute); *usage.DiskBytes > 32<<20 {
		t.Fatalf("restarted disk_bytes = %d, want the same project charge", *usage.DiskBytes)
	}

	// A stopped Sandbox releases its Volume. A new holder must become the
	// project's owner before it can write: its charge is its own writes, not
	// the previous holder's leftover blocks.
	if status, data := call(t, http.MethodPost, "/api/v1/sandboxes/"+a+"/stop", ownerA, nil); status != 202 {
		t.Fatalf("A second stop: %d %s", status, data)
	}
	waitForSandboxState(t, ownerA, a, "stopped", 3*time.Minute)
	c := createReadySandboxWith(t, ownerB, map[string]any{
		"name": name + "-c", "cpu": 0.5, "memory": 256 << 20, "disk": 32 << 20,
		"snapshot": snapshot, "idle_stop": 0,
		"volumes": []map[string]string{{"volume": volumeA, "path": "/data"}},
	})
	t.Cleanup(func() { deleteSandbox(t, ownerB, c) })
	execOutput(t, ownerB, c, `python3 -c "import os
a=open('/workspace/kept','wb'); a.write(b'c'*(2<<20)); a.flush(); os.fsync(a.fileno()); a.close()
a=open('/data/handoff','wb'); a.write(b'c'*(4<<20)); a.flush(); os.fsync(a.fileno()); a.close()"`)
	if usage := waitForSandboxUsage(t, ownerB, c, func(u usageView) bool {
		return u.DiskBytes != nil && *u.DiskBytes >= 4<<20
	}, time.Minute); *usage.DiskBytes > 16<<20 {
		t.Fatalf("new holder disk_bytes = %d, want its own writes only", *usage.DiskBytes)
	}
	if status, data := call(t, http.MethodPost, "/api/v1/sandboxes/"+c+"/commit", ownerB, nil); status != 202 {
		t.Fatalf("C commit: %d %s", status, data)
	}
	if status, data := call(t, http.MethodGet, "/api/v1/sandboxes/"+c+"?wait_for=committed", ownerB, nil); status != 200 {
		t.Fatalf("C wait_for=committed: %d %s", status, data)
	}

	// Delete and recreate reuses neither the previous holder's charge nor its
	// project ID while blocks remain: the fresh Sandbox starts near zero.
	if status, data := call(t, http.MethodPost, "/api/v1/sandboxes/"+c+"/stop", ownerB, nil); status != 202 {
		t.Fatalf("C stop: %d %s", status, data)
	}
	waitForSandboxState(t, ownerB, c, "stopped", 3*time.Minute)
	deleteSandbox(t, ownerA, a)
	deleteSandbox(t, ownerB, c)
	d := createReadySandboxWith(t, ownerB, map[string]any{
		"name": name + "-d", "cpu": 0.5, "memory": 256 << 20, "disk": 32 << 20,
		"snapshot": snapshot, "idle_stop": 0,
		"volumes": []map[string]string{{"volume": volumeA, "path": "/data"}},
	})
	t.Cleanup(func() { deleteSandbox(t, ownerB, d) })
	execOutput(t, ownerB, d, `python3 -c "import os
a=open('/workspace/recreated','wb'); a.write(b'd'*(1<<20)); a.flush(); os.fsync(a.fileno()); a.close()"`)
	if usage := waitForSandboxUsage(t, ownerB, d, func(u usageView) bool {
		return u.DiskBytes != nil
	}, time.Minute); *usage.DiskBytes >= 8<<20 {
		t.Fatalf("recreated disk_bytes = %d, want no inherited charge", *usage.DiskBytes)
	}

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

// usageView is the parts of GET /sandboxes/{id}/usage this test reads.
type usageView struct {
	Freshness   string   `json:"freshness"`
	DiskBytes   *int64   `json:"disk_bytes"`
	Unavailable []string `json:"unavailable"`
}

// waitForSandboxUsage polls the owner's usage endpoint until the disk reading
// satisfies ok. A sample from before the workload is not accepted, so a value
// only passes after the next sampling round.
func waitForSandboxUsage(t *testing.T, owner, id string, ok func(usageView) bool, timeout time.Duration) usageView {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last usageView
	for {
		status, data := call(t, http.MethodGet, "/api/v1/sandboxes/"+id+"/usage", owner, nil)
		if status != http.StatusOK {
			t.Fatalf("usage %s: %d %s", id, status, data)
		}
		if err := json.Unmarshal(data, &last); err != nil {
			t.Fatalf("usage %s: %v (%s)", id, err, data)
		}
		if ok(last) {
			return last
		}
		if time.Now().After(deadline) {
			t.Fatalf("usage %s never satisfied the disk predicate: %+v", id, last)
		}
		time.Sleep(time.Second)
	}
}
