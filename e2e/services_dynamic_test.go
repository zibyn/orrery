//go:build e2e

package e2e

import (
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

// TestServiceDynamicEndpoints is ticket 06's end-to-end scenario: an
// application runs before its dependency; the Endpoint is added and marked
// ready, and the application connects by Service name without a restart. A
// stopped Endpoint clears ready, so the name answers NODATA and the connection
// fails; a restarted Endpoint that comes back on a new address reconnects after
// the caller marks it ready again.
func TestServiceDynamicEndpoints(t *testing.T) {
	if composeArgs() == nil || os.Getenv("ORRERY_CONFIG_DIR") == "" {
		t.Skip("needs the Compose stack and its config.yaml (scripts/e2e.sh)")
	}
	admin := adminToken(t)
	raiseSandboxQuota(t, admin, 10)
	suffix := time.Now().UnixNano()
	node, _ := startAgentNode(t, admin, fmt.Sprintf("e2e-dynamic-%d", suffix))
	if got := capabilityValues(node)["service_dns"]; got != "enforced" {
		t.Fatalf("service_dns = %q, want enforced (capabilities %v)", got, node.Capabilities)
	}
	sandbox := func(name string) string {
		id := createReadySandboxWith(t, admin, map[string]any{
			"name": fmt.Sprintf("%s-%d", name, suffix), "cpu": 0.5, "memory": 64 << 20, "idle_stop": 0,
		})
		t.Cleanup(func() { _, _ = call(t, http.MethodDelete, "/api/v1/sandboxes/"+id, admin, nil) })
		return id
	}

	app := sandbox("dynamic-app")
	endpoint := sandbox("dynamic-endpoint")
	listen(t, admin, endpoint)
	addr1 := waitSandboxAddress(t, admin, endpoint)

	serviceName := fmt.Sprintf("cache-%d", suffix)
	status, data := call(t, http.MethodPost, "/api/v1/services", admin, map[string]any{
		"name": serviceName, "ports": []int{28001},
	})
	if status != http.StatusCreated {
		t.Fatalf("create Service: %d %s", status, data)
	}
	var svc struct {
		ID string `json:"id"`
	}
	mustJSON(t, data, &svc)
	t.Cleanup(func() { _, _ = call(t, http.MethodDelete, "/api/v1/services/"+svc.ID, admin, nil) })

	// The application is already running when the Endpoint joins and becomes
	// ready; the name resolves and the Access Edge opens without a restart.
	if status, data := call(t, http.MethodPost, "/api/v1/services/"+svc.ID+"/endpoints", admin,
		map[string]any{"sandbox_id": endpoint}); status != http.StatusCreated {
		t.Fatalf("add Endpoint: %d %s", status, data)
	}
	markEndpointReady(t, admin, svc.ID, endpoint)
	if resolved := waitServiceName(t, admin, app, serviceName); resolved != addr1 {
		t.Fatalf("%s resolves to %s, want the Endpoint address %s", serviceName, resolved, addr1)
	}
	connectByName(t, admin, app, serviceName, true)

	// The Endpoint stops: its ready is cleared, the name answers NODATA and a
	// new connection fails.
	if status, data := call(t, http.MethodPost, "/api/v1/sandboxes/"+endpoint+"/stop", admin, nil); status != http.StatusAccepted {
		t.Fatalf("stop Endpoint: %d %s", status, data)
	}
	if status, data := call(t, http.MethodGet, "/api/v1/sandboxes/"+endpoint+"?wait_for=stopped", admin, nil); status != http.StatusOK {
		t.Fatalf("wait_for=stopped: %d %s", status, data)
	}
	waitServiceNameGone(t, admin, app, serviceName)
	connectByName(t, admin, app, serviceName, false)

	// The restart allocates a new address; it stays not ready until the caller
	// re-marks it, and only then do DNS and the Access Edge use the new address.
	if status, data := call(t, http.MethodPost, "/api/v1/sandboxes/"+endpoint+"/start", admin, nil); status != http.StatusAccepted {
		t.Fatalf("start Endpoint: %d %s", status, data)
	}
	if status, data := call(t, http.MethodGet, "/api/v1/sandboxes/"+endpoint+"?wait_for=ready", admin, nil); status != http.StatusOK {
		t.Fatalf("wait_for=ready: %d %s", status, data)
	}
	addr2 := waitSandboxAddress(t, admin, endpoint)
	if addr2 == addr1 {
		t.Fatalf("the restarted Endpoint kept address %s, so the address change is not exercised", addr1)
	}
	// A restarted Sandbox is not ready until the caller says so.
	if resolved, ok := resolveServiceName(t, admin, app, serviceName); ok {
		t.Fatalf("%s still resolves to %s after a restart before re-marking ready", serviceName, resolved)
	}
	markEndpointReady(t, admin, svc.ID, endpoint)
	if resolved := waitServiceName(t, admin, app, serviceName); resolved != addr2 {
		t.Fatalf("%s resolves to %s, want the new Endpoint address %s", serviceName, resolved, addr2)
	}
	connectByName(t, admin, app, serviceName, true)
}

// markEndpointReady PATCHes an Endpoint ready and fails on anything but 200.
func markEndpointReady(t *testing.T, admin, serviceID, sandboxID string) {
	t.Helper()
	if status, data := call(t, http.MethodPatch, "/api/v1/services/"+serviceID+"/endpoints/"+sandboxID, admin,
		map[string]any{"ready": true}); status != http.StatusOK {
		t.Fatalf("mark Endpoint ready: %d %s", status, data)
	}
}

// resolveServiceName asks the Sandbox's libc for the Service name; ok is false
// on NODATA as well as NXDOMAIN, which is all the caller can observe.
func resolveServiceName(t *testing.T, admin, sandboxID, name string) (string, bool) {
	t.Helper()
	stdout, _, code := execInSandbox(t, admin, sandboxID, "getent", "hosts", name)
	fields := strings.Fields(stdout)
	if code != 0 || len(fields) == 0 {
		return "", false
	}
	return fields[0], true
}

// waitServiceNameGone waits for the pushed Services set to drop the Endpoint,
// after which the name answers NODATA.
func waitServiceNameGone(t *testing.T, admin, sandboxID, name string) {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for {
		if _, ok := resolveServiceName(t, admin, sandboxID, name); !ok {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("Sandbox %s still resolved %s after its Endpoint stopped", sandboxID, name)
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// connectByName dials the Service name and port from inside the application and
// reports whether the result matches want.
func connectByName(t *testing.T, admin, sandboxID, name string, want bool) {
	t.Helper()
	_, stderr, code := execInSandbox(t, admin, sandboxID, "nc", "-z", "-w", "3", name, "28001")
	if got := code == 0; got != want {
		t.Fatalf("nc %s:28001 exit %d, want reachable %v: %s", name, code, want, stderr)
	}
}
