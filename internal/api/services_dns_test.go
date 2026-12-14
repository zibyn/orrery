package api

import (
	"slices"
	"testing"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	nodev1 "github.com/zibyn/orrery/gen/node/v1"
	"github.com/zibyn/orrery/internal/store"
)

// api.md §3, node-protocol.md: each Node gets the Services with a consumer
// Binding on it, sent whole when it changes, never to an Agent older than
// minor 10.
func TestPushServices(t *testing.T) {
	r := &reconciler{hub: newNodeHub()}
	minor := func(v int32) *int32 { return &v }
	current, old := store.Node{ID: uuid.New(), ProtoMinor: minor(10)}, store.Node{ID: uuid.New(), ProtoMinor: minor(9)}
	conn := &agentConn{nodeID: current.ID, send: make(chan *nodev1.ControlMessage, 8)}
	oldConn := &agentConn{nodeID: old.ID, send: make(chan *nodev1.ControlMessage, 8)}
	r.hub.register(conn)
	r.hub.register(oldConn)
	nodes := []store.Node{current, old}
	owner, service, first, second := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	row := func(endpoint uuid.UUID, address string) store.ListNodeServicesRow {
		return store.ListNodeServicesRow{
			NodeID: current.ID, ServiceID: service, OwnerID: owner, Name: "postgres",
			Ports: []int32{5432}, EndpointID: endpoint, Address: address,
			ConsumerAddresses: []string{"10.213.0.5", "10.213.0.6"},
		}
	}
	// The query joins Bindings × Endpoints, so one Endpoint can arrive once
	// per consumer; both Endpoints still appear once.
	rows := func(address string) []store.ListNodeServicesRow {
		return []store.ListNodeServicesRow{
			row(first, address), row(second, "10.213.0.44"),
			row(first, address), row(second, "10.213.0.44"),
		}
	}
	received := func() []*nodev1.SandboxService {
		t.Helper()
		select {
		case msg := <-conn.send:
			return msg.GetServices().GetServices()
		default:
			t.Fatal("no Services sent")
			return nil
		}
	}
	quiet := func(why string) {
		t.Helper()
		if len(conn.send) != 0 {
			t.Fatalf("Services resent %s", why)
		}
	}

	r.pushServices(nodes, rows("10.213.0.42"))
	got := received()
	want := []*nodev1.SandboxService{{
		ServiceId: service.String(), OwnerZone: serviceZone(owner), Name: "postgres", Ports: []uint32{5432},
		ConsumerAddresses: []string{"10.213.0.5", "10.213.0.6"},
		Endpoints: []*nodev1.ServiceEndpoint{
			{EndpointId: first.String(), Address: "10.213.0.42"},
			{EndpointId: second.String(), Address: "10.213.0.44"},
		},
	}}
	if !proto.Equal(&nodev1.Services{Services: got}, &nodev1.Services{Services: want}) {
		t.Fatalf("first push = %v, want %v", got, want)
	}
	r.pushServices(nodes, rows("10.213.0.42"))
	quiet("while unchanged")

	// An Endpoint address change is a new set.
	r.pushServices(nodes, rows("10.213.0.43"))
	if got := received(); len(got) != 1 || got[0].GetEndpoints()[0].GetAddress() != "10.213.0.43" {
		t.Fatalf("after an address change = %v", got)
	}
	// A Service with no ready Endpoint still reaches the Node, so DNS can
	// answer NODATA.
	r.pushServices(nodes, []store.ListNodeServicesRow{row(uuid.Nil, "")})
	if got := received(); len(got) != 1 || len(got[0].GetEndpoints()) != 0 {
		t.Fatalf("without a ready Endpoint = %v, want the Service with none", got)
	}
	// A set seen before is a new command after it changed away.
	r.pushServices(nodes, rows("10.213.0.42"))
	if got := received(); len(got) != 1 || len(got[0].GetEndpoints()) != 2 {
		t.Fatalf("a set seen before was not resent: %v", got)
	}
	if len(oldConn.send) != 0 {
		t.Fatal("an Agent older than minor 10 was sent Services")
	}
	r.pushServices(nil, nil)
	if len(r.servicesSent) != 0 {
		t.Fatalf("a deleted Node's last set is still remembered: %v", r.servicesSent)
	}
}

func TestServiceZone(t *testing.T) {
	owner := uuid.MustParse("00112233-4455-6677-8899-aabbccddeeff")
	if got := serviceZone(owner); got != "00112233445566778899aabbccddeeff.orrery" {
		t.Fatalf("serviceZone = %q", got)
	}
}

// api.md §3: ListNodeServices joins Bindings × Endpoints, so two consumers on
// one Node repeat every Endpoint row. The push must carry each Endpoint once,
// keeping the A-record count equal to the ready Endpoints, and the consumers'
// addresses distinct per Node and Service.
func TestListNodeServicesDeduplicatesConsumers(t *testing.T) {
	a := newVolumeAPI(t)
	node := a.serviceNode(nil)
	serviceID := uuid.New()
	if _, err := a.s.pool.Exec(a.ctx,
		`INSERT INTO services (id, owner_id, name, ports) VALUES ($1, $2, $3, $4)`,
		serviceID, a.user, "dedupe-"+uuid.NewString()[:8], []int32{5432}); err != nil {
		t.Fatal(err)
	}
	sandbox := func(state, address string) uuid.UUID {
		t.Helper()
		id := uuid.New()
		if _, err := a.s.pool.Exec(a.ctx,
			`INSERT INTO sandboxes (id, owner_id, name, snapshot_digest, cpu, memory, node_id, state, address)
			 VALUES ($1, $2, $3, 'sha256:x', 1, 1, $4, $5, $6)`,
			id, a.user, "sb-"+id.String(), node, state, address); err != nil {
			t.Fatal(err)
		}
		return id
	}
	consumerA, consumerB := sandbox("ready", "10.213.0.5"), sandbox("ready", "10.213.0.6")
	for _, consumer := range []uuid.UUID{consumerA, consumerB} {
		if _, err := a.s.pool.Exec(a.ctx,
			`INSERT INTO sandbox_bindings (sandbox_id, service_id) VALUES ($1, $2)`, consumer, serviceID); err != nil {
			t.Fatal(err)
		}
	}
	var endpoints []uuid.UUID
	for _, address := range []string{"10.213.0.42", "10.213.0.43"} {
		endpoint := sandbox("ready", address)
		if _, err := a.s.pool.Exec(a.ctx,
			`INSERT INTO service_endpoints (service_id, sandbox_id, ready) VALUES ($1, $2, true)`,
			serviceID, endpoint); err != nil {
			t.Fatal(err)
		}
		endpoints = append(endpoints, endpoint)
	}

	all, err := a.s.q.ListNodeServices(a.ctx)
	if err != nil {
		t.Fatal(err)
	}
	var rows []store.ListNodeServicesRow
	for _, row := range all {
		if row.NodeID == node && row.ServiceID == serviceID {
			rows = append(rows, row)
		}
	}
	services := servicesByNode(rows)[node]
	if len(services) != 1 {
		t.Fatalf("Services on the Node = %d, want 1", len(services))
	}
	service := services[0]
	if len(service.Endpoints) != len(endpoints) {
		t.Fatalf("Endpoints pushed = %v, want one row each for %v", service.Endpoints, endpoints)
	}
	aRecords := 0
	for _, endpoint := range service.Endpoints {
		if !slices.Contains(endpoints, uuid.MustParse(endpoint.EndpointId)) || endpoint.Address == "" {
			t.Fatalf("unexpected Endpoint %+v", endpoint)
		}
		aRecords++
	}
	if aRecords != len(endpoints) {
		t.Fatalf("A records = %d, want %d", aRecords, len(endpoints))
	}
	consumers := slices.Clone(service.ConsumerAddresses)
	slices.Sort(consumers)
	if !slices.Equal(consumers, []string{"10.213.0.5", "10.213.0.6"}) {
		t.Fatalf("consumer addresses = %v, want both consumers once", service.ConsumerAddresses)
	}
}

// node-protocol.md: CreateSandbox carries the owner zone for a container
// Sandbox and an empty one for the Local Runtime.
func TestCreateSandboxCommandCarriesTheOwnerZone(t *testing.T) {
	owner := uuid.MustParse("00112233-4455-6677-8899-aabbccddeeff")
	container := store.Sandbox{ID: uuid.New(), OwnerID: owner, Generation: 1}
	if got := createSandboxCommand("c", container, nil).GetDnsZone(); got != "00112233445566778899aabbccddeeff.orrery" {
		t.Fatalf("container dns_zone = %q", got)
	}
	local := store.Sandbox{ID: uuid.New(), OwnerID: owner, Generation: 1, Runtime: "local"}
	if got := createSandboxCommand("c", local, nil).GetDnsZone(); got != "" {
		t.Fatalf("local dns_zone = %q, want empty", got)
	}
}
