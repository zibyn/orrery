package mcpserver_test

import (
	"encoding/json"
	"net/http"
	"sync/atomic"
	"testing"
	"time"
)

func resourceJSON(id, name string) map[string]any {
	return map[string]any{
		"id":                 id,
		"name":               name,
		"current_version_id": nil,
		"created_at":         "2026-01-01T00:00:00Z",
	}
}

func resourceVersionJSON(id, resourceID, state string) map[string]any {
	return map[string]any{
		"id":          id,
		"resource_id": resourceID,
		"address":     "example.com/one:v1",
		"size":        1024,
		"state":       state,
		"cause":       nil,
		"provenance":  map[string]any{"source": "upload"},
		"created_at":  "2026-01-01T00:00:00Z",
		"expires_at":  nil,
	}
}

func TestResourceListPassesPagination(t *testing.T) {
	api := fakeAPI(t)
	api.handle("GET", "/api/v1/resources", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("limit") != "5" || q.Get("cursor") != "c1" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"code": "invalid_request", "detail": "bad pagination"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"items":       []any{resourceJSON("res-1", "one")},
			"next_cursor": "c2",
		})
	})
	cs := connect(t, clientAPI(api))
	body := structured(t, callTool(t, cs, "resource_list", map[string]any{"limit": 5, "cursor": "c1"}))
	items, _ := body["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("items = %#v", body["items"])
	}
	if got := items[0].(map[string]any)["name"]; got != "one" {
		t.Fatalf("name = %v, want one", got)
	}
	if body["next_cursor"] != "c2" {
		t.Fatalf("next_cursor = %v, want c2", body["next_cursor"])
	}
}

func TestResourceVersionsPassesPagination(t *testing.T) {
	api := fakeAPI(t)
	api.handle("GET", "/api/v1/resources/res-1/versions", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("limit") != "7" || q.Get("cursor") != "c1" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"code": "invalid_request", "detail": "bad pagination"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"items":       []any{resourceVersionJSON("ver-1", "res-1", "ready")},
			"next_cursor": nil,
		})
	})
	cs := connect(t, clientAPI(api))
	body := structured(t, callTool(t, cs, "resource_versions", map[string]any{
		"resource_id": "res-1", "limit": 7, "cursor": "c1",
	}))
	items, _ := body["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("items = %#v", body["items"])
	}
	if got := items[0].(map[string]any)["id"]; got != "ver-1" {
		t.Fatalf("id = %v, want ver-1", got)
	}
}

func TestResourceVersionGet(t *testing.T) {
	api := fakeAPI(t)
	api.handle("GET", "/api/v1/resources/res-1/versions/ver-1", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, resourceVersionJSON("ver-1", "res-1", "ready"))
	})
	cs := connect(t, clientAPI(api))
	body := structured(t, callTool(t, cs, "resource_version", map[string]any{
		"resource_id": "res-1", "version": "ver-1",
	}))
	if body["id"] != "ver-1" || body["resource_id"] != "res-1" || body["state"] != "ready" {
		t.Fatalf("body = %#v", body)
	}
}

func TestResourceUnknownIDIsNotFound(t *testing.T) {
	api := fakeAPI(t)
	api.handle("GET", "/api/v1/resources/missing/versions", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusNotFound, map[string]any{"code": "not_found", "detail": "no such Resource"})
	})
	api.handle("GET", "/api/v1/resources/missing/versions/ver-1", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusNotFound, map[string]any{"code": "not_found", "detail": "no such Resource"})
	})
	cs := connect(t, clientAPI(api))
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"resource_versions", map[string]any{"resource_id": "missing"}},
		{"resource_version", map[string]any{"resource_id": "missing", "version": "ver-1"}},
	} {
		result := callTool(t, cs, tc.name, tc.args)
		if code := errorCode(t, result); code != "not_found" {
			t.Errorf("%s: code = %q, want not_found", tc.name, code)
		}
	}
}

func TestResourceArgumentsAreValidated(t *testing.T) {
	cs := connect(t, clientAPI(fakeAPI(t)))
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"resource_versions", map[string]any{"resource_id": ""}},
		{"resource_version", map[string]any{"resource_id": "res-1"}},
		{"resource_version", map[string]any{"resource_id": "", "version": "ver-1"}},
	} {
		result := callTool(t, cs, tc.name, tc.args)
		if code := errorCode(t, result); code != "invalid_request" {
			t.Errorf("%s %v: code = %q, want invalid_request", tc.name, tc.args, code)
		}
	}
}

// publishBody decodes a publish request without failing from the handler
// goroutine.
func publishBody(r *http.Request) map[string]string {
	var body map[string]string
	_ = json.NewDecoder(r.Body).Decode(&body)
	return body
}

func TestPublishSandbox(t *testing.T) {
	api := fakeAPI(t)
	requests := make(chan map[string]string, 1)
	api.handle("POST", "/api/v1/sandboxes/sb-1/publish", func(w http.ResponseWriter, r *http.Request) {
		requests <- publishBody(r)
		writeJSON(w, http.StatusOK, resourceVersionJSON("ver-1", "res-1", "pending"))
	})
	api.handle("GET", "/api/v1/resources/res-1/versions/ver-1", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, resourceVersionJSON("ver-1", "res-1", "ready"))
	})
	cs := connect(t, clientAPI(api))
	body := structured(t, callTool(t, cs, "sandbox_publish", map[string]any{
		"sandbox_id": "sb-1", "path": "out", "resource": "res-1",
	}))
	if body["id"] != "ver-1" || body["state"] != "ready" {
		t.Fatalf("result = %#v", body)
	}
	if got := <-requests; got["path"] != "out" || got["resource"] != "res-1" {
		t.Fatalf("publish request = %#v", got)
	}
}

func TestPublishVolume(t *testing.T) {
	api := fakeAPI(t)
	requests := make(chan map[string]string, 1)
	api.handle("POST", "/api/v1/volumes/vol-1/publish", func(w http.ResponseWriter, r *http.Request) {
		requests <- publishBody(r)
		writeJSON(w, http.StatusOK, resourceVersionJSON("ver-1", "res-1", "pending"))
	})
	api.handle("GET", "/api/v1/resources/res-1/versions/ver-1", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, resourceVersionJSON("ver-1", "res-1", "ready"))
	})
	cs := connect(t, clientAPI(api))
	body := structured(t, callTool(t, cs, "volume_publish", map[string]any{
		"volume_id": "vol-1", "path": "out", "resource": "res-1",
	}))
	if body["id"] != "ver-1" || body["state"] != "ready" {
		t.Fatalf("result = %#v", body)
	}
	if got := <-requests; got["path"] != "out" || got["resource"] != "res-1" {
		t.Fatalf("publish request = %#v", got)
	}
}

func TestPublishWaitsForReady(t *testing.T) {
	api := fakeAPI(t)
	var gets atomic.Int32
	api.handle("POST", "/api/v1/sandboxes/sb-1/publish", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, resourceVersionJSON("ver-1", "res-1", "pending"))
	})
	api.handle("GET", "/api/v1/resources/res-1/versions/ver-1", func(w http.ResponseWriter, r *http.Request) {
		state := "pending"
		if gets.Add(1) > 1 {
			state = "ready"
		}
		writeJSON(w, http.StatusOK, resourceVersionJSON("ver-1", "res-1", state))
	})
	cs := connect(t, clientAPI(api))
	body := structured(t, callTool(t, cs, "sandbox_publish", map[string]any{
		"sandbox_id": "sb-1", "path": "out", "resource": "res-1",
	}))
	if body["state"] != "ready" || body["id"] != "ver-1" {
		t.Fatalf("result = %#v", body)
	}
	if gets.Load() < 2 {
		t.Fatalf("polled %d times, want at least 2", gets.Load())
	}
}

func TestPublishTimeoutReturnsPending(t *testing.T) {
	api := fakeAPI(t)
	api.handle("POST", "/api/v1/sandboxes/sb-1/publish", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, resourceVersionJSON("ver-1", "res-1", "pending"))
	})
	api.handle("GET", "/api/v1/resources/res-1/versions/ver-1", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, resourceVersionJSON("ver-1", "res-1", "pending"))
	})
	cs := connect(t, clientAPI(api))
	start := time.Now()
	body := structured(t, callTool(t, cs, "sandbox_publish", map[string]any{
		"sandbox_id": "sb-1", "path": "out", "resource": "res-1", "wait_seconds": 1,
	}))
	if body["state"] != "pending" || body["id"] != "ver-1" {
		t.Fatalf("result = %#v", body)
	}
	if elapsed := time.Since(start); elapsed < time.Second {
		t.Fatalf("returned after %v, want at least 1s", elapsed)
	}
}

func TestPublishZeroWaitReturnsImmediately(t *testing.T) {
	api := fakeAPI(t)
	var gets atomic.Int32
	api.handle("POST", "/api/v1/sandboxes/sb-1/publish", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, resourceVersionJSON("ver-1", "res-1", "pending"))
	})
	api.handle("GET", "/api/v1/resources/res-1/versions/ver-1", func(w http.ResponseWriter, r *http.Request) {
		gets.Add(1)
		writeJSON(w, http.StatusOK, resourceVersionJSON("ver-1", "res-1", "pending"))
	})
	cs := connect(t, clientAPI(api))
	body := structured(t, callTool(t, cs, "sandbox_publish", map[string]any{
		"sandbox_id": "sb-1", "path": "out", "resource": "res-1", "wait_seconds": 0,
	}))
	if body["state"] != "pending" || body["id"] != "ver-1" {
		t.Fatalf("result = %#v", body)
	}
	if gets.Load() != 1 {
		t.Fatalf("read the version %d times, want 1", gets.Load())
	}
}

func TestPublishFailedCarriesCause(t *testing.T) {
	api := fakeAPI(t)
	failed := resourceVersionJSON("ver-1", "res-1", "failed")
	failed["cause"] = "disk full"
	api.handle("POST", "/api/v1/volumes/vol-1/publish", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, resourceVersionJSON("ver-1", "res-1", "pending"))
	})
	api.handle("GET", "/api/v1/resources/res-1/versions/ver-1", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, failed)
	})
	cs := connect(t, clientAPI(api))
	body := structured(t, callTool(t, cs, "volume_publish", map[string]any{
		"volume_id": "vol-1", "path": "out", "resource": "res-1",
	}))
	if body["state"] != "failed" || body["cause"] != "disk full" {
		t.Fatalf("result = %#v", body)
	}
}

func TestPublishPollFailureKeepsVersion(t *testing.T) {
	for _, tc := range []struct {
		name  string
		route string
		args  map[string]any
	}{
		{
			name:  "sandbox",
			route: "/api/v1/sandboxes/sb-1/publish",
			args:  map[string]any{"sandbox_id": "sb-1", "path": "out", "resource": "res-1"},
		},
		{
			name:  "volume",
			route: "/api/v1/volumes/vol-1/publish",
			args:  map[string]any{"volume_id": "vol-1", "path": "out", "resource": "res-1"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := fakeAPI(t)
			api.handle("POST", tc.route, func(w http.ResponseWriter, r *http.Request) {
				writeJSON(w, http.StatusOK, resourceVersionJSON("ver-1", "res-1", "pending"))
			})
			api.handle("GET", "/api/v1/resources/res-1/versions/ver-1", func(w http.ResponseWriter, r *http.Request) {
				writeJSON(w, http.StatusServiceUnavailable, map[string]any{"code": "unavailable", "detail": "try again"})
			})
			cs := connect(t, clientAPI(api))
			result := callTool(t, cs, tc.name+"_publish", tc.args)
			if result.IsError {
				t.Fatalf("result is an error: %#v", result.Content)
			}
			body := structured(t, result)
			if body["id"] != "ver-1" || body["state"] != "pending" {
				t.Fatalf("result = %#v, want the created pending version", body)
			}
		})
	}
}

func TestPublishArgumentsAreValidated(t *testing.T) {
	cs := connect(t, clientAPI(fakeAPI(t)))
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"sandbox_publish", map[string]any{"path": "out", "resource": "res-1"}},
		{"sandbox_publish", map[string]any{"sandbox_id": "sb-1", "resource": "res-1"}},
		{"sandbox_publish", map[string]any{"sandbox_id": "sb-1", "path": "out"}},
		{"volume_publish", map[string]any{"path": "out", "resource": "res-1"}},
		{"volume_publish", map[string]any{"volume_id": "vol-1", "resource": "res-1"}},
		{"volume_publish", map[string]any{"volume_id": "vol-1", "path": "out"}},
		{"sandbox_publish", map[string]any{"sandbox_id": "sb-1", "path": "out", "resource": "res-1", "wait_seconds": 301}},
	} {
		result := callTool(t, cs, tc.name, tc.args)
		if code := errorCode(t, result); code != "invalid_request" {
			t.Errorf("%s %v: code = %q, want invalid_request", tc.name, tc.args, code)
		}
	}
}
