package client

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// sandboxJSON is the smallest successful Sandbox body; callers add fields.
func sandboxJSON(extra map[string]any) map[string]any {
	body := map[string]any{
		"id": "sb-1", "name": "one", "runtime": "container", "state": "ready",
		"labels": map[string]string{}, "snapshot": "", "cpu": 0.5,
		"memory": 1 << 20, "idle_stop": 0, "conditions": []string{},
		"created_at": "2026-01-01T00:00:00Z",
	}
	for key, value := range extra {
		body[key] = value
	}
	return body
}

func TestCreateSandboxDiskRequestDistinguishesOmittedZeroAndFinite(t *testing.T) {
	for _, tc := range []struct {
		name string
		disk *int64
		want any // nil means the key must be absent
	}{
		{name: "omitted", disk: nil, want: nil},
		{name: "zero is unlimited", disk: new(int64), want: float64(0)},
		{name: "finite bytes", disk: ptr(int64(4 << 20)), want: float64(4 << 20)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sent map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if err := json.NewDecoder(r.Body).Decode(&sent); err != nil {
					t.Fatal(err)
				}
				body := sandboxJSON(nil)
				if tc.disk != nil {
					body["disk"] = *tc.disk
				}
				_ = json.NewEncoder(w).Encode(body)
			}))
			defer srv.Close()

			sb, err := New(srv.URL, "tok").CreateSandbox(context.Background(),
				CreateSandboxRequest{Name: ptr("one"), Disk: tc.disk}, "")
			if err != nil {
				t.Fatal(err)
			}
			got, present := sent["disk"]
			if tc.want == nil {
				if present {
					t.Fatalf("omitted disk was sent as %v", got)
				}
			} else if !present || got != tc.want {
				t.Fatalf("disk = %v (present %v), want %v", got, present, tc.want)
			}
			wantEffective := int64(0)
			if tc.disk != nil {
				wantEffective = *tc.disk
			}
			if sb.Disk != wantEffective {
				t.Fatalf("effective disk = %d, want %d", sb.Disk, wantEffective)
			}
		})
	}
}

func TestSandboxResponseExposesDiskAndDiagnostics(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := sandboxJSON(map[string]any{
			"disk": 8 << 20, "state": "failed", "cause": "runtime_create_failed",
			"stage": "sandbox_create", "reason": "disk_quota_exceeded",
		})
		_ = json.NewEncoder(w).Encode(body)
	}))
	defer srv.Close()

	sb, err := New(srv.URL, "tok").GetSandbox(context.Background(), "sb-1", "")
	if err != nil {
		t.Fatal(err)
	}
	if sb.Disk != 8<<20 {
		t.Fatalf("disk = %d, want %d", sb.Disk, 8<<20)
	}
	if sb.Stage == nil || *sb.Stage != "sandbox_create" || sb.Reason == nil || *sb.Reason != "disk_quota_exceeded" {
		t.Fatalf("diagnostics = %v/%v", sb.Stage, sb.Reason)
	}
}

func TestSandboxResponseWithoutDiskStillDecodes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(sandboxJSON(nil))
	}))
	defer srv.Close()

	sb, err := New(srv.URL, "tok").GetSandbox(context.Background(), "sb-1", "")
	if err != nil {
		t.Fatal(err)
	}
	// An older Server omits the field; the zero value is its unlimited contract.
	if sb.Disk != 0 {
		t.Fatalf("disk = %d, want the zero value", sb.Disk)
	}
	if sb.Stage != nil || sb.Reason != nil {
		t.Fatalf("diagnostics = %v/%v, want absent", sb.Stage, sb.Reason)
	}
}

func TestGetSandboxUsageKeepsUnknownDistinctFromZero(t *testing.T) {
	for _, tc := range []struct {
		name  string
		body  map[string]any
		check func(*testing.T, *SandboxUsage)
	}{
		{
			name: "unavailable is null, never zero",
			body: map[string]any{
				"sampled_at": nil, "freshness": "unavailable",
				"cpu_cores": nil, "memory_bytes": nil, "memory_limit_bytes": nil,
				"gpus": []any{}, "disk_bytes": nil,
				"unavailable": []string{"cpu", "memory", "memory_limit", "gpu", "disk"},
			},
			check: func(t *testing.T, usage *SandboxUsage) {
				if usage.SampledAt != nil || usage.CPUcores != nil || usage.MemoryBytes != nil ||
					usage.DiskBytes != nil || usage.GPUs == nil || len(usage.GPUs) != 0 {
					t.Fatalf("unknown usage = %+v", usage)
				}
				if usage.Freshness != "unavailable" || len(usage.Unavailable) != 5 {
					t.Fatalf("freshness/unavailable = %q/%v", usage.Freshness, usage.Unavailable)
				}
			},
		},
		{
			name: "null lists normalize to empty lists",
			body: map[string]any{
				"sampled_at": "2026-01-01T00:00:00Z", "freshness": "fresh",
				"cpu_cores": 0.5, "memory_bytes": 1, "memory_limit_bytes": 2,
				"gpus": nil, "disk_bytes": 0, "unavailable": nil,
			},
			check: func(t *testing.T, usage *SandboxUsage) {
				if usage.GPUs == nil || len(usage.GPUs) != 0 {
					t.Fatalf("gpus = %#v, want an empty list", usage.GPUs)
				}
				if usage.Unavailable == nil || len(usage.Unavailable) != 0 {
					t.Fatalf("unavailable = %#v, want an empty list", usage.Unavailable)
				}
			},
		},
		{
			name: "a legitimate zero is a value",
			body: map[string]any{
				"sampled_at": "2026-01-01T00:00:00Z", "freshness": "fresh",
				"cpu_cores": 0, "memory_bytes": 0, "memory_limit_bytes": 0,
				"gpus": []any{}, "disk_bytes": 0, "unavailable": []string{},
			},
			check: func(t *testing.T, usage *SandboxUsage) {
				if usage.SampledAt == nil || !usage.SampledAt.Equal(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)) {
					t.Fatalf("sampled_at = %v", usage.SampledAt)
				}
				if usage.CPUcores == nil || *usage.CPUcores != 0 ||
					usage.MemoryBytes == nil || *usage.MemoryBytes != 0 ||
					usage.DiskBytes == nil || *usage.DiskBytes != 0 {
					t.Fatalf("zero usage = %+v", usage)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/api/v1/sandboxes/sb-1/usage" {
					t.Errorf("request = %s %s", r.Method, r.URL.Path)
				}
				_ = json.NewEncoder(w).Encode(tc.body)
			}))
			defer srv.Close()

			usage, err := New(srv.URL, "tok").GetSandboxUsage(context.Background(), "sb-1")
			if err != nil {
				t.Fatal(err)
			}
			tc.check(t, usage)
		})
	}
}

func TestExecResultExposesDiagnostics(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "e-1", "sandbox_id": "sb-1", "argv": []string{"nope"}, "cwd": "",
			"state": "finished", "log_truncated": false, "accepted_at": "2026-01-01T00:00:00Z",
			"result": map[string]any{
				"cause": "start_failed", "stage": "exec_start", "reason": "command_not_found",
			},
		})
	}))
	defer srv.Close()

	exec, err := New(srv.URL, "tok").GetExec(context.Background(), "e-1")
	if err != nil {
		t.Fatal(err)
	}
	if exec.Result == nil || exec.Result.Stage == nil || *exec.Result.Stage != "exec_start" ||
		exec.Result.Reason == nil || *exec.Result.Reason != "command_not_found" {
		t.Fatalf("result = %+v", exec.Result)
	}
}

func ptr[T any](v T) *T { return &v }
