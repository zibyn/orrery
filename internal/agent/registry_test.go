package agent

import "testing"

func TestRegistryHost(t *testing.T) {
	cases := map[string]string{
		"library/alpine":               "docker.io",
		"docker.io/library/alpine":     "docker.io",
		"registry.example:5001/foo":    "registry.example:5001",
		"127.0.0.1:15000/x":            "127.0.0.1:15000",
		"localhost/x":                  "localhost",
		"localhost:5000/x":             "localhost:5000",
		"registry.example.com/foo/bar": "registry.example.com",
	}
	for ref, want := range cases {
		if got := registryHost(ref); got != want {
			t.Errorf("registryHost(%q) = %q, want %q", ref, got, want)
		}
	}
}
