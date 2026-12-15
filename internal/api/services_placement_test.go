package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	nodev1 "github.com/zibyn/orrery/gen/node/v1"
	"github.com/zibyn/orrery/internal/nodeproto"
	"github.com/zibyn/orrery/internal/store"
)

// serviceNode registers a ready containerd Node with every capability a
// Service participant needs. overrides changes individual capability values.
func (a *volumeAPI) serviceNode(overrides map[string]string) uuid.UUID {
	a.t.Helper()
	values := map[string]string{}
	for _, name := range nodeproto.RequiredFor("containerd") {
		values[name] = nodeproto.ValueEnforced
	}
	values[nodeproto.CapSandboxLinks] = nodeproto.ValueEnforced
	values[nodeproto.CapServiceDNS] = nodeproto.ValueEnforced
	for name, value := range overrides {
		values[name] = value
	}
	id := uuid.New()
	_, err := a.s.pool.Exec(a.ctx,
		`INSERT INTO nodes (id, name, token_hash, proto_major, proto_minor, capabilities)
		 VALUES ($1, $2, '', 1, $3, $4)`, id, "n-"+id.String(), nodeproto.Minor,
		capabilitySnapshot(a.t, "containerd", values))
	if err != nil {
		a.t.Fatal(err)
	}
	a.t.Cleanup(func() {
		_, _ = a.s.pool.Exec(a.ctx, `UPDATE sandboxes SET node_id = NULL WHERE node_id = $1`, id)
		_, _ = a.s.pool.Exec(a.ctx, `DELETE FROM nodes WHERE id = $1`, id)
	})
	return id
}

// placeSandbox marks a Sandbox ready at address and records the Node it runs
// on, the way the Agent's running report does.
func (a *volumeAPI) placeSandbox(sb sandboxDTO, node uuid.UUID, address string) {
	a.t.Helper()
	a.markReady(sb.ID, address)
	if _, err := a.s.pool.Exec(a.ctx, `UPDATE sandboxes SET node_id = $2 WHERE id = $1`,
		uuid.MustParse(sb.ID), node); err != nil {
		a.t.Fatal(err)
	}
}

// meshPath records a recent handshake between two Nodes, the way a MeshReport
// does; two Nodes with no recorded handshake have no path.
func (a *volumeAPI) meshPath(from, to uuid.UUID) {
	a.t.Helper()
	a.s.mesh.report(from, []*nodev1.MeshPeerHandshake{{
		NodeId: to.String(), LastHandshakeAt: time.Now().Format(time.RFC3339),
	}})
}

func problemDetail(body []byte) string {
	var p struct {
		Detail string `json:"detail"`
	}
	_ = json.Unmarshal(body, &p)
	return p.Detail
}

// api.md §3, runtime.md §15: a Service participant needs both service_dns and
// sandbox_links enforced. A Node can enforce one without the other, so a
// service_dns-only Node is not enough for a Binding or an Endpoint.
func TestServicePlaceableNeedsBothCapabilities(t *testing.T) {
	a := newVolumeAPI(t)
	a.serviceNode(map[string]string{nodeproto.CapSandboxLinks: nodeproto.ValueUnsupported})
	svc := want[serviceDTO](t, a.do(http.MethodPost, "/services", map[string]any{
		"name": "links-less-" + uuid.NewString()[:8], "ports": []int{5432},
	}), http.StatusCreated)

	consumer := a.containerSandbox()
	denied := a.do(http.MethodPost, "/sandboxes/"+consumer.ID+"/bindings", map[string]any{"service": svc.ID})
	denied.want(t, http.StatusUnprocessableEntity)
	if code := problemCode(denied.body); code != "unsupported" {
		t.Fatalf("Binding without sandbox_links code = %q", code)
	}

	endpoint := a.containerSandbox()
	denied = a.do(http.MethodPost, "/services/"+svc.ID+"/endpoints", map[string]any{"sandbox_id": endpoint.ID})
	denied.want(t, http.StatusUnprocessableEntity)
	if code := problemCode(denied.body); code != "unsupported" {
		t.Fatalf("Endpoint without sandbox_links code = %q", code)
	}
}

// runtime.md §15: a Binding on a placed consumer is rejected with 409 when a
// ready Endpoint runs on a Node the consumer's Node cannot reach; the same
// Node or a live Mesh path is accepted. A pending consumer constrains
// nothing, because it is not placed yet.
func TestServicePlaceableBindingAcrossNodes(t *testing.T) {
	a := newVolumeAPI(t)
	nodeA, nodeB := a.serviceNode(nil), a.serviceNode(nil)
	svc := want[serviceDTO](t, a.do(http.MethodPost, "/services", map[string]any{
		"name": "db-" + uuid.NewString()[:8], "ports": []int{5432},
	}), http.StatusCreated)

	endpoint := a.containerSandbox()
	a.placeSandbox(endpoint, nodeB, "10.214.0.2")
	a.do(http.MethodPost, "/services/"+svc.ID+"/endpoints", map[string]any{"sandbox_id": endpoint.ID}).want(t, http.StatusCreated)
	a.do(http.MethodPatch, "/services/"+svc.ID+"/endpoints/"+endpoint.ID, map[string]any{"ready": true}).want(t, http.StatusOK)

	consumer := a.containerSandbox()
	a.placeSandbox(consumer, nodeA, "10.213.0.3")

	denied := a.do(http.MethodPost, "/sandboxes/"+consumer.ID+"/bindings", map[string]any{"service": svc.ID})
	denied.want(t, http.StatusConflict)
	if code := problemCode(denied.body); code != "conflict" {
		t.Fatalf("unreachable Binding code = %q", code)
	}
	detail := problemDetail(denied.body)
	if !strings.Contains(detail, nodeA.String()) || !strings.Contains(detail, nodeB.String()) {
		t.Fatalf("unreachable Binding detail = %q, want both Nodes %s and %s", detail, nodeA, nodeB)
	}

	// A pending consumer is not placed: its Node constrains nothing.
	pending := a.containerSandbox()
	if _, err := a.s.pool.Exec(a.ctx, `UPDATE sandboxes SET node_id = $2 WHERE id = $1`,
		uuid.MustParse(pending.ID), nodeA); err != nil {
		t.Fatal(err)
	}
	a.do(http.MethodPost, "/sandboxes/"+pending.ID+"/bindings", map[string]any{"service": svc.ID}).want(t, http.StatusCreated)

	// A live Mesh path makes the pair placeable.
	a.meshPath(nodeA, nodeB)
	a.do(http.MethodPost, "/sandboxes/"+consumer.ID+"/bindings", map[string]any{"service": svc.ID}).want(t, http.StatusCreated)
}

// runtime.md §15: adding an Endpoint that is already placed is rejected with
// 409 when a placed consumer's Node cannot reach the Endpoint's Node. A
// pending Endpoint is not placed and constrains nothing.
func TestServicePlaceableEndpointAcrossNodes(t *testing.T) {
	a := newVolumeAPI(t)
	nodeA, nodeB := a.serviceNode(nil), a.serviceNode(nil)
	svc := want[serviceDTO](t, a.do(http.MethodPost, "/services", map[string]any{
		"name": "db-" + uuid.NewString()[:8], "ports": []int{5432},
	}), http.StatusCreated)

	consumer := a.containerSandbox()
	a.placeSandbox(consumer, nodeA, "10.213.0.3")
	a.do(http.MethodPost, "/sandboxes/"+consumer.ID+"/bindings", map[string]any{"service": svc.ID}).want(t, http.StatusCreated)

	endpoint := a.containerSandbox()
	a.placeSandbox(endpoint, nodeB, "10.214.0.2")
	denied := a.do(http.MethodPost, "/services/"+svc.ID+"/endpoints", map[string]any{"sandbox_id": endpoint.ID})
	denied.want(t, http.StatusConflict)
	if code := problemCode(denied.body); code != "conflict" {
		t.Fatalf("unreachable Endpoint code = %q", code)
	}
	detail := problemDetail(denied.body)
	if !strings.Contains(detail, nodeA.String()) || !strings.Contains(detail, nodeB.String()) {
		t.Fatalf("unreachable Endpoint detail = %q, want both Nodes %s and %s", detail, nodeA, nodeB)
	}

	// A pending Endpoint is not placed: its Node constrains nothing.
	pending := a.containerSandbox()
	if _, err := a.s.pool.Exec(a.ctx, `UPDATE sandboxes SET node_id = $2 WHERE id = $1`,
		uuid.MustParse(pending.ID), nodeB); err != nil {
		t.Fatal(err)
	}
	a.do(http.MethodPost, "/services/"+svc.ID+"/endpoints", map[string]any{"sandbox_id": pending.ID}).want(t, http.StatusCreated)

	// A live Mesh path makes the pair placeable.
	a.meshPath(nodeA, nodeB)
	a.do(http.MethodPost, "/services/"+svc.ID+"/endpoints", map[string]any{"sandbox_id": endpoint.ID}).want(t, http.StatusCreated)
}

// api.md §3: a placed participant's own Node must enforce service_dns and
// sandbox_links; another capable Node in the cluster does not help it resolve
// DNS or enforce the Access Edge. A pending participant is not placed yet and
// may join while another Node is capable.
func TestServicePlaceableNeedsACapableParticipantNode(t *testing.T) {
	a := newVolumeAPI(t)
	a.serviceNode(nil) // the cluster has a capable Node
	incapable := a.serviceNode(map[string]string{nodeproto.CapServiceDNS: nodeproto.ValueUnsupported})
	svc := want[serviceDTO](t, a.do(http.MethodPost, "/services", map[string]any{
		"name": "dns-poor-" + uuid.NewString()[:8], "ports": []int{5432},
	}), http.StatusCreated)

	consumer := a.containerSandbox()
	a.placeSandbox(consumer, incapable, "10.213.0.3")
	denied := a.do(http.MethodPost, "/sandboxes/"+consumer.ID+"/bindings", map[string]any{"service": svc.ID})
	denied.want(t, http.StatusUnprocessableEntity)
	if code, detail := problemCode(denied.body), problemDetail(denied.body); code != "unsupported" ||
		!strings.Contains(detail, "Node") {
		t.Fatalf("incapable consumer Node = %q %q, want 422 unsupported naming the Node", code, detail)
	}

	endpoint := a.containerSandbox()
	a.placeSandbox(endpoint, incapable, "10.214.0.2")
	denied = a.do(http.MethodPost, "/services/"+svc.ID+"/endpoints", map[string]any{"sandbox_id": endpoint.ID})
	denied.want(t, http.StatusUnprocessableEntity)
	if code := problemCode(denied.body); code != "unsupported" {
		t.Fatalf("incapable Endpoint Node code = %q", code)
	}

	// A pending participant is not placed: its eventual Node constrains
	// nothing until it is ready.
	pendingConsumer := a.containerSandbox()
	if _, err := a.s.pool.Exec(a.ctx, `UPDATE sandboxes SET node_id = $2 WHERE id = $1`,
		uuid.MustParse(pendingConsumer.ID), incapable); err != nil {
		t.Fatal(err)
	}
	a.do(http.MethodPost, "/sandboxes/"+pendingConsumer.ID+"/bindings", map[string]any{"service": svc.ID}).want(t, http.StatusCreated)
	pendingEndpoint := a.containerSandbox()
	if _, err := a.s.pool.Exec(a.ctx, `UPDATE sandboxes SET node_id = $2 WHERE id = $1`,
		uuid.MustParse(pendingEndpoint.ID), incapable); err != nil {
		t.Fatal(err)
	}
	a.do(http.MethodPost, "/services/"+svc.ID+"/endpoints", map[string]any{"sandbox_id": pendingEndpoint.ID}).want(t, http.StatusCreated)

	// Becoming ready on the incapable Node is refused too.
	a.markReady(pendingEndpoint.ID, "10.214.0.9")
	a.do(http.MethodPatch, "/services/"+svc.ID+"/endpoints/"+pendingEndpoint.ID, map[string]any{"ready": true}).want(t, http.StatusUnprocessableEntity)
}

// runtime.md §15: PATCH ready=true rechecks placement, so an Endpoint that was
// pending when it joined cannot become reachable from a bound consumer on an
// unreachable Node.
func TestServicePlaceableReadyEndpointChecksPlacement(t *testing.T) {
	a := newVolumeAPI(t)
	nodeA, nodeB := a.serviceNode(nil), a.serviceNode(nil)
	svc := want[serviceDTO](t, a.do(http.MethodPost, "/services", map[string]any{
		"name": "db-" + uuid.NewString()[:8], "ports": []int{5432},
	}), http.StatusCreated)

	consumer := a.containerSandbox()
	a.placeSandbox(consumer, nodeA, "10.213.0.3")
	a.do(http.MethodPost, "/sandboxes/"+consumer.ID+"/bindings", map[string]any{"service": svc.ID}).want(t, http.StatusCreated)

	// The Endpoint joins while pending, so its later Node constrains nothing.
	endpoint := a.containerSandbox()
	a.do(http.MethodPost, "/services/"+svc.ID+"/endpoints", map[string]any{"sandbox_id": endpoint.ID}).want(t, http.StatusCreated)
	a.placeSandbox(endpoint, nodeB, "10.214.0.2")

	denied := a.do(http.MethodPatch, "/services/"+svc.ID+"/endpoints/"+endpoint.ID, map[string]any{"ready": true})
	denied.want(t, http.StatusConflict)
	if code := problemCode(denied.body); code != "conflict" {
		t.Fatalf("unreachable ready Endpoint code = %q", code)
	}
	detail := problemDetail(denied.body)
	if !strings.Contains(detail, nodeA.String()) || !strings.Contains(detail, nodeB.String()) {
		t.Fatalf("unreachable ready Endpoint detail = %q, want both Nodes %s and %s", detail, nodeA, nodeB)
	}

	// A live Mesh path makes it reachable.
	a.meshPath(nodeA, nodeB)
	a.do(http.MethodPatch, "/services/"+svc.ID+"/endpoints/"+endpoint.ID, map[string]any{"ready": true}).want(t, http.StatusOK)
}

// runtime.md §15: a consumer's placement peers are the Nodes of its Services'// ready Endpoints, and an Endpoint's peers are the Nodes of the ready
// consumers bound to any Service it belongs to. A pending or stopped Sandbox
// constrains nothing.
func TestServicePlaceablePeerNodes(t *testing.T) {
	a := newVolumeAPI(t)
	nodeA, nodeB, nodeC, nodeD := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	owner := a.user
	for _, node := range []uuid.UUID{nodeA, nodeB, nodeC, nodeD} {
		if _, err := a.s.pool.Exec(a.ctx,
			`INSERT INTO nodes (id, name, token_hash) VALUES ($1, $2, '')`, node, "n-"+node.String()); err != nil {
			t.Fatal(err)
		}
	}
	sandbox := func(node *uuid.UUID, state string) uuid.UUID {
		t.Helper()
		id := uuid.New()
		if _, err := a.s.pool.Exec(a.ctx,
			`INSERT INTO sandboxes (id, owner_id, name, template_digest, cpu, memory, node_id, state)
			 VALUES ($1, $2, $3, 'sha256:x', 1, 1, $4, $5)`,
			id, owner, "sb-"+id.String(), node, state); err != nil {
			t.Fatal(err)
		}
		return id
	}
	service := func(name string) uuid.UUID {
		t.Helper()
		id := uuid.New()
		if _, err := a.s.pool.Exec(a.ctx,
			`INSERT INTO services (id, owner_id, name, ports) VALUES ($1, $2, $3, $4)`,
			id, owner, name, []int32{5432}); err != nil {
			t.Fatal(err)
		}
		return id
	}
	bind := func(sandboxID, serviceID uuid.UUID) {
		t.Helper()
		if _, err := a.s.pool.Exec(a.ctx,
			`INSERT INTO sandbox_bindings (sandbox_id, service_id) VALUES ($1, $2)`, sandboxID, serviceID); err != nil {
			t.Fatal(err)
		}
	}
	endpoint := func(serviceID, sandboxID uuid.UUID) {
		t.Helper()
		if _, err := a.s.pool.Exec(a.ctx,
			`INSERT INTO service_endpoints (service_id, sandbox_id, ready) VALUES ($1, $2, true)`, serviceID, sandboxID); err != nil {
			t.Fatal(err)
		}
	}

	consumer := sandbox(nil, "pending")
	readyEndpoint := sandbox(&nodeA, "ready")
	pendingEndpoint := sandbox(&nodeB, "pending")
	consumed := service("consumed-" + uuid.NewString()[:8])
	endpoint(consumed, readyEndpoint)
	endpoint(consumed, pendingEndpoint)
	bind(consumer, consumed)

	served := sandbox(&nodeB, "ready")
	readyConsumer := sandbox(&nodeC, "ready")
	stoppedConsumer := sandbox(&nodeD, "stopped")
	pendingConsumer := sandbox(&nodeB, "pending")
	offering := service("offering-" + uuid.NewString()[:8])
	endpoint(offering, served)
	bind(readyConsumer, offering)
	bind(stoppedConsumer, offering)
	bind(pendingConsumer, offering)

	peers := func(sandboxID uuid.UUID) []uuid.UUID {
		t.Helper()
		got, err := servicePeerNodes(a.ctx, a.s.q, store.Sandbox{ID: sandboxID})
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := peers(consumer); len(got) != 1 || got[0] != nodeA {
		t.Fatalf("consumer peers = %v, want [%s] (the ready Endpoint; pending ones do not constrain)", got, nodeA)
	}
	if got := peers(served); len(got) != 1 || got[0] != nodeC {
		t.Fatalf("Endpoint peers = %v, want [%s] (the ready consumer; stopped and pending ones do not constrain)", got, nodeC)
	}
}

// runtime.md §15: the Scheduler treats Service peers as Access Edge peers — a
// consumer with a Binding goes only where a live Mesh path reaches every
// ready Endpoint's Node, and the Endpoint's Node is preferred.
func TestServicePlaceableSchedulerPeers(t *testing.T) {
	f := newPlacementFixture(t)
	f.s.mesh = newMeshMatrix()
	older, newer := f.nodes[0], f.nodes[1]
	svc := uuid.New()
	f.exec(`INSERT INTO services (id, owner_id, name, ports) VALUES ($1, $2, $3, $4)`,
		svc, f.user, "svc-"+uuid.NewString()[:8], []int32{5432})
	endpoint := f.sandbox("ready", &newer.ID)
	f.exec(`INSERT INTO service_endpoints (service_id, sandbox_id, ready) VALUES ($1, $2, true)`, svc, endpoint.ID)
	consumer := f.sandbox("pending", nil)
	f.exec(`INSERT INTO sandbox_bindings (sandbox_id, service_id) VALUES ($1, $2)`, consumer.ID, svc)

	// The Endpoint's Node is paused and there is no Mesh path, so the other
	// Node is not placeable either.
	pausedNewer := newer
	pausedNewer.Paused = true
	if got := f.admit(consumer, nil, []store.Node{pausedNewer, older}); got != nil {
		t.Fatalf("placed on %v without a Mesh path, want none", got)
	}

	// A live Mesh path makes the other Node placeable.
	f.s.mesh.report(older.ID, []*nodev1.MeshPeerHandshake{{
		NodeId: newer.ID.String(), LastHandshakeAt: time.Now().Format(time.RFC3339),
	}})
	second := f.sandbox("pending", nil)
	f.exec(`INSERT INTO sandbox_bindings (sandbox_id, service_id) VALUES ($1, $2)`, second.ID, svc)
	if got := f.admit(second, nil, []store.Node{pausedNewer, older}); got == nil || *got != older.ID {
		t.Fatalf("placed on %v, want the Mesh-reachable Node %s", got, older.ID)
	}
}
