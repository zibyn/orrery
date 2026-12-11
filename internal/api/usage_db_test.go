package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	nodev1 "github.com/zibyn/orrery/gen/node/v1"
)

// TestSandboxUsageUnknownHTTP pins the shape a caller sees when no sample can
// be attributed to the instance: every measurement is unknown (null), never a
// fake zero.
func TestSandboxUsageUnknownHTTP(t *testing.T) {
	a := newVolumeAPI(t)
	sb := want[sandboxDTO](t, a.createSandbox(), http.StatusCreated)
	path := "/sandboxes/" + sb.ID + "/usage"

	got := want[map[string]any](t, a.do(http.MethodGet, path, nil), http.StatusOK)
	if got["freshness"] != "unavailable" {
		t.Fatalf("freshness = %v, want unavailable", got["freshness"])
	}
	for _, key := range []string{"sampled_at", "cpu_cores", "memory_bytes", "memory_limit_bytes", "disk_bytes"} {
		if got[key] != nil {
			t.Fatalf("%s = %v, want null when no sample", key, got[key])
		}
	}
	if gpus, ok := got["gpus"].([]any); !ok || len(gpus) != 0 {
		t.Fatalf("gpus = %v, want an empty list", got["gpus"])
	}
	// Every measurement a sample could carry is listed, memory_limit included;
	// gpu is not, because this CPU-only Sandbox has no card to miss.
	unavailable, _ := got["unavailable"].([]any)
	items := make([]string, 0, len(unavailable))
	for _, item := range unavailable {
		items = append(items, item.(string))
	}
	slices.Sort(items)
	if want := []string{"cpu", "disk", "memory", "memory_limit"}; !slices.Equal(items, want) {
		t.Fatalf("unavailable = %v, want %v", items, want)
	}

	_, other := a.newUser()
	a.doAs(other, http.MethodGet, path, nil).want(t, http.StatusNotFound)
	a.doAs("", http.MethodGet, path, nil).want(t, http.StatusUnauthorized)
}

// usageReadySandbox makes one Sandbox look like it is running on a live Node,
// and returns its id with a stream the test can feed samples into.
func usageReadySandbox(t *testing.T, a *volumeAPI, generation int64, gpuCount int32) (string, uuid.UUID, *agentConn) {
	t.Helper()
	sb := want[sandboxDTO](t, a.createSandbox(), http.StatusCreated)
	nodeID := uuid.New()
	if _, err := a.s.pool.Exec(a.ctx,
		`INSERT INTO nodes (id, name, token_hash, last_seen_at, proto_major, proto_minor, runtime_health, capabilities)
		 VALUES ($1, $2, '', now(), 1, 9, 'healthy', '{}')`,
		nodeID, "n-"+nodeID.String()); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.pool.Exec(a.ctx,
		`UPDATE sandboxes SET state = 'ready', node_id = $2, generation = $3, gpu_count = $4 WHERE id = $1`,
		uuid.MustParse(sb.ID), nodeID, generation, gpuCount); err != nil {
		t.Fatal(err)
	}
	conn := &agentConn{nodeID: nodeID}
	a.s.usage.beginStream(nodeID, conn)
	t.Cleanup(func() { a.s.usage.endStream(nodeID, conn) })
	return sb.ID, nodeID, conn
}

func TestSandboxUsageFreshHTTP(t *testing.T) {
	a := newVolumeAPI(t)
	sandboxID, nodeID, conn := usageReadySandbox(t, a, 1, 1)
	sampledAt := time.Now().UTC().Add(-2 * time.Second)

	(&nodeService{s: a.s}).recordSandboxUsage(context.Background(), nodeID, conn, &nodev1.SandboxUsage{
		Samples: []*nodev1.SandboxUsageSample{{
			SandboxId:        sandboxID,
			Generation:       1,
			SampledAt:        sampledAt.Format(time.RFC3339Nano),
			CpuCores:         proto.Float64(0.5),
			MemoryBytes:      proto.Uint64(1 << 20),
			MemoryLimitBytes: proto.Uint64(2 << 20),
			Gpus: []*nodev1.SandboxGPUUsage{{
				Uuid:               "GPU-1111",
				UtilizationPercent: proto.Float64(42.5),
				MemoryUsedBytes:    proto.Uint64(1 << 10),
				MemoryTotalBytes:   proto.Uint64(8 << 10),
			}},
		}},
	})

	got := want[map[string]any](t, a.do(http.MethodGet, "/sandboxes/"+sandboxID+"/usage", nil), http.StatusOK)
	if got["freshness"] != "fresh" {
		t.Fatalf("freshness = %v, want fresh", got["freshness"])
	}
	if got["sampled_at"] != sampledAt.Format(time.RFC3339Nano) {
		t.Fatalf("sampled_at = %v, want %s", got["sampled_at"], sampledAt.Format(time.RFC3339Nano))
	}
	if got["cpu_cores"] != 0.5 || got["memory_bytes"] != float64(1<<20) || got["memory_limit_bytes"] != float64(2<<20) {
		t.Fatalf("measurements = %v", got)
	}
	gpus, _ := got["gpus"].([]any)
	if len(gpus) != 1 {
		t.Fatalf("gpus = %v, want the allocated card", got["gpus"])
	}
	card := gpus[0].(map[string]any)
	if card["uuid"] != "GPU-1111" || card["utilization_percent"] != 42.5 ||
		card["memory_used_bytes"] != float64(1<<10) || card["memory_total_bytes"] != float64(8<<10) {
		t.Fatalf("card = %v", card)
	}
	if got["disk_bytes"] != nil {
		t.Fatalf("disk_bytes = %v, want null until 05 fills it", got["disk_bytes"])
	}
	unavailable, _ := got["unavailable"].([]any)
	if len(unavailable) != 1 || unavailable[0] != "disk" {
		t.Fatalf("unavailable = %v, want only disk", unavailable)
	}

	// A sample from an older representation of the instance must not replace
	// the current one.
	(&nodeService{s: a.s}).recordSandboxUsage(context.Background(), nodeID, conn, &nodev1.SandboxUsage{
		Samples: []*nodev1.SandboxUsageSample{{
			SandboxId: sandboxID, Generation: 2, SampledAt: sampledAt.Format(time.RFC3339Nano), CpuCores: proto.Float64(9),
		}},
	})
	again := want[map[string]any](t, a.do(http.MethodGet, "/sandboxes/"+sandboxID+"/usage", nil), http.StatusOK)
	if again["cpu_cores"] != 0.5 {
		t.Fatalf("a stale generation replaced the sample: %v", again)
	}

	// Ending the stream expires every sample it wrote.
	a.s.usage.endStream(nodeID, conn)
	gone := want[map[string]any](t, a.do(http.MethodGet, "/sandboxes/"+sandboxID+"/usage", nil), http.StatusOK)
	if gone["freshness"] != "unavailable" || gone["cpu_cores"] != nil || gone["sampled_at"] != nil {
		t.Fatalf("usage after stream end = %v, want unavailable", gone)
	}
}

// TestSandboxUsageFreshnessUsesReceiveTime pins that freshness and ordering
// come from the Server's receive time, not the Agent's clock: an NTP step in
// either direction must not age a fresh sample or freeze an older one.
func TestSandboxUsageFreshnessUsesReceiveTime(t *testing.T) {
	a := newVolumeAPI(t)
	sandboxID, nodeID, conn := usageReadySandbox(t, a, 1, 0)
	agentTime := time.Now().UTC().Add(-2 * time.Minute)
	record := func(sampledAt time.Time, cpu float64) {
		(&nodeService{s: a.s}).recordSandboxUsage(context.Background(), nodeID, conn, &nodev1.SandboxUsage{
			Samples: []*nodev1.SandboxUsageSample{{
				SandboxId: sandboxID, Generation: 1, SampledAt: sampledAt.Format(time.RFC3339Nano),
				CpuCores: proto.Float64(cpu),
			}},
		})
	}

	// Reported two minutes ago, received just now: the sample is fresh, and
	// sampled_at still shows the Agent's own time.
	record(agentTime, 0.25)
	got := want[map[string]any](t, a.do(http.MethodGet, "/sandboxes/"+sandboxID+"/usage", nil), http.StatusOK)
	if got["freshness"] != "fresh" {
		t.Fatalf("freshness = %v, want fresh from the receive time", got["freshness"])
	}
	if got["sampled_at"] != agentTime.Format(time.RFC3339Nano) {
		t.Fatalf("sampled_at = %v, want the Agent's display time", got["sampled_at"])
	}

	// A later sample carrying an earlier Agent timestamp replaces the old one:
	// a backwards clock step must not freeze the reading.
	record(agentTime.Add(-time.Hour), 0.75)
	got = want[map[string]any](t, a.do(http.MethodGet, "/sandboxes/"+sandboxID+"/usage", nil), http.StatusOK)
	if got["cpu_cores"] != 0.75 {
		t.Fatalf("cpu_cores = %v, want the later received sample", got["cpu_cores"])
	}
}

// ageUsageSample moves a recorded sample's Server receive time into the past,
// as if the freshness window had elapsed.
func ageUsageSample(t *testing.T, a *volumeAPI, sandboxID string, age time.Duration) {
	t.Helper()
	id := uuid.MustParse(sandboxID)
	a.s.usage.mu.Lock()
	defer a.s.usage.mu.Unlock()
	sample, ok := a.s.usage.samples[id]
	if !ok {
		t.Fatalf("no usage sample for %s", sandboxID)
	}
	sample.receivedAt = time.Now().Add(-age)
	a.s.usage.samples[id] = sample
}

func TestSandboxUsageStaleAndOfflineHTTP(t *testing.T) {
	a := newVolumeAPI(t)
	sandboxID, nodeID, conn := usageReadySandbox(t, a, 1, 0)
	old := time.Now().UTC().Add(-2 * time.Minute)

	(&nodeService{s: a.s}).recordSandboxUsage(context.Background(), nodeID, conn, &nodev1.SandboxUsage{
		Samples: []*nodev1.SandboxUsageSample{{
			SandboxId: sandboxID, Generation: 1, SampledAt: time.Now().UTC().Format(time.RFC3339Nano),
			CpuCores: proto.Float64(0.25), MemoryBytes: proto.Uint64(1 << 20),
		}},
	})
	ageUsageSample(t, a, sandboxID, 2*time.Minute)

	// The Node is still reachable, so the sample is shown as stale rather than
	// silently passing for current.
	stale := want[map[string]any](t, a.do(http.MethodGet, "/sandboxes/"+sandboxID+"/usage", nil), http.StatusOK)
	if stale["freshness"] != "stale" || stale["cpu_cores"] != 0.25 {
		t.Fatalf("stale usage = %v", stale)
	}

	// A Node that stopped heartbeating no longer attributes anything, even
	// though the last sample is still in memory.
	if _, err := a.s.pool.Exec(a.ctx, `UPDATE nodes SET last_seen_at = $2 WHERE id = $1`, nodeID, old); err != nil {
		t.Fatal(err)
	}
	offline := want[map[string]any](t, a.do(http.MethodGet, "/sandboxes/"+sandboxID+"/usage", nil), http.StatusOK)
	if offline["freshness"] != "unavailable" || offline["cpu_cores"] != nil || offline["memory_bytes"] != nil {
		t.Fatalf("usage on an offline Node = %v, want unavailable", offline)
	}
}

func TestAdminMetricsHTTP(t *testing.T) {
	a := newVolumeAPI(t)

	// One fresh sample and one stale sample give the health metric real,
	// non-placeholder values.
	freshID, freshNode, freshConn := usageReadySandbox(t, a, 1, 0)
	(&nodeService{s: a.s}).recordSandboxUsage(context.Background(), freshNode, freshConn, &nodev1.SandboxUsage{
		Samples: []*nodev1.SandboxUsageSample{{
			SandboxId: freshID, Generation: 1, SampledAt: time.Now().UTC().Format(time.RFC3339Nano),
		}},
	})
	staleID, staleNode, staleConn := usageReadySandbox(t, a, 1, 0)
	(&nodeService{s: a.s}).recordSandboxUsage(context.Background(), staleNode, staleConn, &nodev1.SandboxUsage{
		Samples: []*nodev1.SandboxUsageSample{{
			SandboxId: staleID, Generation: 1, SampledAt: time.Now().UTC().Format(time.RFC3339Nano),
		}},
	})
	ageUsageSample(t, a, staleID, 2*time.Minute)

	admin, err := a.s.UserToken(a.ctx, UserTokenOptions{
		Name: "metrics-" + uuid.NewString(), Admin: true, TokenName: "test", Scope: "admin",
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		token string
		want  int
	}{
		{"unauthenticated", "", http.StatusUnauthorized},
		{"user token", a.token, http.StatusForbidden},
	} {
		req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
		if tc.token != "" {
			req.Header.Set("Authorization", "Bearer "+tc.token)
		}
		rec := httptest.NewRecorder()
		a.h.ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Fatalf("%s: GET /metrics = %d %s, want %d", tc.name, rec.Code, rec.Body.String(), tc.want)
		}
	}

	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	req.Header.Set("Authorization", "Bearer "+admin.Token)
	rec := httptest.NewRecorder()
	a.h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin GET /metrics = %d %s", rec.Code, rec.Body.String())
	}
	if ct := "text/plain; version=0.0.4; charset=utf-8"; rec.Header().Get("Content-Type") != ct {
		t.Fatalf("Content-Type = %q, want %q", rec.Header().Get("Content-Type"), ct)
	}
	body := rec.Body.String()
	for _, want := range []string{
		"# TYPE orrery_nodes gauge\n",
		`orrery_nodes{status="lost"}`,
		"# TYPE orrery_sandboxes_queued gauge\n",
		"# TYPE orrery_usage_samples gauge\n",
		`orrery_usage_samples{status="fresh"} 1`,
		`orrery_usage_samples{status="stale"} 1`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %q in:\n%s", want, body)
		}
	}
	for _, label := range []string{"sandbox_id=", "owner=", "node_id=", "uuid="} {
		if strings.Contains(body, label) {
			t.Fatalf("private metric label %q in:\n%s", label, body)
		}
	}
}

// metricsBody fetches /metrics with a fresh admin token.
func metricsBody(t *testing.T, a *volumeAPI) string {
	t.Helper()
	admin, err := a.s.UserToken(a.ctx, UserTokenOptions{
		Name: "metrics-" + uuid.NewString(), Admin: true, TokenName: "test", Scope: "admin",
	})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	req.Header.Set("Authorization", "Bearer "+admin.Token)
	rec := httptest.NewRecorder()
	a.h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin GET /metrics = %d %s", rec.Code, rec.Body.String())
	}
	return rec.Body.String()
}

// TestUsageSamplesForgottenWhenSandboxLeavesReady pins that a long-lived Node
// stream does not keep a sample per stopped or deleted Sandbox: /metrics must
// no longer count them.
func TestUsageSamplesForgottenWhenSandboxLeavesReady(t *testing.T) {
	a := newVolumeAPI(t)
	recordFresh := func() (string, uuid.UUID) {
		sandboxID, nodeID, conn := usageReadySandbox(t, a, 1, 0)
		(&nodeService{s: a.s}).recordSandboxUsage(context.Background(), nodeID, conn, &nodev1.SandboxUsage{
			Samples: []*nodev1.SandboxUsageSample{{
				SandboxId: sandboxID, Generation: 1, SampledAt: time.Now().UTC().Format(time.RFC3339Nano),
			}},
		})
		return sandboxID, nodeID
	}
	assertNoSamples := func(stage string) {
		t.Helper()
		body := metricsBody(t, a)
		for _, line := range []string{
			`orrery_usage_samples{status="fresh"} 0`,
			`orrery_usage_samples{status="stale"} 0`,
		} {
			if !strings.Contains(body, line) {
				t.Fatalf("%s: missing %q in:\n%s", stage, line, body)
			}
		}
	}

	stopped, _ := recordFresh()
	a.stop(stopped)
	assertNoSamples("after stop")

	deleted, _ := recordFresh()
	a.do(http.MethodDelete, "/sandboxes/"+deleted, nil).want(t, http.StatusAccepted)
	assertNoSamples("after delete")

	// The Idle Stop sweep stops a ready Sandbox without any REST call, so it
	// must forget the sample itself.
	idle, _ := recordFresh()
	if _, err := a.s.pool.Exec(a.ctx,
		`UPDATE sandboxes SET idle_stop_seconds = 1, last_activity_at = now() - interval '1 hour' WHERE id = $1`,
		uuid.MustParse(idle)); err != nil {
		t.Fatal(err)
	}
	a.s.reconcile.idle(a.ctx)
	var state string
	if err := a.s.pool.QueryRow(a.ctx, `SELECT state FROM sandboxes WHERE id = $1`, uuid.MustParse(idle)).Scan(&state); err != nil || state != "stopping" {
		t.Fatalf("idle stop state = %q, %v; want stopping", state, err)
	}
	assertNoSamples("after idle stop")

	// A Sandbox marked failed from the Reconciler leaves ready without a REST
	// call either.
	failed, _ := recordFresh()
	sb, err := a.s.q.GetSandbox(a.ctx, uuid.MustParse(failed))
	if err != nil {
		t.Fatal(err)
	}
	a.s.reconcile.fail(a.ctx, sb, "runtime_lost")
	assertNoSamples("after failed mark")

	// The same holds for a failure the Agent observes.
	observed, node := recordFresh()
	(&nodeService{s: a.s}).recordSandboxObserved(a.ctx, node, &nodev1.SandboxObserved{
		SandboxId: observed, Generation: 1, Phase: "create_failed",
	})
	assertNoSamples("after create_failed observation")
}

func TestSandboxUsageMissingMeasurementIsUnknown(t *testing.T) {
	a := newVolumeAPI(t)
	sandboxID, nodeID, conn := usageReadySandbox(t, a, 1, 1)

	(&nodeService{s: a.s}).recordSandboxUsage(context.Background(), nodeID, conn, &nodev1.SandboxUsage{
		Samples: []*nodev1.SandboxUsageSample{{
			SandboxId: sandboxID, Generation: 1, SampledAt: time.Now().UTC().Format(time.RFC3339Nano),
			MemoryBytes: proto.Uint64(1 << 20),
			Gpus:        []*nodev1.SandboxGPUUsage{{Uuid: "GPU-2222"}},
		}},
	})

	got := want[map[string]any](t, a.do(http.MethodGet, "/sandboxes/"+sandboxID+"/usage", nil), http.StatusOK)
	if got["cpu_cores"] != nil {
		t.Fatalf("first sample cpu_cores = %v, want null", got["cpu_cores"])
	}
	unavailable, _ := got["unavailable"].([]any)
	if !slices.ContainsFunc(unavailable, func(v any) bool { return v == "cpu" }) {
		t.Fatalf("unavailable = %v, want cpu", unavailable)
	}
	if got["memory_bytes"] != float64(1<<20) {
		t.Fatalf("memory_bytes = %v", got["memory_bytes"])
	}
	gpus, _ := got["gpus"].([]any)
	if len(gpus) != 1 {
		t.Fatalf("gpus = %v", got["gpus"])
	}
	card := gpus[0].(map[string]any)
	if card["uuid"] != "GPU-2222" || card["utilization_percent"] != nil || card["memory_used_bytes"] != nil || card["memory_total_bytes"] != nil {
		t.Fatalf("unattributed card = %v, want unknown fields", card)
	}
}
