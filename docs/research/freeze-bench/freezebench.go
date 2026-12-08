//go:build ignore

// freezebench measures a running commit's freeze (runtime.md §16) and
// checks what the host sees in the upperdir at the freeze. See
// ../running-commit-freeze-spike.md and run.sh.
//
//	freezebench gen <dir> <files> <MiB>       node_modules-like tree, no fsync (in the container)
//	freezebench vis <dir>                     unsynced writes, prints READY, keeps fds open (in the container)
//	freezebench check <dir>                   verifies vis's results in the upperdir (on the host)
//	freezebench race <dir>                    endless ordered unsynced writes (in the container)
//	freezebench racecheck <dir>               checks race's order in the upperdir, frozen (on the host)
//	freezebench freeze <cgroup> <upper> <staging> [jobs [preflush]]
//	                                          freeze, stat-scan, copy (reflink if possible), thaw (on the host);
//	                                          preflush first fdatasyncs every file, unfrozen
package main

import (
	"bytes"
	"fmt"
	"hash/fnv"
	"io"
	"io/fs"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const ficlone = 0x40049409 // FICLONE, linux/fs.h

func main() {
	a := os.Args[1:]
	var err error
	switch a[0] {
	case "gen":
		n, _ := strconv.Atoi(a[2])
		mib, _ := strconv.Atoi(a[3])
		err = gen(a[1], n, int64(mib)<<20)
	case "vis":
		err = vis(a[1])
	case "check":
		err = check(a[1])
	case "race":
		err = race(a[1])
	case "racecheck":
		err = raceCheck(a[1])
	case "freeze":
		jobs := 1
		if len(a) > 4 {
			jobs, _ = strconv.Atoi(a[4])
		}
		err = freeze(a[1], a[2], a[3], jobs, len(a) > 5 && a[5] == "preflush")
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// gen writes n files totalling size bytes, lognormal sizes (sigma 1.5, as
// node_modules: most files a few KiB, a long tail), 8 files per directory.
func gen(dir string, n int, size int64) error {
	r := rand.New(rand.NewSource(int64(n) ^ size))
	w := make([]float64, n)
	var sum float64
	for i := range w {
		w[i] = math.Exp(1.5 * r.NormFloat64())
		sum += w[i]
	}
	buf := make([]byte, 8<<20)
	r.Read(buf)
	for i := range w {
		sz := int64(w[i] / sum * float64(size))
		p := filepath.Join(dir, fmt.Sprintf("p%03d/d%04d/f%05d", i/800, i/8, i))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		f, err := os.Create(p)
		if err != nil {
			return err
		}
		for off := int64(0); off < sz; {
			k := min(sz-off, int64(len(buf)))
			s := (int64(i) * 4099) % (int64(len(buf)) - k + 1)
			if _, err := f.Write(buf[s : s+k]); err != nil {
				return err
			}
			off += k
		}
		f.Close()
	}
	return nil
}

// pat is the expected content of name: a byte stream keyed by its name.
func pat(name string, n int) []byte {
	h := fnv.New32a()
	h.Write([]byte(name))
	b := make([]byte, n)
	s := h.Sum32()
	for i := range b {
		b[i] = byte((s + uint32(i)) % 251)
	}
	return b
}

var mtime = time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)

// vis does every kind of write the commit must see, none synced, then holds
// its fds and mapping open so nothing is flushed by close or exit.
func vis(dir string) error {
	must := func(err error) {
		if err != nil {
			panic(err)
		}
	}
	os.RemoveAll(dir)
	must(os.MkdirAll(dir, 0o755))
	p := func(n string) string { return filepath.Join(dir, n) }
	must(os.WriteFile(p("small"), pat("small", 4096), 0o644))
	must(os.WriteFile(p("big"), pat("big", 64<<20), 0o644))
	var keep []any
	f, err := os.Create(p("open"))
	must(err)
	f.Write(pat("open", 1<<20))
	keep = append(keep, f)
	must(os.WriteFile(p("append"), pat("append", 4096), 0o644))
	f, err = os.OpenFile(p("append"), os.O_WRONLY|os.O_APPEND, 0)
	must(err)
	f.Write(pat("append", 8192)[4096:])
	keep = append(keep, f)
	must(os.WriteFile(p("overwrite"), bytes.Repeat([]byte{'A'}, 1<<20), 0o644))
	f, err = os.OpenFile(p("overwrite"), os.O_WRONLY, 0)
	must(err)
	f.WriteAt(bytes.Repeat([]byte{'B'}, 4096), 512<<10)
	keep = append(keep, f)
	f, err = os.Create(p("mmap"))
	must(err)
	must(f.Truncate(1 << 20))
	m, err := syscall.Mmap(int(f.Fd()), 0, 1<<20, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
	must(err)
	copy(m, pat("mmap", 1<<20))
	keep = append(keep, f, m)
	must(os.WriteFile(p("chmod"), nil, 0o644))
	must(os.Chmod(p("chmod"), 0o751))
	must(os.WriteFile(p("utimes"), nil, 0o644))
	must(os.Chtimes(p("utimes"), mtime, mtime))
	must(os.WriteFile(p("rename.src"), pat("rename", 4096), 0o644))
	must(os.Rename(p("rename.src"), p("rename")))
	must(os.WriteFile(p("unlink"), nil, 0o644))
	must(os.Remove(p("unlink")))
	must(os.WriteFile(p("trunc"), pat("trunc", 1<<20), 0o644))
	must(os.Truncate(p("trunc"), 1000))
	must(os.Symlink("small", p("symlink")))
	must(os.Mkdir(p("dir"), 0o700))
	for i := range 1000 {
		n := fmt.Sprintf("dir/s%04d", i)
		must(os.WriteFile(p(n), pat(n, 4096), 0o644))
	}
	fmt.Println("READY")
	os.Stdout.Sync()
	for {
		time.Sleep(time.Hour)
		_ = keep
	}
}

// check reports each vis expectation against the upperdir copy of dir.
func check(dir string) error {
	p := func(n string) string { return filepath.Join(dir, n) }
	bad := 0
	ok := func(name string, good bool, detail string) {
		if !good {
			bad++
			fmt.Printf("FAIL %-10s %s\n", name, detail)
		}
	}
	content := func(name, file string, want []byte) {
		got, err := os.ReadFile(p(file))
		ok(name, err == nil && bytes.Equal(got, want), fmt.Sprintf("len %d want %d err %v", len(got), len(want), err))
	}
	content("small", "small", pat("small", 4096))
	content("big", "big", pat("big", 64<<20))
	content("open", "open", pat("open", 1<<20))
	content("append", "append", pat("append", 8192))
	ow := bytes.Repeat([]byte{'A'}, 1<<20)
	copy(ow[512<<10:], bytes.Repeat([]byte{'B'}, 4096))
	content("overwrite", "overwrite", ow)
	content("mmap", "mmap", pat("mmap", 1<<20))
	st, err := os.Stat(p("chmod"))
	ok("chmod", err == nil && st.Mode().Perm() == 0o751, fmt.Sprint(st.Mode(), err))
	st, err = os.Stat(p("utimes"))
	ok("utimes", err == nil && st.ModTime().Equal(mtime), fmt.Sprint(st.ModTime(), err))
	content("rename", "rename", pat("rename", 4096))
	_, err = os.Lstat(p("rename.src"))
	ok("rename", os.IsNotExist(err), "source still there")
	_, err = os.Lstat(p("unlink"))
	ok("unlink", os.IsNotExist(err), "still there")
	content("trunc", "trunc", pat("trunc", 1<<20)[:1000])
	l, err := os.Readlink(p("symlink"))
	ok("symlink", l == "small", fmt.Sprint(l, err))
	missing := 0
	for i := range 1000 {
		n := fmt.Sprintf("dir/s%04d", i)
		if got, err := os.ReadFile(p(n)); err != nil || !bytes.Equal(got, pat(n, 4096)) {
			missing++
		}
	}
	ok("1000small", missing == 0, fmt.Sprintf("%d wrong", missing))
	fmt.Printf("check: %d failed\n", bad)
	return nil
}

// race pwrites 4 KiB records numbered 0,1,2… into a ring of 1024 slots in
// log, and after each one pwrites the count to seq and stores it in an
// mmapped page, forever, unsynced. A freeze at any moment must find in the
// upperdir every slot holding its latest record, consistent with seq and the
// mmapped count in program order.
func race(dir string) error {
	os.RemoveAll(dir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	log, _ := os.Create(filepath.Join(dir, "log"))
	seq, _ := os.Create(filepath.Join(dir, "seq"))
	mf, _ := os.Create(filepath.Join(dir, "mmap"))
	mf.Truncate(4096)
	m, err := syscall.Mmap(int(mf.Fd()), 0, 4096, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
	if err != nil {
		return err
	}
	fmt.Println("READY")
	os.Stdout.Sync()
	for k := 0; ; k++ {
		if _, err := log.WriteAt(record(k), int64(k%1024)*4096); err != nil {
			return err
		}
		seq.WriteAt([]byte(fmt.Sprintf("%012d", k+1)), 0)
		copy(m, fmt.Sprintf("%012d", k+1))
	}
}

func record(k int) []byte {
	return append(bytes.Repeat([]byte(fmt.Sprintf("%012d\n", k)), 315), make([]byte, 4096-315*13)...)
}

func raceCheck(dir string) error {
	log, err := os.ReadFile(filepath.Join(dir, "log"))
	if err != nil {
		return err
	}
	seqB, _ := os.ReadFile(filepath.Join(dir, "seq"))
	mB, _ := os.ReadFile(filepath.Join(dir, "mmap"))
	seq, _ := strconv.Atoi(string(seqB))
	mm, _ := strconv.Atoi(strings.TrimRight(string(mB[:12]), "\x00"))
	kmax := -1
	for j := 0; j+4096 <= len(log); j += 4096 {
		if k, err := strconv.Atoi(string(log[j : j+12])); err == nil && k > kmax {
			kmax = k
		}
	}
	bad := 0
	for j := 0; j < 1024 && j <= kmax; j++ {
		k := kmax - ((kmax-j)%1024+1024)%1024
		if (j+1)*4096 > len(log) || !bytes.Equal(log[j*4096:(j+1)*4096], record(k)) {
			bad++
		}
	}
	ok := bad == 0 && (kmax == seq-1 || kmax == seq) && (mm == seq || mm == seq-1)
	fmt.Printf("writes=%d seq=%d mmap=%d bad_slots=%d ok=%v\n", kmax+1, seq, mm, bad, ok)
	return nil
}

// freeze is the commit's critical section: freeze the cgroup, stat-scan the
// upperdir, copy every regular file to staging (FICLONE, else
// copy_file_range), thaw. The whole upperdir counts as changed, as on the
// first commit after start.
func freeze(cg, upper, staging string, jobs int, preflush bool) error {
	ctl := func(v string) error { return os.WriteFile(filepath.Join(cg, "cgroup.freeze"), []byte(v), 0) }
	tp := time.Now()
	if preflush { // reflink writes back a file's dirty pages first: do it before the freeze
		ch := make(chan string)
		var wg sync.WaitGroup
		for range jobs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for p := range ch {
					if f, err := os.Open(p); err == nil {
						syscall.Fdatasync(int(f.Fd()))
						f.Close()
					}
				}
			}()
		}
		filepath.WalkDir(upper, func(p string, d fs.DirEntry, err error) error {
			if err == nil && d.Type().IsRegular() {
				ch <- p
			}
			return nil
		})
		close(ch)
		wg.Wait()
	}
	t0 := time.Now()
	if err := ctl("1"); err != nil {
		return err
	}
	for {
		ev, err := os.ReadFile(filepath.Join(cg, "cgroup.events"))
		if err != nil {
			return err
		}
		if strings.Contains(string(ev), "frozen 1") {
			break
		}
		time.Sleep(50 * time.Microsecond)
	}
	t1 := time.Now()
	type ent struct {
		rel  string
		size int64
	}
	var files []ent
	var dirs []string
	var bytesN int64
	err := filepath.WalkDir(upper, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info() // lstat: what the stat table records
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(upper, path)
		switch {
		case d.IsDir():
			dirs = append(dirs, rel)
		case info.Mode().IsRegular():
			files = append(files, ent{rel, info.Size()})
			bytesN += info.Size()
		}
		return nil
	})
	if err != nil {
		ctl("0")
		return err
	}
	t2 := time.Now()
	for _, d := range dirs {
		if err := os.MkdirAll(filepath.Join(staging, d), 0o755); err != nil {
			ctl("0")
			return err
		}
	}
	var reflinks, copies atomic.Int64
	var firstErr atomic.Value
	ch := make(chan ent)
	var wg sync.WaitGroup
	for range jobs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for e := range ch {
				if err := copyFile(filepath.Join(upper, e.rel), filepath.Join(staging, e.rel), &reflinks, &copies); err != nil {
					firstErr.CompareAndSwap(nil, err)
				}
			}
		}()
	}
	for _, e := range files {
		ch <- e
	}
	close(ch)
	wg.Wait()
	t3 := time.Now()
	if err := ctl("0"); err != nil {
		return err
	}
	t4 := time.Now()
	ms := func(d time.Duration) string { return fmt.Sprintf("%.1f", float64(d.Microseconds())/1000) }
	fmt.Printf("RESULT files=%d dirs=%d MiB=%d jobs=%d reflinks=%d copies=%d preflush_ms=%s freeze_ms=%s scan_ms=%s copy_ms=%s thaw_ms=%s total_ms=%s\n",
		len(files), len(dirs), bytesN>>20, jobs, reflinks.Load(), copies.Load(), ms(t0.Sub(tp)), ms(t1.Sub(t0)), ms(t2.Sub(t1)), ms(t3.Sub(t2)), ms(t4.Sub(t3)), ms(t4.Sub(t0)))
	if e := firstErr.Load(); e != nil {
		return e.(error)
	}
	return nil
}

func copyFile(src, dst string, reflinks, copies *atomic.Int64) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer out.Close()
	// FICLONE fails with EOPNOTSUPP on ext4 and EXDEV across file systems.
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, out.Fd(), ficlone, in.Fd()); e == 0 {
		reflinks.Add(1)
		return nil
	}
	copies.Add(1)
	_, err = io.Copy(out, in) // copy_file_range
	return err
}
