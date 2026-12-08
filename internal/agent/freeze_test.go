package agent

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A task in an uninterruptible wait (a FUSE read of a Resource block that
// retries for seconds) keeps its cgroup from reporting frozen. The freeze
// gives up and thaws within a fraction of a second instead of holding the
// rest of the Sandbox stopped, which under runsc loses the Runtime.
func TestFreezeGivesUpOnACgroupThatCannotFreeze(t *testing.T) {
	dir := t.TempDir()
	for name, content := range map[string]string{"cgroup.freeze": "0", "cgroup.events": "populated 1\nfrozen 0\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	start := time.Now()
	if _, err := freezeCgroup(dir); err == nil {
		t.Fatal("freeze of a cgroup that never reports frozen succeeded")
	}
	if held := time.Since(start); held > time.Second {
		t.Fatalf("held the cgroup freezing for %s, want under a second", held)
	}
	if state, _ := os.ReadFile(filepath.Join(dir, "cgroup.freeze")); string(state) != "0" {
		t.Fatalf("cgroup.freeze = %q after the failed freeze, want thawed", state)
	}
}
