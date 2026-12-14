package api

import (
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
		}
	}
	// Two consumer Bindings on the Node produce one Service with both ready
	// Endpoints; a Service with none has one row with no endpoint id.
	rows := func(address string) []store.ListNodeServicesRow {
		return []store.ListNodeServicesRow{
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
