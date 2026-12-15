package cli

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestTemplateListUsesTemplatesAPI(t *testing.T) {
	var path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		_, _ = w.Write([]byte(`{"items":[{"id":"tpl-1","name":"ubuntu","description":"Ubuntu 24.04","default":true,"default_gpu":false}],"next_cursor":null}`))
	}))
	t.Cleanup(srv.Close)

	code, stdout, stderr := runCLI(t, nil, "--api-url", srv.URL, "--token", "orr_test", "template", "ls")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	if path != "/api/v1/templates" {
		t.Fatalf("path = %q, want /api/v1/templates", path)
	}
	if !strings.Contains(stdout, `"description": "Ubuntu 24.04"`) || !strings.Contains(stdout, `"default": true`) {
		t.Fatalf("stdout = %s", stdout)
	}
}

func TestTemplateImportFollowsVersionToReady(t *testing.T) {
	var paths []string
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/templates", func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.Method+" "+r.URL.Path)
		_, _ = w.Write([]byte(`{"items":[],"next_cursor":null}`))
	})
	mux.HandleFunc("POST /api/v1/templates", func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.Method+" "+r.URL.Path)
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["name"] != "ubuntu" {
			t.Errorf("create body = %v (%v)", body, err)
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":"tpl-1","name":"ubuntu"}`))
	})
	mux.HandleFunc("POST /api/v1/templates/tpl-1/versions", func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.Method+" "+r.URL.Path)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":"ver-1","template_id":"tpl-1","state":"building","source":"import"}`))
	})
	mux.HandleFunc("GET /api/v1/templates/tpl-1/versions/ver-1", func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.Method+" "+r.URL.Path)
		_, _ = w.Write([]byte(`{"id":"ver-1","template_id":"tpl-1","state":"ready","source":"import","digest":"sha256:abc"}`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	code, stdout, stderr := runCLI(t, nil, "--api-url", srv.URL, "--token", "orr_test",
		"template", "import", "ubuntu", "docker.io/library/alpine:3")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	want := []string{
		"GET /api/v1/templates",
		"POST /api/v1/templates",
		"POST /api/v1/templates/tpl-1/versions",
		"GET /api/v1/templates/tpl-1/versions/ver-1",
	}
	if strings.Join(paths, ",") != strings.Join(want, ",") {
		t.Fatalf("paths = %v, want %v", paths, want)
	}
	if !strings.Contains(stdout, `"template_id": "tpl-1"`) {
		t.Fatalf("stdout = %s", stdout)
	}
}
