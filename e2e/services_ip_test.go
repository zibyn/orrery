//go:build e2e

package e2e

import (
	"fmt"
	"net/http"
	"os"
	"testing"
	"time"
)

// TestServiceAccessByAddress is #03's single-Node scenario before DNS exists:
// an application Sandbox runs first; a Service, a ready endpoint and a
// Binding added afterwards compile into an Access Edge, so the application
// reaches the endpoint's address:port and nothing else. An unbound Sandbox
// cannot reach it, and after unbinding the application is cut off again.
func TestServiceAccessByAddress(t *testing.T) {
	if composeArgs() == nil || os.Getenv("ORRERY_CONFIG_DIR") == "" {
		t.Skip("needs the Compose stack and its config.yaml (scripts/e2e.sh)")
	}
	admin := adminToken(t)
	raiseSandboxQuota(t, admin, 10)
	suffix := time.Now().UnixNano()
	node, _ := startAgentNode(t, admin, fmt.Sprintf("e2e-services-%d", suffix))
	if got := capabilityValues(node)["sandbox_links"]; got != "enforced" {
		t.Fatalf("sandbox_links = %q, want enforced (capabilities %v)", got, node.Capabilities)
	}
	sandbox := func(name string, extra map[string]any) string {
		body := map[string]any{"name": fmt.Sprintf("%s-%d", name, suffix), "cpu": 0.5, "memory": 64 << 20, "idle_stop": 0}
		for k, v := range extra {
			body[k] = v
		}
		id := createReadySandboxWith(t, admin, body)
		t.Cleanup(func() { _, _ = call(t, http.MethodDelete, "/api/v1/sandboxes/"+id, admin, nil) })
		return id
	}

	// The application is already running and in Egress Mode none before the
	// dependency exists: only the Access Edge can let it out.
	app := sandbox("svc-app", map[string]any{"egress": map[string]any{"mode": "none"}})
	endpoint := sandbox("svc-endpoint", nil)
	unbound := sandbox("svc-unbound", nil)
	listen(t, admin, endpoint)
	addr := waitSandboxAddress(t, admin, endpoint)

	status, data := call(t, http.MethodPost, "/api/v1/services", admin, map[string]any{
		"name": fmt.Sprintf("postgres-%d", suffix), "ports": []int{28001},
	})
	if status != http.StatusCreated {
		t.Fatalf("create Service: %d %s", status, data)
	}
	var svc struct {
		ID string `json:"id"`
	}
	mustJSON(t, data, &svc)
	t.Cleanup(func() { _, _ = call(t, http.MethodDelete, "/api/v1/services/"+svc.ID, admin, nil) })
	if status, data := call(t, http.MethodPost, "/api/v1/services/"+svc.ID+"/endpoints", admin,
		map[string]any{"sandbox_id": endpoint}); status != http.StatusCreated {
		t.Fatalf("add Endpoint: %d %s", status, data)
	}
	if status, data := call(t, http.MethodPatch, "/api/v1/services/"+svc.ID+"/endpoints/"+endpoint, admin,
		map[string]any{"ready": true}); status != http.StatusOK {
		t.Fatalf("mark Endpoint ready: %d %s", status, data)
	}
	if status, data := call(t, http.MethodPost, "/api/v1/sandboxes/"+app+"/bindings", admin,
		map[string]any{"service": svc.ID}); status != http.StatusCreated {
		t.Fatalf("bind the application: %d %s", status, data)
	}

	// The positive check first: until the edge reaches the Node, the endpoint
	// only has its drop-all chain.
	assertReachSoon(t, admin, app, addr, 28001)
	assertReach(t, admin, app, addr, 28002, false)
	assertReach(t, admin, unbound, addr, 28001, false)

	if status, data := call(t, http.MethodDelete, "/api/v1/sandboxes/"+app+"/bindings/"+svc.ID, admin, nil); status != http.StatusAccepted {
		t.Fatalf("unbind the application: %d %s", status, data)
	}
	assertUnreachableSoon(t, admin, app, addr, 28001)
}

// assertUnreachableSoon waits for a removed Access Edge to take effect; the
// Control Plane pushes the new set on a reconcile tick.
func assertUnreachableSoon(t *testing.T, admin, from, addr string, port int) {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for {
		e := createExec(t, admin, from, map[string]any{"argv": []string{"nc", "-z", "-w", "1", addr, fmt.Sprint(port)}})
		result := waitExecFinished(t, admin, e.ID, 30*time.Second).Result
		if result == nil || result.ExitCode == nil || *result.ExitCode != 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("Sandbox %s still reached %s:%d after unbinding", from, addr, port)
		}
		time.Sleep(250 * time.Millisecond)
	}
}
