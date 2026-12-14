package agent

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"golang.org/x/net/dns/dnsmessage"

	nodev1 "github.com/zibyn/orrery/gen/node/v1"
)

const (
	// dnsTTL is the Service A record TTL (defaults.md).
	dnsTTL = 5
	// dnsProbeName is reserved for the service_dns self-check: it answers to
	// the host itself, outside every owner zone (runtime.md §13).
	dnsProbeName = "orrery-service-dns-probe.orrery."
	dnsMaxUDP    = 1232
)

// dnsService is one Service name in an owner zone: its ready endpoint
// addresses, and the consumer addresses bound to it on this Node. Only those
// sources may resolve the name (api.md §3, runtime.md §13).
type dnsService struct {
	addrs   []netip.Addr
	allowed map[netip.Addr]bool
}

// dnsSnapshot is the resolver's lock-free query state: owner zone -> Service
// name -> ready endpoint addresses and allowed sources, and Sandbox address ->
// owner zone (api.md §3, runtime.md §13). A name present with no address
// exists without a ready endpoint (NODATA); a same-owner source that is not
// bound sees the name as absent (NXDOMAIN).
type dnsSnapshot struct {
	services map[string]map[string]dnsService
	sources  map[netip.Addr]string
}

// dnsServer answers Service names on the bridge gateway's UDP and TCP 53. Its
// query path reads one immutable snapshot: no lock, no I/O (ticket 04's spike).
type dnsServer struct {
	mu       sync.Mutex // writers only: setServices, setSources and startAt
	snapshot atomic.Pointer[dnsSnapshot]
	udp      net.PacketConn
	tcp      net.Listener
	once     sync.Once
}

func newDNSServer() *dnsServer {
	s := &dnsServer{}
	s.snapshot.Store(&dnsSnapshot{
		services: map[string]map[string]dnsService{},
		sources:  map[netip.Addr]string{},
	})
	return s
}

// dnsName normalizes a DNS name for comparison: lower case, no trailing dot.
func dnsName(name string) string {
	return strings.ToLower(strings.TrimSuffix(name, "."))
}

// setServices replaces the whole Services set, keeping the source zones.
func (s *dnsServer) setServices(services []*nodev1.SandboxService) {
	s.mu.Lock()
	defer s.mu.Unlock()
	table := make(map[string]map[string]dnsService, len(services))
	for _, service := range services {
		zone, name := dnsName(service.GetOwnerZone()), dnsName(service.GetName())
		if zone == "" || name == "" || strings.Contains(name, ".") {
			continue
		}
		if table[zone] == nil {
			table[zone] = map[string]dnsService{}
		}
		entry, exists := table[zone][name]
		if !exists {
			entry.allowed = map[netip.Addr]bool{}
		}
		for _, endpoint := range service.GetEndpoints() {
			if addr, err := netip.ParseAddr(endpoint.GetAddress()); err == nil && addr.Is4() {
				entry.addrs = append(entry.addrs, addr)
			}
		}
		for _, raw := range service.GetConsumerAddresses() {
			if addr, err := netip.ParseAddr(raw); err == nil && addr.Is4() {
				entry.allowed[addr.Unmap()] = true
			}
		}
		table[zone][name] = entry
	}
	old := s.snapshot.Load()
	s.snapshot.Store(&dnsSnapshot{services: table, sources: old.sources})
}

// setSources records which owner zone each Sandbox address belongs to.
func (s *dnsServer) setSources(networks map[uuid.UUID]sandboxNetwork) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sources := make(map[netip.Addr]string, len(networks))
	for _, network := range networks {
		zone := dnsName(network.DNSZone)
		addr, err := netip.ParseAddr(network.Address)
		if err != nil || !addr.Is4() || zone == "" {
			continue
		}
		sources[addr.Unmap()] = zone
	}
	old := s.snapshot.Load()
	s.snapshot.Store(&dnsSnapshot{services: old.services, sources: sources})
}

// startAt binds UDP and TCP on addr:port and serves until Close. Port 0 picks
// one free port for both protocols.
func (s *dnsServer) startAt(addr netip.Addr, port uint16) (netip.AddrPort, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.udp != nil || s.tcp != nil {
		return netip.AddrPort{}, errors.New("DNS resolver already started")
	}
	if !addr.Is4() {
		return netip.AddrPort{}, fmt.Errorf("DNS resolver address %s is not IPv4", addr)
	}
	tcp, err := net.Listen("tcp", netip.AddrPortFrom(addr, port).String())
	if err != nil {
		return netip.AddrPort{}, fmt.Errorf("listen tcp %s: %w", netip.AddrPortFrom(addr, port), err)
	}
	bound := tcp.Addr().(*net.TCPAddr).AddrPort()
	udp, err := net.ListenPacket("udp", bound.String())
	if err != nil {
		tcp.Close() //nolint:errcheck // failed start
		return netip.AddrPort{}, fmt.Errorf("listen udp %s: %w", bound, err)
	}
	s.tcp, s.udp = tcp, udp
	go s.serveUDP()
	go s.serveTCP()
	return bound, nil
}

func (s *dnsServer) Close() error {
	var errs []error
	s.once.Do(func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.udp != nil {
			errs = append(errs, s.udp.Close())
		}
		if s.tcp != nil {
			errs = append(errs, s.tcp.Close())
		}
	})
	return errors.Join(errs...)
}

func (s *dnsServer) serveUDP() {
	for {
		buf := make([]byte, dnsMaxUDP)
		n, from, err := s.udp.ReadFrom(buf)
		if err != nil {
			return // closed
		}
		source := netip.Addr{}
		if udp, ok := from.(*net.UDPAddr); ok {
			source, _ = netip.AddrFromSlice(udp.IP)
		}
		if response := s.answer(buf[:n], source); response != nil {
			if _, err := s.udp.WriteTo(response, from); err != nil {
				slog.Debug("DNS: write UDP response", "error", err)
			}
		}
	}
}

func (s *dnsServer) serveTCP() {
	for {
		conn, err := s.tcp.Accept()
		if err != nil {
			return // closed
		}
		go s.serveTCPConn(conn)
	}
}

func (s *dnsServer) serveTCPConn(conn net.Conn) {
	defer conn.Close() //nolint:errcheck // one query per connection
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	var size [2]byte
	if _, err := io.ReadFull(conn, size[:]); err != nil {
		return
	}
	message := make([]byte, binary.BigEndian.Uint16(size[:]))
	if len(message) == 0 {
		return
	}
	if _, err := io.ReadFull(conn, message); err != nil {
		return
	}
	source := netip.Addr{}
	if tcp, ok := conn.RemoteAddr().(*net.TCPAddr); ok {
		source, _ = netip.AddrFromSlice(tcp.IP)
	}
	response := s.answer(message, source)
	if response == nil {
		return
	}
	framed := make([]byte, 2+len(response))
	binary.BigEndian.PutUint16(framed, uint16(len(response)))
	copy(framed[2:], response)
	if _, err := conn.Write(framed); err != nil {
		slog.Debug("DNS: write TCP response", "error", err)
	}
}

// splitZone reports whether name is inside zone, and the label before it.
func splitZone(name, zone string) (inside bool, label string) {
	if name == zone {
		return true, ""
	}
	if !strings.HasSuffix(name, "."+zone) {
		return false, ""
	}
	return true, strings.TrimSuffix(name, "."+zone)
}

// answer turns one query into one response, or nil when it cannot be parsed.
// It reads the snapshot once and never blocks (api.md §3, runtime.md §13).
func (s *dnsServer) answer(query []byte, source netip.Addr) []byte {
	var parser dnsmessage.Parser
	header, err := parser.Start(query)
	if err != nil {
		return nil
	}
	question, err := parser.Question()
	if err != nil {
		return nil
	}
	name := dnsName(question.Name.String())
	snapshot := s.snapshot.Load()

	rcode := dnsmessage.RCodeSuccess
	var addrs []netip.Addr
	switch {
	case name == dnsName(dnsProbeName):
		// The self-check asks from the host, outside every Sandbox zone.
		if question.Type == dnsmessage.TypeA {
			addrs = []netip.Addr{netip.MustParseAddr("127.0.0.1")}
		}
	default:
		zone := snapshot.sources[source.Unmap()]
		inside, label := splitZone(name, zone)
		switch {
		case zone == "" || !inside:
			// Let libc fall back to the host's upstream resolver.
			rcode = dnsmessage.RCodeServerFailure
		case label == "":
			// The zone apex exists; it has no A record (NODATA).
		case strings.Contains(label, "."):
			// Service names are single labels (api.md §3).
			rcode = dnsmessage.RCodeNameError
		default:
			entry, exists := snapshot.services[zone][label]
			switch {
			case !exists || !entry.allowed[source.Unmap()]:
				// An unbound consumer or another owner's Source sees no name
				// (api.md §3: an unbound consumer resolves nothing).
				rcode = dnsmessage.RCodeNameError
			case question.Type == dnsmessage.TypeA:
				addrs = entry.addrs
			}
		}
	}

	builder := dnsmessage.NewBuilder(nil, dnsmessage.Header{
		ID: header.ID, Response: true, Authoritative: true,
		RecursionDesired: header.RecursionDesired, RecursionAvailable: true, RCode: rcode,
	})
	builder.EnableCompression()
	if err := builder.StartQuestions(); err != nil {
		return nil
	}
	if err := builder.Question(question); err != nil {
		return nil
	}
	if len(addrs) > 0 {
		if err := builder.StartAnswers(); err != nil {
			return nil
		}
		for _, addr := range addrs {
			if err := builder.AResource(dnsmessage.ResourceHeader{
				Name: question.Name, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET, TTL: dnsTTL,
			}, dnsmessage.AResource{A: addr.As4()}); err != nil {
				return nil
			}
		}
	}
	response, err := builder.Finish()
	if err != nil {
		return nil
	}
	return response
}

// startDNS binds the resolver to the bridge gateway's UDP and TCP 53 once.
// The caller ensures the bridge exists (probeOnce runs setupNetwork first).
func (d *containerdDriver) startDNS() error {
	d.dnsMu.Lock()
	defer d.dnsMu.Unlock()
	if d.dnsUp {
		return nil
	}
	_, gateway, err := sandboxGateway(d.subnet)
	if err != nil {
		return err
	}
	if _, err := d.dns.startAt(gateway, 53); err != nil {
		return err
	}
	d.dnsUp = true
	return nil
}

// dnsEnforced is the service_dns self-check (runtime.md §13): the Agent binds
// the gateway's UDP and TCP 53 and answers a reserved probe name. The query
// comes from the host, which owns the gateway.
func (d *containerdDriver) dnsEnforced() bool {
	if err := d.startDNS(); err != nil {
		slog.Warn("service_dns self-check: bind the gateway", "error", err)
		return false
	}
	_, gateway, err := sandboxGateway(d.subnet)
	if err != nil {
		return false
	}
	server := netip.AddrPortFrom(gateway, 53)
	for _, tcp := range []bool{false, true} {
		if !dnsProbe(server, tcp) {
			return false
		}
	}
	return true
}

// setServices replaces the resolver's whole Services set. It has no side
// effects outside the resolver, so the apply always succeeds.
func (d *containerdDriver) setServices(services []*nodev1.SandboxService) error {
	if d.dns != nil {
		d.dns.setServices(services)
	}
	return nil
}

// dnsProbe sends the reserved probe query and requires the A answer.
func dnsProbe(server netip.AddrPort, tcp bool) bool {
	builder := dnsmessage.NewBuilder(nil, dnsmessage.Header{ID: 0x53, RecursionDesired: true})
	if err := builder.StartQuestions(); err != nil {
		return false
	}
	if err := builder.Question(dnsmessage.Question{
		Name: dnsmessage.MustNewName(dnsProbeName), Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET,
	}); err != nil {
		return false
	}
	query, err := builder.Finish()
	if err != nil {
		return false
	}
	network := "udp"
	if tcp {
		network = "tcp"
	}
	conn, err := net.DialTimeout(network, server.String(), 3*time.Second)
	if err != nil {
		slog.Warn("service_dns self-check: dial the gateway", "network", network, "error", err)
		return false
	}
	defer conn.Close() //nolint:errcheck // probe connection
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	if tcp {
		framed := make([]byte, 2+len(query))
		binary.BigEndian.PutUint16(framed, uint16(len(query)))
		copy(framed[2:], query)
		if _, err := conn.Write(framed); err != nil {
			return false
		}
		var size [2]byte
		if _, err := io.ReadFull(conn, size[:]); err != nil {
			return false
		}
		query = make([]byte, binary.BigEndian.Uint16(size[:]))
		if _, err := io.ReadFull(conn, query); err != nil {
			return false
		}
	} else {
		if _, err := conn.Write(query); err != nil {
			return false
		}
		buf := make([]byte, dnsMaxUDP)
		n, err := conn.Read(buf)
		if err != nil {
			return false
		}
		query = buf[:n]
	}
	var parser dnsmessage.Parser
	header, err := parser.Start(query)
	if err != nil || header.RCode != dnsmessage.RCodeSuccess {
		return false
	}
	if err := parser.SkipAllQuestions(); err != nil {
		return false
	}
	answers, err := parser.AllAnswers()
	if err != nil || len(answers) != 1 {
		return false
	}
	a, ok := answers[0].Body.(*dnsmessage.AResource)
	return ok && netip.AddrFrom4(a.A) == netip.MustParseAddr("127.0.0.1")
}
