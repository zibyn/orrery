package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	nodev1 "github.com/zibyn/orrery/gen/node/v1"
	"github.com/zibyn/orrery/internal/generation"
	"github.com/zibyn/orrery/internal/manifest"
	"github.com/zibyn/orrery/internal/nodeproto"
	"github.com/zibyn/orrery/internal/resourcefs"
)

// commitRetryMin and commitRetryMax bound the backoff between commit
// attempts (defaults.md "Generation 提交重试").
var commitRetryMin, commitRetryMax = time.Second, 5 * time.Minute

// commitStalledAfter is the failure from which a stop shows commit_stalled.
const commitStalledAfter = 3

// commitTarget is the filesystem a Sandbox commits (runtime.md §16): a
// container upperdir (KindDiff) or a Local working directory (KindTree),
// without the runtime mount points in exclude.
type commitTarget struct {
	root    string
	kind    string
	exclude []string
	// cgroup is the container's cgroup v2 directory, which a running commit
	// freezes; empty for Local, which has none.
	cgroup string
}

// commitMode is when a Sandbox's filesystem is committed (runtime.md §16).
type commitMode int

const (
	commitStopped   commitMode = iota // the Runtime has ended
	commitPeriodic                    // ready, every sandboxCommitInterval
	commitRequested                   // ready, for CommitSandbox
)

// racyWindow covers the coarse clock behind file timestamps: a file changed
// this close to a running commit's snapshot could change again with the same
// stat, so its digests are not kept and the next commit reads it again, as
// Git's racy-clean rule does. A var so tests can close it.
var racyWindow = 20 * time.Millisecond

// errCommitFailed is a commit no retry can finish: the filesystem cannot be
// read or the Control Plane rejects what it holds. The Sandbox ends
// commit_failed and its disk stays.
var errCommitFailed = errors.New("commit_failed")

// errHolderRefused is a holder the Control Plane no longer commits for: the
// Sandbox is deleted, elsewhere, or at a newer generation.
var errHolderRefused = errors.New("the Control Plane refused the holder")

func isCommitFailed(err error) bool { return errors.Is(err, errCommitFailed) }

// statTable is the Agent-local record of a Sandbox's last commit: the head
// it produced and the stat of every file in it.
type statTable struct {
	Generation string                `json:"generation"`
	Files      map[string]statRecord `json:"files"`
	// Manifest is the SHA-256 of the committed manifest: with no file's stat
	// changed, an equal one means a running commit has nothing to commit.
	Manifest string `json:"manifest,omitempty"`
}

func statTablePath(dataRoot string, id uuid.UUID) string {
	return filepath.Join(sandboxPath(dataRoot, id), "generation-stat.json")
}

// pendingTablePath holds the table of a commit sent but not acknowledged, so
// a commit whose reply was lost is not rebuilt on a stale base.
func pendingTablePath(dataRoot string, id uuid.UUID) string {
	return statTablePath(dataRoot, id) + ".pending"
}

func readStatTable(path string) (statTable, error) {
	var table statTable
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return table, nil
	}
	if err != nil {
		return table, err
	}
	if err := json.Unmarshal(data, &table); err != nil {
		slog.Warn("discard an unreadable stat table", "path", path, "error", err)
		return statTable{}, nil
	}
	return table, nil
}

func writeStatTable(path string, table statTable) error {
	data, err := json.Marshal(table)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// commitWithRetry commits the target until it succeeds, backing off and
// calling retrying from the third failed attempt. It returns nil once
// committed or once the holder is refused (nothing is left to commit to), an
// errCommitFailed, or ctx's error.
func (r *Runtime) commitWithRetry(ctx context.Context, id uuid.UUID, gen int64, target commitTarget, retrying func()) error {
	log := slog.With("sandbox_id", id)
	return retryCommit(ctx, "the Sandbox filesystem", log, func() error { return r.commitOnce(ctx, id, gen, target, commitStopped) }, retrying)
}

// commitRunning commits a ready Sandbox's filesystem as it is at one point in
// time, with the stop's retries; the Sandbox stays ready, and a retry shows
// as running with commit_retrying (runtime.md §16). mode is commitPeriodic,
// which skips a round that would copy too much under the freeze, or
// commitRequested, CommitSandbox's, which also takes the Volumes. It waits for the Sandbox's other
// commits, and once ctx ends (a StopSandbox) it still finishes the attempt in
// hand but retries no more.
func (r *Runtime) commitRunning(ctx context.Context, id uuid.UUID, gen int64, mode commitMode) error {
	lock := r.commitLock(id)
	lock.Lock()
	defer lock.Unlock()
	return r.commitRunningLocked(ctx, id, gen, mode)
}

// commitSandbox is CommitSandbox (node-protocol.md): the filesystem and every
// held Volume, taken in one freeze, all committed before it returns. A
// request no newer than one already committed is answered at once; one that
// arrives during another commit waits for it and commits again.
func (r *Runtime) commitSandbox(ctx context.Context, id uuid.UUID, gen, request int64) error {
	// A stop ends the retries: its own commit covers the request.
	r.runningLoops.mu.Lock()
	loop, looping := r.runningLoops.loops[id.String()]
	r.runningLoops.mu.Unlock()
	if looping {
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
		defer cancel()
		defer context.AfterFunc(loop.ctx, cancel)()
	}
	lock := r.commitLock(id)
	lock.Lock()
	defer lock.Unlock()
	// shortcut: the last request committed is kept in memory, so after an
	// Agent restart a redelivered request commits again, persist it beside
	// the stat table if those extra freezes and commits show up.
	if done, ok := r.commitRequests.Load(id); ok && done.(int64) >= request {
		return nil
	}
	// A stop that took the lock first has committed already; its Runtime is gone.
	r.mu.Lock()
	running, ok := r.managed[id.String()]
	r.mu.Unlock()
	if !ok || running != gen {
		return fmt.Errorf("the Sandbox is not running at generation %d", gen)
	}
	if err := r.commitRunningLocked(ctx, id, gen, commitRequested); err != nil {
		return err
	}
	r.commitRequests.Store(id, request)
	return nil
}

// commitRunningLocked is commitRunning under the Sandbox's commitLock.
func (r *Runtime) commitRunningLocked(ctx context.Context, id uuid.UUID, gen int64, mode commitMode) error {
	target, ok, err := r.driver.commitTarget(ctx, id)
	if err != nil || !ok {
		return err
	}
	attempt := context.WithoutCancel(ctx)
	stalled := false
	err = retryCommit(ctx, "the running Sandbox filesystem", slog.With("sandbox_id", id), func() error {
		return r.commitOnce(attempt, id, gen, target, mode)
	}, func() {
		stalled = true
		r.reportCommitRetrying(id, gen, true)
	})
	if stalled && err == nil {
		r.reportCommitRetrying(id, gen, false)
	}
	return err
}

// commitLock serializes a Sandbox's commits: the periodic ones, CommitSandbox
// and the stop's.
func (r *Runtime) commitLock(id uuid.UUID) *sync.Mutex {
	lock, _ := r.commitLocks.LoadOrStore(id, &sync.Mutex{})
	return lock.(*sync.Mutex)
}

// reportCommitRetrying is `running` with commit_retrying: the Control Plane
// shows commit_stalled on the ready Sandbox until it is reported false.
func (r *Runtime) reportCommitRetrying(id uuid.UUID, gen int64, retrying bool) {
	r.send(&nodev1.AgentMessage{Message: &nodev1.AgentMessage_SandboxObserved{SandboxObserved: &nodev1.SandboxObserved{
		SandboxId: id.String(), Generation: gen, Phase: string(nodeproto.SandboxPhaseRunning),
		Address: recordedAddress(r.dataRoot, id), CommitRetrying: retrying,
	}}})
}

// retryCommit runs one commit attempt until it succeeds, as commitWithRetry
// describes; a Volume's commit shares it. what names what is committed in
// the logs, log carries its ids.
func retryCommit(ctx context.Context, what string, log *slog.Logger, once func() error, retrying func()) error {
	delay := commitRetryMin
	for failures := 0; ; {
		err := once()
		switch {
		case err == nil:
			return nil
		case errors.Is(err, errHolderRefused):
			log.Info("commit of "+what+" refused; nothing to commit to", "error", err)
			return nil
		case isCommitFailed(err) || ctx.Err() != nil:
			return err
		}
		failures++
		log.Warn("commit "+what, "attempt", failures, "error", err, "retry_in", delay)
		if failures >= commitStalledAfter {
			retrying()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
		delay = min(delay*2, commitRetryMax)
	}
}

// commitOnce is one pass of node-protocol.md "Generation 提交".
func (r *Runtime) commitOnce(ctx context.Context, id uuid.UUID, gen int64, target commitTarget, mode commitMode) error {
	if target.root == "" {
		return fmt.Errorf("%w: the containerd snapshot has no upperdir", errCommitFailed)
	}
	if r.client == nil {
		return errors.New("the Node is not connected")
	}
	tablePath, pendingPath := statTablePath(r.dataRoot, id), pendingTablePath(r.dataRoot, id)
	if err := r.settlePending(ctx, tablePath, pendingPath); err != nil {
		return err
	}
	table, err := readStatTable(tablePath)
	if err != nil {
		return err
	}
	defer os.RemoveAll(stagingPath(r.dataRoot, id)) //nolint:errcheck // the next running commit clears it too
	// CommitSandbox takes the held Volumes too, sealed at the filesystem's
	// point in time (runtime.md §16, §17).
	var volumes []volumeMount
	if mode == commitRequested {
		volumes = readVolumeRecord(r.dataRoot, id)
	}
	var seal func()
	sealed := func() ([]resourcefs.Sealed, error) { return nil, nil }
	if len(volumes) > 0 {
		seal = func() { sealed = r.sealVolumes(ctx, volumes) }
	}
	scan, from, ok, err := r.takeFilesystem(id, target, table, mode, seal)
	if err != nil {
		return err
	}
	if ok {
		// A periodic commit is background work: it uses the low-priority half
		// of the Node's upload slots, like a periodic Volume commit.
		priority := uploadHigh
		if mode == commitPeriodic {
			priority = uploadLow
		}
		if err := r.submitFilesystem(ctx, id, gen, table, scan, from, priority); err != nil {
			return err
		}
	}
	seals, err := sealed()
	if err != nil {
		return err
	}
	for i, s := range seals {
		if err := r.submitVolume(ctx, gen, volumes[i].ID, s, uploadHigh); err != nil {
			return fmt.Errorf("commit Volume %s: %w", volumes[i].ID, err)
		}
	}
	return nil
}

// sealVolumes seals each Volume and returns once every seal has taken its
// point in time (runtime.md §17); wait returns the seals once their dirty
// files are hashed, which a freeze need not wait for.
func (r *Runtime) sealVolumes(ctx context.Context, volumes []volumeMount) (wait func() ([]resourcefs.Sealed, error)) {
	sealed := make([]resourcefs.Sealed, len(volumes))
	var taken sync.WaitGroup
	var g errgroup.Group
	for i, v := range volumes {
		taken.Add(1)
		done := sync.OnceFunc(taken.Done)
		g.Go(func() error {
			defer done() // a failed seal takes nothing
			s, err := r.volumes.SealVolume(ctx, v.ID, done)
			if err != nil {
				return fmt.Errorf("seal Volume %s: %w", v.ID, err)
			}
			sealed[i] = s
			return nil
		})
	}
	taken.Wait()
	return func() ([]resourcefs.Sealed, error) { return sealed, g.Wait() }
}

// submitFilesystem uploads what a scan took from the directory from and
// makes it the Sandbox's head.
func (r *Runtime) submitFilesystem(ctx context.Context, id uuid.UUID, gen int64, table statTable, scan fsScan, from string, priority uploadPriority) error {
	tablePath, pendingPath := statTablePath(r.dataRoot, id), pendingTablePath(r.dataRoot, id)
	encoded, err := generation.Encode(scan.manifest)
	if err != nil {
		return fmt.Errorf("%w: %w", errCommitFailed, err)
	}
	ack, err := r.submitGeneration(ctx, id, gen, table.Generation, scan.changed)
	if err := submitOutcome(err); err != nil {
		return err
	}
	root, err := os.OpenRoot(from)
	if err != nil {
		return fmt.Errorf("%w: %w", errCommitFailed, err)
	}
	defer root.Close() //nolint:errcheck // read-only handle
	if err := r.uploadGeneration(ctx, root, ack, scan.objects, encoded, priority); err != nil {
		return err
	}
	pending := statTable{Generation: ack.GetUploadId(), Files: scan.files, Manifest: manifestDigest(encoded)}
	if err := writeStatTable(pendingPath, pending); err != nil {
		return err
	}
	return r.finishCommit(ctx, tablePath, pendingPath, pending.Generation)
}

func manifestDigest(encoded []byte) string {
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

// takeFilesystem scans target into what this commit submits, and returns the
// directory the changed files are read from: the target itself, or the
// staging copy of a frozen container. A running commit has nothing to submit
// (ok false) when nothing changed since the last commit, or for a periodic
// round that would copy more than noReflinkCopyCap under the freeze
// (runtime.md §16). A running commit calls seal, if any, at its point in
// time: inside the freeze, which an unchanged filesystem takes for the seal
// alone, or right after a Local scan.
func (r *Runtime) takeFilesystem(id uuid.UUID, target commitTarget, table statTable, mode commitMode, seal func()) (scan fsScan, from string, ok bool, err error) {
	if mode == commitStopped {
		scan, err := scanFilesystem(target.root, target.kind, target.exclude, table.Files)
		if err != nil {
			return fsScan{}, "", false, fmt.Errorf("%w: scan %s: %w", errCommitFailed, target.root, err)
		}
		return scan, target.root, true, nil
	}
	// Errors are retried: the Sandbox runs on, and its stop commits anyway.
	start := time.Now()
	if scan, err = statFilesystem(target.root, target.kind, target.exclude, table.Files); err != nil {
		return fsScan{}, "", false, fmt.Errorf("scan %s: %w", target.root, err)
	}
	unchanged := func(scan fsScan) bool {
		if len(scan.stale) > 0 {
			return false
		}
		encoded, err := generation.Encode(scan.manifest)
		return err == nil && manifestDigest(encoded) == table.Manifest
	}
	if target.cgroup == "" { // Local: no freeze, each file as it is when read
		if seal != nil {
			seal()
		}
		if unchanged(scan) {
			return fsScan{}, "", false, nil
		}
		if err := scan.hashStale(os.DirFS(target.root)); err != nil {
			return fsScan{}, "", false, err
		}
		from = target.root
	} else {
		if unchanged(scan) && seal == nil {
			return fsScan{}, "", false, nil
		}
		if scan, ok, err = r.freezeAndStage(id, target, table.Files, scan, mode, seal); err != nil || !ok || unchanged(scan) {
			return fsScan{}, "", false, err
		}
		from = stagingPath(r.dataRoot, id)
	}
	for path, record := range scan.files {
		if record.Ctime > start.Add(-racyWindow).UnixNano() {
			record.SHA256, record.Blocks = "", nil
			scan.files[path] = record
		}
	}
	return scan, from, true, nil
}

// freezeAndStage takes a running container's filesystem at one point in time
// into staging (runtime.md §16). pre is the scan before the freeze: its
// changed files are written back first when they will be cloned, or decide a
// periodic round's skip (ok false) when copied. The freeze only seals the
// Volumes, rescans and copies the changed files to staging; they are hashed
// after the thaw.
func (r *Runtime) freezeAndStage(id uuid.UUID, target commitTarget, prev map[string]statRecord, pre fsScan, mode commitMode, seal func()) (fsScan, bool, error) {
	staging := stagingPath(r.dataRoot, id)
	if err := os.RemoveAll(staging); err != nil {
		return fsScan{}, false, err
	}
	if err := os.MkdirAll(staging, 0o700); err != nil {
		return fsScan{}, false, err
	}
	var paths []string
	var size int64
	for _, i := range pre.stale {
		e := pre.manifest.Entries[i]
		paths = append(paths, filepath.Join(target.root, e.Path))
		size += *e.Size
	}
	reflink := len(paths) > 0 && canReflink(paths[0], staging)
	if reflink {
		if err := fdatasyncFiles(paths); err != nil {
			return fsScan{}, false, err
		}
	} else if mode == commitPeriodic && size > noReflinkCopyCap {
		slog.Info("skip a periodic commit: too much to copy under the freeze without reflink", "sandbox_id", id, "bytes", size)
		return fsScan{}, false, nil
	}
	thaw, err := freezeCgroup(target.cgroup)
	if err != nil {
		return fsScan{}, false, err
	}
	if seal != nil {
		seal()
	}
	scan, err := statFilesystem(target.root, target.kind, target.exclude, prev)
	if err == nil {
		rels := make([]string, 0, len(scan.stale))
		for _, i := range scan.stale {
			rels = append(rels, scan.manifest.Entries[i].Path)
		}
		err = stageFiles(target.root, staging, rels, reflink)
	}
	if err := errors.Join(err, thaw()); err != nil {
		return fsScan{}, false, err
	}
	if err := scan.hashStale(os.DirFS(staging)); err != nil {
		return fsScan{}, false, err
	}
	return scan, true, nil
}

// submitOutcome classifies a SubmitGeneration error: a refused holder, a
// manifest no retry can fix (errCommitFailed), or a retryable error.
func submitOutcome(err error) error {
	switch status.Code(err) {
	case codes.OK:
		return nil
	case codes.FailedPrecondition:
		return fmt.Errorf("%w: %w", errHolderRefused, err)
	case codes.InvalidArgument:
		return fmt.Errorf("%w: %w", errCommitFailed, err)
	}
	return err
}

// uploadGeneration uploads the objects the store lacks from root, then the
// manifest of the open upload. priority decides which half of the Node's
// upload slots it may use.
func (r *Runtime) uploadGeneration(ctx context.Context, root *os.Root, ack *nodev1.GenerationAck, objects map[string]manifest.Source, encoded []byte, priority uploadPriority) error {
	if err := r.uploadPublishObjects(ctx, root, ack.GetMissingSha256(), objects, priority); err != nil {
		return err
	}
	return r.putGenerationManifest(ctx, ack.GetUploadId(), encoded)
}

// settlePending finishes or drops a commit an earlier attempt sent: a retried
// CommitGeneration of the head still succeeds.
func (r *Runtime) settlePending(ctx context.Context, tablePath, pendingPath string) error {
	pending, err := readStatTable(pendingPath)
	if err != nil || pending.Generation == "" {
		return err
	}
	err = r.finishCommit(ctx, tablePath, pendingPath, pending.Generation)
	if status.Code(err) == codes.FailedPrecondition || status.Code(err) == codes.InvalidArgument {
		return os.Remove(pendingPath) // never committed; this attempt starts over
	}
	return err
}

func (r *Runtime) finishCommit(ctx context.Context, tablePath, pendingPath, uploadID string) error {
	if _, err := r.client.CommitGeneration(ctx, &nodev1.CommitGenerationRequest{UploadId: uploadID}); err != nil {
		return err
	}
	return os.Rename(pendingPath, tablePath)
}

// submitGeneration streams the changed file entries and opens the upload.
func (r *Runtime) submitGeneration(ctx context.Context, id uuid.UUID, gen int64, base string, changed []generation.Entry) (*nodev1.GenerationAck, error) {
	return r.streamGeneration(ctx, &nodev1.GenerationChunk{SandboxId: id.String(), Generation: gen, BaseGenerationId: base}, changed)
}

// streamGeneration sends first, holding the holder fields, then the changed
// file entries.
func (r *Runtime) streamGeneration(ctx context.Context, first *nodev1.GenerationChunk, changed []generation.Entry) (*nodev1.GenerationAck, error) {
	stream, err := r.client.SubmitGeneration(ctx)
	if err != nil {
		return nil, err
	}
	chunk := first
	for i, e := range changed {
		if i > 0 && i%publishChunkEntries == 0 {
			if err := stream.Send(chunk); err != nil {
				return nil, sendStatus(err, stream.CloseAndRecv)
			}
			chunk = &nodev1.GenerationChunk{}
		}
		size := *e.Size
		chunk.Entries = append(chunk.Entries, &nodev1.ManifestEntry{
			Path: e.Path, Type: e.Type, Size: &size, Sha256: e.SHA256, Blocks: e.Blocks,
		})
	}
	if err := stream.Send(chunk); err != nil {
		return nil, sendStatus(err, stream.CloseAndRecv)
	}
	return stream.CloseAndRecv()
}

// sendStatus is a client stream Send's error. Send returns a bare io.EOF once
// the server has ended the stream; closeAndRecv then yields the status it
// ended it with (a refused holder, a proxy's 413), which the retry needs.
func sendStatus[T any](err error, closeAndRecv func() (T, error)) error {
	if err != io.EOF {
		return err
	}
	if _, recvErr := closeAndRecv(); recvErr != nil {
		return recvErr
	}
	return err
}

// putGenerationManifest uploads the full manifest to the upload's key. The
// URL is signed without a checksum (node-protocol.md "Presign").
func (r *Runtime) putGenerationManifest(ctx context.Context, uploadID string, data []byte) error {
	resp, err := r.presign(ctx, &nodev1.PresignRequest{Generations: []string{uploadID}, Method: "PUT"})
	if err != nil {
		return err
	}
	if len(resp.GetUrls()) != 1 {
		return fmt.Errorf("Presign returned %d URLs for one Generation", len(resp.GetUrls()))
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, resp.GetUrls()[0], bytes.NewReader(data))
	if err != nil {
		return err
	}
	res, err := publishHTTP.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close() //nolint:errcheck // drained below
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
		return fmt.Errorf("upload Generation manifest: HTTP %d: %s", res.StatusCode, bytes.TrimSpace(body))
	}
	return nil
}
