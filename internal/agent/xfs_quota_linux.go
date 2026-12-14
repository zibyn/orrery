package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"unsafe"

	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/defaults"
	"github.com/containerd/errdefs"
	"github.com/google/uuid"
	"github.com/moby/sys/mountinfo"
	"golang.org/x/sys/unix"
)

// Linux UAPI: linux/fs.h and linux/dqblk_xfs.h. quotactl_fd avoids resolving
// device names (and works when the daemon exports a bind-mounted storage root).
const (
	xfsMagic       = 0x58465342
	fsGetXattr     = 0x801c581f
	fsSetXattr     = 0x401c5820
	projectInherit = 0x200
	xgetQuota      = (0x5803 << 8) | 2
	xsetQuota      = (0x5804 << 8) | 2
)

type xfsAttributes struct {
	Flags, ExtSize, Nextents, Project, CowExtSize uint32
	Pad                                           [8]byte
}

type xfsDquot struct {
	Version, Flags                                   int8
	Mask                                             uint16
	ID                                               uint32
	Hard, Soft, InodeHard, InodeSoft, Blocks, Inodes uint64
	ITimer, BTimer                                   int32
	IWarns, BWarns                                   uint16
	TimerHigh                                        [4]byte
	RTHard, RTSoft, RTBlocks                         uint64
	RTTimer                                          int32
	RTWarns                                          uint16
	Pad3                                             int16
	Pad4                                             [8]byte
}

func quotaCall(path string, op uintptr, id uint32, dq *xfsDquot) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	_, _, errno := unix.Syscall6(unix.SYS_QUOTACTL_FD, f.Fd(), op, uintptr(id), uintptr(unsafe.Pointer(dq)), 0, 0)
	runtime.KeepAlive(dq)
	if errno != 0 {
		return errno
	}
	return nil
}

func readProject(path string, id uint32) (xfsDquot, error) {
	q := xfsDquot{Version: 1, Flags: 2, ID: id}
	err := quotaCall(path, xgetQuota, id, &q)
	return q, err
}

func setProjectLimit(path string, id uint32, limit int64) error {
	// XFS uses 512-byte units; round down, never grant bytes beyond the request.
	// A zero hard limit means unlimited, so sub-block finite requests fail closed.
	if limit < 512 {
		return errors.New("finite disk limit is below the XFS quota block size")
	}
	q := xfsDquot{Version: 1, Flags: 2, Mask: (1 << 3) | (1 << 2), ID: id, Hard: uint64(limit / 512)}
	if err := quotaCall(path, xsetQuota, id, &q); err != nil {
		return fmt.Errorf("set project hard limit: %w", err)
	}
	got, err := readProject(path, id)
	if err != nil {
		return err
	}
	if got.Hard != q.Hard || got.Soft != 0 {
		return errors.New("project hard limit readback mismatch")
	}
	return nil
}

func inodeProject(path string, set *uint32) (xfsAttributes, error) {
	var a xfsAttributes
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return a, err
	}
	defer unix.Close(fd)
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), fsGetXattr, uintptr(unsafe.Pointer(&a))); errno != 0 {
		return a, errno
	}
	if set != nil {
		var st unix.Stat_t
		if err := unix.Fstat(fd, &st); err != nil {
			return a, err
		}
		a.Project = *set
		if st.Mode&unix.S_IFMT == unix.S_IFDIR {
			a.Flags |= projectInherit
		}
		if _, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), fsSetXattr, uintptr(unsafe.Pointer(&a))); errno != 0 {
			return a, errno
		}
	}
	return a, nil
}

// xfsBoundary is the kernel and filesystem boundary project quotas run
// against. Tests replace it with a fake meter and device so the ledger can be
// exercised without a dedicated XFS filesystem; a real XFS run stays the
// hardware check.
type xfsBoundaryOps struct {
	device func(string) (uint64, error)
	read   func(string, uint32) (xfsDquot, error)
	set    func(string, uint32, int64) error
	root   func(uint64) (string, error)
	inode  func(string, *uint32) (xfsAttributes, error)
}

var xfsBoundary = xfsBoundaryOps{
	device: xfsDevice,
	read:   readProject,
	set:    setProjectLimit,
	root:   xfsRoot,
	inode:  inodeProject,
}

func xfsDevice(path string) (uint64, error) {
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil {
		return 0, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return 0, errors.New("quota root is not a directory")
	}
	var stat unix.Statfs_t
	if err := unix.Statfs(path, &stat); err != nil {
		return 0, err
	}
	if uint64(stat.Type) != xfsMagic {
		return 0, errors.New("quota root is not XFS")
	}
	return uint64(st.Dev), nil
}

// Identity is outside sandboxes/: DropSandboxDisk and failed creates must not
// free an ID while open/unlinked or cached inodes may still charge it.
// Released IDs are held until the kernel meter proves no block or inode still
// charges them; a Volume is reassigned to its new holder's project before the
// ledger names that holder, so a crash resumes rather than misattributes.
type projectIdentity struct {
	ID     uint32 `json:"id"`
	Limit  int64  `json:"limit"`
	Device uint64 `json:"device"`
}
type projectHandoff struct {
	From       string `json:"from"`
	To         string `json:"to"`
	OldProject uint32 `json:"old_project"`
	// Prior lists projects an abandoned earlier handoff may already have
	// charged, so a resumed transfer attributes them too.
	Prior []uint32 `json:"prior,omitempty"`
}
type projectLedger struct {
	Next      uint32                     `json:"next"`
	Sandboxes map[string]projectIdentity `json:"sandboxes"`
	Volumes   map[string]string          `json:"volumes"`
	Handoffs  map[string]projectHandoff  `json:"handoffs,omitempty"`
	Released  []uint32                   `json:"released,omitempty"`
}

func (r *Runtime) quotaLedger(update func(*projectLedger) error) error {
	dir := filepath.Join(r.dataRoot, "quota")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	lock, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX); err != nil {
		return err
	}
	defer unix.Flock(int(lock.Fd()), unix.LOCK_UN)
	ledger := projectLedger{Next: 1 << 24, Sandboxes: map[string]projectIdentity{}, Volumes: map[string]string{}, Handoffs: map[string]projectHandoff{}}
	path := filepath.Join(dir, "projects.json")
	data, err := os.ReadFile(path)
	if err == nil {
		if err := json.Unmarshal(data, &ledger); err != nil {
			return fmt.Errorf("unreadable project identities: %w", err)
		}
		if ledger.Next < 1<<24 || ledger.Sandboxes == nil || ledger.Volumes == nil {
			return errors.New("invalid project identities")
		}
		if ledger.Handoffs == nil {
			ledger.Handoffs = map[string]projectHandoff{}
		}
		seen := map[uint32]bool{}
		for sandbox, p := range ledger.Sandboxes {
			if _, err := uuid.Parse(sandbox); err != nil || p.ID < 1<<24 || p.ID >= ledger.Next || p.Limit < 512 || p.Device == 0 || seen[p.ID] {
				return errors.New("invalid or duplicate project identity")
			}
			seen[p.ID] = true
		}
		for _, id := range ledger.Released {
			if id < 1<<24 || id >= ledger.Next || seen[id] {
				return errors.New("invalid released project identity")
			}
			seen[id] = true
		}
		for volume, owner := range ledger.Volumes {
			if _, err := uuid.Parse(volume); err != nil {
				return errors.New("invalid project Volume identity")
			}
			if _, ok := ledger.Sandboxes[owner]; !ok {
				return errors.New("missing Volume project owner")
			}
		}
		for volume, h := range ledger.Handoffs {
			if _, err := uuid.Parse(volume); err != nil {
				return errors.New("invalid handoff Volume identity")
			}
			from, ok := ledger.Sandboxes[h.From]
			if _, err := uuid.Parse(h.From); err != nil || !ok {
				return errors.New("missing handoff source")
			}
			if _, err := uuid.Parse(h.To); err != nil || h.To == h.From {
				return errors.New("invalid handoff destination")
			}
			if _, ok := ledger.Sandboxes[h.To]; !ok || h.OldProject != from.ID {
				return errors.New("invalid handoff project")
			}
			prior := map[uint32]bool{}
			for _, id := range h.Prior {
				if id < 1<<24 || id >= ledger.Next || id == from.ID || prior[id] {
					return errors.New("invalid handoff source project")
				}
				prior[id] = true
			}
			if ledger.Volumes[volume] != h.From {
				return errors.New("handoff Volume owner mismatch")
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := update(&ledger); err != nil {
		return err
	}
	encoded, err := json.Marshal(ledger)
	if err != nil {
		return err
	}
	if bytes.Equal(data, encoded) {
		return nil
	}
	data = encoded
	temp, err := os.CreateTemp(dir, ".projects-")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	if _, err = temp.Write(data); err == nil {
		err = temp.Sync()
	}
	closeErr := temp.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err := os.Rename(temp.Name(), path); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	if err := d.Sync(); err != nil {
		return err
	}
	parent, err := os.Open(r.dataRoot)
	if err != nil {
		return err
	}
	defer parent.Close()
	return parent.Sync()
}

// xfsRoot is the filesystem root behind a device. Agents with different data
// roots (or different containerd daemons) can share XFS; O_EXCL reservations
// there make their project namespace common too. A bind-only view without the
// root is unsupported.
func xfsRoot(device uint64) (string, error) {
	mounts, err := mountinfo.GetMounts(nil)
	if err != nil {
		return "", err
	}
	for _, m := range mounts {
		if m.Root == "/" && uint32(m.Major) == unix.Major(device) && uint32(m.Minor) == unix.Minor(device) {
			return m.Mountpoint, nil
		}
	}
	return "", errors.New("XFS filesystem root is unavailable for durable project reservations")
}

// reservationOwnedBy reports whether this Agent's data root holds the
// filesystem-root reservation for a released project. A released ID is only
// taken back when its reservation still names us and the kernel meter shows no
// charged block or inode.
func reservationOwnedBy(dataRoot string, device uint64, project uint32) bool {
	root, err := xfsBoundary.root(device)
	if err != nil {
		return false
	}
	data, err := os.ReadFile(filepath.Join(root, ".orrery-project-ids", strconv.FormatUint(uint64(project), 10)))
	return err == nil && strings.HasSuffix(string(data), "\n"+dataRoot+"\n")
}

func (r *Runtime) reserveProjectID(id uuid.UUID, project uint32, device uint64) error {
	root, err := xfsBoundary.root(device)
	if err != nil {
		return err
	}
	dir := filepath.Join(root, ".orrery-project-ids")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(dir, strconv.FormatUint(uint64(project), 10)), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	// Never remove this reservation, including on an interrupted write.
	_, writeErr := fmt.Fprintf(f, "%s\n%s\n", id.String(), r.dataRoot)
	syncErr := f.Sync()
	closeErr := f.Close()
	if err := errors.Join(writeErr, syncErr, closeErr); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	if err := d.Sync(); err != nil {
		return err
	}
	parent, err := os.Open(root)
	if err != nil {
		return err
	}
	defer parent.Close()
	return parent.Sync()
}

func (r *Runtime) reserveProject(id uuid.UUID, limit int64, volumes []volumeMount) (projectIdentity, error) {
	var p projectIdentity
	if limit < 512 {
		return p, errors.New("finite disk limit is below the XFS quota block size")
	}
	device, err := xfsBoundary.device(r.dataRoot)
	if err != nil {
		return p, err
	}
	transfers := map[string]projectHandoff{}
	err = r.quotaLedger(func(l *projectLedger) error {
		for _, v := range volumes {
			if v.readOnly() {
				continue // a read-only Volume has no local write cache to charge
			}
			if _, err := uuid.Parse(v.ID); err != nil {
				return err
			}
		}
		var exists bool
		p, exists = l.Sandboxes[id.String()]
		if exists {
			if p.Limit != limit || p.Device != device || p.ID == 0 {
				return errors.New("persisted project does not match the immutable request")
			}
		} else {
			p, err = r.allocateProject(l, id, limit, device)
			if err != nil {
				return err
			}
		}
		// Record a handoff before touching any inode. Volumes keep naming the
		// old owner until every file has moved, so a crash resumes the same
		// transfer instead of charging the new holder for old blocks.
		for _, v := range volumes {
			if v.readOnly() {
				continue // a read-only Volume is never a project holder
			}
			owner := l.Volumes[v.ID]
			if owner == id.String() {
				continue
			}
			if owner == "" {
				// The first finite holder owns the Volume from now on; without
				// this an adopt or a retried Create cannot match its Volumes.
				l.Volumes[v.ID] = id.String()
				continue
			}
			old, ok := l.Sandboxes[owner]
			if !ok {
				return errors.New("missing Volume project owner")
			}
			if old.Device != device {
				return errors.New("Volume project is on another filesystem")
			}
			if h, ok := l.Handoffs[v.ID]; ok {
				if h.From != owner || h.To != id.String() || h.OldProject != old.ID {
					// An abandoned create left its handoff behind. The Control
					// Plane only lets one holder exist, so supersede it and keep
					// every project it may have partially moved files into.
					prior := append([]uint32(nil), h.Prior...)
					prior = append(prior, h.OldProject)
					if previous, ok := l.Sandboxes[h.To]; ok {
						prior = append(prior, previous.ID)
					}
					l.Handoffs[v.ID] = projectHandoff{From: owner, To: id.String(), OldProject: old.ID, Prior: compactProjects(prior, old.ID)}
				}
			} else {
				l.Handoffs[v.ID] = projectHandoff{From: owner, To: id.String(), OldProject: old.ID}
			}
		}
		// A retried Create also resumes handoffs an earlier attempt recorded.
		for volume, h := range l.Handoffs {
			if h.To == id.String() {
				transfers[volume] = h
			}
		}
		return nil
	})
	if err != nil {
		return p, err
	}
	// The reservation is fsynced before any quota or inode mutation. On
	// failure it remains reserved; rollback must never clear a live charge.
	if err := xfsBoundary.set(r.dataRoot, p.ID, limit); err != nil {
		return p, err
	}
	for volume, h := range transfers {
		data := filepath.Join(r.dataRoot, "volumes", volume, "data")
		if _, err := os.Lstat(data); errors.Is(err, os.ErrNotExist) {
			continue // no local write cache: nothing to reassign
		} else if err != nil {
			return p, err
		}
		sources := append([]uint32{h.OldProject}, h.Prior...)
		if err := reassignProject(r.dataRoot, data, p, sources); err != nil {
			return p, err
		}
	}
	if len(transfers) > 0 {
		err = r.quotaLedger(func(l *projectLedger) error {
			for volume, h := range transfers {
				current, ok := l.Handoffs[volume]
				if !ok || current.From != h.From || current.To != h.To || current.OldProject != h.OldProject || !equalProjects(current.Prior, h.Prior) {
					continue // completed or superseded by another attempt
				}
				l.Volumes[volume] = id.String()
				delete(l.Handoffs, volume)
			}
			return nil
		})
		if err != nil {
			return p, err
		}
	}
	return p, nil
}

// allocateProject picks a project ID for a new Sandbox. Released IDs are
// reused only after the kernel meter proves no block or inode still charges
// them and the filesystem-root reservation still names this Agent.
func (r *Runtime) allocateProject(l *projectLedger, id uuid.UUID, limit int64, device uint64) (projectIdentity, error) {
	for i := 0; i < len(l.Released); {
		candidate := l.Released[i]
		q, err := xfsBoundary.read(r.dataRoot, candidate)
		reusable := err == nil && q.Blocks == 0 && q.Inodes == 0 && q.RTBlocks == 0 &&
			reservationOwnedBy(r.dataRoot, device, candidate)
		if reusable {
			p := projectIdentity{ID: candidate, Limit: limit, Device: device}
			l.Sandboxes[id.String()] = p
			l.Released = append(l.Released[:i], l.Released[i+1:]...)
			return p, nil
		}
		// A charged or foreign project is never handed to another Sandbox. Drop
		// it from the pool (its reservation stays) and try the next one.
		l.Released = append(l.Released[:i], l.Released[i+1:]...)
	}
	for {
		if l.Next == 0 || l.Next >= 1<<31 {
			return projectIdentity{}, errors.New("project ID space exhausted")
		}
		candidate := l.Next
		l.Next++
		q, err := xfsBoundary.read(r.dataRoot, candidate)
		if err != nil && !errors.Is(err, unix.ENOENT) {
			return projectIdentity{}, err
		}
		// Even empty associated inodes prohibit reuse. Existing limits also
		// reserve a project belonging to something outside this Agent.
		if q.Inodes != 0 || q.Blocks != 0 || q.RTBlocks != 0 || q.Hard != 0 || q.Soft != 0 || q.InodeHard != 0 || q.InodeSoft != 0 || q.RTHard != 0 || q.RTSoft != 0 {
			continue
		}
		if err := r.reserveProjectID(id, candidate, device); err != nil {
			if errors.Is(err, os.ErrExist) {
				continue
			}
			return projectIdentity{}, err
		}
		p := projectIdentity{ID: candidate, Limit: limit, Device: device}
		l.Sandboxes[id.String()] = p
		return p, nil
	}
}

// releaseProject retires a Sandbox's project once its disk is gone. It keeps
// the identity while any block or inode may still charge the project, any
// Volume still names the Sandbox, or a handoff still involves it.
func (r *Runtime) releaseProject(id uuid.UUID) error {
	err := r.quotaLedger(func(l *projectLedger) error {
		p, ok := l.Sandboxes[id.String()]
		if !ok {
			return nil
		}
		// A handoff still names this Sandbox as the Volume's owner, so the
		// mapping must stay until the transfer completes or the ledger no
		// longer loads at all.
		for _, h := range l.Handoffs {
			if h.From == id.String() || h.To == id.String() {
				return nil
			}
		}
		for volume, owner := range l.Volumes {
			if owner != id.String() {
				continue
			}
			// Unmount, commit and delete all remove the local write cache. Once
			// it is gone the mapping no longer protects anything, so drop it;
			// while it remains the project stays.
			_, err := os.Lstat(filepath.Join(r.dataRoot, "volumes", volume, "data"))
			switch {
			case err == nil:
				return nil
			case errors.Is(err, os.ErrNotExist):
				delete(l.Volumes, volume)
			default:
				slog.Warn("keep a Volume project mapping: its data is unreadable", "sandbox_id", id, "volume_id", volume, "error", err)
				return nil
			}
		}
		device, err := xfsBoundary.device(r.dataRoot)
		if err != nil || device != p.Device {
			slog.Warn("keep a project reservation: its filesystem is unavailable", "sandbox_id", id, "error", err)
			return nil
		}
		q, err := xfsBoundary.read(r.dataRoot, p.ID)
		if err != nil {
			slog.Warn("keep a project reservation: its meter is unreadable", "sandbox_id", id, "error", err)
			return nil
		}
		if q.Blocks != 0 || q.Inodes != 0 || q.RTBlocks != 0 {
			return nil
		}
		delete(l.Sandboxes, id.String())
		l.Released = append(l.Released, p.ID)
		return nil
	})
	return err
}

// reassignProject moves a Volume's local write cache from an old project to
// its new holder. It fails closed on an inode it cannot attribute and before
// changing anything when the existing charged data exceeds the new limit; it
// never truncates or discards content. A retried transfer accepts inodes that
// already reached the new project.
func reassignProject(root, path string, p projectIdentity, sources []uint32) error {
	q, err := xfsBoundary.read(root, p.ID)
	if err != nil {
		return err
	}
	allowed := map[uint32]bool{p.ID: true}
	for _, id := range sources {
		allowed[id] = true
	}
	total := q.Blocks * 512
	seen := map[uint64]bool{}
	err = filepath.WalkDir(path, func(full string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		var st unix.Stat_t
		if err := unix.Lstat(full, &st); err != nil {
			return err
		}
		if uint64(st.Dev) != p.Device {
			return errors.New("Volume data is on a foreign filesystem")
		}
		if !e.IsDir() && !e.Type().IsRegular() {
			return errors.New("Volume data contains an unattributable inode")
		}
		a, err := xfsBoundary.inode(full, nil)
		if err != nil {
			return err
		}
		if allowed[a.Project] {
			if a.Project != p.ID && e.Type().IsRegular() && !seen[st.Ino] {
				seen[st.Ino] = true
				total += uint64(st.Blocks) * 512
			}
		} else {
			// An empty directory carries no charge yet; anything else with an
			// unknown project is left untouched and the transfer fails.
			if full == path && a.Project == 0 {
				entries, err := os.ReadDir(full)
				if err != nil {
					return err
				}
				if len(entries) != 0 {
					return errors.New("Volume data has uncertain project ownership")
				}
				return nil
			}
			return errors.New("Volume data has uncertain project ownership")
		}
		return nil
	})
	if err != nil {
		return err
	}
	if total > uint64(p.Limit) {
		return errors.New("existing Volume data exceeds the new disk limit")
	}
	return filepath.WalkDir(path, func(full string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !e.IsDir() && !e.Type().IsRegular() {
			return nil
		}
		_, err = xfsBoundary.inode(full, &p.ID)
		return err
	})
}

func equalProjects(a, b []uint32) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// compactProjects removes duplicates and the new project's own ID.
func compactProjects(ids []uint32, keep uint32) []uint32 {
	seen := map[uint32]bool{keep: true}
	out := make([]uint32, 0, len(ids))
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

// bindProject only initializes an empty, unassociated directory. Nonempty
// content is accepted only when every observable inode already belongs to the
// persisted project. In particular we never recursively steal existing data.
func bindProject(path string, p projectIdentity) error {
	device, err := xfsBoundary.device(path)
	if err != nil {
		return err
	}
	if device != p.Device {
		return errors.New("upperdir and Volume data must share the project filesystem")
	}
	a, err := xfsBoundary.inode(path, nil)
	if err != nil {
		return err
	}
	if a.Project != p.ID || a.Flags&projectInherit == 0 {
		entries, err := os.ReadDir(path)
		if err != nil {
			return err
		}
		if len(entries) != 0 || a.Project != 0 && a.Project != p.ID {
			return errors.New("existing content has uncertain project ownership")
		}
		if _, err := xfsBoundary.inode(path, &p.ID); err != nil {
			return err
		}
	}
	return verifyProjectTree(path, p)
}

func verifyProjectTree(path string, p projectIdentity) error {
	return filepath.WalkDir(path, func(path string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		// Use Lstat rather than following an inode supplied by the Sandbox.
		var s unix.Stat_t
		if err := unix.Lstat(path, &s); err != nil {
			return err
		}
		if uint64(s.Dev) != p.Device {
			return errors.New("project tree contains a foreign filesystem")
		}
		if !e.IsDir() && !e.Type().IsRegular() {
			// A symlink, FIFO, socket or overlay whiteout cannot be opened
			// without following it, so its project attribute cannot be read.
			// It was created under a directory that inherits p and stores no
			// data blocks, so the charge stays with p by inheritance. A shared
			// regular inode is charged once, to the project that owns it.
			return nil
		}
		a, err := xfsBoundary.inode(path, nil)
		if err != nil {
			return err
		}
		if a.Project != p.ID || e.IsDir() && a.Flags&projectInherit == 0 {
			return errors.New("project inheritance or existing inode ownership mismatch")
		}
		return nil
	})
}

func (r *Runtime) projectFor(id uuid.UUID) (projectIdentity, bool, error) {
	var p projectIdentity
	var ok bool
	err := r.quotaLedger(func(l *projectLedger) error { p, ok = l.Sandboxes[id.String()]; return nil })
	return p, ok, err
}

// ProjectUsage returns allocated bytes for this Sandbox's persisted project,
// not an Allocation or a logical file-size sum. Callers must enforce ownership.
func (r *Runtime) ProjectUsage(id uuid.UUID) (uint64, error) {
	if _, err := os.Stat(filepath.Join(r.dataRoot, "quota", "projects.json")); errors.Is(err, os.ErrNotExist) {
		return 0, errors.New("Sandbox has no finite project")
	} else if err != nil {
		return 0, err
	}
	p, ok, err := r.projectFor(id)
	if err != nil {
		return 0, err
	}
	if !ok {
		return 0, errors.New("Sandbox has no finite project")
	}
	device, err := xfsBoundary.device(r.dataRoot)
	if err != nil {
		return 0, err
	}
	if device != p.Device {
		return 0, errors.New("project filesystem changed")
	}
	q, err := xfsBoundary.read(r.dataRoot, p.ID)
	if err != nil {
		return 0, err
	}
	return q.Blocks * 512, nil
}

func snapshotProjectPaths(mountsOptions [][]string, upper string) []string {
	paths := []string{upper}
	for _, options := range mountsOptions {
		for _, option := range options {
			if work, ok := strings.CutPrefix(option, "workdir="); ok {
				paths = append(paths, work)
			}
		}
	}
	return paths
}

// probeDiskQuota performs bounded real allocations, requiring EDQUOT rather
// than ENOSPC or a mount option. This never enables quotas or changes mounts.
func (r *Runtime) probeDiskQuota(snapshotRoot string) bool {
	device, err := xfsBoundary.device(snapshotRoot)
	if err != nil {
		return false
	}
	_, free, _, err := r.diskUsage(r.dataRoot)
	if err != nil || free < 16<<20 {
		return false
	}
	agentDevice, err := xfsBoundary.device(r.dataRoot)
	if err != nil || agentDevice != device {
		return false
	}
	dir, err := os.MkdirTemp(r.dataRoot, "quota-probe-")
	if err != nil {
		return false
	}
	id := uuid.New()
	reserved := false
	defer func() {
		// The directory (and the inode charged to the probe project) must be
		// gone before the ID can be released; the probe is not a Sandbox.
		if err := os.RemoveAll(dir); err != nil {
			slog.Warn("remove the quota probe directory", "path", dir, "error", err)
		}
		if reserved {
			if err := r.releaseProject(id); err != nil {
				slog.Warn("release the quota probe project", "error", err)
			}
		}
	}()
	p, err := r.reserveProject(id, 1<<20, nil)
	// reserveProject can persist the identity and still fail (a limit write or
	// transfer error), so release whenever a project was allocated.
	reserved = p.ID != 0
	if err != nil {
		return false
	}
	if err := bindProject(dir, p); err != nil {
		return false
	}
	file, err := os.Create(filepath.Join(dir, "probe"))
	if err != nil {
		return false
	}
	defer file.Close()
	// Two bounded fallocate calls cannot fill the filesystem: at most 64 KiB
	// succeeds, and the second must exceed the one-MiB project hard ceiling.
	if err := unix.Fallocate(int(file.Fd()), 0, 0, 64<<10); err != nil {
		return false
	}
	if err := unix.Fallocate(int(file.Fd()), 0, 64<<10, 2<<20); !errors.Is(err, unix.EDQUOT) {
		return false
	}
	q, err := xfsBoundary.read(r.dataRoot, p.ID)
	return err == nil && q.Blocks > 0 && q.Blocks*512 <= 1<<20
}

// labelDisk persists the contract on the container too: losing the Agent's
// ledger cannot silently turn a finite live container into an unlimited one.
const labelDisk = "orrery.disk"

func diskLabel(limit int64) string { return strconv.FormatInt(limit, 10) }

func (d *containerdDriver) quotaSupported(ctx context.Context) bool {
	for _, path := range d.storagePaths(ctx) {
		if path.area == "containerd" && path.path != "" {
			return d.r.probeDiskQuota(path.path)
		}
	}
	return false
}

func (r *Runtime) prepareSandboxQuota(ctx context.Context, id uuid.UUID, cmd *createSandboxSpec) error {
	if cmd.disk < 0 {
		return errors.New("negative disk limit")
	}
	if cmd.disk == 0 {
		if _, err := os.Stat(filepath.Join(r.dataRoot, "quota", "projects.json")); errors.Is(err, os.ErrNotExist) {
			return nil
		} else if err != nil {
			return err
		}
		return r.quotaLedger(func(l *projectLedger) error {
			if _, ok := l.Sandboxes[id.String()]; ok {
				return errors.New("cannot disable a persisted finite disk limit")
			}
			for _, v := range cmd.volumes {
				if l.Volumes[v.ID] != "" {
					return errors.New("an unlimited Sandbox cannot take a Volume charged to a finite project")
				}
			}
			return nil
		})
	}
	d, ok := r.driver.(*containerdDriver)
	if !ok {
		return errors.New("disk hard quota enforcement is unavailable")
	}
	if !d.quotaSupported(ctx) {
		var stopErr error
		if c, err := d.client.LoadContainer(ctx, containerName(id)); err == nil {
			if labels, err := c.Labels(ctx); err == nil && containerOwnedBy(labels, r.nodeID) {
				stopErr = d.stopSandbox(context.WithoutCancel(ctx), id)
			}
		}
		return errors.Join(errors.New("disk hard quota enforcement is unavailable"), stopErr)
	}
	// A running task may only be adopted with a matching durable contract. Never
	// initialize or relabel its storage while an unverified process can write.
	if c, err := d.client.LoadContainer(ctx, containerName(id)); err == nil {
		running, err := taskRunning(ctx, c)
		if err != nil {
			return err
		}
		if running {
			labels, err := c.Labels(ctx)
			if err == nil && createAdopts(labels, r.nodeID, cmd.generation) && labels[labelDisk] == diskLabel(cmd.disk) {
				err = d.verifyContainerProject(ctx, id, c, labels)
			} else {
				err = errors.New("cannot adopt a live Runtime with an uncertain disk contract")
			}
			if err != nil {
				stopErr := d.stopSandbox(context.WithoutCancel(ctx), id)
				return errors.Join(err, stopErr)
			}
		}
	} else if !errdefs.IsNotFound(err) {
		return err
	}
	p, err := r.reserveProject(id, cmd.disk, cmd.volumes)
	if err != nil {
		return err
	}
	for _, v := range cmd.volumes {
		if v.readOnly() {
			continue // a read-only Volume has no writable data directory
		}
		data := filepath.Join(r.dataRoot, "volumes", v.ID, "data")
		// A mounted Volume may hold open files that a directory walk cannot see.
		// Only the already-verified persisted project can be replayed live.
		mounted, err := mountinfo.Mounted(volumeDaemonPath(r.dataRoot, v.ID))
		if errors.Is(err, os.ErrNotExist) {
			err = nil
		} // a newly attached Volume has no mnt/ yet
		if err != nil {
			return err
		}
		if mounted {
			if err := verifyProjectTree(data, p); err != nil {
				return err
			}
		} else {
			if err := os.MkdirAll(data, 0700); err != nil {
				return err
			}
			if err := bindProject(data, p); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *Runtime) verifyVolumeProjects(id uuid.UUID, volumes []volumeMount) error {
	p, ok, err := r.projectFor(id)
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("missing finite Sandbox project")
	}
	for _, v := range volumes {
		if v.readOnly() {
			continue // a read-only Volume has no writable data directory
		}
		if err := verifyProjectTree(filepath.Join(r.dataRoot, "volumes", v.ID, "data"), p); err != nil {
			return err
		}
	}
	return nil
}

func (d *containerdDriver) initializeSnapshotProject(ctx context.Context, id uuid.UUID, name string) error {
	if _, err := os.Stat(filepath.Join(d.r.dataRoot, "quota", "projects.json")); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	_, ok, err := d.r.projectFor(id)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}
	return d.snapshotProject(ctx, id, name, true)
}

func (d *containerdDriver) snapshotProject(ctx context.Context, id uuid.UUID, name string, initialize bool) error {
	p, ok, err := d.r.projectFor(id)
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("missing finite Sandbox project")
	}
	mounts, err := d.client.SnapshotService(defaults.DefaultSnapshotter).Mounts(ctx, name)
	if err != nil {
		return err
	}
	upper := upperDir(mounts)
	if upper == "" {
		return errors.New("snapshot has no quota-compatible upperdir")
	}
	var options [][]string
	for _, m := range mounts {
		options = append(options, m.Options)
	}
	for _, path := range snapshotProjectPaths(options, upper) {
		if initialize {
			err = bindProject(path, p)
		} else {
			err = verifyProjectTree(path, p)
		}
		if err != nil {
			return err
		}
	}
	q, err := xfsBoundary.read(d.r.dataRoot, p.ID)
	if err != nil {
		return err
	}
	// Adoption and restore re-establish the persisted ceiling before the
	// Runtime is reported ready; a lost kernel limit is restored, not assumed.
	if q.Hard != uint64(p.Limit/512) || q.Soft != 0 {
		if err := xfsBoundary.set(d.r.dataRoot, p.ID, p.Limit); err != nil {
			return err
		}
		if q, err = xfsBoundary.read(d.r.dataRoot, p.ID); err != nil {
			return err
		}
	}
	if q.Hard != uint64(p.Limit/512) || q.Soft != 0 {
		return errors.New("persisted project hard limit no longer enforced")
	}
	return nil
}

func (d *containerdDriver) verifyContainerProject(ctx context.Context, id uuid.UUID, c containerd.Container, labels map[string]string) error {
	if labels[labelDisk] == "" || labels[labelDisk] == "0" {
		if _, err := os.Stat(filepath.Join(d.r.dataRoot, "quota", "projects.json")); errors.Is(err, os.ErrNotExist) {
			return nil
		} else if err != nil {
			return err
		}
	}
	p, exists, err := d.r.projectFor(id)
	if err != nil {
		return err
	}
	limit := labels[labelDisk]
	if limit == "" || limit == "0" {
		if exists {
			return errors.New("finite project lost its container contract")
		}
		return nil // legacy unlimited container
	}
	if !exists || limit != diskLabel(p.Limit) {
		return errors.New("finite container lost its persisted project identity")
	}
	if err := d.snapshotProject(ctx, id, c.ID(), false); err != nil {
		return err
	}
	volumes := readVolumeRecord(d.r.dataRoot, id)
	// Validate the durable Volume ownership independently of a potentially lost
	// volumes.json. Every claimed Volume must still be listed on the container.
	spec, err := c.Spec(ctx)
	if err != nil {
		return err
	}
	return d.r.quotaLedger(func(l *projectLedger) error {
		for volume, owner := range l.Volumes {
			if owner != id.String() {
				continue
			}
			found := false
			for _, v := range volumes {
				if v.ID == volume {
					found = true
				}
			}
			if !found {
				return errors.New("finite container lost its Volume record")
			}
		}
		for _, v := range volumes {
			if v.readOnly() {
				continue // a read-only Volume has no writable project or bind mount
			}
			if l.Volumes[v.ID] != id.String() {
				return errors.New("Volume project owner mismatch")
			}
			found := false
			for _, m := range spec.Mounts {
				if m.Source == volumeDaemonPath(d.r.dataRoot, v.ID) && m.Destination == v.Path {
					found = true
				}
			}
			if !found {
				return errors.New("finite Volume bind mount mismatch")
			}
			if err := verifyProjectTree(filepath.Join(d.r.dataRoot, "volumes", v.ID, "data"), p); err != nil {
				return err
			}
		}
		return nil
	})
}
