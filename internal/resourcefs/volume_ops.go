package resourcefs

import (
	"errors"
	"maps"
	"math"
	"os"
	"slices"
	"sort"
	"strings"
	"syscall"
	"unicode/utf8"

	"github.com/hanwen/go-fuse/v2/fuse"
	"golang.org/x/sys/unix"

	"github.com/zibyn/orrery/internal/generation"
	"github.com/zibyn/orrery/internal/manifest"
)

// The FUSE operations of a Volume mount. The POSIX scope (runtime.md §17):
// create, write, truncate, O_APPEND and shared mmap writes (both through the
// kernel's write path), fallocate (default, KEEP_SIZE, PUNCH_HOLE,
// ZERO_RANGE), rename including over an existing name, RENAME_NOREPLACE and
// RENAME_EXCHANGE, hard links, symlinks, O_TMPFILE and linkat, unlink of an
// open file, copy_file_range, SEEK_DATA and SEEK_HOLE, mode, owner, mtime
// and xattrs. Permission checks are the kernel's (default_permissions).
// flock and fcntl locks are the kernel's, local to the Node. Device nodes,
// RENAME_WHITEOUT, COLLAPSE_RANGE and INSERT_RANGE are refused; FIFOs are
// committed, sockets work but are not.

const (
	renameNoReplace = 1 // RENAME_NOREPLACE
	xattrCreate     = 1 // XATTR_CREATE
	xattrReplace    = 2 // XATTR_REPLACE
)

func volumeMountOptions(volume string) *fuse.MountOptions {
	return &fuse.MountOptions{
		AllowOther: true, DirectMount: true,
		FsName: "orrery-volume-" + volume[:8], Name: "orrery-resourcefs",
		Options:            []string{"default_permissions"},
		DisableReadDirPlus: true,
		MaxBackground:      64, MaxWrite: 1 << 20, MaxReadAhead: 1 << 20,
	}
}

func errno(e syscall.Errno) fuse.Status { return fuse.Status(e) }

func typeBits(t string) uint32 {
	switch t {
	case manifest.TypeDir:
		return syscall.S_IFDIR
	case manifest.TypeSymlink:
		return syscall.S_IFLNK
	case generation.TypeFIFO:
		return syscall.S_IFIFO
	case typeSocket:
		return syscall.S_IFSOCK
	}
	return syscall.S_IFREG
}

func (f *volumeFS) fill(ino uint64, n *vnode, a *fuse.Attr) {
	a.Ino, a.Mode, a.Nlink = ino, typeBits(n.Type)|n.Mode, n.Nlink
	a.Uid, a.Gid = n.UID, n.GID
	a.Size = uint64(n.Size)
	if n.Type == manifest.TypeSymlink {
		a.Size = uint64(len(n.Target))
	}
	a.Blocks, a.Blksize = (a.Size+511)/512, 4096
	a.Mtime, a.Mtimensec = uint64(n.Mtime/1e9), uint32(n.Mtime%1e9)
	a.Atime, a.Atimensec = a.Mtime, a.Mtimensec
	a.Ctime, a.Ctimensec = uint64(n.Ctime/1e9), uint32(n.Ctime%1e9)
}

func (f *volumeFS) entry(ino uint64, out *fuse.EntryOut) {
	n := f.st.Nodes[ino]
	n.Lookups++
	out.NodeId, out.Generation = ino, 1
	out.SetEntryTimeout(volumeTTL)
	out.SetAttrTimeout(volumeTTL)
	f.fill(ino, n, &out.Attr)
}

// dir returns a directory inode under f.treeMu.
func (f *volumeFS) dirNode(ino uint64) (*vnode, fuse.Status) {
	n, ok := f.st.Nodes[ino]
	switch {
	case !ok:
		return nil, fuse.ENOENT
	case !n.isDir():
		return nil, fuse.ENOTDIR
	}
	return n, fuse.OK
}

// nameMax is NAME_MAX: a longer name is ENAMETOOLONG, looked up or made.
const nameMax = 255

// validName rejects a name that is not one component of a valid UTF-8 path.
// The metadata log, the handover state and the Generation manifest are JSON,
// which silently replaces invalid bytes with U+FFFD: two such names would
// collide and the Volume's commit would be refused forever (runtime.md §17).
func validName(name string) fuse.Status {
	if name == "" || name == "." || name == ".." || strings.ContainsRune(name, '/') || !utf8.ValidString(name) {
		return fuse.EINVAL
	}
	if len(name) > nameMax {
		return errno(syscall.ENAMETOOLONG)
	}
	return fuse.OK
}

// validXattrName rejects a name the metadata log and manifest cannot hold
// verbatim, for the same reason as validName.
func validXattrName(name string) bool {
	return name != "" && utf8.ValidString(name)
}

func (f *volumeFS) Lookup(_ <-chan struct{}, h *fuse.InHeader, name string, out *fuse.EntryOut) fuse.Status {
	defer f.localBlocks(&out.Attr) // after the tree lock is released
	f.treeMu.Lock()
	defer f.treeMu.Unlock()
	parent, st := f.dirNode(h.NodeId)
	if !st.Ok() {
		return st
	}
	if len(name) > nameMax {
		return errno(syscall.ENAMETOOLONG)
	}
	d, ok := parent.index()[name]
	if !ok {
		return fuse.ENOENT
	}
	f.entry(d.Ino, out)
	return fuse.OK
}

func (f *volumeFS) Forget(ino, nlookup uint64) {
	f.treeMu.Lock()
	defer f.unlockTree()
	n, ok := f.st.Nodes[ino]
	if !ok {
		return
	}
	n.Lookups -= min(n.Lookups, nlookup)
	f.maybeFree(ino, n)
}

// maybeFree drops an inode no name and no kernel reference keeps; its
// write-cache file goes once a flush makes the freeing durable (unlockTree).
func (f *volumeFS) maybeFree(ino uint64, n *vnode) {
	if ino != rootID && n.Nlink == 0 && n.Lookups == 0 {
		delete(f.st.Nodes, ino)
		if f.freed == nil {
			f.freed = map[uint64]*vnode{}
		}
		f.freed[ino] = n
	}
}

// unlockTree hands the inodes freed under the tree lock, their records
// logged, to the next flush, which removes their write-cache files: until
// then a crash may replay them named, with that file as their content.
func (f *volumeFS) unlockTree() {
	if len(f.freed) > 0 {
		f.wal.mu.Lock()
		if f.wal.freed == nil {
			f.wal.freed = map[uint64]*vnode{}
		}
		maps.Copy(f.wal.freed, f.freed)
		f.wal.mu.Unlock()
		f.freed = nil
	}
	f.treeMu.Unlock()
}

// dropFreed removes the write-cache files of freed inodes, each once its
// content IO is done and a seal that froze it has hashed it.
func (f *volumeFS) dropFreed(freed map[uint64]*vnode) {
	for ino, n := range freed {
		f.treeMu.Lock()
		frozen := n.frozen
		f.treeMu.Unlock()
		if frozen != nil {
			// shortcut: the flush dropping n answers only once n is hashed,
			// seconds for a large file; drop the file in the background if
			// that stall shows up.
			f.hash(frozen) //nolint:errcheck // its seal reports it
		}
		n.mu.Lock()
		f.dropLocal(ino, n)
		n.mu.Unlock()
	}
}

// noCopy tells lockContent to leave committed content where it is.
const noCopy = -1

// lockContent takes a file's content lock without the tree lock held:
// shared for IO, exclusive for a change of its extent. Local content comes
// with n.file open; keep other than noCopy first copies committed content
// up, keeping keep bytes, sparse for a write that will fill only what it
// touches. Opening or copying takes the lock exclusively, even when shared
// was asked for. A change (exclusive, or a copy asked for) to a frozen file
// waits until it is hashed, hashing it first if no seal worker has begun, so
// it never queues behind other files. A copy asked for means a write or
// truncate follows: local content turns dirty in the step that finds it not
// frozen, before its bytes move, so a seal from then on freezes it and waits
// rather than recording a clean copy's old digests.
func (f *volumeFS) lockContent(ino uint64, exclusive bool, keep int64, sparse bool) (*vnode, func(), fuse.Status) {
	f.treeMu.Lock()
	n, ok := f.st.Nodes[ino]
	f.treeMu.Unlock()
	switch {
	case !ok:
		return nil, nil, fuse.ENOENT
	case n.Type != manifest.TypeFile:
		return nil, nil, fuse.EINVAL
	}
	change := exclusive || keep != noCopy
	for {
		lock, unlock := n.mu.RLock, n.mu.RUnlock
		if exclusive {
			lock, unlock = n.mu.Lock, n.mu.Unlock
		}
		lock()
		f.treeMu.Lock()
		alive, local, frozen := f.st.Nodes[ino] == n, n.Local, n.frozen
		if alive && local && frozen == nil && keep != noCopy {
			f.dirtyContent(n)
		}
		f.treeMu.Unlock()
		switch {
		case !alive:
			unlock()
			return nil, nil, fuse.ENOENT
		case change && frozen != nil:
			unlock()
			f.hash(frozen) //nolint:errcheck // its seal reports it
			continue
		case (local && n.file != nil) || (!local && keep == noCopy):
			return n, unlock, fuse.OK
		case exclusive:
			if err := f.copyUp(ino, n, keep, sparse); err != nil {
				unlock()
				f.log.Error("copy a Volume file up", "error", err)
				return nil, nil, fuse.EIO
			}
			return n, unlock, fuse.OK
		}
		unlock()
		exclusive = true
	}
}

// truncate sets a file's size, copying up only the bytes it keeps.
func (f *volumeFS) truncate(ino uint64, size int64) fuse.Status {
	if size > manifest.MaxFileSize {
		return errno(syscall.EFBIG) // no Generation could hold it
	}
	n, unlock, st := f.lockContent(ino, true, size, false)
	if !st.Ok() {
		return st
	}
	defer unlock()
	f.treeMu.Lock()
	old, base, have := n.Size, n.Base, slices.Clone(n.Have)
	f.treeMu.Unlock()
	if base != nil && !haveAllBlocks(have, old) {
		// The data file is authoritative below the new size: fill the blocks a
		// sparse copy-up left in the committed content first.
		if err := f.materializeAll(ino, n); err != nil {
			f.log.Error("materialize a Volume file for truncate", "error", err)
			return fuse.EIO
		}
	}
	if err := n.file.Truncate(size); err != nil {
		f.log.Error("truncate Volume file", "error", err)
		return fuse.EIO
	}
	f.treeMu.Lock()
	n.Size, n.Mtime = size, now()
	n.Have = allBlockRanges(size)
	switch {
	case size > old:
		f.wrote(n, old, size)
	case size < old && size%manifest.BlockSize != 0:
		// The last block's length changes: hash it.
		f.wrote(n, size, min(old, size+manifest.BlockSize))
	default:
		// Every remaining block is full and unchanged; no block is dirtied.
		f.wrote(n, size, size)
	}
	mtime := n.Mtime
	f.logSize(ino)
	f.treeMu.Unlock()
	if n.file != nil {
		if err := setFileMtime(n.file, mtime); err != nil {
			// The truncate and its log are done; replay takes the logged mtime.
			f.log.Warn("set a Volume file's mtime", "error", err)
		}
	}
	return fuse.OK
}

// localBlocks sets a's st_blocks to its write-cache file's actual blocks,
// plus the blocks still read from its committed content (which are data for
// the file even though the local copy is a hole), so du sees the write cache's
// holes; f.treeMu is not held, as this stats the file.
func (f *volumeFS) localBlocks(a *fuse.Attr) {
	if a.Mode&syscall.S_IFMT != syscall.S_IFREG {
		return
	}
	f.treeMu.Lock()
	n, ok := f.st.Nodes[a.Ino]
	if !ok || !n.Local {
		f.treeMu.Unlock()
		return
	}
	size, base, have := n.Size, n.Base, slices.Clone(n.Have)
	f.treeMu.Unlock()
	var s syscall.Stat_t
	if syscall.Stat(f.dataPath(a.Ino), &s) != nil {
		return
	}
	blocks := uint64(s.Blocks)
	if size > 0 {
		for i := range manifest.BlockCount(size) {
			if blockDirty(have, i) {
				continue
			}
			if _, ok := baseBlock(base, i, size); ok {
				blocks += uint64((manifest.BlockLength(size, i) + 511) / 512)
			}
		}
	}
	a.Blocks = blocks
}

func (f *volumeFS) GetAttr(_ <-chan struct{}, in *fuse.GetAttrIn, out *fuse.AttrOut) fuse.Status {
	f.treeMu.Lock()
	n, ok := f.st.Nodes[in.NodeId]
	if ok {
		f.fill(in.NodeId, n, &out.Attr)
	}
	f.treeMu.Unlock()
	if !ok {
		return fuse.ENOENT
	}
	f.localBlocks(&out.Attr)
	out.SetTimeout(volumeTTL)
	return fuse.OK
}

func (f *volumeFS) SetAttr(_ <-chan struct{}, in *fuse.SetAttrIn, out *fuse.AttrOut) fuse.Status {
	if size, ok := in.GetSize(); ok {
		if st := f.truncate(in.NodeId, int64(size)); !st.Ok() {
			return st
		}
	}
	defer f.localBlocks(&out.Attr) // after the tree lock is released
	f.treeMu.Lock()
	n, ok := f.st.Nodes[in.NodeId]
	if !ok {
		f.treeMu.Unlock()
		return fuse.ENOENT
	}
	if mode, ok := in.GetMode(); ok {
		n.Mode = mode & 0o7777
	}
	if uid, ok := in.GetUID(); ok {
		n.UID = uid
	}
	if gid, ok := in.GetGID(); ok {
		n.GID = gid
	}
	if in.Valid&fuse.FATTR_KILL_SUIDGID != 0 {
		n.Mode &^= syscall.S_ISUID | syscall.S_ISGID
	}
	mtime, setMtime := int64(0), false
	if in.Valid&fuse.FATTR_MTIME_NOW != 0 {
		mtime, setMtime = now(), true
	} else if t, ok := in.GetMTime(); ok {
		mtime, setMtime = t.UnixNano(), true
	}
	if setMtime {
		n.Mtime = mtime
	}
	f.changed(n)
	f.logChange(nil, in.NodeId)
	out.SetTimeout(volumeTTL)
	f.fill(in.NodeId, n, &out.Attr)
	f.treeMu.Unlock()
	// The write-cache file carries the mtime a replay reads, so keep it equal.
	if setMtime {
		n.mu.RLock()
		file := n.file
		if file != nil {
			err := setFileMtime(file, mtime)
			n.mu.RUnlock()
			if err != nil {
				f.log.Error("set a Volume file's mtime", "error", err)
				return fuse.EIO
			}
		} else {
			n.mu.RUnlock()
		}
	}
	return fuse.OK
}

// add creates a new inode named name in parent, owned by the caller, with
// a setgid parent's group (and, for a directory, its setgid bit). With no
// name it is an O_TMPFILE: nlink 0 until a Link names it.
func (f *volumeFS) add(h *fuse.InHeader, name string, n *vnode, out *fuse.EntryOut) fuse.Status {
	parent, st := f.dirNode(h.NodeId)
	if !st.Ok() {
		return st
	}
	if name != "" {
		if st := validName(name); !st.Ok() {
			return st
		}
		if _, exists := parent.index()[name]; exists {
			return errno(syscall.EEXIST)
		}
	}
	t := now()
	n.UID, n.GID, n.Mtime, n.Ctime, n.Nlink = h.Uid, h.Gid, t, t, 1
	if parent.Mode&syscall.S_ISGID != 0 {
		n.GID = parent.GID
		if n.isDir() {
			n.Mode |= syscall.S_ISGID
		}
	}
	if n.isDir() {
		n.Nlink = 2
		parent.Nlink++
	}
	ino := f.st.NextIno
	f.st.NextIno++
	f.st.Nodes[ino] = n
	if name == "" {
		n.Nlink = 0
		f.changed(n)
		f.logChange(nil, ino)
		f.entry(ino, out)
		return fuse.OK
	}
	parent.addKid(name, ino)
	parent.Mtime = t
	f.changed(parent)
	f.logChange([]walName{{h.NodeId, name, ino}}, h.NodeId, ino)
	f.entry(ino, out)
	return fuse.OK
}

func (f *volumeFS) Mknod(_ <-chan struct{}, in *fuse.MknodIn, name string, out *fuse.EntryOut) fuse.Status {
	f.treeMu.Lock()
	defer f.treeMu.Unlock()
	var t string
	switch in.Mode & syscall.S_IFMT {
	case syscall.S_IFREG:
		t = manifest.TypeFile
	case syscall.S_IFIFO:
		t = generation.TypeFIFO
	case syscall.S_IFSOCK:
		t = typeSocket
	default:
		return fuse.EPERM
	}
	return f.add(&in.InHeader, name, &vnode{Type: t, Mode: in.Mode & 0o7777, Local: t == manifest.TypeFile}, out)
}

func (f *volumeFS) Mkdir(_ <-chan struct{}, in *fuse.MkdirIn, name string, out *fuse.EntryOut) fuse.Status {
	f.treeMu.Lock()
	defer f.treeMu.Unlock()
	return f.add(&in.InHeader, name, &vnode{Type: manifest.TypeDir, Mode: in.Mode & 0o7777}, out)
}

func (f *volumeFS) Symlink(_ <-chan struct{}, h *fuse.InHeader, target, name string, out *fuse.EntryOut) fuse.Status {
	// A target the manifest cannot hold verbatim would be replaced with U+FFFD.
	if !utf8.ValidString(target) {
		return fuse.EINVAL
	}
	f.treeMu.Lock()
	defer f.treeMu.Unlock()
	return f.add(h, name, &vnode{Type: manifest.TypeSymlink, Mode: 0o777, Target: target}, out)
}

func (f *volumeFS) Create(_ <-chan struct{}, in *fuse.CreateIn, name string, out *fuse.CreateOut) fuse.Status {
	f.treeMu.Lock()
	defer f.treeMu.Unlock()
	return f.add(&in.InHeader, name, &vnode{Type: manifest.TypeFile, Mode: in.Mode & 0o7777, Local: true}, &out.EntryOut)
}

// Tmpfile is open(O_TMPFILE) in a directory: a file with no name.
func (f *volumeFS) Tmpfile(_ <-chan struct{}, in *fuse.CreateIn, out *fuse.CreateOut) fuse.Status {
	f.treeMu.Lock()
	defer f.treeMu.Unlock()
	return f.add(&in.InHeader, "", &vnode{Type: manifest.TypeFile, Mode: in.Mode & 0o7777, Local: true}, &out.EntryOut)
}

func (f *volumeFS) Link(_ <-chan struct{}, in *fuse.LinkIn, name string, out *fuse.EntryOut) fuse.Status {
	defer f.localBlocks(&out.Attr) // after the tree lock is released
	f.treeMu.Lock()
	defer f.treeMu.Unlock()
	parent, st := f.dirNode(in.NodeId)
	if !st.Ok() {
		return st
	}
	if st := validName(name); !st.Ok() {
		return st
	}
	n, ok := f.st.Nodes[in.Oldnodeid]
	switch {
	case !ok:
		return fuse.ENOENT
	case n.isDir():
		return fuse.EPERM
	}
	if _, exists := parent.index()[name]; exists {
		return errno(syscall.EEXIST)
	}
	n.Nlink++
	parent.addKid(name, in.Oldnodeid)
	parent.Mtime = now()
	f.changed(parent)
	f.changed(n)
	f.logChange([]walName{{in.NodeId, name, in.Oldnodeid}}, in.NodeId, in.Oldnodeid)
	f.entry(in.Oldnodeid, out)
	return fuse.OK
}

// unlink removes parent's entry name, whose inode is n.
func (f *volumeFS) unlink(parent *vnode, name string, ino uint64, n *vnode) {
	parent.removeKid(name)
	parent.Mtime = now()
	f.changed(parent)
	n.Nlink--
	if n.isDir() {
		n.Nlink = 0
		parent.Nlink--
	}
	f.changed(n)
	f.maybeFree(ino, n)
}

func (f *volumeFS) remove(ino uint64, name string, dir bool) fuse.Status {
	f.treeMu.Lock()
	defer f.unlockTree()
	parent, st := f.dirNode(ino)
	if !st.Ok() {
		return st
	}
	d, ok := parent.index()[name]
	if !ok {
		return fuse.ENOENT
	}
	n := f.st.Nodes[d.Ino]
	switch {
	case dir && !n.isDir():
		return fuse.ENOTDIR
	case !dir && n.isDir():
		return errno(syscall.EISDIR)
	case dir && len(n.Kids) > 0:
		return errno(syscall.ENOTEMPTY)
	}
	f.unlink(parent, name, d.Ino, n)
	f.logChange([]walName{{ino, name, 0}}, ino, d.Ino)
	return fuse.OK
}

func (f *volumeFS) Unlink(_ <-chan struct{}, h *fuse.InHeader, name string) fuse.Status {
	return f.remove(h.NodeId, name, false)
}

func (f *volumeFS) Rmdir(_ <-chan struct{}, h *fuse.InHeader, name string) fuse.Status {
	return f.remove(h.NodeId, name, true)
}

// Rename moves oldName to newName, replacing a file or an empty directory
// there. The kernel refuses moving a directory into itself.
func (f *volumeFS) Rename(_ <-chan struct{}, in *fuse.RenameIn, oldName, newName string) fuse.Status {
	if in.Flags == unix.RENAME_EXCHANGE {
		return f.exchange(in, oldName, newName)
	}
	if in.Flags&^renameNoReplace != 0 {
		return fuse.EINVAL // RENAME_WHITEOUT (§17)
	}
	f.treeMu.Lock()
	defer f.unlockTree()
	from, st := f.dirNode(in.NodeId)
	if !st.Ok() {
		return st
	}
	to, st := f.dirNode(in.Newdir)
	if !st.Ok() {
		return st
	}
	if st := validName(newName); !st.Ok() {
		return st
	}
	src, ok := from.index()[oldName]
	if !ok {
		return fuse.ENOENT
	}
	n := f.st.Nodes[src.Ino]
	inos := []uint64{in.NodeId, in.Newdir, src.Ino}
	if dst, exists := to.index()[newName]; exists {
		if in.Flags&renameNoReplace != 0 {
			return errno(syscall.EEXIST)
		}
		if dst.Ino == src.Ino {
			return fuse.OK // two names of one file: POSIX does nothing
		}
		old := f.st.Nodes[dst.Ino]
		switch {
		case n.isDir() && !old.isDir():
			return fuse.ENOTDIR
		case !n.isDir() && old.isDir():
			return errno(syscall.EISDIR)
		case old.isDir() && len(old.Kids) > 0:
			return errno(syscall.ENOTEMPTY)
		}
		f.unlink(to, newName, dst.Ino, old)
		inos = append(inos, dst.Ino)
	}
	from.removeKid(oldName)
	to.addKid(newName, src.Ino)
	if n.isDir() && from != to {
		from.Nlink--
		to.Nlink++
	}
	t := now()
	from.Mtime, to.Mtime = t, t
	f.changed(from)
	f.changed(to)
	f.changed(n)
	f.logChange([]walName{{in.NodeId, oldName, 0}, {in.Newdir, newName, src.Ino}}, inos...)
	return fuse.OK
}

// exchange is RENAME_EXCHANGE: both names exist and trade inodes. The kernel
// refuses swapping a directory into itself.
func (f *volumeFS) exchange(in *fuse.RenameIn, oldName, newName string) fuse.Status {
	f.treeMu.Lock()
	defer f.treeMu.Unlock()
	from, st := f.dirNode(in.NodeId)
	if !st.Ok() {
		return st
	}
	to, st := f.dirNode(in.Newdir)
	if !st.Ok() {
		return st
	}
	a, okA := from.index()[oldName]
	b, okB := to.index()[newName]
	switch {
	case !okA || !okB:
		return fuse.ENOENT
	case a.Ino == b.Ino:
		return fuse.OK
	}
	na, nb := f.st.Nodes[a.Ino], f.st.Nodes[b.Ino]
	from.removeKid(oldName)
	to.removeKid(newName)
	from.addKid(oldName, b.Ino)
	to.addKid(newName, a.Ino)
	if na.isDir() {
		from.Nlink--
		to.Nlink++
	}
	if nb.isDir() {
		to.Nlink--
		from.Nlink++
	}
	t := now()
	from.Mtime, to.Mtime = t, t
	f.changed(from)
	f.changed(to)
	f.changed(na)
	f.changed(nb)
	f.logChange([]walName{{in.NodeId, oldName, b.Ino}, {in.Newdir, newName, a.Ino}}, in.NodeId, in.Newdir, a.Ino, b.Ino)
	return fuse.OK
}

func (f *volumeFS) Readlink(_ <-chan struct{}, h *fuse.InHeader) ([]byte, fuse.Status) {
	f.treeMu.Lock()
	defer f.treeMu.Unlock()
	n, ok := f.st.Nodes[h.NodeId]
	if !ok || n.Type != manifest.TypeSymlink {
		return nil, fuse.EINVAL
	}
	return []byte(n.Target), fuse.OK
}

func (f *volumeFS) GetXAttr(_ <-chan struct{}, h *fuse.InHeader, attr string, dest []byte) (uint32, fuse.Status) {
	f.treeMu.Lock()
	defer f.treeMu.Unlock()
	n, ok := f.st.Nodes[h.NodeId]
	if !ok {
		return 0, fuse.ENOENT
	}
	if !validXattrName(attr) {
		return 0, fuse.EINVAL
	}
	v, ok := n.Xattrs[attr]
	switch {
	case !ok:
		return 0, fuse.ENOATTR
	case len(dest) < len(v):
		return uint32(len(v)), fuse.ERANGE
	}
	return uint32(copy(dest, v)), fuse.OK
}

func (f *volumeFS) ListXAttr(_ <-chan struct{}, h *fuse.InHeader, dest []byte) (uint32, fuse.Status) {
	f.treeMu.Lock()
	defer f.treeMu.Unlock()
	n, ok := f.st.Nodes[h.NodeId]
	if !ok {
		return 0, fuse.ENOENT
	}
	names := make([]string, 0, len(n.Xattrs))
	for name := range n.Xattrs {
		names = append(names, name)
	}
	sort.Strings(names)
	var list []byte
	for _, name := range names {
		list = append(append(list, name...), 0)
	}
	if len(dest) < len(list) {
		return uint32(len(list)), fuse.ERANGE
	}
	return uint32(copy(dest, list)), fuse.OK
}

func (f *volumeFS) SetXAttr(_ <-chan struct{}, in *fuse.SetXAttrIn, attr string, data []byte) fuse.Status {
	f.treeMu.Lock()
	defer f.treeMu.Unlock()
	n, ok := f.st.Nodes[in.NodeId]
	if !ok {
		return fuse.ENOENT
	}
	_, exists := n.Xattrs[attr]
	switch {
	case !validXattrName(attr):
		return fuse.EINVAL
	case in.Flags&xattrCreate != 0 && exists:
		return errno(syscall.EEXIST)
	case in.Flags&xattrReplace != 0 && !exists:
		return fuse.ENOATTR
	}
	if n.Xattrs == nil {
		n.Xattrs = map[string][]byte{}
	}
	n.Xattrs[attr] = append([]byte{}, data...)
	f.changed(n)
	f.logChange(nil, in.NodeId)
	return fuse.OK
}

func (f *volumeFS) RemoveXAttr(_ <-chan struct{}, h *fuse.InHeader, attr string) fuse.Status {
	f.treeMu.Lock()
	defer f.treeMu.Unlock()
	n, ok := f.st.Nodes[h.NodeId]
	if !ok {
		return fuse.ENOENT
	}
	if !validXattrName(attr) {
		return fuse.EINVAL
	}
	if _, exists := n.Xattrs[attr]; !exists {
		return fuse.ENOATTR
	}
	delete(n.Xattrs, attr)
	f.changed(n)
	f.logChange(nil, h.NodeId)
	return fuse.OK
}

// Open allocates no handle: Read and Write go by node ID, so open files
// survive a handover. O_TRUNC is applied here when the kernel sends it.
func (f *volumeFS) Open(_ <-chan struct{}, in *fuse.OpenIn, _ *fuse.OpenOut) fuse.Status {
	f.treeMu.Lock()
	n, ok := f.st.Nodes[in.NodeId]
	dir := ok && n.isDir()
	trunc := ok && in.Flags&syscall.O_TRUNC != 0 && n.Type == manifest.TypeFile && n.Size > 0
	f.treeMu.Unlock()
	switch {
	case !ok:
		return fuse.ENOENT
	case dir:
		return errno(syscall.EISDIR)
	case trunc:
		return f.truncate(in.NodeId, 0)
	}
	return fuse.OK
}

func (f *volumeFS) Read(_ <-chan struct{}, in *fuse.ReadIn, dest []byte) (fuse.ReadResult, fuse.Status) {
	n, unlock, st := f.lockContent(in.NodeId, false, noCopy, false)
	if !st.Ok() {
		return nil, st
	}
	f.treeMu.Lock()
	local, size, entry, base, have := n.Local, n.Size, contentEntry(n), n.Base, slices.Clone(n.Have)
	f.treeMu.Unlock()
	off := int64(in.Offset)
	end := min(off+int64(in.Size), size)
	if off >= end {
		unlock()
		return fuse.ReadResultData(nil), fuse.OK
	}
	dest = dest[:end-off]
	if local {
		defer unlock()
		for pos := off; pos < end; {
			i := int(pos / manifest.BlockSize)
			blockStart := int64(i) * manifest.BlockSize
			chunk := min(end-pos, blockStart+manifest.BlockSize-pos)
			got := dest[pos-off : pos-off+chunk]
			switch {
			case blockDirty(have, i):
				read, _ := n.file.ReadAt(got, pos)
				clear(got[read:]) // a hole past the data file's end
			default:
				digest, ok := baseBlock(base, i, size)
				if !ok {
					clear(got) // a hole with no committed content
					break
				}
				length := manifest.BlockLength(size, i)
				one := manifest.Entry{Size: &length, SHA256: digest}
				read, err := f.readCommitted(one, pos-blockStart, got)
				if err != nil {
					f.log.Error("read Volume block", "error", err)
					return nil, fuse.EIO
				}
				clear(got[read:])
			}
			pos += chunk
		}
		return fuse.ReadResultData(dest), fuse.OK
	}
	unlock() // committed objects never change
	got, err := f.readCommitted(entry, off, dest)
	if err != nil {
		f.log.Error("read Volume block", "error", err)
		return nil, fuse.EIO
	}
	return fuse.ReadResultData(dest[:got]), fuse.OK
}

// Lseek answers SEEK_DATA and SEEK_HOLE, the only whences the kernel sends:
// a written file's from its write-cache file, any other file is all data. A
// sparse copy of committed content fills it first, since its holes read the
// committed bytes and are data.
func (f *volumeFS) Lseek(_ <-chan struct{}, in *fuse.LseekIn, out *fuse.LseekOut) fuse.Status {
	if in.Whence != unix.SEEK_DATA && in.Whence != unix.SEEK_HOLE {
		return fuse.EINVAL
	}
	n, unlock, st := f.lockContent(in.NodeId, false, noCopy, false)
	if !st.Ok() {
		return st
	}
	defer unlock()
	f.treeMu.Lock()
	local, size, base, have := n.Local, n.Size, n.Base, slices.Clone(n.Have)
	f.treeMu.Unlock()
	off := int64(in.Offset)
	if off >= size {
		return errno(syscall.ENXIO)
	}
	pos := size // the end is a hole
	if in.Whence == unix.SEEK_DATA {
		pos = off
	}
	if local {
		if base != nil && !haveAllBlocks(have, size) {
			if err := f.materializeAll(in.NodeId, n); err != nil {
				f.log.Error("materialize a Volume file for lseek", "error", err)
				return fuse.EIO
			}
		}
		got, err := unix.Seek(int(n.file.Fd()), off, int(in.Whence))
		switch {
		case err == unix.ENXIO: // off is past the write-cache file's end: a hole up to size
			got = off
			if in.Whence == unix.SEEK_DATA {
				got = size
			}
		case err != nil:
			return fuse.ToStatus(err)
		}
		if pos = min(got, size); pos == size && in.Whence == unix.SEEK_DATA {
			return errno(syscall.ENXIO)
		}
	}
	out.Offset = uint64(pos)
	return fuse.OK
}

// writeAt is pwrite(2); a test holds one partway.
var writeAt = (*os.File).WriteAt

func (f *volumeFS) Write(_ <-chan struct{}, in *fuse.WriteIn, data []byte) (uint32, fuse.Status) {
	// Up to manifest.MaxFileSize a write is short, past it EFBIG, as at a
	// file system's largest file.
	if int64(in.Offset) >= manifest.MaxFileSize {
		return 0, errno(syscall.EFBIG)
	}
	data = data[:min(int64(len(data)), manifest.MaxFileSize-int64(in.Offset))]
	n, unlock, st := f.lockContent(in.NodeId, false, math.MaxInt64, true)
	if !st.Ok() {
		return 0, st
	}
	defer unlock()
	// A sparse copy-up leaves the untouched blocks in the committed content;
	// fill the blocks this write touches before writing.
	start, end := int64(in.Offset), int64(in.Offset)+int64(len(data))
	if err := f.materialize(in.NodeId, n, start, end); err != nil {
		f.log.Error("materialize a Volume file for write", "error", err)
		return 0, fuse.EIO
	}
	written, err := writeAt(n.file, data, int64(in.Offset))
	if err != nil {
		return uint32(written), fuse.ToStatus(err)
	}
	f.treeMu.Lock()
	defer f.treeMu.Unlock()
	n.Size = max(n.Size, int64(in.Offset)+int64(written))
	n.Mtime = now()
	f.wrote(n, int64(in.Offset), int64(in.Offset)+int64(written))
	return uint32(written), fuse.OK
}

// maxCopyRange bounds one copy_file_range; the caller loops for the rest.
const maxCopyRange = 1 << 30

// CopyFileRange is a read of the source, then a write of what it read, in
// 1 MiB pieces; it stops short at the source's end, or at an error once
// something is copied, as a short write does. The kernel refuses
// overlapping ranges of one file.
func (f *volumeFS) CopyFileRange(_ <-chan struct{}, in *fuse.CopyFileRangeIn) (uint32, fuse.Status) {
	total := min(in.Len, maxCopyRange)
	buf := make([]byte, min(total, 1<<20))
	var done uint64
	st := fuse.OK
	for done < total {
		chunk := buf[:min(uint64(len(buf)), total-done)]
		var res fuse.ReadResult
		if res, st = f.Read(nil, &fuse.ReadIn{InHeader: fuse.InHeader{NodeId: in.NodeId}, Offset: in.OffIn + done, Size: uint32(len(chunk))}, chunk); !st.Ok() {
			break
		}
		data, _ := res.Bytes(chunk)
		if len(data) == 0 {
			break
		}
		var written uint32
		written, st = f.Write(nil, &fuse.WriteIn{InHeader: fuse.InHeader{NodeId: in.NodeIdOut}, Offset: in.OffOut + done}, data)
		if done += uint64(written); !st.Ok() {
			break
		}
	}
	if done > 0 {
		st = fuse.OK
	}
	return uint32(done), st
}

// Fallocate copies the file up and does the same to its write-cache file.
func (f *volumeFS) Fallocate(_ <-chan struct{}, in *fuse.FallocateIn) fuse.Status {
	const keep, punch, zero = unix.FALLOC_FL_KEEP_SIZE, unix.FALLOC_FL_PUNCH_HOLE, unix.FALLOC_FL_ZERO_RANGE
	switch in.Mode {
	case 0, keep, punch | keep, zero, zero | keep:
	default:
		return errno(syscall.EOPNOTSUPP) // COLLAPSE_RANGE, INSERT_RANGE (§17)
	}
	if in.Offset+in.Length > uint64(manifest.MaxFileSize) {
		return errno(syscall.EFBIG)
	}
	n, unlock, st := f.lockContent(in.NodeId, true, math.MaxInt64, false)
	if !st.Ok() {
		return st
	}
	defer unlock()
	f.treeMu.Lock()
	size, base, have := n.Size, n.Base, slices.Clone(n.Have)
	f.treeMu.Unlock()
	if base != nil && !haveAllBlocks(have, size) {
		// The operation runs on the data file, so its blocks must be there:
		// a hole a sparse copy-up left would otherwise lose the committed bytes
		// around a punched or zeroed range.
		if err := f.materializeAll(in.NodeId, n); err != nil {
			f.log.Error("materialize a Volume file for fallocate", "error", err)
			return fuse.EIO
		}
	}
	fd, off, length := int(n.file.Fd()), int64(in.Offset), int64(in.Length)
	err := unix.Fallocate(fd, in.Mode, off, length)
	if errors.Is(err, unix.EOPNOTSUPP) && in.Mode&zero != 0 {
		// The write cache's file system lacks ZERO_RANGE (tmpfs): a punched
		// hole, then allocated, reads the same.
		if err = unix.Fallocate(fd, punch|keep, off, length); err == nil {
			err = unix.Fallocate(fd, in.Mode&keep, off, length)
		}
	}
	if err != nil {
		return fuse.ToStatus(err)
	}
	f.treeMu.Lock()
	if in.Mode&keep == 0 {
		n.Size = max(n.Size, off+length)
	}
	n.Have = allBlockRanges(n.Size)
	n.Mtime = now()
	f.wrote(n, off, off+length)
	mtime := n.Mtime
	f.logSize(in.NodeId)
	f.treeMu.Unlock()
	if n.file != nil {
		if err := setFileMtime(n.file, mtime); err != nil {
			// The fallocate and its log are done; replay takes the logged mtime.
			f.log.Warn("set a Volume file's mtime", "error", err)
		}
	}
	return fuse.OK
}

// syncFile is fsync(2); a test makes one slow.
var syncFile = (*os.File).Sync

// setFileMtime makes file's mtime mtime, as futimens(2): the write-cache
// file carries a regular file's mtime, so a replay adopts it. x/sys/unix has
// no Futimens, so this is utimensat(2) on the open file (AT_EMPTY_PATH).
func setFileMtime(file *os.File, mtime int64) error {
	ts := []unix.Timespec{unix.NsecToTimespec(mtime), unix.NsecToTimespec(mtime)}
	return unix.UtimesNanoAt(int(file.Fd()), "", ts, unix.AT_EMPTY_PATH)
}

// Fsync makes the file durable on the Node: its write-cache file, with its
// mtime, then every change logged before it. It does not wait for a commit
// (runtime.md §17). A regular file's size and mtime live in the write-cache
// file, so no attribute record is appended.
func (f *volumeFS) Fsync(_ <-chan struct{}, in *fuse.FsyncIn) fuse.Status {
	n, unlock, st := f.lockContent(in.NodeId, false, noCopy, false)
	if !st.Ok() {
		return st
	}
	f.treeMu.Lock()
	mtime := n.Mtime
	f.treeMu.Unlock()
	if n.file != nil {
		// Durable with the content below; replay takes the larger of it and
		// any logged mtime.
		if err := setFileMtime(n.file, mtime); err != nil {
			unlock()
			f.log.Error("set a Volume file's mtime", "error", err)
			return fuse.EIO
		}
		if err := syncFile(n.file); err != nil {
			unlock()
			return fuse.EIO
		}
	}
	unlock()
	return f.FsyncDir(nil, in)
}

// FsyncDir makes every logged change durable (runtime.md §17).
func (f *volumeFS) FsyncDir(_ <-chan struct{}, _ *fuse.FsyncIn) fuse.Status {
	if err := f.flushLog(); err != nil {
		f.log.Error("flush a Volume's metadata log", "error", err)
		return fuse.EIO
	}
	return fuse.OK
}

func (f *volumeFS) Flush(<-chan struct{}, *fuse.FlushIn) fuse.Status { return fuse.OK }
func (f *volumeFS) Release(<-chan struct{}, *fuse.ReleaseIn)         {}
func (f *volumeFS) ReleaseDir(*fuse.ReleaseIn)                       {}
func (f *volumeFS) OpenDir(_ <-chan struct{}, in *fuse.OpenIn, _ *fuse.OpenOut) fuse.Status {
	f.treeMu.Lock()
	defer f.treeMu.Unlock()
	_, st := f.dirNode(in.NodeId)
	return st
}

// ReadDir lists entries after in.Offset; offsets are cookies, which stay
// valid while other entries come and go.
func (f *volumeFS) ReadDir(_ <-chan struct{}, in *fuse.ReadIn, out *fuse.DirEntryList) fuse.Status {
	f.treeMu.Lock()
	defer f.treeMu.Unlock()
	n, st := f.dirNode(in.NodeId)
	if !st.Ok() {
		return st
	}
	i := sort.Search(len(n.Kids), func(i int) bool { return n.Kids[i].Cookie > in.Offset })
	for ; i < len(n.Kids); i++ {
		k := n.Kids[i]
		mode := typeBits(f.st.Nodes[k.Ino].Type)
		if !out.AddDirEntry(fuse.DirEntry{Mode: mode, Name: k.Name, Ino: k.Ino, Off: k.Cookie}) {
			break
		}
	}
	return fuse.OK
}

func (f *volumeFS) StatFs(_ <-chan struct{}, _ *fuse.InHeader, out *fuse.StatfsOut) fuse.Status {
	f.statfs(out)
	return fuse.OK
}
