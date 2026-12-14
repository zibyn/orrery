package agent

import (
	"log/slog"
	"net"
	"net/netip"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	nodev1 "github.com/zibyn/orrery/gen/node/v1"
)

const (
	// dnsProbeZone and dnsProbeName are reserved for the service_dns
	// self-check, outside every owner zone (runtime.md §13).
	dnsProbeZone = "orrery"
	dnsProbeName = "orrery-service-dns-probe.orrery."
)

// startNetwork ensures the bridge exists and starts the gateway resolver, so
// Service DNS does not depend on the capability self-check running.
func (d *containerdDriver) startNetwork() error {
	if _, err := ensureBridge(d.bridgePrefix()); err != nil {
		return err
	}
	return d.startDNS()
}

// startDNS reserves the self-check entry and binds the resolver to the bridge
// gateway's UDP and TCP 53; it is idempotent.
func (d *containerdDriver) startDNS() error {
	if d.dns == nil {
		return nil
	}
	d.dns.reserveProbe(d.gateway)
	_, err := d.dns.startAt(d.gateway, 53)
	return err
}

// dnsEnforced is the service_dns self-check (runtime.md §13): the Agent answers
// a reserved probe name on the gateway's UDP and TCP 53. The query comes from
// the host, which owns the gateway.
func (d *containerdDriver) dnsEnforced() bool {
	server := netip.AddrPortFrom(d.gateway, 53)
	for _, tcp := range []bool{false, true} {
		if !dnsProbe(server, d.gateway, tcp) {
			return false
		}
	}
	return true
}

// setServices replaces the resolver's whole Services snapshot in memory.
func (d *containerdDriver) setServices(services []*nodev1.SandboxService) {
	d.networkMu.Lock()
	defer d.networkMu.Unlock()
	d.dnsServices = services
	if d.dns != nil {
		d.dns.replace(services, d.dnsSources)
	}
}

// dnsProbe sends the reserved probe query from source and requires the A
// answer naming that source.
func dnsProbe(server netip.AddrPort, source netip.Addr, tcp bool) bool {
	if !source.IsValid() {
		return false
	}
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
	dialer := net.Dialer{Timeout: 3 * time.Second}
	if tcp {
		dialer.LocalAddr = &net.TCPAddr{IP: source.AsSlice()}
	} else {
		dialer.LocalAddr = &net.UDPAddr{IP: source.AsSlice()}
	}
	network := "udp"
	if tcp {
		network = "tcp"
	}
	conn, err := dialer.Dial(network, server.String())
	if err != nil {
		slog.Warn("service_dns self-check: dial the gateway", "network", network, "error", err)
		return false
	}
	defer conn.Close() //nolint:errcheck // probe connection
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	response, err := dnsExchange(conn, query, tcp)
	if err != nil {
		return false
	}
	var parser dnsmessage.Parser
	header, err := parser.Start(response)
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
	return ok && netip.AddrFrom4(a.A) == source.Unmap()
}
