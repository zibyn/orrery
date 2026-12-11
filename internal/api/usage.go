package api

import (
	"context"
	"net/http"
	"sync"
	"time"

	"github.com/google/uuid"

	nodev1 "github.com/zibyn/orrery/gen/node/v1"
	"github.com/zibyn/orrery/internal/store"
)

// sandboxUsageDTO is the stable REST shape of GET /sandboxes/{id}/usage
// (api.md §3). Every measurement is nullable: nil means unknown, and a
// consumer must never read it as zero. disk_bytes is the Sandbox's finite
// project meter, and stays nil when no reliable reading exists.
type sandboxUsageDTO struct {
	SampledAt        *string              `json:"sampled_at"`
	Freshness        string               `json:"freshness"`
	CPUcores         *float64             `json:"cpu_cores"`
	MemoryBytes      *uint64              `json:"memory_bytes"`
	MemoryLimitBytes *uint64              `json:"memory_limit_bytes"`
	GPUs             []sandboxGPUUsageDTO `json:"gpus"`
	DiskBytes        *int64               `json:"disk_bytes"`
	Unavailable      []string             `json:"unavailable"`
}

// sandboxGPUUsageDTO is one whole card allocated to the Sandbox. A nil field
// means the driver could not report it for this round.
type sandboxGPUUsageDTO struct {
	UUID               string   `json:"uuid"`
	UtilizationPercent *float64 `json:"utilization_percent"`
	MemoryUsedBytes    *uint64  `json:"memory_used_bytes"`
	MemoryTotalBytes   *uint64  `json:"memory_total_bytes"`
}

// usageSample is the Server-side copy of one attributed sample. The stream
// pointer fences writes and expiry: a sample is valid only while the Control
// stream that wrote it is the Node's current one. sampledAt is the Agent's
// clock and only ever displayed; receivedAt is the Server's clock and decides
// ordering and freshness, so a Node clock step cannot age or freeze a sample.
type usageSample struct {
	nodeID     uuid.UUID
	generation int64
	sampledAt  time.Time
	receivedAt time.Time
	cpu        *float64
	memory     *uint64
	memoryMax  *uint64
	gpus       []gpuUsage
	disk       *int64
}

type gpuUsage struct {
	uuid        string
	utilization *float64
	used        *uint64
	total       *uint64
}

// usageTracker is the in-memory "latest sample" state. There is no history:
// the Control stream writes it, the two read endpoints consume it, and a
// dropped stream invalidates it (ticket 04).
type usageTracker struct {
	mu      sync.Mutex
	streams map[uuid.UUID]*agentConn
	samples map[uuid.UUID]usageSample
}

// beginStream makes conn the Node's current sample writer and drops samples
// an earlier stream left behind.
func (u *usageTracker) beginStream(nodeID uuid.UUID, conn *agentConn) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.streams == nil {
		u.streams = map[uuid.UUID]*agentConn{}
		u.samples = map[uuid.UUID]usageSample{}
	}
	u.streams[nodeID] = conn
	u.dropNode(nodeID)
}

// endStream expires the samples conn wrote, unless a newer stream has already
// replaced it.
func (u *usageTracker) endStream(nodeID uuid.UUID, conn *agentConn) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.streams[nodeID] != conn {
		return
	}
	delete(u.streams, nodeID)
	u.dropNode(nodeID)
}

func (u *usageTracker) dropNode(nodeID uuid.UUID) {
	for id, sample := range u.samples {
		if sample.nodeID == nodeID {
			delete(u.samples, id)
		}
	}
}

// record accepts a sample only from the Node's current stream. A newer
// generation always wins; within one generation the most recently received
// sample wins, regardless of the Agent's timestamps.
func (u *usageTracker) record(nodeID uuid.UUID, conn *agentConn, id uuid.UUID, sample usageSample) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.streams[nodeID] != conn {
		return
	}
	sample.receivedAt = time.Now()
	if previous, ok := u.samples[id]; ok {
		if previous.generation > sample.generation ||
			(previous.generation == sample.generation && previous.receivedAt.After(sample.receivedAt)) {
			return
		}
	}
	sample.nodeID = nodeID
	if u.samples == nil {
		u.samples = map[uuid.UUID]usageSample{}
	}
	u.samples[id] = sample
}

func (u *usageTracker) lookup(id uuid.UUID) (usageSample, bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	sample, ok := u.samples[id]
	return sample, ok
}

// forget drops a Sandbox's sample when it stops or is deleted, so a
// long-lived Node stream does not retain one entry per gone Sandbox.
func (u *usageTracker) forget(id uuid.UUID) {
	u.mu.Lock()
	defer u.mu.Unlock()
	delete(u.samples, id)
}

// counts is the /metrics sample-health view: samples received inside the Node
// reachability window are fresh, older ones stale.
func (u *usageTracker) counts(now time.Time) (fresh, stale int) {
	u.mu.Lock()
	defer u.mu.Unlock()
	for _, sample := range u.samples {
		if now.Sub(sample.receivedAt) <= nodeUnreachableAfter {
			fresh++
		} else {
			stale++
		}
	}
	return fresh, stale
}

func (s *Server) handleGetSandboxUsage(w http.ResponseWriter, r *http.Request, p *principal) {
	id, ok := pathUUID(r, "id")
	if !ok {
		writeProblem(w, "invalid_request", "id must be a UUID")
		return
	}
	sb, ok := s.getOwnedSandbox(w, r.Context(), p, id)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, s.sandboxUsage(r.Context(), sb, time.Now()))
}

// sandboxUsage reads the latest sample only when it belongs to the Sandbox's
// current Node and generation and the sample stream is still alive. Anything
// else is unknown: a stopped, restarted, moved or unreachable instance never
// inherits an old value.
func (s *Server) sandboxUsage(ctx context.Context, sb store.Sandbox, now time.Time) sandboxUsageDTO {
	dto := sandboxUsageDTO{
		Freshness: "unavailable",
		GPUs:      []sandboxGPUUsageDTO{},
	}
	var sample usageSample
	attributed := false
	if SandboxState(sb.State) == SandboxReady && sb.NodeID != nil {
		if node, err := s.q.GetNode(ctx, *sb.NodeID); err == nil {
			connected := s.reconcile != nil && s.reconcile.hub.connected(node.ID)
			if nodeReachable(node, connected, now) {
				if got, ok := s.usage.lookup(sb.ID); ok &&
					got.nodeID == *sb.NodeID && got.generation == sb.Generation {
					sample, attributed = got, true
				}
			}
		}
	}
	if attributed {
		sampled := sample.sampledAt.UTC().Format(time.RFC3339Nano)
		dto.SampledAt = &sampled
		dto.Freshness = "stale"
		if now.Sub(sample.receivedAt) <= nodeUnreachableAfter {
			dto.Freshness = "fresh"
		}
	}

	// The same per-field rules fill a real sample and the no-sample list, so an
	// unknown field is never omitted (memory_limit) or invented (gpu on a
	// CPU-only Sandbox). A Sandbox without an Allocation has no GPU to miss.
	if attributed && sample.cpu != nil {
		dto.CPUcores = sample.cpu
	} else {
		dto.Unavailable = append(dto.Unavailable, "cpu")
	}
	if attributed && sample.memory != nil {
		dto.MemoryBytes = sample.memory
	} else {
		dto.Unavailable = append(dto.Unavailable, "memory")
	}
	if attributed && sample.memoryMax != nil {
		dto.MemoryLimitBytes = sample.memoryMax
	} else {
		dto.Unavailable = append(dto.Unavailable, "memory_limit")
	}
	if sb.GpuCount > 0 {
		if attributed && len(sample.gpus) > 0 {
			for _, gpu := range sample.gpus {
				dto.GPUs = append(dto.GPUs, sandboxGPUUsageDTO{
					UUID:               gpu.uuid,
					UtilizationPercent: gpu.utilization,
					MemoryUsedBytes:    gpu.used,
					MemoryTotalBytes:   gpu.total,
				})
			}
		} else {
			dto.Unavailable = append(dto.Unavailable, "gpu")
		}
	}
	if attributed && sample.disk != nil {
		dto.DiskBytes = sample.disk
	} else {
		dto.Unavailable = append(dto.Unavailable, "disk")
	}
	return dto
}

// usageSampleFromProto copies one wire sample. Every optional field stays nil
// when the Agent could not observe it, so the REST response reports unknown
// instead of zero.
func usageSampleFromProto(sample *nodev1.SandboxUsageSample, sampledAt time.Time) usageSample {
	out := usageSample{
		generation: sample.Generation,
		sampledAt:  sampledAt,
		cpu:        sample.CpuCores,
		memory:     sample.MemoryBytes,
		memoryMax:  sample.MemoryLimitBytes,
		disk:       sample.DiskBytes,
	}
	for _, gpu := range sample.Gpus {
		out.gpus = append(out.gpus, gpuUsage{
			uuid:        gpu.Uuid,
			utilization: gpu.UtilizationPercent,
			used:        gpu.MemoryUsedBytes,
			total:       gpu.MemoryTotalBytes,
		})
	}
	return out
}
