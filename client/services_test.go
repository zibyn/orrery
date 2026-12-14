package client

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// CreateService sends the Service fields with its Idempotency-Key and decodes
// the response, Endpoints included (api.md §3).
func TestServiceCreateSendsRequestAndDecodesResponse(t *testing.T) {
	var (
		gotKey  string
		gotBody CreateServiceRequest
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/services" {
			t.Errorf("%s %s, want POST /api/v1/services", r.Method, r.URL.Path)
		}
		gotKey = r.Header.Get("Idempotency-Key")
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Fatal(err)
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":"svc-1","name":"postgres","ports":[5432],` +
			`"allowed_consumers":["sb-2"],` +
			`"endpoints":[{"sandbox_id":"sb-1","state":"ready","address":"10.0.0.5","ready":true}]}`))
	}))
	defer srv.Close()

	svc, err := New(srv.URL, "tok").CreateService(context.Background(), CreateServiceRequest{
		Name: "postgres", Ports: []int32{5432}, AllowedConsumers: []string{"sb-2"},
	}, "key-1")
	if err != nil {
		t.Fatal(err)
	}
	if gotKey != "key-1" {
		t.Fatalf("Idempotency-Key = %q", gotKey)
	}
	if gotBody.Name != "postgres" || len(gotBody.Ports) != 1 || gotBody.Ports[0] != 5432 ||
		len(gotBody.AllowedConsumers) != 1 || gotBody.AllowedConsumers[0] != "sb-2" {
		t.Fatalf("request body = %+v", gotBody)
	}
	if svc.ID != "svc-1" || svc.Name != "postgres" || len(svc.Ports) != 1 || svc.Ports[0] != 5432 {
		t.Fatalf("Service = %+v", svc)
	}
	if len(svc.Endpoints) != 1 {
		t.Fatalf("Endpoints = %+v, want one", svc.Endpoints)
	}
	if ep := svc.Endpoints[0]; ep.SandboxID != "sb-1" || ep.State != "ready" ||
		ep.Address != "10.0.0.5" || !ep.Ready {
		t.Fatalf("Endpoint = %+v", ep)
	}
}

// ListServices pages with the shared ?limit=&cursor= pair and decodes the
// ServiceList envelope.
func TestServiceListPages(t *testing.T) {
	var gotLimit, gotCursor string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/services" {
			t.Errorf("%s %s, want GET /api/v1/services", r.Method, r.URL.Path)
		}
		gotLimit = r.URL.Query().Get("limit")
		gotCursor = r.URL.Query().Get("cursor")
		_, _ = w.Write([]byte(`{"items":[{"id":"svc-1","name":"postgres","ports":[5432],` +
			`"allowed_consumers":[],"endpoints":[]}],"next_cursor":"next"}`))
	}))
	defer srv.Close()

	page, err := New(srv.URL, "tok").ListServices(context.Background(), 20, "abc")
	if err != nil {
		t.Fatal(err)
	}
	if gotLimit != "20" || gotCursor != "abc" {
		t.Fatalf("limit = %q, cursor = %q", gotLimit, gotCursor)
	}
	if len(page.Items) != 1 || page.Items[0].Name != "postgres" ||
		page.NextCursor == nil || *page.NextCursor != "next" {
		t.Fatalf("ServiceList = %+v", page)
	}
}

// GetService reads one Service and a problem answer becomes *Error.
func TestServiceGetDecodesAndMapsProblems(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/services/svc-1":
			_, _ = w.Write([]byte(`{"id":"svc-1","name":"postgres","ports":[5432],` +
				`"allowed_consumers":[],"endpoints":[]}`))
		default:
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"code":"not_found","detail":"no such Service"}`))
		}
	}))
	defer srv.Close()

	c := New(srv.URL, "tok")
	svc, err := c.GetService(context.Background(), "svc-1")
	if err != nil {
		t.Fatal(err)
	}
	if svc.ID != "svc-1" || svc.Name != "postgres" {
		t.Fatalf("Service = %+v", svc)
	}
	if _, err := c.GetService(context.Background(), "missing"); err == nil {
		t.Fatal("missing Service did not fail")
	} else if problem, ok := err.(*Error); !ok || problem.Status != http.StatusNotFound || problem.Code != "not_found" {
		t.Fatalf("error = %v, want 404 not_found", err)
	}
}

// DeleteService uses DELETE on the Service path.
func TestServiceDeleteUsesDelete(t *testing.T) {
	var gotMethod, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.Path
		_, _ = w.Write([]byte(`{"id":"svc-1","name":"postgres","ports":[5432],` +
			`"allowed_consumers":[],"endpoints":[]}`))
	}))
	defer srv.Close()

	if _, err := New(srv.URL, "tok").DeleteService(context.Background(), "svc-1"); err != nil {
		t.Fatal(err)
	}
	if gotMethod != http.MethodDelete || gotPath != "/api/v1/services/svc-1" {
		t.Fatalf("%s %s, want DELETE /api/v1/services/svc-1", gotMethod, gotPath)
	}
}

// AddServiceEndpoint posts the Sandbox id under the Service's endpoints and
// returns the updated Service.
func TestServiceAddEndpointPostsSandboxID(t *testing.T) {
	var gotBody map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/services/svc-1/endpoints" {
			t.Errorf("%s %s, want POST /api/v1/services/svc-1/endpoints", r.Method, r.URL.Path)
		}
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":"svc-1","name":"postgres","ports":[5432],` +
			`"allowed_consumers":[],` +
			`"endpoints":[{"sandbox_id":"sb-1","state":"ready","address":"10.0.0.5","ready":false}]}`))
	}))
	defer srv.Close()

	svc, err := New(srv.URL, "tok").AddServiceEndpoint(context.Background(), "svc-1", "sb-1")
	if err != nil {
		t.Fatal(err)
	}
	if gotBody["sandbox_id"] != "sb-1" {
		t.Fatalf("body = %+v", gotBody)
	}
	if len(svc.Endpoints) != 1 || svc.Endpoints[0].SandboxID != "sb-1" || svc.Endpoints[0].Ready {
		t.Fatalf("Service = %+v, want one not-ready Endpoint", svc)
	}
}

// SetServiceEndpointReady PATCHes only the ready flag.
func TestServiceEndpointReadyPatchesReady(t *testing.T) {
	var gotBody map[string]bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPatch || r.URL.Path != "/api/v1/services/svc-1/endpoints/sb-1" {
			t.Errorf("%s %s, want PATCH /api/v1/services/svc-1/endpoints/sb-1", r.Method, r.URL.Path)
		}
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		_, _ = w.Write([]byte(`{"id":"svc-1","name":"postgres","ports":[5432],` +
			`"allowed_consumers":[],` +
			`"endpoints":[{"sandbox_id":"sb-1","state":"ready","address":"10.0.0.5","ready":true}]}`))
	}))
	defer srv.Close()

	svc, err := New(srv.URL, "tok").SetServiceEndpointReady(context.Background(), "svc-1", "sb-1", true)
	if err != nil {
		t.Fatal(err)
	}
	if !gotBody["ready"] || len(gotBody) != 1 {
		t.Fatalf("body = %+v, want only ready:true", gotBody)
	}
	if len(svc.Endpoints) != 1 || !svc.Endpoints[0].Ready {
		t.Fatalf("Service = %+v, want a ready Endpoint", svc)
	}
}

// RemoveServiceEndpoint uses DELETE on the Endpoint's natural key.
func TestServiceRemoveEndpointUsesDelete(t *testing.T) {
	var gotMethod, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.Path
		_, _ = w.Write([]byte(`{"id":"svc-1","name":"postgres","ports":[5432],` +
			`"allowed_consumers":[],"endpoints":[]}`))
	}))
	defer srv.Close()

	if _, err := New(srv.URL, "tok").RemoveServiceEndpoint(context.Background(), "svc-1", "sb-1"); err != nil {
		t.Fatal(err)
	}
	if gotMethod != http.MethodDelete || gotPath != "/api/v1/services/svc-1/endpoints/sb-1" {
		t.Fatalf("%s %s, want DELETE /api/v1/services/svc-1/endpoints/sb-1", gotMethod, gotPath)
	}
}

// CreateSandboxBinding posts {service} under the consumer and decodes the
// Binding, whose Ports are the Service's whole grant.
func TestBindingCreatePostsService(t *testing.T) {
	var gotBody map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/sandboxes/sb-1/bindings" {
			t.Errorf("%s %s, want POST /api/v1/sandboxes/sb-1/bindings", r.Method, r.URL.Path)
		}
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"sandbox_id":"sb-1","service_id":"svc-1",` +
			`"service_name":"postgres","ports":[5432]}`))
	}))
	defer srv.Close()

	binding, err := New(srv.URL, "tok").CreateSandboxBinding(context.Background(), "sb-1", "svc-1")
	if err != nil {
		t.Fatal(err)
	}
	if gotBody["service"] != "svc-1" {
		t.Fatalf("body = %+v", gotBody)
	}
	if binding.SandboxID != "sb-1" || binding.ServiceID != "svc-1" ||
		binding.ServiceName != "postgres" || len(binding.Ports) != 1 || binding.Ports[0] != 5432 {
		t.Fatalf("Binding = %+v", binding)
	}
}

// ListSandboxBindings pages a consumer's Bindings.
func TestBindingListPages(t *testing.T) {
	var gotLimit, gotCursor string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/sandboxes/sb-1/bindings" {
			t.Errorf("%s %s, want GET /api/v1/sandboxes/sb-1/bindings", r.Method, r.URL.Path)
		}
		gotLimit = r.URL.Query().Get("limit")
		gotCursor = r.URL.Query().Get("cursor")
		_, _ = w.Write([]byte(`{"items":[{"sandbox_id":"sb-1","service_id":"svc-1",` +
			`"service_name":"postgres","ports":[5432]}],"next_cursor":"next"}`))
	}))
	defer srv.Close()

	page, err := New(srv.URL, "tok").ListSandboxBindings(context.Background(), "sb-1", 5, "abc")
	if err != nil {
		t.Fatal(err)
	}
	if gotLimit != "5" || gotCursor != "abc" {
		t.Fatalf("limit = %q, cursor = %q", gotLimit, gotCursor)
	}
	if len(page.Items) != 1 || page.Items[0].ServiceName != "postgres" ||
		page.NextCursor == nil || *page.NextCursor != "next" {
		t.Fatalf("SandboxBindingList = %+v", page)
	}
}

// DeleteSandboxBinding uses DELETE on the Binding's natural key.
func TestBindingDeleteUsesDelete(t *testing.T) {
	var gotMethod, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.Path
		_, _ = w.Write([]byte(`{"sandbox_id":"sb-1","service_id":"svc-1",` +
			`"service_name":"postgres","ports":[5432]}`))
	}))
	defer srv.Close()

	if _, err := New(srv.URL, "tok").DeleteSandboxBinding(context.Background(), "sb-1", "svc-1"); err != nil {
		t.Fatal(err)
	}
	if gotMethod != http.MethodDelete || gotPath != "/api/v1/sandboxes/sb-1/bindings/svc-1" {
		t.Fatalf("%s %s, want DELETE /api/v1/sandboxes/sb-1/bindings/svc-1", gotMethod, gotPath)
	}
}
