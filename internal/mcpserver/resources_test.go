package mcpserver_test

import (
	"net/http"
	"testing"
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
	api.handle("GET", "/api/v1/resources/missing", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusNotFound, map[string]any{"code": "not_found", "detail": "no such Resource"})
	})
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
