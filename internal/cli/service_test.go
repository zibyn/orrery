package cli

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// service create parses the comma-separated ports and consumers, sends the
// Idempotency-Key, and prints the created Service as JSON.
func TestServiceCLICreate(t *testing.T) {
	var (
		gotKey  string
		gotBody struct {
			Name             string   `json:"name"`
			Ports            []int32  `json:"ports"`
			AllowedConsumers []string `json:"allowed_consumers"`
		}
	)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/services", func(w http.ResponseWriter, r *http.Request) {
		gotKey = r.Header.Get("Idempotency-Key")
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Fatal(err)
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":"svc-1","name":"postgres","ports":[5432,5433],` +
			`"allowed_consumers":["sb-2"],"endpoints":[]}`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	code, stdout, stderr := runCLI(t, nil, "--api-url", srv.URL, "--token", "orr_test",
		"service", "create", "--ports", "5432,5433",
		"--allowed-consumers", "sb-2", "--idempotency-key", "k1", "postgres")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	if gotKey != "k1" {
		t.Fatalf("Idempotency-Key = %q", gotKey)
	}
	if gotBody.Name != "postgres" || len(gotBody.Ports) != 2 || gotBody.Ports[0] != 5432 ||
		gotBody.Ports[1] != 5433 || len(gotBody.AllowedConsumers) != 1 || gotBody.AllowedConsumers[0] != "sb-2" {
		t.Fatalf("body = %+v", gotBody)
	}
	if !strings.Contains(stdout, `"name": "postgres"`) || !strings.Contains(stdout, `"id": "svc-1"`) {
		t.Fatalf("stdout = %s", stdout)
	}
}

// service ls sends the page query and prints the ServiceList.
func TestServiceCLIList(t *testing.T) {
	var gotLimit, gotCursor string
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/services", func(w http.ResponseWriter, r *http.Request) {
		gotLimit = r.URL.Query().Get("limit")
		gotCursor = r.URL.Query().Get("cursor")
		_, _ = w.Write([]byte(`{"items":[{"id":"svc-1","name":"postgres","ports":[5432],` +
			`"allowed_consumers":[],"endpoints":[]}],"next_cursor":"next"}`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	code, stdout, stderr := runCLI(t, nil, "--api-url", srv.URL, "--token", "orr_test",
		"service", "ls", "--limit", "7", "--cursor", "abc")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	if gotLimit != "7" || gotCursor != "abc" {
		t.Fatalf("limit = %q, cursor = %q", gotLimit, gotCursor)
	}
	if !strings.Contains(stdout, `"name": "postgres"`) || !strings.Contains(stdout, `"next_cursor": "next"`) {
		t.Fatalf("stdout = %s", stdout)
	}
}

// service get and rm use the Service id path.
func TestServiceCLIGetAndRemove(t *testing.T) {
	var methods []string
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/services/svc-1", func(w http.ResponseWriter, r *http.Request) {
		methods = append(methods, r.Method)
		_, _ = w.Write([]byte(`{"id":"svc-1","name":"postgres","ports":[5432],` +
			`"allowed_consumers":[],"endpoints":[]}`))
	})
	mux.HandleFunc("DELETE /api/v1/services/svc-1", func(w http.ResponseWriter, r *http.Request) {
		methods = append(methods, r.Method)
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"id":"svc-1","name":"postgres","ports":[5432],` +
			`"allowed_consumers":[],"endpoints":[]}`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	global := []string{"--api-url", srv.URL, "--token", "orr_test"}
	if code, stdout, stderr := runCLI(t, nil, append(global, "service", "get", "svc-1")...); code != 0 {
		t.Fatalf("get: exit %d: %s", code, stderr)
	} else if !strings.Contains(stdout, `"name": "postgres"`) {
		t.Fatalf("get stdout = %s", stdout)
	}
	if code, _, stderr := runCLI(t, nil, append(global, "service", "rm", "svc-1")...); code != 0 {
		t.Fatalf("rm: exit %d: %s", code, stderr)
	}
	if len(methods) != 2 || methods[0] != http.MethodGet || methods[1] != http.MethodDelete {
		t.Fatalf("methods = %v, want [GET DELETE]", methods)
	}
}

// service endpoint add|ready|rm hit the Endpoint's natural key.
func TestServiceCLIEndpointCommands(t *testing.T) {
	var seen []string
	mux := http.NewServeMux()
	svc := `{"id":"svc-1","name":"postgres","ports":[5432],"allowed_consumers":[],` +
		`"endpoints":[{"sandbox_id":"sb-1","state":"ready","address":"10.0.0.5","ready":true}]}`
	mux.HandleFunc("POST /api/v1/services/svc-1/endpoints", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		seen = append(seen, r.Method+" "+body["sandbox_id"])
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":"svc-1","name":"postgres","ports":[5432],` +
			`"allowed_consumers":[],"endpoints":[]}`))
	})
	mux.HandleFunc("PATCH /api/v1/services/svc-1/endpoints/sb-1", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]bool
		_ = json.NewDecoder(r.Body).Decode(&body)
		seen = append(seen, r.Method+" ready="+map[bool]string{true: "true", false: "false"}[body["ready"]])
		_, _ = w.Write([]byte(svc))
	})
	mux.HandleFunc("DELETE /api/v1/services/svc-1/endpoints/sb-1", func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Method)
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(svc))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	global := []string{"--api-url", srv.URL, "--token", "orr_test"}
	for _, args := range [][]string{
		{"service", "endpoint", "add", "svc-1", "sb-1"},
		{"service", "endpoint", "ready", "svc-1", "sb-1"},
		{"service", "endpoint", "rm", "svc-1", "sb-1"},
	} {
		if code, _, stderr := runCLI(t, nil, append(global, args...)...); code != 0 {
			t.Fatalf("%v: exit %d: %s", args, code, stderr)
		}
	}
	want := []string{"POST sb-1", "PATCH ready=true", "DELETE"}
	if len(seen) != len(want) {
		t.Fatalf("seen = %v, want %v", seen, want)
	}
	for i := range want {
		if seen[i] != want[i] {
			t.Fatalf("seen = %v, want %v", seen, want)
		}
	}
}

// sandbox bindings|bind|unbind go through the consumer's Binding paths.
func TestCLISandboxBindCommands(t *testing.T) {
	var seen []string
	mux := http.NewServeMux()
	binding := `{"sandbox_id":"sb-1","service_id":"svc-1","service_name":"postgres","ports":[5432]}`
	mux.HandleFunc("GET /api/v1/sandboxes/sb-1/bindings", func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, "GET limit="+r.URL.Query().Get("limit"))
		_, _ = w.Write([]byte(`{"items":[` + binding + `],"next_cursor":null}`))
	})
	mux.HandleFunc("POST /api/v1/sandboxes/sb-1/bindings", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		seen = append(seen, "POST "+body["service"])
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(binding))
	})
	mux.HandleFunc("DELETE /api/v1/sandboxes/sb-1/bindings/svc-1", func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, "DELETE")
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(binding))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	global := []string{"--api-url", srv.URL, "--token", "orr_test"}

	code, stdout, stderr := runCLI(t, nil, append(global, "sandbox", "bindings", "--limit", "3", "sb-1")...)
	if code != 0 {
		t.Fatalf("bindings: exit %d: %s", code, stderr)
	}
	if !strings.Contains(stdout, `"service_name": "postgres"`) {
		t.Fatalf("bindings stdout = %s", stdout)
	}
	for _, args := range [][]string{
		{"sandbox", "bind", "sb-1", "svc-1"},
		{"sandbox", "unbind", "sb-1", "svc-1"},
	} {
		if code, _, stderr := runCLI(t, nil, append(global, args...)...); code != 0 {
			t.Fatalf("%v: exit %d: %s", args, code, stderr)
		}
	}
	want := []string{"GET limit=3", "POST svc-1", "DELETE"}
	if len(seen) != len(want) {
		t.Fatalf("seen = %v, want %v", seen, want)
	}
	for i := range want {
		if seen[i] != want[i] {
			t.Fatalf("seen = %v, want %v", seen, want)
		}
	}
}
