package resourcefs

import (
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/hanwen/go-fuse/v2/fuse"
	"golang.org/x/sys/unix"
)

// crash drops v's daemon without a handover, as SIGKILL or a Node reboot
// does, and rebuilds the Volume from its directory (runtime.md §17
// "元数据日志").
func crash(v vol) vol {
	v.t.Helper()
	f, err := replayVolumeFS(v.f.st.Volume, v.f.dir, v.f.store, testLog())
	if err != nil {
		v.t.Fatal(err)
	}
	return vol{t: v.t, f: f}
}

func (v vol) fsync(path string) {
	v.t.Helper()
	v.check("fsync "+path, v.f.Fsync(nil, &fuse.FsyncIn{InHeader: hdr(v.ino(path))}))
}

func (v vol) fsyncdir(path string) {
	v.t.Helper()
	v.check("fsyncdir "+path, v.f.FsyncDir(nil, &fuse.FsyncIn{InHeader: hdr(v.ino(path))}))
}

func (v vol) setattr(path string, in fuse.SetAttrIn) {
	v.t.Helper()
	in.InHeader = hdr(v.ino(path))
	var out fuse.AttrOut
	v.check("setattr "+path, v.f.SetAttr(nil, &in, &out))
}

// changeTree makes one of every logged change, fsyncing as a program would.
func changeTree(v vol) {
	v.t.Helper()
	v.write("docs/a.txt", 5, "+more") // a committed file, copied up
	v.fsync("docs/a.txt")
	v.create("new", "fresh")
	v.fsync("new")
	v.unlink("keep") // one name of a hard link
	v.check("rename", v.rename("docs/a.txt", "renamed.txt"))
	v.create("tmp", "replaces the symlink")
	v.fsync("tmp")
	v.check("rename over", v.rename("tmp", "ln"))
	v.link("renamed.txt", "docs/hard")
	v.mkdir("gone")
	h := hdr(rootID)
	v.check("rmdir", v.f.Rmdir(nil, &h, "gone"))
	v.setattr("big", fuse.SetAttrIn{SetAttrInCommon: fuse.SetAttrInCommon{Valid: fuse.FATTR_MODE, Mode: 0o600}})
	v.setattr("new", fuse.SetAttrIn{SetAttrInCommon: fuse.SetAttrInCommon{Valid: fuse.FATTR_SIZE, Size: 3}})
	v.check("setxattr", v.f.SetXAttr(nil, &fuse.SetXAttrIn{InHeader: hdr(v.ino("docs"))}, "user.tag", []byte("x")))
	var out fuse.EntryOut
	v.check("mkfifo", v.f.Mknod(nil, &fuse.MknodIn{InHeader: hdr(rootID), Mode: syscall.S_IFIFO | 0o600}, "pipe", &out))
	v.fsyncdir("")
}

// changedTree is the tree changeTree leaves, sealed.
func changedTree(big []byte) []string {
	return []string{
		"big file 600  " + digestOf(big),
		"docs dir 755 ",
		"docs/hard file 644  " + digest([]byte("alpha+more")),
		"keep2 file 644  " + digest([]byte("k")),
		"ln file 644  " + digest([]byte("replaces the symlink")),
		"new file 644  " + digest([]byte("fre")),
		"pipe fifo 600 ",
		"renamed.txt hardlink 0 docs/hard",
	}
}

// checkTree compares sealed lines with want, in any order.
func checkTree(t *testing.T, got, want []string) {
	t.Helper()
	want = slices.Sorted(slices.Values(want))
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("tree:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// Every synced change survives a crash, with the inode numbers the dead
// daemon gave out, and the replayed Volume commits it.
func TestVolumeReplayKeepsSyncedChanges(t *testing.T) {
	v, _ := newTestVolume(t)
	changeTree(v)
	inos := map[string]uint64{}
	for _, path := range []string{"docs/hard", "new", "ln", "big", "docs"} {
		inos[path] = v.ino(path)
	}

	w := crash(v)
	for path, ino := range inos {
		if got := w.ino(path); got != ino {
			t.Errorf("%s is node %d after the replay, was %d", path, got, ino)
		}
	}
	if got := w.read("renamed.txt", 0, 100); got != "alpha+more" {
		t.Fatalf("renamed.txt reads %q", got)
	}
	if w.ino("pipe") == 0 {
		t.Fatal("the FIFO is gone")
	}
	s, lines := w.seal()
	if !s.Dirty || s.Base != "base-gen" {
		t.Fatalf("replayed seal = dirty %v base %q", s.Dirty, s.Base)
	}
	checkTree(t, lines, changedTree(pattern(9<<20, 3)))
}

// A crash while a seal hashes keeps every synced change, those before the
// seal and those after it.
func TestVolumeReplayDuringSealKeepsSyncedChanges(t *testing.T) {
	v, _ := newTestVolume(t)
	data := pattern(6<<20, 9)
	v.create("large", string(data))
	v.fsync("large")
	wait, release := holdSeal(v, "large")
	sealed := make(chan struct{})
	go func() { v.f.seal(nil); close(sealed) }() //nolint:errcheck // the dead daemon's
	defer func() { release(); <-sealed }()
	wait()
	changeTree(v)

	w := crash(v)
	if got := w.read("large", 0, len(data)+1); got != string(data) {
		t.Fatalf("large reads %d bytes after the replay, want %d", len(got), len(data))
	}
	h := hdr(rootID)
	w.check("unlink large", w.f.Unlink(nil, &h, "large"))
	_, lines := w.seal()
	checkTree(t, lines, changedTree(pattern(9<<20, 3)))
}

// A crash after a seal, with its commit sent but not confirmed, resumes the
// commit: the replayed Volume has the upload, the objects it needs, and the
// changes made since the seal.
func TestVolumeReplayResumesAPendingUpload(t *testing.T) {
	v, _ := newTestVolume(t)
	changeTree(v)
	s, _ := v.seal()
	if err := v.f.setUpload("upload-1", s.Seq); err != nil {
		t.Fatal(err)
	}
	v.create("late", "after the seal")
	v.fsync("late")

	w := crash(v)
	again, lines := w.seal()
	if again.Upload != "upload-1" || again.UploadSeq != s.Seq || again.Base != "base-gen" {
		t.Fatalf("replayed seal = upload %q at %d, base %q", again.Upload, again.UploadSeq, again.Base)
	}
	checkTree(t, lines, append(changedTree(pattern(9<<20, 3)), "late file 644  "+digest([]byte("after the seal"))))
	for _, d := range s.Pending {
		if !contains(again.Pending, d) {
			t.Errorf("the replayed seal lacks pending object %s", d)
		}
	}
	if err := w.f.committed("upload-1", s.Seq); err != nil {
		t.Fatal(err)
	}
	// The replayed objects belong to no commit the log records, so the retry
	// leaves them pending; the next commit moves them.
	if _, err := os.Stat(w.f.store.path(digest([]byte("fre")))); err == nil {
		t.Fatal("the retry moved an object it did not upload")
	}
	if err := w.f.committed("gen-2", again.Seq); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(w.f.store.path(digest([]byte("fre")))); err != nil {
		t.Fatal("the next commit did not move a sealed object into the block cache")
	}
}

// After a commit, a crash replays onto the committed tree: the base is the
// new Generation, and files whose clean copies a later seal dropped read
// their committed content.
func TestVolumeReplayAfterACommit(t *testing.T) {
	v, _ := newTestVolume(t)
	changeTree(v)
	s, _ := v.seal()
	if err := v.f.setUpload("gen-2", s.Seq); err != nil {
		t.Fatal(err)
	}
	if err := v.f.committed("gen-2", s.Seq); err != nil {
		t.Fatal(err)
	}
	v.create("late", "after the commit")
	v.fsync("late")
	v.seal() // drops the clean copies of the first seal

	w := crash(v)
	if got := w.read("renamed.txt", 0, 100); got != "alpha+more" {
		t.Fatalf("renamed.txt reads %q", got)
	}
	again, lines := w.seal()
	if again.Base != "gen-2" || again.Upload != "" {
		t.Fatalf("replayed seal = base %q upload %q", again.Base, again.Upload)
	}
	checkTree(t, lines, append(changedTree(pattern(9<<20, 3)), "late file 644  "+digest([]byte("after the commit"))))
}

// A crash mid-append leaves a torn record: the replay keeps what came
// before it, and what the replayed Volume logs next survives another crash.
func TestVolumeReplayPastATornRecord(t *testing.T) {
	v, _ := newTestVolume(t)
	changeTree(v)
	segs, _ := filepath.Glob(filepath.Join(walDir(v.f.dir), "[0-9]*"))
	for _, seg := range segs {
		if filepath.Ext(seg) != "" {
			continue // a checkpoint is written whole
		}
		file, err := os.OpenFile(seg, os.O_WRONLY|os.O_APPEND, 0)
		if err != nil {
			t.Fatal(err)
		}
		file.Write([]byte{0x40, 0, 0, 0, 1, 2}) //nolint:errcheck // a torn append
		file.Close()                            //nolint:errcheck // written
	}
	w := crash(v)
	w.create("late", "after the tear")
	w.fsync("late")

	x := crash(w)
	_, lines := x.seal()
	checkTree(t, lines, append(changedTree(pattern(9<<20, 3)), "late file 644  "+digest([]byte("after the tear"))))
}

// The FUSE operations of spec #309 survive a crash once synced: a
// fallocate's size, a RENAME_EXCHANGE, an O_TMPFILE linked into the tree
// (one never linked is gone), and copy_file_range's bytes.
func TestVolumeReplayKeepsSyncedFUSEOps(t *testing.T) {
	v, _ := newTestVolume(t)
	v.create("grown", "ab")
	v.check("fallocate", v.fallocate("grown", 0, 0, 6))
	v.fsync("grown")
	v.create("kept", "abcdef")
	v.check("fallocate keep size", v.fallocate("kept", unix.FALLOC_FL_ZERO_RANGE|unix.FALLOC_FL_KEEP_SIZE, 4, 100))
	mtime := v.stat("kept").Mtimensec // logged by the fallocate, synced by the fsyncdir below
	v.mkdir("dir")
	v.check("exchange", v.exchange("dir", "docs/a.txt"))
	named := v.tmpfile("", "named")
	v.fsync("big") // syncs the tmpfile's record before its name's
	var out fuse.EntryOut
	v.check("linkat", v.f.Link(nil, &fuse.LinkIn{InHeader: hdr(rootID), Oldnodeid: named}, "named", &out))
	v.fsync("named")
	v.tmpfile("", "never named")
	v.create("copy", "")
	v.copyRange("big", 0, "copy", 0, 3)
	v.fsync("copy")
	v.fsyncdir("")
	inos := map[string]uint64{"named": named, "docs/a.txt": v.ino("docs/a.txt"), "dir": v.ino("dir")}
	nodes := len(v.f.st.Nodes)

	w := crash(v)
	for path, ino := range inos {
		if got := w.ino(path); got != ino {
			t.Errorf("%s is node %d after the replay, was %d", path, got, ino)
		}
	}
	if got := w.read("grown", 0, 100); got != "ab\x00\x00\x00\x00" {
		t.Errorf("grown reads %q after the replay", got)
	}
	if got := w.read("kept", 0, 100); got != "abcd\x00\x00" {
		t.Errorf("kept reads %q after the replay", got)
	}
	if got := w.stat("kept").Mtimensec; got != mtime {
		t.Errorf("kept's mtime is not the fallocate's after the replay")
	}
	if len(w.f.st.Nodes) != nodes-1 {
		t.Errorf("the replay has %d inodes, want %d: the unnamed tmpfile's is not freed", len(w.f.st.Nodes), nodes-1)
	}
	_, lines := w.seal()
	checkTree(t, lines, []string{
		"big file 644  " + digestOf(pattern(9<<20, 3)),
		"copy file 644  " + digest(pattern(9<<20, 3)[:3]),
		"dir file 644  " + digest([]byte("alpha")),
		"docs dir 755 ",
		"docs/a.txt dir 755 ",
		"grown file 644  " + digest([]byte("ab\x00\x00\x00\x00")),
		"keep file 644  " + digest([]byte("k")),
		"keep2 hardlink 0 keep",
		"kept file 644  " + digest([]byte("abcd\x00\x00")),
		"ln symlink 777 docs/a.txt",
		"named file 600  " + digest([]byte("named")),
	})
}

// segSize is the current segment's length.
func segSize(v vol) int64 {
	v.t.Helper()
	info, err := os.Stat(v.f.wal.segPath(v.f.wal.curN))
	if err != nil {
		v.t.Fatal(err)
	}
	return info.Size()
}

// unlinkAndForget frees path as an unlink of a file nothing holds open.
func unlinkAndForget(v vol, path string) uint64 {
	v.t.Helper()
	ino := v.ino(path)
	v.unlink(path)
	v.f.Forget(ino, math.MaxUint64)
	return ino
}

// A freed file's write-cache file goes only once its freeing is durable: a
// crash that loses an unsynced unlink still finds the file's synced content,
// and the next flush removes it.
func TestVolumeFreedFileStaysUntilItsUnlinkIsSynced(t *testing.T) {
	v, _ := newTestVolume(t)
	v.create("f", "synced")
	v.fsync("f")
	ino := unlinkAndForget(v, "f")
	if _, err := os.Stat(v.f.dataPath(ino)); err != nil {
		t.Fatalf("the write-cache file went before the unlink was synced: %v", err)
	}
	v.fsyncdir("")
	if _, err := os.Stat(v.f.dataPath(ino)); !os.IsNotExist(err) {
		t.Fatal("the write-cache file outlived the synced unlink")
	}

	w, _ := newTestVolume(t)
	w.create("f", "synced")
	w.fsync("f")
	synced := segSize(w)
	unlinkAndForget(w, "f")
	// A power cut loses the records appended since the last flush.
	if err := os.Truncate(w.f.wal.segPath(w.f.wal.curN), synced); err != nil {
		t.Fatal(err)
	}
	if got := crash(w).read("f", 0, 100); got != "synced" {
		t.Fatalf("f reads %q after a crash lost its unlink", got)
	}
}

// An fsync returns only once everything logged before it is durable, even
// when another flush has taken the log's new segment to sync.
func TestVolumeFsyncWaitsForAFlushInHand(t *testing.T) {
	v, _ := newTestVolume(t)
	v.create("f", "x")
	v.seal() // a new segment: the next flush syncs wal/
	held, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	dirSync := syncDir
	syncDir = func(dir string) error {
		once.Do(func() { close(held); <-release })
		return dirSync(dir)
	}
	t.Cleanup(func() { syncDir = dirSync })
	go v.f.flushLog() //nolint:errcheck // the flush in hand
	<-held
	done := make(chan struct{})
	go func() { v.fsyncdir(""); close(done) }()
	notYet(t, done, "an fsync returned while the segment it follows was not synced")
	close(release)
	<-done
}

// A failed append fails every fsync until a checkpoint taken after it is
// durable: that checkpoint has the change the lost record had.
func TestVolumeFailedAppendFailsFsyncsUntilACheckpoint(t *testing.T) {
	v, _ := newTestVolume(t)
	v.f.wal.cur.Close() //nolint:errcheck // the next append fails
	v.create("f", "x")
	if st := v.f.FsyncDir(nil, &fuse.FsyncIn{}); st.Ok() {
		t.Fatal("an fsync after a failed append succeeded")
	}
	v.seal()
	v.fsyncdir("")
	if got := crash(v).read("f", 0, 10); got != "x" {
		t.Fatalf("f reads %q after a crash", got)
	}
}

// A seal drops a clean copy only once its own checkpoint is durable: while
// no checkpoint names the copy's digests, the copy is the file's content.
func TestVolumeCleanCopyStaysUntilACheckpointNamesIt(t *testing.T) {
	v, _ := newTestVolume(t)
	v.create("f", "content")
	v.fsync("f")
	// Each seal's checkpoint fails: a directory holds its name.
	hashing = func(uint64) { os.Mkdir(v.f.wal.basePath(v.f.wal.curN), 0o700) } //nolint:errcheck // once per seal
	t.Cleanup(func() { hashing = func(uint64) {} })
	if _, err := v.f.seal(nil); err == nil {
		t.Fatal("the seal succeeded without its checkpoint")
	}
	v.create("g", "dirty") // the next seal hashes g, and finds f a clean copy
	v.fsync("g")
	if _, err := v.f.seal(nil); err == nil {
		t.Fatal("the seal succeeded without its checkpoint")
	}
	if got := crash(v).read("f", 0, 100); got != "content" {
		t.Fatalf("f reads %q after a crash", got)
	}
}

// A seal makes its objects and clean copies durable with one syncfs, before
// the checkpoint naming them is written; a seal with no change syncs nothing.
func TestVolumeSealSyncsTheFilesystemOnceBeforeItsCheckpoint(t *testing.T) {
	v, _ := newTestVolume(t)
	for _, name := range []string{"a", "b", "c"} {
		v.create(name, name)
	}
	var syncs []bool // per syncfs: the seal's checkpoint was there already
	fsSync := syncFS
	syncFS = func(dir string) error {
		_, err := os.Stat(v.f.wal.basePath(v.f.wal.curN))
		syncs = append(syncs, err == nil)
		return fsSync(dir)
	}
	t.Cleanup(func() { syncFS = fsSync })
	s, _ := v.seal()
	if !reflect.DeepEqual(syncs, []bool{false}) {
		t.Fatalf("a seal of 3 files synced %v (true: after its checkpoint), want one before", syncs)
	}
	if err := v.f.committed("gen-2", s.Seq); err != nil {
		t.Fatal(err)
	}
	syncs = nil
	v.seal()
	if len(syncs) != 0 {
		t.Fatalf("a seal with no change synced %d times", len(syncs))
	}
}

// An fsync with nothing new since the last one appends no record and syncs no
// segment: a regular file's size and mtime live in its write-cache file.
func TestVolumeFsyncDoesNotLogAChange(t *testing.T) {
	v, _ := newTestVolume(t)
	v.create("f", "x")
	v.fsync("f")
	before := segSize(v)
	segSync := syncSegment
	synced := 0
	syncSegment = func(file *os.File) error {
		synced++
		return segSync(file)
	}
	t.Cleanup(func() { syncSegment = segSync })
	v.fsync("f")
	if got := segSize(v); got != before {
		t.Fatalf("a second fsync appended %d bytes", got-before)
	}
	if synced != 0 {
		t.Fatalf("a second fsync synced the segment %d times", synced)
	}
}

// A crash replays a file's mtime from its write-cache file, so an explicit
// mtime survives an fsync that logs no attribute record.
func TestVolumeFsyncKeepsMtimeAcrossACrash(t *testing.T) {
	v, _ := newTestVolume(t)
	v.create("f", "x")
	want := time.Unix(1_600_000_000, 123456789)
	v.setattr("f", fuse.SetAttrIn{SetAttrInCommon: fuse.SetAttrInCommon{
		Valid: fuse.FATTR_MTIME, Mtime: uint64(want.Unix()), Mtimensec: uint32(want.Nanosecond()),
	}})
	v.fsync("f")
	got := v.stat("f")
	if got.Mtime != uint64(want.Unix()) || got.Mtimensec != uint32(want.Nanosecond()) {
		t.Fatalf("mtime is %d.%09d, want %d.%09d", got.Mtime, got.Mtimensec, want.Unix(), want.Nanosecond())
	}
	after := crash(v).stat("f")
	if after.Mtime != got.Mtime || after.Mtimensec != got.Mtimensec {
		t.Fatalf("mtime is %d.%09d after the replay, want %d.%09d", after.Mtime, after.Mtimensec, got.Mtime, got.Mtimensec)
	}
}
