package api

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	nodev1 "github.com/zibyn/orrery/gen/node/v1"
	"github.com/zibyn/orrery/internal/nodeproto"
	"github.com/zibyn/orrery/internal/store"
)

// The creation contract is observable over REST, including before any Node
// capable of enforcing the request has connected.
func TestSandboxDiskValidationAndDefaults(t *testing.T) {
	a := newVolumeAPI(t)
	for _, tc := range []struct {
		defaultDisk int64
		request     any
		status      int
		disk        float64
	}{
		{0, -1, 400, 0}, {0, 1.5, 400, 0}, {0, "8", 400, 0},
		{0, nil, 201, 0}, {0, 0, 201, 0},
		{8388608, nil, 201, 8388608}, {8388608, 0, 400, 0},
		{8388608, 8388609, 400, 0}, {8388608, 4194304, 201, 4194304},
	} {
		t.Run(fmt.Sprintf("default=%d/request=%v", tc.defaultDisk, tc.request), func(t *testing.T) {
			a.s.cfg.DefaultSandboxDisk = tc.defaultDisk
			req := map[string]any{"runtime": "local", "cpu": 1, "memory": 1048576}
			if tc.request != nil {
				req["disk"] = tc.request
			}
			r := a.do(http.MethodPost, "/sandboxes", req)
			r.want(t, tc.status)
			if tc.status == 201 {
				body := want[map[string]any](t, r, 201)
				if body["disk"] != tc.disk {
					t.Fatalf("disk=%v, want %v", body["disk"], tc.disk)
				}
			}
		})
	}
}

func TestSandboxDiskPlacementRequiresEnforcementAndMinor9(t *testing.T) {
	for _, tc := range []struct {
		name  string
		minor uint32
		quota nodev1.CapabilityValue
	}{
		{"old-agent", 8, nodev1.CapabilityValue_CAPABILITY_VALUE_ENFORCED},
		{"unsupported", uint32(nodeproto.Minor), nodev1.CapabilityValue_CAPABILITY_VALUE_UNSUPPORTED},
		{"best-effort", uint32(nodeproto.Minor), nodev1.CapabilityValue_CAPABILITY_VALUE_BEST_EFFORT},
		{"enforced", uint32(nodeproto.Minor), nodev1.CapabilityValue_CAPABILITY_VALUE_ENFORCED},
		{"disk-space", uint32(nodeproto.Minor), nodev1.CapabilityValue_CAPABILITY_VALUE_ENFORCED},
		{"not-reserved", uint32(nodeproto.Minor), nodev1.CapabilityValue_CAPABILITY_VALUE_ENFORCED},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newVolumeAPI(t)
			a.s.cfg.AdmissionTimeout = time.Hour
			a.s.cfg.RegistryAddr = "registry.test"
			snapshot, err := a.s.q.CreateSnapshot(a.ctx, store.CreateSnapshotParams{ID: uuid.New(), OwnerID: &a.user, Name: "disk-" + uuid.NewString()})
			if err != nil {
				t.Fatal(err)
			}
			version := readyVersion(t, a.s, a.s.q, snapshot.ID, "sha256:"+fmt.Sprintf("%064d", 1))
			heartbeat := `{"runtimeHealth":"healthy","cpuCores":8,"memoryBytes":"8589934592","diskFree":"94371840","diskTotal":"104857600","diskRegions":[{"areas":["agent_data","containerd"],"total":"104857600","free":"94371840","available":true}]}`
			if tc.name == "disk-space" {
				heartbeat = strings.ReplaceAll(heartbeat, "94371840", "5242880")
			}
			node := reportQuotaHeartbeat(t, a, heartbeat, "containerd", tc.minor, tc.quota)
			disk := int64(8388608)
			if tc.name == "not-reserved" {
				disk = 134217728
			} // larger than current free space: a ceiling, not a reservation
			sb := want[sandboxDTO](t, a.do(http.MethodPost, "/sandboxes", map[string]any{"cpu": 1, "memory": 1048576, "disk": disk, "snapshot": version.ID.String()}), 201)
			tx, err := a.s.pool.Begin(a.ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(a.ctx)
			if err := a.s.reconcile.admit(a.ctx, tx); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(a.ctx); err != nil {
				t.Fatal(err)
			}
			got := want[sandboxDTO](t, a.do(http.MethodGet, "/sandboxes/"+sb.ID, nil), 200)
			if tc.name == "enforced" || tc.name == "not-reserved" {
				if got.NodeID == nil || *got.NodeID != node {
					t.Fatalf("finite Sandbox not placed: %+v", got)
				}
			} else if tc.name == "disk-space" {
				if got.State != "pending" || got.NodeID != nil || got.BlockedReason == nil || *got.BlockedReason != "waiting for disk space: agent_data, containerd" {
					t.Fatalf("finite disk pressure must queue with a space reason: %+v", got)
				}
			} else if got.State != "pending" || got.NodeID != nil || got.BlockedReason == nil || *got.BlockedReason != "waiting for enforced disk capacity quota (Agent minor >= 9)" {
				t.Fatalf("finite Sandbox must queue with capability reason, got %+v", got)
			}
		})
	}
}

// A Node that can enforce the quota but is not connected must not be reported
// as a missing capability: capability is a property of the fleet, while an
// offline Node leaves the ordinary Node-availability reason.
func TestQueueHintDoesNotBlameCapabilityForOfflineCapableNode(t *testing.T) {
	a := newVolumeAPI(t)
	a.s.cfg.AdmissionTimeout = time.Hour
	nodeID := uuid.New()
	if _, err := a.s.pool.Exec(a.ctx,
		`INSERT INTO nodes (id, name, token_hash, last_seen_at, proto_major, proto_minor, runtime_health, capabilities)
		 VALUES ($1, $2, '', now(), 1, 9, 'healthy', $3)`,
		nodeID, "offline-"+nodeID.String(),
		`{"runtime_provider":"containerd","entries":[{"name":"disk_capacity_quota","value":"enforced"}]}`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = a.s.pool.Exec(a.ctx, `DELETE FROM nodes WHERE id = $1`, nodeID) })
	sb := want[sandboxDTO](t, a.do(http.MethodPost, "/sandboxes", map[string]any{
		"runtime": "local", "cpu": 1, "memory": 1048576, "disk": 8388608,
	}), http.StatusCreated)

	got := want[sandboxDTO](t, a.do(http.MethodGet, "/sandboxes/"+sb.ID, nil), http.StatusOK)
	if got.State != "pending" || got.BlockedReason == nil {
		t.Fatalf("expected a pending Sandbox with a hint, got %+v", got)
	}
	if *got.BlockedReason == "waiting for enforced disk capacity quota (Agent minor >= 9)" {
		t.Fatalf("offline capable Node reported as a missing capability: %q", *got.BlockedReason)
	}
	if *got.BlockedReason != "waiting for Node capacity" {
		t.Fatalf("blocked_reason = %q, want the Node availability reason", *got.BlockedReason)
	}
}

func TestSandboxDiskSurvivesRestartAndCannotBePatched(t *testing.T) {
	a := newVolumeAPI(t)
	sb := want[sandboxDTO](t, a.do(http.MethodPost, "/sandboxes", map[string]any{"runtime": "local", "cpu": 1, "memory": 1048576, "disk": 8388608}), 201)
	a.do(http.MethodPatch, "/sandboxes/"+sb.ID, map[string]any{"disk": 0}).want(t, 404)
	a.stop(sb.ID)
	a.s.cfg.DefaultSandboxDisk = 16777216
	a.do(http.MethodPost, "/sandboxes/"+sb.ID+"/start", nil).want(t, 202)
	got := want[map[string]any](t, a.do(http.MethodGet, "/sandboxes/"+sb.ID, nil), 200)
	if got["disk"] != float64(8388608) {
		t.Fatalf("restart changed immutable disk: %v", got["disk"])
	}
	// Existing unlimited rows are not retroactively given the deployment default.
	a.s.cfg.DefaultSandboxDisk = 0
	old := want[sandboxDTO](t, a.createSandbox(), 201)
	a.stop(old.ID)
	a.s.cfg.DefaultSandboxDisk = 16777216
	a.do(http.MethodPost, "/sandboxes/"+old.ID+"/start", nil).want(t, 202)
	legacy := want[map[string]any](t, a.do(http.MethodGet, "/sandboxes/"+old.ID, nil), 200)
	if legacy["disk"] != float64(0) {
		t.Fatalf("legacy Sandbox migrated to finite disk: %v", legacy["disk"])
	}
}

func TestSandboxDiskCreationContract(t *testing.T) {
	a := newVolumeAPI(t)
	r := a.do(http.MethodPost, "/sandboxes", map[string]any{
		"runtime": "local", "cpu": 1, "memory": 1048576, "disk": 8388608,
	})
	body := want[map[string]any](t, r, http.StatusCreated)
	if body["disk"] != float64(8388608) {
		t.Fatalf("POST Sandbox disk = %v, want 8388608 bytes; response %s", body["disk"], r.body)
	}
	id := body["id"].(string)
	got := want[map[string]any](t, a.do(http.MethodGet, "/sandboxes/"+id, nil), http.StatusOK)
	if got["disk"] != float64(8388608) {
		t.Fatalf("GET disk = %v", got["disk"])
	}
}
