package api

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/zibyn/orrery/internal/nodeproto"
	"github.com/zibyn/orrery/internal/store"
)

func TestValidateBuildDockerfile(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	tests := []struct {
		name     string
		docker   string
		contexts map[string]bool
		hasBase  bool
		ok       bool
	}{
		{"base context", "FROM base\nRUN true\n", nil, true, true},
		{"base without field", "FROM base\n", nil, false, false},
		{"named context", "FROM ctx\nCOPY --from=ctx /x /x\n", map[string]bool{"ctx": true}, false, true},
		{"stage alias", "FROM base AS build\nRUN true\nFROM build\n", nil, true, true},
		{"numeric stage", "FROM base AS build\nFROM 0\n", nil, true, true},
		{"digest pinned", "FROM alpine@" + digest + "\n", nil, false, true},
		{"tag", "FROM alpine:3.22\n", nil, false, true},
		{"bad digest", "FROM alpine@sha256:short\n", nil, false, false},
		{"tag in copy from", "FROM base\nCOPY --from=alpine:3.22 /x /x\n", nil, true, true},
		{"context in mount from", "FROM base\nRUN --mount=type=bind,from=ctx,target=/c cat /c/x\n", map[string]bool{"ctx": true}, true, true},
		{"tag in mount from", "FROM base\nRUN --mount=type=bind,from=alpine:3.22,target=/c cat /c/x\n", nil, true, true},
		{"unresolved arg", "FROM ${BASE}\n", nil, true, false},
		{"scratch", "FROM scratch\n", nil, false, true},
		{"continuation", "FROM \\\n  base\nRUN true\n", nil, true, true},
		{"comment", "# comment\nFROM base\n", nil, true, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := validateBuildDockerfile(tc.docker, tc.contexts, tc.hasBase)
			if tc.ok && err != nil {
				t.Fatalf("validateBuildDockerfile = %v, want nil", err)
			}
			if !tc.ok && err == nil {
				t.Fatal("validateBuildDockerfile = nil, want an error")
			}
		})
	}
}

func TestBuildCauseMapping(t *testing.T) {
	for cause, want := range map[string]string{
		"admission_timeout": "timed_out",
		"unsatisfiable":     "build_failed",
		"node_lost":         "node_lost",
		"":                  "build_failed",
	} {
		sb := store.Sandbox{State: string(SandboxFailed)}
		if cause != "" {
			sb.Cause = &cause
		}
		if got := versionCauseForSandbox(sb); got != want {
			t.Errorf("versionCauseForSandbox(%q) = %q, want %q", cause, got, want)
		}
	}
	for cause, want := range map[string]ExecCause{
		"timed_out": ExecTimedOut, "build_interrupted": ExecRuntimeLost,
		"node_lost": ExecNodeLost, "build_failed": ExecExited, "": ExecExited,
	} {
		if got := execCauseForVersionCause(cause); got != want {
			t.Errorf("execCauseForVersionCause(%q) = %q, want %q", cause, got, want)
		}
	}
	if got := buildFailureCause("nonsense"); got != "build_failed" {
		t.Errorf("buildFailureCause(nonsense) = %q", got)
	}
}

func TestBuildExpired(t *testing.T) {
	now := time.Now()
	started := pgtype.Timestamptz{Time: now.Add(-2 * time.Hour), Valid: true}
	row := store.ListBuildRunsRow{
		ExecAcceptedAt:     started,
		ExecTimeoutSeconds: i32p(3600),
	}
	if !buildExpired(row, now) {
		t.Fatal("a build older than its timeout must be expired")
	}
	row.ExecTimeoutSeconds = i32p(3 * 3600)
	if buildExpired(row, now) {
		t.Fatal("a build younger than its timeout is not expired")
	}
	deadline := pgtype.Timestamptz{Time: now.Add(-time.Second), Valid: true}
	row.ExecDeadlineAt = deadline
	if !buildExpired(row, now) {
		t.Fatal("an explicit deadline in the past must expire")
	}
}

func TestValidBuildName(t *testing.T) {
	for _, name := range []string{"ctx", "assets", "a.b-c_d", "A1"} {
		if !validBuildName(name) {
			t.Errorf("validBuildName(%q) = false", name)
		}
	}
	for _, name := range []string{"", "base", "a/b", "../x", "a b", "-x", strings.Repeat("x", 65)} {
		if validBuildName(name) {
			t.Errorf("validBuildName(%q) = true", name)
		}
	}
}

func TestAdmissionExhaustedRequiresBuildCapability(t *testing.T) {
	now := time.Now()
	node := readyNode(t, now)
	node.Hardware = []byte(`{"cpu_cores":8,"memory_bytes":34359738368,"disk_free":1000,"disk_total":1000}`)
	build := store.Sandbox{Kind: string(SandboxKindBuild), Cpu: 4, Memory: 8 << 30}
	if !admissionExhausted([]store.Node{node}, nil, build, nil, false) {
		t.Fatal("a Node without the build capability must make the build unsatisfiable")
	}
	// A Node that has not reported capabilities is not proof either way.
	unknown := node
	unknown.Capabilities = nil
	if admissionExhausted([]store.Node{unknown}, nil, build, nil, false) {
		t.Fatal("an unreported capability must keep the build queued")
	}
	// Enforced and large enough: the build is feasible.
	var report nodeproto.CapabilityReport
	if err := json.Unmarshal(capabilityReport(t, false), &report); err != nil {
		t.Fatal(err)
	}
	report.Entries = append(report.Entries, nodeproto.CapabilityEntry{
		Name: nodeproto.CapSnapshotBuild, Value: nodeproto.ValueEnforced,
	})
	capable := node
	capable.Capabilities, _ = json.Marshal(report)
	if admissionExhausted([]store.Node{capable}, nil, build, nil, false) {
		t.Fatal("a capable Node with room must not be exhausted")
	}
	if !admissionExhausted(nil, nil, build, nil, false) {
		t.Fatal("no Nodes at all means the build can never be placed")
	}
}

func i32p(v int32) *int32 { return &v }

// Build provenance names each context by Volume and the Generation it read;
// only `contexts/<name>` mounts are contexts.
func TestBuildContextsProvenance(t *testing.T) {
	volume := uuid.MustParse("0198c7a2-0000-7000-8000-0000000000aa")
	generation := uuid.MustParse("0198c7a2-0000-7000-8000-0000000000b2")
	contexts := buildContexts([]store.ListSandboxVolumeMountsRow{
		{VolumeID: volume, Path: "contexts/ctx", GenerationID: &generation},
		{VolumeID: volume, Path: "/data", GenerationID: &generation},
	})
	raw, err := json.Marshal(buildProvenance{FromDigests: []string{}, Contexts: contexts})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"from_digests":[],"contexts":[{"name":"ctx","volume_id":"0198c7a2-0000-7000-8000-0000000000aa",` +
		`"generation_id":"0198c7a2-0000-7000-8000-0000000000b2"}]}`
	if string(raw) != want {
		t.Fatalf("build provenance = %s, want %s", raw, want)
	}
}
