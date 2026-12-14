package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	nodev1 "github.com/zibyn/orrery/gen/node/v1"
	"github.com/zibyn/orrery/internal/generation"
	"github.com/zibyn/orrery/internal/manifest"
	"github.com/zibyn/orrery/internal/volumefs"
)

// fakeVolumes is orrery-volumefs's writable side: one Volume whose next
// seal is set by the test, recording what the Agent tells it.
type fakeVolumes struct {
	mu        sync.Mutex
	sealed    volumefs.Sealed
	seals     int
	committed []string
	unmounted []string
	onSeal    func() // runs as each seal is taken
	onHash    func() // runs as each seal hashes, once taken is reported

	mountedGenerations   []string
	unmountedGenerations []string
	sealedVolumes        []string        // Volumes SealVolume was called for, in order
	mounted              map[string]bool // when non-nil, only these have a writable daemon mount
}

func (f *fakeVolumes) MountVolume(_ context.Context, volume, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.mounted != nil {
		f.mounted[volume] = true
	}
	return nil
}

func (f *fakeVolumes) UnmountVolume(_ context.Context, volume string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.unmounted = append(f.unmounted, volume)
	return nil
}

func (f *fakeVolumes) MountGeneration(_ context.Context, generation string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mountedGenerations = append(f.mountedGenerations, generation)
	return nil
}

func (f *fakeVolumes) UnmountGeneration(_ context.Context, generation string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.unmountedGenerations = append(f.unmountedGenerations, generation)
	return nil
}

func (f *fakeVolumes) Generations(context.Context) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.mountedGenerations...), nil
}

func (f *fakeVolumes) SealVolume(_ context.Context, volume string, taken func()) (volumefs.Sealed, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sealedVolumes = append(f.sealedVolumes, volume)
	if f.mounted != nil && !f.mounted[volume] {
		return volumefs.Sealed{}, fmt.Errorf("Volume %s is not mounted", volume)
	}
	f.seals++
	if f.onSeal != nil {
		f.onSeal()
	}
	if taken != nil {
		taken()
	}
	if f.onHash != nil {
		f.onHash()
	}
	return f.sealed, nil
}

func (f *fakeVolumes) SetVolumeUpload(_ context.Context, _ string, upload string, seq uint64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sealed.Upload, f.sealed.UploadSeq = upload, seq
	return nil
}

func (f *fakeVolumes) VolumeCommitted(_ context.Context, _ string, generation string, seq uint64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sealed.Upload = ""
	if generation != "" {
		f.committed = append(f.committed, generation)
		f.sealed.Base, f.sealed.Dirty, f.sealed.Manifest, f.sealed.Pending = generation, false, nil, nil
	}
	return nil
}

// dirtyVolume seals one new file per content, their objects written where
// the daemon keeps sealed objects.
func dirtyVolume(t *testing.T, root, volume string, contents ...string) volumefs.Sealed {
	t.Helper()
	m := generation.Manifest{Kind: generation.KindTree, Entries: []generation.Entry{
		{Entry: manifest.Entry{Path: "out", Type: manifest.TypeDir}, Mode: 0o755},
	}}
	var pending []string
	for i, content := range contents {
		sum := sha256.Sum256([]byte(content))
		digest := hex.EncodeToString(sum[:])
		writeTestFile(t, filepath.Join(volumeObjectsPath(root, volume), digest), content, 0o600)
		size := int64(len(content))
		m.Entries = append(m.Entries, generation.Entry{Entry: manifest.Entry{
			Path: fmt.Sprintf("out/%d", i), Type: manifest.TypeFile, Size: &size, SHA256: digest,
		}, Mode: 0o644})
		pending = append(pending, digest)
	}
	return volumefs.Sealed{Base: "head-0", Seq: 3, Dirty: true, Manifest: &m, Pending: pending}
}

// manyContents is n distinct small file contents.
func manyContents(n int) []string {
	contents := make([]string, n)
	for i := range contents {
		contents[i] = fmt.Sprintf("object %d", i)
	}
	return contents
}

// assertStored checks that every sealed object reached the store with its
// bytes.
func assertStored(t *testing.T, node *fakeGenerationNode, contents []string) {
	t.Helper()
	node.mu.Lock() // a PUT canceled by a failure may still be landing
	defer node.mu.Unlock()
	for _, content := range contents {
		sum := sha256.Sum256([]byte(content))
		if got := string(node.objects[hex.EncodeToString(sum[:])]); got != content {
			t.Fatalf("object %q stored as %q", content, got)
		}
	}
}

// A commit of many objects uploads them concurrently, at most 20 at a time
// (defaults.md "Node 并发对象上传"), and commits the sealed tree.
func TestVolumeCommitUploadsConcurrently(t *testing.T) {
	root := t.TempDir()
	volume := uuid.NewString()
	node := newFakeGenerationNode(t)
	node.putDelay = 20 * time.Millisecond
	contents := manyContents(100)
	sealed := dirtyVolume(t, root, volume, contents...)
	vols := &fakeVolumes{sealed: sealed}
	rt := newRuntime(ProviderContainerd, root, "node")
	rt.client, rt.volumes = node, vols

	if err := rt.commitVolumeOnce(context.Background(), 1, volume, uploadHigh); err != nil {
		t.Fatal(err)
	}
	if node.maxInflight < 2 || node.maxInflight > 20 {
		t.Fatalf("%d PUTs in flight at most, want 2 to 20", node.maxInflight)
	}
	assertStored(t, node, contents)
	for digest, n := range node.puts {
		if n != 1 {
			t.Fatalf("object %s PUT %d times, want once", digest, n)
		}
	}
	want, err := generation.Encode(*sealed.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	if node.head == "" || !bytes.Equal(node.manifests[node.head], want) {
		t.Fatalf("head %q holds a manifest other than the sealed tree", node.head)
	}
}

// One failed PUT fails the commit, cancels the other uploads in flight and
// starts no more, and leaves no upload for the daemon to retry; the next
// commit submits afresh on the same base and uploads what the store still
// lacks.
func TestVolumeCommitFailsOnOneFailedUpload(t *testing.T) {
	root := t.TempDir()
	volume := uuid.NewString()
	node := newFakeGenerationNode(t)
	contents := manyContents(100)
	vols := &fakeVolumes{sealed: dirtyVolume(t, root, volume, contents...)}
	node.failPut = vols.sealed.Pending[0] // the first PUT to start
	node.holdPuts = true                  // the others answer only once canceled
	rt := newRuntime(ProviderContainerd, root, "node")
	rt.client, rt.volumes = node, vols

	if err := rt.commitVolumeOnce(context.Background(), 1, volume, uploadHigh); err == nil {
		t.Fatal("a commit with a failed upload succeeded")
	}
	if node.head != "" || len(vols.committed) != 0 || vols.sealed.Upload != "" {
		t.Fatalf("head %q, daemon told %v, pending upload %q after a failed upload", node.head, vols.committed, vols.sealed.Upload)
	}
	node.mu.Lock()
	stored := len(node.objects)
	node.holdPuts = false
	node.mu.Unlock()
	if stored != 0 {
		t.Fatalf("%d of %d objects stored after the first failure, want the rest canceled", stored, len(contents))
	}

	if err := rt.commitVolumeOnce(context.Background(), 1, volume, uploadHigh); err != nil {
		t.Fatal(err)
	}
	if node.head == "" || len(vols.committed) != 1 || vols.committed[0] != node.head {
		t.Fatalf("head %q, daemon told %v", node.head, vols.committed)
	}
	if len(node.bases) != 2 || node.bases[1] != "head-0" {
		t.Fatalf("bases = %v, want the retry on the Volume's head", node.bases)
	}
	assertStored(t, node, contents)
}

func TestVolumeCommitUploadsTheDirtySetAndAdvances(t *testing.T) {
	root := t.TempDir()
	volume := uuid.NewString()
	node := newFakeGenerationNode(t)
	vols := &fakeVolumes{sealed: dirtyVolume(t, root, volume, "42")}
	rt := newRuntime(ProviderContainerd, root, "node")
	rt.client, rt.volumes = node, vols

	if err := rt.commitVolumeOnce(context.Background(), 1, volume, uploadHigh); err != nil {
		t.Fatal(err)
	}
	if node.head == "" || len(vols.committed) != 1 || vols.committed[0] != node.head {
		t.Fatalf("head %q, daemon told %v", node.head, vols.committed)
	}
	if len(node.bases) != 1 || node.bases[0] != "head-0" {
		t.Fatalf("bases = %v, want the Volume's head", node.bases)
	}
	sum := sha256.Sum256([]byte("42"))
	if string(node.objects[hex.EncodeToString(sum[:])]) != "42" {
		t.Fatal("the sealed object was not uploaded")
	}
	m, err := generation.Decode(node.manifests[node.head])
	if err != nil || len(m.Entries) != 2 || m.Kind != generation.KindTree {
		t.Fatalf("uploaded manifest = %+v, %v", m, err)
	}

	// Nothing written since: no commit.
	if err := rt.commitVolumeOnce(context.Background(), 1, volume, uploadHigh); err != nil {
		t.Fatal(err)
	}
	if len(node.bases) != 1 {
		t.Fatal("an unchanged Volume was committed again")
	}
}

// A commit sent before an Agent restart or a lost reply is retried, not
// rebuilt on a stale base.
func TestVolumeCommitRetriesThePendingUpload(t *testing.T) {
	root := t.TempDir()
	volume := uuid.NewString()
	node := newFakeGenerationNode(t)
	node.manifests["upload-1"] = []byte("{}")
	vols := &fakeVolumes{sealed: volumefs.Sealed{Base: "head-0", Upload: "upload-1", UploadSeq: 2, Seq: 2, Dirty: true}}
	rt := newRuntime(ProviderContainerd, root, "node")
	rt.client, rt.volumes = node, vols
	if err := rt.commitVolumeOnce(context.Background(), 1, volume, uploadHigh); err != nil {
		t.Fatal(err)
	}
	if node.head != "upload-1" || len(node.bases) != 0 {
		t.Fatalf("head %q after %d submits, want the pending upload and none", node.head, len(node.bases))
	}
}

func TestVolumeCommitHolderRefused(t *testing.T) {
	root := t.TempDir()
	volume := uuid.NewString()
	node := newFakeGenerationNode(t)
	node.refuse = status.Error(codes.FailedPrecondition, "no Sandbox holds the Volume")
	vols := &fakeVolumes{sealed: dirtyVolume(t, root, volume, "x")}
	rt := newRuntime(ProviderContainerd, root, "node")
	rt.client, rt.volumes = node, vols
	if err := rt.commitVolumeOnce(context.Background(), 1, volume, uploadHigh); !errors.Is(err, errHolderRefused) {
		t.Fatalf("err = %v, want errHolderRefused", err)
	}
}

// A stop commits each Volume before it unmounts it and forgets the record.
func TestStopCommitsVolumesBeforeReleasingThem(t *testing.T) {
	fastCommitRetries(t)
	root := t.TempDir()
	volume := uuid.NewString()
	node := newFakeGenerationNode(t)
	node.unavailable = 1 // the first attempt fails and is retried
	vols := &fakeVolumes{sealed: dirtyVolume(t, root, volume, "final")}
	rt := newRuntime(ProviderContainerd, root, "node")
	rt.client, rt.volumes = node, vols
	id := uuid.New()
	if _, err := rt.mountVolumes(context.Background(), id, []volumeMount{{ID: volume, Path: "/data", Name: "data"}}); err != nil {
		t.Fatal(err)
	}
	if err := rt.commitVolumes(context.Background(), id, 1, func() {}); err != nil {
		t.Fatal(err)
	}
	if len(vols.committed) != 1 || len(vols.unmounted) != 1 || vols.unmounted[0] != volume {
		t.Fatalf("committed %v, unmounted %v", vols.committed, vols.unmounted)
	}
	if _, err := os.Stat(volumeRecordPath(root, id)); !os.IsNotExist(err) {
		t.Fatal("the Volume record outlived the stop")
	}
}

// A Volume that cannot reach orrery-volumefs fails the Create with the
// volume_fetch_failed cause (the Resource name is gone; ticket 05).
func TestVolumeMountFailureIsVolumeFetchFailed(t *testing.T) {
	rt := newRuntime(ProviderContainerd, t.TempDir(), "node")
	cause, err := rt.mountVolumes(context.Background(), uuid.New(), []volumeMount{
		{ID: uuid.NewString(), Path: "/data", Name: "data"},
	})
	if err == nil || cause != "volume_fetch_failed" {
		t.Fatalf("cause = %q, err = %v", cause, err)
	}
}

// A read-only Volume mounts its pinned Generation read-only, and two
// Sandboxes sharing that Generation keep it mounted until the last stops
// (runtime.md §17).
func TestReadOnlyVolumeMountSharesItsGeneration(t *testing.T) {
	root := t.TempDir()
	rt := newRuntime(ProviderContainerd, root, "node")
	vols := &fakeVolumes{}
	rt.volumes = vols
	volume, generation := uuid.NewString(), uuid.NewString()
	first, second := uuid.New(), uuid.New()
	mount := volumeMount{ID: volume, Path: "/data", Name: "data", Mode: "ro", Head: generation}

	if _, err := rt.mountVolumes(context.Background(), first, []volumeMount{mount}); err != nil {
		t.Fatal(err)
	}
	if len(vols.mountedGenerations) != 1 || vols.mountedGenerations[0] != generation {
		t.Fatalf("mounted generations = %v, want %s", vols.mountedGenerations, generation)
	}
	if link, err := os.Readlink(filepath.Join(sandboxVolumesPath(root, first), "data")); err != nil || link != volumeGenerationPath(root, generation) {
		t.Fatalf("ORRERY_VOLUMES link = %q, %v", link, err)
	}
	bind := rt.volumeBindMounts([]volumeMount{mount})
	if len(bind) != 1 || bind[0].Source != volumeGenerationPath(root, generation) || !slices.Contains(bind[0].Options, "ro") {
		t.Fatalf("bind mount = %+v", bind)
	}

	if _, err := rt.mountVolumes(context.Background(), second, []volumeMount{mount}); err != nil {
		t.Fatal(err)
	}
	if err := rt.commitVolumes(context.Background(), first, 1, func() {}); err != nil {
		t.Fatal(err)
	}
	if len(vols.unmountedGenerations) != 0 {
		t.Fatalf("unmounted %v while a Sandbox still mounts it", vols.unmountedGenerations)
	}
	if err := rt.commitVolumes(context.Background(), second, 1, func() {}); err != nil {
		t.Fatal(err)
	}
	if len(vols.unmountedGenerations) != 1 || vols.unmountedGenerations[0] != generation {
		t.Fatalf("unmounted generations = %v, want %s", vols.unmountedGenerations, generation)
	}
}

// After an Agent restart, the records rebuild the read-only Generation
// mounts and their counts; a mount nothing holds is unmounted.
func TestRebuildVolumeGenerationRefs(t *testing.T) {
	root := t.TempDir()
	sandbox, generation, volume := uuid.New(), uuid.NewString(), uuid.NewString()
	record := []volumeMount{{ID: volume, Path: "/data", Name: "data", Mode: "ro", Head: generation}}
	data, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(sandboxPath(root, sandbox), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(volumeRecordPath(root, sandbox), data, 0o644); err != nil {
		t.Fatal(err)
	}

	rt := newRuntime(ProviderContainerd, root, "node")
	vols := &fakeVolumes{}
	rt.volumes = vols
	rt.track(sandbox, 1)
	rt.rebuildVolumeGenerationRefs(context.Background())
	if len(vols.mountedGenerations) != 1 || vols.mountedGenerations[0] != generation {
		t.Fatalf("mounted generations = %v, want %s", vols.mountedGenerations, generation)
	}
	if len(vols.unmountedGenerations) != 0 {
		t.Fatalf("unmounted a held generation: %v", vols.unmountedGenerations)
	}

	orphan := uuid.NewString()
	restarted := newRuntime(ProviderContainerd, root, "node")
	orphanVols := &fakeVolumes{mountedGenerations: []string{orphan}}
	restarted.volumes = orphanVols
	restarted.rebuildVolumeGenerationRefs(context.Background())
	if len(orphanVols.unmountedGenerations) != 1 || orphanVols.unmountedGenerations[0] != orphan {
		t.Fatalf("unmounted generations = %v, want the orphan %s", orphanVols.unmountedGenerations, orphan)
	}
}

// A build mounts each context Volume's pinned Generation read-only, holding it
// for the build and keeping it while another Sandbox still uses it.
func TestMountBuildContextGenerations(t *testing.T) {
	volumes := &fakeVolumes{}
	r := &Runtime{dataRoot: t.TempDir(), volumes: volumes, volumeGenerationRefs: &generationRefs{}}
	id := uuid.New()
	generation := uuid.New().String()
	contexts := []*nodev1.BuildContext{
		{Name: "ctx", VolumeId: uuid.NewString(), GenerationId: generation},
		{Name: "empty", VolumeId: uuid.NewString()}, // a never-committed Volume
	}
	if err := r.mountBuildContextGenerations(context.Background(), id, contexts); err != nil {
		t.Fatal(err)
	}
	volumes.mu.Lock()
	mounted := append([]string(nil), volumes.mountedGenerations...)
	volumes.mu.Unlock()
	if !slices.Equal(mounted, []string{generation, ""}) {
		t.Fatalf("mounted Generations = %q, want [%q empty]", mounted, generation)
	}
	if got := volumeGenerationPath(r.dataRoot, generation); got != filepath.Join(r.dataRoot, "generations", generation) {
		t.Fatalf("context path = %q", got)
	}

	// Another Sandbox still uses the Generation, so the build's release keeps it.
	r.volumeGenerationRefs.hold(uuid.NewString(), []string{generation})
	r.releaseVolumeGenerations(context.Background(), id)
	volumes.mu.Lock()
	unmounted := append([]string(nil), volumes.unmountedGenerations...)
	volumes.mu.Unlock()
	if slices.Contains(unmounted, generation) {
		t.Fatalf("unmounted a Generation still in use: %q", unmounted)
	}
}

// retryVolumeFetch makes len(backoff)+1 attempts: it returns the schedule's
// last error once exhausted and stops at once when ctx is canceled.
func TestRetryVolumeFetch(t *testing.T) {
	unreachable := errors.New("unreachable")
	backoff := []time.Duration{0, 0}
	tests := []struct {
		name     string
		backoff  []time.Duration
		fetch    func(attempts *int) error
		cancel   bool
		wantErr  error
		attempts int
	}{
		{
			name:     "succeeds on the first attempt",
			backoff:  backoff,
			fetch:    func(*int) error { return nil },
			attempts: 1,
		},
		{
			name:    "succeeds after retries",
			backoff: backoff,
			fetch: func(attempts *int) error {
				if *attempts < 3 {
					return errors.New("not yet")
				}
				return nil
			},
			attempts: 3,
		},
		{
			name:     "exhausts the schedule",
			backoff:  backoff,
			fetch:    func(*int) error { return unreachable },
			wantErr:  unreachable,
			attempts: 3,
		},
		{
			name:     "stops on cancellation",
			backoff:  []time.Duration{time.Hour},
			fetch:    func(*int) error { return unreachable },
			cancel:   true,
			wantErr:  context.Canceled,
			attempts: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			attempts := 0
			err := retryVolumeFetch(ctx, tt.backoff, func() error {
				attempts++
				if tt.cancel {
					cancel()
				}
				return tt.fetch(&attempts)
			})
			if attempts != tt.attempts {
				t.Fatalf("fetch attempts = %d, want %d", attempts, tt.attempts)
			}
			if tt.wantErr == nil {
				if err != nil {
					t.Fatalf("err = %v, want nil", err)
				}
				return
			}
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("err = %v, want %v", err, tt.wantErr)
			}
		})
	}
}

// A Volume mount mode is "rw", "ro" or empty (read-write); its name is one
// non-empty path segment.
func TestValidVolumeMount(t *testing.T) {
	modes := map[string]bool{
		"":    true,
		"rw":  true,
		"ro":  true,
		"RO":  false,
		"r":   false,
		"rwx": false,
		" ":   false,
	}
	for mode, want := range modes {
		if got := validVolumeMode(mode); got != want {
			t.Errorf("validVolumeMode(%q) = %v, want %v", mode, got, want)
		}
	}
	names := map[string]bool{
		"data":   true,
		"a":      true,
		"..":     false,
		".":      false,
		"":       false,
		"a/b":    false,
		"a\x00b": false,
	}
	for name, want := range names {
		if got := validVolumeName(name); got != want {
			t.Errorf("validVolumeName(%q) = %v, want %v", name, got, want)
		}
	}
}
