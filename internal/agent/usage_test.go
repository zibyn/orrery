package agent

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	nodev1 "github.com/zibyn/orrery/gen/node/v1"
)

func TestParseGPUUsage(t *testing.T) {
	out := `GPU-0f1e2d3c-aaaa-bbbb-cccc-000000000001, 17, 1024, 81920
GPU-0f1e2d3c-aaaa-bbbb-cccc-000000000002, [N/A], 0, 40960
not-a-gpu, 5, 1, 2
`
	got := parseGPUUsage(out)
	if len(got) != 2 {
		t.Fatalf("parseGPUUsage returned %d cards, want 2: %+v", len(got), got)
	}
	first := got["GPU-0f1e2d3c-aaaa-bbbb-cccc-000000000001"]
	// nvidia-smi --format=csv,nounits reports MiB; the protocol exposes bytes.
	if first == nil || first.GetUtilizationPercent() != 17 || first.GetMemoryUsedBytes() != 1024 << 20 || first.GetMemoryTotalBytes() != 81920 << 20 {
		t.Fatalf("first card = %+v", first)
	}
	second := got["GPU-0f1e2d3c-aaaa-bbbb-cccc-000000000002"]
	if second == nil || second.UtilizationPercent != nil || second.GetMemoryUsedBytes() != 0 || second.GetMemoryTotalBytes() != 40960 << 20 {
		t.Fatalf("second card = %+v, want utilization unknown and memory reported", second)
	}
}

func TestCPUStatUsageUsec(t *testing.T) {
	for _, tc := range []struct {
		stat string
		want uint64
		ok   bool
	}{
		{"usage_usec 2000000\nuser_usec 1000000\n", 2000000, true},
		{"user_usec 1000000\n", 0, false},
		{"usage_usec not-a-number\n", 0, false},
		{"", 0, false},
	} {
		got, ok := cpuStatUsageUsec(tc.stat)
		if ok != tc.ok || got != tc.want {
			t.Fatalf("cpuStatUsageUsec(%q) = %d, %v; want %d, %v", tc.stat, got, ok, tc.want, tc.ok)
		}
	}
}

func TestCPUUsageCores(t *testing.T) {
	// Two seconds of CPU time over four seconds of wall time is half a core.
	if got, ok := cpuUsageCores(1_000_000, 3_000_000, 4*time.Second); !ok || got != 0.5 {
		t.Fatalf("cpuUsageCores = %v, %v; want 0.5", got, ok)
	}
	// A real counter can start at zero; only a backwards counter or no
	// elapsed time is unknown.
	if got, ok := cpuUsageCores(0, 1_000_000, time.Second); !ok || got != 1 {
		t.Fatalf("cpuUsageCores from zero = %v, %v; want 1", got, ok)
	}
	for _, tc := range []struct {
		prev, cur uint64
		elapsed   time.Duration
	}{
		{2_000_000, 1_000_000, time.Second},
		{1_000_000, 2_000_000, 0},
	} {
		if got, ok := cpuUsageCores(tc.prev, tc.cur, tc.elapsed); ok || got != 0 {
			t.Fatalf("cpuUsageCores(%d, %d, %v) = %v, %v; want unknown", tc.prev, tc.cur, tc.elapsed, got, ok)
		}
	}
}

// cgroupFile writes one cgroup v2 file for a containerd Sandbox.
func cgroupFile(t *testing.T, root string, id uuid.UUID, name, content string) {
	t.Helper()
	dir := filepath.Join(root, containerdNamespace, containerName(id))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestUsageSamplerRound(t *testing.T) {
	cgroupRoot := t.TempDir()
	dataRoot := t.TempDir()
	id := uuid.New()
	gpuID := uuid.New()
	cgroupFile(t, cgroupRoot, id, "cpu.stat", "usage_usec 1000000\n")
	cgroupFile(t, cgroupRoot, id, "memory.current", "123456\n")
	cgroupFile(t, cgroupRoot, id, "memory.max", "max\n")
	dir := sandboxPath(dataRoot, id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := writeSandboxGPUs(dir, []string{"GPU-aaa"}); err != nil {
		t.Fatal(err)
	}

	rt := newRuntime(ProviderContainerd, dataRoot, "node-"+gpuID.String())
	rt.managed[id.String()] = 1
	// A Sandbox directory the Runtime does not run must not be traversed.
	other := uuid.New()
	cgroupFile(t, cgroupRoot, other, "cpu.stat", "usage_usec 9\n")

	sampler := newUsageSampler()
	sampler.cgroupRoot = cgroupRoot
	gpuCalls := 0
	sampler.gpuUsage = func(context.Context) map[string]*nodev1.SandboxGPUUsage {
		gpuCalls++
		return map[string]*nodev1.SandboxGPUUsage{
			"GPU-aaa": {Uuid: "GPU-aaa", UtilizationPercent: proto.Float64(33), MemoryUsedBytes: proto.Uint64(2048), MemoryTotalBytes: proto.Uint64(81920)},
		}
	}
	var sent []*nodev1.AgentMessage
	send := func(msg *nodev1.AgentMessage) { sent = append(sent, msg) }

	sampler.round(context.Background(), rt, send)
	if gpuCalls != 1 {
		t.Fatalf("nvidia-smi batches = %d, want one per round", gpuCalls)
	}
	if len(sent) != 1 || sent[0].GetSandboxUsage() == nil {
		t.Fatalf("sent = %+v, want one SandboxUsage message", sent)
	}
	samples := sent[0].GetSandboxUsage().GetSamples()
	if len(samples) != 1 || samples[0].SandboxId != id.String() || samples[0].Generation != 1 {
		t.Fatalf("samples = %+v, want only the managed Sandbox", samples)
	}
	sample := samples[0]
	if sample.CpuCores != nil {
		t.Fatalf("first sample cpu_cores = %v, want unknown", sample.CpuCores)
	}
	if sample.GetMemoryBytes() != 123456 {
		t.Fatalf("memory_bytes = %d, want 123456", sample.GetMemoryBytes())
	}
	if sample.MemoryLimitBytes != nil {
		t.Fatalf("memory_max = max: limit = %v, want unknown", sample.MemoryLimitBytes)
	}
	if sample.DiskBytes != nil {
		t.Fatalf("disk_bytes = %v, want unknown without a finite project", sample.DiskBytes)
	}
	if len(sample.Gpus) != 1 || sample.Gpus[0].Uuid != "GPU-aaa" || sample.Gpus[0].GetUtilizationPercent() != 33 {
		t.Fatalf("gpus = %+v, want the allocated card", sample.Gpus)
	}
	if _, err := time.Parse(time.RFC3339Nano, sample.SampledAt); err != nil {
		t.Fatalf("sampled_at = %q: %v", sample.SampledAt, err)
	}

	// The next round turns the CPU-time difference into a rate.
	cgroupFile(t, cgroupRoot, id, "cpu.stat", "usage_usec 2000000\n")
	time.Sleep(20 * time.Millisecond)
	sent = nil
	sampler.round(context.Background(), rt, send)
	if len(sent) != 1 {
		t.Fatalf("second round sent %d messages", len(sent))
	}
	if cores := sent[0].GetSandboxUsage().GetSamples()[0].CpuCores; cores == nil || *cores <= 0 {
		t.Fatalf("second sample cpu_cores = %v, want a positive rate", cores)
	}
}

// A Local Sandbox whose slice cannot be found has no cgroup. Sampling must not
// fall back to a relative path and read whatever happens to sit in the
// process working directory.
func TestUsageSamplerSkipsMissingSliceDir(t *testing.T) {
	cwd := t.TempDir()
	if err := os.WriteFile(filepath.Join(cwd, "cpu.stat"), []byte("usage_usec 1000000\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(cwd)

	id := uuid.New()
	rt := newRuntime(ProviderLocal, t.TempDir(), "node")
	rt.managed[id.String()] = 1
	sampler := newUsageSampler()
	sampler.cgroupRoot = t.TempDir() // contains no slice for this Sandbox
	sampler.gpuUsage = func(context.Context) map[string]*nodev1.SandboxGPUUsage { return nil }
	var sent []*nodev1.AgentMessage
	sampler.round(context.Background(), rt, func(msg *nodev1.AgentMessage) { sent = append(sent, msg) })
	if len(sent) != 0 {
		t.Fatalf("sent = %+v, want no sample when the slice directory is missing", sent)
	}
}

func TestUsageSamplerSkipsUnreadableCgroup(t *testing.T) {
	cgroupRoot := t.TempDir()
	dataRoot := t.TempDir()
	id := uuid.New()
	// The Sandbox is managed but has no cgroup yet: it is starting, so there is
	// nothing reliable to attribute.
	rt := newRuntime(ProviderContainerd, dataRoot, "node")
	rt.managed[id.String()] = 1
	sampler := newUsageSampler()
	sampler.cgroupRoot = cgroupRoot
	sampler.gpuUsage = func(context.Context) map[string]*nodev1.SandboxGPUUsage { return nil }
	var sent []*nodev1.AgentMessage
	sampler.round(context.Background(), rt, func(msg *nodev1.AgentMessage) { sent = append(sent, msg) })
	if len(sent) != 0 {
		t.Fatalf("sent = %+v, want no sample for an unreadable cgroup", sent)
	}
}

// A new generation is a new cgroup counter. The first sample after a restart
// must not compute a rate from the previous generation's counter.
func TestUsageSamplerResetsCPUOnGenerationChange(t *testing.T) {
	cgroupRoot := t.TempDir()
	dataRoot := t.TempDir()
	id := uuid.New()
	cgroupFile(t, cgroupRoot, id, "cpu.stat", "usage_usec 1000000\n")
	rt := newRuntime(ProviderContainerd, dataRoot, "node")
	rt.managed[id.String()] = 1
	sampler := newUsageSampler()
	sampler.cgroupRoot = cgroupRoot
	sampler.gpuUsage = func(context.Context) map[string]*nodev1.SandboxGPUUsage { return nil }
	var sent []*nodev1.AgentMessage

	sampler.round(context.Background(), rt, func(msg *nodev1.AgentMessage) { sent = append(sent, msg) })
	if len(sent) != 1 {
		t.Fatalf("first round sent %d messages", len(sent))
	}

	// The counter is larger than the previous generation's, but it belongs to
	// a different run, so no rate may be derived across the change.
	cgroupFile(t, cgroupRoot, id, "cpu.stat", "usage_usec 9000000\n")
	rt.managed[id.String()] = 2
	time.Sleep(20 * time.Millisecond)
	sent = nil
	sampler.round(context.Background(), rt, func(msg *nodev1.AgentMessage) { sent = append(sent, msg) })
	if len(sent) != 1 {
		t.Fatalf("second round sent %d messages", len(sent))
	}
	if cores := sent[0].GetSandboxUsage().GetSamples()[0].CpuCores; cores != nil {
		t.Fatalf("first sample of generation 2 cpu_cores = %v, want unknown", *cores)
	}

	// Within the new generation the difference is meaningful again.
	cgroupFile(t, cgroupRoot, id, "cpu.stat", "usage_usec 11000000\n")
	time.Sleep(20 * time.Millisecond)
	sent = nil
	sampler.round(context.Background(), rt, func(msg *nodev1.AgentMessage) { sent = append(sent, msg) })
	if len(sent) != 1 {
		t.Fatalf("third round sent %d messages", len(sent))
	}
	if cores := sent[0].GetSandboxUsage().GetSamples()[0].CpuCores; cores == nil || *cores <= 0 {
		t.Fatalf("second sample of generation 2 cpu_cores = %v, want a positive rate", cores)
	}
}

// A BuildKit endpoint that is remote or cannot be inspected has no local root
// filesystem. It must not become an unavailable region that admission reads as
// node-wide pressure.
func TestStoragePathsSkipsUnresolvedBuildkit(t *testing.T) {
	for _, addr := range []string{
		"tcp://127.0.0.1:9",
		"unix://" + filepath.Join(t.TempDir(), "missing.sock"),
	} {
		rt := newRuntime(ProviderLocal, t.TempDir(), "node")
		rt.buildkit = addr
		for _, path := range rt.storagePaths(context.Background()) {
			if path.area == "buildkit" {
				t.Fatalf("buildkit endpoint %q produced storage path %+v, want none", addr, path)
			}
		}
	}
}
