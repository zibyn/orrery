package api

import (
	"context"
	"net/http"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	nodev1 "github.com/zibyn/orrery/gen/node/v1"
	"github.com/zibyn/orrery/internal/store"
)

// #195: CreateSandbox flags a Sandbox with links as a Link target, and a
// Service endpoint keeps the flag even after its Binding is gone, so the
// Agent renders its inbound chain before it runs (node-protocol.md).
func TestCreateSandboxCommandFlagsALinkTarget(t *testing.T) {
	for _, tt := range []struct {
		name     string
		from     []uuid.UUID
		endpoint bool
		want     bool
	}{
		{"with links", []uuid.UUID{uuid.New()}, false, true},
		{"without links", nil, false, false},
		{"a marked Service endpoint", nil, true, true},
	} {
		sb := store.Sandbox{ID: uuid.New(), Generation: 2, LinksFrom: tt.from, LinkTarget: tt.endpoint}
		if got := createSandboxCommand("c", sb, nil).GetLinkTarget(); got != tt.want {
			t.Errorf("%s: link_target = %v, want %v", tt.name, got, tt.want)
		}
	}
}

// node-protocol.md: each Node gets every Link with an end on it; a Link
// across two Nodes goes to both, and a Node with no Link end gets none.
func TestSandboxLinksByNode(t *testing.T) {
	a, b, c := uuid.New(), uuid.New(), uuid.New()
	target, local, remote := uuid.New(), uuid.New(), uuid.New()
	rows := []store.ListSandboxLinkEndsRow{
		{TargetID: target, TargetNodeID: a, TargetAddress: "10.213.0.2",
			SourceID: local, SourceNodeID: &a, SourceAddress: "10.213.0.3", LinksPorts: []int32{8080}},
		{TargetID: target, TargetNodeID: a, TargetAddress: "10.213.0.2",
			SourceID: remote, SourceNodeID: &b, SourceAddress: "10.213.1.4", LinksPorts: []int32{}},
	}
	got := sandboxLinksByNode(rows)
	want := map[uuid.UUID][]*nodev1.SandboxLink{
		a: {
			{TargetId: target.String(), TargetAddress: "10.213.0.2", SourceId: local.String(), SourceAddress: "10.213.0.3", Ports: []uint32{8080}},
			{TargetId: target.String(), TargetAddress: "10.213.0.2", SourceId: remote.String(), SourceAddress: "10.213.1.4"},
		},
		b: {
			{TargetId: target.String(), TargetAddress: "10.213.0.2", SourceId: remote.String(), SourceAddress: "10.213.1.4"},
		},
	}
	if len(got) != len(want) || len(got[c]) != 0 {
		t.Fatalf("Nodes = %d, want %d (and none for an unrelated Node)", len(got), len(want))
	}
	for node, links := range want {
		if !proto.Equal(&nodev1.SandboxLinks{Links: got[node]}, &nodev1.SandboxLinks{Links: links}) {
			t.Errorf("Node %s links = %v, want %v", node, got[node], links)
		}
	}
}

// runtime.md §15: a target may go to a source's Node, or to a Node with a
// live Mesh path to every placed source's Node; no placed source leaves it
// free.
func TestLinkPlaceable(t *testing.T) {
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
		if got := linkPlaceable(tt.sources, tt.node, live); got != tt.want {
			t.Errorf("%s: linkPlaceable = %v, want %v", tt.name, got, tt.want)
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
	row := func(targetAddress string) []store.ListSandboxLinkEndsRow {
		return []store.ListSandboxLinkEndsRow{{
			TargetID: uuid.Nil, TargetNodeID: current.ID, TargetAddress: targetAddress,
			SourceID: uuid.Nil, SourceNodeID: &old.ID, SourceAddress: "10.213.0.3",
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

	r.pushSandboxLinks(nodes, row("10.213.0.2"), nil)
	if links := received(); len(links) != 1 || links[0].TargetAddress != "10.213.0.2" {
		t.Fatalf("first push = %v", links)
	}
	r.pushSandboxLinks(nodes, row("10.213.0.2"), nil)
	quiet("while unchanged")

	r.pushSandboxLinks(nodes, row("10.213.0.9"), nil)
	if links := received(); len(links) != 1 || links[0].TargetAddress != "10.213.0.9" {
		t.Fatalf("after restart = %v, want the new target address", links)
	}
	r.pushSandboxLinks(nodes, nil, nil)
	if links := received(); len(links) != 0 {
		t.Fatalf("after stop = %v, want an empty set", links)
	}
	r.pushSandboxLinks(nodes, row("10.213.0.9"), nil)
	if links := received(); len(links) != 1 {
		t.Fatalf("a set seen before was not resent: %v", links)
	}
	if len(oldConn.send) != 0 {
		t.Fatal("an Agent older than minor 5 was sent SandboxLinks")
	}
	r.pushSandboxLinks(nil, nil, nil)
	if len(r.linksSent) != 0 {
		t.Fatalf("a deleted Node's last set is still remembered: %v", r.linksSent)
	}
}

// #194: while every source of a running target is stopped or deleted, the
// target's Node still gets its Links, with an empty source_address, so it
// keeps rendering the target's inbound chain (node-protocol.md).
func TestListSandboxLinkEndsSourcesStopped(t *testing.T) {
	dsn := os.Getenv("ORRERY_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("ORRERY_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	pool, err := Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err := Migrate(ctx, pool, dsn, "", nil); err != nil {
		t.Fatal(err)
	}
	user, node := uuid.New(), uuid.New()
	target, stopped, deleted := uuid.New(), uuid.New(), uuid.New()
	sandbox := `INSERT INTO sandboxes (id, owner_id, name, snapshot_digest, cpu, memory, node_id, address, deleted_at, links_from)
		VALUES ($1, $2, $3, 'sha256:x', 1, 1, $4, $5, $6, $7)`
	for _, stmt := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO users (id, name) VALUES ($1, $2)`, []any{user, "u-" + user.String()}},
		{`INSERT INTO nodes (id, name, token_hash) VALUES ($1, $2, '')`, []any{node, "n-" + node.String()}},
		{sandbox, []any{stopped, user, "stopped", node, nil, nil, []uuid.UUID{}}},
		{sandbox, []any{deleted, user, "deleted", node, "10.213.0.4", time.Now(), []uuid.UUID{}}},
		{sandbox, []any{target, user, "target", node, "10.213.0.2", nil, []uuid.UUID{stopped, deleted}}},
	} {
		if _, err := pool.Exec(ctx, stmt.sql, stmt.args...); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	rows, err := store.New(pool).ListSandboxLinkEnds(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var mine []store.ListSandboxLinkEndsRow
	for _, row := range rows {
		if row.TargetID == target {
			mine = append(mine, row)
		}
	}
	got := sandboxLinksByNode(mine)[node]
	want := []*nodev1.SandboxLink{
		{TargetId: target.String(), TargetAddress: "10.213.0.2", SourceId: stopped.String()},
		{TargetId: target.String(), TargetAddress: "10.213.0.2", SourceId: deleted.String()},
	}
	if stopped.String() > deleted.String() {
		want[0], want[1] = want[1], want[0]
	}
	if !proto.Equal(&nodev1.SandboxLinks{Links: got}, &nodev1.SandboxLinks{Links: want}) {
		t.Fatalf("target Node links = %v, want %v", got, want)
	}
}

// #252: a Link source placed after its target is constrained by the target's
// Node too; a pending, failed or deleted target constrains nothing.
func TestLinkPeerNodesIncludesPlacedTargets(t *testing.T) {
	dsn := os.Getenv("ORRERY_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("ORRERY_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	pool, err := Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err := Migrate(ctx, pool, dsn, "", nil); err != nil {
		t.Fatal(err)
	}
	user, placed, other := uuid.New(), uuid.New(), uuid.New()
	source := uuid.New()
	sandbox := `INSERT INTO sandboxes (id, owner_id, name, snapshot_digest, cpu, memory, node_id, state, deleted_at, links_from)
		VALUES ($1, $2, $3, 'sha256:x', 1, 1, $4, $5, $6, $7)`
	links := []uuid.UUID{source}
	for _, stmt := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO users (id, name) VALUES ($1, $2)`, []any{user, "u-" + user.String()}},
		{`INSERT INTO nodes (id, name, token_hash) VALUES ($1, $2, '')`, []any{placed, "n-" + placed.String()}},
		{`INSERT INTO nodes (id, name, token_hash) VALUES ($1, $2, '')`, []any{other, "n-" + other.String()}},
		{sandbox, []any{source, user, "source", nil, "pending", nil, []uuid.UUID{}}},
		{sandbox, []any{uuid.New(), user, "ready", placed, "ready", nil, links}},
		{sandbox, []any{uuid.New(), user, "stopped", placed, "stopped", nil, links}},
		{sandbox, []any{uuid.New(), user, "pending", other, "pending", nil, links}},
		{sandbox, []any{uuid.New(), user, "failed", other, "failed", nil, links}},
		{sandbox, []any{uuid.New(), user, "deleted", other, "stopped", time.Now(), links}},
		{sandbox, []any{uuid.New(), user, "unrelated", other, "ready", nil, []uuid.UUID{}}},
	} {
		if _, err := pool.Exec(ctx, stmt.sql, stmt.args...); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	got, err := linkPeerNodes(ctx, store.New(pool), store.Sandbox{ID: source})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != placed {
		t.Fatalf("link peer Nodes = %v, want [%v]", got, placed)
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
// re-pushes the set. The raw Link path keeps its own edges.
func TestServiceAccessEdges(t *testing.T) {
	a := newVolumeAPI(t)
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

	a.s.reconcile.sandboxLinks(a.ctx)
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
	a.s.reconcile.sandboxLinks(a.ctx)
	if links, _ := serviceMessage(conn); len(links) != 0 {
		t.Fatalf("Access Edges after ready false = %v, want none", links)
	}
	a.do(http.MethodPatch, "/services/"+svc.ID+"/endpoints/"+endpoint.ID, map[string]any{"ready": true}).want(t, http.StatusOK)
	a.s.reconcile.sandboxLinks(a.ctx)
	if links, _ := serviceMessage(conn); !proto.Equal(&nodev1.SandboxLinks{Links: links}, &nodev1.SandboxLinks{Links: wantEdge}) {
		t.Fatalf("Access Edges after ready true = %v, want %v", links, wantEdge)
	}

	// Unbinding removes it too; the unbound Sandbox never had one.
	a.do(http.MethodDelete, "/sandboxes/"+consumer.ID+"/bindings/"+svc.ID, nil).want(t, http.StatusAccepted)
	a.s.reconcile.sandboxLinks(a.ctx)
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
	endpointAddresses := func(service *nodev1.SandboxService) map[string]string {
		out := map[string]string{}
		for _, ep := range service.GetEndpoints() {
			out[ep.EndpointId] = ep.Address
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
	if got := endpointAddresses(oneService(services)); len(got) != 1 || got[first.ID] != "10.213.0.2" {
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
	if got := endpointAddresses(oneService(services)); len(got) != 2 || got[second.ID] != "10.213.0.4" {
		t.Fatalf("DNS endpoints after a second Endpoint = %v", got)
	}

	// Removing one Endpoint drops it from DNS and the edges.
	a.do(http.MethodDelete, "/services/"+svc.ID+"/endpoints/"+first.ID, nil).want(t, http.StatusAccepted)
	a.s.reconcile.once(a.ctx)
	links, _, services, _, _ = drainControl(connA)
	if got := edgeAddresses(links); len(got) != 1 || got[second.ID] == "" {
		t.Fatalf("edges after removing an Endpoint = %v", got)
	}
	if got := endpointAddresses(oneService(services)); len(got) != 1 || got[second.ID] == "" {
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
	if got := endpointAddresses(oneService(services)); got[second.ID] != "10.213.0.9" {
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
	if got := endpointAddresses(oneService(services)); got[second.ID] != "10.213.1.9" {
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

// node-protocol.md: the pushed set is the union of raw Link edges and the
// compiled Access Edges; both are cut to every Node holding an addressed end.
func TestSandboxLinksUnionRawAndServiceAccess(t *testing.T) {
	nodeA, nodeB := uuid.New(), uuid.New()
	rawTarget, rawSource := uuid.New(), uuid.New()
	endpoint, consumer := uuid.New(), uuid.New()
	byNode := sandboxLinksByNode([]store.ListSandboxLinkEndsRow{{
		TargetID: rawTarget, TargetNodeID: nodeA, TargetAddress: "10.213.0.2",
		SourceID: rawSource, SourceNodeID: &nodeA, SourceAddress: "10.213.0.3",
		LinksPorts: []int32{8080},
	}})
	mergeLinks(byNode, serviceAccessByNode([]store.ListServiceAccessEndsRow{{
		TargetID: endpoint, TargetNodeID: nodeA, TargetAddress: "10.213.0.4",
		SourceID: consumer, SourceNodeID: &nodeB, SourceAddress: "10.213.1.5",
		Ports: []int32{5432},
	}}))

	wantA := []*nodev1.SandboxLink{
		{TargetId: rawTarget.String(), TargetAddress: "10.213.0.2", SourceId: rawSource.String(),
			SourceAddress: "10.213.0.3", Ports: []uint32{8080}},
		{TargetId: endpoint.String(), TargetAddress: "10.213.0.4", SourceId: consumer.String(),
			SourceAddress: "10.213.1.5", Ports: []uint32{5432}},
	}
	wantB := []*nodev1.SandboxLink{wantA[1]}
	for node, want := range map[uuid.UUID][]*nodev1.SandboxLink{nodeA: wantA, nodeB: wantB} {
		if !proto.Equal(&nodev1.SandboxLinks{Links: byNode[node]}, &nodev1.SandboxLinks{Links: want}) {
			t.Errorf("Node %s links = %v, want %v", node, byNode[node], want)
		}
	}
}
