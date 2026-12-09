package resourcefs

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

// A socket path that fits sun_path binds even though the temporary name it
// binds first lives in the same directory.
func TestListenUnixBindsAPathNearTheLimit(t *testing.T) {
	dir := t.TempDir()
	base := "rfs.sock"
	// 107 bytes: the most sun_path holds with its terminating NUL.
	pad := 107 - len(dir) - len("//") - len(base)
	if pad < 1 {
		t.Skipf("temp dir %s is too long", dir)
	}
	path := filepath.Join(dir, strings.Repeat("x", pad), base)
	l, err := listenUnix(path)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if len(path) != 107 {
		t.Fatalf("path is %d bytes", len(path))
	}
}

// SealVolume asks the daemon to report the seal's point in time and calls
// taken when it does, before the seal's answer.
func TestSealVolumeReportsTheSnapshot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "control.sock")
	l, err := listenUnix(path)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	release := make(chan struct{})
	go func() {
		conn, err := l.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		var req request
		if json.NewDecoder(conn).Decode(&req) != nil || !req.Taken {
			json.NewEncoder(conn).Encode(response{Error: "the snapshot was not asked for"}) //nolint:errcheck // test daemon
			return
		}
		json.NewEncoder(conn).Encode(response{Taken: true})             //nolint:errcheck // test daemon
		<-release                                                       // hashing
		json.NewEncoder(conn).Encode(response{Sealed: &Sealed{Seq: 7}}) //nolint:errcheck // test daemon
	}()
	taken := make(chan struct{})
	s, err := Client{Socket: path}.SealVolume(context.Background(), "v", func() { close(taken); close(release) })
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-taken:
	default:
		t.Fatal("taken was not called")
	}
	if s.Seq != 7 {
		t.Fatalf("sealed = %+v, want the final answer", s)
	}
}
