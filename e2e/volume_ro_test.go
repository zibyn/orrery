//go:build e2e

package e2e

import (
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestVolumeReadOnlyMultiMount is the read-only Volume acceptance scenario: a
// tree uploaded through the Volume API with no Sandbox is mounted by two
// Sandboxes at once; writes through the mount fail; a later upload moves the
// head but the running Sandboxes keep the Generation they pinned at create
// time, while a new Sandbox reads the new head.
func TestVolumeReadOnlyMultiMount(t *testing.T) {
	admin := adminToken(t)
	startAgentNode(t, admin, fmt.Sprintf("e2e-volume-ro-node-%d", time.Now().UnixNano()))
	raiseSandboxQuota(t, admin, 10)
	name := fmt.Sprintf("e2e-volume-ro-%d", time.Now().UnixNano())
	volumeID := createVolumeMode(t, admin, name, "ro")

	cli := newCLIRunner(t, admin)
	src := t.TempDir()
	helloV1 := "pinned v1\n"
	writeTestFile(t, filepath.Join(src, "hello.txt"), helloV1, 0o644)
	nested := "shared across mounts\n"
	writeTestFile(t, filepath.Join(src, "nested", "data.bin"), nested, 0o644)
	writeTestFile(t, filepath.Join(src, "bin", "run.sh"), "#!/bin/sh\necho run\n", 0o755)

	// Upload with no Sandbox involved: the Volume API takes the whole tree.
	cli.run(t, "", "volume", "push", src, name)
	headV1 := volumeHead(t, admin, volumeID)
	if headV1 == "" {
		t.Fatal("the uploaded Volume has no head Generation")
	}

	body := func(sandbox string) map[string]any {
		return map[string]any{
			"name": sandbox, "cpu": 0.5, "memory": 128 << 20, "idle_stop": 0,
			"volumes": []map[string]string{{"volume": name, "path": "/data"}},
		}
	}

	first := createReadySandboxWith(t, admin, body(name+"-a"))
	t.Cleanup(func() { deleteSandbox(t, admin, first) })
	if got, _, code := execInSandbox(t, admin, first, "cat", "/data/hello.txt"); code != 0 || got != helloV1 {
		t.Fatalf("first mount = %q code %d, want %q", got, code, helloV1)
	}
	if got, _, code := execInSandbox(t, admin, first, "cat", "/data/nested/data.bin"); code != 0 || got != nested {
		t.Fatalf("nested file = %q code %d, want %q", got, code, nested)
	}
	// The Generation stores 0755 (executable), but a read-only FUSE mount
	// clears the write bits, so the mount shows 0555.
	if mode, _, code := execInSandbox(t, admin, first, "stat", "-c", "%a", "/data/bin/run.sh"); code != 0 || strings.TrimSpace(mode) != "555" {
		t.Fatalf("run.sh mode = %q code %d, want 555", mode, code)
	}

	// The mount is read-only: a write through it must fail.
	if _, stderr, code := execInSandbox(t, admin, first, "sh", "-c", "echo nope > /data/new.txt"); code == 0 {
		t.Fatalf("write into the read-only Volume succeeded (stderr %q)", stderr)
	}

	// A second Sandbox mounts the same read-only Volume while the first runs.
	second := createReadySandboxWith(t, admin, body(name+"-b"))
	t.Cleanup(func() { deleteSandbox(t, admin, second) })
	if got, _, code := execInSandbox(t, admin, second, "cat", "/data/hello.txt"); code != 0 || got != helloV1 {
		t.Fatalf("second mount = %q code %d, want %q", got, code, helloV1)
	}

	// A new upload moves the head; the running Sandboxes keep the Generation
	// they pinned, and a new Sandbox reads the new head.
	helloV2 := "new head v2\n"
	writeTestFile(t, filepath.Join(src, "hello.txt"), helloV2, 0o644)
	cli.run(t, "", "volume", "push", src, name)
	headV2 := volumeHead(t, admin, volumeID)
	if headV2 == "" || headV2 == headV1 {
		t.Fatalf("Volume head = %q, want a new Generation after the second upload (was %q)", headV2, headV1)
	}
	if got, _, code := execInSandbox(t, admin, first, "cat", "/data/hello.txt"); code != 0 || got != helloV1 {
		t.Fatalf("running Sandbox saw %q code %d, want the pinned %q", got, code, helloV1)
	}

	third := createReadySandboxWith(t, admin, body(name+"-c"))
	t.Cleanup(func() { deleteSandbox(t, admin, third) })
	if got, _, code := execInSandbox(t, admin, third, "cat", "/data/hello.txt"); code != 0 || got != helloV2 {
		t.Fatalf("new Sandbox saw %q code %d, want %q", got, code, helloV2)
	}
}

// volumeHead returns a Volume's head Generation id, failing if the Volume is
// unreadable.
func volumeHead(t *testing.T, admin, volumeID string) string {
	t.Helper()
	status, data := call(t, http.MethodGet, "/api/v1/volumes/"+volumeID, admin, nil)
	if status != http.StatusOK {
		t.Fatalf("get Volume: %d %s", status, data)
	}
	var volume struct {
		Mode             string  `json:"mode"`
		HeadGenerationID *string `json:"head_generation_id"`
	}
	mustJSON(t, data, &volume)
	if volume.Mode != "ro" {
		t.Fatalf("Volume mode = %q, want ro", volume.Mode)
	}
	if volume.HeadGenerationID == nil {
		return ""
	}
	return *volume.HeadGenerationID
}
