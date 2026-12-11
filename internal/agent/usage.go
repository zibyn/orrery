package agent

import (
	"context"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	nodev1 "github.com/zibyn/orrery/gen/node/v1"
)

// usageSampleTimeout bounds one round. A slow nvidia-smi or cgroup read skips
// the round instead of delaying the next heartbeat (ticket 04).
const usageSampleTimeout = 5 * time.Second

// usageSampler turns cgroup counters into per-Sandbox usage. It keeps only the
// previous CPU counter: CPU cores are a rate between two samples, so the first
// round after a (re)connect reports CPU as unknown.
type usageSampler struct {
	cgroupRoot string
	gpuUsage   func(context.Context) map[string]*nodev1.SandboxGPUUsage
	prev       map[cpuKey]cpuSample
}

// cpuKey scopes the previous counter to one run. A restart resets the cgroup
// counter, so a new generation starts with no previous sample.
type cpuKey struct {
	id         string
	generation int64
}

type cpuSample struct {
	usec uint64
	at   time.Time
}

func newUsageSampler() *usageSampler {
	return &usageSampler{
		cgroupRoot: "/sys/fs/cgroup",
		gpuUsage:   sampleGPUUsage,
		prev:       map[cpuKey]cpuSample{},
	}
}

// loop samples in the background on the heartbeat cadence. The Control stream
// owns the send channel, so a round never blocks the heartbeat.
func (u *usageSampler) loop(ctx context.Context, rt *Runtime, send func(*nodev1.AgentMessage)) {
	u.round(ctx, rt, send)
	ticker := time.NewTicker(HeartbeatInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			u.round(ctx, rt, send)
		}
	}
}

func (u *usageSampler) round(parent context.Context, rt *Runtime, send func(*nodev1.AgentMessage)) {
	ctx, cancel := context.WithTimeout(parent, usageSampleTimeout)
	defer cancel()
	now := time.Now().UTC()
	// One nvidia-smi invocation per Node per round; cards are then attributed
	// to Sandboxes by their allocated UUID.
	gpus := u.gpuUsage(ctx)
	managed := rt.managedSnapshot()
	samples := make([]*nodev1.SandboxUsageSample, 0, len(managed))
	for idString, generation := range managed {
		id, err := uuid.Parse(idString)
		if err != nil {
			continue
		}
		if sample := u.sample(rt, id, generation, now, gpus); sample != nil {
			samples = append(samples, sample)
		}
	}
	for key := range u.prev {
		generation, ok := managed[key.id]
		if !ok || generation != key.generation {
			delete(u.prev, key)
		}
	}
	if len(samples) == 0 {
		return
	}
	send(&nodev1.AgentMessage{Message: &nodev1.AgentMessage_SandboxUsage{
		SandboxUsage: &nodev1.SandboxUsage{Samples: samples},
	}})
}

// sample reads one Sandbox's cgroup and keeps only what it can attribute.
// A missing cgroup means the instance is still starting; there is no sample.
func (u *usageSampler) sample(rt *Runtime, id uuid.UUID, generation int64, now time.Time, gpus map[string]*nodev1.SandboxGPUUsage) *nodev1.SandboxUsageSample {
	dir := u.cgroupPath(rt, id)
	if dir == "" {
		return nil
	}
	raw, err := os.ReadFile(filepath.Join(dir, "cpu.stat"))
	if err != nil {
		return nil
	}
	usec, ok := cpuStatUsageUsec(string(raw))
	if !ok {
		return nil
	}
	sample := &nodev1.SandboxUsageSample{
		SandboxId:  id.String(),
		Generation: generation,
		SampledAt:  now.Format(time.RFC3339Nano),
	}
	key := cpuKey{id: id.String(), generation: generation}
	if previous, ok := u.prev[key]; ok {
		if cores, ok := cpuUsageCores(previous.usec, usec, now.Sub(previous.at)); ok {
			sample.CpuCores = &cores
		}
	}
	u.prev[key] = cpuSample{usec: usec, at: now}

	if raw, err := os.ReadFile(filepath.Join(dir, "memory.current")); err == nil {
		if used, err := strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 64); err == nil {
			sample.MemoryBytes = &used
		}
	}
	// "max" is unlimited: a limit, not an unknown value, but there is no
	// number to report.
	if raw, err := os.ReadFile(filepath.Join(dir, "memory.max")); err == nil {
		if text := strings.TrimSpace(string(raw)); text != "max" {
			if limit, err := strconv.ParseUint(text, 10, 64); err == nil {
				sample.MemoryLimitBytes = &limit
			}
		}
	}
	// Disk is the kernel project meter that enforces the limit, not an
	// Allocation or the whole node disk. An unlimited or unverifiable Sandbox
	// has no reliable reading, so the field stays absent.
	if used, err := rt.ProjectUsage(id); err == nil {
		if used <= math.MaxInt64 {
			disk := int64(used)
			sample.DiskBytes = &disk
		}
	}

	for _, gpu := range readSandboxGPUs(sandboxPath(rt.dataRoot, id)) {
		if observed := gpus[gpu]; observed != nil {
			sample.Gpus = append(sample.Gpus, observed)
		} else {
			// Allocated but absent from the batch: keep the UUID so the caller
			// can see which card could not be sampled.
			sample.Gpus = append(sample.Gpus, &nodev1.SandboxGPUUsage{Uuid: gpu})
		}
	}
	return sample
}

// cgroupPath is the host cgroup v2 directory of a running Sandbox. containerd
// names it after the namespace and container; a Local Sandbox is a systemd
// slice.
func (u *usageSampler) cgroupPath(rt *Runtime, id uuid.UUID) string {
	if rt.provider == ProviderLocal {
		return findSliceDir(u.cgroupRoot, localSliceName(id))
	}
	return filepath.Join(u.cgroupRoot, containerdNamespace, containerName(id))
}

// cpuStatUsageUsec reads cgroup v2 cpu.stat's cumulative usage counter.
func cpuStatUsageUsec(stat string) (uint64, bool) {
	for _, line := range strings.Split(stat, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[0] == "usage_usec" {
			usec, err := strconv.ParseUint(fields[1], 10, 64)
			return usec, err == nil
		}
	}
	return 0, false
}

// cpuUsageCores is the average cores between two cumulative counters. The
// caller only invokes it when a previous sample exists; a counter that went
// backwards (a restarted cgroup) and zero elapsed time are unknown, never
// zero.
func cpuUsageCores(previousUsec, currentUsec uint64, elapsed time.Duration) (float64, bool) {
	if currentUsec < previousUsec || elapsed <= 0 {
		return 0, false
	}
	return float64(currentUsec-previousUsec) / 1e6 / elapsed.Seconds(), true
}

// sampleGPUUsage batches every card into one nvidia-smi call. A Node without
// the tool or a failed call reports no cards; GPU fields stay unknown.
func sampleGPUUsage(ctx context.Context) map[string]*nodev1.SandboxGPUUsage {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "nvidia-smi",
		"--query-gpu=uuid,utilization.gpu,memory.used,memory.total",
		"--format=csv,noheader,nounits").Output()
	if err != nil {
		return nil
	}
	return parseGPUUsage(string(out))
}

// parseGPUUsage reads nvidia-smi's "uuid, utilization, used, total" lines.
// Only whole cards (GPU-*) are allocatable, and a "[N/A]" field stays unknown.
// nounits reports memory in MiB; the protocol exposes bytes.
func parseGPUUsage(out string) map[string]*nodev1.SandboxGPUUsage {
	cards := map[string]*nodev1.SandboxGPUUsage{}
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Split(line, ",")
		if len(fields) != 4 {
			continue
		}
		id := strings.TrimSpace(fields[0])
		if !strings.HasPrefix(id, "GPU-") {
			continue
		}
		card := &nodev1.SandboxGPUUsage{Uuid: id}
		if value, err := strconv.ParseFloat(strings.TrimSpace(fields[1]), 64); err == nil {
			card.UtilizationPercent = &value
		}
		if value, err := strconv.ParseUint(strings.TrimSpace(fields[2]), 10, 64); err == nil {
			value <<= 20
			card.MemoryUsedBytes = &value
		}
		if value, err := strconv.ParseUint(strings.TrimSpace(fields[3]), 10, 64); err == nil {
			value <<= 20
			card.MemoryTotalBytes = &value
		}
		cards[id] = card
	}
	return cards
}
