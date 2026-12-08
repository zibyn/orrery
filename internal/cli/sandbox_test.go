package cli

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

// sandbox commit posts the commit with its key and long-polls
// wait_for=committed until commit_pending is false.
func TestSandboxCommitWaitsUntilCommitted(t *testing.T) {
	var key string
	polls := 0
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/sandboxes/sb-1/commit", func(w http.ResponseWriter, r *http.Request) {
		key = r.Header.Get("Idempotency-Key")
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"id":"sb-1","state":"ready","commit_pending":true}`))
	})
	mux.HandleFunc("GET /api/v1/sandboxes/sb-1", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("wait_for") != "committed" {
			t.Errorf("wait_for = %q", r.URL.Query().Get("wait_for"))
		}
		polls++
		pending := polls < 2 // the first long poll expires still pending
		_, _ = w.Write([]byte(`{"id":"sb-1","state":"ready","commit_pending":` + strconv.FormatBool(pending) + `}`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	code, stdout, stderr := runCLI(t, nil, "--api-url", srv.URL, "--token", "orr_test", "sandbox", "commit", "--idempotency-key", "k1", "sb-1")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	if key != "k1" || polls != 2 || !strings.Contains(stdout, `"commit_pending": false`) {
		t.Fatalf("key %q, %d polls, stdout %s", key, polls, stdout)
	}
}

// A Sandbox that is not ready refuses the commit with 409.
func TestSandboxCommitConflict(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/sandboxes/sb-1/commit", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"code":"conflict","status":409,"detail":"the Sandbox is not ready"}`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	code, _, stderr := runCLI(t, nil, "--api-url", srv.URL, "--token", "orr_test", "sandbox", "commit", "sb-1")
	if code == 0 || !strings.Contains(stderr, "not ready") {
		t.Fatalf("exit %d, stderr %s; want the conflict", code, stderr)
	}
}
