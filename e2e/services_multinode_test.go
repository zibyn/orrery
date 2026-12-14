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

// TestServiceAcrossNodes is ticket 07's cross-Node scenario (runtime.md §15):
// a consumer and a ready Endpoint run on different Nodes and resolve and reach
// each other over the Mesh; after the Endpoint moves to another Node the
// consumer resolves the new address and reconnects. Two Agents on one host
// collide on orrery0 and orrery-wg, so it needs a second host:
//
//	ORRERY_E2E_GPU_SSH=user@host ORRERY_E2E_MESH_ENDPOINT=host:51820 make e2e -run ServiceAcrossNodes
//
// The SSH login must reach root (directly or with sudo -n), and the remote
// host needs containerd and kernel WireGuard. The endpoint defaults to the SSH
// host on port 51820, which must be reachable over UDP from this machine.
func TestServiceAcrossNodes(t *testing.T) {
	if os.Getenv("ORRERY_E2E_GPU_SSH") == "" {
		t.Skip("ORRERY_E2E_GPU_SSH is not set; Service across Nodes needs a second host " +
			"(two Agents on one host collide on the bridge and orrery-wg)")
	}
	admin := adminToken(t)
	raiseSandboxQuota(t, admin, 10)
	suffix := time.Now().UnixNano()
	meshEndpoint := os.Getenv("ORRERY_E2E_MESH_ENDPOINT")
	if meshEndpoint == "" {
		target := os.Getenv("ORRERY_E2E_GPU_SSH")
		meshEndpoint = target[strings.LastIndex(target, "@")+1:] + ":51820"
	}

	// Enroll this machine's Node first so it is the older one and wins a
	// placement tie, then start the remote Node with the Mesh endpoint.
	localName := fmt.Sprintf("e2e-svc-mesh-local-%d", suffix)
	state, dataRoot := enrollAgent(t, admin, localName)
	remote := startRemoteHost(t, "e2e-svc-mesh-remote", func(*localHost) []string {
		return []string{"--mesh-endpoint", meshEndpoint, "--sandbox-subnet", "10.214.0.0/16"}
	})
	waitForNodeReady(t, admin, remote.nodeName)
	far := findNode(t, admin, remote.nodeName)
	for _, capability := range []string{"service_dns", "sandbox_links"} {
		if got := capabilityValues(far)[capability]; got != "enforced" {
			t.Fatalf("remote %s = %q, want enforced (capabilities %v)", capability, got, far.Capabilities)
		}
	}
	startAgentWith(t, state, dataRoot)
	waitForNodeReady(t, admin, localName)
	near := findNode(t, admin, localName)

	create := func(name string, extra map[string]any, wantNode string) string {
		t.Helper()
		body := map[string]any{"name": fmt.Sprintf("%s-%d", name, suffix), "cpu": 0.5, "memory": 128 << 20, "idle_stop": 0}
		for k, v := range extra {
			body[k] = v
		}
		status, data := call(t, http.MethodPost, "/api/v1/sandboxes", admin, body)
		if status != http.StatusCreated {
			t.Fatalf("create %s: %d %s", name, status, data)
		}
		var sb sandboxView
		mustJSON(t, data, &sb)
		t.Cleanup(func() { _, _ = call(t, http.MethodDelete, "/api/v1/sandboxes/"+sb.ID, admin, nil) })
		// A cross-Node Sandbox waits until the Mesh path is live.
		ready := waitForSandboxState(t, admin, sb.ID, "ready", 180*time.Second)
		if ready.NodeID == nil || *ready.NodeID != wantNode {
			t.Fatalf("%s node_id = %v, want %s", name, ready.NodeID, wantNode)
		}
		return sb.ID
	}

	// The application runs first, in Egress Mode none, on the older Node.
	app := create("svc-mesh-app", map[string]any{"egress": map[string]any{"mode": "none"}}, near.ID)

	// With the local Node paused the Endpoint has to go to the remote one.
	if status, data := call(t, http.MethodPost, "/api/v1/nodes/"+near.ID+"/pause", admin, nil); status != http.StatusAccepted {
		t.Fatalf("pause the local Node: %d %s", status, data)
	}
	endpoint := create("svc-mesh-endpoint", nil, far.ID)
	if status, data := call(t, http.MethodPost, "/api/v1/nodes/"+near.ID+"/resume", admin, nil); status != http.StatusAccepted {
		t.Fatalf("resume the local Node: %d %s", status, data)
	}
	listen(t, admin, endpoint)
	farAddress := waitSandboxAddress(t, admin, endpoint)

	serviceName := fmt.Sprintf("svc-mesh-%d", suffix)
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

	// The Endpoint joins and becomes ready; the application binds afterwards.
	// That Binding is the creation-time cross-Node check: it is rejected with
	// 409 until the Nodes have a live Mesh path, then accepted.
	if status, data := call(t, http.MethodPost, "/api/v1/services/"+svc.ID+"/endpoints", admin,
		map[string]any{"sandbox_id": endpoint}); status != http.StatusCreated {
		t.Fatalf("add Endpoint: %d %s", status, data)
	}
	markEndpointReady(t, admin, svc.ID, endpoint)
	bindAcrossNodes(t, admin, app, svc.ID)

	// DNS resolves the remote Endpoint address and the Access Edge crosses the
	// Mesh.
	if resolved := waitServiceName(t, admin, app, serviceName); resolved != farAddress {
		t.Fatalf("%s resolves to %s, want the remote Endpoint address %s", serviceName, resolved, farAddress)
	}
	connectByName(t, admin, app, serviceName, true)

	// The Endpoint moves to the consumer's Node: stop it, keep the remote Node
	// from taking it back, and start it again. It stays not ready until the
	// caller re-marks it, then DNS and the Access Edge follow the new address.
	if status, data := call(t, http.MethodPost, "/api/v1/nodes/"+far.ID+"/pause", admin, nil); status != http.StatusAccepted {
		t.Fatalf("pause the remote Node: %d %s", status, data)
	}
	if status, data := call(t, http.MethodPost, "/api/v1/sandboxes/"+endpoint+"/stop", admin, nil); status != http.StatusAccepted {
		t.Fatalf("stop Endpoint: %d %s", status, data)
	}
	waitForSandboxState(t, admin, endpoint, "stopped", 3*time.Minute)
	if status, data := call(t, http.MethodPost, "/api/v1/sandboxes/"+endpoint+"/start", admin, nil); status != http.StatusAccepted {
		t.Fatalf("start Endpoint: %d %s", status, data)
	}
	moved := waitForSandboxState(t, admin, endpoint, "ready", 180*time.Second)
	if moved.NodeID == nil || *moved.NodeID != near.ID {
		t.Fatalf("moved Endpoint node_id = %v, want the consumer's Node %s", moved.NodeID, near.ID)
	}
	newAddress := waitSandboxAddress(t, admin, endpoint)
	if newAddress == farAddress {
		t.Fatalf("the moved Endpoint kept address %s, so the move is not exercised", farAddress)
	}
	markEndpointReady(t, admin, svc.ID, endpoint)
	if resolved := waitServiceName(t, admin, app, serviceName); resolved != newAddress {
		t.Fatalf("%s resolves to %s, want the moved Endpoint address %s", serviceName, resolved, newAddress)
	}
	connectByName(t, admin, app, serviceName, true)
}

// bindAcrossNodes creates a Binding, retrying while the Control Plane's Mesh
// matrix has no path yet; the request-time check rejects it with 409 until a
// handshake is reported.
func bindAcrossNodes(t *testing.T, admin, consumer, serviceID string) {
	t.Helper()
	deadline := time.Now().Add(180 * time.Second)
	for {
		status, data := call(t, http.MethodPost, "/api/v1/sandboxes/"+consumer+"/bindings", admin,
			map[string]any{"service": serviceID})
		if status == http.StatusCreated {
			return
		}
		if status != http.StatusConflict {
			t.Fatalf("bind the application: %d %s", status, data)
		}
		if time.Now().After(deadline) {
			t.Fatalf("the Nodes never reported a Mesh path: %d %s", status, data)
		}
		time.Sleep(500 * time.Millisecond)
	}
}
