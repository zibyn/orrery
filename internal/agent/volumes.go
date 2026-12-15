package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/google/uuid"
	specs "github.com/opencontainers/runtime-spec/specs-go"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	nodev1 "github.com/zibyn/orrery/gen/node/v1"
	"github.com/zibyn/orrery/internal/generation"
	"github.com/zibyn/orrery/internal/manifest"
	"github.com/zibyn/orrery/internal/volumefs"
)

// volumeCommitInterval is how often a dirty Volume is committed while its
// Sandbox runs (runtime.md §17), and sandboxCommitInterval its filesystem
// (defaults.md「Sandbox 文件系统运行中提交间隔」). Vars so tests are fast; the
// ORRERY_TEST_* variables are e2e hooks, never deployment config.
var (
	volumeCommitInterval  = testInterval("ORRERY_TEST_VOLUME_COMMIT_INTERVAL", 60*time.Second)
	sandboxCommitInterval = testInterval("ORRERY_TEST_SANDBOX_COMMIT_INTERVAL", 5*time.Minute)
)

func testInterval(env string, fallback time.Duration) time.Duration {
	if d, err := time.ParseDuration(os.Getenv(env)); err == nil && d > 0 {
		return d
	}
	return fallback
}

// volumeMounter is orrery-volumefs's writable side and its read-only
// Generation mounts as the Agent drives them; tests fake it.
type volumeMounter interface {
	MountVolume(ctx context.Context, volume, head string) error
	UnmountVolume(ctx context.Context, volume string) error
	MountGeneration(ctx context.Context, generation string) error
	UnmountGeneration(ctx context.Context, generation string) error
	Generations(ctx context.Context) ([]string, error)
	SealVolume(ctx context.Context, volume string, taken func()) (volumefs.Sealed, error)
	SetVolumeUpload(ctx context.Context, volume, upload string, seq uint64) error
	VolumeCommitted(ctx context.Context, volume, generation string, seq uint64) error
}

// volumeMount is one CreateSandbox volumes entry. Mode is "rw" (empty for a
// record from before modes) or "ro"; Head is the Generation the mount reads.
type volumeMount struct {
	ID   string `json:"id"`
	Path string `json:"path"`
	Name string `json:"name"`
	Mode string `json:"mode,omitempty"`
	Head string `json:"head,omitempty"`
}

func (v volumeMount) readOnly() bool { return v.Mode == "ro" }

// writableVolumes keeps the read-write mounts: a read-only Volume has no
// writable daemon mount to commit or to charge to a finite project.
func writableVolumes(volumes []volumeMount) []volumeMount {
	out := make([]volumeMount, 0, len(volumes))
	for _, v := range volumes {
		if !v.readOnly() {
			out = append(out, v)
		}
	}
	return out
}

// validVolumeMode accepts a mount mode; empty is read-write.
func validVolumeMode(mode string) bool {
	return mode == "" || mode == "rw" || mode == "ro"
}

func validVolumeGeneration(generation string) bool {
	if generation == "" {
		return true
	}
	_, err := uuid.Parse(generation)
	return err == nil
}

func volumeMounts(in []*nodev1.VolumeMount) []volumeMount {
	out := make([]volumeMount, 0, len(in))
	for _, v := range in {
		out = append(out, volumeMount{ID: v.GetVolumeId(), Path: v.GetPath(), Name: v.GetName(), Mode: v.GetMode(), Head: v.GetHeadGenerationId()})
	}
	return out
}

// volumeDaemonPath is the daemon's writable mount of a Volume (runtime.md §17).
func volumeDaemonPath(dataRoot, volume string) string {
	return filepath.Join(dataRoot, "volumes", volume, "mnt")
}

// volumeGenerationPath is the daemon's read-only mount of a Generation; the
// empty Generation is the one shared empty tree.
func volumeGenerationPath(dataRoot, generation string) string {
	name := generation
	if name == "" {
		name = "empty"
	}
	return filepath.Join(dataRoot, "generations", name)
}

func volumeObjectsPath(dataRoot, volume string) string {
	return filepath.Join(dataRoot, "volumes", volume, "objects")
}

// sandboxVolumesPath holds one symlink per Volume name: a Local Sandbox's
// ORRERY_VOLUMES (runtime.md §10).
func sandboxVolumesPath(dataRoot string, id uuid.UUID) string {
	return filepath.Join(sandboxPath(dataRoot, id), "volumes")
}

// volumeRecordPath lists the Sandbox's Volumes, so a stop after an Agent
// restart still commits and releases them.
func volumeRecordPath(dataRoot string, id uuid.UUID) string {
	return filepath.Join(sandboxPath(dataRoot, id), "volumes.json")
}

func readVolumeRecord(dataRoot string, id uuid.UUID) []volumeMount {
	data, err := os.ReadFile(volumeRecordPath(dataRoot, id))
	if err != nil {
		return nil
	}
	var volumes []volumeMount
	if err := json.Unmarshal(data, &volumes); err != nil {
		slog.Warn("unreadable Volume record", "sandbox_id", id, "error", err)
	}
	return volumes
}

// mountVolumes has the daemon mount each Volume writable, or each read-only
// Volume's pinned Generation read-only, and records them. A Volume already
// mounted (an Agent restart, a re-sent Create) keeps its uncommitted state.
func (r *Runtime) mountVolumes(ctx context.Context, id uuid.UUID, volumes []volumeMount) (string, error) {
	if len(volumes) == 0 {
		return "", nil
	}
	if r.volumes == nil {
		return "volume_fetch_failed", errors.New("orrery-volumefs is not configured")
	}
	for _, v := range volumes {
		if _, err := uuid.Parse(v.ID); err != nil || !validVolumeName(v.Name) {
			return "runtime_create_failed", fmt.Errorf("invalid Volume %q (%q)", v.ID, v.Name)
		}
		if !validVolumeMode(v.Mode) {
			return "runtime_create_failed", fmt.Errorf("invalid Volume mode %q", v.Mode)
		}
		if v.readOnly() && !validVolumeGeneration(v.Head) {
			return "runtime_create_failed", fmt.Errorf("invalid Volume %q Generation %q", v.ID, v.Head)
		}
	}
	data, err := json.Marshal(volumes)
	if err != nil {
		return "runtime_create_failed", err
	}
	if err := os.MkdirAll(sandboxPath(r.dataRoot, id), 0o755); err != nil {
		return "runtime_create_failed", err
	}
	if err := os.WriteFile(volumeRecordPath(r.dataRoot, id), data, 0o644); err != nil {
		return "runtime_create_failed", err
	}
	// A re-create without a stop releases the Generations it held; re-hold
	// first, so a mount the re-create keeps is not unmounted under it.
	previous := r.volumeGenerationRefs.release(id.String())
	var generations []string
	for _, v := range volumes {
		if v.readOnly() {
			generations = append(generations, v.Head)
		}
	}
	r.volumeGenerationRefs.hold(id.String(), generations)
	for _, generation := range previous {
		r.unmountUnusedGeneration(ctx, generation)
	}
	links := sandboxVolumesPath(r.dataRoot, id)
	if err := os.RemoveAll(links); err != nil {
		return "runtime_create_failed", err
	}
	if err := os.MkdirAll(links, 0o755); err != nil {
		return "runtime_create_failed", err
	}
	for _, v := range volumes {
		var target string
		if v.readOnly() {
			err := retryVolumeFetch(ctx, volumeFetchBackoff, func() error {
				return r.volumes.MountGeneration(ctx, v.Head)
			})
			if err != nil {
				return "volume_fetch_failed", fmt.Errorf("mount Volume %s Generation %s: %w", v.ID, v.Head, err)
			}
			target = volumeGenerationPath(r.dataRoot, v.Head)
		} else {
			err := retryVolumeFetch(ctx, volumeFetchBackoff, func() error {
				return r.volumes.MountVolume(ctx, v.ID, v.Head)
			})
			if err != nil {
				return "volume_fetch_failed", fmt.Errorf("mount Volume %s: %w", v.ID, err)
			}
			target = volumeDaemonPath(r.dataRoot, v.ID)
		}
		if err := os.Symlink(target, filepath.Join(links, v.Name)); err != nil {
			return "runtime_create_failed", err
		}
	}
	return "", nil
}

// mountBuildContextGenerations mounts each build context's pinned Volume
// Generation read-only and holds it for the build Sandbox's life, so a
// concurrent mount of the same Generation keeps it (runtime.md §12, §17).
func (r *Runtime) mountBuildContextGenerations(ctx context.Context, id uuid.UUID, contexts []*nodev1.BuildContext) error {
	if len(contexts) == 0 {
		return nil
	}
	if r.volumes == nil {
		return errors.New("orrery-volumefs is not configured")
	}
	generations := make([]string, 0, len(contexts))
	for _, buildCtx := range contexts {
		if !buildTokenPattern.MatchString(buildCtx.GetName()) {
			return fmt.Errorf("invalid context name %q", buildCtx.GetName())
		}
		if !validVolumeGeneration(buildCtx.GetGenerationId()) {
			return fmt.Errorf("invalid context Generation %q", buildCtx.GetGenerationId())
		}
		generations = append(generations, buildCtx.GetGenerationId())
	}
	previous := r.volumeGenerationRefs.release(id.String()) // a re-sent BuildTemplate
	r.volumeGenerationRefs.hold(id.String(), generations)
	for _, generation := range previous {
		r.unmountUnusedGeneration(ctx, generation)
	}
	for _, generation := range generations {
		err := retryVolumeFetch(ctx, volumeFetchBackoff, func() error {
			return r.volumes.MountGeneration(ctx, generation)
		})
		if err != nil {
			r.releaseVolumeGenerations(context.WithoutCancel(ctx), id)
			return fmt.Errorf("mount context Generation %s: %w", generation, err)
		}
	}
	return nil
}

// volumeBindMounts bind-mounts each read-write Volume writable and each
// read-only Volume's Generation read-only at its path.
func (r *Runtime) volumeBindMounts(volumes []volumeMount) []specs.Mount {
	mounts := make([]specs.Mount, 0, len(volumes))
	for _, v := range volumes {
		if v.readOnly() {
			mounts = append(mounts, bindMount(volumeGenerationPath(r.dataRoot, v.Head), v.Path, "ro"))
			continue
		}
		mounts = append(mounts, bindMount(volumeDaemonPath(r.dataRoot, v.ID), v.Path, "rw"))
	}
	return mounts
}

// releaseVolumeGenerations drops the Sandbox's holds and unmounts every
// Generation no other Sandbox uses.
func (r *Runtime) releaseVolumeGenerations(ctx context.Context, id uuid.UUID) {
	for _, generation := range r.volumeGenerationRefs.release(id.String()) {
		r.unmountUnusedGeneration(ctx, generation)
	}
}

func (r *Runtime) unmountUnusedGeneration(ctx context.Context, generation string) {
	unlock := r.volumeGenerationRefs.lock(generation)
	defer unlock()
	if r.volumeGenerationRefs.used(generation) || r.volumes == nil {
		return
	}
	if err := r.volumes.UnmountGeneration(ctx, generation); err != nil {
		slog.Warn("unmount Volume Generation", "generation", generation, "error", err)
	}
}

// rebuildVolumeGenerationRefs restores the read-only Generation holds of the
// Sandboxes this Agent adopted after a restart from their Volume records,
// mounts what the daemon lost, then unmounts what nothing holds any more.
func (r *Runtime) rebuildVolumeGenerationRefs(ctx context.Context) {
	for id := range r.managedSnapshot() {
		sandboxID, err := uuid.Parse(id)
		if err != nil {
			continue
		}
		var generations []string
		for _, v := range readVolumeRecord(r.dataRoot, sandboxID) {
			if v.readOnly() && validVolumeGeneration(v.Head) {
				generations = append(generations, v.Head)
			}
		}
		if len(generations) == 0 {
			continue
		}
		r.volumeGenerationRefs.hold(id, generations)
		if r.volumes == nil {
			continue
		}
		for _, generation := range generations {
			err := retryVolumeFetch(ctx, volumeFetchBackoff, func() error {
				return r.volumes.MountGeneration(ctx, generation)
			})
			if err != nil {
				slog.Warn("remount Volume Generation", "generation", generation, "error", err)
			}
		}
	}
	if r.volumes == nil {
		return
	}
	mounted, err := r.volumes.Generations(ctx)
	if err != nil {
		slog.Warn("list Volume Generation mounts", "error", err)
		return
	}
	for _, generation := range mounted {
		r.unmountUnusedGeneration(ctx, generation)
	}
}

// runningLoops are the running Sandboxes' periodic commits.
type runningLoops struct {
	mu    sync.Mutex
	loops map[string]runningLoop
}

type runningLoop struct {
	ctx    context.Context // ends with the stop, as does a CommitSandbox's retrying
	cancel context.CancelFunc
	done   chan struct{}
}

// startRunningCommits commits the Sandbox's filesystem every
// sandboxCommitInterval and its dirty Volumes every volumeCommitInterval
// until stopRunningCommits (runtime.md §16, §17).
func (r *Runtime) startRunningCommits(id uuid.UUID, generation int64) {
	r.stopRunningCommits(id)
	volumes := readVolumeRecord(r.dataRoot, id)
	loopCtx, cancel := context.WithCancel(context.Background())
	loop := runningLoop{ctx: loopCtx, cancel: cancel, done: make(chan struct{})}
	r.runningLoops.mu.Lock()
	if r.runningLoops.loops == nil {
		r.runningLoops.loops = map[string]runningLoop{}
	}
	r.runningLoops.loops[id.String()] = loop
	r.runningLoops.mu.Unlock()
	go func() {
		defer close(loop.done)
		filesystem := time.NewTicker(sandboxCommitInterval)
		defer filesystem.Stop()
		var volumeTicks <-chan time.Time
		if len(writableVolumes(volumes)) > 0 {
			ticker := time.NewTicker(volumeCommitInterval)
			defer ticker.Stop()
			volumeTicks = ticker.C
		}
		for {
			select {
			case <-loopCtx.Done():
			case <-filesystem.C:
				if loopCtx.Err() == nil {
					if err := r.commitRunning(loopCtx, id, generation, commitPeriodic); err != nil && loopCtx.Err() == nil {
						slog.Warn("periodic Sandbox filesystem commit", "sandbox_id", id, "error", err)
					}
				}
			case <-volumeTicks:
				r.commitVolumesRunning(loopCtx, id, generation, volumes)
			}
			if loopCtx.Err() != nil {
				return
			}
		}
	}()
}

func (r *Runtime) commitVolumesRunning(ctx context.Context, id uuid.UUID, generation int64, volumes []volumeMount) {
	lock := r.commitLock(id)
	lock.Lock()
	defer lock.Unlock()
	for _, v := range volumes {
		if v.readOnly() {
			continue // a read-only mount has nothing to commit
		}
		if err := r.commitVolumeOnce(ctx, generation, v.ID, uploadLow); err != nil && ctx.Err() == nil {
			slog.Warn("periodic Volume commit", "sandbox_id", id, "volume_id", v.ID, "error", err)
		}
	}
}

// stopRunningCommits ends the periodic loop and waits for the commit in hand:
// a filesystem commit's attempt finishes, a Volume commit is canceled.
func (r *Runtime) stopRunningCommits(id uuid.UUID) {
	r.runningLoops.mu.Lock()
	loop, ok := r.runningLoops.loops[id.String()]
	delete(r.runningLoops.loops, id.String())
	r.runningLoops.mu.Unlock()
	if ok {
		loop.cancel()
		<-loop.done
	}
}

// resumeRunningCommits restarts the loops of Sandboxes adopted after an
// Agent restart or reconnect, thawing a cgroup the previous Agent died with
// frozen; one a running commit holds is that commit's to thaw.
func (r *Runtime) resumeRunningCommits(ctx context.Context) {
	for id, generation := range r.managedSnapshot() {
		sandboxID, err := uuid.Parse(id)
		if err != nil {
			continue
		}
		if lock := r.commitLock(sandboxID); lock.TryLock() {
			if target, ok, err := r.driver.commitTarget(ctx, sandboxID); err == nil && ok && target.cgroup != "" {
				if err := thawCgroup(target.cgroup); err != nil {
					slog.Warn("thaw the Sandbox cgroup", "sandbox_id", sandboxID, "error", err)
				}
			}
			lock.Unlock()
		}
		r.startRunningCommits(sandboxID, generation)
	}
}

// commitVolumes commits each of a stopped Sandbox's Volumes, retrying, and
// unmounts it once committed (or once no Sandbox may commit it). A Volume
// that cannot be committed stays mounted with its writes; the Sandbox ends
// commit_failed.
func (r *Runtime) commitVolumes(ctx context.Context, id uuid.UUID, generation int64, retrying func()) error {
	volumes := readVolumeRecord(r.dataRoot, id)
	for _, v := range volumes {
		if v.readOnly() {
			continue // a read-only mount has nothing to commit
		}
		log := slog.With("sandbox_id", id, "volume_id", v.ID)
		err := retryCommit(ctx, "Volume "+v.ID, log, func() error { return r.commitVolumeOnce(ctx, generation, v.ID, uploadHigh) }, retrying)
		if err != nil {
			return err
		}
		if err := r.volumes.UnmountVolume(ctx, v.ID); err != nil {
			return fmt.Errorf("unmount Volume %s: %w", v.ID, err)
		}
	}
	r.releaseVolumeGenerations(ctx, id)
	if err := os.RemoveAll(sandboxVolumesPath(r.dataRoot, id)); err != nil {
		return err
	}
	return os.RemoveAll(volumeRecordPath(r.dataRoot, id))
}

// commitVolumeOnce is node-protocol.md "Generation 提交" for a Volume: the
// daemon seals its dirty files into objects, the Agent uploads what the
// store lacks, and the Control Plane advances the Volume's head under the
// holder's fence. A Volume unchanged since its last commit sends nothing.
// priority is uploadLow for a periodic commit and uploadHigh for a stop.
func (r *Runtime) commitVolumeOnce(ctx context.Context, gen int64, volume string, priority uploadPriority) error {
	if r.client == nil {
		return errors.New("the Node is not connected")
	}
	s, err := r.volumes.SealVolume(ctx, volume, nil)
	if err != nil {
		return err
	}
	return r.submitVolume(ctx, gen, volume, s, priority)
}

// submitVolume uploads a seal and makes it the Volume's head.
func (r *Runtime) submitVolume(ctx context.Context, gen int64, volume string, s volumefs.Sealed, priority uploadPriority) error {
	if s.Upload != "" {
		// A commit whose reply was lost: retry it before building on it.
		// shortcut: after a lost reply CommitSandbox's Volume is resealed here,
		// after its freeze, so it is committed whole but later than the
		// filesystem, finish the lost commit before the freeze if a workload
		// needs the two at one point in time even then.
		var err error
		if err := r.finishVolumeCommit(ctx, volume, s.Upload, s.UploadSeq); err != nil && !errors.Is(err, errUploadRefused) {
			return err
		}
		if s, err = r.volumes.SealVolume(ctx, volume, nil); err != nil {
			return err
		}
	}
	if !s.Dirty || s.Manifest == nil {
		return nil
	}
	encoded, err := generation.Encode(*s.Manifest)
	if err != nil {
		return fmt.Errorf("%w: %w", errCommitFailed, err)
	}
	pending := map[string]bool{}
	for _, d := range s.Pending {
		pending[d] = true
	}
	var changed []generation.Entry
	for _, e := range s.Manifest.Entries {
		if e.Type != manifest.TypeFile {
			continue
		}
		hit := pending[e.SHA256]
		for _, b := range e.Blocks {
			hit = hit || pending[b]
		}
		if hit {
			changed = append(changed, e)
		}
	}
	ack, err := r.streamGeneration(ctx, &nodev1.GenerationChunk{VolumeId: volume, Generation: gen, BaseGenerationId: s.Base}, changed)
	if err := submitOutcome(err); err != nil {
		return err
	}
	root, err := os.OpenRoot(volumeObjectsPath(r.dataRoot, volume))
	if err != nil {
		return err
	}
	defer root.Close() //nolint:errcheck // read-only handle
	sources := map[string]manifest.Source{}
	for _, d := range s.Pending {
		if info, err := root.Stat(d); err == nil {
			sources[d] = manifest.Source{Path: d, Size: info.Size()}
		}
	}
	if err := r.uploadGeneration(ctx, root, ack, sources, encoded, priority); err != nil {
		return err
	}
	if err := r.volumes.SetVolumeUpload(ctx, volume, ack.GetUploadId(), s.Seq); err != nil {
		return err
	}
	return r.finishVolumeCommit(ctx, volume, ack.GetUploadId(), s.Seq)
}

// errUploadRefused is a CommitGeneration the Control Plane refused (objects
// missing, head moved). The upload is forgotten and the next attempt submits
// afresh; only a refused Submit means no Sandbox may commit the Volume.
var errUploadRefused = errors.New("the Control Plane refused the upload")

// finishVolumeCommit sends CommitGeneration and tells the daemon its new
// base; a refused upload is forgotten, so the next attempt seals afresh.
func (r *Runtime) finishVolumeCommit(ctx context.Context, volume, upload string, seq uint64) error {
	_, err := r.client.CommitGeneration(ctx, &nodev1.CommitGenerationRequest{UploadId: upload})
	switch status.Code(err) {
	case codes.OK:
		return r.volumes.VolumeCommitted(ctx, volume, upload, seq)
	case codes.FailedPrecondition, codes.InvalidArgument:
		if err := r.volumes.VolumeCommitted(ctx, volume, "", 0); err != nil {
			return err
		}
		return fmt.Errorf("%w: %w", errUploadRefused, err)
	}
	return err
}
