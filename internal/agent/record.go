package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"

	"github.com/zibyn/orrery/internal/supervisor"
)

// A Sandbox's run directory is mounted read-write at /.orrery/run, so
// everything below it is Sandbox-controlled. The Agent runs as root on the
// host and reaches it only through an os.Root on the run directory itself, so
// a planted symlink cannot lead it to a host path. dir below is one entry of
// the run directory: an Exec record or ports/.

// inRunDir opens dir's run directory as a root and names dir's file name
// relative to it.
func inRunDir(dir, name string) (*os.Root, string, error) {
	root, err := os.OpenRoot(filepath.Dir(dir))
	if err != nil {
		return nil, "", err
	}
	return root, filepath.Join(filepath.Base(dir), name), nil
}

// readRecord reads one of the small records (started, exit, oom_kill); the
// bound keeps a Sandbox-grown file from exhausting the Agent's memory.
func readRecord(dir, name string) ([]byte, error) {
	f, err := openRecord(dir, name)
	if err != nil {
		return nil, err
	}
	defer f.Close() //nolint:errcheck // read-only
	return io.ReadAll(io.LimitReader(f, 64<<10))
}

// openRecord opens a regular file of the record. O_NONBLOCK keeps a planted
// FIFO from blocking the open; it does nothing to a regular file.
func openRecord(dir, name string) (*os.File, error) {
	root, path, err := inRunDir(dir, name)
	if err != nil {
		return nil, err
	}
	defer root.Close() //nolint:errcheck // the file outlives the root
	f, err := root.OpenFile(path, os.O_RDONLY|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
		f.Close() //nolint:errcheck // rejected
		return nil, errors.New(path + " is not a regular file")
	}
	return f, nil
}

func recordExists(dir, name string) bool {
	root, path, err := inRunDir(dir, name)
	if err != nil {
		return false
	}
	defer root.Close() //nolint:errcheck // read-only
	_, err = root.Stat(path)
	return err == nil
}

// writeRecord replaces name atomically, the way the Supervisor writes.
func writeRecord(dir, name string, data []byte) error {
	root, path, err := inRunDir(dir, name)
	if err != nil {
		return err
	}
	defer root.Close() //nolint:errcheck // the rename is the commit
	if err := root.WriteFile(path+".tmp", data, 0o644); err != nil {
		return err
	}
	return root.Rename(path+".tmp", path)
}

// writeExitRecord is supervisor.WriteExit for the Agent, inside the run dir.
func writeExitRecord(dir string, exit supervisor.Exit) error {
	raw, err := json.Marshal(exit)
	if err != nil {
		return err
	}
	return writeRecord(dir, "exit", raw)
}

// dialRecordSocket connects to a socket the Supervisor made. The socket
// itself is opened without following a final symlink and checked to be a
// socket before the dial goes through its fd, which also keeps the path
// under sun_path's 108 bytes.
func dialRecordSocket(dir, name string) (net.Conn, error) {
	root, path, err := inRunDir(dir, name)
	if err != nil {
		return nil, err
	}
	defer root.Close() //nolint:errcheck // the connection outlives the root
	f, err := root.OpenFile(path, unix.O_PATH|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close() //nolint:errcheck // the connection outlives the fd
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if info.Mode().Type() != os.ModeSocket {
		return nil, errors.New(path + " is not a socket")
	}
	return net.Dial("unix", fmt.Sprintf("/proc/self/fd/%d", f.Fd()))
}
