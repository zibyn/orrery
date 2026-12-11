package agent

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"

	"github.com/zibyn/orrery/internal/nodeproto"
)

// fakeQuota replaces the XFS kernel boundary for ledger tests: projects are
// kept in memory and the device is the real one of the temporary data root,
// so inode walks still see the same filesystem.
type fakeQuota struct {
	device   uint64
	root     string
	projects map[uint32]xfsDquot
	inodes   map[string]xfsAttributes
}

func newQuotaRuntime(t *testing.T) (*Runtime, *fakeQuota) {
	t.Helper()
	dataRoot := t.TempDir()
	var st unix.Stat_t
	if err := unix.Lstat(dataRoot, &st); err != nil {
		t.Fatal(err)
	}
	f := &fakeQuota{
		device:   uint64(st.Dev),
		root:     t.TempDir(),
		projects: map[uint32]xfsDquot{},
		inodes:   map[string]xfsAttributes{},
	}
	old := xfsBoundary
	xfsBoundary = xfsBoundaryOps{
		device: f.deviceOf,
		read:   f.read,
		set:    f.set,
		root:   f.rootOf,
		inode:  f.inode,
	}
	t.Cleanup(func() { xfsBoundary = old })
	return newRuntime(ProviderLocal, dataRoot, "node"), f
}

func (f *fakeQuota) deviceOf(string) (uint64, error) { return f.device, nil }

func (f *fakeQuota) rootOf(uint64) (string, error) { return f.root, nil }

func (f *fakeQuota) read(_ string, id uint32) (xfsDquot, error) {
	q, ok := f.projects[id]
	if !ok {
		q = xfsDquot{Version: 1, Flags: 2}
	}
	q.ID = id
	return q, nil
}

func (f *fakeQuota) set(_ string, id uint32, limit int64) error {
	if limit < 512 {
		return errors.New("finite disk limit is below the XFS quota block size")
	}
	q := f.projects[id]
	q.ID = id
	q.Hard = uint64(limit / 512)
	f.projects[id] = q
	return nil
}

func (f *fakeQuota) inode(path string, set *uint32) (xfsAttributes, error) {
	a := f.inodes[path]
	if set != nil {
		var st unix.Stat_t
		if err := unix.Lstat(path, &st); err != nil {
			return a, err
		}
		a.Project = *set
		if st.Mode&unix.S_IFMT == unix.S_IFDIR {
			a.Flags |= projectInherit
		}
		f.inodes[path] = a
	}
	return a, nil
}

// readQuotaLedger returns the durable ledger as written on disk.
func readQuotaLedger(t *testing.T, r *Runtime) projectLedger {
	t.Helper()
	var got projectLedger
	if err := r.quotaLedger(func(l *projectLedger) error {
		got = *l
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return got
}

// A Volume attached to its first finite holder is recorded at once, so an
// adopt or a retried Create still matches the container's Volume list.
func TestQuotaFirstVolumeOwnerRecorded(t *testing.T) {
	rt, _ := newQuotaRuntime(t)
	sandbox := uuid.New()
	volume := uuid.NewString()

	p, err := rt.reserveProject(sandbox, 1<<20, []volumeMount{{ID: volume, Path: "/workspace"}})
	if err != nil {
		t.Fatal(err)
	}
	l := readQuotaLedger(t, rt)
	if got := l.Volumes[volume]; got != sandbox.String() {
		t.Fatalf("Volume owner = %q, want %q", got, sandbox)
	}
	if got := l.Sandboxes[sandbox.String()]; got.ID != p.ID {
		t.Fatalf("Sandbox project = %+v, want ID %d", got, p.ID)
	}
	// The same-owner skip keeps a retried Create from looking like a handoff.
	if _, err := rt.reserveProject(sandbox, 1<<20, []volumeMount{{ID: volume}}); err != nil {
		t.Fatal(err)
	}
	if l := readQuotaLedger(t, rt); l.Volumes[volume] != sandbox.String() || len(l.Handoffs) != 0 {
		t.Fatalf("retried Create changed the Volume record: %+v", l)
	}
}

// releaseProject retires a project only once the Sandbox's Volume data is
// gone and the meter shows no charged block or inode; the Volume mapping is
// dropped at that point so the ID does not stay pinned forever.
func TestQuotaReleaseWaitsForVolumeDataAndZeroMeter(t *testing.T) {
	rt, fake := newQuotaRuntime(t)
	sandbox := uuid.New()
	volume := uuid.NewString()
	p, err := rt.reserveProject(sandbox, 1<<20, []volumeMount{{ID: volume}})
	if err != nil {
		t.Fatal(err)
	}
	data := filepath.Join(rt.dataRoot, "volumes", volume, "data")
	if err := os.MkdirAll(data, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(data, "file"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := rt.releaseProject(sandbox); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := rt.projectFor(sandbox); err != nil || !ok {
		t.Fatalf("released while Volume data remained: ok=%v err=%v", ok, err)
	}
	if l := readQuotaLedger(t, rt); l.Volumes[volume] != sandbox.String() {
		t.Fatalf("Volume mapping = %q, want %q", l.Volumes[volume], sandbox)
	}
	if err := os.RemoveAll(data); err != nil {
		t.Fatal(err)
	}
	fake.projects[p.ID] = xfsDquot{Blocks: 8}
	if err := rt.releaseProject(sandbox); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := rt.projectFor(sandbox); err != nil || !ok {
		t.Fatalf("released with charged blocks: ok=%v err=%v", ok, err)
	}
	fake.projects[p.ID] = xfsDquot{Inodes: 1}
	if err := rt.releaseProject(sandbox); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := rt.projectFor(sandbox); err != nil || !ok {
		t.Fatalf("released with charged inodes: ok=%v err=%v", ok, err)
	}
	fake.projects[p.ID] = xfsDquot{}
	if err := rt.releaseProject(sandbox); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := rt.projectFor(sandbox); err != nil || ok {
		t.Fatalf("project after zero meter: ok=%v err=%v", ok, err)
	}
	l := readQuotaLedger(t, rt)
	if _, ok := l.Volumes[volume]; ok {
		t.Fatalf("Volume mapping survived release: %+v", l.Volumes)
	}
	if len(l.Released) != 1 || l.Released[0] != p.ID {
		t.Fatalf("released IDs = %v, want [%d]", l.Released, p.ID)
	}
}

// The capability probe is not a Sandbox: whatever it allocates must be gone
// from the ledger, or every connect, finite Create and adopt leaks an ID.
func TestQuotaProbeLeavesNoLedgerEntry(t *testing.T) {
	rt, _ := newQuotaRuntime(t)
	rt.diskUsage = func(string) (uint64, uint64, uint64, error) {
		return 1, 1 << 30, 1 << 31, nil
	}
	if rt.probeDiskQuota(rt.dataRoot) {
		t.Fatal("probe on a meter without enforcement reported support")
	}
	l := readQuotaLedger(t, rt)
	if len(l.Sandboxes) != 0 {
		t.Fatalf("probe kept Sandbox projects: %+v", l.Sandboxes)
	}
	if len(l.Released) != 1 {
		t.Fatalf("released IDs after probe = %v, want the probe project", l.Released)
	}
}

// A probe whose directory cannot be removed must say so: a silent failure
// leaves the ID charged with nothing to retry from.
func TestQuotaProbeLogsCleanupFailure(t *testing.T) {
	rt, _ := newQuotaRuntime(t)
	rt.diskUsage = func(string) (uint64, uint64, uint64, error) {
		return 1, 1 << 30, 1 << 31, nil
	}
	orig := xfsBoundary.inode
	var probeDir string
	xfsBoundary.inode = func(path string, set *uint32) (xfsAttributes, error) {
		if set != nil && strings.HasPrefix(filepath.Base(path), "quota-probe-") {
			probeDir = path
			if err := os.WriteFile(filepath.Join(path, "nested"), []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(path, 0o500); err != nil {
				t.Fatal(err)
			}
		}
		return orig(path, set)
	}
	t.Cleanup(func() {
		if probeDir != "" {
			_ = os.Chmod(probeDir, 0o700)
			_ = os.RemoveAll(probeDir)
		}
	})
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })

	if rt.probeDiskQuota(rt.dataRoot) {
		t.Fatal("probe without enforcement reported support")
	}
	if !strings.Contains(logs.String(), "remove the quota probe directory") {
		t.Fatalf("cleanup failure was silent: %q", logs.String())
	}
}

// A Create takes the Sandbox away from eviction before it prepares the quota:
// the clean mark goes under diskMu first, or eviction can drop a stopped
// Sandbox's disk and release its project mid-Create.
func TestCreateRemovesCleanMarkBeforeQuotaPreparation(t *testing.T) {
	rt := newRuntime(ProviderLocal, t.TempDir(), "node")
	id := uuid.New()
	if err := os.MkdirAll(sandboxPath(rt.dataRoot, id), 0o700); err != nil {
		t.Fatal(err)
	}
	mark := cleanMarkPath(rt.dataRoot, id)
	if err := os.WriteFile(mark, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := rt.createSandbox(context.Background(), &createSandboxSpec{
		sandboxID: id.String(),
		disk:      1 << 20,
		egress:    egressMode{name: nodeproto.EgressOpen},
	})
	if err == nil {
		t.Fatal("finite Create without a containerd driver succeeded")
	}
	if _, statErr := os.Stat(mark); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("clean mark after a refused Create = %v, want it removed before quota preparation", statErr)
	}
}

// allocateProject persists the immutable identity and its filesystem-root
// reservation; a retried Create returns the same project.
func TestQuotaAllocatePersistsIdentity(t *testing.T) {
	rt, fake := newQuotaRuntime(t)
	id := uuid.New()
	p, err := rt.reserveProject(id, 4<<20, nil)
	if err != nil {
		t.Fatal(err)
	}
	if p.ID < 1<<24 || p.Limit != 4<<20 || p.Device != fake.device {
		t.Fatalf("allocated %+v", p)
	}
	reservation := filepath.Join(fake.root, ".orrery-project-ids", strconv.FormatUint(uint64(p.ID), 10))
	if _, err := os.Stat(reservation); err != nil {
		t.Fatalf("filesystem-root reservation: %v", err)
	}
	again, err := rt.reserveProject(id, 4<<20, nil)
	if err != nil {
		t.Fatal(err)
	}
	if again.ID != p.ID {
		t.Fatalf("retried Create project = %d, want %d", again.ID, p.ID)
	}
	if l := readQuotaLedger(t, rt); len(l.Sandboxes) != 1 {
		t.Fatalf("Sandbox projects = %+v, want one", l.Sandboxes)
	}
}

// A released ID is reused only when the kernel meter shows nothing charged
// and the filesystem-root reservation still names this Agent.
func TestQuotaReleasedIDReusedOnlyWhenSafe(t *testing.T) {
	rt, fake := newQuotaRuntime(t)
	released := uint32(1 << 24)
	reservationDir := filepath.Join(fake.root, ".orrery-project-ids")
	if err := os.MkdirAll(reservationDir, 0o700); err != nil {
		t.Fatal(err)
	}
	reservation := filepath.Join(reservationDir, strconv.FormatUint(uint64(released), 10))
	setReleased := func() {
		if err := rt.quotaLedger(func(l *projectLedger) error {
			l.Released = []uint32{released}
			if l.Next <= released {
				l.Next = released + 1
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}

	fake.projects[released] = xfsDquot{Blocks: 8}
	setReleased()
	p, err := rt.reserveProject(uuid.New(), 1<<20, nil)
	if err != nil {
		t.Fatal(err)
	}
	if p.ID == released {
		t.Fatalf("charged project %d was reused", released)
	}

	fake.projects[released] = xfsDquot{}
	if err := os.WriteFile(reservation, []byte("someone\n/another/data-root\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	setReleased()
	p, err = rt.reserveProject(uuid.New(), 1<<20, nil)
	if err != nil {
		t.Fatal(err)
	}
	if p.ID == released {
		t.Fatalf("foreign project %d was reused", released)
	}

	if err := os.WriteFile(reservation, []byte("someone\n"+rt.dataRoot+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	setReleased()
	p, err = rt.reserveProject(uuid.New(), 1<<20, nil)
	if err != nil {
		t.Fatal(err)
	}
	if p.ID != released {
		t.Fatalf("safe released project = %d, want %d", p.ID, released)
	}
}

// releaseProject must keep the Volume mapping a pending handoff still names:
// dropping it writes a ledger that no longer loads, so every later finite
// Create, adopt, probe and ProjectUsage fails.
func TestQuotaReleaseKeepsPendingHandoffVolumeMapping(t *testing.T) {
	rt, fake := newQuotaRuntime(t)
	oldID, newID := uuid.New(), uuid.New()
	volume := uuid.NewString()
	const (
		oldProject = uint32(1 << 24)
		newProject = uint32(1<<24) + 1
		limit      = int64(8 << 20)
	)
	if err := rt.quotaLedger(func(l *projectLedger) error {
		l.Next = newProject + 1
		l.Sandboxes[oldID.String()] = projectIdentity{ID: oldProject, Limit: limit, Device: fake.device}
		l.Sandboxes[newID.String()] = projectIdentity{ID: newProject, Limit: limit, Device: fake.device}
		l.Volumes[volume] = oldID.String()
		l.Handoffs[volume] = projectHandoff{From: oldID.String(), To: newID.String(), OldProject: oldProject}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// The local write cache is already gone, which used to let releaseProject
	// delete the mapping before it noticed the handoff.
	if err := rt.releaseProject(oldID); err != nil {
		t.Fatal(err)
	}
	l := readQuotaLedger(t, rt)
	if got := l.Volumes[volume]; got != oldID.String() {
		t.Fatalf("pending handoff Volume owner = %q, want %q", got, oldID)
	}
	if _, ok := l.Sandboxes[oldID.String()]; !ok {
		t.Fatalf("released a project a pending handoff still names: %+v", l.Sandboxes)
	}
}

// A crash between recording a handoff and moving the inodes resumes the same
// transfer on retry, then charges the new holder without keeping a handoff.
func TestQuotaHandoffResumesAfterCrash(t *testing.T) {
	rt, fake := newQuotaRuntime(t)
	oldID, newID := uuid.New(), uuid.New()
	volume := uuid.NewString()
	const (
		oldProject = uint32(1 << 24)
		newProject = uint32(1<<24) + 1
		limit      = int64(8 << 20)
	)
	data := filepath.Join(rt.dataRoot, "volumes", volume, "data")
	if err := os.MkdirAll(data, 0o700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(data, "file")
	if err := os.WriteFile(file, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	fake.inodes[data] = xfsAttributes{Project: oldProject, Flags: projectInherit}
	fake.inodes[file] = xfsAttributes{Project: oldProject}
	if err := rt.quotaLedger(func(l *projectLedger) error {
		l.Next = newProject + 1
		l.Sandboxes[oldID.String()] = projectIdentity{ID: oldProject, Limit: limit, Device: fake.device}
		l.Sandboxes[newID.String()] = projectIdentity{ID: newProject, Limit: limit, Device: fake.device}
		l.Volumes[volume] = oldID.String()
		l.Handoffs[volume] = projectHandoff{From: oldID.String(), To: newID.String(), OldProject: oldProject}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	p, err := rt.reserveProject(newID, limit, []volumeMount{{ID: volume}})
	if err != nil {
		t.Fatal(err)
	}
	if p.ID != newProject {
		t.Fatalf("resumed project = %d, want %d", p.ID, newProject)
	}
	if got := fake.inodes[file].Project; got != newProject {
		t.Fatalf("Volume file project = %d, want %d", got, newProject)
	}
	l := readQuotaLedger(t, rt)
	if l.Volumes[volume] != newID.String() {
		t.Fatalf("Volume owner = %q, want %q", l.Volumes[volume], newID)
	}
	if len(l.Handoffs) != 0 {
		t.Fatalf("handoffs after resume: %+v", l.Handoffs)
	}
}
