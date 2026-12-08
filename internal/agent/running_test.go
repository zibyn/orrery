package agent

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"

	nodev1 "github.com/zibyn/orrery/gen/node/v1"
	"github.com/zibyn/orrery/internal/generation"
)

// fakeCgroup plays the kernel's cgroup v2 freezer on a directory: once
// cgroup.freeze reads 1 it runs onFreeze (the last writes before the tasks
// stop) and then reports "frozen 1" in cgroup.events; 0 thaws it.
func fakeCgroup(t *testing.T, onFreeze func()) (dir string, freezes *atomic.Int32) {
	t.Helper()
	dir = t.TempDir()
	freezes = &atomic.Int32{}
	if err := os.WriteFile(filepath.Join(dir, "cgroup.events"), []byte("populated 1\nfrozen 0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	stopped := make(chan struct{})
	t.Cleanup(func() { close(done); <-stopped })
	go func() {
		defer close(stopped)
		frozen := false
		for {
			select {
			case <-done:
				return
			case <-time.After(100 * time.Microsecond):
			}
			want, _ := os.ReadFile(filepath.Join(dir, "cgroup.freeze"))
			switch strings.TrimSpace(string(want)) {
			case "1":
				if !frozen {
					if onFreeze != nil {
						onFreeze()
					}
					freezes.Add(1)
					frozen = true
					os.WriteFile(filepath.Join(dir, "cgroup.events"), []byte("populated 1\nfrozen 1\n"), 0o644) //nolint:errcheck // test kernel
				}
			case "0":
				if frozen {
					frozen = false
					os.WriteFile(filepath.Join(dir, "cgroup.events"), []byte("populated 1\nfrozen 0\n"), 0o644) //nolint:errcheck // test kernel
				}
			}
		}
	}()
	return dir, freezes
}

// runningDriver is a running Sandbox whose filesystem is target.
type runningDriver struct {
	runtimeDriver
	target   commitTarget
	stopping chan struct{} // closed when the Runtime is told to stop
}

func (d *runningDriver) commitTarget(context.Context, uuid.UUID) (commitTarget, bool, error) {
	return d.target, true, nil
}

func (d *runningDriver) stopSandbox(context.Context, uuid.UUID) error {
	close(d.stopping)
	return nil
}

func newRunningRuntime(t *testing.T, target commitTarget) (*Runtime, *fakeGenerationNode, chan *nodev1.SandboxObserved) {
	t.Helper()
	f := newFakeGenerationNode(t)
	rt := newRuntime(ProviderContainerd, t.TempDir(), "node")
	rt.driver = &runningDriver{target: target, stopping: make(chan struct{})}
	observed := make(chan *nodev1.SandboxObserved, 10)
	rt.connect(f, func(msg *nodev1.AgentMessage) {
		if obs := msg.GetSandboxObserved(); obs != nil {
			observed <- obs
		}
	})
	return rt, f, observed
}

func (f *fakeGenerationNode) headManifest(t *testing.T) map[string]generation.Entry {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	m, err := generation.Decode(f.manifests[f.head])
	if err != nil {
		t.Fatal(err)
	}
	return entriesByPath(m)
}

// A running commit freezes the cgroup only to scan and stage: it commits the
// filesystem as it was at the freeze, the upload starts after the thaw, and
// what is written after the thaw waits for the next commit (runtime.md §16).
func TestRunningCommitTakesTheFilesystemAtTheFreeze(t *testing.T) {
	upper := t.TempDir()
	writeTestFile(t, filepath.Join(upper, "workspace/a"), "before", 0o644)
	writeTestFile(t, filepath.Join(upper, "workspace/keep"), "keep", 0o644)
	var once sync.Once
	cgroup, _ := fakeCgroup(t, func() {
		once.Do(func() { writeTestFile(t, filepath.Join(upper, "workspace/a"), "at-freeze", 0o644) })
	})
	rt, f, _ := newRunningRuntime(t, commitTarget{root: upper, kind: generation.KindDiff, cgroup: cgroup})
	thawedAtSubmit := true
	f.onSubmit = func() {
		state, _ := os.ReadFile(filepath.Join(cgroup, "cgroup.freeze"))
		thawedAtSubmit = thawedAtSubmit && strings.TrimSpace(string(state)) == "0"
		writeTestFile(t, filepath.Join(upper, "workspace/a"), "after-the-thaw", 0o644)
		writeTestFile(t, filepath.Join(upper, "workspace/late"), "late", 0o644)
	}
	id := uuid.New()
	if err := rt.commitRunning(context.Background(), id, 1, commitPeriodic); err != nil {
		t.Fatal(err)
	}
	if !thawedAtSubmit {
		t.Fatal("the Sandbox was still frozen when the upload began")
	}
	got := f.headManifest(t)
	if e := got["workspace/a"]; e.SHA256 != digestOf("at-freeze") || string(f.objects[e.SHA256]) != "at-freeze" {
		t.Fatalf("a = %+v, stored %q; want the content at the freeze", e, f.objects[e.SHA256])
	}
	if _, ok := got["workspace/late"]; ok {
		t.Fatal("a file written after the thaw was committed")
	}

	f.onSubmit = nil
	if err := rt.commitRunning(context.Background(), id, 1, commitPeriodic); err != nil {
		t.Fatal(err)
	}
	got = f.headManifest(t)
	if got["workspace/a"].SHA256 != digestOf("after-the-thaw") || got["workspace/late"].SHA256 != digestOf("late") {
		t.Fatalf("the next commit missed the writes after the thaw: %+v", got)
	}
	if _, err := os.Stat(filepath.Join(sandboxPath(rt.dataRoot, id), "staging")); !os.IsNotExist(err) {
		t.Fatalf("staging outlived the commit: %v", err)
	}
}

// A StopSandbox that arrives while a periodic commit uploads lets it finish
// before the Runtime stops, then commits what was written since: two
// commits, the stop's on top of the periodic one, and gone only after both
// (runtime.md §16).
func TestStopWaitsForTheRunningCommit(t *testing.T) {
	closeRacyWindow(t)
	old := sandboxCommitInterval
	sandboxCommitInterval = time.Millisecond
	t.Cleanup(func() { sandboxCommitInterval = old })
	upper := t.TempDir()
	writeTestFile(t, filepath.Join(upper, "workspace/a"), "a", 0o644)
	cgroup, _ := fakeCgroup(t, nil)
	rt, f, _ := newRunningRuntime(t, commitTarget{root: upper, kind: generation.KindDiff, cgroup: cgroup})
	stopping := rt.driver.(*runningDriver).stopping
	submitting := make(chan struct{})
	var stoppedEarly atomic.Bool
	f.onSubmit = func() {
		f.onSubmit = nil
		close(submitting)
		time.Sleep(50 * time.Millisecond) // the stop has arrived and waits now
		select {
		case <-stopping:
			stoppedEarly.Store(true)
		default:
		}
		writeTestFile(t, filepath.Join(upper, "workspace/b"), "b", 0o644)
	}
	id := uuid.New()
	rt.startRunningCommits(id, 2)
	<-submitting
	observed := stopAndObserve(t, rt, id, 2)
	for _, want := range []string{"committing", "gone"} {
		select {
		case obs := <-observed:
			if obs.GetPhase() != want {
				t.Fatalf("phase = %q, want %q", obs.GetPhase(), want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("no %s", want)
		}
	}
	if stoppedEarly.Load() {
		t.Fatal("the Runtime was stopped while the running commit was in hand")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.submitted) != 2 || f.bases[0] != "" || f.bases[1] == "" {
		t.Fatalf("submits %v on bases %q; want the periodic commit, then the stop's on it", f.submitted, f.bases)
	}
	if got := f.submitted[1]; len(got) != 1 || got[0] != digestOf("b") {
		t.Fatalf("the stop submitted %v, want only b", got)
	}
}

func closeRacyWindow(t *testing.T) {
	old := racyWindow
	racyWindow = 0
	t.Cleanup(func() { racyWindow = old })
}

// A periodic commit with nothing changed since the last commit neither
// freezes nor submits; a change the stat table cannot see (an empty
// directory, a FIFO) still commits (runtime.md §16).
func TestRunningCommitSkipsAnUnchangedFilesystem(t *testing.T) {
	closeRacyWindow(t)
	upper := t.TempDir()
	writeTestFile(t, filepath.Join(upper, "workspace/a"), "a", 0o644)
	cgroup, freezes := fakeCgroup(t, nil)
	rt, f, _ := newRunningRuntime(t, commitTarget{root: upper, kind: generation.KindDiff, cgroup: cgroup})
	id := uuid.New()
	if err := rt.commitRunning(context.Background(), id, 1, commitPeriodic); err != nil {
		t.Fatal(err)
	}
	if err := rt.commitRunning(context.Background(), id, 1, commitPeriodic); err != nil {
		t.Fatal(err)
	}
	if len(f.submitted) != 1 || freezes.Load() != 1 {
		t.Fatalf("unchanged round: %d submits, %d freezes; want 1, 1", len(f.submitted), freezes.Load())
	}
	if err := os.Mkdir(filepath.Join(upper, "workspace/empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := rt.commitRunning(context.Background(), id, 1, commitPeriodic); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.headManifest(t)["workspace/empty"]; !ok || len(f.submitted) != 2 {
		t.Fatalf("a new empty directory was not committed (%d submits)", len(f.submitted))
	}
	if err := unix.Mkfifo(filepath.Join(upper, "workspace/pipe"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := rt.commitRunning(context.Background(), id, 1, commitPeriodic); err != nil {
		t.Fatal(err)
	}
	if e := f.headManifest(t)["workspace/pipe"]; e.Type != generation.TypeFIFO || len(f.submitted) != 3 {
		t.Fatalf("a new FIFO was committed as %+v (%d submits)", e, len(f.submitted))
	}
}

// Without reflink, a periodic round that would copy more than the cap under
// the freeze is skipped; a requested commit takes it anyway (runtime.md §16).
func TestPeriodicCommitSkipsACopyOverTheCap(t *testing.T) {
	old := noReflinkCopyCap
	noReflinkCopyCap = 4
	t.Cleanup(func() { noReflinkCopyCap = old })
	upper := t.TempDir()
	writeTestFile(t, filepath.Join(upper, "workspace/big"), "more than four", 0o644)
	if canReflink(filepath.Join(upper, "workspace/big"), t.TempDir()) {
		t.Skip("the temp filesystem clones; the cap does not apply")
	}
	cgroup, freezes := fakeCgroup(t, nil)
	rt, f, _ := newRunningRuntime(t, commitTarget{root: upper, kind: generation.KindDiff, cgroup: cgroup})
	id := uuid.New()
	if err := rt.commitRunning(context.Background(), id, 1, commitPeriodic); err != nil {
		t.Fatal(err)
	}
	if len(f.submitted) != 0 || freezes.Load() != 0 {
		t.Fatalf("over the cap: %d submits, %d freezes; want none", len(f.submitted), freezes.Load())
	}
	if err := rt.commitRunning(context.Background(), id, 1, commitRequested); err != nil {
		t.Fatal(err)
	}
	if f.headManifest(t)["workspace/big"].SHA256 != digestOf("more than four") {
		t.Fatal("the requested commit did not take the file")
	}
}

// commitSandboxRuntime is a running containerd Sandbox at generation 1 with
// one dirty Volume.
func commitSandboxRuntime(t *testing.T, upper string) (*Runtime, *fakeGenerationNode, *fakeVolumes, string, uuid.UUID) {
	t.Helper()
	cgroup, _ := fakeCgroup(t, nil)
	rt, f, _ := newRunningRuntime(t, commitTarget{root: upper, kind: generation.KindDiff, cgroup: cgroup})
	volume := uuid.NewString()
	vols := &fakeVolumes{sealed: dirtyVolume(t, rt.dataRoot, volume, "volume-data")}
	rt.volumes = vols
	id := uuid.New()
	if _, err := rt.mountVolumes(context.Background(), id, []volumeMount{{ID: volume, Path: "/data", Name: "data"}}); err != nil {
		t.Fatal(err)
	}
	rt.track(id, 1)
	return rt, f, vols, cgroup, id
}

// CommitSandbox takes the filesystem and every held Volume in one freeze and
// commits both (runtime.md §16, §17).
func TestCommitSandboxSealsTheVolumesInTheFreeze(t *testing.T) {
	upper := t.TempDir()
	writeTestFile(t, filepath.Join(upper, "workspace/a"), "a", 0o644)
	rt, f, vols, cgroup, id := commitSandboxRuntime(t, upper)
	var frozenAtSeal []bool
	vols.onSeal = func() {
		state, _ := os.ReadFile(filepath.Join(cgroup, "cgroup.freeze"))
		frozenAtSeal = append(frozenAtSeal, strings.TrimSpace(string(state)) == "1")
	}
	if err := rt.commitSandbox(context.Background(), id, 1, 1); err != nil {
		t.Fatal(err)
	}
	if len(frozenAtSeal) == 0 || !frozenAtSeal[0] {
		t.Fatalf("seals frozen = %v, want the first inside the freeze", frozenAtSeal)
	}
	if len(vols.committed) != 1 {
		t.Fatalf("Volume commits = %v, want one", vols.committed)
	}
	if _, ok := f.objects[digestOf("a")]; !ok {
		t.Fatal("the filesystem was not committed")
	}
	if _, ok := f.objects[digestOf("volume-data")]; !ok {
		t.Fatal("the Volume's object was not uploaded")
	}
}

// A Volume's seal holds the freeze only until its point in time is taken:
// it hashes the dirty files after the thaw.
func TestCommitSandboxHashesTheVolumesAfterTheThaw(t *testing.T) {
	upper := t.TempDir()
	writeTestFile(t, filepath.Join(upper, "workspace/a"), "a", 0o644)
	rt, _, vols, cgroup, id := commitSandboxRuntime(t, upper)
	thawed := false
	vols.onHash = func() {
		for deadline := time.Now().Add(2 * time.Second); !thawed && time.Now().Before(deadline); time.Sleep(time.Millisecond) {
			state, _ := os.ReadFile(filepath.Join(cgroup, "cgroup.freeze"))
			thawed = strings.TrimSpace(string(state)) == "0"
		}
	}
	if err := rt.commitSandbox(context.Background(), id, 1, 1); err != nil {
		t.Fatal(err)
	}
	if !thawed {
		t.Fatal("the Volume was hashed inside the freeze")
	}
}

// A CommitSandbox that finds the filesystem unchanged still seals the Volumes
// inside a freeze: the Volumes and the filesystem stay one point in time.
func TestCommitSandboxSealsAnUnchangedSandboxInTheFreeze(t *testing.T) {
	closeRacyWindow(t)
	upper := t.TempDir()
	writeTestFile(t, filepath.Join(upper, "workspace/a"), "a", 0o644)
	rt, f, vols, cgroup, id := commitSandboxRuntime(t, upper)
	if err := rt.commitSandbox(context.Background(), id, 1, 1); err != nil {
		t.Fatal(err)
	}
	vols.sealed = dirtyVolume(t, rt.dataRoot, readVolumeRecord(rt.dataRoot, id)[0].ID, "more")
	var frozenAtSeal []bool
	vols.onSeal = func() {
		state, _ := os.ReadFile(filepath.Join(cgroup, "cgroup.freeze"))
		frozenAtSeal = append(frozenAtSeal, strings.TrimSpace(string(state)) == "1")
	}
	head, _ := readStatTable(statTablePath(rt.dataRoot, id))
	if err := rt.commitSandbox(context.Background(), id, 1, 2); err != nil {
		t.Fatal(err)
	}
	if len(frozenAtSeal) == 0 || !frozenAtSeal[0] {
		t.Fatalf("seals frozen = %v, want the first inside the freeze", frozenAtSeal)
	}
	if _, ok := f.objects[digestOf("more")]; !ok {
		t.Fatal("the Volume was not committed")
	}
	if table, _ := readStatTable(statTablePath(rt.dataRoot, id)); table.Generation != head.Generation {
		t.Fatal("the unchanged filesystem was committed again")
	}
}

// A redelivered request, or one older than a request already committed, is
// answered without another commit; a newer one commits again.
func TestCommitSandboxCommitsEachRequestOnce(t *testing.T) {
	closeRacyWindow(t)
	upper := t.TempDir()
	writeTestFile(t, filepath.Join(upper, "workspace/a"), "a", 0o644)
	rt, f, _, _, id := commitSandboxRuntime(t, upper)
	if err := rt.commitSandbox(context.Background(), id, 1, 2); err != nil {
		t.Fatal(err)
	}
	submits := len(f.submitted)
	writeTestFile(t, filepath.Join(upper, "workspace/b"), "b", 0o644)
	for _, request := range []int64{2, 1} {
		if err := rt.commitSandbox(context.Background(), id, 1, request); err != nil {
			t.Fatal(err)
		}
	}
	if len(f.submitted) != submits {
		t.Fatalf("%d submits after requests 2 and 1 again, want %d", len(f.submitted), submits)
	}
	if err := rt.commitSandbox(context.Background(), id, 1, 3); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.objects[digestOf("b")]; !ok {
		t.Fatal("request 3 did not commit")
	}
}

// A Sandbox the Agent no longer runs (stopped meanwhile, or at another
// generation) is not committed: its stop's commit covers the request.
func TestCommitSandboxRefusesAStoppedSandbox(t *testing.T) {
	upper := t.TempDir()
	writeTestFile(t, filepath.Join(upper, "workspace/a"), "a", 0o644)
	rt, f, _, _, id := commitSandboxRuntime(t, upper)
	if err := rt.commitSandbox(context.Background(), id, 2, 1); err == nil {
		t.Fatal("a commit at another generation succeeded")
	}
	rt.forget(id.String())
	if err := rt.commitSandbox(context.Background(), id, 1, 1); err == nil {
		t.Fatal("a commit of an untracked Sandbox succeeded")
	}
	if len(f.submitted) != 0 {
		t.Fatalf("%d submits, want none", len(f.submitted))
	}
}

// A StopSandbox ends a CommitSandbox's retries after the attempt in hand:
// the stop's commit covers the request, and the stop does not wait for the
// store to come back before it stops the Runtime.
func TestStopEndsARequestedCommitsRetries(t *testing.T) {
	fastCommitRetries(t)
	upper := t.TempDir()
	writeTestFile(t, filepath.Join(upper, "workspace/a"), "a", 0o644)
	rt, f, _, _, id := commitSandboxRuntime(t, upper)
	rt.startRunningCommits(id, 1)
	f.mu.Lock()
	f.unavailable = math.MaxInt
	f.mu.Unlock()
	requested := make(chan error, 1)
	go func() { requested <- rt.commitSandbox(context.Background(), id, 1, 1) }()
	time.Sleep(20 * time.Millisecond) // retrying now
	observed := stopAndObserve(t, rt, id, 1)
	select {
	case <-rt.driver.(*runningDriver).stopping:
	case <-time.After(5 * time.Second):
		t.Fatal("the stop waited on the requested commit's retries")
	}
	f.mu.Lock()
	f.unavailable = 0
	f.mu.Unlock()
	select {
	case err := <-requested:
		if err == nil {
			t.Fatal("the requested commit succeeded after the stop")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the requested commit is still retrying")
	}
	for obs := range observed {
		if obs.GetPhase() == "gone" {
			break
		}
	}
}

// An Agent that reconnects while a running commit holds a Sandbox frozen
// leaves it to that commit to thaw; a cgroup no commit holds, left frozen by
// an Agent that died mid-commit, is thawed.
func TestResumeThawsOnlyACgroupNoCommitHolds(t *testing.T) {
	cgroup := t.TempDir()
	freeze := filepath.Join(cgroup, "cgroup.freeze")
	writeTestFile(t, freeze, "1", 0o644)
	rt, _, _ := newRunningRuntime(t, commitTarget{root: t.TempDir(), kind: generation.KindDiff, cgroup: cgroup})
	id := uuid.New()
	rt.track(id, 1)
	t.Cleanup(func() { rt.stopRunningCommits(id) })
	lock := rt.commitLock(id)
	lock.Lock()
	rt.resumeRunningCommits(context.Background())
	if state, _ := os.ReadFile(freeze); string(state) != "1" {
		t.Fatalf("cgroup.freeze = %q under a commit in hand, want it left frozen", state)
	}
	lock.Unlock()
	rt.resumeRunningCommits(context.Background())
	if state, _ := os.ReadFile(freeze); string(state) != "0" {
		t.Fatalf("cgroup.freeze = %q with no commit in hand, want it thawed", state)
	}
}
