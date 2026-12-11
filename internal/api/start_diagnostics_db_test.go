package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/encoding/protojson"

	nodev1 "github.com/zibyn/orrery/gen/node/v1"
	"github.com/zibyn/orrery/internal/store"
)

func startupDiagnosticFixture(t *testing.T) (*generationFixture, context.Context, *principal) {
	t.Helper()
	f := newGenerationFixture(t)
	f.s.reconcile = &reconciler{wake: make(chan struct{}, 1)}
	raw, id, hash, err := NewNodeToken()
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`INSERT INTO nodes (id, name, token_hash) VALUES ($1, $2, $3)`, id, "n-"+id.String(), hash)
	f.exec(`UPDATE sandboxes SET node_id = $2, state = 'provisioning', desired_state = 'running' WHERE id = $1`, f.sandbox, id)
	f.node, err = f.s.q.GetNode(f.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	ctx := metadata.NewIncomingContext(f.ctx, metadata.Pairs("authorization", "Bearer "+raw))
	return f, ctx, &principal{user: store.User{ID: f.user}, token: store.GetTokenWithUserRow{Scope: "user"}}
}

func TestSandboxStartupDiagnosticDurable(t *testing.T) {
	f, _, owner := startupDiagnosticFixture(t)
	obs := &nodev1.SandboxObserved{}
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal([]byte(`{"phase":"create_failed","cause":"runtime_create_failed","stage":"sandbox_create","reason":"disk_quota_exceeded"}`), obs); err != nil {
		t.Fatal(err)
	}
	obs.SandboxId, obs.Generation = f.sandbox.String(), 1
	for i := range 2 {
		if i == 1 {
			// A redelivered Create may fail differently; the first terminal
			// diagnostic still belongs to this generation.
			obs.Cause, obs.Stage, obs.Reason = "image_pull_failed", "", ""
		}
		(&nodeService{s: f.s}).recordSandboxObserved(f.ctx, f.node.ID, obs)
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/sandboxes/"+f.sandbox.String(), nil)
		req.SetPathValue("id", f.sandbox.String())
		f.s.handleGetSandbox(rec, req, owner)
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if rec.Code != http.StatusOK || body["cause"] != "runtime_create_failed" || body["stage"] != "sandbox_create" || body["reason"] != "disk_quota_exceeded" {
			t.Fatalf("GET Sandbox = %d %s, want durable startup diagnostic", rec.Code, rec.Body.String())
		}
	}
}

func TestSandboxRejectsUnsafeStartupDiagnostics(t *testing.T) {
	f, _, owner := startupDiagnosticFixture(t)
	(&nodeService{s: f.s}).recordSandboxObserved(f.ctx, f.node.ID, &nodev1.SandboxObserved{
		SandboxId: f.sandbox.String(), Generation: 1, Phase: "create_failed",
		Cause: "/host/private/diagnostic-secret", Stage: "/host/private/diagnostic-secret", Reason: "diagnostic-secret",
	})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/sandboxes/"+f.sandbox.String(), nil)
	req.SetPathValue("id", f.sandbox.String())
	f.s.handleGetSandbox(rec, req, owner)
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusOK || body["cause"] != "runtime_create_failed" || body["stage"] != nil || body["reason"] != nil || strings.Contains(rec.Body.String(), "diagnostic-secret") || strings.Contains(rec.Body.String(), "/host/private") {
		t.Fatalf("unsafe GET Sandbox = %d %s", rec.Code, rec.Body.String())
	}
}

func TestExecRejectsUnsafeStartupDiagnostics(t *testing.T) {
	f, nodeCtx, owner := startupDiagnosticFixture(t)
	id := uuid.New()
	f.exec(`INSERT INTO execs (id, sandbox_id, argv, generation) VALUES ($1, $2, '["missing"]', 1)`, id, f.sandbox)
	frame := &nodev1.OutputFrame{Stream: "exit", Cause: "/host/private/diagnostic-secret", Stage: "/host/private/diagnostic-secret", Reason: "diagnostic-secret"}
	stream := &fakeOutputServer{ctx: nodeCtx, batches: []*nodev1.OutputBatch{
		{ExecId: id.String(), SandboxId: f.sandbox.String()},
		{ExecId: id.String(), Frames: []*nodev1.OutputFrame{frame}},
	}}
	if err := (&nodeService{s: f.s}).ExecOutput(stream); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/execs/"+id.String(), nil)
	req.SetPathValue("id", id.String())
	f.s.handleGetExec(rec, req, owner)
	var body struct {
		Result map[string]any `json:"result"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusOK || body.Result["cause"] != "start_failed" || body.Result["stage"] != nil || body.Result["reason"] != nil || strings.Contains(rec.Body.String(), "diagnostic-secret") || strings.Contains(rec.Body.String(), "/host/private") {
		t.Fatalf("unsafe GET Exec = %d %s", rec.Code, rec.Body.String())
	}
}

func TestExecStartupReasonsReadBack(t *testing.T) {
	for _, reason := range []string{"cwd_not_found", "permission_denied", "disk_quota_exceeded", "filesystem_full"} {
		t.Run(reason, func(t *testing.T) {
			f, nodeCtx, owner := startupDiagnosticFixture(t)
			for _, pty := range []bool{false, true} {
				t.Run(fmt.Sprintf("pty=%t", pty), func(t *testing.T) {
					id := uuid.New()
					var terminal any
					if pty {
						terminal = json.RawMessage(`{}`)
					}
					f.exec(`INSERT INTO execs (id, sandbox_id, argv, generation, pty) VALUES ($1, $2, '["true"]', 1, $3)`, id, f.sandbox, terminal)
					stream := &fakeOutputServer{ctx: nodeCtx, batches: []*nodev1.OutputBatch{
						{ExecId: id.String(), SandboxId: f.sandbox.String()},
						{ExecId: id.String(), Frames: []*nodev1.OutputFrame{{Stream: "exit", Cause: "start_failed", Stage: "exec_start", Reason: reason}}},
					}}
					if err := (&nodeService{s: f.s}).ExecOutput(stream); err != nil {
						t.Fatal(err)
					}
					rec := httptest.NewRecorder()
					req := httptest.NewRequest(http.MethodGet, "/api/v1/execs/"+id.String(), nil)
					req.SetPathValue("id", id.String())
					f.s.handleGetExec(rec, req, owner)
					var body struct {
						Result map[string]any `json:"result"`
					}
					if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
						t.Fatal(err)
					}
					if rec.Code != http.StatusOK || body.Result["cause"] != "start_failed" || body.Result["stage"] != "exec_start" || body.Result["reason"] != reason {
						t.Fatalf("GET Exec (pty=%t) = %d %s, want reason %s", pty, rec.Code, rec.Body.String(), reason)
					}
				})
			}
		})
	}
}

func TestLegacyStartupResultsRemainReadable(t *testing.T) {
	f, _, owner := startupDiagnosticFixture(t)
	id := uuid.New()
	f.exec(`INSERT INTO execs (id, sandbox_id, argv, generation, cause, finished_at) VALUES ($1, $2, '["true"]', 1, 'start_failed', now())`, id, f.sandbox)
	f.exec(`UPDATE sandboxes SET state = 'failed', desired_state = 'stopped', cause = 'runtime_create_failed' WHERE id = $1`, f.sandbox)
	for _, resource := range []string{"execs", "sandboxes"} {
		t.Run(resource, func(t *testing.T) {
			rec := httptest.NewRecorder()
			resourceID, wantCause := id, "start_failed"
			if resource == "sandboxes" {
				resourceID, wantCause = f.sandbox, "runtime_create_failed"
			}
			req := httptest.NewRequest(http.MethodGet, "/api/v1/"+resource+"/"+resourceID.String(), nil)
			req.SetPathValue("id", resourceID.String())
			if resource == "execs" {
				f.s.handleGetExec(rec, req, owner)
			} else {
				f.s.handleGetSandbox(rec, req, owner)
			}
			var body map[string]any
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if resource == "execs" {
				body = body["result"].(map[string]any)
			}
			if rec.Code != http.StatusOK || body["cause"] != wantCause || body["stage"] != nil || body["reason"] != nil {
				t.Fatalf("legacy GET %s = %d %s, want original cause without diagnostics", resource, rec.Code, rec.Body.String())
			}
		})
	}
}

func TestUnknownStartupReasonKeepsOnlyConfirmedStage(t *testing.T) {
	f, nodeCtx, owner := startupDiagnosticFixture(t)
	id := uuid.New()
	f.exec(`INSERT INTO execs (id, sandbox_id, argv, generation) VALUES ($1, $2, '["true"]', 1)`, id, f.sandbox)
	stream := &fakeOutputServer{ctx: nodeCtx, batches: []*nodev1.OutputBatch{
		{ExecId: id.String(), SandboxId: f.sandbox.String()},
		{ExecId: id.String(), Frames: []*nodev1.OutputFrame{{Stream: "exit", Cause: "start_failed", Stage: "exec_start", Reason: "/host/private/diagnostic-secret"}}},
	}}
	if err := (&nodeService{s: f.s}).ExecOutput(stream); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/execs/"+id.String(), nil)
	req.SetPathValue("id", id.String())
	f.s.handleGetExec(rec, req, owner)
	var body struct {
		Result map[string]any `json:"result"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusOK || body.Result["cause"] != "start_failed" || body.Result["stage"] != "exec_start" || body.Result["reason"] != nil || strings.Contains(rec.Body.String(), "diagnostic-secret") || strings.Contains(rec.Body.String(), "/host/private") {
		t.Fatalf("unknown reason GET Exec = %d %s, want only confirmed exec_start stage", rec.Code, rec.Body.String())
	}
}

func TestExecStartupDiagnosticDurable(t *testing.T) {
	f, nodeCtx, owner := startupDiagnosticFixture(t)
	id := uuid.New()
	f.exec(`INSERT INTO execs (id, sandbox_id, argv, generation) VALUES ($1, $2, '["missing"]', 1)`, id, f.sandbox)
	frame := &nodev1.OutputFrame{}
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal([]byte(`{"stream":"exit","cause":"start_failed","stage":"exec_start","reason":"command_not_found"}`), frame); err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		if i == 1 {
			frame.Cause, frame.Stage, frame.Reason = "runtime_lost", "", ""
		}
		stream := &fakeOutputServer{ctx: nodeCtx, batches: []*nodev1.OutputBatch{
			{ExecId: id.String(), SandboxId: f.sandbox.String()},
			{ExecId: id.String(), Frames: []*nodev1.OutputFrame{frame}},
		}}
		if err := (&nodeService{s: f.s}).ExecOutput(stream); err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/execs/"+id.String(), nil)
		req.SetPathValue("id", id.String())
		f.s.handleGetExec(rec, req, owner)
		var body struct {
			Result map[string]any `json:"result"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if rec.Code != http.StatusOK || body.Result["cause"] != "start_failed" || body.Result["stage"] != "exec_start" || body.Result["reason"] != "command_not_found" {
			t.Fatalf("GET Exec = %d %s, want durable startup diagnostic", rec.Code, rec.Body.String())
		}
	}
}
