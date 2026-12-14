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
	dnsTTL    = 5
	dnsMaxUDP = 1232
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
	mu sync.Mutex // writers only: setServices, setSources, reserveProbe, startAt and Close
	// snapshot is the published immutable query state.
	snapshot atomic.Pointer[dnsSnapshot]
	// services and sources are the latest writer inputs; publishLocked adds the
	// reserved self-check entry and publishes a fresh snapshot.
	services  map[string]map[string]dnsService
	sources   map[netip.Addr]string
	probeAddr netip.Addr
	udp       net.PacketConn
	tcp       net.Listener
	addr      netip.AddrPort
	closed    bool
}

func newDNSServer() *dnsServer {
	s := &dnsServer{
		services: map[string]map[string]dnsService{},
		sources:  map[netip.Addr]string{},
	}
	s.publishLocked()
	return s
}

// publishLocked rebuilds the snapshot from the writer inputs and the reserved
// probe entry. The caller holds s.mu.
func (s *dnsServer) publishLocked() {
	services := make(map[string]map[string]dnsService, len(s.services)+1)
	for zone, names := range s.services {
		services[zone] = names
	}
	sources := make(map[netip.Addr]string, len(s.sources)+1)
	for addr, zone := range s.sources {
		sources[addr] = zone
	}
	if s.probeAddr.IsValid() {
		zone := dnsName(dnsProbeZone)
		label := strings.TrimSuffix(dnsName(dnsProbeName), "."+zone)
		services[zone] = map[string]dnsService{
			label: {
				addrs:   []netip.Addr{s.probeAddr},
				allowed: map[netip.Addr]bool{s.probeAddr: true},
			},
		}
		sources[s.probeAddr] = zone
	}
	s.snapshot.Store(&dnsSnapshot{services: services, sources: sources})
}

// dnsName normalizes a DNS name for comparison: lower case, no trailing dot.
func dnsName(name string) string {
	return strings.ToLower(strings.TrimSuffix(name, "."))
}

// reserveProbe adds the self-check name as an ordinary service in the reserved
// zone, answering to the host source at addr; the self-check then exercises
// the real zone/source path.
func (s *dnsServer) reserveProbe(addr netip.Addr) {
	if !addr.Is4() {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.probeAddr = addr.Unmap()
	s.publishLocked()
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
	s.services = table
	s.publishLocked()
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
	s.sources = sources
	s.publishLocked()
}

// startAt binds UDP and TCP on addr:port and serves until Close. Port 0 picks
// one free port for both protocols. A second start returns the bound address.
func (s *dnsServer) startAt(addr netip.Addr, port uint16) (netip.AddrPort, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return netip.AddrPort{}, errors.New("DNS resolver is closed")
	}
	if s.udp != nil {
		return s.addr, nil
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
	s.tcp, s.udp, s.addr = tcp, udp, bound
	go s.serveUDP()
	go s.serveTCP()
	return bound, nil
}

func (s *dnsServer) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	var errs []error
	if s.udp != nil {
		errs = append(errs, s.udp.Close())
	}
	if s.tcp != nil {
		errs = append(errs, s.tcp.Close())
	}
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
	message, err := readDNSFrame(conn)
	if err != nil {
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
	if err := writeDNSFrame(conn, response); err != nil {
		slog.Debug("DNS: write TCP response", "error", err)
	}
}

// readDNSFrame reads one length-prefixed DNS message (RFC 1035 §4.2.2).
func readDNSFrame(r io.Reader) ([]byte, error) {
	var size [2]byte
	if _, err := io.ReadFull(r, size[:]); err != nil {
		return nil, err
	}
	n := binary.BigEndian.Uint16(size[:])
	if n == 0 {
		return nil, errors.New("empty DNS message")
	}
	message := make([]byte, n)
	if _, err := io.ReadFull(r, message); err != nil {
		return nil, err
	}
	return message, nil
}

// writeDNSFrame writes one length-prefixed DNS message (RFC 1035 §4.2.2).
func writeDNSFrame(w io.Writer, message []byte) error {
	if len(message) > 65535 {
		return errors.New("DNS message is too large")
	}
	framed := make([]byte, 2+len(message))
	binary.BigEndian.PutUint16(framed, uint16(len(message)))
	copy(framed[2:], message)
	_, err := w.Write(framed)
	return err
}

// dnsExchange writes one query and reads its response over an established
// connection; TCP messages are length-framed and UDP is one datagram.
func dnsExchange(conn net.Conn, query []byte, tcp bool) ([]byte, error) {
	if tcp {
		if err := writeDNSFrame(conn, query); err != nil {
			return nil, err
		}
		return readDNSFrame(conn)
	}
	if _, err := conn.Write(query); err != nil {
		return nil, err
	}
	response := make([]byte, dnsMaxUDP)
	n, err := conn.Read(response)
	if err != nil {
		return nil, err
	}
	return response[:n], nil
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
