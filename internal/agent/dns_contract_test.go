package agent

import (
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// The DNS TTL in code must match defaults.md.
func TestDNSTTLMatchesDefaults(t *testing.T) {
	raw, err := os.ReadFile("../../docs/spec/defaults.md")
	if err != nil {
		t.Fatal(err)
	}
	var value string
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "|") {
			continue
		}
		cells := strings.Split(line, "|")
		if len(cells) >= 4 && strings.TrimSpace(cells[1]) == "DNS TTL" {
			value = strings.TrimSpace(cells[2])
			break
		}
	}
	if value == "" {
		t.Fatal("defaults.md has no DNS TTL row")
	}
	match := regexp.MustCompile(`^(\d+)\s*秒$`).FindStringSubmatch(value)
	if match == nil {
		t.Fatalf("defaults.md DNS TTL default = %q, want N 秒", value)
	}
	n, err := strconv.Atoi(match[1])
	if err != nil {
		t.Fatal(err)
	}
	if n != dnsTTL {
		t.Fatalf("dnsTTL = %d, defaults.md says %s", dnsTTL, value)
	}
}

// runtime.md §13 documents the reserved self-check probe name.
func TestDNSProbeNameInRuntimeSpec(t *testing.T) {
	raw, err := os.ReadFile("../../docs/spec/runtime.md")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "`"+dnsProbeName+"`") {
		t.Fatalf("runtime.md does not document dnsProbeName %q as a code literal", dnsProbeName)
	}
}
