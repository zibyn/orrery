package client

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

func TestTemplateMethodsUseTemplatesAPIAndFields(t *testing.T) {
	var calls []string
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.Path)
		var body map[string]any
		if r.ContentLength != 0 {
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatalf("decode %s %s body: %v", r.Method, r.URL.Path, err)
			}
		}
		bodies = append(bodies, body)
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/templates":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "tpl-1", "name": "base", "description": "ubuntu 24.04",
				"default": true, "default_gpu": false,
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/templates":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []any{map[string]any{
					"id": "tpl-1", "name": "base", "description": "ubuntu 24.04",
					"default": true, "default_gpu": true,
				}},
				"next_cursor": nil,
			})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/versions"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "ver-1", "template_id": "tpl-1", "state": "building", "source": "import",
			})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/versions/ver-1"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "ver-1", "template_id": "tpl-1", "state": "ready", "source": "import",
			})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/versions"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items":       []any{map[string]any{"id": "ver-1", "template_id": "tpl-1"}},
				"next_cursor": nil,
			})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/cancel"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "ver-1", "template_id": "tpl-1", "state": "cancelled", "source": "import",
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "tpl-1", "name": "base", "current_version_id": "ver-1",
			})
		}
	}))
	defer srv.Close()

	c := New(srv.URL, "tok")
	ctx := context.Background()

	created, err := c.CreateTemplate(ctx, "base", "ubuntu 24.04")
	if err != nil {
		t.Fatalf("CreateTemplate: %v", err)
	}
	if created.Description != "ubuntu 24.04" || !created.Default || created.DefaultGPU {
		t.Fatalf("Template = %+v", created)
	}

	list, err := c.ListTemplates(ctx, 10, "abc")
	if err != nil {
		t.Fatalf("ListTemplates: %v", err)
	}
	if len(list.Items) != 1 || list.Items[0].Description != "ubuntu 24.04" ||
		!list.Items[0].Default || !list.Items[0].DefaultGPU {
		t.Fatalf("TemplateList = %+v", list)
	}

	if _, err := c.GetTemplate(ctx, "tpl-1"); err != nil {
		t.Fatalf("GetTemplate: %v", err)
	}
	version, err := c.CreateTemplateVersion(ctx, "tpl-1",
		TemplateVersionRequest{Import: &TemplateImport{Ref: "docker.io/library/alpine:3"}}, "")
	if err != nil {
		t.Fatalf("CreateTemplateVersion: %v", err)
	}
	if version.TemplateID != "tpl-1" {
		t.Fatalf("TemplateVersion.TemplateID = %q, want tpl-1", version.TemplateID)
	}
	if _, err := c.GetTemplateVersion(ctx, "tpl-1", "ver-1"); err != nil {
		t.Fatalf("GetTemplateVersion: %v", err)
	}
	versions, err := c.ListTemplateVersions(ctx, "tpl-1", 5, "")
	if err != nil {
		t.Fatalf("ListTemplateVersions: %v", err)
	}
	if len(versions.Items) != 1 || versions.Items[0].TemplateID != "tpl-1" {
		t.Fatalf("TemplateVersionList = %+v", versions)
	}
	if _, err := c.SetTemplateCurrent(ctx, "tpl-1", "ver-1"); err != nil {
		t.Fatalf("SetTemplateCurrent: %v", err)
	}
	if _, err := c.CancelTemplateVersion(ctx, "tpl-1", "ver-1"); err != nil {
		t.Fatalf("CancelTemplateVersion: %v", err)
	}
	if _, err := c.DeleteTemplate(ctx, "tpl-1"); err != nil {
		t.Fatalf("DeleteTemplate: %v", err)
	}

	wantCalls := []string{
		"POST /api/v1/templates",
		"GET /api/v1/templates",
		"GET /api/v1/templates/tpl-1",
		"POST /api/v1/templates/tpl-1/versions",
		"GET /api/v1/templates/tpl-1/versions/ver-1",
		"GET /api/v1/templates/tpl-1/versions",
		"PUT /api/v1/templates/tpl-1/current",
		"POST /api/v1/templates/tpl-1/versions/ver-1/cancel",
		"DELETE /api/v1/templates/tpl-1",
	}
	if !reflect.DeepEqual(calls, wantCalls) {
		t.Fatalf("calls = %v, want %v", calls, wantCalls)
	}
	if bodies[0]["name"] != "base" || bodies[0]["description"] != "ubuntu 24.04" {
		t.Fatalf("create body = %v", bodies[0])
	}
	if bodies[3]["import"].(map[string]any)["ref"] != "docker.io/library/alpine:3" {
		t.Fatalf("version body = %v", bodies[3])
	}
	if bodies[6]["version"] != "ver-1" {
		t.Fatalf("current body = %v", bodies[6])
	}
}

func TestSandboxTemplateIsSentAndDecoded(t *testing.T) {
	var sent map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&sent); err != nil {
			t.Fatal(err)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "sb-1", "state": "pending", "template": "registry.example/templates/x@sha256:abc",
		})
	}))
	defer srv.Close()

	sb, err := New(srv.URL, "tok").CreateSandbox(context.Background(),
		CreateSandboxRequest{Template: ptr("tv-1")}, "")
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	if sent["template"] != "tv-1" {
		t.Fatalf("sent body = %v", sent)
	}
	if sb.Template != "registry.example/templates/x@sha256:abc" {
		t.Fatalf("Sandbox.Template = %q", sb.Template)
	}
}
