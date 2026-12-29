package agent

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io/fs"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"golang.org/x/net/websocket"
	"google.golang.org/grpc/metadata"

	nodev1 "github.com/zibyn/orrery/gen/node/v1"
	"github.com/zibyn/orrery/internal/ptywire"
	"github.com/zibyn/orrery/internal/supervisor"
)

// fakeExecOutput is an ExecOutput stream that acknowledges every batch.
type fakeExecOutput struct {
	ctx     context.Context
	batches []*nodev1.OutputBatch
	exited  chan struct{}
}

func (f *fakeExecOutput) Send(batch *nodev1.OutputBatch) error {
	f.batches = append(f.batches, batch)
	if len(batch.Frames) > 0 && batch.Frames[0].Stream == "exit" {
		close(f.exited)
	}
	return nil
}

func (f *fakeExecOutput) Recv() (*nodev1.OutputAck, error) {
	ack := &nodev1.OutputAck{}
	if len(f.batches) > 0 {
		frames := f.batches[len(f.batches)-1].Frames
		if len(frames) > 0 {
			last := frames[len(frames)-1]
			ack.StoredSeq = last.Seq + supervisor.HeaderSize + int64(len(last.Data))
		}
	}
	return ack, nil
}
func (f *fakeExecOutput) Header() (metadata.MD, error) { return nil, nil }
func (f *fakeExecOutput) Trailer() metadata.MD         { return nil }
func (f *fakeExecOutput) CloseSend() error             { return nil }
func (f *fakeExecOutput) Context() context.Context     { return f.ctx }
func (f *fakeExecOutput) SendMsg(any) error            { return nil }
func (f *fakeExecOutput) RecvMsg(any) error            { return nil }

// TestStartExecReplaysFinishedRecord is the reconnect case: the Supervisor
// finished while the control stream was down, so StartExec is redelivered
// against a record whose ctl.sock is already gone.
func TestStartExecReplaysFinishedRecord(t *testing.T) {
	root := t.TempDir()
	sandboxID, execID := uuid.New(), uuid.New()
	dir := filepath.Join(sandboxRunPath(root, sandboxID), execID.String())
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	code := int32(7)
	raw, err := json.Marshal(supervisor.Exit{Cause: "exited", ExitCode: &code, FinishedAt: time.Now().UTC()})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "exit"), raw, 0o644); err != nil {
		t.Fatal(err)
	}

	stream := &fakeExecOutput{ctx: context.Background(), exited: make(chan struct{})}
	r := &Runtime{
		dataRoot: root,
		execs:    map[string]struct{}{},
		execStream: func(context.Context) (nodev1.Node_ExecOutputClient, error) {
			return stream, nil
		},
	}
	if err := (&containerdDriver{r: r}).startExec(context.Background(), sandboxID, execID, &nodev1.StartExec{
		SandboxId: sandboxID.String(), ExecId: execID.String(),
	}); err != nil {
		t.Fatalf("startExec replay: %v", err)
	}

	select {
	case <-stream.exited:
	case <-time.After(2 * time.Second):
		t.Fatal("the exit frame was not delivered")
	}
	frame := stream.batches[len(stream.batches)-1].Frames[0]
	if frame.Stream != "exit" || frame.Cause != "exited" || frame.GetExitCode() != code {
		t.Fatalf("exit frame = %+v", frame)
	}
	// The acknowledged record is deleted.
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("record was not removed after the exit was acknowledged")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestStartExecReplaysStartupDiagnostic(t *testing.T) {
	root := t.TempDir()
	sandboxID, execID := uuid.New(), uuid.New()
	dir := filepath.Join(sandboxRunPath(root, sandboxID), execID.String())
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := supervisor.WriteExit(dir, supervisor.Exit{Cause: "start_failed", Stage: "exec_start", Reason: "cwd_not_found", FinishedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	stream := &fakeExecOutput{ctx: t.Context(), exited: make(chan struct{})}
	r := newTestRuntime(root, stream)
	if err := (&containerdDriver{r: r}).startExec(t.Context(), sandboxID, execID, &nodev1.StartExec{SandboxId: sandboxID.String(), ExecId: execID.String()}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-stream.exited:
	case <-time.After(2 * time.Second):
		t.Fatal("no replayed exit")
	}
	frame := stream.batches[len(stream.batches)-1].Frames[0]
	if frame.Cause != "start_failed" || frame.Stage != "exec_start" || frame.Reason != "cwd_not_found" {
		t.Fatalf("replayed terminal result = %v, want start_failed / exec_start / cwd_not_found", frame)
	}
}

func TestPTYStartupResultOnlyExposesSafeEnums(t *testing.T) {
	r := newRuntime(ProviderContainerd, t.TempDir(), uuid.NewString())
	sandboxID, execID := uuid.New(), uuid.New()
	dir := filepath.Join(sandboxRunPath(r.dataRoot, sandboxID), execID.String())
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Sandbox processes can forge records, including arbitrary extra fields.
	raw := []byte(`{"cause":"/host/private/diagnostic-secret","stage":"/host/private/diagnostic-secret","reason":"diagnostic-secret","error":"diagnostic-secret"}`)
	if err := os.WriteFile(filepath.Join(dir, "exit"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(r.tunnelMux())
	defer srv.Close()
	config, err := websocket.NewConfig("ws"+strings.TrimPrefix(srv.URL, "http")+"/sandboxes/"+sandboxID.String()+"/execs/"+execID.String()+"/pty", srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	config.Protocol = []string{"sandbox.v1"}
	ws, err := websocket.DialConfig(config)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	if err := ws.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	var frame ptywire.Frame
	if err := ptywire.Codec.Receive(ws, &frame); err != nil {
		t.Fatal(err)
	}
	var result map[string]any
	if err := json.Unmarshal(frame.Data, &result); err != nil {
		t.Fatal(err)
	}
	if !frame.Text || result["cause"] != "start_failed" || result["stage"] != nil || result["reason"] != nil || result["error"] != nil || strings.Contains(string(frame.Data), "diagnostic-secret") || strings.Contains(string(frame.Data), "/host/private") {
		t.Fatalf("unsafe PTY result: %s", frame.Data)
	}
}

func newTestRuntime(root string, stream *fakeExecOutput) *Runtime {
	return &Runtime{
		dataRoot: root,
		execs:    map[string]struct{}{},
		execStream: func(context.Context) (nodev1.Node_ExecOutputClient, error) {
			return stream, nil
		},
	}
}

func writeFrame(t *testing.T, dir string, data []byte) {
	t.Helper()
	f, err := os.OpenFile(filepath.Join(dir, "output"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	header := make([]byte, supervisor.HeaderSize)
	header[0] = supervisor.FrameStdout
	binary.BigEndian.PutUint32(header[1:], uint32(len(data)))
	if _, err := f.Write(append(header, data...)); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

// TestReconcileRecordSynthesizesRuntimeLost is runtime.md §8: the Supervisor
// died while the Runtime lives, so no exit was written and its socket is gone.
// The Agent writes runtime_lost and delivers the frames it still holds.
func TestReconcileRecordSynthesizesRuntimeLost(t *testing.T) {
	root := t.TempDir()
	sandboxID, execID := uuid.New(), uuid.New()
	dir := filepath.Join(sandboxRunPath(root, sandboxID), execID.String())
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFrame(t, dir, []byte("partial"))

	stream := &fakeExecOutput{ctx: context.Background(), exited: make(chan struct{})}
	r := newTestRuntime(root, stream)
	r.reconcileRecord(context.Background(), sandboxID, execID, dir, true)

	select {
	case <-stream.exited:
	case <-time.After(5 * time.Second):
		t.Fatal("the synthesized exit was not delivered")
	}
	if frame := stream.batches[len(stream.batches)-1].Frames[0]; frame.Cause != "runtime_lost" {
		t.Fatalf("exit cause = %q, want runtime_lost", frame.Cause)
	}
	var delivered string
	for _, batch := range stream.batches {
		for _, frame := range batch.Frames {
			if frame.Stream == "stdout" {
				delivered += string(frame.Data)
			}
		}
	}
	if delivered != "partial" {
		t.Fatalf("delivered output = %q, want partial", delivered)
	}
}

// TestReconcileRecordLeavesLiveSupervisorAlone is the other §8 branch: a
// connectable ctl.sock means the Exec is still running.
func TestReconcileRecordLeavesLiveSupervisorAlone(t *testing.T) {
	// A unix socket path is capped at 108 bytes, and t.TempDir() names are long.
	root, err := os.MkdirTemp("", "rec-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	sandboxID, execID := uuid.New(), uuid.New()
	dir := filepath.Join(root, "run", "exec-1")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", filepath.Join(dir, "ctl.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	stream := &fakeExecOutput{ctx: context.Background(), exited: make(chan struct{})}
	r := newTestRuntime(root, stream)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.reconcileRecord(ctx, sandboxID, execID, dir, true)
	}()
	time.Sleep(300 * time.Millisecond)
	cancel()
	<-done
	if _, err := os.Stat(filepath.Join(dir, "exit")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a live Supervisor's Exec was ended (stat err = %v)", err)
	}
}

// TestReconcileRecordDoesNotSettleOnCancel guards the shutdown case: a
// canceled context is not evidence the Supervisor died, so nothing may be
// written into a live Exec's record.
func TestReconcileRecordDoesNotSettleOnCancel(t *testing.T) {
	root := t.TempDir()
	sandboxID, execID := uuid.New(), uuid.New()
	dir := filepath.Join(sandboxRunPath(root, sandboxID), execID.String())
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r := newTestRuntime(root, nil)
	r.reconcileRecord(ctx, sandboxID, execID, dir, true)
	if _, err := os.Stat(filepath.Join(dir, "exit")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a canceled connection ended the Exec (stat err = %v)", err)
	}
}

// TestFinalizeLostEndsUnfinishedExecs is the Runtime-gone row of §8.
func TestFinalizeLostEndsUnfinishedExecs(t *testing.T) {
	root := t.TempDir()
	sandboxID := uuid.New()
	runDir := sandboxRunPath(root, sandboxID)
	finished, unfinished := uuid.New(), uuid.New()
	for _, id := range []uuid.UUID{finished, unfinished} {
		if err := os.MkdirAll(filepath.Join(runDir, id.String()), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := supervisor.WriteExit(filepath.Join(runDir, finished.String()), supervisor.Exit{Cause: "exited"}); err != nil {
		t.Fatal(err)
	}

	r := newTestRuntime(root, nil)
	r.finalizeLost(sandboxID.String())

	var exit supervisor.Exit
	raw, err := os.ReadFile(filepath.Join(runDir, unfinished.String(), "exit"))
	if err != nil {
		t.Fatalf("unfinished Exec has no exit: %v", err)
	}
	if err := json.Unmarshal(raw, &exit); err != nil {
		t.Fatal(err)
	}
	if exit.Cause != "runtime_lost" {
		t.Fatalf("exit cause = %q, want runtime_lost", exit.Cause)
	}
	raw, err = os.ReadFile(filepath.Join(runDir, finished.String(), "exit"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &exit); err != nil {
		t.Fatal(err)
	}
	if exit.Cause != "exited" {
		t.Fatalf("an existing exit was overwritten: %+v", exit)
	}
}

// execEnv merges the platform's values last: PATH gets /.orrery/bin appended
// without hiding the image's commands, and the caller's Git config is left as
// given (node-protocol.md).
func TestExecEnv(t *testing.T) {
	caller := map[string]string{
		"PATH":               "/usr/local/bin:/usr/bin",
		"GIT_CONFIG_COUNT":   "1",
		"GIT_CONFIG_KEY_0":   "credential.https://example.com.helper",
		"GIT_CONFIG_VALUE_0": "!caller-helper",
		"KEEP":               "kept",
	}
	env := execEnv(caller, "/image/bin", binaryDir)

	if got := env["PATH"]; got != "/usr/local/bin:/usr/bin:/.orrery/bin" {
		t.Fatalf("PATH = %q, want the caller PATH plus /.orrery/bin", got)
	}
	if env["KEEP"] != "kept" {
		t.Fatalf("caller variable dropped: %v", env)
	}
	for _, key := range []string{"GIT_CONFIG_COUNT", "GIT_CONFIG_KEY_0", "GIT_CONFIG_VALUE_0"} {
		if env[key] != caller[key] {
			t.Errorf("%s = %q, want the caller's %q", key, env[key], caller[key])
		}
	}
	if len(env) != len(caller) {
		t.Errorf("execEnv added variables besides PATH: %v", env)
	}
	if caller["PATH"] != "/usr/local/bin:/usr/bin" {
		t.Fatalf("execEnv mutated the caller's map: %v", caller)
	}

	// Without a caller PATH the image's PATH is the base.
	if got := execEnv(map[string]string{}, "/image/bin", binaryDir)["PATH"]; got != "/image/bin:/.orrery/bin" {
		t.Fatalf("image PATH base = %q", got)
	}
	// No base at all still exposes the platform binaries.
	if got := execEnv(nil, "", binaryDir)["PATH"]; got != "/.orrery/bin" {
		t.Fatalf("empty PATH base = %q", got)
	}
}

// failingExecOutput breaks on its first batch after the opening ack, like a
// proxy that closes an idle stream.
type failingExecOutput struct{ fakeExecOutput }

func (f *failingExecOutput) Send(batch *nodev1.OutputBatch) error {
	if len(batch.Frames) > 0 {
		return errors.New("stream reset")
	}
	return nil
}

// TestStreamExecRetriesBrokenStream: a stream that breaks before the exit is
// acknowledged is reopened, so the finished record still reaches the Control
// Plane without waiting for an Agent reconnect.
func TestStreamExecRetriesBrokenStream(t *testing.T) {
	root := t.TempDir()
	sandboxID, execID := uuid.New(), uuid.New()
	dir := filepath.Join(sandboxRunPath(root, sandboxID), execID.String())
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFrame(t, dir, []byte("done"))
	raw, err := json.Marshal(supervisor.Exit{Cause: "exited", FinishedAt: time.Now().UTC()})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "exit"), raw, 0o644); err != nil {
		t.Fatal(err)
	}

	good := &fakeExecOutput{ctx: context.Background(), exited: make(chan struct{})}
	opened := 0
	r := newTestRuntime(root, good)
	r.execStream = func(context.Context) (nodev1.Node_ExecOutputClient, error) {
		opened++
		if opened == 1 {
			return &failingExecOutput{fakeExecOutput{ctx: context.Background()}}, nil
		}
		return good, nil
	}
	go r.streamExec(context.Background(), sandboxID, execID, dir)

	select {
	case <-good.exited:
	case <-time.After(5 * time.Second):
		t.Fatal("the exit was not delivered after the stream broke")
	}
	if opened != 2 {
		t.Fatalf("opened %d streams, want 2", opened)
	}
}

// The Supervisor writes the record's last frame before `exit`. A frame that
// lands after a pass reads the output empty must still be delivered, not
// dropped by the exit check (runtime.md §7).
func TestDeliverExecKeepsTheFrameWrittenBeforeExit(t *testing.T) {
	root := t.TempDir()
	sandboxID, execID := uuid.New(), uuid.New()
	dir := filepath.Join(sandboxRunPath(root, sandboxID), execID.String())
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// The output record exists but is empty, so the first pass reads none.
	if err := os.WriteFile(filepath.Join(dir, "output"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	exit, err := json.Marshal(supervisor.Exit{Cause: "exited", FinishedAt: time.Now().UTC()})
	if err != nil {
		t.Fatal(err)
	}
	header := make([]byte, supervisor.HeaderSize)
	header[0] = supervisor.FrameStdout
	binary.BigEndian.PutUint32(header[1:], uint32(len("last")))
	written := false
	afterBatches = func() {
		if written {
			return
		}
		written = true
		// The Supervisor writes the last frame, then `exit`.
		f, err := os.OpenFile(filepath.Join(dir, "output"), os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			t.Error(err)
			return
		}
		if _, err := f.Write(append(header, "last"...)); err != nil {
			t.Error(err)
		}
		f.Close() //nolint:errcheck // the exit record follows
		if err := os.WriteFile(filepath.Join(dir, "exit"), exit, 0o644); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(func() { afterBatches = func() {} })

	stream := &fakeExecOutput{ctx: context.Background(), exited: make(chan struct{})}
	r := newTestRuntime(root, stream)
	done := make(chan error, 1)
	go func() { done <- r.deliverExec(context.Background(), sandboxID, execID, dir) }()

	select {
	case <-stream.exited:
	case <-time.After(5 * time.Second):
		t.Fatal("the exit frame was not delivered")
	}
	if err := <-done; err != nil {
		t.Fatalf("deliverExec: %v", err)
	}
	var got string
	for _, b := range stream.batches {
		for _, f := range b.Frames {
			if f.Stream == "stdout" {
				got += string(f.Data)
			}
		}
	}
	if got != "last" {
		t.Fatalf("delivered stdout = %q, want %q", got, "last")
	}
}
