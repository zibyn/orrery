//go:build e2e

package e2e

import (
	"bufio"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestVolumePOSIXConformance is #312's conformance scenario (runtime.md §17):
// pjdfstest, fsx with and without mmap, and probes for the calls neither
// reaches, run on a mounted Volume, and FIFOs on it and in /workspace kept
// across a stop and start (#313). The failures must be exactly the
// Isolation Runtime's deviation list, e2e/posix/<runc|runsc>.txt: a failure
// off the list is a regression, and a listed item that passes means the list
// is stale.
func TestVolumePOSIXConformance(t *testing.T) {
	isolation := os.Getenv("ORRERY_E2E_ISOLATION")
	if isolation == "" {
		isolation = "runc"
	}
	listed := readDeviations(t, "posix/"+isolation+".txt")

	suites := t.TempDir()
	if out, err := exec.Command("posix/build.sh", suites).CombinedOutput(); err != nil {
		t.Fatalf("build the suites: %v\n%s", err, out)
	}
	admin := adminToken(t)
	suffix := time.Now().UnixNano()
	startAgentNode(t, admin, fmt.Sprintf("e2e-posix-node-%d", suffix))
	raiseSandboxQuota(t, admin, 10)
	name := fmt.Sprintf("e2e-posix-%d", suffix)
	newCLIRunner(t, admin).run(t, "", "resource", "push", suites, name)
	createVolume(t, admin, name)
	sb := createReadySandboxWith(t, admin, map[string]any{
		"name": name, "cpu": 2, "memory": 512 << 20, "idle_stop": 0,
		"volumes":   []map[string]string{{"volume": name, "path": "/data"}},
		"resources": []map[string]string{{"resource": name, "mount": "posix"}},
	})
	t.Cleanup(func() { deleteSandbox(t, admin, sb) })

	e := createExec(t, admin, sb, map[string]any{"argv": []string{"sh", "/resources/posix/run.sh", "/data"}})
	assertExitedWith(t, waitExecFinished(t, admin, e.ID, 20*time.Minute), "exited")
	out := execStdout(t, admin, e.ID)
	failed := map[string]bool{}
	for line := range strings.Lines(out) {
		key, _, _ := strings.Cut(strings.TrimSpace(line), " - ")
		if strings.HasPrefix(key, "pjdfstest ") ||
			strings.HasPrefix(key, "fsx ") || strings.HasPrefix(key, "probe ") {
			failed[key] = true
		}
	}

	// The probe made a FIFO on the Volume and #313 one in /workspace; the stop
	// commits both, and after a start each is still a FIFO with its mode.
	fifos := func(script string) map[string]string {
		got := map[string]string{}
		for line := range strings.Lines(execOutput(t, admin, sb, script+"stat -c '%n %F %a' /workspace/fifo /data/probe/fifo 2>/dev/null; true")) {
			path, mode, _ := strings.Cut(strings.TrimSpace(line), " ")
			got[path] = mode
		}
		return got
	}
	before := fifos("mkfifo -m 640 /workspace/fifo && ")
	if status, data := call(t, http.MethodPost, "/api/v1/sandboxes/"+sb+"/stop", admin, nil); status != http.StatusAccepted {
		t.Fatalf("stop: %d %s", status, data)
	}
	if stopped := waitForSandboxState(t, admin, sb, "stopped", 3*time.Minute); stopped.Cause != nil {
		t.Fatalf("stop ended with cause %q", *stopped.Cause)
	}
	if status, data := call(t, http.MethodPost, "/api/v1/sandboxes/"+sb+"/start", admin, nil); status != http.StatusAccepted {
		t.Fatalf("start: %d %s", status, data)
	}
	waitForSandboxReady(t, admin, sb)
	after := fifos("")
	if want := "fifo 640"; before["/workspace/fifo"] != want || after["/workspace/fifo"] != want {
		t.Errorf("/workspace/fifo was %q, after a stop and start %q, want %q both times", before["/workspace/fifo"], after["/workspace/fifo"], want)
	}
	if v := before["/data/probe/fifo"]; !strings.HasPrefix(v, "fifo ") || after["/data/probe/fifo"] != v {
		failed["probe fifo_commit"] = true
	}

	var unexpected, stale []string
	for key := range failed {
		if !listed[key] {
			unexpected = append(unexpected, key)
		}
	}
	for key := range listed {
		if !failed[key] {
			stale = append(stale, key)
		}
	}
	if len(unexpected) > 0 || len(stale) > 0 {
		slices.Sort(unexpected)
		slices.Sort(stale)
		t.Errorf("failed off posix/%s.txt (%d):\n%s\nlisted but passed, delete them (%d):\n%s\nrun.sh output:\n%s",
			isolation, len(unexpected), strings.Join(unexpected, "\n"), len(stale), strings.Join(stale, "\n"), out)
	}
}

// readDeviations reads a deviation list: one item per line, its key, then
// "#" and what removes it (a ticket, or the runtime.md §17 deviation it is).
// A pjdfstest item may name several assertions of one .t file, as in
// "pjdfstest chown/00.t:1-12,15".
func readDeviations(t *testing.T, path string) map[string]bool {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	items := map[string]bool{}
	scanner := bufio.NewScanner(f)
	for n := 1; scanner.Scan(); n++ {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, why, ok := strings.Cut(line, "#")
		keys, valid := itemKeys(strings.Join(strings.Fields(key), " "))
		if !ok || !valid || strings.TrimSpace(why) == "" {
			t.Fatalf("%s:%d: want an item's key, then # and what removes it: %q", path, n, line)
		}
		for _, key := range keys {
			if items[key] {
				t.Fatalf("%s:%d: %s is listed twice", path, n, key)
			}
			items[key] = true
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	return items
}

// itemKeys expands a pjdfstest item's assertion numbers and ranges.
func itemKeys(key string) ([]string, bool) {
	file, numbers, ok := strings.Cut(key, ":")
	if !ok || !strings.HasPrefix(key, "pjdfstest ") {
		return []string{key}, true
	}
	var keys []string
	for part := range strings.SplitSeq(numbers, ",") {
		lo, hi, isRange := strings.Cut(part, "-")
		if !isRange {
			hi = lo
		}
		first, err1 := strconv.Atoi(lo)
		last, err2 := strconv.Atoi(hi)
		if err1 != nil || err2 != nil || first > last {
			return nil, false
		}
		for i := first; i <= last; i++ {
			keys = append(keys, fmt.Sprintf("%s:%d", file, i))
		}
	}
	return keys, true
}
