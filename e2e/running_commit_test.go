//go:build e2e

package e2e

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

// TestRunningCommitSurvivesNodeLoss is #315's scenario (runtime.md §16): a
// ready Sandbox's periodic commit (ORRERY_TEST_SANDBOX_COMMIT_INTERVAL, 5s
// under scripts/e2e.sh) makes what it wrote under /workspace its head
// Generation while it runs, so when its Node is declared lost a start on
// another Node restores the file. #316 rides along: POST …/commit with
// wait_for=committed takes a file under /workspace and one on a Volume off
// the Node together, and a stopped Sandbox refuses the commit with 409.
func TestRunningCommitSurvivesNodeLoss(t *testing.T) {
	admin := adminToken(t)
	raiseSandboxQuota(t, admin, 10)
	suffix := time.Now().UnixNano()

	// A is enrolled first, so placement prefers it while both are ready.
	nodeA, agentA := startAgentNode(t, admin, fmt.Sprintf("e2e-running-commit-a-%d", suffix))
	nodeB, _ := startAgentNode(t, admin, fmt.Sprintf("e2e-running-commit-b-%d", suffix))

	volume := fmt.Sprintf("running-commit-%d", suffix)
	createVolume(t, admin, volume)
	id := createReadySandboxWith(t, admin, map[string]any{
		"name": fmt.Sprintf("running-commit-%d", suffix), "cpu": 0.5, "memory": 256 << 20, "idle_stop": 0,
		"volumes": []map[string]string{{"volume": volume, "path": "/data"}},
	})
	t.Cleanup(func() { deleteSandbox(t, admin, id) })
	if sb := getSandbox(t, admin, id); sb.NodeID == nil || *sb.NodeID != nodeA.ID {
		t.Fatalf("Sandbox node_id = %v, want the older Node %s", sb.NodeID, nodeA.ID)
	}
	runExecScript(t, admin, id, `printf 'kept\n' > /workspace/notes`)

	// The periodic commit makes a head while the Sandbox stays ready.
	head := func() string {
		return psqlCount(t, fmt.Sprintf("SELECT coalesce(head_generation_id::text, '') FROM sandboxes WHERE id = '%s'", id))
	}
	deadline := time.Now().Add(2 * time.Minute)
	for head() == "" {
		if time.Now().After(deadline) {
			t.Fatal("no running commit within 2 minutes")
		}
		time.Sleep(time.Second)
	}
	if sb := getSandbox(t, admin, id); sb.State != "ready" {
		t.Fatalf("Sandbox state after a running commit = %q, want ready", sb.State)
	}

	// An explicit commit takes the filesystem and the Volume off the Node.
	runExecScript(t, admin, id, `printf 'fs\n' > /workspace/requested && printf 'vol\n' > /data/requested`)
	status, data := call(t, http.MethodPost, "/api/v1/sandboxes/"+id+"/commit", admin, nil)
	var requested sandboxView
	mustJSON(t, data, &requested)
	if status != http.StatusAccepted || !requested.CommitPending {
		t.Fatalf("commit: %d %s, want 202 with commit_pending", status, data)
	}
	status, data = call(t, http.MethodGet, "/api/v1/sandboxes/"+id+"?wait_for=committed", admin, nil)
	var committed sandboxView
	mustJSON(t, data, &committed)
	if status != http.StatusOK || committed.CommitPending || committed.State != "ready" {
		t.Fatalf("wait_for=committed: %d %s", status, data)
	}

	// Node A becomes unreachable and is declared lost.
	agentA.stop()
	deadline = time.Now().Add(60 * time.Second)
	for getNode(t, admin, nodeA.ID).Status != "unavailable" {
		if time.Now().After(deadline) {
			t.Fatalf("Node %s stayed reachable after its Agent stopped", nodeA.ID)
		}
		time.Sleep(500 * time.Millisecond)
	}
	if status, data := call(t, http.MethodPost, "/api/v1/nodes/"+nodeA.ID+"/declare-lost", admin, nil); status != http.StatusAccepted {
		t.Fatalf("declare Node lost: %d %s", status, data)
	}
	waitForSandboxState(t, admin, id, "stopped", time.Minute)
	if status, data := call(t, http.MethodPost, "/api/v1/sandboxes/"+id+"/commit", admin, nil); status != http.StatusConflict {
		t.Fatalf("commit of a stopped Sandbox: %d %s, want 409", status, data)
	}

	if status, data := call(t, http.MethodPost, "/api/v1/sandboxes/"+id+"/start", admin, nil); status != http.StatusAccepted {
		t.Fatalf("start: %d %s", status, data)
	}
	sb := waitForSandboxReady(t, admin, id)
	if sb.NodeID == nil || *sb.NodeID != nodeB.ID {
		t.Fatalf("restarted on %v, want Node B %s", sb.NodeID, nodeB.ID)
	}
	out, errOut, code := execInSandbox(t, admin, id, "cat", "/workspace/notes", "/workspace/requested", "/data/requested")
	if code != 0 || strings.Join(strings.Fields(out), " ") != "kept fs vol" {
		t.Fatalf("files on B: exit %d %q %s", code, out, errOut)
	}
}
