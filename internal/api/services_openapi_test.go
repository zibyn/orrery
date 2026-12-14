package api

import (
	"io"
	"log/slog"
	"strings"
	"testing"
)

// The Service, Endpoint and Binding routes that can return 422 unsupported
// (api.md §3) must list that problem response in the OpenAPI document, and
// every Service/Endpoint/Binding route documents 400/404 problem responses.
func TestServiceOpenAPIProblemResponses(t *testing.T) {
	s := &Server{log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	doc := s.OpenAPIDocument()
	paths, ok := doc["paths"].(map[string]any)
	if !ok {
		t.Fatal("OpenAPI document has no paths")
	}

	// Routes whose handlers can reject placement or local Runtime with 422.
	for _, tc := range []struct {
		method   string
		path     string
		op       string
		statuses []string
	}{
		{"POST", "/api/v1/services", "createService", []string{"200", "201", "422", "429"}},
		{"POST", "/api/v1/services/{id}/endpoints", "createServiceEndpoint", []string{"200", "201", "422"}},
		{"PATCH", "/api/v1/services/{id}/endpoints/{sandbox_id}", "setServiceEndpointReady", []string{"200", "422"}},
		{"POST", "/api/v1/sandboxes/{id}/bindings", "createSandboxBinding", []string{"200", "201", "422"}},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			item, ok := paths[tc.path].(map[string]any)
			if !ok {
				t.Fatalf("%s is not documented", tc.path)
			}
			op, ok := item[strings.ToLower(tc.method)].(map[string]any)
			if !ok {
				t.Fatalf("%s %s is not documented", tc.method, tc.path)
			}
			if op["operationId"] != tc.op {
				t.Fatalf("operationId = %v, want %s", op["operationId"], tc.op)
			}
			responses, ok := op["responses"].(map[string]any)
			if !ok {
				t.Fatal("route has no responses")
			}
			for _, status := range append(tc.statuses, "400", "404") {
				response, ok := responses[status].(map[string]any)
				if !ok {
					t.Errorf("no %s response", status)
					continue
				}
				if status == "422" || status == "400" || status == "404" {
					checkProblemResponse(t, status, response)
				}
			}
		})
	}

	// Every route in the Service/Endpoint/Binding surface documents 400/404.
	for _, tc := range []struct {
		method string
		path   string
		op     string
	}{
		{"POST", "/api/v1/services", "createService"},
		{"GET", "/api/v1/services", "listServices"},
		{"GET", "/api/v1/services/{id}", "getService"},
		{"DELETE", "/api/v1/services/{id}", "deleteService"},
		{"POST", "/api/v1/services/{id}/endpoints", "createServiceEndpoint"},
		{"PATCH", "/api/v1/services/{id}/endpoints/{sandbox_id}", "setServiceEndpointReady"},
		{"DELETE", "/api/v1/services/{id}/endpoints/{sandbox_id}", "deleteServiceEndpoint"},
		{"POST", "/api/v1/sandboxes/{id}/bindings", "createSandboxBinding"},
		{"GET", "/api/v1/sandboxes/{id}/bindings", "listSandboxBindings"},
		{"DELETE", "/api/v1/sandboxes/{id}/bindings/{service}", "deleteSandboxBinding"},
	} {
		t.Run("problem "+tc.method+" "+tc.path, func(t *testing.T) {
			item, ok := paths[tc.path].(map[string]any)
			if !ok {
				t.Fatalf("%s is not documented", tc.path)
			}
			op, ok := item[strings.ToLower(tc.method)].(map[string]any)
			if !ok {
				t.Fatalf("%s %s is not documented", tc.method, tc.path)
			}
			if op["operationId"] != tc.op {
				t.Fatalf("operationId = %v, want %s", op["operationId"], tc.op)
			}
			responses, ok := op["responses"].(map[string]any)
			if !ok {
				t.Fatal("route has no responses")
			}
			for _, status := range []string{"400", "404"} {
				response, ok := responses[status].(map[string]any)
				if !ok {
					t.Errorf("no %s problem response", status)
					continue
				}
				checkProblemResponse(t, status, response)
			}
		})
	}
}

// checkProblemResponse asserts the status advertises an application/problem+json
// Problem body, the shape problemResponse produces.
func checkProblemResponse(t *testing.T, status string, response map[string]any) {
	t.Helper()
	content, ok := response["content"].(map[string]any)
	if !ok {
		t.Fatalf("%s response has no content", status)
	}
	media, ok := content["application/problem+json"].(map[string]any)
	if !ok {
		t.Fatalf("%s response is not application/problem+json", status)
	}
	schema, ok := media["schema"].(map[string]any)
	if !ok || schema["$ref"] != "#/components/schemas/Problem" {
		t.Fatalf("%s response does not reference the Problem schema: %v", status, media)
	}
}
