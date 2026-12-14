package agent

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	nodev1 "github.com/zibyn/orrery/gen/node/v1"
)

// shortVolumeCommitInterval makes the periodic Volume commit tick quickly.
func shortVolumeCommitInterval(t *testing.T) {
	t.Helper()
	old := volumeCommitInterval
	volumeCommitInterval = 10 * time.Millisecond
	t.Cleanup(func() { volumeCommitInterval = old })
}

func sealedVolumeIDs(vols *fakeVolumes) []string {
	vols.mu.Lock()
	defer vols.mu.Unlock()
	return append([]string(nil), vols.sealedVolumes...)
}

// A read-only Volume has no writable daemon mount, so CommitSandbox seals and
// commits only the read-write Volumes (runtime.md §17).
func TestCommitSandboxSkipsReadOnlyVolumes(t *testing.T) {
	fastCommitRetries(t)
	root := t.TempDir()
	node := newFakeGenerationNode(t)
	rw, ro := uuid.NewString(), uuid.NewString()
	vols := &fakeVolumes{sealed: dirtyVolume(t, root, rw, "rw"), mounted: map[string]bool{}}
	rt := newRuntime(ProviderContainerd, root, "node")
	rt.client = node
	rt.volumes = vols
	rt.send = func(*nodev1.AgentMessage) {}
	rt.driver = &stopRecorder{root: t.TempDir()}
	id := uuid.New()
	rt.track(id, 1)
	mounts := []volumeMount{
		{ID: rw, Path: "/rw", Name: "rw"},
		{ID: ro, Path: "/ro", Name: "ro", Mode: "ro", Head: uuid.NewString()},
	}
	if _, err := rt.mountVolumes(context.Background(), id, mounts); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := rt.commitSandbox(ctx, id, 1, 1); err != nil {
		t.Fatalf("commit with a read-only Volume: %v", err)
	}
	if sealed := sealedVolumeIDs(vols); !slices.Equal(sealed, []string{rw}) {
		t.Fatalf("sealed Volumes = %v, want only the read-write %s", sealed, rw)
	}
	vols.mu.Lock()
	committed := append([]string(nil), vols.committed...)
	vols.mu.Unlock()
	if len(committed) != 1 {
		t.Fatalf("committed Volumes = %v, want only the read-write Volume", committed)
	}
}

// The periodic Volume commit skips the read-only mounts and keeps committing
// the read-write ones.
func TestPeriodicVolumeCommitSkipsReadOnlyVolumes(t *testing.T) {
	fastCommitRetries(t)
	shortVolumeCommitInterval(t)
	root := t.TempDir()
	node := newFakeGenerationNode(t)
	rw, ro := uuid.NewString(), uuid.NewString()
	vols := &fakeVolumes{sealed: dirtyVolume(t, root, rw, "rw"), mounted: map[string]bool{}}
	rt := newRuntime(ProviderContainerd, root, "node")
	rt.client = node
	rt.volumes = vols
	id := uuid.New()
	mounts := []volumeMount{
		{ID: rw, Path: "/rw", Name: "rw"},
		{ID: ro, Path: "/ro", Name: "ro", Mode: "ro", Head: uuid.NewString()},
	}
	if _, err := rt.mountVolumes(context.Background(), id, mounts); err != nil {
		t.Fatal(err)
	}
	rt.startRunningCommits(id, 1)
	deadline := time.Now().Add(5 * time.Second)
	for len(sealedVolumeIDs(vols)) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("no periodic Volume commit")
		}
		time.Sleep(time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond) // let a buggy loop also seal the read-only Volume
	rt.stopRunningCommits(id)
	sealed := sealedVolumeIDs(vols)
	if slices.Contains(sealed, ro) {
		t.Fatalf("periodic commit sealed the read-only Volume: %v", sealed)
	}
	if !slices.Contains(sealed, rw) {
		t.Fatalf("periodic commit sealed %v, want the read-write %s", sealed, rw)
	}
}

// A Sandbox with only read-only Volumes has nothing the periodic Volume
// commit can seal, so the ticker never starts.
func TestPeriodicCommitDoesNotTickForReadOnlyOnly(t *testing.T) {
	fastCommitRetries(t)
	shortVolumeCommitInterval(t)
	root := t.TempDir()
	node := newFakeGenerationNode(t)
	ro := uuid.NewString()
	vols := &fakeVolumes{mounted: map[string]bool{}}
	rt := newRuntime(ProviderContainerd, root, "node")
	rt.client = node
	rt.volumes = vols
	id := uuid.New()
	if _, err := rt.mountVolumes(context.Background(), id, []volumeMount{
		{ID: ro, Path: "/ro", Name: "ro", Mode: "ro", Head: uuid.NewString()},
	}); err != nil {
		t.Fatal(err)
	}
	rt.startRunningCommits(id, 1)
	time.Sleep(100 * time.Millisecond)
	rt.stopRunningCommits(id)
	if sealed := sealedVolumeIDs(vols); len(sealed) != 0 {
		t.Fatalf("periodic commit sealed read-only Volumes %v", sealed)
	}
}

// reserveProject charges only the read-write Volumes to the Sandbox's finite
// project; a read-only Volume has no local write cache to charge.
func TestReserveProjectSkipsReadOnlyVolumes(t *testing.T) {
	rt, _ := newQuotaRuntime(t)
	sandbox, rw, ro := uuid.New(), uuid.NewString(), uuid.NewString()
	if _, err := rt.reserveProject(sandbox, 1<<20, []volumeMount{
		{ID: rw, Path: "/rw", Name: "rw"},
		{ID: ro, Path: "/ro", Name: "ro", Mode: "ro", Head: uuid.NewString()},
	}); err != nil {
		t.Fatal(err)
	}
	l := readQuotaLedger(t, rt)
	if got := l.Volumes[rw]; got != sandbox.String() {
		t.Fatalf("read-write Volume owner = %q, want %q", got, sandbox)
	}
	if owner, ok := l.Volumes[ro]; ok {
		t.Fatalf("read-only Volume recorded in the project ledger as %q", owner)
	}
}

// verifyVolumeProjects checks only the read-write Volumes' write caches; a
// read-only Volume has none, while a foreign read-write cache still fails.
func TestVerifyVolumeProjectsSkipsReadOnlyVolumes(t *testing.T) {
	rt, fake := newQuotaRuntime(t)
	sandbox, rw, ro := uuid.New(), uuid.NewString(), uuid.NewString()
	foreign := uint32(1<<24 + 7)
	p, err := rt.reserveProject(sandbox, 1<<20, nil)
	if err != nil {
		t.Fatal(err)
	}
	rwData := filepath.Join(rt.dataRoot, "volumes", rw, "data")
	if err := os.MkdirAll(rwData, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := bindProject(rwData, p); err != nil {
		t.Fatal(err)
	}
	mounts := []volumeMount{
		{ID: rw, Path: "/rw", Name: "rw"},
		{ID: ro, Path: "/ro", Name: "ro", Mode: "ro", Head: uuid.NewString()},
	}
	if err := rt.verifyVolumeProjects(sandbox, mounts); err != nil {
		t.Fatalf("read-only Volume failed project verification: %v", err)
	}
	fake.inodes[rwData] = xfsAttributes{Project: foreign, Flags: projectInherit}
	if err := rt.verifyVolumeProjects(sandbox, mounts); err == nil {
		t.Fatal("a read-write Volume with a foreign project was accepted")
	}
}
