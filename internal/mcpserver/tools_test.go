package mcpserver_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// callTool invokes a tool and validates a successful result's
// structuredContent against that tool's outputSchema.
func callTool(t *testing.T, cs *sdk.ClientSession, name string, args map[string]any) *sdk.CallToolResult {
	t.Helper()
	result, err := cs.CallTool(context.Background(), &sdk.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: JSON-RPC error: %v", name, err)
	}
	if !result.IsError {
		validateOutput(t, cs, name, result.StructuredContent)
	}
	return result
}

func validateOutput(t *testing.T, cs *sdk.ClientSession, name string, value any) {
	t.Helper()
	list, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	for _, tool := range list.Tools {
		if tool.Name != name {
			continue
		}
		raw, err := json.Marshal(tool.OutputSchema)
		if err != nil {
			t.Fatalf("%s output schema: %v", name, err)
		}
		var schema jsonschema.Schema
		if err := json.Unmarshal(raw, &schema); err != nil {
			t.Fatalf("%s output schema: %v", name, err)
		}
		resolved, err := schema.Resolve(nil)
		if err != nil {
			t.Fatalf("%s output schema: %v", name, err)
		}
		if err := resolved.Validate(value); err != nil {
			t.Fatalf("%s structuredContent does not validate: %v\nvalue: %#v", name, err, value)
		}
		return
	}
	t.Fatalf("tool %s not found", name)
}

type toolError struct {
	Code   string `json:"code"`
	Detail string `json:"detail"`
}

// errorOf requires an isError result with no structuredContent and decodes
// code and detail from its text content.
func errorOf(t *testing.T, result *sdk.CallToolResult) toolError {
	t.Helper()
	if !result.IsError {
		t.Fatalf("result is not an error: %#v", result.Content)
	}
	if result.StructuredContent != nil {
		t.Fatalf("error result carries structuredContent: %#v", result.StructuredContent)
	}
	var body toolError
	mustTextJSON(t, result, &body)
	if body.Code == "" || body.Detail == "" {
		t.Fatalf("error result has no code or detail: %#v", body)
	}
	return body
}

func errorCode(t *testing.T, result *sdk.CallToolResult) string {
	t.Helper()
	return errorOf(t, result).Code
}

func mustTextJSON(t *testing.T, result *sdk.CallToolResult, v any) {
	t.Helper()
	var text string
	for _, c := range result.Content {
		if tc, ok := c.(*sdk.TextContent); ok {
			text = tc.Text
			break
		}
	}
	if text == "" {
		t.Fatalf("result has no text content: %#v", result.Content)
	}
	if err := json.Unmarshal([]byte(text), v); err != nil {
		t.Fatalf("text content is not JSON: %v (%s)", err, text)
	}
}

func structured(t *testing.T, result *sdk.CallToolResult) map[string]any {
	t.Helper()
	body, ok := result.StructuredContent.(map[string]any)
	if !ok {
		t.Fatalf("structuredContent = %#v", result.StructuredContent)
	}
	return body
}

func TestRESTProblemBecomesToolError(t *testing.T) {
	api := fakeAPI(t)
	api.handle("GET", "/api/v1/sandboxes/missing", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusNotFound, map[string]any{"code": "not_found", "detail": "no such Sandbox"})
	})
	cs := connect(t, clientAPI(api))
	result := callTool(t, cs, "sandbox_get", map[string]any{"sandbox_id": "missing"})
	if problem := errorOf(t, result); problem.Code != "not_found" || problem.Detail != "no such Sandbox" {
		t.Fatalf("error = %#v", problem)
	}
	if _, err := cs.CallTool(context.Background(), &sdk.CallToolParams{Name: "sandbox_get", Arguments: map[string]any{"sandbox_id": "missing"}}); err != nil {
		t.Fatalf("unknown Sandbox must not be a JSON-RPC error: %v", err)
	}
}

func TestInvalidArgumentsAreToolErrors(t *testing.T) {
	cs := connect(t, clientAPI(fakeAPI(t)))
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"exec_run", map[string]any{"sandbox_id": "sb", "command": "", "wait_seconds": 5}},
		{"exec_run", map[string]any{"sandbox_id": "sb", "command": "x", "wait_seconds": 301}},
		{"exec_output", map[string]any{"exec_id": "", "after": 0}},
		{"file_write", map[string]any{"sandbox_id": "sb", "path": "x", "content": "%%%", "encoding": "base64"}},
		{"port_url", map[string]any{"sandbox_id": "sb", "port": 0}},
		{"sandbox_get", map[string]any{"sandbox_id": ""}},
		{"exec_run", map[string]any{"sandbox_id": "sb", "command": "x", "unknown_field": 1}},
	} {
		result := callTool(t, cs, tc.name, tc.args)
		if code := errorCode(t, result); code != "invalid_request" {
			t.Errorf("%s %v: code = %q, want invalid_request", tc.name, tc.args, code)
		}
	}
}

func TestSandboxListPassesFilters(t *testing.T) {
	api := fakeAPI(t)
	api.handle("GET", "/api/v1/sandboxes", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("state") != "ready" || q.Get("limit") != "5" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"code": "invalid_request", "detail": "bad filters"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"items": []any{map[string]any{
				"id": "sb-1", "name": "one", "runtime": "container", "state": "ready",
				"labels": map[string]string{}, "template": "default", "cpu": 0.5,
				"memory": 1024, "idle_stop": 0, "conditions": []string{}, "created_at": "2026-01-01T00:00:00Z",
			}},
			"next_cursor": nil,
		})
	})
	cs := connect(t, clientAPI(api))
	result := callTool(t, cs, "sandbox_list", map[string]any{"state": "ready", "limit": 5})
	body := structured(t, result)
	items, _ := body["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("items = %#v", body["items"])
	}
}

func TestSandboxCreateWaitsForReady(t *testing.T) {
	api := fakeAPI(t)
	var calls int
	var sent map[string]any
	var mu sync.Mutex
	api.handle("POST", "/api/v1/sandboxes", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		sent = body
		if body["name"] != "one" || body["memory"] != float64(1<<20) || body["template"] != "tv-1" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"code": "invalid_request", "detail": "bad body"})
			return
		}
		writeJSON(w, http.StatusCreated, map[string]any{"id": "sb-1", "name": "one", "runtime": "container", "state": "pending"})
	})
	api.handle("GET", "/api/v1/sandboxes/sb-1", func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("wait_for"); got != "ready" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"code": "invalid_request", "detail": "wait_for = " + got})
			return
		}
		mu.Lock()
		calls++
		mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{"id": "sb-1", "name": "one", "runtime": "container", "state": "ready"})
	})
	cs := connect(t, clientAPI(api))
	result := callTool(t, cs, "sandbox_create", map[string]any{"name": "one", "memory": 1 << 20, "template": "tv-1"})
	if state := structured(t, result)["state"]; state != "ready" {
		t.Fatalf("state = %v, want ready", state)
	}
	if calls == 0 {
		t.Fatal("sandbox_create did not wait for ready")
	}
	if sent["template"] != "tv-1" {
		t.Fatalf("sent body = %v", sent)
	}
	tools, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	for _, tool := range tools.Tools {
		if tool.Name != "sandbox_create" {
			continue
		}
		schema, _ := tool.InputSchema.(map[string]any)
		props, _ := schema["properties"].(map[string]any)
		if _, ok := props["template"]; !ok {
			t.Fatalf("sandbox_create inputSchema has no template property: %v", props)
		}
		return
	}
	t.Fatal("sandbox_create tool not found")
}

func TestSandboxCreatePassesDisk(t *testing.T) {
	for _, tc := range []struct {
		name string
		args map[string]any
		want any
	}{
		{name: "omitted", args: map[string]any{"name": "one"}, want: nil},
		{name: "zero is unlimited", args: map[string]any{"name": "one", "disk": 0}, want: float64(0)},
		{name: "finite bytes", args: map[string]any{"name": "one", "disk": 4 << 20}, want: float64(4 << 20)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := fakeAPI(t)
			var sent map[string]any
			api.handle("POST", "/api/v1/sandboxes", func(w http.ResponseWriter, r *http.Request) {
				sent = map[string]any{}
				_ = json.NewDecoder(r.Body).Decode(&sent)
				writeJSON(w, http.StatusCreated, map[string]any{"id": "sb-1", "name": "one", "runtime": "container", "state": "pending"})
			})
			api.handle("GET", "/api/v1/sandboxes/sb-1", func(w http.ResponseWriter, r *http.Request) {
				body := map[string]any{"id": "sb-1", "name": "one", "runtime": "container", "state": "ready"}
				if tc.want != nil {
					body["disk"] = tc.want
				}
				writeJSON(w, http.StatusOK, body)
			})
			cs := connect(t, clientAPI(api))
			body := structured(t, callTool(t, cs, "sandbox_create", tc.args))
			got, present := sent["disk"]
			if tc.want == nil {
				if present {
					t.Fatalf("omitted disk was sent as %v", got)
				}
			} else if !present || got != tc.want {
				t.Fatalf("disk = %v (present %v), want %v", got, present, tc.want)
			}
			if tc.want != nil && body["disk"] != tc.want {
				t.Fatalf("effective disk = %v, want %v", body["disk"], tc.want)
			}
		})
	}
}

func TestSandboxUsageTool(t *testing.T) {
	api := fakeAPI(t)
	api.handle("GET", "/api/v1/sandboxes/sb-1/usage", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"sampled_at": "2026-01-01T00:00:00Z", "freshness": "fresh",
			"cpu_cores": 0.5, "memory_bytes": 64 << 20, "memory_limit_bytes": 128 << 20,
			"gpus": []any{map[string]any{
				"uuid": "GPU-1", "utilization_percent": 25,
				"memory_used_bytes": 1 << 30, "memory_total_bytes": 40 << 30,
			}},
			"disk_bytes": 4 << 20, "unavailable": []string{},
		})
	})
	cs := connect(t, clientAPI(api))
	body := structured(t, callTool(t, cs, "sandbox_usage", map[string]any{"sandbox_id": "sb-1"}))
	if body["freshness"] != "fresh" || body["disk_bytes"] != float64(4<<20) || body["cpu_cores"] != 0.5 {
		t.Fatalf("usage = %#v", body)
	}
	gpus, _ := body["gpus"].([]any)
	if len(gpus) != 1 || gpus[0].(map[string]any)["uuid"] != "GPU-1" {
		t.Fatalf("gpus = %#v", body["gpus"])
	}
}

func TestSandboxUsageToolKeepsUnknownNull(t *testing.T) {
	api := fakeAPI(t)
	api.handle("GET", "/api/v1/sandboxes/sb-1/usage", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"sampled_at": nil, "freshness": "unavailable",
			"cpu_cores": nil, "memory_bytes": nil, "memory_limit_bytes": nil,
			"gpus": []any{}, "disk_bytes": nil,
			"unavailable": []string{"cpu", "memory", "memory_limit", "gpu", "disk"},
		})
	})
	cs := connect(t, clientAPI(api))
	body := structured(t, callTool(t, cs, "sandbox_usage", map[string]any{"sandbox_id": "sb-1"}))
	if body["freshness"] != "unavailable" || body["disk_bytes"] != nil || body["cpu_cores"] != nil {
		t.Fatalf("unknown usage = %#v", body)
	}
}

func TestExecResultExposesDiagnostics(t *testing.T) {
	api := fakeAPI(t)
	api.handle("POST", "/api/v1/sandboxes/sb-1/execs", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusCreated, execJSON("exec-1", "running", nil))
	})
	api.handle("GET", "/api/v1/execs/exec-1/output", frameHandler(nil))
	api.handle("GET", "/api/v1/execs/exec-1", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, execJSON("exec-1", "finished", map[string]any{
			"cause": "start_failed", "stage": "exec_start", "reason": "command_not_found",
		}))
	})
	cs := connect(t, clientAPI(api))
	body := structured(t, callTool(t, cs, "exec_run", map[string]any{
		"sandbox_id": "sb-1", "command": "not-a-command", "wait_seconds": 10,
	}))
	result, _ := body["result"].(map[string]any)
	if result["stage"] != "exec_start" || result["reason"] != "command_not_found" {
		t.Fatalf("result = %#v", body["result"])
	}
}

func TestSandboxCommitWaitsForCommitted(t *testing.T) {
	api := fakeAPI(t)
	var posted bool
	api.handle("POST", "/api/v1/sandboxes/sb-1/commit", func(w http.ResponseWriter, r *http.Request) {
		posted = true
		writeJSON(w, http.StatusAccepted, map[string]any{"id": "sb-1", "name": "one", "runtime": "container", "state": "ready", "commit_pending": true})
	})
	api.handle("GET", "/api/v1/sandboxes/sb-1", func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("wait_for"); got != "committed" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"code": "invalid_request", "detail": "wait_for = " + got})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"id": "sb-1", "name": "one", "runtime": "container", "state": "ready", "commit_pending": false})
	})
	cs := connect(t, clientAPI(api))
	body := structured(t, callTool(t, cs, "sandbox_commit", map[string]any{"sandbox_id": "sb-1"}))
	if !posted || body["commit_pending"] != false {
		t.Fatalf("posted=%v commit_pending=%v, want the commit requested and waited for", posted, body["commit_pending"])
	}
}

func TestSandboxGetSendsWaitFor(t *testing.T) {
	api := fakeAPI(t)
	var waited string
	api.handle("GET", "/api/v1/sandboxes/sb-1", func(w http.ResponseWriter, r *http.Request) {
		waited = r.URL.Query().Get("wait_for")
		writeJSON(w, http.StatusOK, map[string]any{"id": "sb-1", "name": "one", "runtime": "container", "state": "stopped"})
	})
	cs := connect(t, clientAPI(api))
	body := structured(t, callTool(t, cs, "sandbox_get", map[string]any{"sandbox_id": "sb-1", "wait_for": "stopped"}))
	if waited != "stopped" {
		t.Fatalf("wait_for = %q, want stopped", waited)
	}
	if body["state"] != "stopped" {
		t.Fatalf("state = %v, want stopped", body["state"])
	}
}

func TestExecRunReturnsFinishedOutput(t *testing.T) {
	api := fakeAPI(t)
	frames := []map[string]any{
		{"seq": 0, "stream": "stdout", "data": "hello"},
		{"seq": 10, "stream": "stderr", "data": "oops"},
		{"seq": 19, "stream": "stdout", "data": "!"},
	}
	api.handle("POST", "/api/v1/sandboxes/sb-1/execs", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Argv []string `json:"argv"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if len(body.Argv) != 3 || body.Argv[0] != "sh" || body.Argv[1] != "-c" || body.Argv[2] != "echo hi" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"code": "invalid_request", "detail": "argv"})
			return
		}
		writeJSON(w, http.StatusCreated, execJSON("exec-1", "running", nil))
	})
	api.handle("GET", "/api/v1/execs/exec-1/output", frameHandler(frames))
	api.handle("GET", "/api/v1/execs/exec-1", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, execJSON("exec-1", "finished", map[string]any{"cause": "exited", "exit_code": 0}))
	})
	cs := connect(t, clientAPI(api))
	result := callTool(t, cs, "exec_run", map[string]any{
		"sandbox_id": "sb-1", "command": "echo hi", "wait_seconds": 10,
	})
	body := structured(t, result)
	if body["state"] != "finished" || body["after"] != float64(25) {
		t.Fatalf("body = %#v", body)
	}
	got := framesOf(t, body)
	if want := "stdout:hello|stderr:oops|stdout:!"; got != want {
		t.Fatalf("output = %q, want %q", got, want)
	}
	var resultBody map[string]any
	mustTextJSON(t, result, &resultBody)
	if resultBody["state"] != "finished" {
		t.Fatalf("text content disagrees: %#v", resultBody)
	}
}

func TestExecRunKeepsTailOfLongOutput(t *testing.T) {
	api := fakeAPI(t)
	var frames []map[string]any
	seq := int64(0)
	for i := 0; i < 40; i++ {
		data := strings.Repeat(string(rune('a'+i%26)), 1024)
		frames = append(frames, map[string]any{"seq": seq, "stream": "stdout", "data": data})
		seq += 5 + int64(len(data))
	}
	total := seq
	api.handle("POST", "/api/v1/sandboxes/sb-1/execs", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusCreated, execJSON("exec-1", "running", nil))
	})
	api.handle("GET", "/api/v1/execs/exec-1/output", frameHandler(frames))
	api.handle("GET", "/api/v1/execs/exec-1", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, execJSON("exec-1", "finished", map[string]any{"cause": "exited", "exit_code": 0}))
	})
	cs := connect(t, clientAPI(api))
	body := structured(t, callTool(t, cs, "exec_run", map[string]any{
		"sandbox_id": "sb-1", "command": "yes", "wait_seconds": 10,
	}))
	size := 0
	for _, f := range body["output"].([]any) {
		size += len(f.(map[string]any)["data"].(string))
	}
	if size > 32<<10 {
		t.Fatalf("returned %d bytes, want at most 32 KiB", size)
	}
	if body["after"] != float64(total) {
		t.Fatalf("after = %v, want %d", body["after"], total)
	}
}

func TestExecRunRunningThenReattach(t *testing.T) {
	api := fakeAPI(t)
	var mu sync.Mutex
	first := []map[string]any{{"seq": 0, "stream": "stdout", "data": "one"}}
	all := []map[string]any{
		{"seq": 0, "stream": "stdout", "data": "one"},
		{"seq": 8, "stream": "stdout", "data": "two"},
	}
	finished := false
	api.handle("POST", "/api/v1/sandboxes/sb-1/execs", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusCreated, execJSON("exec-1", "running", nil))
	})
	api.handle("GET", "/api/v1/execs/exec-1/output", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		page := first
		if finished {
			page = all
		}
		writeFrames(w, r, page)
	})
	api.handle("GET", "/api/v1/execs/exec-1", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		state := "running"
		var result any
		if finished {
			state = "finished"
			result = map[string]any{"cause": "exited", "exit_code": 0}
		}
		writeJSON(w, http.StatusOK, execJSON("exec-1", state, result))
	})
	cs := connect(t, clientAPI(api))

	run := structured(t, callTool(t, cs, "exec_run", map[string]any{
		"sandbox_id": "sb-1", "command": "slow", "wait_seconds": 0,
	}))
	if run["state"] != "running" {
		t.Fatalf("state = %v, want running", run["state"])
	}
	if got := framesOf(t, run); got != "stdout:one" {
		t.Fatalf("first output = %q", got)
	}
	after := run["after"].(float64)

	mu.Lock()
	finished = true
	mu.Unlock()
	out := structured(t, callTool(t, cs, "exec_output", map[string]any{
		"exec_id": "exec-1", "after": after, "wait_seconds": 5,
	}))
	if got := framesOf(t, out); got != "stdout:two" {
		t.Fatalf("reattached output = %q, want stdout:two (no gaps, no duplicates)", got)
	}
	if out["next_after"] != float64(16) {
		t.Fatalf("next_after = %v, want 16", out["next_after"])
	}
	if out["state"] != "finished" {
		t.Fatalf("state = %v, want finished", out["state"])
	}
}

func TestExecOutputTailWithoutAfter(t *testing.T) {
	api := fakeAPI(t)
	frames := []map[string]any{
		{"seq": 0, "stream": "stdout", "data": "one"},
		{"seq": 8, "stream": "stdout", "data": "two"},
	}
	api.handle("GET", "/api/v1/execs/exec-1/output", frameHandler(frames))
	api.handle("GET", "/api/v1/execs/exec-1", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, execJSON("exec-1", "finished", map[string]any{"cause": "exited", "exit_code": 3}))
	})
	cs := connect(t, clientAPI(api))
	body := structured(t, callTool(t, cs, "exec_output", map[string]any{"exec_id": "exec-1"}))
	if got := framesOf(t, body); got != "stdout:one|stdout:two" {
		t.Fatalf("tail = %q, want stdout:one|stdout:two", got)
	}
	if body["next_after"] != float64(16) {
		t.Fatalf("next_after = %v, want 16", body["next_after"])
	}
	if body["state"] != "finished" {
		t.Fatalf("state = %v", body["state"])
	}
	result, _ := body["result"].(map[string]any)
	if result["exit_code"] != float64(3) {
		t.Fatalf("exit_code = %v", result["exit_code"])
	}
}

func TestExecOutputTailWaitsForNewOutput(t *testing.T) {
	api := fakeAPI(t)
	reads := 0
	api.handle("GET", "/api/v1/execs/exec-1/output", func(w http.ResponseWriter, r *http.Request) {
		after, _ := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
		switch {
		case after == 0:
			writeJSON(w, http.StatusOK, []map[string]any{
				{"seq": 0, "stream": "stdout", "data": "old"},
			})
		case after == 8:
			// The first read is the tail scan; the second is the wait loop.
			reads++
			if reads < 2 {
				writeJSON(w, http.StatusOK, []map[string]any{})
				return
			}
			writeJSON(w, http.StatusOK, []map[string]any{
				{"seq": 8, "stream": "stdout", "data": "new"},
			})
		default:
			writeJSON(w, http.StatusOK, []map[string]any{})
		}
	})
	api.handle("GET", "/api/v1/execs/exec-1", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, execJSON("exec-1", "running", nil))
	})
	cs := connect(t, clientAPI(api))
	body := structured(t, callTool(t, cs, "exec_output", map[string]any{
		"exec_id": "exec-1", "wait_seconds": 5,
	}))
	if got := framesOf(t, body); got != "stdout:old|stdout:new" {
		t.Fatalf("tail = %q, want old plus new", got)
	}
	if body["next_after"] != float64(16) {
		t.Fatalf("next_after = %v, want 16", body["next_after"])
	}
	if body["state"] != "running" {
		t.Fatalf("state = %v, want running", body["state"])
	}
}

func TestExecOutputWithAfterReturnsExistingFramesImmediately(t *testing.T) {
	api := fakeAPI(t)
	api.handle("GET", "/api/v1/execs/exec-1/output", frameHandler([]map[string]any{
		{"seq": 0, "stream": "stdout", "data": "one"},
	}))
	api.handle("GET", "/api/v1/execs/exec-1", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, execJSON("exec-1", "running", nil))
	})
	cs := connect(t, clientAPI(api))
	start := time.Now()
	body := structured(t, callTool(t, cs, "exec_output", map[string]any{
		"exec_id": "exec-1", "after": 0, "wait_seconds": 5,
	}))
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("waited %v for frames that already existed", elapsed)
	}
	if got := framesOf(t, body); got != "stdout:one" {
		t.Fatalf("output = %q, want stdout:one", got)
	}
	if body["next_after"] != float64(8) {
		t.Fatalf("next_after = %v, want 8", body["next_after"])
	}
}

func TestPortURLReturnsOnlyURL(t *testing.T) {
	api := fakeAPI(t)
	api.handle("POST", "/api/v1/sandboxes/sb-1/ports/8080/ticket", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"url": "https://sb-1-8080.example"})
	})
	cs := connect(t, clientAPI(api))
	body := structured(t, callTool(t, cs, "port_url", map[string]any{"sandbox_id": "sb-1", "port": 8080}))
	if body["url"] != "https://sb-1-8080.example" {
		t.Fatalf("url = %v", body["url"])
	}
	if _, ok := body["expires_in_seconds"]; ok {
		t.Fatalf("port_url still returns expires_in_seconds: %#v", body)
	}
}

func TestExecOutputUnknownIDIsNotFound(t *testing.T) {
	api := fakeAPI(t)
	api.handle("GET", "/api/v1/execs/nope/output", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusNotFound, map[string]any{"code": "not_found", "detail": "no such Exec"})
	})
	cs := connect(t, clientAPI(api))
	result := callTool(t, cs, "exec_output", map[string]any{"exec_id": "nope"})
	if code := errorCode(t, result); code != "not_found" {
		t.Fatalf("code = %q, want not_found", code)
	}
}

func TestExecRunSendsProgress(t *testing.T) {
	api := fakeAPI(t)
	var mu sync.Mutex
	polls := 0
	api.handle("POST", "/api/v1/sandboxes/sb-1/execs", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusCreated, execJSON("exec-1", "running", nil))
	})
	api.handle("GET", "/api/v1/execs/exec-1/output", frameHandler([]map[string]any{
		{"seq": 0, "stream": "stdout", "data": "abc"},
	}))
	api.handle("GET", "/api/v1/execs/exec-1", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		polls++
		state := "running"
		if polls >= 3 {
			state = "finished"
		}
		mu.Unlock()
		writeJSON(w, http.StatusOK, execJSON("exec-1", state, map[string]any{"cause": "exited", "exit_code": 0}))
	})

	var notifications []*sdk.ProgressNotificationParams
	var muN sync.Mutex
	serverTransport, clientTransport := sdk.NewInMemoryTransports()
	if _, err := newServerFor(api).Connect(context.Background(), serverTransport, nil); err != nil {
		t.Fatalf("connect server: %v", err)
	}
	cs, err := sdk.NewClient(&sdk.Implementation{Name: "test", Version: "0"}, &sdk.ClientOptions{
		ProgressNotificationHandler: func(_ context.Context, req *sdk.ProgressNotificationClientRequest) {
			muN.Lock()
			notifications = append(notifications, req.Params)
			muN.Unlock()
		},
	}).Connect(context.Background(), clientTransport, nil)
	if err != nil {
		t.Fatalf("connect client: %v", err)
	}
	t.Cleanup(func() { cs.Close() })

	params := &sdk.CallToolParams{
		Name:      "exec_run",
		Arguments: map[string]any{"sandbox_id": "sb-1", "command": "x", "wait_seconds": 10},
	}
	params.SetProgressToken("p1")
	result, err := cs.CallTool(context.Background(), params)
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if result.IsError {
		t.Fatalf("exec_run failed: %#v", result.Content)
	}
	muN.Lock()
	defer muN.Unlock()
	if len(notifications) == 0 {
		t.Fatal("no progress notifications")
	}
	if notifications[len(notifications)-1].Progress < 3 {
		t.Fatalf("progress = %v, want at least the output byte count", notifications[len(notifications)-1].Progress)
	}
}

// Helpers for the fake Exec API.

func execJSON(id, state string, result any) map[string]any {
	return map[string]any{
		"id": id, "sandbox_id": "sb-1", "argv": []string{"sh", "-c", "x"},
		"cwd": "", "state": state, "result": result, "log_truncated": false,
		"accepted_at": "2026-01-01T00:00:00Z",
	}
}

// frameHandler serves frames at or after the requested byte offset.
func frameHandler(frames []map[string]any) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		writeFrames(w, r, frames)
	}
}

func writeFrames(w http.ResponseWriter, r *http.Request, frames []map[string]any) {
	after, _ := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
	out := []map[string]any{}
	for _, f := range frames {
		if seqOf(f["seq"]) >= after {
			out = append(out, f)
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func seqOf(v any) int64 {
	switch n := v.(type) {
	case int:
		return int64(n)
	case int64:
		return n
	case float64:
		return int64(n)
	}
	return 0
}

// framesOf renders the output frames as stream:data, in order.
func framesOf(t *testing.T, body map[string]any) string {
	t.Helper()
	var b strings.Builder
	for _, raw := range body["output"].([]any) {
		f := raw.(map[string]any)
		data := f["data"].(string)
		if f["encoding"] == "base64" {
			decoded, err := base64.StdEncoding.DecodeString(data)
			if err != nil {
				t.Fatalf("bad base64 frame: %v", err)
			}
			data = string(decoded)
		}
		fmt.Fprintf(&b, "%s:%s|", f["stream"], data)
	}
	return strings.TrimSuffix(b.String(), "|")
}
