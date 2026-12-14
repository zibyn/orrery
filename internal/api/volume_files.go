package api

import (
	"archive/tar"
	"context"
	"errors"
	"io"
	"net/http"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/zibyn/orrery/internal/generation"
	"github.com/zibyn/orrery/internal/manifest"
)

// volumeFileEntry is §5's FileEntry, read from a Generation manifest.
type volumeFileEntry struct {
	Path       string    `json:"path"`
	Name       string    `json:"name"`
	Type       string    `json:"type"`
	Size       int64     `json:"size"`
	Mode       uint32    `json:"mode"`
	ModTime    time.Time `json:"mod_time"`
	LinkTarget *string   `json:"link_target,omitempty"`
}

type volumeFileList struct {
	Items []volumeFileEntry `json:"items"`
}

// volumeTree is a Volume's head Generation as a path index. A Volume never
// committed is an empty directory (api.md §3).
type volumeTree struct {
	owner   string
	entries map[string]generation.Entry
}

// errVolumePath marks a path that escapes the Volume.
var errVolumePath = errors.New("path must stay inside the Volume")

// cleanLocalPath is raw cleaned, when it is lexically inside its root: no
// NUL, no ".." segment, not absolute. "" and "." name the root. A path that
// escapes is refused, never rewritten.
func cleanLocalPath(raw string) (string, bool) {
	if strings.ContainsRune(raw, 0) {
		return "", false
	}
	if raw == "" || raw == "." {
		return ".", true
	}
	for _, segment := range strings.Split(raw, "/") {
		if segment == ".." {
			return "", false
		}
	}
	// filepath.IsLocal is the same containment rule the Agent's file API
	// applies; on Linux it shares the slash separator.
	if !filepath.IsLocal(raw) {
		return "", false
	}
	return path.Clean(raw), true
}

// volumeLocalPath is a request path relative to the Volume root; a leading
// "/" names the root too. Paths that escape are refused, never rewritten.
func volumeLocalPath(raw string) (string, error) {
	rel, ok := cleanLocalPath(strings.TrimPrefix(raw, "/"))
	if !ok {
		return "", errVolumePath
	}
	return rel, nil
}

// loadVolumeTree reads the {id} Volume's head manifest for a file request,
// writing the problem itself when it cannot.
func (s *Server) loadVolumeTree(w http.ResponseWriter, r *http.Request, p *principal) (volumeTree, string, bool) {
	v, ok := s.volumeFromPath(w, r, p)
	if !ok {
		return volumeTree{}, "", false
	}
	if v.State == VolumeDeleted {
		writeProblem(w, "conflict", "the Volume is deleted")
		return volumeTree{}, "", false
	}
	rel, err := volumeLocalPath(r.URL.Query().Get("path"))
	if err != nil {
		writeProblem(w, "invalid_request", err.Error())
		return volumeTree{}, "", false
	}
	tree, err := s.readVolumeTree(r.Context(), v.OwnerID, v.HeadGenerationID)
	if err != nil {
		if errors.Is(err, errNoObjectStore) {
			writeProblem(w, "unavailable", err.Error())
		} else {
			s.internal(w, "read Volume Generation", err)
		}
		return volumeTree{}, "", false
	}
	return tree, rel, true
}

var errNoObjectStore = errors.New("object storage is not configured")

func (s *Server) readVolumeTree(ctx context.Context, owner uuid.UUID, head *uuid.UUID) (volumeTree, error) {
	tree := volumeTree{owner: owner.String(), entries: map[string]generation.Entry{}}
	if head == nil {
		return tree, nil
	}
	if s.generations == nil {
		return tree, errNoObjectStore
	}
	data, err := s.generations.GetGeneration(ctx, tree.owner, head.String())
	if err != nil {
		return tree, err
	}
	m, err := generation.Decode(data)
	if err != nil {
		return tree, err
	}
	for _, e := range m.Entries {
		tree.entries[e.Path] = e
	}
	return tree, nil
}

// lookup returns rel's entry; the root is an implicit directory.
func (t volumeTree) lookup(rel string) (generation.Entry, bool) {
	if rel == "." {
		return generation.Entry{Entry: manifest.Entry{Path: ".", Type: manifest.TypeDir}, Mode: 0o755}, true
	}
	e, ok := t.entries[rel]
	return e, ok
}

// file resolves a hard link to the file entry holding its content.
func (t volumeTree) file(e generation.Entry) generation.Entry {
	if e.Type == generation.TypeHardlink {
		if target, ok := t.entries[e.Target]; ok {
			return target
		}
	}
	return e
}

// fileTypeOther is a FIFO's type in a file listing, as the Sandbox file API
// lists anything not a file, directory or symlink.
const fileTypeOther = "other"

func (t volumeTree) fileEntry(e generation.Entry) volumeFileEntry {
	content := t.file(e)
	out := volumeFileEntry{
		Path: e.Path, Name: path.Base(e.Path), Type: e.Type,
		Mode: content.Mode & 0o777, ModTime: time.Unix(0, content.Mtime).UTC(),
	}
	switch e.Type {
	case generation.TypeHardlink:
		out.Type = manifest.TypeFile
		fallthrough
	case manifest.TypeFile:
		if content.Size != nil {
			out.Size = *content.Size
		}
	case manifest.TypeSymlink:
		target := e.Target
		out.LinkTarget = &target
	case generation.TypeFIFO:
		out.Type = fileTypeOther
	}
	return out
}

// children lists dir's direct entries in path order.
func (t volumeTree) children(dir string) []volumeFileEntry {
	items := []volumeFileEntry{}
	for p, e := range t.entries {
		parent := path.Dir(p)
		if parent == dir {
			items = append(items, t.fileEntry(e))
		}
	}
	sortFileEntries(items)
	return items
}

func sortFileEntries(items []volumeFileEntry) {
	sort.Slice(items, func(i, j int) bool { return items[i].Path < items[j].Path })
}

func (s *Server) handleListVolumeFiles(w http.ResponseWriter, r *http.Request, p *principal) {
	tree, rel, ok := s.loadVolumeTree(w, r, p)
	if !ok {
		return
	}
	e, found := tree.lookup(rel)
	if !found {
		writeProblem(w, "not_found", "no such file or directory")
		return
	}
	if e.Type != manifest.TypeDir {
		writeProblem(w, "invalid_request", "path is not a directory")
		return
	}
	writeJSON(w, http.StatusOK, volumeFileList{Items: tree.children(rel)})
}

func (s *Server) handleStatVolumeFile(w http.ResponseWriter, r *http.Request, p *principal) {
	tree, rel, ok := s.loadVolumeTree(w, r, p)
	if !ok {
		return
	}
	e, found := tree.lookup(rel)
	if !found {
		writeProblem(w, "not_found", "no such file or directory")
		return
	}
	writeJSON(w, http.StatusOK, tree.fileEntry(e))
}

// handleVolumeFileContent streams a file's objects from the owner's CAS
// over the store's internal endpoint, without a Node (api.md §3).
func (s *Server) handleVolumeFileContent(w http.ResponseWriter, r *http.Request, p *principal) {
	tree, rel, ok := s.loadVolumeTree(w, r, p)
	if !ok {
		return
	}
	e, found := tree.lookup(rel)
	if !found {
		writeProblem(w, "not_found", "no such file or directory")
		return
	}
	if e.Type != manifest.TypeFile && e.Type != generation.TypeHardlink {
		writeProblem(w, "invalid_request", "path is not a regular file")
		return
	}
	content := tree.file(e)
	f := &objectFile{ctx: r.Context(), s: s, owner: tree.owner, digests: content.Blocks, block: -1}
	if len(f.digests) == 0 {
		f.digests = []string{content.SHA256}
	}
	if content.Size != nil {
		f.size = *content.Size
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	// ServeContent answers Range (api.md §5); an object that fails mid-body
	// just ends it short, as the headers are sent.
	http.ServeContent(w, r, "", time.Time{}, f)
	if f.err != nil {
		s.log.Warn("stream Volume file", "path", rel, "error", f.err)
	}
}

// objectFile is a file entry's content as an io.ReadSeeker: a read fetches
// and verifies the whole object it falls in (a block is at most
// manifest.BlockSize), so any range costs at most one extra block per end.
type objectFile struct {
	ctx       context.Context
	s         *Server
	owner     string
	digests   []string
	size, off int64
	block     int // index of buf in digests, -1 before the first fetch
	buf       []byte
	err       error
}

func (f *objectFile) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekCurrent:
		offset += f.off
	case io.SeekEnd:
		offset += f.size
	}
	if offset < 0 {
		return 0, errors.New("seek before the start")
	}
	f.off = offset
	return offset, nil
}

func (f *objectFile) Read(p []byte) (int, error) {
	if f.off >= f.size {
		return 0, io.EOF
	}
	i, start := 0, f.off // a file of one object, legacy ones included
	if len(f.digests) > 1 {
		i, start = int(f.off/manifest.BlockSize), f.off%manifest.BlockSize
	}
	if i != f.block {
		if i >= len(f.digests) {
			return 0, io.ErrUnexpectedEOF
		}
		buf, err := f.s.generations.GetObject(f.ctx, f.owner, f.digests[i])
		if err != nil {
			f.err = err
			return 0, err
		}
		f.buf, f.block = buf, i
	}
	if start >= int64(len(f.buf)) {
		return 0, io.ErrUnexpectedEOF
	}
	n := copy(p, f.buf[start:])
	f.off += int64(n)
	return n, nil
}

// copyObjects writes a file entry's content: its one object, or its blocks
// in order.
func (s *Server) copyObjects(ctx context.Context, w io.Writer, owner string, e generation.Entry) error {
	if e.Size != nil && *e.Size == 0 {
		return nil
	}
	digests := e.Blocks
	if len(digests) == 0 {
		digests = []string{e.SHA256}
	}
	for _, digest := range digests {
		data, err := s.generations.GetObject(ctx, owner, digest)
		if err != nil {
			return err
		}
		if _, err := w.Write(data); err != nil {
			return err
		}
	}
	return nil
}

// handleVolumeArchive streams rel's subtree as tar, with names relative to
// the Volume root like the Sandbox archive.
func (s *Server) handleVolumeArchive(w http.ResponseWriter, r *http.Request, p *principal) {
	tree, rel, ok := s.loadVolumeTree(w, r, p)
	if !ok {
		return
	}
	if _, found := tree.lookup(rel); !found {
		writeProblem(w, "not_found", "no such file or directory")
		return
	}
	var entries []volumeFileEntry
	for pth, e := range tree.entries {
		if rel == "." || pth == rel || strings.HasPrefix(pth, rel+"/") {
			entries = append(entries, tree.fileEntry(e))
		}
	}
	sortFileEntries(entries)
	w.Header().Set("Content-Type", "application/x-tar")
	tw := tar.NewWriter(w)
	for _, fe := range entries {
		hdr := &tar.Header{Name: fe.Path, Mode: int64(fe.Mode), ModTime: fe.ModTime, Format: tar.FormatPAX}
		switch fe.Type {
		case manifest.TypeDir:
			hdr.Typeflag, hdr.Name = tar.TypeDir, fe.Path+"/"
		case manifest.TypeSymlink:
			hdr.Typeflag, hdr.Linkname = tar.TypeSymlink, *fe.LinkTarget
		case fileTypeOther:
			continue // FIFOs are not archived, as in the Sandbox file API
		default:
			hdr.Typeflag, hdr.Size = tar.TypeReg, fe.Size
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return
		}
		if hdr.Typeflag == tar.TypeReg {
			if err := s.copyObjects(r.Context(), tw, tree.owner, tree.file(tree.entries[fe.Path])); err != nil {
				s.log.Warn("stream Volume archive", "path", fe.Path, "error", err)
				return // the stream just ends short
			}
		}
	}
	_ = tw.Close()
}
