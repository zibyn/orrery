package agent

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sys/unix"
)

// stageWorkers copy (and fdatasync) a running commit's changed files in
// parallel: one at a time is 4-7x slower on ext4 (runtime.md §16).
const stageWorkers = 8

// noReflinkCopyCap is defaults.md「无 reflink 时冻结下复制上限」: a periodic
// commit that would copy more under the freeze skips its round. A var so
// tests can lower it.
var noReflinkCopyCap int64 = 1 << 30

// freezeTimeout bounds the wait for cgroup.events to report the freeze,
// which takes about a millisecond. A task in an uninterruptible wait, such as
// a FUSE read of a Resource block that retries for seconds, never freezes;
// the rest of the Sandbox stays stopped until the thaw, and a runsc Sandbox
// held so for seconds loses its Runtime (runtime.md §16).
const freezeTimeout = 200 * time.Millisecond

// stagingPath is where a running commit copies the changed files under the
// freeze; it shares the upperdir's filesystem so reflink works (runtime.md
// §16).
func stagingPath(dataRoot string, id uuid.UUID) string {
	return filepath.Join(sandboxPath(dataRoot, id), "staging")
}

// freezeCgroup freezes a cgroup v2 directory and waits until the kernel
// reports it frozen (runtime.md §16); runc and runsc both put the whole
// Sandbox in it. The returned thaw must run whatever happens next.
func freezeCgroup(dir string) (thaw func() error, err error) {
	thaw = func() error { return thawCgroup(dir) }
	if err := os.WriteFile(filepath.Join(dir, "cgroup.freeze"), []byte("1"), 0o644); err != nil {
		return nil, fmt.Errorf("freeze %s: %w", dir, err)
	}
	for deadline := time.Now().Add(freezeTimeout); ; time.Sleep(100 * time.Microsecond) {
		events, err := os.ReadFile(filepath.Join(dir, "cgroup.events"))
		if err == nil && strings.Contains("\n"+string(events), "\nfrozen 1\n") {
			return thaw, nil
		}
		if err == nil && time.Now().After(deadline) {
			err = fmt.Errorf("not frozen after %s", freezeTimeout)
		}
		if err != nil {
			return nil, errors.Join(fmt.Errorf("freeze %s: %w", dir, err), thaw())
		}
	}
}

func thawCgroup(dir string) error {
	return os.WriteFile(filepath.Join(dir, "cgroup.freeze"), []byte("0"), 0o644)
}

// canReflink tries FICLONE of src into dir, the commit's first file: the
// filesystem (XFS with reflink=1, Btrfs) and staging on the same one decide.
func canReflink(src, dir string) bool {
	in, err := os.Open(src)
	if err != nil {
		return false
	}
	defer in.Close() //nolint:errcheck // read-only
	out, err := os.CreateTemp(dir, ".reflink-")
	if err != nil {
		return false
	}
	defer os.Remove(out.Name()) //nolint:errcheck // a probe
	defer out.Close()           //nolint:errcheck // a probe
	return unix.IoctlFileClone(int(out.Fd()), int(in.Fd())) == nil
}

// fdatasyncFiles writes back the files' dirty pages before the freeze: a
// reflink would otherwise write them back inside it.
func fdatasyncFiles(paths []string) error {
	return parallel(paths, func(path string) error {
		f, err := os.Open(path)
		if errors.Is(err, os.ErrNotExist) {
			return nil // deleted since the scan
		}
		if err != nil {
			return err
		}
		defer f.Close() //nolint:errcheck // read-only
		return unix.Fdatasync(int(f.Fd()))
	})
}

// stageFiles copies each rel from root to the same path under staging,
// cloning when reflink is set.
func stageFiles(root, staging string, rels []string, reflink bool) error {
	return parallel(rels, func(rel string) error {
		dst := filepath.Join(staging, rel)
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			return err
		}
		in, err := os.Open(filepath.Join(root, rel))
		if err != nil {
			return err
		}
		defer in.Close() //nolint:errcheck // read-only
		out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			return err
		}
		if !reflink || unix.IoctlFileClone(int(out.Fd()), int(in.Fd())) != nil {
			if _, err := io.Copy(out, in); err != nil {
				out.Close() //nolint:errcheck // report the copy error instead
				return err
			}
		}
		return out.Close()
	})
}

func parallel(items []string, fn func(string) error) error {
	var g errgroup.Group
	g.SetLimit(stageWorkers)
	for _, item := range items {
		g.Go(func() error { return fn(item) })
	}
	return g.Wait()
}
