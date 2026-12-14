package agent

import (
	"encoding/json"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	nodev1 "github.com/zibyn/orrery/gen/node/v1"
	"github.com/zibyn/orrery/internal/nodeproto"
)

// packet is what the evaluator matches the rendered tables against. proto is
// tcp, udp, icmp or arp.
type packet struct {
	hook        string
	iif, oif    string
	src, dst    string
	proto       string
	port        uint16
	established bool
}

// evaluate walks the rendered tables the way nftables does: every table's
// base chain on the hook runs in turn, accept ends that base chain, drop is
// final, and a base chain that falls through takes its policy accept.
func evaluate(t *testing.T, tables []nftTable, p packet) bool {
	t.Helper()
	for _, table := range tables {
		chains := map[string]nftChain{}
		for _, c := range table.chains {
			chains[c.name] = c
		}
		var run func(c nftChain, depth int) string
		run = func(c nftChain, depth int) string {
			if depth > 16 {
				t.Fatalf("chain %s: jump loop", c.name)
			}
			for _, r := range c.rules {
				if !ruleMatches(t, r, p) {
					continue
				}
				if r.verdict == "accept" || r.verdict == "drop" {
					return r.verdict
				}
				if r.jump == "" {
					continue // a statement such as clampMSS
				}
				target, ok := chains[r.jump]
				if !ok {
					t.Fatalf("chain %s jumps to missing chain %q", c.name, r.jump)
				}
				if v := run(target, depth+1); v != "" {
					return v
				}
			}
			return ""
		}
		for _, c := range table.chains {
			if c.hook == p.hook && run(c, 0) == "drop" {
				return false
			}
		}
	}
	return true
}

func ruleMatches(t *testing.T, r nftRule, p packet) bool {
	t.Helper()
	ip := p.proto != "arp"
	switch {
	case r.iif != "" && r.iif != p.iif,
		r.oif != "" && r.oif != p.oif,
		r.established && !p.established,
		r.arp && p.proto != "arp",
		r.notIP && ip,
		r.saddr.IsValid() && (!ip || r.saddr.Contains(netip.MustParseAddr(p.src)) == r.notSaddr),
		r.notArpSaddr.IsValid() && (ip || p.src == r.notArpSaddr.String()),
		r.daddr.IsValid() && (!ip || !r.daddr.Contains(netip.MustParseAddr(p.dst))),
		r.port != 0 && p.proto != "tcp" && p.proto != "udp",
		r.port != 0 && r.port != p.port:
		return false
	}
	return true
}

func TestRenderNetworkFiltersEachSandboxByItsEgressPolicy(t *testing.T) {
	recommendedDeny := []string{"169.254.169.254/32", "10.213.0.0/16", "10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16"}
	rulesAllow := []string{"10.0.0.5/32:443"}
	policy := func(mode egressMode) []egressRule {
		p, err := resolveEgressPolicy(rulesAllow, recommendedDeny, mode)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	open, none, list := uuid.New(), uuid.New(), uuid.New()
	tables := renderNetwork(networkState{sandboxes: map[uuid.UUID]sandboxNetwork{
		open: {HostVeth: "vethopen", Address: "10.213.0.2", Policy: policy(egressMode{name: nodeproto.EgressOpen})},
		none: {HostVeth: "vethnone", Address: "10.213.0.3", Policy: policy(egressMode{name: nodeproto.EgressNone})},
		list: {HostVeth: "vethlist", Address: "10.213.0.4", Policy: policy(egressMode{
			name: nodeproto.EgressAllowlist, allow: []string{"1.1.1.0/24:443", "192.168.1.10/32"}})},
	}})

	out := func(veth, src, dst, proto string, port uint16) packet {
		return packet{hook: "input", iif: veth, oif: "eth0", src: src, dst: dst, proto: proto, port: port}
	}
	tests := []struct {
		name   string
		p      packet
		accept bool
	}{
		{"open reaches the internet", out("vethopen", "10.213.0.2", "8.8.8.8", "tcp", 443), true},
		{"open still obeys Rules deny", out("vethopen", "10.213.0.2", "169.254.169.254", "tcp", 80), false},
		{"open cannot reach the gateway past deny", out("vethopen", "10.213.0.2", "10.213.0.1", "tcp", 28000), false},
		{"Rules allow overrides deny", out("vethopen", "10.213.0.2", "10.0.0.5", "tcp", 443), true},
		{"open reaches another Sandbox only if Rules allow",
			packet{hook: "forward", iif: "vethopen", oif: "vethnone", src: "10.213.0.2", dst: "10.213.0.3", proto: "tcp", port: 80}, false},
		{"none drops the internet", out("vethnone", "10.213.0.3", "8.8.8.8", "tcp", 443), false},
		{"none drops ICMP", out("vethnone", "10.213.0.3", "8.8.8.8", "icmp", 0), false},
		{"none keeps what Rules allow", out("vethnone", "10.213.0.3", "10.0.0.5", "tcp", 443), true},
		{"none passes ARP", out("vethnone", "10.213.0.3", "", "arp", 0), true},
		{"none passes replies", packet{hook: "input", iif: "vethnone", src: "10.213.0.3", dst: "8.8.8.8",
			proto: "tcp", port: 443, established: true}, true},
		{"allowlist reaches a listed port", out("vethlist", "10.213.0.4", "1.1.1.1", "tcp", 443), true},
		{"allowlist drops an unlisted port", out("vethlist", "10.213.0.4", "1.1.1.1", "tcp", 80), false},
		{"allowlist drops an unlisted address", out("vethlist", "10.213.0.4", "8.8.8.8", "udp", 53), false},
		{"Rules deny wins over the allowlist", out("vethlist", "10.213.0.4", "192.168.1.10", "tcp", 22), false},
		{"traffic not from a Sandbox veth is untouched", out("eth0", "203.0.113.9", "10.213.0.3", "tcp", 22), true},
		{"a veth with no Sandbox is untouched", out("vethgone", "10.213.0.9", "8.8.8.8", "tcp", 443), true},
	}
	for _, tt := range tests {
		if got := evaluate(t, tables, tt.p); got != tt.accept {
			t.Errorf("%s: accepted = %v, want %v", tt.name, got, tt.accept)
		}
	}
}

func TestRenderNetworkDropsAStoppedSandboxsChain(t *testing.T) {
	none, _ := resolveEgressPolicy(nil, nil, egressMode{name: nodeproto.EgressNone})
	id := uuid.New()
	p := packet{hook: "forward", iif: "vethx", src: "10.213.0.2", dst: "8.8.8.8", proto: "tcp", port: 443}
	running := renderNetwork(networkState{sandboxes: map[uuid.UUID]sandboxNetwork{
		id: {HostVeth: "vethx", Address: "10.213.0.2", Policy: none}}})
	if evaluate(t, running, p) {
		t.Fatal("running Mode none Sandbox reached the internet")
	}
	stopped := renderNetwork(networkState{})
	for _, table := range stopped {
		for _, c := range table.chains {
			if c.name == egressChain(id) {
				t.Fatalf("table %s still has chain %s after Stop", table.name, c.name)
			}
		}
	}
}

// After an Agent restart the table is rebuilt from network.json, so the
// recorded Egress Policy must survive the round trip.
func TestRecordedNetworkRebuildsTheSamePolicy(t *testing.T) {
	policy, err := resolveEgressPolicy([]string{"10.0.0.5/32:443"}, []string{"10.0.0.0/8"},
		egressMode{name: nodeproto.EgressAllowlist, allow: []string{"1.1.1.0/24:443"}})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(sandboxNetwork{HostVeth: "vethx", Address: "10.213.0.2", Policy: policy})
	if err != nil {
		t.Fatal(err)
	}
	var recorded sandboxNetwork
	if err := json.Unmarshal(raw, &recorded); err != nil {
		t.Fatal(err)
	}
	tables := renderNetwork(networkState{sandboxes: map[uuid.UUID]sandboxNetwork{uuid.New(): recorded}})
	for _, tt := range []struct {
		dst    string
		port   uint16
		accept bool
	}{{"10.0.0.5", 443, true}, {"10.0.0.6", 443, false}, {"1.1.1.1", 443, true}, {"1.1.1.1", 80, false}} {
		p := packet{hook: "input", iif: "vethx", src: "10.213.0.2", dst: tt.dst, proto: "tcp", port: tt.port}
		if got := evaluate(t, tables, p); got != tt.accept {
			t.Errorf("%s:%d accepted = %v, want %v", tt.dst, tt.port, got, tt.accept)
		}
	}
}

// runtime.md §13: a Link target's inbound chain admits only its linked
// sources on the linked ports, ahead of every Egress Policy, and also covers
// what the bridge itself sends (the Node's own processes, the Mesh).
func TestRenderNetworkSandboxLinks(t *testing.T) {
	policy := func(mode string) []egressRule {
		p, err := resolveEgressPolicy(nil, nil, egressMode{name: mode})
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	denyRules, err := resolveEgressPolicy(nil, []string{"10.213.0.0/16"}, egressMode{name: nodeproto.EgressOpen})
	if err != nil {
		t.Fatal(err)
	}
	target, source, ruled, open, other := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	tables := renderNetwork(networkState{
		sandboxes: map[uuid.UUID]sandboxNetwork{
			target: {HostVeth: "vethtarget", Address: "10.213.0.2", Policy: policy(nodeproto.EgressOpen)},
			source: {HostVeth: "vethsource", Address: "10.213.0.3", Policy: policy(nodeproto.EgressNone)},
			ruled:  {HostVeth: "vethruled", Address: "10.213.0.4", Policy: denyRules},
			open:   {HostVeth: "vethopen", Address: "10.213.0.5", Policy: policy(nodeproto.EgressOpen)},
			other:  {HostVeth: "vethother", Address: "10.213.0.6", Policy: policy(nodeproto.EgressNone)},
		},
		links: []*nodev1.SandboxLink{
			{TargetId: target.String(), TargetAddress: "10.213.0.2", SourceId: source.String(), SourceAddress: "10.213.0.3", Ports: []uint32{8080, 9090}},
			{TargetId: target.String(), TargetAddress: "10.213.0.2", SourceId: ruled.String(), SourceAddress: "10.213.0.4", Ports: []uint32{8080}},
			// A source on another Node, routed in from the Mesh.
			{TargetId: target.String(), TargetAddress: "10.213.0.2", SourceId: uuid.NewString(), SourceAddress: "10.213.1.7", Ports: []uint32{5432}},
		},
	})
	to := func(veth, src string, port uint16) packet {
		return packet{hook: "forward", iif: veth, oif: "vethtarget", src: src, dst: "10.213.0.2", proto: "tcp", port: port}
	}
	routed := func(src string, port uint16) packet {
		return packet{hook: "output", oif: "vethtarget", src: src, dst: "10.213.0.2", proto: "tcp", port: port}
	}
	tests := []struct {
		name   string
		p      packet
		accept bool
	}{
		{"a Mode none source reaches the linked port", to("vethsource", "10.213.0.3", 8080), true},
		{"and its other linked port", to("vethsource", "10.213.0.3", 9090), true},
		{"but not a port that is not linked", to("vethsource", "10.213.0.3", 22), false},
		{"the Link wins over the Egress Rules deny", to("vethruled", "10.213.0.4", 8080), true},
		{"an open Sandbox cannot reach an unlinked target", to("vethopen", "10.213.0.5", 8080), false},
		{"the source's other traffic keeps Mode none", packet{hook: "forward", iif: "vethsource", oif: "vethother",
			src: "10.213.0.3", dst: "10.213.0.6", proto: "tcp", port: 8080}, false},
		{"the source cannot leave the Node", packet{hook: "input", iif: "vethsource", src: "10.213.0.3",
			dst: "8.8.8.8", proto: "tcp", port: 8080}, false},
		{"the target's replies pass", packet{hook: "forward", iif: "vethtarget", oif: "vethsource", src: "10.213.0.2",
			dst: "10.213.0.3", proto: "tcp", port: 40000, established: true}, true},
		{"the target still answers ARP", packet{hook: "forward", iif: "vethsource", oif: "vethtarget", src: "10.213.0.3", proto: "arp"}, true},
		{"the Node's own processes cannot reach the target", routed("10.213.0.1", 8080), false},
		{"a linked source routed in from the Mesh is checked in output", routed("10.213.1.7", 5432), true},
		{"an unlinked address routed in is dropped", routed("10.213.1.8", 5432), false},
		{"an unlinked Sandbox is not filtered inbound", packet{hook: "output", oif: "vethother", src: "10.213.0.1",
			dst: "10.213.0.6", proto: "tcp", port: 22}, true},
		// #249: a runc Sandbox keeps CAP_NET_RAW, so it can forge a source.
		{"an open Sandbox forging the linked source's address is dropped", to("vethopen", "10.213.0.3", 8080), false},
		{"so is one forging an address routed in from the Mesh", to("vethopen", "10.213.1.7", 8080), false},
		{"a forged source cannot ride another Sandbox's connection", packet{hook: "input", iif: "vethother",
			src: "10.213.0.5", dst: "8.8.8.8", proto: "udp", port: 53, established: true}, false},
		{"a forged ARP sender is dropped", packet{hook: "forward", iif: "vethopen", oif: "vethtarget",
			src: "10.213.0.3", proto: "arp"}, false},
		{"an ARP for its own address passes", packet{hook: "forward", iif: "vethopen", oif: "vethtarget",
			src: "10.213.0.5", proto: "arp"}, true},
	}
	for _, tt := range tests {
		if got := evaluate(t, tables, tt.p); got != tt.accept {
			t.Errorf("%s: accepted = %v, want %v", tt.name, got, tt.accept)
		}
	}
}

// A Sandbox whose recorded address does not parse sends nothing (#249).
func TestRenderNetworkUnparsableAddressFailsClosed(t *testing.T) {
	open, _ := resolveEgressPolicy(nil, nil, egressMode{name: nodeproto.EgressOpen})
	tables := renderNetwork(networkState{sandboxes: map[uuid.UUID]sandboxNetwork{
		uuid.New(): {HostVeth: "vethbad", Address: "", Policy: open},
	}})
	for _, p := range []packet{
		{hook: "input", iif: "vethbad", src: "10.213.0.9", dst: "8.8.8.8", proto: "tcp", port: 443},
		{hook: "forward", iif: "vethbad", oif: "vethx", src: "10.213.0.9", proto: "arp"},
	} {
		if evaluate(t, tables, p) {
			t.Errorf("%s %s from a Sandbox with no address was accepted", p.hook, p.proto)
		}
	}
}

// A source's Link comes before its Egress Policy in its own chain, so it
// also holds where no target chain runs first (a target on another Node).
func TestRenderNetworkLinkPrecedesTheSourcesEgressPolicy(t *testing.T) {
	none, _ := resolveEgressPolicy(nil, []string{"10.213.0.0/16"}, egressMode{name: nodeproto.EgressNone})
	source := uuid.New()
	tables := renderNetwork(networkState{
		sandboxes: map[uuid.UUID]sandboxNetwork{source: {HostVeth: "vethsource", Address: "10.213.0.3", Policy: none}},
		links: []*nodev1.SandboxLink{{TargetId: uuid.NewString(), TargetAddress: "10.213.1.7",
			SourceId: source.String(), SourceAddress: "10.213.0.3", Ports: []uint32{8080}}},
	})
	out := func(dst string, port uint16) packet {
		return packet{hook: "input", iif: "vethsource", src: "10.213.0.3", dst: dst, proto: "tcp", port: port}
	}
	if !evaluate(t, tables, out("10.213.1.7", 8080)) {
		t.Error("the linked destination was dropped by Mode none and the Rules deny")
	}
	if evaluate(t, tables, out("10.213.1.7", 22)) {
		t.Error("an unlinked port of the target was accepted")
	}
	if evaluate(t, tables, out("10.213.1.8", 8080)) {
		t.Error("an unlinked address was accepted")
	}
}

// #194: a target whose sources are all stopped gets Links with an empty
// source address; its inbound chain stays and ends in a drop (runtime.md §13).
func TestRenderNetworkTargetWithNoRunningSource(t *testing.T) {
	open, _ := resolveEgressPolicy(nil, nil, egressMode{name: nodeproto.EgressOpen})
	target, unlinked := uuid.New(), uuid.New()
	tables := renderNetwork(networkState{
		sandboxes: map[uuid.UUID]sandboxNetwork{
			target:   {HostVeth: "vethtarget", Address: "10.213.0.2", Policy: open},
			unlinked: {HostVeth: "vethopen", Address: "10.213.0.5", Policy: open},
		},
		links: []*nodev1.SandboxLink{{TargetId: target.String(), TargetAddress: "10.213.0.2", SourceId: uuid.NewString(), Ports: []uint32{8080}}},
	})
	if evaluate(t, tables, packet{hook: "forward", iif: "vethopen", oif: "vethtarget", src: "10.213.0.5", dst: "10.213.0.2", proto: "tcp", port: 8080}) {
		t.Error("an unlinked open Sandbox reached the target")
	}
	if evaluate(t, tables, packet{hook: "output", oif: "vethtarget", src: "10.213.0.1", dst: "10.213.0.2", proto: "tcp", port: 8080}) {
		t.Error("the host reached the target")
	}
}

// runtime.md §15: orrery_mesh lets only linked pairs on linked ports and
// established traffic through orrery-wg, drops everything the host sends
// into it, and clamps the MSS of SYNs through it.
func TestRenderNetworkMesh(t *testing.T) {
	open, _ := resolveEgressPolicy(nil, nil, egressMode{name: nodeproto.EgressOpen})
	target, source, other := uuid.New(), uuid.New(), uuid.New()
	tables := renderNetwork(networkState{
		sandboxes: map[uuid.UUID]sandboxNetwork{
			target: {HostVeth: "vethtarget", Address: "10.213.0.2", Policy: open},
			source: {HostVeth: "vethsource", Address: "10.213.0.3", Policy: open},
			other:  {HostVeth: "vethother", Address: "10.213.0.6", Policy: open},
		},
		links: []*nodev1.SandboxLink{
			{TargetId: target.String(), TargetAddress: "10.213.0.2", SourceId: uuid.NewString(), SourceAddress: "10.213.1.4", Ports: []uint32{8080}},
			{TargetId: uuid.NewString(), TargetAddress: "10.213.1.7", SourceId: source.String(), SourceAddress: "10.213.0.3", Ports: []uint32{5432}},
			// Neither end is here: this Node must not relay it.
			{TargetId: uuid.NewString(), TargetAddress: "10.213.2.9", SourceId: uuid.NewString(), SourceAddress: "10.213.1.4", Ports: []uint32{80}},
		},
	})
	in := func(src, dst string, port uint16) packet {
		return packet{hook: "forward", iif: meshInterface, oif: "orrery0", src: src, dst: dst, proto: "tcp", port: port}
	}
	out := func(src, dst string, port uint16) packet {
		return packet{hook: "forward", iif: "orrery0", oif: meshInterface, src: src, dst: dst, proto: "tcp", port: port}
	}
	tests := []struct {
		name   string
		p      packet
		accept bool
	}{
		{"a linked remote source reaches the target's linked port", in("10.213.1.4", "10.213.0.2", 8080), true},
		{"but not another port", in("10.213.1.4", "10.213.0.2", 22), false},
		{"an unlinked remote Sandbox cannot reach the target", in("10.213.1.5", "10.213.0.2", 8080), false},
		{"nor a Sandbox that is not a target", in("10.213.1.4", "10.213.0.6", 8080), false},
		{"replies come back in", packet{hook: "forward", iif: meshInterface, oif: "orrery0", src: "10.213.1.7",
			dst: "10.213.0.3", proto: "tcp", port: 40000, established: true}, true},
		{"a local source reaches its remote target", out("10.213.0.3", "10.213.1.7", 5432), true},
		{"but not another port of it", out("10.213.0.3", "10.213.1.7", 22), false},
		{"an open unlinked Sandbox cannot send into the Mesh", out("10.213.0.6", "10.213.1.7", 5432), false},
		{"replies go out", packet{hook: "forward", iif: "orrery0", oif: meshInterface, src: "10.213.0.2",
			dst: "10.213.1.4", proto: "tcp", port: 40000, established: true}, true},
		{"a pair with no end here is not relayed", packet{hook: "forward", iif: meshInterface, oif: meshInterface,
			src: "10.213.1.4", dst: "10.213.2.9", proto: "tcp", port: 80}, false},
		{"traffic off the Mesh is untouched", packet{hook: "forward", iif: "orrery0", oif: "eth0", src: "10.213.0.6",
			dst: "8.8.8.8", proto: "tcp", port: 443}, true},
		{"the host cannot send into the Mesh", packet{hook: "output", oif: meshInterface, src: "192.0.2.10",
			dst: "10.213.1.7", proto: "tcp", port: 5432}, false},
		{"the host's other traffic is untouched", packet{hook: "output", oif: "eth0", src: "192.0.2.10",
			dst: "8.8.8.8", proto: "tcp", port: 443}, true},
	}
	for _, tt := range tests {
		if got := evaluate(t, tables, tt.p); got != tt.accept {
			t.Errorf("%s: accepted = %v, want %v", tt.name, got, tt.accept)
		}
	}
	mesh := tables[1]
	if mesh.family != "inet" || mesh.name != "orrery_mesh" {
		t.Fatalf("second table = %s %s, want inet orrery_mesh", mesh.family, mesh.name)
	}
	if clamp := mesh.chains[0].rules[:2]; clamp[0] != (nftRule{iif: meshInterface, clampMSS: true}) || clamp[1] != (nftRule{oif: meshInterface, clampMSS: true}) {
		t.Errorf("forward opens with %+v, want the MSS clamp both ways through %s", clamp, meshInterface)
	}
}

// runtime.md §13: after an Agent restart the inbound chains are rebuilt from
// the last SandboxLinks, so the set survives in the data root.
func TestSandboxLinksSurviveARestart(t *testing.T) {
	dataRoot := t.TempDir()
	if got := loadSandboxLinks(dataRoot); got != nil {
		t.Fatalf("links before any SandboxLinks = %v, want none", got)
	}
	links := []*nodev1.SandboxLink{{TargetId: uuid.NewString(), TargetAddress: "10.213.0.2",
		SourceId: uuid.NewString(), SourceAddress: "10.213.0.3", Ports: []uint32{8080}}}
	if err := saveSandboxLinks(dataRoot, links); err != nil {
		t.Fatal(err)
	}
	got := loadSandboxLinks(dataRoot)
	if !proto.Equal(&nodev1.SandboxLinks{Links: got}, &nodev1.SandboxLinks{Links: links}) {
		t.Fatalf("loaded %v, want %v", got, links)
	}
}

// #195: a Sandbox recorded as a Link target has its inbound chain before any
// SandboxLinks arrives, so nothing reaches it in the meantime.
func TestRenderNetworkLinkTargetWithNoSandboxLinks(t *testing.T) {
	open, _ := resolveEgressPolicy(nil, nil, egressMode{name: nodeproto.EgressOpen})
	target, unlinked := uuid.New(), uuid.New()
	tables := renderNetwork(networkState{sandboxes: map[uuid.UUID]sandboxNetwork{
		target:   {HostVeth: "vethtarget", Address: "10.213.0.2", Policy: open, LinkTarget: true},
		unlinked: {HostVeth: "vethopen", Address: "10.213.0.5", Policy: open},
	}})
	if evaluate(t, tables, packet{hook: "forward", iif: "vethopen", oif: "vethtarget", src: "10.213.0.5", dst: "10.213.0.2", proto: "tcp", port: 8080}) {
		t.Error("an open same-Node Sandbox reached the target")
	}
	if evaluate(t, tables, packet{hook: "output", oif: "vethtarget", src: "10.213.0.1", dst: "10.213.0.2", proto: "tcp", port: 8080}) {
		t.Error("the host reached the target")
	}
}

// A SandboxLink with no ports matches nothing: Service ports are non-empty by
// schema, so there is no "every port" fallback.
func TestRenderNetworkLinkWithoutPortsGrantsNothing(t *testing.T) {
	open, _ := resolveEgressPolicy(nil, nil, egressMode{name: nodeproto.EgressOpen})
	target, source := uuid.New(), uuid.New()
	tables := renderNetwork(networkState{
		gateway: netip.MustParseAddr("10.213.0.1"),
		sandboxes: map[uuid.UUID]sandboxNetwork{
			target: {HostVeth: "vethtarget", Address: "10.213.0.2", Policy: open},
			source: {HostVeth: "vethsource", Address: "10.213.0.3", Policy: open},
		},
		links: []*nodev1.SandboxLink{
			{TargetId: target.String(), TargetAddress: "10.213.0.2", SourceId: source.String(), SourceAddress: "10.213.0.3"},
			{TargetId: target.String(), TargetAddress: "10.213.0.2", SourceId: uuid.NewString(), SourceAddress: "10.213.1.4"},
		},
	})
	local := func(l4 string, port uint16) packet {
		return packet{hook: "forward", iif: "vethsource", oif: "vethtarget", src: "10.213.0.3", dst: "10.213.0.2", proto: l4, port: port}
	}
	mesh := func(l4 string, port uint16) packet {
		return packet{hook: "forward", iif: meshInterface, oif: "orrery0", src: "10.213.1.4", dst: "10.213.0.2", proto: l4, port: port}
	}
	for _, tt := range []struct {
		name string
		p    packet
	}{
		{"local TCP", local("tcp", 22)},
		{"local UDP", local("udp", 53)},
		{"local ICMP", local("icmp", 0)},
		{"local SCTP", local("sctp", 0)},
		{"Mesh TCP", mesh("tcp", 22)},
		{"Mesh UDP", mesh("udp", 53)},
		{"Mesh ICMP", mesh("icmp", 0)},
	} {
		if evaluate(t, tables, tt.p) {
			t.Errorf("%s: accepted without ports", tt.name)
		}
	}
}

// #205: the Agent allocates Sandbox addresses itself; an address recorded in
// a Sandbox directory (from before an upgrade too) or held by another
// Sandbox is never handed out again, nor the gateway or broadcast address.
func TestAllocateAddress(t *testing.T) {
	// The host's own Sandbox netns would take addresses from the test subnet.
	live := liveAddresses
	liveAddresses = func() map[netip.Addr]bool { return map[netip.Addr]bool{} }
	t.Cleanup(func() { liveAddresses = live })
	dataRoot := t.TempDir()
	d := &containerdDriver{r: newRuntime(ProviderContainerd, dataRoot, uuid.NewString()),
		subnet: netip.MustParsePrefix("10.213.0.0/29"), gateway: netip.MustParseAddr("10.213.0.1"), dns: newDNSServer()}
	recorded := uuid.New()
	dir := sandboxPath(dataRoot, recorded)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(sandboxNetwork{HostVeth: "veth1a2b3c4d", Address: "10.213.0.3"})
	if err := os.WriteFile(filepath.Join(dir, "network.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	a, b, c := uuid.New(), uuid.New(), uuid.New()
	var got []string
	for _, id := range []uuid.UUID{a, b, c, uuid.New()} {
		addr, err := d.allocateAddress(id)
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, addr.String())
	}
	// .1 is the gateway, .3 recorded, .7 the broadcast address.
	if want := []string{"10.213.0.2", "10.213.0.4", "10.213.0.5", "10.213.0.6"}; !slices.Equal(got, want) {
		t.Fatalf("allocated %v, want %v", got, want)
	}
	if _, err := d.allocateAddress(uuid.New()); err == nil {
		t.Fatal("a full subnet must fail")
	}
	d.releaseAddress(b)
	if addr, err := d.allocateAddress(uuid.New()); err != nil || addr.String() != "10.213.0.4" {
		t.Fatalf("after a release allocated %v, %v, want 10.213.0.4", addr, err)
	}
}

// #205: the host veth name fits IFNAMSIZ.
func TestHostVethName(t *testing.T) {
	if name := hostVethName(uuid.MustParse("1a2b3c4d-5e6f-4a1b-8c2d-3e4f5a6b7c8d")); name != "veth1a2b3c4d5e6" {
		t.Fatalf("hostVethName = %q", name)
	}
}

// #205: a netns this Agent marked with no network.json is an orphan of a
// crash and is swept before any address is handed out; a recorded one stays.
func TestOrphanNetns(t *testing.T) {
	dataRoot := t.TempDir()
	recorded, orphan := uuid.New(), uuid.New()
	if err := os.MkdirAll(sandboxPath(dataRoot, recorded), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sandboxPath(dataRoot, recorded), "network.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	got := orphanNetns([]string{recorded.String(), orphan.String(), "not-a-uuid"}, dataRoot)
	if !slices.Equal(got, []uuid.UUID{orphan}) {
		t.Fatalf("orphans = %v, want [%v]", got, orphan)
	}
}

// #252: a render reads every network.json without networkMu, so a Create
// writing one must never expose a torn file, and the temp file is no record.
func TestSaveNetworkIsAtomicForARender(t *testing.T) {
	dataRoot := t.TempDir()
	id := uuid.New()
	dir := filepath.Join(dataRoot, "sandboxes", id.String())
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	var allow []string
	for i := range 200 {
		allow = append(allow, netip.AddrFrom4([4]byte{10, 1, byte(i), 0}).String()+"/24:443")
	}
	policy, err := resolveEgressPolicy(nil, nil, egressMode{name: nodeproto.EgressAllowlist, allow: allow})
	if err != nil {
		t.Fatal(err)
	}
	network := sandboxNetwork{HostVeth: "vethx", Address: "10.213.0.2", Policy: policy}
	if err := saveNetwork(dir, network); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 500 {
			if err := saveNetwork(dir, network); err != nil {
				t.Error(err)
				return
			}
		}
	}()
	for {
		select {
		case <-done:
			got, err := recordedNetworks(dataRoot)
			if err != nil || len(got) != 1 || got[id].Address != network.Address {
				t.Fatalf("recordedNetworks = %v, %v", got, err)
			}
			return
		default:
		}
		if _, err := recordedNetworks(dataRoot); err != nil {
			<-done
			t.Fatalf("render read a torn network.json: %v", err)
		}
	}
}

// runtime.md §13: the Agent marks a running Sandbox as an Access Edge
// endpoint on the Control Plane's command; its inbound chain then ends in a
// drop even when no edge names it yet, and the flag survives a second mark.
func TestAccessTargetMarksTheSandbox(t *testing.T) {
	oldApply := applyNetworkTables
	t.Cleanup(func() { applyNetworkTables = oldApply })
	applyNetworkTables = func([]nftTable) error { return nil }
	dataRoot := t.TempDir()
	d := &containerdDriver{r: newRuntime(ProviderContainerd, dataRoot, uuid.NewString()),
		subnet: netip.MustParsePrefix("10.213.0.0/24"), gateway: netip.MustParseAddr("10.213.0.1"), dns: newDNSServer()}
	id := uuid.New()
	dir := sandboxPath(dataRoot, id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	open, err := resolveEgressPolicy(nil, nil, egressMode{name: nodeproto.EgressOpen})
	if err != nil {
		t.Fatal(err)
	}
	if err := saveNetwork(dir, sandboxNetwork{HostVeth: "vethtarget", Address: "10.213.0.2", Policy: open}); err != nil {
		t.Fatal(err)
	}
	if err := d.markAccessTarget(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	if err := d.markAccessTarget(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	networks, err := recordedNetworks(dataRoot)
	if err != nil {
		t.Fatal(err)
	}
	recorded := networks[id]
	if !recorded.LinkTarget {
		t.Fatal("markAccessTarget did not record link_target")
	}

	tables := renderNetwork(networkState{sandboxes: map[uuid.UUID]sandboxNetwork{
		id:         recorded,
		uuid.New(): {HostVeth: "vethopen", Address: "10.213.0.5", Policy: open},
	}})
	if evaluate(t, tables, packet{hook: "forward", iif: "vethopen", oif: "vethtarget",
		src: "10.213.0.5", dst: "10.213.0.2", proto: "tcp", port: 8080}) {
		t.Error("an unlinked open Sandbox reached a dynamically marked endpoint")
	}
	if evaluate(t, tables, packet{hook: "output", oif: "vethtarget",
		src: "10.213.0.1", dst: "10.213.0.2", proto: "tcp", port: 8080}) {
		t.Error("the host reached a dynamically marked endpoint")
	}
}

// #9: the Control Plane re-sends SandboxAccessTarget for every ready endpoint
// after a reconnect; an already marked target must not re-render the tables.
func TestMarkAccessTargetRendersOnlyOnTheFirstMark(t *testing.T) {
	oldApply := applyNetworkTables
	t.Cleanup(func() { applyNetworkTables = oldApply })
	renders := 0
	applyNetworkTables = func([]nftTable) error { renders++; return nil }

	dataRoot := t.TempDir()
	d := &containerdDriver{r: newRuntime(ProviderContainerd, dataRoot, uuid.NewString()),
		subnet: netip.MustParsePrefix("10.213.0.0/24"), gateway: netip.MustParseAddr("10.213.0.1"), dns: newDNSServer()}
	id := uuid.New()
	dir := sandboxPath(dataRoot, id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	open, err := resolveEgressPolicy(nil, nil, egressMode{name: nodeproto.EgressOpen})
	if err != nil {
		t.Fatal(err)
	}
	if err := saveNetwork(dir, sandboxNetwork{HostVeth: "vethtarget", Address: "10.213.0.2", Policy: open}); err != nil {
		t.Fatal(err)
	}
	if err := d.markAccessTarget(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	if renders != 1 {
		t.Fatalf("the first mark rendered %d times, want 1", renders)
	}
	if err := d.markAccessTarget(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	if renders != 1 {
		t.Fatalf("a repeated mark rendered %d times, want no re-render", renders)
	}
	networks, err := recordedNetworks(dataRoot)
	if err != nil {
		t.Fatal(err)
	}
	if !networks[id].LinkTarget {
		t.Fatal("markAccessTarget did not record link_target")
	}
}

// A mark paused between reading and rewriting network.json must block teardown
// from removing the record in between, or the mark would resurrect a stopped
// Sandbox's network.json (ghost inbound chain and stale DNS source).
func TestMarkAccessTargetCannotResurrectATornDownNetwork(t *testing.T) {
	oldApply := applyNetworkTables
	t.Cleanup(func() { applyNetworkTables = oldApply })
	applyNetworkTables = func([]nftTable) error { return errors.New("render unavailable") }

	dataRoot := t.TempDir()
	d := &containerdDriver{r: newRuntime(ProviderContainerd, dataRoot, uuid.NewString()),
		subnet: netip.MustParsePrefix("10.213.0.0/24"), gateway: netip.MustParseAddr("10.213.0.1"), dns: newDNSServer()}
	id := uuid.New()
	dir := sandboxPath(dataRoot, id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	open, err := resolveEgressPolicy(nil, nil, egressMode{name: nodeproto.EgressOpen})
	if err != nil {
		t.Fatal(err)
	}
	if err := saveNetwork(dir, sandboxNetwork{HostVeth: "vethtarget", Address: "10.213.0.2", Policy: open}); err != nil {
		t.Fatal(err)
	}

	entered, release := make(chan struct{}), make(chan struct{})
	oldHook := accessTargetReadHook
	accessTargetReadHook = func() {
		close(entered)
		<-release
	}
	t.Cleanup(func() { accessTargetReadHook = oldHook })

	markDone := make(chan struct{})
	go func() {
		defer close(markDone)
		_ = d.markAccessTarget(t.Context(), id)
	}()
	<-entered

	teardownDone := make(chan struct{})
	go func() {
		defer close(teardownDone)
		_ = d.teardownNetwork(t.Context(), id, dir)
	}()
	// The old teardown ran remove while the mark was paused; the fixed one
	// waits on networkMu until the mark has saved.
	select {
	case <-teardownDone:
		close(release)
		t.Fatal("teardown overtook the mark instead of waiting on networkMu")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	<-markDone
	<-teardownDone

	if _, err := os.Stat(filepath.Join(dir, "network.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("network.json exists after teardown: %v", err)
	}
}

// runtime.md §13: a consumer in Egress Mode none still reaches its bound
// endpoint's port, because the Access Edge rules stay before the Egress
// Policy; an unbound endpoint stays closed.
func TestRenderNetworkAccessEdgeBeforeEgressPolicy(t *testing.T) {
	none, err := resolveEgressPolicy(nil, nil, egressMode{name: nodeproto.EgressNone})
	if err != nil {
		t.Fatal(err)
	}
	open, err := resolveEgressPolicy(nil, nil, egressMode{name: nodeproto.EgressOpen})
	if err != nil {
		t.Fatal(err)
	}
	consumer, endpoint, unbound, remote := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	tables := renderNetwork(networkState{
		sandboxes: map[uuid.UUID]sandboxNetwork{
			consumer: {HostVeth: "vethconsumer", Address: "10.213.0.3", Policy: none},
			endpoint: {HostVeth: "vethendpoint", Address: "10.213.0.2", Policy: open, LinkTarget: true},
			unbound:  {HostVeth: "vethunbound", Address: "10.213.0.4", Policy: open, LinkTarget: true},
		},
		links: []*nodev1.SandboxLink{
			{
				TargetId: endpoint.String(), TargetAddress: "10.213.0.2",
				SourceId: consumer.String(), SourceAddress: "10.213.0.3", Ports: []uint32{5432},
			},
			// A bound endpoint on another Node: only the consumer's own chain
			// can admit it, so this catches Access Edge rules after the policy.
			{
				TargetId: remote.String(), TargetAddress: "10.213.1.7",
				SourceId: consumer.String(), SourceAddress: "10.213.0.3", Ports: []uint32{5432},
			},
		},
	})
	to := func(oif, dst string, port uint16) packet {
		return packet{hook: "forward", iif: "vethconsumer", oif: oif, src: "10.213.0.3", dst: dst, proto: "tcp", port: port}
	}
	if !evaluate(t, tables, to("vethendpoint", "10.213.0.2", 5432)) {
		t.Error("a Mode none consumer did not reach its bound endpoint")
	}
	if evaluate(t, tables, to("vethendpoint", "10.213.0.2", 22)) {
		t.Error("a Mode none consumer reached an unbound port")
	}
	if evaluate(t, tables, to("vethunbound", "10.213.0.4", 5432)) {
		t.Error("a Mode none consumer reached a Service it is not bound to")
	}
	// The remote endpoint is reached out of the consumer's own veth.
	out := func(dst string, port uint16) packet {
		return packet{hook: "input", iif: "vethconsumer", src: "10.213.0.3", dst: dst, proto: "tcp", port: port}
	}
	if !evaluate(t, tables, out("10.213.1.7", 5432)) {
		t.Error("a Mode none consumer did not reach its remote bound endpoint")
	}
	if evaluate(t, tables, out("10.213.1.7", 22)) {
		t.Error("a Mode none consumer reached an unbound remote port")
	}
	if evaluate(t, tables, out("10.213.1.8", 5432)) {
		t.Error("a Mode none consumer reached an address it is not bound to")
	}
}

// runtime.md §13: dropping an edge flushes its (source, target) conntrack
// pair, so an established connection breaks as well; unchanged edges stay.
func TestConntrackFlushesRemovedAccessEdges(t *testing.T) {
	oldFlush, oldApply := flushEdge, applyNetworkTables
	var flushed [][2]string
	flushEdge = func(source, target string) { flushed = append(flushed, [2]string{source, target}) }
	applyNetworkTables = func([]nftTable) error { return nil }
	t.Cleanup(func() { flushEdge, applyNetworkTables = oldFlush, oldApply })

	d := &containerdDriver{r: newRuntime(ProviderContainerd, t.TempDir(), uuid.NewString()),
		subnet: netip.MustParsePrefix("10.213.0.0/24"), gateway: netip.MustParseAddr("10.213.0.1"), dns: newDNSServer()}
	kept := &nodev1.SandboxLink{TargetId: uuid.NewString(), TargetAddress: "10.213.0.2",
		SourceId: uuid.NewString(), SourceAddress: "10.213.0.3", Ports: []uint32{5432}}
	removed := &nodev1.SandboxLink{TargetId: uuid.NewString(), TargetAddress: "10.213.0.4",
		SourceId: uuid.NewString(), SourceAddress: "10.213.0.5", Ports: []uint32{8080}}
	// The render needs netlink; the recorded set is what this asserts.
	_ = d.setLinks(t.Context(), []*nodev1.SandboxLink{kept, removed})
	flushed = nil
	_ = d.setLinks(t.Context(), []*nodev1.SandboxLink{kept})
	want := [][2]string{{"10.213.0.5", "10.213.0.4"}}
	if !slices.Equal(flushed, want) {
		t.Fatalf("flushed pairs = %v, want %v", flushed, want)
	}
}

// #8: removedLinks diffs by the same fields proto.Equal compares, in O(E),
// and treats a changed address or port as a removed edge.
func TestRemovedLinks(t *testing.T) {
	base := func() *nodev1.SandboxLink {
		return &nodev1.SandboxLink{TargetId: "target-id", TargetAddress: "10.213.0.2",
			SourceId: "source-id", SourceAddress: "10.213.0.3", Ports: []uint32{5432, 8080}}
	}
	kept := base()
	sourceMoved := base()
	sourceMoved.SourceAddress = "10.213.0.4"
	targetMoved := base()
	targetMoved.TargetAddress = "10.213.0.5"
	portAdded := base()
	portAdded.Ports = []uint32{5432, 8080, 9090}
	portRemoved := base()
	portRemoved.Ports = []uint32{5432}
	portsReordered := base()
	portsReordered.Ports = []uint32{8080, 5432}
	nilPorts := base()
	nilPorts.Ports = nil
	emptyPorts := base()
	emptyPorts.Ports = []uint32{}
	old := []*nodev1.SandboxLink{kept, sourceMoved, targetMoved, portAdded, portRemoved, portsReordered, nilPorts}
	// A fresh pointer with the same fields is kept; nil and empty Ports are
	// the same to proto.Equal.
	current := []*nodev1.SandboxLink{base(), base(), base(), base(), base(), base(), emptyPorts}
	got := removedLinks(old, current)
	want := []*nodev1.SandboxLink{sourceMoved, targetMoved, portAdded, portRemoved, portsReordered}
	if !slices.Equal(got, want) {
		t.Fatalf("removedLinks = %v, want %v", got, want)
	}
}

// runtime.md §13: setLinks renders the new tables before flushing a removed
// edge, so a consumer SYN that raced under the old rules is flushed and the
// new table no longer accepts the pair.
func TestConntrackFlushFollowsTheRender(t *testing.T) {
	oldFlush, oldApply := flushEdge, applyNetworkTables
	t.Cleanup(func() { flushEdge, applyNetworkTables = oldFlush, oldApply })
	var order []string
	flushEdge = func(string, string) { order = append(order, "flush") }
	applyNetworkTables = func([]nftTable) error { order = append(order, "render"); return nil }

	d := &containerdDriver{r: newRuntime(ProviderContainerd, t.TempDir(), uuid.NewString()),
		subnet: netip.MustParsePrefix("10.213.0.0/24"), gateway: netip.MustParseAddr("10.213.0.1"), dns: newDNSServer()}
	kept := &nodev1.SandboxLink{TargetId: uuid.NewString(), TargetAddress: "10.213.0.2",
		SourceId: uuid.NewString(), SourceAddress: "10.213.0.3", Ports: []uint32{5432}}
	removed := &nodev1.SandboxLink{TargetId: uuid.NewString(), TargetAddress: "10.213.0.4",
		SourceId: uuid.NewString(), SourceAddress: "10.213.0.5", Ports: []uint32{8080}}
	if err := d.setLinks(t.Context(), []*nodev1.SandboxLink{kept, removed}); err != nil {
		t.Fatal(err)
	}
	order = nil
	if err := d.setLinks(t.Context(), []*nodev1.SandboxLink{kept}); err != nil {
		t.Fatal(err)
	}
	if want := []string{"render", "flush"}; !slices.Equal(order, want) {
		t.Fatalf("setLinks ran %v, want %v", order, want)
	}
}

// runtime.md §13: every Sandbox may reach the bridge gateway's UDP/TCP 53
// even under Mode none, after the Access Edge accepts and before its Egress
// Policy; external DNS stays blocked.
func TestRenderNetworkAllowsTheGatewayDNS(t *testing.T) {
	none, err := resolveEgressPolicy(nil, nil, egressMode{name: nodeproto.EgressNone})
	if err != nil {
		t.Fatal(err)
	}
	subnet, gateway, err := sandboxGateway("10.213.0.0/24")
	if err != nil {
		t.Fatal(err)
	}
	sb := uuid.New()
	tables := renderNetwork(networkState{
		subnet:  subnet,
		gateway: gateway,
		sandboxes: map[uuid.UUID]sandboxNetwork{
			sb: {HostVeth: "vethnone", Address: "10.213.0.3", Policy: none},
		},
	})
	query := func(proto, dst string, port uint16) packet {
		return packet{hook: "input", iif: "vethnone", src: "10.213.0.3", dst: dst, proto: proto, port: port}
	}
	for _, proto := range []string{"udp", "tcp"} {
		if !evaluate(t, tables, query(proto, gateway.String(), 53)) {
			t.Errorf("%s to the gateway:53 was dropped under Mode none", proto)
		}
	}
	if evaluate(t, tables, query("udp", gateway.String(), 54)) {
		t.Error("a non-DNS port on the gateway was accepted")
	}
	if evaluate(t, tables, query("udp", "8.8.8.8", 53)) {
		t.Error("external UDP DNS was accepted under Mode none")
	}
	if evaluate(t, tables, query("tcp", "8.8.8.8", 53)) {
		t.Error("external TCP DNS was accepted under Mode none")
	}
}
