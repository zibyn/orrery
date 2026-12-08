package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// createTokenAs posts a token request with the Bearer token raw.
func createTokenAs(h http.Handler, raw, scope string) int {
	req := httptest.NewRequest(http.MethodPost, "/api/v1/users/me/tokens",
		strings.NewReader(`{"name":"t-`+uuid.NewString()+`","scope":"`+scope+`"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+raw)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code
}

// Asking for an admin token takes admin authority on the calling token, not
// only an admin User: an admin's user-scoped token cannot mint an admin one.
func TestCreateAdminTokenNeedsAdminAuthority(t *testing.T) {
	s, _ := purgeTestServer(t)
	h := s.Handler()
	name := "admin-" + uuid.NewString()
	mint := func(scope string) string {
		created, err := s.UserToken(context.Background(), UserTokenOptions{Name: name, Admin: true, TokenName: scope + "-" + uuid.NewString(), Scope: scope})
		if err != nil {
			t.Fatal(err)
		}
		return created.Token
	}

	if code := createTokenAs(h, mint("user"), "admin"); code != http.StatusForbidden {
		t.Fatalf("admin token through a user-scoped token = %d, want 403", code)
	}
	if code := createTokenAs(h, mint("admin"), "admin"); code != http.StatusCreated {
		t.Fatalf("admin token through an admin-scoped token = %d, want 201", code)
	}
}
