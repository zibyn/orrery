package agent

import (
	"errors"
	"testing"
)

// runtime.md §2: the Sandbox's resolv.conf puts the owner zone first in
// search and the bridge gateway first in nameserver, then the host's
// upstreams; loopback nameservers are dropped because the Sandbox's loopback
// is not the host's.
func TestSandboxResolvConf(t *testing.T) {
	const gateway = "10.213.0.1"
	const zone = "00112233445566778899aabbccddeeff.orrery"
	for _, tt := range []struct{ name, host, gateway, zone, want string }{
		{
			name:    "zone first, gateway first, host search and upstreams kept",
			host:    "nameserver 223.5.5.5\nsearch corp.example\nnameserver 114.114.114.114\n",
			gateway: gateway, zone: zone,
			want: "search " + zone + " corp.example\nnameserver " + gateway +
				"\nnameserver 223.5.5.5\nnameserver 114.114.114.114\n",
		},
		{
			name:    "loopback dropped, options kept",
			host:    "# stub\nnameserver 127.0.0.53\nnameserver ::1\nnameserver 10.0.0.2\noptions edns0 trust-ad\n",
			gateway: gateway, zone: zone,
			want: "search " + zone + "\nnameserver " + gateway +
				"\n# stub\nnameserver 10.0.0.2\noptions edns0 trust-ad\n",
		},
		{
			name:    "only loopback",
			host:    "nameserver 127.0.0.1",
			gateway: gateway, zone: zone,
			want: "search " + zone + "\nnameserver " + gateway + "\n",
		},
		{
			name: "a Local Sandbox keeps today's file",
			host: "nameserver 127.0.0.1\nnameserver 10.0.0.2\n",
			want: "nameserver 10.0.0.2\n",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := sandboxResolvConf(tt.host, tt.gateway, tt.zone); got != tt.want {
				t.Fatalf("sandboxResolvConf(%q, %q, %q) = %q, want %q", tt.host, tt.gateway, tt.zone, got, tt.want)
			}
		})
	}
}

// #252: the sandbox_links negative probe counts only a dial that timed out
// as dropped; a connect, a refusal or a failed exec says nothing.
func TestProbeDialDropped(t *testing.T) {
	for _, tt := range []struct {
		name   string
		code   int
		stderr string
		err    error
		want   bool
	}{
		{"connected", 0, "", nil, false},
		{"timed out", 1, "dial tcp 10.213.0.3:7: i/o timeout", nil, true},
		{"refused", 1, "dial tcp 10.213.0.3:7: connect: connection refused", nil, false},
		{"exec failed", 0, "", errors.New("create probe exec"), false},
	} {
		if got := probeDialDropped(tt.code, tt.stderr, tt.err); got != tt.want {
			t.Errorf("%s: probeDialDropped = %v, want %v", tt.name, got, tt.want)
		}
	}
}
