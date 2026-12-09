package resourcefs

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"errors"
	"hash/crc32"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/hanwen/go-fuse/v2/fuse"
	"golang.org/x/sys/unix"

	"github.com/zibyn/orrery/internal/generation"
	"github.com/zibyn/orrery/internal/manifest"
)

// The metadata log (runtime.md §17 "元数据日志"). Every tree change is
// appended, under the tree lock, to the current segment wal/<n>; appends
// only reach the page cache, and fsync and fsyncdir flush them. Segment n
// starts at a checkpoint wal/<n>.base: the tree with inode numbers as of the
// seal that opened it, written once the seal has hashed its files, so it
// names their objects. A durable checkpoint makes the segments before it
// redundant, and they are deleted.
//
// Replay takes the newest checkpoint and applies the records after it in
// order, stopping at the first torn one: the tree as of the last flush or
// later. A write-cache file data/<ino> is always the file's content and
// carries a regular file's size and mtime: a copy up is synced before it is,
// an fsync makes the file's mtime the in-memory one before syncing it, and a
// seal's clean copies and objects before the checkpoint naming them (one
// syncfs), so a crash loses unsynced writes, never content a commit or an
// fsync had.

// walName sets one directory entry: Ino 0 removes it.
type walName struct {
	Dir  uint64 `json:"dir"`
	Name string `json:"name"`
	Ino  uint64 `json:"ino,omitempty"`
}

// walNode is an inode's metadata after a change. Size is set only by a
// truncate or fallocate: a write's size is the write-cache file's. Have and
// Dirty are the blocks the write cache holds and those changed since the last
// seal: extents report a write's allocation after a crash, and a truncate or
// fallocate's logged ranges report the zero/hole blocks extents cannot.
type walNode struct {
	Ino    uint64            `json:"ino"`
	Type   string            `json:"type,omitempty"`
	Mode   uint32            `json:"mode,omitempty"`
	UID    uint32            `json:"uid,omitempty"`
	GID    uint32            `json:"gid,omitempty"`
	Mtime  int64             `json:"mtime,omitempty"`
	Ctime  int64             `json:"ctime,omitempty"`
	Xattrs map[string][]byte `json:"xattrs,omitempty"`
	Target string            `json:"target,omitempty"`
	Nlink  uint32            `json:"nlink"`
	Size   *int64            `json:"size,omitempty"`
	Have   []blockRange      `json:"have,omitempty"`
	Dirty  []blockRange      `json:"dirty,omitempty"`
}

// walCommit is a commit's progress: an upload about to be sent, or (Done)
// its outcome; a Done without Upload forgets a refused one.
type walCommit struct {
	Upload string `json:"upload,omitempty"`
	Seq    uint64 `json:"seq,omitempty"`
	Done   bool   `json:"done,omitempty"`
}

// walRecord is one change, applied whole on replay: Names, then Nodes.
type walRecord struct {
	Names  []walName  `json:"names,omitempty"`
	Nodes  []walNode  `json:"nodes,omitempty"`
	Commit *walCommit `json:"commit,omitempty"`
}

// walBase is a checkpoint: the tree as a manifest with every entry's inode
// (FIFOs and sockets included), and the counters beside it.
type walBase struct {
	Base         string             `json:"base,omitempty"`
	Upload       string             `json:"upload,omitempty"`
	UploadSeq    uint64             `json:"upload_seq,omitempty"`
	Seq          uint64             `json:"seq"`
	CommittedSeq uint64             `json:"committed_seq"`
	NextIno      uint64             `json:"next_ino"`
	Entries      []generation.Entry `json:"entries"`
	Inos         []uint64           `json:"inos"`
}

// volumeLog is a Volume's open segments. cur is appended to under the tree
// lock; the rest under mu.
type volumeLog struct {
	dir  string
	cur  *os.File
	curN int

	// flushMu runs one flush at a time: a flush that finds dirty or data
	// already taken waits until the flush that took them has synced.
	flushMu sync.Mutex
	mu      sync.Mutex
	open    map[int]*os.File
	// appended counts records appended to the open segments, and a segment
	// creation; flushed is its value at the last successful sync.
	appended uint64
	flushed  uint64
	dirty    bool // a segment was created since wal/ was synced
	data     bool // a write-cache file was created since data/ was synced
	// err is an append's failure: no flush succeeds until a checkpoint after
	// errSeg, the segment it failed in, has what the lost record had.
	err    error
	errSeg int
	// freed are inodes freed by logged records; their write-cache files go
	// once a flush has made those records durable.
	freed map[uint64]*vnode
}

func walDir(dir string) string { return filepath.Join(dir, "wal") }

func (w *volumeLog) segPath(n int) string  { return filepath.Join(w.dir, strconv.Itoa(n)) }
func (w *volumeLog) basePath(n int) string { return w.segPath(n) + ".base" }

// segments lists the segment numbers in dir, oldest first.
func segments(dir string) ([]int, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []int
	for _, e := range entries {
		if n, err := strconv.Atoi(strings.TrimSuffix(e.Name(), ".base")); err == nil && !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	slices.Sort(out)
	return out, nil
}

// create opens segment n, empty, for appending; the caller makes it cur.
func (w *volumeLog) create(n int) (*os.File, error) {
	file, err := os.OpenFile(w.segPath(n), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	w.mu.Lock()
	w.open[n], w.dirty = file, true
	w.appended++
	w.mu.Unlock()
	return file, nil
}

// openLog appends to the newest segment of an existing log.
func openLog(dir string) (*volumeLog, error) {
	w := &volumeLog{dir: walDir(dir), open: map[int]*os.File{}}
	segs, err := segments(w.dir)
	if err != nil {
		return nil, err
	}
	for _, n := range segs {
		file, err := os.OpenFile(w.segPath(n), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
		if err != nil {
			w.close()
			return nil, err
		}
		w.open[n], w.cur, w.curN = file, file, n
	}
	if w.cur == nil {
		return nil, errNoLog
	}
	// Records already in the file were not synced by the dead daemon: make the
	// first flush after a replay sync the segment.
	w.appended = 1
	return w, nil
}

func (w *volumeLog) close() {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, file := range w.open {
		file.Close() //nolint:errcheck // flushed or abandoned
	}
}

// appendLog appends r to the current segment; f.treeMu is held.
func (f *volumeFS) appendLog(r walRecord) {
	data, err := json.Marshal(r)
	if err == nil {
		frame := make([]byte, 8, 8+len(data))
		binary.LittleEndian.PutUint32(frame, uint32(len(data)))
		binary.LittleEndian.PutUint32(frame[4:], crc32.ChecksumIEEE(data))
		_, err = f.wal.cur.Write(append(frame, data...))
	}
	if err != nil {
		f.wal.mu.Lock()
		if f.wal.err == nil {
			f.wal.err = err
		}
		f.wal.errSeg = f.wal.curN
		f.wal.mu.Unlock()
		return
	}
	f.wal.mu.Lock()
	f.wal.appended++
	f.wal.mu.Unlock()
}

// node is ino's metadata for a record; an inode already freed has nlink 0.
func (f *volumeFS) node(ino uint64) walNode {
	n, ok := f.st.Nodes[ino]
	if !ok {
		if n, ok = f.freed[ino]; !ok {
			return walNode{Ino: ino}
		}
	}
	return walNode{Ino: ino, Type: n.Type, Mode: n.Mode, UID: n.UID, GID: n.GID, Mtime: n.Mtime, Ctime: n.Ctime,
		Xattrs: n.Xattrs, Target: n.Target, Nlink: n.Nlink,
		Have: slices.Clone(n.Have), Dirty: slices.Clone(n.Dirty)}
}

// logChange logs one tree change, whole: each name set (Ino 0 removes it),
// then the metadata of each inode it touched. A new tree operation calls it
// once, with f.treeMu held, after changing the tree.
func (f *volumeFS) logChange(names []walName, inos ...uint64) {
	r := walRecord{Names: names}
	for _, ino := range inos {
		r.Nodes = append(r.Nodes, f.node(ino))
	}
	f.appendLog(r)
}

// logSize logs ino's metadata with its size; f.treeMu is held.
func (f *volumeFS) logSize(ino uint64) {
	n := f.node(ino)
	if v, ok := f.st.Nodes[ino]; ok {
		size := v.Size
		n.Size = &size
	}
	f.appendLog(walRecord{Nodes: []walNode{n}})
}

// syncSegment is fsync(2) of a WAL segment; a test counts them.
var syncSegment = (*os.File).Sync

// flushLog makes every record appended so far durable, then removes the
// write-cache files of the inodes they freed; no lock is held. With nothing
// appended since the last sync it syncs no segment.
func (f *volumeFS) flushLog() error {
	w := f.wal
	w.flushMu.Lock()
	w.mu.Lock()
	appended, flushed := w.appended, w.flushed
	files := make([]*os.File, 0, len(w.open))
	for _, file := range w.open {
		files = append(files, file)
	}
	dirty, data, freed, err := w.dirty, w.data, w.freed, w.err
	w.dirty, w.data, w.freed = false, false, nil
	w.mu.Unlock()
	if appended == flushed && !dirty && !data && err == nil {
		w.flushMu.Unlock()
		f.dropFreed(freed)
		return nil
	}
	for _, file := range files {
		// A segment closed meanwhile was deleted behind a durable checkpoint.
		if serr := syncSegment(file); err == nil && !errors.Is(serr, os.ErrClosed) {
			err = serr
		}
	}
	if err == nil && dirty {
		err = syncDir(w.dir)
	}
	if err == nil && data {
		err = syncDir(filepath.Join(filepath.Dir(w.dir), "data"))
	}
	if err == nil {
		// Appends that raced the sync are past this count: the next flush
		// syncs them.
		w.mu.Lock()
		w.flushed = appended
		w.mu.Unlock()
	}
	w.flushMu.Unlock()
	if err != nil {
		w.mu.Lock()
		w.dirty, w.data = w.dirty || dirty, w.data || data
		if w.freed == nil {
			w.freed = map[uint64]*vnode{}
		}
		maps.Copy(w.freed, freed)
		w.mu.Unlock()
		return err
	}
	f.dropFreed(freed)
	return nil
}

// dataChanged notes a write-cache file created or replaced: the next flush
// syncs data/ too, so the file an fsync made durable has its name.
func (w *volumeLog) dataChanged() {
	w.mu.Lock()
	w.data = true
	w.mu.Unlock()
}

// syncDir is fsync(2) of a directory; a test holds one.
var syncDir = func(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close() //nolint:errcheck // read-only
	return d.Sync()
}

// syncFS is syncfs(2) of the filesystem holding dir; a test counts them.
var syncFS = func(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close() //nolint:errcheck // read-only
	return unix.Syncfs(int(d.Fd()))
}

// checkpoint writes segment n's checkpoint durably, then deletes the
// segments before n; f.sealMu is held, so no commit record races it.
func (f *volumeFS) checkpoint(n int, b walBase) error {
	w := f.wal
	data, err := json.Marshal(b)
	if err != nil {
		return err
	}
	// The objects it names keep their names too.
	if err := syncDir(filepath.Join(filepath.Dir(w.dir), "objects")); err != nil {
		return err
	}
	if err := writeFileSynced(w.basePath(n), data); err != nil {
		return err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.errSeg < n {
		w.err = nil
	}
	for old, file := range w.open {
		if old < n {
			file.Close() //nolint:errcheck // superseded
			delete(w.open, old)
			os.Remove(w.segPath(old))  //nolint:errcheck // a leftover is superseded too
			os.Remove(w.basePath(old)) //nolint:errcheck // absent after a failed seal
		}
	}
	return nil
}

// writeFileSynced is writeFileAtomic, durable on return.
func writeFileSynced(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) //nolint:errcheck // gone after the rename
	_, err = tmp.Write(data)
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	return syncDir(filepath.Dir(path))
}

// startLog begins a fresh log at f's tree: segment 1 and its checkpoint.
// Nothing serves f yet.
func (f *volumeFS) startLog() error {
	if err := os.RemoveAll(walDir(f.dir)); err != nil {
		return err
	}
	if err := os.MkdirAll(walDir(f.dir), 0o700); err != nil {
		return err
	}
	f.wal = &volumeLog{dir: walDir(f.dir), open: map[int]*os.File{}}
	file, err := f.wal.create(1)
	if err != nil {
		return err
	}
	f.wal.cur, f.wal.curN = file, 1
	m, frozen, inos := f.snapshot()
	for _, z := range frozen {
		z.n.frozen = nil // dirty after a handover: its write-cache file is its content
	}
	return f.checkpoint(1, f.base(m, inos))
}

// base is the checkpoint of a snapshot; f.treeMu is held or nothing runs.
func (f *volumeFS) base(m generation.Manifest, inos []uint64) walBase {
	return walBase{Base: f.st.Base, Upload: f.st.Upload, UploadSeq: f.st.UploadSeq, Seq: f.st.Seq,
		CommittedSeq: f.st.CommittedSeq, NextIno: f.st.NextIno, Entries: m.Entries, Inos: inos}
}

// errNoLog is a Volume directory without a usable log: nothing to replay.
var errNoLog = errors.New("no metadata log")

// hasLog reports whether dir holds a log a daemon without a session for the
// Volume must replay.
func hasLog(dir string) bool {
	_, err := os.Stat(walDir(dir))
	return err == nil
}

// replayVolumeFS rebuilds a Volume a dead daemon served from its directory
// (runtime.md §17 "元数据日志"): the newest checkpoint, then every record
// after it up to the first torn one. Write-cache files are matched by inode;
// a file's size and mtime are its write-cache file's, else its last logged
// ones.
func replayVolumeFS(volume, dir string, s *store, log *slog.Logger) (*volumeFS, error) {
	w := &volumeLog{dir: walDir(dir)}
	segs, err := segments(w.dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	start := -1
	var b walBase
	for i := len(segs) - 1; i >= 0 && start < 0; i-- {
		if data, err := os.ReadFile(w.basePath(segs[i])); err == nil && json.Unmarshal(data, &b) == nil {
			start = i
		}
	}
	if start < 0 {
		return nil, errNoLog
	}
	st := volumeState{Volume: volume, Base: b.Base, Upload: b.Upload, UploadSeq: b.UploadSeq,
		Seq: b.Seq, CommittedSeq: b.CommittedSeq}
	st.Nodes, st.NextIno = layOut(b.Entries, b.Inos)
	st.NextIno = max(st.NextIno, b.NextIno)
	sized := map[uint64]int64{}
	mtimed := map[uint64]int64{}
	for i, n := range segs[start:] {
		good, torn, err := replaySegment(w.segPath(n), &st, sized, mtimed)
		if err != nil {
			return nil, err
		}
		if torn {
			// Later records are not ordered after what is lost: drop them.
			if err := os.Truncate(w.segPath(n), good); err != nil {
				return nil, err
			}
			for _, later := range segs[start+i+1:] {
				os.Remove(w.segPath(later))  //nolint:errcheck // replayed past
				os.Remove(w.basePath(later)) //nolint:errcheck // absent: start is the newest
			}
			break
		}
	}
	for _, old := range segs[:start] {
		os.Remove(w.segPath(old))  //nolint:errcheck // superseded
		os.Remove(w.basePath(old)) //nolint:errcheck // superseded
	}
	f := &volumeFS{RawFileSystem: fuse.NewDefaultRawFileSystem(), dir: dir, store: s, log: log, st: st}
	if err := f.adoptFiles(sized, mtimed); err != nil {
		return nil, err
	}
	os.Remove(volumeStatePath(dir)) //nolint:errcheck // a stale handover copy
	if f.wal, err = openLog(dir); err != nil {
		return nil, err
	}
	return f, nil
}

// replaySegment applies one segment's records to st and returns how far
// they were whole, and whether a torn one ended them.
func replaySegment(path string, st *volumeState, sized, mtimed map[uint64]int64) (int64, bool, error) {
	file, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	defer file.Close() //nolint:errcheck // read-only
	r := bufio.NewReader(file)
	var good int64
	for {
		var head [8]byte
		if _, err := io.ReadFull(r, head[:]); err != nil {
			return good, err != io.EOF, nil
		}
		length := binary.LittleEndian.Uint32(head[:])
		if length > maxManifestBytes {
			return good, true, nil
		}
		data := make([]byte, length)
		if _, err := io.ReadFull(r, data); err != nil || crc32.ChecksumIEEE(data) != binary.LittleEndian.Uint32(head[4:]) {
			return good, true, nil
		}
		var rec walRecord
		if err := json.Unmarshal(data, &rec); err != nil {
			return good, true, nil
		}
		apply(st, rec, sized, mtimed)
		good += int64(len(head) + len(data))
	}
}

// apply replays one record onto st. An inode it names for the first time is
// new: a file is an empty write-cache file until data/<ino> says otherwise.
func apply(st *volumeState, r walRecord, sized, mtimed map[uint64]int64) {
	for _, name := range r.Names {
		dir, ok := st.Nodes[name.Dir]
		if !ok {
			continue
		}
		if _, exists := dir.index()[name.Name]; exists {
			dir.removeKid(name.Name)
		}
		if name.Ino != 0 {
			dir.addKid(name.Name, name.Ino)
		}
	}
	for _, m := range r.Nodes {
		n, ok := st.Nodes[m.Ino]
		if !ok {
			n = &vnode{Local: m.Type == manifest.TypeFile}
			st.Nodes[m.Ino] = n
			st.NextIno = max(st.NextIno, m.Ino+1)
		}
		n.Type, n.Mode, n.UID, n.GID, n.Mtime, n.Ctime = m.Type, m.Mode, m.UID, m.GID, m.Mtime, m.Ctime
		n.Xattrs, n.Target, n.Nlink = m.Xattrs, m.Target, m.Nlink
		n.Have, n.Dirty = m.Have, m.Dirty
		if m.Size != nil {
			sized[m.Ino] = *m.Size
		}
		mtimed[m.Ino] = m.Mtime
	}
	if c := r.Commit; c != nil {
		st.Upload, st.UploadSeq = c.Upload, c.Seq
		if c.Done {
			st.Upload, st.UploadSeq = "", 0
			if c.Upload != "" {
				st.Base, st.CommittedSeq = c.Upload, max(st.CommittedSeq, c.Seq)
			}
		}
	}
}

// adoptFiles frees the inodes no name holds, takes each surviving file's
// write-cache file as its content, size and mtime (dirty: writes after the
// last seal are not logged) and every sealed object not yet committed as
// pending.
func (f *volumeFS) adoptFiles(sized, mtimed map[uint64]int64) error {
	for ino, n := range f.st.Nodes {
		if ino != rootID && n.Nlink == 0 {
			delete(f.st.Nodes, ino)
		}
	}
	for _, sub := range []string{"data", "objects"} {
		if err := os.MkdirAll(filepath.Join(f.dir, sub), 0o700); err != nil {
			return err
		}
	}
	files, err := os.ReadDir(filepath.Join(f.dir, "data"))
	if err != nil {
		return err
	}
	hasData := make(map[uint64]bool, len(files))
	for _, e := range files {
		ino, err := strconv.ParseUint(e.Name(), 10, 64)
		n, ok := f.st.Nodes[ino]
		if err != nil || !ok || n.Type != manifest.TypeFile {
			os.Remove(filepath.Join(f.dir, "data", e.Name())) //nolint:errcheck // an orphan
			continue
		}
		file, err := os.Open(filepath.Join(f.dir, "data", e.Name()))
		if err != nil {
			return err
		}
		info, err := file.Stat()
		if err != nil {
			file.Close() //nolint:errcheck // reporting the stat error
			return err
		}
		// The checkpoint's content is the base for changes after it; a file
		// made since the checkpoint has no digest.
		base := contentEntry(n)
		extents, holey := fileExtents(file, info.Size())
		file.Close() //nolint:errcheck // read-only
		hasData[ino] = true
		if holey {
			n.Have = unionRanges(n.Have, extents)
			// Writes are not logged: what the file allocates was written since
			// the seal, and logged truncate/fallocate ranges add the zeros and
			// holes extents cannot report.
			n.Dirty = unionRanges(n.Dirty, extents)
			if base.SHA256 != "" || len(base.Blocks) > 0 {
				n.Base = &base
			} else {
				n.Base = nil
			}
		} else {
			// The filesystem cannot report holes: take the data file as whole.
			n.Base, n.Have = nil, allBlockRanges(info.Size())
			n.Dirty = allBlockRanges(info.Size())
		}
		n.Local, n.SHA256, n.Blocks = true, "", nil
		// The write-cache file is the content, so its size wins: a logged
		// truncate or fallocate size can be stale after later writes.
		n.Size = info.Size()
		n.Mtime = info.ModTime().UnixNano()
		if t := mtimed[ino]; t > n.Mtime {
			n.Mtime = t
		}
	}
	for ino, n := range f.st.Nodes {
		if hasData[ino] || n.Type != manifest.TypeFile {
			continue
		}
		if size, ok := sized[ino]; ok {
			n.Size = size
		}
		if t, ok := mtimed[ino]; ok {
			n.Mtime = t
		}
	}
	// Replayed changes are not counted as the dead daemon counted them: the
	// tree is dirty, past any sequence a commit recorded.
	f.st.Seq = max(f.st.Seq, f.st.CommittedSeq, f.st.UploadSeq) + 1
	objects, err := os.ReadDir(filepath.Join(f.dir, "objects"))
	if err != nil {
		return err
	}
	for _, e := range objects {
		path := filepath.Join(f.dir, "objects", e.Name())
		if _, err := e.Info(); err != nil || strings.HasPrefix(e.Name(), ".tmp-") {
			os.Remove(path) //nolint:errcheck // a seal's leftover
			continue
		}
		if f.st.Pending == nil {
			f.st.Pending = map[string]uint64{}
		}
		// Tagged with the promoted Seq: these objects belong to no commit the
		// log records, so the next commit moves them rather than an older
		// one's retry.
		f.st.Pending[e.Name()] = f.st.Seq
	}
	return nil
}
