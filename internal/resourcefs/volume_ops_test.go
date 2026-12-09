package resourcefs

import (
	"os"
	"syscall"
	"testing"

	"github.com/hanwen/go-fuse/v2/fuse"
	"golang.org/x/sys/unix"
)

func (v vol) fallocate(path string, mode uint32, off, length int) fuse.Status {
	v.t.Helper()
	return v.f.Fallocate(nil, &fuse.FallocateIn{InHeader: hdr(v.ino(path)), Mode: mode, Offset: uint64(off), Length: uint64(length)})
}

func (v vol) stat(path string) fuse.Attr {
	v.t.Helper()
	var out fuse.AttrOut
	v.check("stat "+path, v.f.GetAttr(nil, &fuse.GetAttrIn{InHeader: hdr(v.ino(path))}, &out))
	return out.Attr
}

// Each fallocate mode §17 supports changes the bytes and size as on a local
// file system, and the commit has them; the rest are refused.
func TestVolumeFallocateModes(t *testing.T) {
	v, _ := newTestVolume(t)
	v.create("d", "ab")
	v.create("p", "abcdef")
	v.create("z", "abc")
	v.create("zk", "abcdef")
	for _, c := range []struct {
		path      string
		mode      uint32
		off, n    int
		want      string
		wantBytes int
	}{
		{"d", 0, 0, 4, "ab\x00\x00", 4},
		{"docs/a.txt", unix.FALLOC_FL_KEEP_SIZE, 0, 8192, "alpha", 5}, // a committed file, copied up
		{"p", unix.FALLOC_FL_PUNCH_HOLE | unix.FALLOC_FL_KEEP_SIZE, 1, 2, "a\x00\x00def", 6},
		{"z", unix.FALLOC_FL_ZERO_RANGE, 2, 4, "ab\x00\x00\x00\x00", 6},
		{"zk", unix.FALLOC_FL_ZERO_RANGE | unix.FALLOC_FL_KEEP_SIZE, 4, 10, "abcd\x00\x00", 6},
	} {
		v.check("fallocate "+c.path, v.fallocate(c.path, c.mode, c.off, c.n))
		if got := v.read(c.path, 0, 100); got != c.want {
			t.Errorf("%s after fallocate mode %#x reads %q, want %q", c.path, c.mode, got, c.want)
		}
		if a := v.stat(c.path); a.Size != uint64(c.wantBytes) {
			t.Errorf("%s after fallocate mode %#x has size %d, want %d", c.path, c.mode, a.Size, c.wantBytes)
		}
	}
	for _, mode := range []uint32{unix.FALLOC_FL_COLLAPSE_RANGE, unix.FALLOC_FL_INSERT_RANGE, unix.FALLOC_FL_PUNCH_HOLE} {
		if st := v.fallocate("d", mode, 0, 4096); st != fuse.Status(syscall.EOPNOTSUPP) {
			t.Errorf("fallocate mode %#x = %v, want EOPNOTSUPP", mode, st)
		}
	}
	_, lines := v.seal()
	for _, want := range []string{
		"d file 644  " + digest([]byte("ab\x00\x00")),
		"docs/a.txt file 644  " + digest([]byte("alpha")),
		"p file 644  " + digest([]byte("a\x00\x00def")),
		"z file 644  " + digest([]byte("ab\x00\x00\x00\x00")),
		"zk file 644  " + digest([]byte("abcd\x00\x00")),
	} {
		if !contains(lines, want) {
			t.Errorf("the sealed tree lacks %q", want)
		}
	}
}

func (v vol) exchange(from, to string) fuse.Status {
	v.t.Helper()
	fd, fn := split(from)
	td, tn := split(to)
	return v.f.Rename(nil, &fuse.RenameIn{InHeader: hdr(v.ino(fd)), Newdir: v.ino(td), Flags: unix.RENAME_EXCHANGE}, fn, tn)
}

// RENAME_EXCHANGE swaps two names, of files, of a directory and a file, and
// across directories; each keeps its inode.
func TestVolumeRenameExchange(t *testing.T) {
	v, _ := newTestVolume(t)
	v.create("one", "1")
	v.create("two", "2")
	v.mkdir("dir")
	v.create("dir/inner", "in")
	one, dir := v.ino("one"), v.ino("dir")

	v.check("exchange files", v.exchange("one", "two"))
	if v.read("one", 0, 10) != "2" || v.read("two", 0, 10) != "1" || v.ino("two") != one {
		t.Fatal("the files were not swapped")
	}
	v.check("exchange dir and file", v.exchange("dir", "two"))
	if v.ino("two") != dir || v.ino("dir") != one || v.read("two/inner", 0, 10) != "in" {
		t.Fatal("the directory and the file were not swapped")
	}
	v.check("exchange across dirs", v.exchange("two/inner", "docs/a.txt"))
	if v.read("two/inner", 0, 10) != "alpha" || v.read("docs/a.txt", 0, 10) != "in" {
		t.Fatal("the files in two directories were not swapped")
	}
	v.check("exchange a dir across dirs", v.exchange("two", "docs/a.txt"))
	if a := v.stat("docs"); a.Nlink != 3 {
		t.Errorf("docs nlink = %d after a directory was swapped into it, want 3", a.Nlink)
	}
	if a := v.stat(""); a.Nlink != 3 {
		t.Errorf("root nlink = %d after a directory was swapped out of it, want 3", a.Nlink)
	}
	v.check("swap it back", v.exchange("two", "docs/a.txt"))
	if st := v.exchange("one", "missing"); st != fuse.ENOENT {
		t.Errorf("exchange with a missing name = %v, want ENOENT", st)
	}
	if st := v.f.Rename(nil, &fuse.RenameIn{InHeader: hdr(rootID), Newdir: rootID, Flags: unix.RENAME_WHITEOUT}, "one", "x"); st != fuse.EINVAL {
		t.Errorf("RENAME_WHITEOUT = %v, want EINVAL", st)
	}
	_, lines := v.seal()
	for _, want := range []string{
		"dir file 644  " + digest([]byte("1")),
		"one file 644  " + digest([]byte("2")),
		"two dir 755 ",
		"two/inner file 644  " + digest([]byte("alpha")),
		"docs/a.txt file 644  " + digest([]byte("in")),
	} {
		if !contains(lines, want) {
			t.Errorf("the sealed tree lacks %q:\n%v", want, lines)
		}
	}
}

// tmpfile opens an O_TMPFILE in dir and writes data to it; it returns its
// inode, which the kernel holds as an open file does.
func (v vol) tmpfile(dir, data string) uint64 {
	v.t.Helper()
	var out fuse.CreateOut
	v.check("tmpfile in "+dir, v.f.Tmpfile(nil, &fuse.CreateIn{InHeader: hdr(v.ino(dir)), Mode: 0o600}, &out))
	if out.Nlink != 0 {
		v.t.Fatalf("a tmpfile has nlink %d", out.Nlink)
	}
	_, st := v.f.Write(nil, &fuse.WriteIn{InHeader: hdr(out.NodeId)}, []byte(data))
	v.check("write tmpfile", st)
	return out.NodeId
}

// An O_TMPFILE has no name and is not committed until linkat names it; one
// never named is freed, with its write-cache file, once its last open file
// goes.
func TestVolumeTmpfile(t *testing.T) {
	v, _ := newTestVolume(t)
	named := v.tmpfile("docs", "kept")
	unnamed := v.tmpfile("docs", "dropped")
	if _, lines := v.seal(); contains(lines, "docs/kept file 600  "+digest([]byte("kept"))) || len(lines) != 6 {
		t.Fatalf("an unnamed tmpfile is in the tree:\n%v", lines)
	}

	var out fuse.EntryOut
	v.check("linkat", v.f.Link(nil, &fuse.LinkIn{InHeader: hdr(v.ino("docs")), Oldnodeid: named}, "kept", &out))
	if out.Nlink != 1 || v.read("docs/kept", 0, 10) != "kept" {
		t.Fatalf("the linked tmpfile has nlink %d and reads %q", out.Nlink, v.read("docs/kept", 0, 10))
	}
	v.f.Forget(named, 1)
	v.f.Forget(unnamed, 1)
	if _, ok := v.f.st.Nodes[unnamed]; ok {
		t.Fatal("the unnamed tmpfile outlived its last reference")
	}
	v.fsyncdir("")
	if _, err := os.Stat(v.f.dataPath(unnamed)); !os.IsNotExist(err) {
		t.Fatal("the unnamed tmpfile's write-cache file stayed")
	}
	_, lines := v.seal()
	if !contains(lines, "docs/kept file 600  "+digest([]byte("kept"))) || len(lines) != 7 {
		t.Fatalf("the sealed tree is not the head plus the linked tmpfile:\n%v", lines)
	}
}

func (v vol) copyRange(from string, offIn int, to string, offOut, n int) uint32 {
	v.t.Helper()
	got, st := v.f.CopyFileRange(nil, &fuse.CopyFileRangeIn{InHeader: hdr(v.ino(from)), OffIn: uint64(offIn),
		NodeIdOut: v.ino(to), OffOut: uint64(offOut), Len: uint64(n)})
	v.check("copy_file_range "+from+" to "+to, st)
	return got
}

// copy_file_range is a read then a write: from a committed file across its
// blocks, within a written file, and short at the source's end.
func TestVolumeCopyFileRange(t *testing.T) {
	v, _ := newTestVolume(t)
	big := pattern(9<<20, 3)
	v.create("dst", "0123456789")
	if n := v.copyRange("big", 4<<20-3, "dst", 2, 6); n != 6 {
		t.Fatalf("copied %d bytes across a block boundary, want 6", n)
	}
	want := "01" + string(big[4<<20-3:4<<20+3]) + "89"
	if got := v.read("dst", 0, 100); got != want {
		t.Fatalf("dst reads %q, want %q", got, want)
	}
	if n := v.copyRange("docs/a.txt", 3, "dst", 12, 100); n != 2 {
		t.Fatalf("copied %d bytes from 2 before the end, want 2", n)
	}
	want = want[:10] + "\x00\x00ha"
	if got := v.read("dst", 0, 100); got != want {
		t.Fatalf("dst reads %q after a copy past its end, want %q", got, want)
	}
	if n := v.copyRange("docs/a.txt", 5, "dst", 0, 10); n != 0 {
		t.Fatalf("copied %d bytes from the source's end, want 0", n)
	}
	if _, lines := v.seal(); !contains(lines, "dst file 644  "+digest([]byte(want))) {
		t.Fatalf("the sealed tree lacks the copied bytes:\n%v", lines)
	}
}

func (v vol) seek(path string, off int, whence uint32) (int, fuse.Status) {
	v.t.Helper()
	var out fuse.LseekOut
	st := v.f.Lseek(nil, &fuse.LseekIn{InHeader: hdr(v.ino(path)), Offset: uint64(off), Whence: whence}, &out)
	return int(out.Offset), st
}

// SEEK_DATA and SEEK_HOLE, and st_blocks, see a written file's holes; a
// committed file is data throughout.
func TestVolumeSparseFiles(t *testing.T) {
	v, _ := newTestVolume(t)
	size := 9 << 20
	for _, c := range []struct {
		off    int
		whence uint32
		want   int
		st     fuse.Status
	}{
		{100, unix.SEEK_DATA, 100, fuse.OK},
		{100, unix.SEEK_HOLE, size, fuse.OK},
		{size, unix.SEEK_DATA, 0, fuse.Status(syscall.ENXIO)},
		{size, unix.SEEK_HOLE, 0, fuse.Status(syscall.ENXIO)},
	} {
		if got, st := v.seek("big", c.off, c.whence); st != c.st || (st.Ok() && got != c.want) {
			t.Errorf("lseek(big, %d, %d) = %d, %v; want %d, %v", c.off, c.whence, got, st, c.want, c.st)
		}
	}
	if a := v.stat("big"); a.Blocks != uint64(size/512) {
		t.Errorf("big has %d blocks, want %d", a.Blocks, size/512)
	}

	v.create("sparse", "x")
	v.write("sparse", 1<<20, "y")
	hole, st := v.seek("sparse", 0, unix.SEEK_HOLE)
	if !st.Ok() || hole <= 0 || hole >= 1<<20 {
		t.Fatalf("lseek(sparse, 0, SEEK_HOLE) = %d, %v", hole, st)
	}
	if data, st := v.seek("sparse", hole, unix.SEEK_DATA); !st.Ok() || data != 1<<20 {
		t.Fatalf("lseek(sparse, %d, SEEK_DATA) = %d, %v; want %d", hole, data, st, 1<<20)
	}
	if end, st := v.seek("sparse", 1<<20, unix.SEEK_HOLE); !st.Ok() || end != 1<<20+1 {
		t.Fatalf("lseek(sparse, 1 MiB, SEEK_HOLE) = %d, %v; want the size", end, st)
	}
	if a := v.stat("sparse"); a.Size != 1<<20+1 || a.Blocks == 0 || a.Blocks >= 1<<20/512 {
		t.Fatalf("sparse has size %d and %d blocks: not its write-cache file's", a.Size, a.Blocks)
	}
	// The kernel caches the attributes a truncate, a lookup and a link answer.
	var attr fuse.AttrOut
	v.check("truncate", v.f.SetAttr(nil, &fuse.SetAttrIn{SetAttrInCommon: fuse.SetAttrInCommon{
		InHeader: hdr(v.ino("sparse")), Valid: fuse.FATTR_SIZE, Size: 8 << 20}}, &attr))
	var entry, link fuse.EntryOut
	h := hdr(rootID)
	v.check("lookup", v.f.Lookup(nil, &h, "sparse", &entry))
	v.check("link", v.f.Link(nil, &fuse.LinkIn{InHeader: hdr(rootID), Oldnodeid: v.ino("sparse")}, "sparse2", &link))
	for op, a := range map[string]fuse.Attr{"truncate": attr.Attr, "lookup": entry.Attr, "link": link.Attr} {
		if a.Blocks == 0 || a.Blocks >= 1<<20/512 {
			t.Errorf("%s answers %d blocks for sparse: not its write-cache file's", op, a.Blocks)
		}
	}
}

// The metadata log, the handover state and the Generation manifest are JSON,
// which replaces invalid UTF-8 with U+FFFD: a name the Volume could not read
// back is refused at creation, and so is a symlink target and an xattr name
// (runtime.md §17).
func TestVolumeRejectsNonUTF8(t *testing.T) {
	v, _ := newTestVolume(t)
	bad := "bad\xffutf8"
	h := hdr(rootID)
	var out fuse.EntryOut
	if st := v.f.Mknod(nil, &fuse.MknodIn{InHeader: h, Mode: syscall.S_IFREG | 0o644}, bad, &out); st != fuse.EINVAL {
		t.Fatalf("Mknod(%q) = %v, want EINVAL", bad, st)
	}
	if st := v.f.Symlink(nil, &h, bad, "link", &out); st != fuse.EINVAL {
		t.Fatalf("Symlink(target %q) = %v, want EINVAL", bad, st)
	}
	if st := v.f.SetXAttr(nil, &fuse.SetXAttrIn{InHeader: h}, bad, []byte("v")); st != fuse.EINVAL {
		t.Fatalf("SetXAttr(%q) = %v, want EINVAL", bad, st)
	}
	// A valid non-ASCII name still works.
	if st := v.f.Mknod(nil, &fuse.MknodIn{InHeader: h, Mode: syscall.S_IFREG | 0o644}, "文件", &out); !st.Ok() {
		t.Fatalf("Mknod(valid UTF-8) = %v", st)
	}
}
