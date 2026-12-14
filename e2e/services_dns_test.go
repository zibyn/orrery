//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/zibyn/orrery/client"
)

// TestServiceDNS is ticket 05's end-to-end scenario: an application Sandbox
// runs first in Egress Mode none; a Service, a ready Endpoint and a Binding
// are added afterwards, and the application resolves the Service by name and
// connects to it without a restart. External DNS stays reachable where the
// Egress Policy allows it.
func TestServiceDNS(t *testing.T) {
	if composeArgs() == nil || os.Getenv("ORRERY_CONFIG_DIR") == "" {
		t.Skip("needs the Compose stack and its config.yaml (scripts/e2e.sh)")
	}
	admin := adminToken(t)
	raiseSandboxQuota(t, admin, 10)
	suffix := time.Now().UnixNano()
	node, _ := startAgentNode(t, admin, fmt.Sprintf("e2e-dns-%d", suffix))
	if got := capabilityValues(node)["service_dns"]; got != "enforced" {
		t.Fatalf("service_dns = %q, want enforced (capabilities %v)", got, node.Capabilities)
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

	// The application is running and may reach nothing but its Access Edge
	// and the gateway's DNS before the dependency exists.
	app := sandbox("dns-app", map[string]any{"egress": map[string]any{"mode": "none"}})
	endpoint := sandbox("dns-endpoint", nil)
	listen(t, admin, endpoint)
	addr := waitSandboxAddress(t, admin, endpoint)

	serviceName := fmt.Sprintf("postgres-%d", suffix)
	c := sdkClient(t)
	ctx := context.Background()
	svc, err := c.CreateService(ctx, client.CreateServiceRequest{
		Name: serviceName, Ports: []int32{28001},
	}, "")
	if err != nil {
		t.Fatalf("create Service: %v", err)
	}
	t.Cleanup(func() { _, _ = c.DeleteService(context.Background(), svc.ID) })
	if _, err := c.AddServiceEndpoint(ctx, svc.ID, endpoint); err != nil {
		t.Fatalf("add Endpoint: %v", err)
	}
	if _, err := c.SetServiceEndpointReady(ctx, svc.ID, endpoint, true); err != nil {
		t.Fatalf("mark Endpoint ready: %v", err)
	}
	if _, err := c.CreateSandboxBinding(ctx, app, svc.ID); err != nil {
		t.Fatalf("bind the application: %v", err)
	}

	// The name resolves through the owner zone's search domain to the ready
	// Endpoint's current address.
	if resolved := waitServiceName(t, admin, app, serviceName); resolved != addr {
		t.Fatalf("%s resolves to %s, want the Endpoint address %s", serviceName, resolved, addr)
	}
	if _, stderr, code := execInSandbox(t, admin, app, "nc", "-z", "-w", "3", serviceName, "28001"); code != 0 {
		t.Fatalf("the application could not connect to %s:28001: %s", serviceName, stderr)
	}
	if _, stderr, code := execInSandbox(t, admin, app, "nc", "-z", "-w", "3", serviceName, "28002"); code == 0 {
		t.Fatalf("the application reached an unbound port of %s: %s", serviceName, stderr)
	}

	// External DNS keeps working through the host upstream on a Sandbox whose
	// Egress Policy allows it; the platform only answers its own zone.
	if _, stderr, code := execInSandbox(t, admin, endpoint, "getent", "ahosts", "example.com"); code != 0 {
		t.Fatalf("external DNS no longer resolves: %s", stderr)
	}

	// The recommended flow ends by unbinding and deleting the Service: new
	// connections are cut and the name stops resolving.
	if _, err := c.DeleteSandboxBinding(ctx, app, svc.ID); err != nil {
		t.Fatalf("unbind the application: %v", err)
	}
	assertUnreachableSoon(t, admin, app, addr, 28001)
	waitServiceNameGone(t, admin, app, serviceName)
	if _, err := c.DeleteService(ctx, svc.ID); err != nil {
		t.Fatalf("delete Service: %v", err)
	}
	if resolved, ok := resolveServiceName(t, admin, app, serviceName); ok {
		t.Fatalf("%s still resolves to %s after its Service was deleted", serviceName, resolved)
	}
}

// waitServiceName runs getent hosts inside sandboxID until the name resolves,
// returning the first address; the Control Plane pushes Services on a tick.
func waitServiceName(t *testing.T, admin, sandboxID, name string) string {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for {
		stdout, _, code := execInSandbox(t, admin, sandboxID, "getent", "hosts", name)
		if code == 0 {
			if fields := strings.Fields(stdout); len(fields) > 0 {
				return fields[0]
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("Sandbox %s never resolved %s", sandboxID, name)
		}
		time.Sleep(250 * time.Millisecond)
	}
}
