package resourcefs

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/hanwen/go-fuse/v2/fuse"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sys/unix"

	"github.com/zibyn/orrery/internal/generation"
	"github.com/zibyn/orrery/internal/manifest"
)

// A writable Volume mount (runtime.md §17). The tree and every inode's
// metadata live in memory; file content is either the committed CAS objects
// (read lazily through the block cache, as a Resource) or, once written, a
// local file under <state>/data. A commit seals each dirty local file into
// CAS objects under <state>/objects, keeping the file as a clean copy; the
// objects move into the block cache once the Generation is committed. Node
// IDs, lookup counts and directory cookies are part of the state, and
// handles carry nothing, so a successor process takes the mount over from a
// serialized copy (lazy Resources's handover).

// typeSocket is an inode type beyond the Generation's: sockets work inside a
// session but are not committed, as the upperdir scanner skips them.
const typeSocket = "socket"

// volumeTTL is the kernel's entry and attribute cache lifetime. Every change
// comes through the kernel, so it could be longer; it costs little (spike).
const volumeTTL = time.Second

type dirent struct {
	Name   string `json:"name"`
	Ino    uint64 `json:"ino"`
	Cookie uint64 `json:"cookie"`
}

// vnode is one inode. A file's content is the committed SHA256/Blocks, or
// Local (data/<ino>): dirty without digests, a clean copy of them once
// sealed. Base is the content the local copy's holes stand for, Have the
// blocks physically present in it, and Dirty the blocks changed since the
// last seal: a seal reuses Base's digests for the rest. A copy-up may be
// sparse, so a block not in Have reads Base. A directory's Kids are in
// cookie order, which is its readdir offset order, so removals never shift
// other entries.
type vnode struct {
	Type    string            `json:"type"`
	Mode    uint32            `json:"mode"` // 07777
	UID     uint32            `json:"uid"`
	GID     uint32            `json:"gid"`
	Mtime   int64             `json:"mtime"` // Unix ns
	Ctime   int64             `json:"ctime"`
	Xattrs  map[string][]byte `json:"xattrs,omitempty"`
	Target  string            `json:"target,omitempty"`
	Size    int64             `json:"size,omitempty"`
	SHA256  string            `json:"sha256,omitempty"`
	Blocks  []string          `json:"blocks,omitempty"`
	Base    *manifest.Entry   `json:"base,omitempty"`
	Dirty   []blockRange      `json:"dirty,omitempty"`
	Have    []blockRange      `json:"have,omitempty"`
	Local   bool              `json:"local,omitempty"`
	Nlink   uint32            `json:"nlink"`
	Lookups uint64            `json:"lookups,omitempty"`
	Kids    []dirent          `json:"kids,omitempty"`
	Cookie  uint64            `json:"cookie,omitempty"` // the last cookie given out

	names map[string]dirent // index of Kids, rebuilt on demand

	// mu orders a file's content IO (shared) with its truncate, fallocate,
	// copy-up and drop (exclusive); a seal takes it exclusively to start, then
	// shared to hash. file is its open write-cache file, nil until first used:
	// set and closed under mu, except that pause closes it once the FUSE
	// session is drained and no seal runs. cmu serializes filling the blocks
	// a sparse copy-up left out.
	mu   sync.RWMutex
	cmu  sync.Mutex
	file *os.File
	// frozen, set under the tree lock, is the file's from a seal's snapshot
	// until it is hashed: its content must stay as of then, so every change
	// waits for it, hashing it first if no seal worker has begun.
	frozen *frozenFile
}

func (n *vnode) isDir() bool { return n.Type == manifest.TypeDir }

// blockRange is a span of a file's BlockSize blocks, end exclusive. Its
// fields are exported so handover.json keeps the ranges.
type blockRange struct {
	Start int `json:"start"`
	End   int `json:"end"`
}

// addBlockRange adds r to dst, keeping it sorted and merged with adjacent or
// overlapping ranges.
func addBlockRange(dst []blockRange, r blockRange) []blockRange {
	if r.End <= r.Start {
		return dst
	}
	i := sort.Search(len(dst), func(k int) bool { return dst[k].End >= r.Start })
	if i == len(dst) || dst[i].Start > r.End {
		return slices.Insert(dst, i, r)
	}
	j := i
	for j < len(dst) && dst[j].Start <= r.End {
		j++
	}
	r.Start = min(r.Start, dst[i].Start)
	r.End = max(r.End, dst[j-1].End)
	dst[i] = r
	return slices.Delete(dst, i+1, j)
}

// blockDirty reports whether block i is in dst; dst must be sorted and merged.
func blockDirty(dst []blockRange, i int) bool {
	k := sort.Search(len(dst), func(k int) bool { return dst[k].End > i })
	return k < len(dst) && dst[k].Start <= i
}

// baseBlock returns base's digest for block i of a file of size, when it may
// be reused: the base block must have the same byte length as the current
// one. An append that grows the last partial block, or a truncate that
// shortens it, therefore hashes that block rather than trusting the old
// digest.
func baseBlock(base *manifest.Entry, i int, size int64) (string, bool) {
	if base == nil {
		return "", false
	}
	if base.Blocks != nil {
		if i < len(base.Blocks) && base.Size != nil && manifest.BlockLength(*base.Size, i) == manifest.BlockLength(size, i) {
			return base.Blocks[i], true
		}
		return "", false
	}
	if i == 0 && base.SHA256 != "" && base.Size != nil && *base.Size == manifest.BlockLength(size, 0) {
		return base.SHA256, true
	}
	return "", false
}

func allBlockRanges(size int64) []blockRange {
	count := manifest.BlockCount(size)
	if count == 0 {
		return nil
	}
	return []blockRange{{Start: 0, End: count}}
}

func haveAllBlocks(have []blockRange, size int64) bool {
	count := manifest.BlockCount(size)
	return count == 0 || (len(have) == 1 && have[0].Start <= 0 && have[0].End >= count)
}

func unionRanges(a, b []blockRange) []blockRange {
	out := slices.Clone(a)
	for _, r := range b {
		out = addBlockRange(out, r)
	}
	return out
}

// fileExtents reports the blocks of file that hold data, mapped to the
// file's BlockSize blocks; size is its logical length. ok is false when the
// filesystem cannot tell holes from data, so the file must be taken whole.
// An empty or all-hole file is no blocks and true.
func fileExtents(file *os.File, size int64) (extents []blockRange, ok bool) {
	if size <= 0 {
		return nil, true
	}
	fd := int(file.Fd())
	for off := int64(0); off < size; {
		data, err := unix.Seek(fd, off, unix.SEEK_DATA)
		if errors.Is(err, unix.ENXIO) {
			break // no more data
		}
		if err != nil {
			return nil, false
		}
		if data >= size {
			break
		}
		hole, err := unix.Seek(fd, data, unix.SEEK_HOLE)
		switch {
		case errors.Is(err, unix.ENXIO):
			hole = size
		case err != nil:
			return nil, false
		}
		hole = min(hole, size)
		if hole <= data {
			break
		}
		first := int(data / manifest.BlockSize)
		last := int((hole + manifest.BlockSize - 1) / manifest.BlockSize)
		extents = addBlockRange(extents, blockRange{Start: first, End: last})
		off = hole
	}
	return extents, true
}

// contentDirty reports content written since the last seal; f.treeMu is held.
func (n *vnode) contentDirty() bool { return n.Local && n.SHA256 == "" }

func (n *vnode) index() map[string]dirent {
	if n.names == nil {
		n.names = make(map[string]dirent, len(n.Kids))
		for _, k := range n.Kids {
			n.names[k.Name] = k
		}
	}
	return n.names
}

func (n *vnode) addKid(name string, ino uint64) {
	n.Cookie++
	d := dirent{Name: name, Ino: ino, Cookie: n.Cookie}
	n.Kids = append(n.Kids, d)
	n.index()[name] = d
}

func (n *vnode) removeKid(name string) {
	d := n.index()[name]
	i := sort.Search(len(n.Kids), func(i int) bool { return n.Kids[i].Cookie >= d.Cookie })
	n.Kids = append(n.Kids[:i], n.Kids[i+1:]...)
	delete(n.names, name)
}

// volumeState is everything a successor needs besides the files on disk.
type volumeState struct {
	Volume string `json:"volume"`
	// Base is the head Generation the tree descends from; empty before the
	// first commit.
	Base string `json:"base,omitempty"`
	// Upload is a commit sent but not acknowledged, at UploadSeq.
	Upload    string `json:"upload,omitempty"`
	UploadSeq uint64 `json:"upload_seq,omitempty"`
	// Seq counts changes; the tree is dirty while it is past CommittedSeq.
	Seq          uint64 `json:"seq"`
	CommittedSeq uint64 `json:"committed_seq"`
	// Pending are sealed objects not yet in a committed Generation, each
	// tagged with the Seq of the seal that produced it: a commit moves only
	// the objects its own seal made, never a later seal's.
	Pending map[string]uint64 `json:"pending,omitempty"`
	NextIno uint64            `json:"next_ino"`
	Nodes   map[uint64]*vnode `json:"nodes"`
}

// volumeFS serves one Volume (runtime.md §17). The tree lock treeMu guards
// st: the inode table, directory entries and every inode's metadata. While
// the mount serves it is never held across disk IO; only pause, with the
// FUSE session drained, writes the handover state under it. A file's content
// IO takes only that file's vnode.mu, then treeMu briefly to publish size and
// mtime; treeMu is never held while waiting for a vnode.mu. Lock order:
// sealMu, vnode.mu, treeMu.
type volumeFS struct {
	fuse.RawFileSystem
	dir   string // <data-root>/volumes/<id>; the mount is dir/mnt
	store *store
	log   *slog.Logger

	// sealMu orders seals, commits and a pause, so a pause never sees a
	// seal half done; st.Pending changes only under it.
	sealMu sync.Mutex
	treeMu sync.Mutex
	st     volumeState
	freed  map[uint64]*vnode // freed under treeMu; unlockTree drops their files
	paused bool              // handed to a successor: commands answer ErrHandedOver
	wal    *volumeLog        // the metadata log (volume_wal.go)
}

func volumeMountDir(dir string) string { return filepath.Join(dir, "mnt") }

func volumeStatePath(dir string) string { return filepath.Join(dir, "handover.json") }

func (f *volumeFS) dataPath(ino uint64) string {
	return filepath.Join(f.dir, "data", strconv.FormatUint(ino, 10))
}

func (f *volumeFS) objectPath(digest string) string { return filepath.Join(f.dir, "objects", digest) }

func (f *volumeFS) String() string { return "orrery-resourcefs-volume" }

func now() int64 { return time.Now().UnixNano() }

// newVolumeFS lays out a Volume's head Generation (an empty tree before the
// first commit) over a fresh state directory and starts its metadata log.
// What a crashed daemon left is replayed instead (replayVolumeFS) unless the
// mount is not kept.
func newVolumeFS(volume, dir, base string, m generation.Manifest, s *store, log *slog.Logger) (*volumeFS, error) {
	for _, sub := range []string{"data", "objects"} {
		path := filepath.Join(dir, sub)
		if err := os.MkdirAll(path, 0o700); err != nil {
			return nil, err
		}
		// Preserve data/'s inode: the Agent may have installed XFS project
		// inheritance before this writable mount is made visible.
		entries, err := os.ReadDir(path)
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			if err := os.RemoveAll(filepath.Join(path, entry.Name())); err != nil {
				return nil, err
			}
		}
	}
	os.Remove(volumeStatePath(dir)) //nolint:errcheck // a stale handover copy
	st := volumeState{Volume: volume, Base: base}
	st.Nodes, st.NextIno = layOut(m.Entries, nil)
	f := &volumeFS{RawFileSystem: fuse.NewDefaultRawFileSystem(), dir: dir, store: s, log: log, st: st}
	if err := f.startLog(); err != nil {
		return nil, err
	}
	return f, nil
}

// layOut lays tree entries out as inodes under a fresh root: entry i
// gets inos[i], or the next number when inos is nil.
func layOut(entries []generation.Entry, inos []uint64) (map[uint64]*vnode, uint64) {
	t := now()
	nodes := map[uint64]*vnode{rootID: {Type: manifest.TypeDir, Mode: 0o777, Mtime: t, Ctime: t, Nlink: 2}}
	ids := map[string]uint64{"": rootID}
	next := uint64(rootID + 1)
	var links []generation.Entry
	for i, e := range entries {
		if e.Type == generation.TypeWhiteout {
			continue
		}
		parentPath, name := "", e.Path
		if cut := strings.LastIndexByte(e.Path, '/'); cut >= 0 {
			parentPath, name = e.Path[:cut], e.Path[cut+1:]
		}
		parent := nodes[ids[parentPath]]
		if e.Type == generation.TypeHardlink {
			links = append(links, e)
			continue
		}
		n := &vnode{Type: e.Type, Mode: e.Mode, UID: e.UID, GID: e.GID, Mtime: e.Mtime, Ctime: e.Mtime,
			Xattrs: e.Xattrs, Target: e.Target, SHA256: e.SHA256, Blocks: e.Blocks, Nlink: 1}
		if e.Size != nil {
			n.Size = *e.Size
		}
		if n.isDir() {
			n.Nlink = 2
			parent.Nlink++
		}
		ino := next
		if inos != nil {
			ino = inos[i]
		}
		next = max(next, ino+1)
		nodes[ino] = n
		ids[e.Path] = ino
		parent.addKid(name, ino)
	}
	for _, e := range links {
		parentPath, name := "", e.Path
		if cut := strings.LastIndexByte(e.Path, '/'); cut >= 0 {
			parentPath, name = e.Path[:cut], e.Path[cut+1:]
		}
		ino := ids[e.Target]
		nodes[ino].Nlink++
		nodes[ids[parentPath]].addKid(name, ino)
	}
	return nodes, next
}

// loadVolumeFS rebuilds a mount from the state its predecessor wrote. It
// appends to the predecessor's log, or starts one if the predecessor kept
// none (it predates the log).
func loadVolumeFS(dir string, s *store, log *slog.Logger) (*volumeFS, error) {
	data, err := os.ReadFile(volumeStatePath(dir))
	if err != nil {
		return nil, err
	}
	var st volumeState
	if err := json.Unmarshal(data, &st); err != nil {
		return nil, fmt.Errorf("decode Volume state: %w", err)
	}
	f := &volumeFS{RawFileSystem: fuse.NewDefaultRawFileSystem(), dir: dir, store: s, log: log, st: st}
	if f.wal, err = openLog(dir); errors.Is(err, errNoLog) || errors.Is(err, fs.ErrNotExist) {
		err = f.startLog()
	}
	if err != nil {
		return nil, err
	}
	return f, nil
}

// pause stops command access and writes the state for a successor. The
// FUSE session must already be drained; a seal in hand finishes first, so
// no file is handed over half sealed.
func (f *volumeFS) pause() error {
	f.sealMu.Lock()
	defer f.sealMu.Unlock()
	// The successor never learns of freed inodes: their files go now, or stay
	// until the Volume's directory does.
	f.flushLog() //nolint:errcheck // the handover needs no flush
	f.treeMu.Lock()
	defer f.treeMu.Unlock()
	data, err := json.Marshal(f.st)
	if err != nil {
		return err
	}
	if err := writeFileAtomic(volumeStatePath(f.dir), data); err != nil {
		return err
	}
	f.paused = true
	for _, n := range f.st.Nodes {
		if n.file != nil {
			n.file.Close() //nolint:errcheck // read-write data file; content is already written
			n.file = nil
		}
	}
	return nil
}

// keeps reports whether a mount request for head finds this mount current:
// it descends from head, or holds writes not committed yet (a re-sent
// Create may name an older head than a periodic commit made since).
func (f *volumeFS) keeps(head string) bool {
	f.treeMu.Lock()
	defer f.treeMu.Unlock()
	return f.st.Base == head || f.st.Seq != f.st.CommittedSeq || f.st.Upload != ""
}

func (f *volumeFS) resume() {
	f.treeMu.Lock()
	f.paused = false
	f.treeMu.Unlock()
}

// openLocal opens n's write-cache file, creating it; n.mu is held
// exclusively.
func (f *volumeFS) openLocal(ino uint64, n *vnode) (*os.File, error) {
	if n.file == nil {
		file, err := os.OpenFile(f.dataPath(ino), os.O_RDWR, 0)
		if errors.Is(err, fs.ErrNotExist) {
			file, err = os.OpenFile(f.dataPath(ino), os.O_RDWR|os.O_CREATE, 0o600)
			f.wal.dataChanged()
		}
		if err != nil {
			return nil, err
		}
		n.file = file
	}
	return n.file, nil
}

// dropLocal removes n's write-cache file; n.mu is held exclusively.
func (f *volumeFS) dropLocal(ino uint64, n *vnode) {
	if n.file != nil {
		n.file.Close() //nolint:errcheck // being removed
		n.file = nil
	}
	os.Remove(f.dataPath(ino)) //nolint:errcheck // absent for committed content
}

func contentEntry(n *vnode) manifest.Entry {
	size := n.Size
	return manifest.Entry{Size: &size, SHA256: n.SHA256, Blocks: n.Blocks}
}

// readRef copies block bytes [from, from+len(dst)): a sealed object not yet
// committed is read from objects/, anything else through the block cache.
func (f *volumeFS) readRef(ref blockRef, from int64, dst []byte, hint func() []blockRef) error {
	if file, err := os.Open(f.objectPath(ref.key)); err == nil {
		defer file.Close() //nolint:errcheck // read-only
		if n, err := file.ReadAt(dst, from); n == len(dst) {
			return nil
		} else if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		return fmt.Errorf("object %s is short", ref.key)
	}
	if err := f.store.ensure(ref, hint); err != nil {
		return err
	}
	err := f.store.readBlock(ref, from, dst)
	if errors.Is(err, fs.ErrNotExist) {
		// Evicted after ensure, or moved in by a commit meanwhile.
		if err = f.store.ensure(ref, hint); err == nil {
			err = f.store.readBlock(ref, from, dst)
		}
	}
	return err
}

// readCommitted reads committed content into dest at off.
func (f *volumeFS) readCommitted(entry manifest.Entry, off int64, dest []byte) (int, error) {
	end := min(off+int64(len(dest)), *entry.Size)
	done := 0
	hint := func(index int) func() []blockRef {
		return func() []blockRef {
			var refs []blockRef
			for i := index; i < refCount(entry) && len(refs) < presignBatch; i++ {
				refs = append(refs, refAt(entry, i))
			}
			return refs
		}
	}
	for pos := off; pos < end; {
		index := int(pos / manifest.BlockSize)
		ref := refAt(entry, index)
		from := pos - int64(index)*manifest.BlockSize
		chunk := min(end-pos, ref.length-from)
		if err := f.readRef(ref, from, dest[done:done+int(chunk)], hint(index)); err != nil {
			return done, err
		}
		done += int(chunk)
		pos += chunk
	}
	return done, nil
}

// copyUp opens n's write-cache file, first copying committed content into it,
// keeping its first limit bytes. A sparse copy is all holes: the blocks stay
// in the committed content until a write fills them, so the copy reads and
// writes only what changes. n.mu is held exclusively, f.treeMu not.
func (f *volumeFS) copyUp(ino uint64, n *vnode, limit int64, sparse bool) error {
	f.treeMu.Lock()
	local, entry := n.Local, contentEntry(n)
	f.treeMu.Unlock()
	if local {
		_, err := f.openLocal(ino, n)
		return err
	}
	size := min(limit, *entry.Size)
	// The copy becomes data/<ino> only once durable: a replay takes that file
	// as the content (volume_wal.go).
	file, err := os.CreateTemp(filepath.Join(f.dir, "data"), ".tmp-")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name()) //nolint:errcheck // gone after the rename
	keptSparse := false
	if sparse {
		if err = file.Truncate(size); err == nil {
			err = file.Sync()
		}
		if err == nil {
			// Only a filesystem that reports holes may keep the sparse file; a
			// whole copy is the safe fallback.
			_, keptSparse = fileExtents(file, size)
			if !keptSparse {
				if err = file.Truncate(0); err == nil {
					err = f.fillCopy(file, entry, limit)
				}
			}
		}
	} else {
		err = f.fillCopy(file, entry, limit)
	}
	if err == nil {
		err = os.Rename(file.Name(), f.dataPath(ino))
		f.wal.dataChanged()
	}
	if err != nil {
		file.Close() //nolint:errcheck // report the copy error
		return err
	}
	if n.file != nil {
		n.file.Close() //nolint:errcheck // replaced by the copy
	}
	n.file = file
	base := entry
	f.treeMu.Lock()
	n.Base, n.Dirty = nil, nil
	if base.SHA256 != "" || len(base.Blocks) > 0 {
		n.Base = &base // reuse the committed blocks a later seal finds unchanged
	}
	if keptSparse {
		n.Have = nil // every block is still committed
	} else {
		n.Have = allBlockRanges(size)
	}
	n.Local, n.SHA256, n.Blocks, n.Size = true, "", nil, size
	f.treeMu.Unlock()
	return nil
}

// fillCopy writes entry's first limit bytes into file and syncs it.
func (f *volumeFS) fillCopy(file *os.File, entry manifest.Entry, limit int64) error {
	keep := min(limit, *entry.Size)
	buf := make([]byte, min(keep, manifest.BlockSize))
	for off := int64(0); off < keep; {
		chunk := buf[:min(int64(len(buf)), keep-off)]
		if _, err := f.readCommitted(entry, off, chunk); err != nil {
			return err
		}
		if _, err := file.WriteAt(chunk, off); err != nil {
			return err
		}
		off += int64(len(chunk))
	}
	return file.Sync()
}

// copyBlock fills block i of file from base when it has a reusable digest,
// reporting whether it did; no base means the block stays a hole (zeros).
func (f *volumeFS) copyBlock(file *os.File, base *manifest.Entry, i int, size int64) (bool, error) {
	digest, ok := baseBlock(base, i, size)
	if !ok {
		return false, nil
	}
	length := manifest.BlockLength(size, i)
	buf := make([]byte, length)
	entry := manifest.Entry{Size: &length, SHA256: digest}
	if _, err := f.readCommitted(entry, 0, buf); err != nil {
		return false, err
	}
	_, err := writeAt(file, buf, int64(i)*manifest.BlockSize)
	return true, err
}

// materialize fills the blocks of n's write-cache file that a caller is
// about to touch: each block in [start, end) that the file does not Have is
// copied from Base. A block with no reusable base stays a hole (zeros). Copy
// even a block the caller overwrites whole: a failed write must leave the
// committed bytes in the file, not only in Base. n.mu is held and n.file open.
func (f *volumeFS) materialize(ino uint64, n *vnode, start, end int64) error {
	if end <= start {
		return nil
	}
	n.cmu.Lock()
	defer n.cmu.Unlock()
	f.treeMu.Lock()
	size, base, have := n.Size, n.Base, slices.Clone(n.Have)
	f.treeMu.Unlock()
	for i := int(start / manifest.BlockSize); i < int((end+manifest.BlockSize-1)/manifest.BlockSize); i++ {
		if blockDirty(have, i) {
			continue
		}
		blockStart := int64(i) * manifest.BlockSize
		if blockStart < size {
			if _, err := f.copyBlock(n.file, base, i, size); err != nil {
				return err
			}
		}
		f.treeMu.Lock()
		n.Have = addBlockRange(n.Have, blockRange{Start: i, End: i + 1})
		f.treeMu.Unlock()
	}
	return nil
}

// materializeAll fills every block of n's write-cache file from Base; a
// block Base cannot supply stays a hole and is marked Have anyway (zeros).
func (f *volumeFS) materializeAll(ino uint64, n *vnode) error {
	f.treeMu.Lock()
	size := n.Size
	f.treeMu.Unlock()
	return f.materialize(ino, n, 0, size)
}

// materializeDirty copies the base of each dirty block the write-cache file
// does not Have yet, so a seal reading the file hashes its content. Write,
// truncate and fallocate normally leave every dirty block there; this keeps a
// seal correct if a path missed one. n.mu is held exclusively.
func (f *volumeFS) materializeDirty(n *vnode, file *os.File, size int64, base *manifest.Entry, dirty, have []blockRange) error {
	for i := range max(manifest.BlockCount(size), 1) {
		if !blockDirty(dirty, i) || blockDirty(have, i) || int64(i)*manifest.BlockSize >= size {
			continue
		}
		copied, err := f.copyBlock(file, base, i, size)
		if err != nil {
			return err
		}
		if copied {
			f.treeMu.Lock()
			n.Have = addBlockRange(n.Have, blockRange{Start: i, End: i + 1})
			f.treeMu.Unlock()
		}
	}
	return nil
}

// Sealed is a Volume's state for a commit (runtime.md §17).
type Sealed struct {
	Base      string `json:"base,omitempty"`
	Upload    string `json:"upload,omitempty"`
	UploadSeq uint64 `json:"upload_seq,omitempty"`
	Seq       uint64 `json:"seq"`
	Dirty     bool   `json:"dirty"`
	// Manifest is the whole tree, set only when Dirty.
	Manifest *generation.Manifest `json:"manifest,omitempty"`
	// Pending are the sealed objects of earlier and this seal that no
	// committed Generation holds yet: what the store may lack.
	Pending []string `json:"pending,omitempty"`
}

// maxSealWorkers is defaults.md "卷提交并行处理的文件数": hashing is
// CPU-bound, so a seal hashes on every CPU but at most 8, leaving the rest to
// the Node's Sandboxes.
const maxSealWorkers = 8

// sealSlots bounds hashing across every Volume on the Node.
var sealSlots = make(chan struct{}, max(min(runtime.NumCPU(), maxSealWorkers), 1))

// hashing runs as a seal hashes each block of a frozen file, holding its
// content lock; a test holds one there.
var hashing = func(uint64) {}

// seal returns the whole tree as a Generation, as of one point in time
// (runtime.md §17). Under the tree lock it walks the tree and freezes the
// dirty files; outside it, they are hashed into CAS objects in parallel,
// each under its own content lock, so a write waits only for its own
// frozen file, and hashes it itself if no worker has begun. A clean copy a
// seal finds has gone a commit unwritten and is dropped. taken, if set, runs
// once the point in time is taken, before the hashing.
func (f *volumeFS) seal(taken func()) (Sealed, error) {
	f.sealMu.Lock()
	defer f.sealMu.Unlock()
	// A dirty tree's seal starts a log segment, created off the tree lock.
	f.treeMu.Lock()
	dirty := f.st.Seq != f.st.CommittedSeq
	nextN := f.wal.curN + 1
	f.treeMu.Unlock()
	var next *os.File
	if dirty {
		var err error
		if next, err = f.wal.create(nextN); err != nil {
			return Sealed{}, err
		}
	}
	f.treeMu.Lock()
	if f.paused {
		f.treeMu.Unlock()
		return Sealed{}, ErrHandedOver
	}
	out := Sealed{Base: f.st.Base, Upload: f.st.Upload, UploadSeq: f.st.UploadSeq, Seq: f.st.Seq,
		Dirty: f.st.Seq != f.st.CommittedSeq}
	var clean []sealItem
	var frozen []*frozenFile
	for ino, n := range f.st.Nodes {
		if n.Local && !n.contentDirty() {
			clean = append(clean, sealItem{ino: ino, n: n})
		}
	}
	var m generation.Manifest
	var inos []uint64
	var base walBase
	if out.Dirty {
		m, frozen, inos = f.snapshot()
		if next != nil {
			f.wal.cur, f.wal.curN = next, nextN
			base = f.base(m, inos)
		}
	}
	f.treeMu.Unlock()
	if taken != nil {
		taken()
	}
	var g errgroup.Group
	g.SetLimit(min(runtime.NumCPU(), maxSealWorkers))
	for _, z := range frozen {
		g.Go(func() error {
			sealSlots <- struct{}{}
			defer func() { <-sealSlots }()
			if err := f.hash(z); err != nil {
				return fmt.Errorf("seal %d: %w", z.ino, err)
			}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return Sealed{}, err
	}
	// The objects and clean copies a checkpoint names are durable before it:
	// one flush of the filesystem, not one fsync each (a device flush apiece).
	if out.Dirty {
		if err := syncFS(f.dir); err != nil {
			return Sealed{}, err
		}
	}
	// A clean copy goes once a durable checkpoint names its digests: this
	// seal's, or the committed tree's when nothing changed since.
	checkpoint := out.Dirty && next != nil
	if checkpoint {
		if err := f.checkpoint(nextN, base); err != nil {
			return Sealed{}, err
		}
	}
	if checkpoint || !out.Dirty {
		for _, c := range clean {
			g.Go(func() error { f.dropClean(c.ino, c.n); return nil })
		}
		g.Wait() //nolint:errcheck // drops report nothing
	}
	if !out.Dirty {
		return out, nil
	}
	// Sockets are not committed (runtime.md §17); the checkpoint above keeps them.
	m.Entries = slices.DeleteFunc(m.Entries, func(e generation.Entry) bool { return e.Type == typeSocket })
	normalized, err := generation.Normalize(m)
	if err != nil {
		return Sealed{}, err
	}
	out.Manifest = &normalized
	for digest := range f.st.Pending {
		out.Pending = append(out.Pending, digest)
	}
	sort.Strings(out.Pending)
	return out, nil
}

// sealItem is a clean copy a seal drops.
type sealItem struct {
	ino uint64
	n   *vnode
}

// frozenFile is a file a seal froze, to hash into its entry in the seal's
// manifest. The first to need the hash, a seal worker or a change waiting
// for the file, runs it, once; the others wait for it.
type frozenFile struct {
	ino   uint64
	n     *vnode
	entry *manifest.Entry
	seq   uint64 // the seal's Seq, the tag its objects get in Pending
	once  sync.Once
	err   error
}

// hash hashes z unless that has begun, and waits for it; no lock is held.
func (f *volumeFS) hash(z *frozenFile) error {
	z.once.Do(func() { z.err = f.sealFile(z.ino, z.n, z.entry, z.seq) })
	return z.err
}

// dropClean drops n's clean copy unless it was written meanwhile; its reads
// go back to the block cache. An unlinked file keeps its copy: no Generation
// may hold its objects.
func (f *volumeFS) dropClean(ino uint64, n *vnode) {
	n.mu.Lock()
	defer n.mu.Unlock()
	f.treeMu.Lock()
	drop := f.st.Nodes[ino] == n && n.Local && !n.contentDirty() && n.Nlink > 0
	if drop {
		n.Local, n.Base, n.Have, n.Dirty = false, nil, nil, nil
	}
	f.treeMu.Unlock()
	if drop {
		f.dropLocal(ino, n)
	}
}

// snapshot walks the tree into a manifest with f.treeMu held, freezing each
// dirty file; its entry gets its content once hashed. FIFOs and sockets are
// in it; inos are the entries' inodes.
func (f *volumeFS) snapshot() (generation.Manifest, []*frozenFile, []uint64) {
	m := generation.Manifest{Kind: generation.KindTree}
	var inos []uint64
	var dirty []*frozenFile
	var at []int // dirty's entries, as indexes while the walk appends
	first := map[uint64]string{}
	var walk func(ino uint64, prefix string)
	walk = func(ino uint64, prefix string) {
		kids := append([]dirent(nil), f.st.Nodes[ino].Kids...)
		sort.Slice(kids, func(i, j int) bool { return kids[i].Name < kids[j].Name })
		for _, k := range kids {
			n := f.st.Nodes[k.Ino]
			path := prefix + k.Name
			e := generation.Entry{Entry: manifest.Entry{Path: path, Type: n.Type}}
			inos = append(inos, k.Ino)
			switch n.Type {
			case manifest.TypeFile:
				if target, ok := first[k.Ino]; ok {
					e.Type, e.Target = generation.TypeHardlink, target
					m.Entries = append(m.Entries, e)
					continue
				}
				first[k.Ino] = path
				if n.contentDirty() {
					n.frozen = &frozenFile{ino: k.Ino, n: n, seq: f.st.Seq}
					dirty = append(dirty, n.frozen)
					at = append(at, len(m.Entries))
				} else {
					size := n.Size
					e.Size, e.SHA256, e.Blocks = &size, n.SHA256, n.Blocks
				}
			case manifest.TypeSymlink:
				e.Target = n.Target
			}
			e.Mode, e.UID, e.GID, e.Mtime = n.Mode, n.UID, n.GID, n.Mtime
			if len(n.Xattrs) > 0 {
				e.Xattrs = maps.Clone(n.Xattrs) // read after f.treeMu is released
			}
			m.Entries = append(m.Entries, e)
			if n.isDir() {
				walk(k.Ino, path+"/")
			}
		}
	}
	walk(rootID, "")
	for i, z := range dirty {
		z.entry = &m.Entries[at[i]].Entry
	}
	return m, dirty, inos
}

// sealFile hashes frozen file n into objects/, points n and its manifest
// entry e at them and thaws n. The write-cache file stays as a clean copy,
// so the next write copies nothing.
func (f *volumeFS) sealFile(ino uint64, n *vnode, e *manifest.Entry, seq uint64) error {
	defer func() {
		f.treeMu.Lock()
		n.frozen = nil
		f.treeMu.Unlock()
	}()
	// The content lock exclusively first: changes that began before the
	// freeze end, and n's file is opened and cut to size. Every later change
	// waits for the thaw, so the hash needs the lock only shared and reads
	// of n go on meanwhile.
	n.mu.Lock()
	f.treeMu.Lock()
	size, base, dirty, have := n.Size, n.Base, slices.Clone(n.Dirty), slices.Clone(n.Have)
	f.treeMu.Unlock()
	file, err := f.openLocal(ino, n)
	if err == nil {
		var info os.FileInfo
		if info, err = file.Stat(); err == nil && info.Size() != size {
			err = file.Truncate(size)
		}
		if err == nil {
			err = f.materializeDirty(n, file, size, base, dirty, have)
		}
	}
	n.mu.Unlock()
	if err != nil {
		return err
	}
	n.mu.RLock()
	defer n.mu.RUnlock()
	// shortcut: a seal failing partway leaves the objects it wrote in objects/
	// outside Pending until the mount is torn down, add them to Pending as
	// they are written if failed seals start filling the disk.
	objects := map[string]uint64{}
	var blocks []string
	for i := range max(manifest.BlockCount(size), 1) {
		if !blockDirty(dirty, i) {
			// Untouched since the interval began: reuse the base digest, with
			// no read, hash or object.
			if digest, ok := baseBlock(base, i, size); ok {
				blocks = append(blocks, digest)
				continue
			}
		}
		hashing(ino)
		length := int64(0)
		if size > 0 {
			length = manifest.BlockLength(size, i)
		}
		digest, err := f.writeObject(io.NewSectionReader(file, int64(i)*manifest.BlockSize, length))
		if err != nil {
			return err // n.Base and n.Dirty stay: the next seal retries
		}
		objects[digest] = seq
		blocks = append(blocks, digest)
	}
	f.treeMu.Lock()
	if f.st.Pending == nil {
		f.st.Pending = map[string]uint64{}
	}
	maps.Copy(f.st.Pending, objects)
	if size > manifest.BlockSize {
		n.Blocks, n.SHA256 = blocks, manifest.FileAddress(blocks)
	} else {
		n.Blocks, n.SHA256 = nil, blocks[0]
	}
	n.Base = &manifest.Entry{Size: &size, SHA256: n.SHA256, Blocks: n.Blocks}
	n.Dirty = nil
	e.Size, e.SHA256, e.Blocks = &size, n.SHA256, n.Blocks
	f.treeMu.Unlock()
	return nil
}

func (f *volumeFS) writeObject(r io.Reader) (string, error) {
	tmp, err := os.CreateTemp(filepath.Join(f.dir, "objects"), ".tmp-")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name()) //nolint:errcheck // gone after the rename
	sum := sha256.New()
	// Not synced here: the seal syncs the filesystem before its checkpoint.
	if _, err = io.Copy(io.MultiWriter(tmp, sum), r); err != nil {
		tmp.Close() //nolint:errcheck // report the copy error
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	digest := hex.EncodeToString(sum.Sum(nil))
	return digest, os.Rename(tmp.Name(), f.objectPath(digest))
}

// setUpload records a CommitGeneration about to be sent for the seal at seq,
// durably: after a crash the commit resumes with it.
func (f *volumeFS) setUpload(upload string, seq uint64) error {
	f.treeMu.Lock()
	if f.paused {
		f.treeMu.Unlock()
		return ErrHandedOver
	}
	f.st.Upload, f.st.UploadSeq = upload, seq
	f.appendLog(walRecord{Commit: &walCommit{Upload: upload, Seq: seq}})
	f.treeMu.Unlock()
	return f.flushLog()
}

// moveObject moves a sealed object into the block cache; a test makes one
// slow.
var moveObject = os.Rename

// committed makes generationID the base. An empty id only clears a pending
// upload that was refused. Sealed objects move into the block cache: they
// are now the store's. The moves hold sealMu, which guards Pending, not the
// tree lock.
func (f *volumeFS) committed(generationID string, seq uint64) error {
	f.sealMu.Lock()
	defer f.sealMu.Unlock()
	f.treeMu.Lock()
	if f.paused {
		f.treeMu.Unlock()
		return ErrHandedOver
	}
	f.st.Upload, f.st.UploadSeq = "", 0
	if generationID != "" {
		f.st.Base = generationID
		f.st.CommittedSeq = max(f.st.CommittedSeq, seq)
	}
	f.appendLog(walRecord{Commit: &walCommit{Upload: generationID, Seq: seq, Done: true}})
	f.treeMu.Unlock()
	if err := f.flushLog(); err != nil {
		return err
	}
	if generationID == "" {
		return nil
	}
	for digest, tag := range f.st.Pending {
		// A later seal's objects are not in this commit's upload: moving them
		// out of objects/ would lose them, since Pending no longer names them.
		if tag > seq {
			continue
		}
		// shortcut: rename needs objects/ and the block cache on one file
		// system (both are under the data root), copy instead if they split.
		if err := moveObject(f.objectPath(digest), f.store.path(digest)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		delete(f.st.Pending, digest)
	}
	return nil
}

func (f *volumeFS) changed(n *vnode) {
	f.st.Seq++
	n.Ctime = now()
}

// dirtyContent turns a clean copy dirty, keeping the content it had as the
// base of the interval unless it already has one. f.treeMu is held.
func (f *volumeFS) dirtyContent(n *vnode) {
	if n.Base == nil && (n.SHA256 != "" || len(n.Blocks) > 0) {
		base := contentEntry(n)
		n.Base = &base
	}
	n.SHA256, n.Blocks = "", nil
}

// wrote records a change of n's content in bytes [start, end): a clean copy
// is dirty again, and only the blocks in that span must be hashed by the next
// seal; the rest reuse the base digests. The first change of a clean interval
// keeps its content as the base.
func (f *volumeFS) wrote(n *vnode, start, end int64) {
	f.dirtyContent(n)
	f.changed(n)
	if end > start {
		n.Dirty = addBlockRange(n.Dirty, blockRange{
			Start: int(start / manifest.BlockSize),
			End:   int((end + manifest.BlockSize - 1) / manifest.BlockSize),
		})
	}
}

func (f *volumeFS) statfs(out *fuse.StatfsOut) {
	var s syscall.Statfs_t
	if syscall.Statfs(f.dir, &s) == nil {
		out.Blocks, out.Bfree, out.Bavail, out.Bsize = s.Blocks, s.Bfree, s.Bavail, uint32(s.Bsize)
		out.Frsize = uint32(s.Bsize)
	}
	f.treeMu.Lock()
	out.Files = uint64(len(f.st.Nodes))
	f.treeMu.Unlock()
	out.Ffree, out.NameLen = 1<<32, nameMax
}
