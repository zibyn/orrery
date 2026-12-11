//go:build e2e

package e2e

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/zibyn/orrery/client"
)

// sdkClient is the public Go SDK pointed at the running e2e deployment; the
// exec-log-stream and files-api parity halves run inside TestExecLogStream and
// TestFilesAPI to share their Sandboxes.
func sdkClient(t *testing.T) *client.Client {
	t.Helper()
	return client.New(apiURL(), adminToken(t))
}

// TestSDKParityGPUSandboxReady runs M1 "gpu-sandbox-ready" through the client
// package on a real GPU host and compares it with the REST view.
func TestSDKParityGPUSandboxReady(t *testing.T) {
	admin := adminToken(t)
	host := startGPUHost(t, "e2e-sdk-gpu")
	waitForNodeReady(t, admin, host.nodeName)
	node := findNode(t, admin, host.nodeName)
	cards := requireGPUs(t, node)
	setGPUQuota(t, admin, int32(cards), int32(cards)+2)
	ctx := context.Background()
	c := sdkClient(t)

	body := gpuSandboxBody(t, node, 1)
	cpu := body["cpu"].(float64)
	memory := int64(body["memory"].(int))
	idleStop := int32(body["idle_stop"].(int))
	snapshot := body["snapshot"].(string)
	req := client.CreateSandboxRequest{
		Name:     strPtr(fmt.Sprintf("sdk-gpu-%d", time.Now().UnixNano())),
		CPU:      &cpu,
		Memory:   &memory,
		IdleStop: &idleStop,
		Snapshot: &snapshot,
		GPU:      &client.SandboxGPU{Count: 1},
	}
	created, err := c.CreateSandbox(ctx, req, "")
	if err != nil {
		t.Fatalf("sdk CreateSandbox: %v", err)
	}
	t.Cleanup(func() { _, _ = c.DeleteSandbox(context.Background(), created.ID) })
	ready, err := c.GetSandbox(ctx, created.ID, "ready")
	if err != nil {
		t.Fatalf("sdk wait_for=ready: %v", err)
	}
	if ready.State != "ready" || ready.GPU == nil || ready.GPU.Count != 1 {
		t.Fatalf("sdk Sandbox = %+v", ready)
	}

	// The REST view of the same Sandbox agrees.
	direct := getSandbox(t, admin, created.ID)
	if direct.State != ready.State || direct.CPU != ready.CPU || direct.Memory != ready.Memory ||
		direct.GPU == nil || direct.GPU.Count != ready.GPU.Count {
		t.Fatalf("sdk Sandbox = %+v, REST = %+v", ready, direct)
	}

	// The container sees exactly the allocated card.
	assigned := psqlCount(t, "SELECT gpu_uuid FROM gpu_allocations WHERE sandbox_id = '"+created.ID+"'")
	if assigned == "" {
		t.Fatalf("no GPU allocation for Sandbox %s", created.ID)
	}
	seen := remoteGPUUUIDs(t, host, created.ID)
	if len(seen) != 1 || seen[0] != assigned {
		t.Fatalf("the Sandbox sees %v, want the allocated card %s", seen, assigned)
	}

	// The SDK capacity view matches the REST one.
	capacity, err := c.Capacity(ctx)
	if err != nil {
		t.Fatalf("sdk Capacity: %v", err)
	}
	var allocated, total int
	for _, item := range capacity.Items {
		if item.NodeID != node.ID {
			continue
		}
		for _, gpu := range item.GPUs {
			allocated += gpu.Allocated
			total += gpu.Total
		}
	}
	restAllocated, restTotal := gpuCapacity(t, admin, node.ID)
	if allocated != restAllocated || total != restTotal || allocated != 1 || total != cards {
		t.Fatalf("sdk capacity = %d/%d, REST = %d/%d, want 1/%d",
			allocated, total, restAllocated, restTotal, cards)
	}

	// Deleting through the SDK releases the card.
	if _, err := c.DeleteSandbox(ctx, created.ID); err != nil {
		t.Fatalf("sdk DeleteSandbox: %v", err)
	}
	waitForGPUCapacity(t, admin, node.ID, 0)
	if used := myQuota(t, admin).GPUs.Used; used != 0 {
		t.Fatalf("GPU quota used after delete = %d, want 0", used)
	}
}

func strPtr(s string) *string { return &s }

// TestSDKParityUsageAndDiagnostics proves the SDK seams for ticket 06 against a
// real deployment: an explicit unlimited disk, live usage with unknown values
// distinct from zero, the two startup-diagnostic reasons with a fix, and
// cross-owner usage staying unreadable.
func TestSDKParityUsageAndDiagnostics(t *testing.T) {
	admin := adminToken(t)
	raiseSandboxQuota(t, admin, 10)

	suffix := time.Now().UnixNano()
	name := fmt.Sprintf("e2e-sdk-usage-%d", suffix)
	state, dataRoot := enrollAgent(t, admin, name)
	startAgent(t, state, dataRoot)
	waitForNodeReady(t, admin, name)

	ctx := context.Background()
	c := sdkClient(t)
	cpu, memory, idle := 0.5, int64(128<<20), int32(0)
	unlimited := int64(0)
	created, err := c.CreateSandbox(ctx, client.CreateSandboxRequest{
		Name: strPtr(name), CPU: &cpu, Memory: &memory, IdleStop: &idle, Disk: &unlimited,
	}, "")
	if err != nil {
		t.Fatalf("sdk CreateSandbox with disk 0: %v", err)
	}
	t.Cleanup(func() { _, _ = c.DeleteSandbox(context.Background(), created.ID) })
	ready, err := c.GetSandbox(ctx, created.ID, "ready")
	if err != nil {
		t.Fatalf("sdk wait_for=ready: %v", err)
	}
	if ready.Disk != 0 {
		t.Fatalf("effective disk = %d, want explicit 0 (unlimited)", ready.Disk)
	}

	usage := waitForSDKUsage(t, c, created.ID, func(u *client.SandboxUsage) bool {
		return u.Freshness != "unavailable"
	}, 60*time.Second)
	if usage.DiskBytes == nil && !slices.Contains(usage.Unavailable, "disk") {
		t.Fatalf("disk_bytes is null but unavailable = %v", usage.Unavailable)
	}
	if usage.DiskBytes != nil && slices.Contains(usage.Unavailable, "disk") {
		t.Fatalf("disk_bytes = %d but disk is listed unavailable", *usage.DiskBytes)
	}

	run := func(req client.ExecRequest) *client.Exec {
		t.Helper()
		started, err := c.CreateExec(ctx, created.ID, req, "")
		if err != nil {
			t.Fatalf("sdk CreateExec: %v", err)
		}
		finished, err := c.FollowOutput(ctx, started.ID, io.Discard, io.Discard)
		if err != nil {
			t.Fatalf("sdk FollowOutput: %v", err)
		}
		return finished
	}
	missing := run(client.ExecRequest{Argv: []string{"e2e-definitely-not-a-command-" + fmt.Sprint(suffix)}})
	if missing.Result == nil || missing.Result.Cause != "start_failed" ||
		missing.Result.Stage == nil || *missing.Result.Stage != "exec_start" ||
		missing.Result.Reason == nil || *missing.Result.Reason != "command_not_found" {
		t.Fatalf("missing command result = %+v", missing.Result)
	}
	badCwd := run(client.ExecRequest{Argv: []string{"sh", "-c", "true"}, Cwd: "no-such-cwd"})
	if badCwd.Result == nil || badCwd.Result.Reason == nil || *badCwd.Result.Reason != "cwd_not_found" {
		t.Fatalf("missing cwd result = %+v", badCwd.Result)
	}
	fixed := run(client.ExecRequest{Argv: []string{"sh", "-c", "printf fixed"}})
	if fixed.Result == nil || fixed.Result.Cause != "exited" || fixed.Result.ExitCode == nil ||
		*fixed.Result.ExitCode != 0 || fixed.Result.Reason != nil {
		t.Fatalf("fixed command result = %+v", fixed.Result)
	}

	// Another owner cannot read this instance's usage.
	other := client.New(apiURL(), userToken(t, "--name", name+"-other"))
	if _, err := other.GetSandboxUsage(ctx, created.ID); err == nil {
		t.Fatal("cross-owner usage was readable")
	} else {
		var problem *client.Error
		if !errors.As(err, &problem) || problem.Status != http.StatusNotFound {
			t.Fatalf("cross-owner usage error = %v, want 404 not_found", err)
		}
	}
}

func waitForSDKUsage(t *testing.T, c *client.Client, id string, ok func(*client.SandboxUsage) bool, timeout time.Duration) *client.SandboxUsage {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last *client.SandboxUsage
	for {
		usage, err := c.GetSandboxUsage(context.Background(), id)
		if err != nil {
			t.Fatalf("sdk GetSandboxUsage: %v", err)
		}
		last = usage
		if ok(usage) {
			return usage
		}
		if time.Now().After(deadline) {
			t.Fatalf("usage never satisfied the predicate: %+v", last)
		}
		time.Sleep(time.Second)
	}
}

// TestSDKParityPython is the Python half of the "sdk-parity" acceptance
// scenario (#110): sdk/python/tests/parity.py drives exec-log-stream and
// files-api through the Python SDK against this deployment, plus
// gpu-sandbox-ready when a GPU host is connected. The Go half is #108.
func TestSDKParityPython(t *testing.T) {
	admin := adminToken(t)
	raiseSandboxQuota(t, admin, 10)

	suffix := time.Now().UnixNano()
	nodeName := fmt.Sprintf("e2e-sdk-parity-%d", suffix)
	state, dataRoot := enrollAgent(t, admin, nodeName)
	startAgent(t, state, dataRoot)
	waitForNodeReady(t, admin, nodeName)

	env := append(os.Environ(),
		"ORRERY_SANDBOX_API_URL="+apiURL(),
		"ORRERY_SANDBOX_TOKEN="+admin,
	)
	if os.Getenv("ORRERY_E2E_GPU_SSH") != "" {
		host := startGPUHost(t, "e2e-sdk-parity-gpu")
		waitForNodeReady(t, admin, host.nodeName)
		cards := requireGPUs(t, findNode(t, admin, host.nodeName))
		setGPUQuota(t, admin, 1, int32(cards)+2)
		env = append(env,
			"ORRERY_PARITY_GPU=1",
			"ORRERY_E2E_GPU_SNAPSHOT="+envOr("ORRERY_E2E_GPU_SNAPSHOT", "cuda"),
		)
	}

	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatalf("python3 is required for the Python sdk-parity half: %v", err)
	}
	cmd := exec.Command(python, filepath.Join("..", "sdk", "python", "tests", "parity.py"))
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("sdk-parity (python): %v\n%s", err, out)
	}
	t.Logf("sdk-parity (python):\n%s", out)
}
