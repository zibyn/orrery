package api

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestUnknownEndpointsReturnProblemJSON(t *testing.T) {
	s := &Server{log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	h := s.Handler()

	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/v1/nope"},
		{http.MethodPost, "/api/v1/users/me/quota"},
		// Polaris is the only identity provider: no password login,
		// no password changes, no admin-created Users.
		{http.MethodPost, "/api/v1/sessions"},
		{http.MethodPut, "/api/v1/users/me/password"},
		{http.MethodPut, "/api/v1/users/0197a6c0-0000-7000-8000-000000000000/password"},
		{http.MethodPost, "/api/v1/users"},
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s %s = %d, want 404", tc.method, tc.path, rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/problem+json") {
			t.Fatalf("%s %s content type = %q", tc.method, tc.path, ct)
		}
		var problem struct {
			Code string `json:"code"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &problem); err != nil {
			t.Fatalf("%s %s: %v", tc.method, tc.path, err)
		}
		if problem.Code != "not_found" {
			t.Fatalf("%s %s code = %q, want not_found", tc.method, tc.path, problem.Code)
		}
	}
}

// Resource and publish endpoints are gone; Volumes are the only persistent
// data plane (ticket 05).
func TestResourceEndpointsRemoved(t *testing.T) {
	s := &Server{log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	h := s.Handler()
	const id = "0197a6c0-0000-7000-8000-000000000000"
	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/api/v1/resources"},
		{http.MethodGet, "/api/v1/resources"},
		{http.MethodGet, "/api/v1/resources/" + id},
		{http.MethodDelete, "/api/v1/resources/" + id},
		{http.MethodPost, "/api/v1/resources/" + id + "/uploads"},
		{http.MethodPost, "/api/v1/resources/" + id + "/versions"},
		{http.MethodGet, "/api/v1/resources/" + id + "/versions"},
		{http.MethodGet, "/api/v1/resources/" + id + "/versions/" + id},
		{http.MethodGet, "/api/v1/resources/" + id + "/versions/" + id + "/manifest"},
		{http.MethodPost, "/api/v1/resources/" + id + "/versions/" + id + "/downloads"},
		{http.MethodPut, "/api/v1/resources/" + id + "/current"},
		{http.MethodPost, "/api/v1/volumes/" + id + "/publish"},
		{http.MethodPost, "/api/v1/sandboxes/" + id + "/publish"},
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s %s = %d, want 404", tc.method, tc.path, rec.Code)
		}
	}
}

// Every $ref in the document names a schema it defines.
func TestOpenAPIRefsResolve(t *testing.T) {
	s := &Server{log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	doc, err := json.Marshal(s.OpenAPIDocument())
	if err != nil {
		t.Fatal(err)
	}
	defined := schemas()
	for _, part := range strings.Split(string(doc), `"$ref":"#/components/schemas/`)[1:] {
		name := part[:strings.IndexByte(part, '"')]
		if _, ok := defined[name]; !ok {
			t.Errorf("$ref to undefined schema %q", name)
		}
	}
}

func TestOpenAPIHasNoPasswordIdentity(t *testing.T) {
	s := &Server{log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	doc, err := json.Marshal(s.OpenAPIDocument())
	if err != nil {
		t.Fatal(err)
	}
	for _, gone := range []string{"createSession", "changeMyPassword", "resetUserPassword", "createUser", "login_type", "ChangePasswordRequest"} {
		if strings.Contains(string(doc), gone) {
			t.Errorf("OpenAPI still mentions %q", gone)
		}
	}
}
