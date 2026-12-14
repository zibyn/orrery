package agent

import (
	"errors"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"golang.org/x/net/dns/dnsmessage"

	nodev1 "github.com/zibyn/orrery/gen/node/v1"
)

// testDNSClient sends one query over UDP or TCP and returns the response.
func testDNSClient(t *testing.T, server netip.AddrPort, name string, qtype dnsmessage.Type, tcp bool) (dnsmessage.Header, []dnsmessage.Resource) {
	t.Helper()
	builder := dnsmessage.NewBuilder(nil, dnsmessage.Header{ID: 0x1234, RecursionDesired: true})
	if err := builder.StartQuestions(); err != nil {
		t.Fatal(err)
	}
	if err := builder.Question(dnsmessage.Question{
		Name: dnsmessage.MustNewName(strings.TrimSuffix(name, ".") + "."), Type: qtype, Class: dnsmessage.ClassINET,
	}); err != nil {
		t.Fatal(err)
	}
	msg, err := builder.Finish()
	if err != nil {
		t.Fatal(err)
	}
	network := "udp"
	if tcp {
		network = "tcp"
	}
	conn, err := net.Dial(network, server.String())
	if err != nil {
		t.Fatalf("dial %s: %v", server, err)
	}
	defer conn.Close() //nolint:errcheck // test connection
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	msg, err = dnsExchange(conn, msg, tcp)
	if err != nil {
		t.Fatalf("exchange: %v", err)
	}
	var p dnsmessage.Parser
	header, err := p.Start(msg)
	if err != nil {
		t.Fatalf("parse response: %v", err)
	}
	if err := p.SkipAllQuestions(); err != nil {
		t.Fatalf("skip questions: %v", err)
	}
	answers, err := p.AllAnswers()
	if err != nil && !errors.Is(err, dnsmessage.ErrSectionDone) {
		t.Fatalf("parse answers: %v", err)
	}
	return header, answers
}

// newTestDNS starts a resolver on an ephemeral loopback port and makes
// 127.0.0.1 a Sandbox in the given owner zone.
func newTestDNS(t *testing.T, zone string) (*dnsServer, netip.AddrPort) {
	t.Helper()
	server := newDNSServer()
	server.setSources(map[uuid.UUID]sandboxNetwork{
		uuid.New(): {Address: "127.0.0.1", DNSZone: zone},
	})
	addr, err := server.startAt(netip.MustParseAddr("127.0.0.1"), 0)
	if err != nil {
		t.Fatalf("start resolver: %v", err)
	}
	t.Cleanup(func() { _ = server.Close() })
	return server, addr
}

const testZone = "00112233445566778899aabbccddeeff.orrery"

// api.md §3: a Service's ready endpoint answers A with TTL 5 over UDP and TCP.
func TestDNSAnswersAService(t *testing.T) {
	server, addr := newTestDNS(t, testZone)
	server.setServices([]*nodev1.SandboxService{{
		ServiceId: uuid.NewString(), OwnerZone: testZone, Name: "postgres", Ports: []uint32{5432},
		ConsumerAddresses: []string{"127.0.0.1"},
		Endpoints:         []*nodev1.ServiceEndpoint{{EndpointId: uuid.NewString(), Address: "10.213.0.42"}},
	}})

	for _, tcp := range []bool{false, true} {
		header, answers := testDNSClient(t, addr, "postgres."+testZone, dnsmessage.TypeA, tcp)
		if header.RCode != dnsmessage.RCodeSuccess || !header.Authoritative {
			t.Fatalf("tcp=%v: response = %+v, want an authoritative NOERROR", tcp, header)
		}
		if len(answers) != 1 {
			t.Fatalf("tcp=%v: answers = %d, want 1", tcp, len(answers))
		}
		a, ok := answers[0].Body.(*dnsmessage.AResource)
		if !ok || netip.AddrFrom4(a.A) != netip.MustParseAddr("10.213.0.42") {
			t.Fatalf("tcp=%v: answer = %+v, want A 10.213.0.42", tcp, answers[0])
		}
		if answers[0].Header.TTL != 5 {
			t.Fatalf("tcp=%v: TTL = %d, want 5", tcp, answers[0].Header.TTL)
		}
	}
}

// api.md §3: an existing Service without a ready endpoint is NODATA, a
// missing name is NXDOMAIN, a non-A type of a known name is NODATA, and a
// name outside the source's zone is SERVFAIL so libc falls back upstream.
func TestDNSDistinguishesNoDataNoNameAndOutside(t *testing.T) {
	server, addr := newTestDNS(t, testZone)
	server.setServices([]*nodev1.SandboxService{
		{ServiceId: uuid.NewString(), OwnerZone: testZone, Name: "noready", Ports: []uint32{5432},
			ConsumerAddresses: []string{"127.0.0.1"}},
		{ServiceId: uuid.NewString(), OwnerZone: testZone, Name: "postgres", Ports: []uint32{5432},
			ConsumerAddresses: []string{"127.0.0.1"},
			Endpoints:         []*nodev1.ServiceEndpoint{{EndpointId: uuid.NewString(), Address: "10.213.0.42"}}},
	})
	tests := []struct {
		name   string
		qname  string
		qtype  dnsmessage.Type
		rcode  dnsmessage.RCode
		answer int
	}{
		{"a Service with no ready endpoint is NODATA", "noready." + testZone, dnsmessage.TypeA, dnsmessage.RCodeSuccess, 0},
		{"a missing Service is NXDOMAIN", "missing." + testZone, dnsmessage.TypeA, dnsmessage.RCodeNameError, 0},
		{"a non-A query of a known name is NODATA", "postgres." + testZone, dnsmessage.TypeAAAA, dnsmessage.RCodeSuccess, 0},
		{"outside the source zone is SERVFAIL", "example.com", dnsmessage.TypeA, dnsmessage.RCodeServerFailure, 0},
		{"the bare zone apex has no Service", testZone, dnsmessage.TypeA, dnsmessage.RCodeSuccess, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			header, answers := testDNSClient(t, addr, tt.qname, tt.qtype, false)
			if header.RCode != tt.rcode {
				t.Fatalf("rcode = %v, want %v", header.RCode, tt.rcode)
			}
			if len(answers) != tt.answer {
				t.Fatalf("answers = %d, want %d", len(answers), tt.answer)
			}
		})
	}

	// A query from an address that is not one of this Node's Sandboxes is
	// SERVFAIL: no cross-owner enumeration (api.md §3).
	server.setSources(map[uuid.UUID]sandboxNetwork{})
	if header, _ := testDNSClient(t, addr, "postgres."+testZone, dnsmessage.TypeA, false); header.RCode != dnsmessage.RCodeServerFailure {
		t.Fatalf("unknown source rcode = %v, want SERVFAIL", header.RCode)
	}
}

// api.md §3: only a consumer bound to the Service on this Node resolves its
// name. An unbound same-owner Sandbox gets NXDOMAIN, and a source outside the
// Service's owner zone gets SERVFAIL.
func TestDNSRequiresAConsumerBinding(t *testing.T) {
	server, addr := newTestDNS(t, testZone)
	server.setServices([]*nodev1.SandboxService{
		{ServiceId: uuid.NewString(), OwnerZone: testZone, Name: "bound", Ports: []uint32{5432},
			ConsumerAddresses: []string{"127.0.0.1"},
			Endpoints:         []*nodev1.ServiceEndpoint{{EndpointId: uuid.NewString(), Address: "10.213.0.42"}}},
		{ServiceId: uuid.NewString(), OwnerZone: testZone, Name: "unbound", Ports: []uint32{5432},
			ConsumerAddresses: []string{"10.213.0.77"},
			Endpoints:         []*nodev1.ServiceEndpoint{{EndpointId: uuid.NewString(), Address: "10.213.0.43"}}},
	})

	header, answers := testDNSClient(t, addr, "bound."+testZone, dnsmessage.TypeA, false)
	if header.RCode != dnsmessage.RCodeSuccess || len(answers) != 1 {
		t.Fatalf("bound consumer = %v with %d answers, want NOERROR and 1", header.RCode, len(answers))
	}
	// The source is in the owner zone but has no Binding: the name is absent.
	header, answers = testDNSClient(t, addr, "unbound."+testZone, dnsmessage.TypeA, false)
	if header.RCode != dnsmessage.RCodeNameError || len(answers) != 0 {
		t.Fatalf("unbound same-owner consumer = %v with %d answers, want NXDOMAIN and 0", header.RCode, len(answers))
	}
	// A query for another owner's zone is SERVFAIL, so libc tries upstream.
	otherZone := "ffeeddccbbaa99887766554433221100.orrery"
	header, _ = testDNSClient(t, addr, "bound."+otherZone, dnsmessage.TypeA, false)
	if header.RCode != dnsmessage.RCodeServerFailure {
		t.Fatalf("cross-owner rcode = %v, want SERVFAIL", header.RCode)
	}
}

// A second start returns the address already bound instead of failing, and
// Close owns the resolver's state.
func TestDNSStartAtIsIdempotent(t *testing.T) {
	server := newDNSServer()
	addr, err := server.startAt(netip.MustParseAddr("127.0.0.1"), 0)
	if err != nil {
		t.Fatalf("start resolver: %v", err)
	}
	again, err := server.startAt(netip.MustParseAddr("127.0.0.1"), 0)
	if err != nil || again != addr {
		t.Fatalf("second start = %v, %v; want %v, nil", again, err, addr)
	}
	if err := server.Close(); err != nil {
		t.Fatalf("close resolver: %v", err)
	}
	if _, err := server.startAt(netip.MustParseAddr("127.0.0.1"), 0); err == nil {
		t.Fatal("start after Close succeeded")
	}
}

// The self-check probe is an ordinary reserved-zone entry in the snapshot: it
// requires the reserved source, answers that source, and survives later
// Services and Sandbox source updates.
func TestDNSProbeUsesTheReservedSnapshotEntry(t *testing.T) {
	server := newDNSServer()
	server.reserveProbe(netip.MustParseAddr("127.0.0.1"))
	server.setServices([]*nodev1.SandboxService{{
		ServiceId: uuid.NewString(), OwnerZone: testZone, Name: "postgres",
		ConsumerAddresses: []string{"127.0.0.1"},
		Endpoints:         []*nodev1.ServiceEndpoint{{Address: "10.213.0.42"}},
	}})
	server.setSources(map[uuid.UUID]sandboxNetwork{
		uuid.New(): {Address: "10.213.0.2", DNSZone: testZone},
	})
	addr, err := server.startAt(netip.MustParseAddr("127.0.0.1"), 0)
	if err != nil {
		t.Fatalf("start resolver: %v", err)
	}
	t.Cleanup(func() { _ = server.Close() })

	for _, tcp := range []bool{false, true} {
		if !dnsProbe(addr, netip.MustParseAddr("127.0.0.1"), tcp) {
			t.Fatalf("tcp=%v: probe failed", tcp)
		}
	}
	if dnsProbe(addr, netip.MustParseAddr("127.0.0.2"), false) {
		t.Fatal("the probe answered a source outside the reserved entry")
	}
}

// Without the reserved snapshot entry the probe name is not special: it goes
// through zone/source lookup like any other name.
func TestDNSProbeNameIsNotSpecialWithoutReservation(t *testing.T) {
	_, addr := newTestDNS(t, testZone)
	header, answers := testDNSClient(t, addr, dnsProbeName, dnsmessage.TypeA, false)
	if header.RCode != dnsmessage.RCodeServerFailure || len(answers) != 0 {
		t.Fatalf("probe name without reservation = %v with %d answers, want SERVFAIL and 0", header.RCode, len(answers))
	}
}
