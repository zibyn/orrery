package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/zibyn/orrery/internal/supervisor"
)

// forwardOnlyDriver starts no forwarder; the tests plant what it would make.
type forwardOnlyDriver struct{ runtimeDriver }

func (forwardOnlyDriver) startForward(context.Context, uuid.UUID, ...string) error { return nil }

// The run directory is writable from inside the Sandbox, and the Agent runs
// as root on the host: a symlink planted there must not lead any Agent access
// to a host path outside it.
func TestRunDirSymlinksStayInsideRunDir(t *testing.T) {
	// A unix socket path is capped at 108 bytes, and t.TempDir() names are long.
	root, err := os.MkdirTemp("", "rd-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	sandboxID := uuid.New()
	runDir := sandboxRunPath(root, sandboxID)
	outside := filepath.Join(root, "host")
	for _, dir := range []string{runDir, outside} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	hostSocket := filepath.Join(outside, "host.sock")
	listener, err := net.Listen("unix", hostSocket)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	plant := func(target, link string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
	}
	r := newTestRuntime(root, nil)
	r.provider = ProviderContainerd
	r.driver = forwardOnlyDriver{}
	short := func() context.Context {
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		t.Cleanup(cancel)
		return ctx
	}

	t.Run("port socket", func(t *testing.T) {
		plant(hostSocket, filepath.Join(runDir, "ports", "2375.sock"))
		if conn, err := r.dialSandboxPort(short(), sandboxID, 2375); err == nil {
			conn.Close()
			t.Fatal("dialed a host socket through ports/2375.sock")
		}
	})

	t.Run("ports directory", func(t *testing.T) {
		other := uuid.New()
		plant(outside, filepath.Join(sandboxRunPath(root, other), "ports"))
		_, _ = r.dialSandboxPort(short(), other, 2375)
		if info, _ := os.Stat(outside); info.Mode().Perm() != 0o755 {
			t.Fatalf("host directory mode = %v, want 0755", info.Mode().Perm())
		}
	})

	t.Run("ctl.sock", func(t *testing.T) {
		execID := uuid.New()
		dir := filepath.Join(runDir, execID.String())
		plant(hostSocket, filepath.Join(dir, "ctl.sock"))
		if r.supervisorSocketUp(dir, execID) {
			t.Fatal("dialed a host socket through ctl.sock")
		}
	})

	t.Run("exit read", func(t *testing.T) {
		hostExit := filepath.Join(outside, "exit")
		raw, _ := json.Marshal(supervisor.Exit{Cause: "exited"})
		if err := os.WriteFile(hostExit, raw, 0o644); err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(runDir, uuid.NewString())
		plant(hostExit, filepath.Join(dir, "exit"))
		if _, ok := readExit(dir); ok {
			t.Fatal("read a host file through exit")
		}
	})

	t.Run("record directory", func(t *testing.T) {
		dir := filepath.Join(runDir, uuid.NewString())
		plant(outside, dir)
		if _, ok := readExit(dir); ok {
			t.Fatal("read a host file through a symlinked record directory")
		}
	})

	t.Run("another Sandbox's record", func(t *testing.T) {
		// Any Sandbox can create run/<exec_id> for an Exec of another one.
		execID := uuid.New()
		listen := func(sandbox uuid.UUID) <-chan string {
			dir := filepath.Join(sandboxRunPath(root, sandbox), execID.String())
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			d, err := os.Open(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer d.Close()
			// Through the dir fd: the full path exceeds sun_path's 108 bytes.
			l, err := net.Listen("unix", fmt.Sprintf("/proc/self/fd/%d/ctl.sock", d.Fd()))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { l.Close() })
			got := make(chan string, 1)
			go func() {
				conn, err := l.Accept()
				if err != nil {
					return
				}
				defer conn.Close()
				buf := make([]byte, 64)
				n, _ := conn.Read(buf)
				got <- string(buf[:n])
			}()
			return got
		}
		planted := listen(uuid.New())
		own := listen(sandboxID)
		if err := r.cancelExec(short(), sandboxID, execID); err != nil {
			t.Fatal(err)
		}
		select {
		case line := <-own:
			if line != "cancel\n" {
				t.Fatalf("own Supervisor got %q, want cancel", line)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("the Exec's own Supervisor got no cancel")
		}
		select {
		case line := <-planted:
			t.Fatalf("another Sandbox's socket got %q", line)
		case <-time.After(100 * time.Millisecond):
		}
	})

	t.Run("exit write", func(t *testing.T) {
		victim := filepath.Join(outside, "victim")
		if err := os.WriteFile(victim, []byte("mine"), 0o644); err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(runDir, uuid.NewString())
		plant(victim, filepath.Join(dir, "exit.tmp"))
		r.writeRuntimeLost(sandboxID, dir)
		if got, _ := os.ReadFile(victim); string(got) != "mine" {
			t.Fatalf("host file = %q, want it untouched", got)
		}
	})
}
