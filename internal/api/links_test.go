package api

import (
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	nodev1 "github.com/zibyn/orrery/gen/node/v1"
	"github.com/zibyn/orrery/internal/store"
)

// #195: CreateSandbox flags a Service endpoint as an Access Edge target, so
// the Agent renders its inbound chain before it runs (node-protocol.md).
func TestCreateSandboxCommandFlagsAnAccessTarget(t *testing.T) {
	for _, tt := range []struct {
		name     string
		endpoint bool
		want     bool
	}{
		{"without an endpoint", false, false},
		{"a marked Service endpoint", true, true},
	} {
		sb := store.Sandbox{ID: uuid.New(), Generation: 2, LinkTarget: tt.endpoint}
		if got := createSandboxCommand("c", sb, nil).GetLinkTarget(); got != tt.want {
			t.Errorf("%s: link_target = %v, want %v", tt.name, got, tt.want)
		}
	}
}

// runtime.md §15: a consumer may go to an Endpoint's Node, or to a Node with
// a live Mesh path to every placed peer's Node; no placed peer leaves it free.
func TestPlacementReachable(t *testing.T) {
	a, b, c, d := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	// Paths: a-b, b-c. None to d.
	live := func(x, y uuid.UUID) bool {
		pair := map[[2]uuid.UUID]bool{{a, b}: true, {b, a}: true, {b, c}: true, {c, b}: true}
		return pair[[2]uuid.UUID{x, y}]
	}
	for _, tt := range []struct {
		name    string
		sources []uuid.UUID
		node    uuid.UUID
		want    bool
	}{
		{"no placed source", nil, d, true},
		{"the sources' Node", []uuid.UUID{a}, a, true},
		{"a Node with a path", []uuid.UUID{a}, b, true},
		{"a Node without a path", []uuid.UUID{a}, c, false},
		{"a Node with no paths at all", []uuid.UUID{a}, d, false},
		{"a Node with a path to every source", []uuid.UUID{a, c}, b, true},
		{"a source's Node with a path to the other", []uuid.UUID{a, b}, a, true},
		{"a source's Node without a path to the other", []uuid.UUID{a, c}, a, false},
	} {
		if got := placementReachable(tt.sources, tt.node, live); got != tt.want {
			t.Errorf("%s: placementReachable = %v, want %v", tt.name, got, tt.want)
		}
	}
}

// runtime.md §13: the set is pushed whole when it changes for a Node,
// including an address change on restart, and not again while it holds.
// Agents older than minor 5 are never sent it.
func TestPushSandboxLinks(t *testing.T) {
	r := &reconciler{hub: newNodeHub()}
	minor := func(v int32) *int32 { return &v }
	current, old := store.Node{ID: uuid.New(), ProtoMinor: minor(5)}, store.Node{ID: uuid.New(), ProtoMinor: minor(4)}
	conn := &agentConn{nodeID: current.ID, send: make(chan *nodev1.ControlMessage, 8)}
	oldConn := &agentConn{nodeID: old.ID, send: make(chan *nodev1.ControlMessage, 8)}
	r.hub.register(conn)
	r.hub.register(oldConn)
	nodes := []store.Node{current, old}
	row := func(targetAddress string) []store.ListServiceAccessEndsRow {
		return []store.ListServiceAccessEndsRow{{
			TargetID: uuid.Nil, TargetNodeID: current.ID, TargetAddress: targetAddress,
			SourceID: uuid.Nil, SourceNodeID: &old.ID, SourceAddress: "10.213.0.3",
			Ports: []int32{5432},
		}}
	}
	received := func() []*nodev1.SandboxLink {
		t.Helper()
		select {
		case msg := <-conn.send:
			return msg.GetSandboxLinks().GetLinks()
		default:
			t.Fatal("no SandboxLinks sent")
			return nil
		}
	}
	quiet := func(why string) {
		t.Helper()
		if len(conn.send) != 0 {
			t.Fatalf("SandboxLinks resent %s", why)
		}
	}

	r.pushSandboxLinks(nodes, row("10.213.0.2"))
	if links := received(); len(links) != 1 || links[0].TargetAddress != "10.213.0.2" {
		t.Fatalf("first push = %v", links)
	}
	r.pushSandboxLinks(nodes, row("10.213.0.2"))
	quiet("while unchanged")

	r.pushSandboxLinks(nodes, row("10.213.0.9"))
	if links := received(); len(links) != 1 || links[0].TargetAddress != "10.213.0.9" {
		t.Fatalf("after restart = %v, want the new target address", links)
	}
	r.pushSandboxLinks(nodes, nil)
	if links := received(); len(links) != 0 {
		t.Fatalf("after stop = %v, want an empty set", links)
	}
	r.pushSandboxLinks(nodes, row("10.213.0.9"))
	if links := received(); len(links) != 1 {
		t.Fatalf("a set seen before was not resent: %v", links)
	}
	if len(oldConn.send) != 0 {
		t.Fatal("an Agent older than minor 5 was sent SandboxLinks")
	}
	r.pushSandboxLinks(nil, nil)
	if len(r.sent["sandbox-links"]) != 0 {
		t.Fatalf("a deleted Node's last set is still remembered: %v", r.sent["sandbox-links"])
	}
}

// serviceMessage drains the Control stream's SandboxLinks and
// SandboxAccessTarget sets.
func serviceMessage(conn *agentConn) (links []*nodev1.SandboxLink, targets []string) {
	for {
		select {
		case msg := <-conn.send:
			if l := msg.GetSandboxLinks(); l != nil {
				links = l.Links
			}
			if t := msg.GetSandboxAccessTarget(); t != nil {
				targets = append(targets, t.SandboxId)
			}
		default:
			return links, targets
		}
	}
}

// api.md §3: each (Binding, ready endpoint) becomes one Access Edge to the
// endpoint Node, a not-ready endpoint or an unbound consumer adds none, the
// endpoint's persistent link_target is set, and a ready flip or unbind
// re-pushes the set. Raw Link storage is gone, so Service Bindings are the
// only source of Access Edges.
func TestServiceAccessEdges(t *testing.T) {
	a := newVolumeAPI(t)
	var rawColumns int
	if err := a.s.pool.QueryRow(a.ctx,
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_name = 'sandboxes' AND column_name IN ('links_from', 'links_ports')`).Scan(&rawColumns); err != nil {
		t.Fatal(err)
	}
	if rawColumns != 0 {
		t.Fatalf("sandboxes still has %d raw Link columns", rawColumns)
	}
	nodeID := uuid.New()
	if _, err := a.s.pool.Exec(a.ctx,
		`INSERT INTO nodes (id, name, token_hash, proto_minor, capabilities)
		 VALUES ($1, $2, '', 10, $3)`, nodeID, "n-"+nodeID.String(),
		`{"runtime_provider":"containerd","entries":[{"name":"service_dns","value":"enforced"},{"name":"sandbox_links","value":"enforced"}]}`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = a.s.pool.Exec(a.ctx, `UPDATE sandboxes SET node_id = NULL WHERE node_id = $1`, nodeID)
		_, _ = a.s.pool.Exec(a.ctx, `DELETE FROM nodes WHERE id = $1`, nodeID)
	})
	conn := &agentConn{nodeID: nodeID, send: make(chan *nodev1.ControlMessage, 32)}
	a.s.reconcile.hub.register(conn)

	onNode := func(id, address string) {
		a.markReady(id, address)
		if _, err := a.s.pool.Exec(a.ctx, `UPDATE sandboxes SET node_id = $2 WHERE id = $1`, uuid.MustParse(id), nodeID); err != nil {
			t.Fatal(err)
		}
	}
	consumer := a.containerSandbox()
	onNode(consumer.ID, "10.213.0.3")
	unbound := a.containerSandbox()
	onNode(unbound.ID, "10.213.0.5")
	endpoint := a.containerSandbox()
	onNode(endpoint.ID, "10.213.0.2")
	notReady := a.containerSandbox()
	onNode(notReady.ID, "10.213.0.6")

	svc := want[serviceDTO](t, a.do(http.MethodPost, "/services", map[string]any{
		"name": "db-" + uuid.NewString()[:8], "ports": []int{5432, 5433},
	}), http.StatusCreated)
	a.do(http.MethodPost, "/services/"+svc.ID+"/endpoints", map[string]any{"sandbox_id": endpoint.ID}).want(t, http.StatusCreated)
	a.do(http.MethodPatch, "/services/"+svc.ID+"/endpoints/"+endpoint.ID, map[string]any{"ready": true}).want(t, http.StatusOK)
	a.do(http.MethodPost, "/services/"+svc.ID+"/endpoints", map[string]any{"sandbox_id": notReady.ID}).want(t, http.StatusCreated)
	a.do(http.MethodPost, "/sandboxes/"+consumer.ID+"/bindings", map[string]any{"service": svc.ID}).want(t, http.StatusCreated)

	wantEdge := []*nodev1.SandboxLink{{
		TargetId: endpoint.ID, TargetAddress: "10.213.0.2",
		SourceId: consumer.ID, SourceAddress: "10.213.0.3",
		Ports: []uint32{5432, 5433},
	}}

	a.s.reconcile.syncServiceNetwork(a.ctx)
	links, targets := serviceMessage(conn)
	if !proto.Equal(&nodev1.SandboxLinks{Links: links}, &nodev1.SandboxLinks{Links: wantEdge}) {
		t.Fatalf("Access Edges = %v, want %v", links, wantEdge)
	}
	wantTargets := []string{endpoint.ID, notReady.ID}
	slices.Sort(targets)
	slices.Sort(wantTargets)
	if !slices.Equal(targets, wantTargets) {
		t.Fatalf("SandboxAccessTarget = %v, want the running endpoints %v", targets, wantTargets)
	}
	for id, want := range map[string]bool{endpoint.ID: true, consumer.ID: false, notReady.ID: true} {
		var marked bool
		if err := a.s.pool.QueryRow(a.ctx, `SELECT link_target FROM sandboxes WHERE id = $1`, uuid.MustParse(id)).Scan(&marked); err != nil {
			t.Fatal(err)
		}
		if marked != want {
			t.Errorf("Sandbox %s link_target = %v, want %v", id, marked, want)
		}
	}

	// A ready flip removes the edge; turning it back on restores it.
	a.do(http.MethodPatch, "/services/"+svc.ID+"/endpoints/"+endpoint.ID, map[string]any{"ready": false}).want(t, http.StatusOK)
	a.s.reconcile.syncServiceNetwork(a.ctx)
	if links, _ := serviceMessage(conn); len(links) != 0 {
		t.Fatalf("Access Edges after ready false = %v, want none", links)
	}
	a.do(http.MethodPatch, "/services/"+svc.ID+"/endpoints/"+endpoint.ID, map[string]any{"ready": true}).want(t, http.StatusOK)
	a.s.reconcile.syncServiceNetwork(a.ctx)
	if links, _ := serviceMessage(conn); !proto.Equal(&nodev1.SandboxLinks{Links: links}, &nodev1.SandboxLinks{Links: wantEdge}) {
		t.Fatalf("Access Edges after ready true = %v, want %v", links, wantEdge)
	}

	// Unbinding removes it too; the unbound Sandbox never had one.
	a.do(http.MethodDelete, "/sandboxes/"+consumer.ID+"/bindings/"+svc.ID, nil).want(t, http.StatusAccepted)
	a.s.reconcile.syncServiceNetwork(a.ctx)
	if links, _ := serviceMessage(conn); len(links) != 0 {
		t.Fatalf("Access Edges after unbind = %v, want none", links)
	}
}

// drainControl reads every Control message queued for one Node and reports the
// last full Services and SandboxLinks sets plus the access targets. seen says a
// full set was pushed, which also covers an empty one.
func drainControl(conn *agentConn) (links []*nodev1.SandboxLink, linksSeen bool, services []*nodev1.SandboxService, servicesSeen bool, targets []string) {
	for {
		select {
		case msg := <-conn.send:
			if l := msg.GetSandboxLinks(); l != nil {
				links, linksSeen = l.Links, true
			}
			if sv := msg.GetServices(); sv != nil {
				services, servicesSeen = sv.Services, true
			}
			if t := msg.GetSandboxAccessTarget(); t != nil {
				targets = append(targets, t.SandboxId)
			}
		default:
			return links, linksSeen, services, servicesSeen, targets
		}
	}
}

// TestDynamicEndpoints is ticket 06's dynamic membership scenario at the
// API and compiler seam: an Endpoint added after the consumer runs appears in
// the pushed Services (DNS) and Access Edges, removal and a ready flip drop it,
// stopping it answers NODATA and flushes the edge, a restart after a new
// address stays not ready until the caller re-marks it, and deleting the
// Service or the consumer removes what it compiled. The Kernel flush itself is
// the Agent's (network.go, ticket 03).
func TestDynamicEndpoints(t *testing.T) {
	a := newVolumeAPI(t)
	nodeA, nodeB := uuid.New(), uuid.New()
	for _, id := range []uuid.UUID{nodeA, nodeB} {
		if _, err := a.s.pool.Exec(a.ctx,
			`INSERT INTO nodes (id, name, token_hash, proto_minor, capabilities)
			 VALUES ($1, $2, '', 10, $3)`, id, "n-"+id.String(),
			`{"runtime_provider":"containerd","entries":[{"name":"service_dns","value":"enforced"},{"name":"sandbox_links","value":"enforced"}]}`); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		_, _ = a.s.pool.Exec(a.ctx, `UPDATE sandboxes SET node_id = NULL WHERE node_id IN ($1, $2)`, nodeA, nodeB)
		_, _ = a.s.pool.Exec(a.ctx, `DELETE FROM nodes WHERE id IN ($1, $2)`, nodeA, nodeB)
	})
	connA := &agentConn{nodeID: nodeA, send: make(chan *nodev1.ControlMessage, 64)}
	connB := &agentConn{nodeID: nodeB, send: make(chan *nodev1.ControlMessage, 64)}
	a.s.reconcile.hub.register(connA)
	a.s.reconcile.hub.register(connB)
	onNode := func(id, address string, node uuid.UUID) {
		a.markReady(id, address)
		if _, err := a.s.pool.Exec(a.ctx, `UPDATE sandboxes SET node_id = $2 WHERE id = $1`, uuid.MustParse(id), node); err != nil {
			t.Fatal(err)
		}
	}
	consumer := a.containerSandbox()
	onNode(consumer.ID, "10.213.0.3", nodeA)
	first := a.containerSandbox()
	onNode(first.ID, "10.213.0.2", nodeA)
	second := a.containerSandbox()
	onNode(second.ID, "10.213.0.4", nodeA)

	edgeAddresses := func(links []*nodev1.SandboxLink) map[string]string {
		out := map[string]string{}
		for _, link := range links {
			if link.SourceId != consumer.ID {
				t.Fatalf("edge source = %s, want the consumer %s", link.SourceId, consumer.ID)
			}
			out[link.TargetId] = link.TargetAddress
		}
		return out
	}
	oneService := func(services []*nodev1.SandboxService) *nodev1.SandboxService {
		t.Helper()
		if len(services) != 1 {
			t.Fatalf("Services set = %v, want the one bound Service", services)
		}
		return services[0]
	}
	endpointAddresses := func(service *nodev1.SandboxService) []string {
		var out []string
		for _, ep := range service.GetEndpoints() {
			out = append(out, ep.Address)
		}
		return out
	}

	svc := want[serviceDTO](t, a.do(http.MethodPost, "/services", map[string]any{
		"name": "db-" + uuid.NewString()[:8], "ports": []int{5432, 5433},
	}), http.StatusCreated)
	a.do(http.MethodPost, "/sandboxes/"+consumer.ID+"/bindings", map[string]any{"service": svc.ID}).want(t, http.StatusCreated)

	// A not-ready Endpoint is in neither DNS nor the Access Edges; the Service
	// is still pushed so the name answers NODATA rather than NXDOMAIN.
	a.do(http.MethodPost, "/services/"+svc.ID+"/endpoints", map[string]any{"sandbox_id": first.ID}).want(t, http.StatusCreated)
	a.s.reconcile.once(a.ctx)
	links, linksSeen, services, servicesSeen, _ := drainControl(connA)
	if !linksSeen || len(links) != 0 || !servicesSeen || len(endpointAddresses(oneService(services))) != 0 {
		t.Fatalf("not-ready Endpoint: links %v (sent %v), services %v (sent %v)", links, linksSeen, services, servicesSeen)
	}

	// Marking it ready adds the A record and the edge without a restart.
	a.do(http.MethodPatch, "/services/"+svc.ID+"/endpoints/"+first.ID, map[string]any{"ready": true}).want(t, http.StatusOK)
	a.s.reconcile.once(a.ctx)
	links, _, services, _, _ = drainControl(connA)
	if got := edgeAddresses(links); len(got) != 1 || got[first.ID] != "10.213.0.2" {
		t.Fatalf("edges after ready = %v", got)
	}
	if got := endpointAddresses(oneService(services)); len(got) != 1 || got[0] != "10.213.0.2" {
		t.Fatalf("DNS endpoints after ready = %v", got)
	}

	// A second Endpoint joins while the consumer keeps running.
	a.do(http.MethodPost, "/services/"+svc.ID+"/endpoints", map[string]any{"sandbox_id": second.ID}).want(t, http.StatusCreated)
	a.do(http.MethodPatch, "/services/"+svc.ID+"/endpoints/"+second.ID, map[string]any{"ready": true}).want(t, http.StatusOK)
	a.s.reconcile.once(a.ctx)
	links, _, services, _, _ = drainControl(connA)
	if got := edgeAddresses(links); len(got) != 2 || got[second.ID] != "10.213.0.4" {
		t.Fatalf("edges after a second Endpoint = %v", got)
	}
	if got := endpointAddresses(oneService(services)); len(got) != 2 || !slices.Contains(got, "10.213.0.2") || !slices.Contains(got, "10.213.0.4") {
		t.Fatalf("DNS endpoints after a second Endpoint = %v", got)
	}

	// Removing one Endpoint drops it from DNS and the edges.
	a.do(http.MethodDelete, "/services/"+svc.ID+"/endpoints/"+first.ID, nil).want(t, http.StatusAccepted)
	a.s.reconcile.once(a.ctx)
	links, _, services, _, _ = drainControl(connA)
	if got := edgeAddresses(links); len(got) != 1 || got[second.ID] == "" {
		t.Fatalf("edges after removing an Endpoint = %v", got)
	}
	if got := endpointAddresses(oneService(services)); len(got) != 1 || got[0] != "10.213.0.4" {
		t.Fatalf("DNS endpoints after removing an Endpoint = %v", got)
	}

	// Stopping the Endpoint Sandbox clears its ready (the caller never PATCHed
	// it), so DNS answers NODATA and the edge is gone; the Agent flushes the
	// removed (source, target) conntrack pair.
	a.do(http.MethodPost, "/sandboxes/"+second.ID+"/stop", nil).want(t, http.StatusAccepted)
	a.s.reconcile.once(a.ctx)
	links, linksSeen, services, servicesSeen, _ = drainControl(connA)
	if !linksSeen || len(links) != 0 {
		t.Fatalf("edges after the Endpoint stopped = %v (sent %v)", links, linksSeen)
	}
	if !servicesSeen || len(endpointAddresses(oneService(services))) != 0 {
		t.Fatalf("DNS endpoints after the Endpoint stopped = %v (sent %v)", services, servicesSeen)
	}

	// A restart gets a new address but stays not ready until the caller
	// re-marks it, so neither set changes; only the PATCH pushes the new
	// address into DNS and the edge.
	a.do(http.MethodPost, "/sandboxes/"+second.ID+"/start", nil).want(t, http.StatusAccepted)
	a.markReadyCurrent(second.ID, "10.213.0.9")
	a.s.reconcile.once(a.ctx)
	links, linksSeen, services, servicesSeen, _ = drainControl(connA)
	if linksSeen || servicesSeen {
		t.Fatalf("restart before re-ready re-pushed: links %v, services %v", links, services)
	}
	a.do(http.MethodPatch, "/services/"+svc.ID+"/endpoints/"+second.ID, map[string]any{"ready": true}).want(t, http.StatusOK)
	a.s.reconcile.once(a.ctx)
	links, _, services, _, _ = drainControl(connA)
	if got := edgeAddresses(links); len(got) != 1 || got[second.ID] != "10.213.0.9" {
		t.Fatalf("edges after restart and re-ready = %v", got)
	}
	if got := endpointAddresses(oneService(services)); len(got) != 1 || got[0] != "10.213.0.9" {
		t.Fatalf("DNS endpoints after restart and re-ready = %v", got)
	}

	// Moving the running Endpoint to another Node re-pushes both sets with the
	// new address; the consumer does not restart.
	if _, err := a.s.pool.Exec(a.ctx,
		`UPDATE sandboxes SET node_id = $2, state = 'ready', address = '10.213.1.9' WHERE id = $1`,
		uuid.MustParse(second.ID), nodeB); err != nil {
		t.Fatal(err)
	}
	a.s.reconcile.once(a.ctx)
	linksB, linksSeen, _, _, _ := drainControl(connB)
	if !linksSeen {
		t.Fatal("the new Node was not sent SandboxLinks")
	}
	if got := edgeAddresses(linksB); len(got) != 1 || got[second.ID] != "10.213.1.9" {
		t.Fatalf("edges on the new Node = %v", got)
	}
	_, _, services, servicesSeen, _ = drainControl(connA)
	if !servicesSeen {
		t.Fatal("the consumer's Node was not sent Services after the move")
	}
	if got := endpointAddresses(oneService(services)); len(got) != 1 || got[0] != "10.213.1.9" {
		t.Fatalf("DNS endpoints after the move = %v", got)
	}

	// Deleting the Service removes its Endpoint and Binding rows and both pushed
	// sets, but keeps the Endpoint Sandbox.
	a.do(http.MethodDelete, "/services/"+svc.ID, nil).want(t, http.StatusAccepted)
	a.s.reconcile.once(a.ctx)
	_, _, services, servicesSeen, _ = drainControl(connA)
	linksB, linksSeen, _, _, _ = drainControl(connB)
	if !servicesSeen || len(services) != 0 || !linksSeen || len(linksB) != 0 {
		t.Fatalf("after the Service was deleted: links %v (sent %v), services %v (sent %v)", linksB, linksSeen, services, servicesSeen)
	}
	a.do(http.MethodGet, "/sandboxes/"+second.ID, nil).want(t, http.StatusOK)

	// Deleting the consumer removes its Binding and the edge that compiled
	// from it; its Node's Services set becomes empty.
	svc2 := want[serviceDTO](t, a.do(http.MethodPost, "/services", map[string]any{
		"name": "db2-" + uuid.NewString()[:8], "ports": []int{5432},
	}), http.StatusCreated)
	a.do(http.MethodPost, "/services/"+svc2.ID+"/endpoints", map[string]any{"sandbox_id": second.ID}).want(t, http.StatusCreated)
	a.do(http.MethodPatch, "/services/"+svc2.ID+"/endpoints/"+second.ID, map[string]any{"ready": true}).want(t, http.StatusOK)
	// The consumer and the Endpoint are on different Nodes, so the Binding
	// needs a live Mesh path (runtime.md §15).
	a.s.mesh.report(nodeA, []*nodev1.MeshPeerHandshake{{
		NodeId: nodeB.String(), LastHandshakeAt: time.Now().Format(time.RFC3339),
	}})
	a.do(http.MethodPost, "/sandboxes/"+consumer.ID+"/bindings", map[string]any{"service": svc2.ID}).want(t, http.StatusCreated)
	a.s.reconcile.once(a.ctx)
	linksB, _, _, _, _ = drainControl(connB)
	if len(linksB) != 1 {
		t.Fatalf("edge before deleting the consumer = %v", linksB)
	}
	a.do(http.MethodDelete, "/sandboxes/"+consumer.ID, nil).want(t, http.StatusAccepted)
	a.s.reconcile.once(a.ctx)
	_, _, services, servicesSeen, _ = drainControl(connA)
	linksB, linksSeen, _, _, _ = drainControl(connB)
	if !linksSeen || len(linksB) != 0 || !servicesSeen || len(services) != 0 {
		t.Fatalf("after the consumer was deleted: links %v (sent %v), services %v (sent %v)", linksB, linksSeen, services, servicesSeen)
	}

	var rows int
	if err := a.s.pool.QueryRow(a.ctx, `SELECT count(*) FROM sandbox_bindings WHERE sandbox_id = $1`, uuid.MustParse(consumer.ID)).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Fatalf("Binding rows for the deleted consumer = %d, want 0", rows)
	}
}
