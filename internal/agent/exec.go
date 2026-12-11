package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	nodev1 "github.com/zibyn/orrery/gen/node/v1"
	"github.com/zibyn/orrery/internal/supervisor"
)

const (
	// execGrace is the SIGTERM-to-SIGKILL grace (defaults.md).
	execGrace = int64(10)
	execDial  = 30 * time.Second
	// execBatchBytes bounds one OutputBatch.
	execBatchBytes = 64 << 10
)

// deliverExecSpec starts delivering the record and sends the spec over the
// Supervisor socket. env and cwd are Provider-specific (the container path
// gets the image's PATH and a /workspace-relative cwd); the rest of the Exec
// is shared (runtime.md §4).
func (r *Runtime) deliverExecSpec(ctx context.Context, sandboxID, execID uuid.UUID, dir string, cmd *nodev1.StartExec, env map[string]string, cwd string) error {
	// The record outlives the control socket: the Supervisor writes `exit` and
	// removes ctl.sock before the Agent can reconnect. Delivery therefore never
	// waits for the spec dial; both goroutines poll the record instead.
	go r.observeStarted(ctx, sandboxID, execID, dir)
	go r.streamExec(ctx, sandboxID, execID, dir)

	conn, err := dialUnix(ctx, func() (net.Conn, error) { return r.dialCtl(dir, execID) }, execDial)
	if err != nil {
		// A Supervisor that finished while we dialed has already removed the
		// socket; streamExec is delivering the record, so this is not a failure.
		if recordExists(dir, "exit") {
			return nil
		}
		return fmt.Errorf("connect to Supervisor: %w", err)
	}
	// The baseline precedes the command: execve waits for the spec (§9).
	r.writeOOMBaseline(sandboxID, dir)
	spec := supervisor.Spec{
		Argv:           cmd.Argv,
		Env:            env,
		SecretEnv:      cmd.SecretEnv,
		Cwd:            cwd,
		GraceSeconds:   execGrace,
		LogCap:         cmd.LogCap,
		Stdin:          cmd.Stdin,
		TimeoutSeconds: timeoutPtr(cmd.TimeoutSeconds),
	}
	if cmd.Pty != nil {
		// The Supervisor allocates the pty itself; stdin is ignored in PTY mode
		// (api.md §4).
		spec.Pty = &supervisor.PTY{Rows: uint16(cmd.Pty.Rows), Cols: uint16(cmd.Pty.Cols)}
		spec.PtyIdleSeconds = cmd.PtyIdleSeconds
		spec.Stdin = nil
	}
	raw, err := json.Marshal(spec)
	if err != nil {
		conn.Close() //nolint:errcheck // nothing to flush
		return err
	}
	if _, err := conn.Write(append(raw, '\n')); err != nil {
		conn.Close() //nolint:errcheck // write already failed
		return fmt.Errorf("send spec: %w", err)
	}
	conn.Close() //nolint:errcheck // the Supervisor keeps the listener

	return nil
}

func timeoutPtr(seconds int64) *int64 {
	if seconds <= 0 {
		return nil
	}
	return &seconds
}

// execEnv merges the platform's values last: the caller's variables first,
// then PATH with binDir appended (node-protocol.md). binDir is /.orrery/bin
// for a container Runtime and the Agent's own bin directory for Local
// (runtime.md §10).
func execEnv(caller map[string]string, basePath, binDir string) map[string]string {
	env := make(map[string]string, len(caller)+1)
	for key, value := range caller {
		env[key] = value
	}
	path := env["PATH"]
	if path == "" {
		path = basePath
	}
	if path == "" {
		env["PATH"] = binDir
	} else {
		env["PATH"] = path + ":" + binDir
	}
	return env
}

// cancelExec relays the persistent cancel intent. It waits for the Supervisor's
// socket so a cancel that arrives before StartExec still lands.
func (r *Runtime) cancelExec(ctx context.Context, sandboxID, execID uuid.UUID) error {
	// A build has no Supervisor socket: CancelExec aborts the buildx process.
	if r.cancelBuild(execID.String()) {
		return nil
	}
	// Only the Exec's own Sandbox: any Sandbox can create run/<exec_id>.
	dir := filepath.Join(sandboxRunPath(r.dataRoot, sandboxID), execID.String())
	deadline := time.Now().Add(execDial)
	for {
		if conn, err := r.dialCtl(dir, execID); err == nil {
			_, writeErr := conn.Write([]byte("cancel\n"))
			conn.Close() //nolint:errcheck // one line
			return writeErr
		}
		if time.Now().After(deadline) {
			return errors.New("supervisor socket never appeared")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// dialUnix retries dial until it connects or timeout passes.
func dialUnix(ctx context.Context, dial func() (net.Conn, error), timeout time.Duration) (net.Conn, error) {
	deadline := time.Now().Add(timeout)
	for {
		conn, err := dial()
		if err == nil {
			return conn, nil
		}
		if time.Now().After(deadline) {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// observeStarted reports execve success from the `started` record.
func (r *Runtime) observeStarted(ctx context.Context, sandboxID, execID uuid.UUID, dir string) {
	deadline := time.Now().Add(supervisor.SpecWait)
	for {
		raw, err := readRecord(dir, "started")
		if err == nil {
			r.sendExecObserved(sandboxID, execID, string(raw))
			return
		}
		if recordExists(dir, "exit") {
			return // start_failed; the exit frame carries it
		}
		if time.Now().After(deadline) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func (r *Runtime) sendExecObserved(sandboxID, execID uuid.UUID, startedAt string) {
	r.send(&nodev1.AgentMessage{Message: &nodev1.AgentMessage_ExecObserved{
		ExecObserved: &nodev1.ExecObserved{ExecId: execID.String(), StartedAt: startedAt, SandboxId: sandboxID.String()},
	}})
}

// streamExec pushes the record to the Control Plane and resumes from the
// stored_seq it acknowledges. Once the exit frame is acknowledged the record
// is deleted (runtime.md §7). A broken stream is reopened while this Control
// connection lives; a finished record left behind would otherwise keep its
// Exec running until the Agent reconnects.
func (r *Runtime) streamExec(ctx context.Context, sandboxID, execID uuid.UUID, dir string) {
	// Keyed by Sandbox too: another Sandbox's run/<exec_id> must not hold
	// the Exec's own delivery off.
	key := execKey(sandboxID, execID.String())
	if !r.beginExec(key) {
		return
	}
	defer r.endExec(key)

	backoff := time.Second
	for {
		err := r.deliverExec(ctx, sandboxID, execID, dir)
		if err == nil || ctx.Err() != nil {
			return
		}
		// The Control Plane refused this Exec; retrying cannot change that.
		if code := status.Code(err); code == codes.NotFound || code == codes.PermissionDenied || code == codes.InvalidArgument {
			slog.Warn("exec output refused", "exec_id", execID, "error", err)
			return
		}
		if _, statErr := os.Stat(dir); statErr != nil {
			return
		}
		slog.Warn("exec output stream failed", "exec_id", execID, "error", err, "retry_in", backoff)
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, 30*time.Second)
	}
}

// afterBatches, if set, runs after a pass reads the output and before the
// exit frame is acted on; a test writes the final frame and `exit` in that
// window.
var afterBatches = func() {}

// deliverExec is one ExecOutput stream: it returns nil once the exit frame is
// acknowledged and the record removed.
func (r *Runtime) deliverExec(ctx context.Context, sandboxID, execID uuid.UUID, dir string) error {
	// A stream that ends without a final Recv is released only by its context.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := r.execStream(ctx)
	if err != nil {
		return err
	}
	defer stream.CloseSend() //nolint:errcheck // best effort
	if err := stream.Send(&nodev1.OutputBatch{ExecId: execID.String(), SandboxId: sandboxID.String()}); err != nil {
		return err
	}
	ack, err := stream.Recv()
	if err != nil {
		return err
	}

	// The output file appears only after a successful execve; start_failed
	// writes just the exit record.
	f, err := waitOpen(ctx, dir)
	if err != nil {
		return err
	}
	seq := ack.StoredSeq
	if f != nil {
		defer f.Close() //nolint:errcheck // read-only
		if _, err := f.Seek(seq, io.SeekStart); err != nil {
			return err
		}
	}

	for ctx.Err() == nil {
		// The Supervisor writes the record's last frames before `exit`, so an
		// exit visible here means every frame is already in the output file:
		// read them first, and send the exit frame only in a pass that reads
		// none. Checking exit after the read lets the final frame land in
		// between and be dropped.
		exit, ready := readExit(dir)
		if f != nil {
			frames, next, err := readBatches(f, seq)
			if err != nil {
				return err
			}
			// A partial trailing frame is consumed by the failed read; seek back
			// to its first byte so the next pass parses it whole.
			if _, err := f.Seek(next, io.SeekStart); err != nil {
				return err
			}
			seq = next
			afterBatches()
			if len(frames) > 0 {
				if err := stream.Send(&nodev1.OutputBatch{ExecId: execID.String(), Frames: frames}); err != nil {
					return err
				}
				ack, err := stream.Recv()
				if err != nil {
					return err
				}
				seq = ack.StoredSeq
				if _, err := f.Seek(seq, io.SeekStart); err != nil {
					return err
				}
				continue
			}
		}

		if ready {
			exit = r.attributeHostOOM(sandboxID, dir, exit)
			frame := &nodev1.OutputFrame{Seq: seq, Stream: "exit", Cause: exit.Cause, Stage: exit.Stage, Reason: exit.Reason}
			if exit.ExitCode != nil {
				frame.ExitCode = exit.ExitCode
			}
			if exit.Signal != nil {
				frame.Signal = exit.Signal
			}
			if err := stream.Send(&nodev1.OutputBatch{ExecId: execID.String(), Frames: []*nodev1.OutputFrame{frame}}); err != nil {
				return err
			}
			if _, err := stream.Recv(); err != nil {
				return err
			}
			// A live attachment still reads `exit` to report the result on its
			// WebSocket (api.md §4).
			r.waitPTYDetached(ctx, execID.String())
			_ = os.RemoveAll(dir)
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
	return ctx.Err()
}

// waitOpen waits for the output record. A nil file with a nil error means the
// Supervisor wrote only the exit record (start_failed).
func waitOpen(ctx context.Context, dir string) (*os.File, error) {
	for {
		f, err := openRecord(dir, "output")
		if err == nil {
			return f, nil
		}
		if recordExists(dir, "exit") {
			return nil, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// readBatches reads frames until a batch is large enough or the file ends. The
// returned seq is the byte offset after the last frame read.
func readBatches(f *os.File, seq int64) ([]*nodev1.OutputFrame, int64, error) {
	var frames []*nodev1.OutputFrame
	size := 0
	for size < execBatchBytes {
		start := seq
		stream, data, err := supervisor.ReadFrame(f)
		if err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				return frames, seq, nil
			}
			return frames, seq, err
		}
		seq += supervisor.HeaderSize + int64(len(data))
		frames = append(frames, &nodev1.OutputFrame{
			Seq: start, Stream: supervisor.FrameName(stream), Data: data,
		})
		size += len(data)
	}
	return frames, seq, nil
}

func readExit(dir string) (supervisor.Exit, bool) {
	raw, err := readRecord(dir, "exit")
	if err != nil {
		return supervisor.Exit{}, false
	}
	var exit supervisor.Exit
	if err := json.Unmarshal(raw, &exit); err != nil {
		return supervisor.Exit{}, false
	}
	return supervisor.SanitizeExit(exit), true
}

func execKey(sandboxID uuid.UUID, execID string) string { return sandboxID.String() + "/" + execID }

func (r *Runtime) beginExec(id string) bool {
	r.execMu.Lock()
	defer r.execMu.Unlock()
	if _, ok := r.execs[id]; ok {
		return false
	}
	r.execs[id] = struct{}{}
	return true
}

func (r *Runtime) endExec(id string) {
	r.execMu.Lock()
	defer r.execMu.Unlock()
	delete(r.execs, id)
}
