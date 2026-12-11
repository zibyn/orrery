package api

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"reflect"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/encoding/protojson"

	nodev1 "github.com/zibyn/orrery/gen/node/v1"
	"github.com/zibyn/orrery/internal/nodeproto"

	"github.com/zibyn/orrery/internal/store"
)

// reportDiskHeartbeat sends observations through the authenticated Node protocol.
func reportDiskHeartbeat(t *testing.T, a *volumeAPI, raw string) string {
	return reportQuotaHeartbeat(t, a, raw, "local", nodeproto.Minor, nodev1.CapabilityValue_CAPABILITY_VALUE_UNSUPPORTED)
}

func reportQuotaHeartbeat(t *testing.T, a *volumeAPI, raw, provider string, minor uint32, quota nodev1.CapabilityValue) string {
	t.Helper()
	token, id, hash, err := NewNodeToken()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.pool.Exec(a.ctx, `INSERT INTO nodes (id, name, token_hash) VALUES ($1, $2, $3)`, id, "disk-"+id.String(), hash); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = a.s.pool.Exec(a.ctx, `DELETE FROM nodes WHERE id = $1`, id) })
	lis := bufconn.Listen(1 << 20)
	gs := grpc.NewServer()
	nodev1.RegisterNodeServer(gs, &nodeService{s: a.s})
	go gs.Serve(lis) //nolint:errcheck // test server
	t.Cleanup(gs.Stop)
	conn, err := grpc.NewClient("passthrough:///disk-test", grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() }) //nolint:errcheck // test
	ctx, cancel := context.WithCancel(a.ctx)
	t.Cleanup(cancel)
	ctx = metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token)
	stream, err := nodev1.NewNodeClient(conn).Control(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&nodev1.AgentMessage{Message: &nodev1.AgentMessage_Hello{Hello: &nodev1.Hello{NodeId: id.String(), ProtoMajor: nodeproto.Major, ProtoMinor: minor}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Recv(); err != nil {
		t.Fatal(err)
	}
	caps := &nodev1.Capabilities{RuntimeProvider: provider}
	caps.Entries = append(caps.Entries, &nodev1.CapabilityEntry{Name: nodeproto.CapDiskCapacityQuota, Value: quota})
	for _, name := range nodeproto.RequiredFor(provider) {
		caps.Entries = append(caps.Entries, &nodev1.CapabilityEntry{Name: name, Value: nodev1.CapabilityValue_CAPABILITY_VALUE_ENFORCED})
	}
	if err := stream.Send(&nodev1.AgentMessage{Message: &nodev1.AgentMessage_Capabilities{Capabilities: caps}}); err != nil {
		t.Fatal(err)
	}
	var heartbeat nodev1.Heartbeat
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal([]byte(raw), &heartbeat); err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&nodev1.AgentMessage{Message: &nodev1.AgentMessage_Heartbeat{Heartbeat: &heartbeat}}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		out := want[capacityList](t, a.do(http.MethodGet, "/capacity", nil), http.StatusOK)
		for _, item := range out.Items {
			if item.NodeID == id.String() && item.CPU != nil {
				return id.String()
			}
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("heartbeat was not observed through /capacity")
	return ""
}

func TestUnknownDiskObservationQueuesAdmission(t *testing.T) {
	a := newVolumeAPI(t)
	a.s.cfg.AdmissionTimeout = time.Hour
	id := reportDiskHeartbeat(t, a, `{"runtimeHealth":"healthy","cpuCores":8,"memoryBytes":"8589934592","diskFree":"90","diskTotal":"100","diskWatermark":0.1,"diskRegions":[{"areas":["agent_data"],"total":"100","free":"90","available":false}]}`)
	capacity := want[capacityList](t, a.do(http.MethodGet, "/capacity", nil), http.StatusOK)
	for _, node := range capacity.Items {
		if node.NodeID == id && (node.Disk.Total != 0 || node.Disk.Free != 0 || node.Disk.Regions[0].Total != 0 || node.Disk.Regions[0].Free != 0) {
			t.Fatalf("unavailable observations must not claim free bytes: %+v", node.Disk)
		}
	}
	sb := want[sandboxDTO](t, a.createSandbox(), http.StatusCreated)
	tx, err := a.s.pool.Begin(a.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(a.ctx) //nolint:errcheck // test
	if err := a.s.reconcile.admit(a.ctx, tx); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(a.ctx); err != nil {
		t.Fatal(err)
	}
	got := want[sandboxDTO](t, a.do(http.MethodGet, "/sandboxes/"+sb.ID, nil), http.StatusOK)
	if got.State != "pending" || got.NodeID != nil || got.BlockedReason == nil || *got.BlockedReason != "waiting for disk observation: agent_data" {
		t.Fatalf("unconfirmed space must queue, not admit or exhaust: state=%s node=%v reason=%v", got.State, got.NodeID, got.BlockedReason)
	}
}

func TestDataPressureQueuesRatherThanExhaustsAdmission(t *testing.T) {
	a := newVolumeAPI(t)
	a.s.cfg.AdmissionTimeout = time.Hour
	reportDiskHeartbeat(t, a, `{"runtimeHealth":"healthy","cpuCores":8,"memoryBytes":"8589934592","diskFree":"90","diskTotal":"100","diskWatermark":0.1,"diskRegions":[{"areas":["agent_data"],"total":"100","free":"5","available":true},{"areas":["containerd"],"total":"1000","free":"900","available":true}]}`)
	sb := want[sandboxDTO](t, a.createSandbox(), http.StatusCreated)
	tx, err := a.s.pool.Begin(a.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(a.ctx) //nolint:errcheck // test
	if err := a.s.reconcile.admit(a.ctx, tx); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(a.ctx); err != nil {
		t.Fatal(err)
	}
	got := want[sandboxDTO](t, a.do(http.MethodGet, "/sandboxes/"+sb.ID, nil), http.StatusOK)
	if got.State != "pending" || got.NodeID != nil || got.BlockedReason == nil || *got.BlockedReason != "waiting for disk space: agent_data" {
		t.Fatalf("recoverable data pressure must queue: state=%s node=%v reason=%v", got.State, got.NodeID, got.BlockedReason)
	}
}

func TestCapacityShowsPressuredDataFilesystem(t *testing.T) {
	a := newVolumeAPI(t)
	id := reportDiskHeartbeat(t, a, `{"runtimeHealth":"healthy","cpuCores":8,"memoryBytes":"8589934592","diskFree":"90","diskTotal":"100","diskWatermark":0.1,"diskRegions":[{"areas":["agent_data"],"total":"100","free":"5","available":true},{"areas":["containerd"],"total":"1000","free":"900","available":true}]}`)
	response := a.do(http.MethodGet, "/capacity", nil)
	response.want(t, http.StatusOK)
	var out struct {
		Items []struct {
			NodeID string `json:"node_id"`
			Disk   struct {
				Total   uint64 `json:"total"`
				Free    uint64 `json:"free"`
				Regions []struct {
					Areas    []string `json:"areas"`
					Limiting bool     `json:"limiting"`
				} `json:"regions"`
			} `json:"disk"`
		} `json:"items"`
	}
	if err := json.Unmarshal(response.body, &out); err != nil {
		t.Fatal(err)
	}
	for _, item := range out.Items {
		if item.NodeID != id {
			continue
		}
		if item.Disk.Total != 100 || item.Disk.Free != 5 || len(item.Disk.Regions) != 2 || !item.Disk.Regions[0].Limiting || !reflect.DeepEqual(item.Disk.Regions[0].Areas, []string{"agent_data"}) {
			t.Fatalf("capacity must show data pressure, not the healthy root disk: %s", response.body)
		}
		return
	}
	t.Fatal("reported Node missing from capacity")
}

// The pools on GET /capacity are the ones admission enforces: when a
// pool shows nothing left, the matching admits check refuses one more unit.
func TestCapacityPools(t *testing.T) {
	const gib = int64(1) << 30

	t.Run("GPU Node splits CPU and memory into two pools", func(t *testing.T) {
		node := store.Node{
			CpuPerGpu: 1.5, MemoryPerGpu: 6 * gib,
			Hardware: mustHardware(t, nodeHardware{
				CPUCores: 8, MemoryBytes: 32 * gib, DiskFree: 40, DiskTotal: 100,
			}),
		}
		// One 1-card Sandbox (1.5 CPU, 6 GiB) and one GPU-less (1 CPU, 2 GiB).
		used := store.NodePlacementRow{
			GpuTotal: 4, UsedCpu: 2.5, UsedMemory: 8 * gib,
			UsedCpuNoGpu: 1, UsedMemoryNoGpu: 2 * gib,
		}
		c := capacityFor(node, used)
		wantCPU := &capacityPools{GPUPool: &capacityPool{Total: 6, Allocated: 1.5}, GeneralPool: capacityPool{Total: 2, Allocated: 1}}
		wantMem := &capacityPools{
			GPUPool:     &capacityPool{Total: float64(24 * gib), Allocated: float64(6 * gib)},
			GeneralPool: capacityPool{Total: float64(8 * gib), Allocated: float64(2 * gib)},
		}
		if !reflect.DeepEqual(c.CPU, wantCPU) || !reflect.DeepEqual(c.Memory, wantMem) {
			t.Fatalf("cpu = %+v, memory = %+v", c.CPU, c.Memory)
		}
		if want := (&capacityDisk{Total: 100, Free: 40, Watermark: defaultDiskWatermark}); !reflect.DeepEqual(c.Disk, want) {
			t.Fatalf("disk = %+v, want %+v (default watermark)", c.Disk, want)
		}

		fit, _ := fitFor(node, used)
		// The general pool has 1 CPU and 6 GiB left: exactly that fits.
		if !fit.admitsNonGPU(1, 6*gib) || fit.admitsNonGPU(1.1, 1) || fit.admitsNonGPU(0.1, 6*gib+1) {
			t.Fatal("admitsNonGPU disagrees with the general pool's remainder")
		}
		// The GPU pool has 4.5 CPU and 18 GiB left, the share of the 3 free cards.
		if !fit.admitsGPU(4.5, 18*gib, 3) {
			t.Fatal("admitsGPU refused the GPU pool's remainder")
		}
		// One unit past the share of the 3 free cards does not fit.
		if fit.admitsGPU(4.6, 18*gib, 3) || fit.admitsGPU(4.5, 18*gib+1, 3) {
			t.Fatal("admitsGPU admitted more than the GPU pool's remainder")
		}
	})

	t.Run("GPU-less Node has only the general pool", func(t *testing.T) {
		node := store.Node{
			ReservedCpu: 1, ReservedMemory: 2 * gib,
			Hardware: mustHardware(t, nodeHardware{
				CPUCores: 8, MemoryBytes: 32 * gib, DiskFree: 50, DiskTotal: 100, DiskWatermark: 0.2,
			}),
		}
		used := store.NodePlacementRow{UsedCpu: 6, UsedMemory: 20 * gib, UsedCpuNoGpu: 6, UsedMemoryNoGpu: 20 * gib}
		c := capacityFor(node, used)
		wantCPU := &capacityPools{GeneralPool: capacityPool{Total: 7, Allocated: 6}}
		wantMem := &capacityPools{GeneralPool: capacityPool{Total: float64(30 * gib), Allocated: float64(20 * gib)}}
		if !reflect.DeepEqual(c.CPU, wantCPU) || !reflect.DeepEqual(c.Memory, wantMem) {
			t.Fatalf("cpu = %+v, memory = %+v", c.CPU, c.Memory)
		}
		if c.Disk == nil || c.Disk.Watermark != 0.2 {
			t.Fatalf("disk = %+v, want the Node's 0.2 watermark", c.Disk)
		}
		fit, _ := fitFor(node, used)
		if !fit.admitsNonGPU(1, 10*gib) || fit.admitsNonGPU(1.1, 1) {
			t.Fatal("admitsNonGPU disagrees with the general pool's remainder")
		}
	})

	t.Run("full pool shows nothing left and admits nothing more", func(t *testing.T) {
		node := store.Node{
			Hardware: mustHardware(t, nodeHardware{CPUCores: 4, MemoryBytes: 8 * gib, DiskFree: 50, DiskTotal: 100}),
		}
		used := store.NodePlacementRow{UsedCpu: 4, UsedMemory: 8 * gib, UsedCpuNoGpu: 4, UsedMemoryNoGpu: 8 * gib}
		c := capacityFor(node, used)
		if left := c.CPU.GeneralPool.Total - c.CPU.GeneralPool.Allocated; left != 0 {
			t.Fatalf("cpu left = %v, want 0", left)
		}
		if left := c.Memory.GeneralPool.Total - c.Memory.GeneralPool.Allocated; left != 0 {
			t.Fatalf("memory left = %v, want 0", left)
		}
		fit, _ := fitFor(node, used)
		if fit.admitsNonGPU(1, 0) || fit.admitsNonGPU(0, 1) {
			t.Fatal("admitsNonGPU admitted a unit into a full pool")
		}
	})

	t.Run("Node without reported hardware has no CPU, memory or disk", func(t *testing.T) {
		c := capacityFor(store.Node{}, store.NodePlacementRow{GpuTotal: 2})
		if c.CPU != nil || c.Memory != nil || c.Disk != nil {
			t.Fatalf("capacity = %+v, want all null", c)
		}
	})
}
