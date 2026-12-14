//go:build e2e

package e2e

import (
	"fmt"
	"net/http"
	"testing"
	"time"
)

// waitSandboxAddress returns the API's address for a running Sandbox; it is
// recorded from the Agent's running report, so it can trail ready briefly.
func waitSandboxAddress(t *testing.T, admin, id string) string {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		status, data := call(t, http.MethodGet, "/api/v1/sandboxes/"+id, admin, nil)
		if status != http.StatusOK {
			t.Fatalf("get Sandbox %s: %d %s", id, status, data)
		}
		var sb struct {
			Address string `json:"address"`
		}
		mustJSON(t, data, &sb)
		if sb.Address != "" {
			return sb.Address
		}
		if time.Now().After(deadline) {
			t.Fatalf("Sandbox %s has no address", id)
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// assertReachSoon waits for an Access Edge to take effect: SandboxLinks is
// pushed on the reconcile tick after an address changes.
func assertReachSoon(t *testing.T, admin, from, addr string, port int) {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for {
		e := createExec(t, admin, from, map[string]any{"argv": []string{"nc", "-z", "-w", "3", addr, fmt.Sprint(port)}})
		result := waitExecFinished(t, admin, e.ID, 30*time.Second).Result
		if result != nil && result.ExitCode != nil && *result.ExitCode == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("Sandbox %s never reached %s:%d (last result %+v)", from, addr, port, result)
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// execOutput runs a shell script in a Sandbox and returns its stdout.
func execOutput(t *testing.T, admin, id, script string) string {
	t.Helper()
	e := createExec(t, admin, id, map[string]any{"argv": []string{"sh", "-c", script}})
	assertExitedWith(t, waitExecFinished(t, admin, e.ID, 120*time.Second), "exited")
	return execStdout(t, admin, e.ID)
}
