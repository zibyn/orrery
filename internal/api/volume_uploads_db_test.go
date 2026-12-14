package api

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/zibyn/orrery/internal/manifest"
	"github.com/zibyn/orrery/internal/objectstore"
)

// uploadVolumeFile opens an upload for one file, marks its object uploaded and
// commits it, the way `orrery volume push` does.
func (a *volumeAPI) uploadVolumeFile(volumeID, path, content string) string {
	a.t.Helper()
	sum := sha256.Sum256([]byte(content))
	digest := hex.EncodeToString(sum[:])
	size := int64(len(content))
	body := map[string]any{
		"entries": []manifest.Entry{{Path: path, Type: manifest.TypeFile, Size: &size, SHA256: digest}},
	}
	if head := a.head(volumeID); head != nil {
		body["base_generation_id"] = *head
	}
	upload := want[uploadDTO](a.t, a.do(http.MethodPost, "/volumes/"+volumeID+"/uploads", body), http.StatusCreated)
	if len(upload.Puts) != 1 || upload.Puts[0].SHA256 != digest {
		a.t.Fatalf("puts = %+v, want one for %s", upload.Puts, digest)
	}
	a.store.put(a.user, digest)
	return want[volumeCommitDTO](a.t, a.do(http.MethodPost,
		"/volumes/"+volumeID+"/uploads/"+upload.UploadID+"/commit", nil), http.StatusCreated).GenerationID
}

func TestVolumeUploadCommitsANewHead(t *testing.T) {
	a := newVolumeAPI(t)
	v := a.createVolume("data")
	before := time.Now()
	head := a.uploadVolumeFile(v.ID, "a.txt", "hello")
	after := time.Now()

	got := want[volumeDTO](t, a.do(http.MethodGet, "/volumes/"+v.ID, nil), http.StatusOK)
	if got.HeadGenerationID == nil || *got.HeadGenerationID != head {
		t.Fatalf("head = %v, want %s", got.HeadGenerationID, head)
	}
	if got.Size != 5 || got.CommittedAt == nil {
		t.Fatalf("committed Volume = %+v", got)
	}
	tree := want[volumeManifestDTO](t, a.do(http.MethodGet, "/volumes/"+v.ID+"/manifest", nil), http.StatusOK)
	if tree.GenerationID == nil || *tree.GenerationID != head {
		t.Fatalf("manifest generation = %v, want %s", tree.GenerationID, head)
	}
	if len(tree.Entries) != 1 || tree.Entries[0].Path != "a.txt" || tree.Entries[0].Type != manifest.TypeFile ||
		tree.Entries[0].Mode != 0o644 || tree.Entries[0].UID != 0 || tree.Entries[0].GID != 0 {
		t.Fatalf("manifest entries = %+v", tree.Entries)
	}
	// The entry's mtime is the commit time (spec: Decisions).
	if mtime := tree.Entries[0].Mtime; mtime < before.UnixNano() || mtime > after.UnixNano() {
		t.Fatalf("mtime = %d, want the commit time in [%d, %d]", mtime, before.UnixNano(), after.UnixNano())
	}
}

func TestVolumeManifestNeverCommitted(t *testing.T) {
	a := newVolumeAPI(t)
	v := a.createVolume("empty")
	tree := want[volumeManifestDTO](t, a.do(http.MethodGet, "/volumes/"+v.ID+"/manifest", nil), http.StatusOK)
	if tree.GenerationID != nil || len(tree.Entries) != 0 {
		t.Fatalf("manifest of a never-committed Volume = %+v, want empty", tree)
	}
}

func (a *volumeAPI) openUpload(volumeID string, body map[string]any) uploadDTO {
	a.t.Helper()
	return want[uploadDTO](a.t, a.do(http.MethodPost, "/volumes/"+volumeID+"/uploads", body), http.StatusCreated)
}

func (a *volumeAPI) commitUpload(volumeID, uploadID string) resp {
	a.t.Helper()
	return a.do(http.MethodPost, "/volumes/"+volumeID+"/uploads/"+uploadID+"/commit", nil)
}

// The base head is the optimistic-concurrency token: an upload composed on an
// older head is refused, and a read-write Volume refuses writes while held.
func TestVolumeUploadConflicts(t *testing.T) {
	a := newVolumeAPI(t)
	v := a.createVolume("data")
	first := a.uploadVolumeFile(v.ID, "a.txt", "one")

	stale := a.openUpload(v.ID, map[string]any{
		"base_generation_id": first,
		"entries":            []manifest.Entry{{Path: "b.txt", Type: manifest.TypeFile, Size: ptr(int64(1)), SHA256: a.store.putContent(a.user, []byte("x"))}},
	})
	a.uploadVolumeFile(v.ID, "c.txt", "two")
	a.commitUpload(v.ID, stale.UploadID).want(t, http.StatusConflict)
	// A refused commit leaves no Generation manifest behind.
	if _, err := a.store.GetGeneration(a.ctx, a.user.String(), stale.UploadID); !errors.Is(err, objectstore.ErrNotFound) {
		t.Fatalf("a refused commit left a Generation manifest: %v", err)
	}

	// base_generation_id absent while the Volume has a head is a mismatch.
	digest := a.store.putContent(a.user, []byte("y"))
	a.do(http.MethodPost, "/volumes/"+v.ID+"/uploads", map[string]any{
		"entries": []manifest.Entry{{Path: "d.txt", Type: manifest.TypeFile, Size: ptr(int64(1)), SHA256: digest}},
	}).want(t, http.StatusConflict)

	// A read-write Volume held by a Sandbox refuses API writes.
	rw := a.createVolume("held")
	head := a.uploadVolumeFile(rw.ID, "keep", "k")
	sb := want[sandboxDTO](t, a.createSandbox(mountReq{rw.ID, "/data"}), http.StatusCreated)
	digest = a.store.putContent(a.user, []byte("z"))
	a.do(http.MethodPost, "/volumes/"+rw.ID+"/uploads", map[string]any{
		"base_generation_id": head,
		"entries":            []manifest.Entry{{Path: "new", Type: manifest.TypeFile, Size: ptr(int64(1)), SHA256: digest}},
	}).want(t, http.StatusConflict)
	a.stop(sb.ID)

	// A read-only Volume accepts writes while mounted.
	ro := a.createVolumeMode("shared", "ro")
	roHead := a.uploadVolumeFile(ro.ID, "keep", "r")
	want[sandboxDTO](t, a.createSandbox(mountReq{ro.ID, "/data"}), http.StatusCreated)
	a.uploadVolumeFile(ro.ID, "added", "a")
	if got := want[volumeDTO](t, a.do(http.MethodGet, "/volumes/"+ro.ID, nil), http.StatusOK); got.HeadGenerationID == nil || *got.HeadGenerationID == roHead {
		t.Fatalf("read-only head = %v, want it advanced past %s", got.HeadGenerationID, roHead)
	}
}

// A commit whose objects never landed is refused with the missing digests.
func TestVolumeUploadMissingObjects(t *testing.T) {
	a := newVolumeAPI(t)
	v := a.createVolume("data")
	sum := sha256.Sum256([]byte("never uploaded"))
	digest := hex.EncodeToString(sum[:])
	size := int64(len("never uploaded"))
	upload := a.openUpload(v.ID, map[string]any{
		"entries": []manifest.Entry{{Path: "a.txt", Type: manifest.TypeFile, Size: &size, SHA256: digest}},
	})
	if len(upload.Puts) != 1 {
		t.Fatalf("puts = %+v, want the missing object", upload.Puts)
	}
	r := a.commitUpload(v.ID, upload.UploadID)
	r.want(t, http.StatusConflict)
	var problem struct {
		Objects []struct {
			SHA256 string `json:"sha256"`
			Reason string `json:"reason"`
		} `json:"objects"`
	}
	if err := json.Unmarshal(r.body, &problem); err != nil || len(problem.Objects) != 1 ||
		problem.Objects[0].SHA256 != digest || problem.Objects[0].Reason != "missing" {
		t.Fatalf("missing objects = %s", r.body)
	}
	if got := want[volumeDTO](t, a.do(http.MethodGet, "/volumes/"+v.ID, nil), http.StatusOK); got.HeadGenerationID != nil {
		t.Fatalf("a refused commit moved the head to %v", *got.HeadGenerationID)
	}
}

// delete removes exact paths, and a directory removes everything under it.
func TestVolumeUploadDelete(t *testing.T) {
	a := newVolumeAPI(t)
	v := a.createVolume("data")
	dir := func(path string) manifest.Entry { return manifest.Entry{Path: path, Type: manifest.TypeDir} }
	file := func(path, content string) manifest.Entry {
		sum := sha256.Sum256([]byte(content))
		size := int64(len(content))
		return manifest.Entry{Path: path, Type: manifest.TypeFile, Size: &size, SHA256: hex.EncodeToString(sum[:])}
	}
	entries := []manifest.Entry{dir("a"), file("a/one", "1"), dir("a/b"), file("a/b/two", "2"), file("top", "t")}
	for _, content := range []string{"1", "2", "t"} {
		sum := sha256.Sum256([]byte(content))
		a.store.put(a.user, hex.EncodeToString(sum[:]))
	}
	upload := a.openUpload(v.ID, map[string]any{"entries": entries})
	want[volumeCommitDTO](t, a.commitUpload(v.ID, upload.UploadID), http.StatusCreated)
	if got := manifestPaths(t, a); strings.Join(got, " ") != "a a/b a/b/two a/one top" {
		t.Fatalf("committed = %v", got)
	}

	upload = a.openUpload(v.ID, map[string]any{"base_generation_id": *a.head(v.ID), "delete": []string{"a/b"}})
	want[volumeCommitDTO](t, a.commitUpload(v.ID, upload.UploadID), http.StatusCreated)
	if got := manifestPaths(t, a); strings.Join(got, " ") != "a a/one top" {
		t.Fatalf("after deleting a directory = %v", got)
	}
	upload = a.openUpload(v.ID, map[string]any{"base_generation_id": *a.head(v.ID), "delete": []string{"top"}})
	want[volumeCommitDTO](t, a.commitUpload(v.ID, upload.UploadID), http.StatusCreated)
	if got := manifestPaths(t, a); strings.Join(got, " ") != "a a/one" {
		t.Fatalf("after deleting a file = %v", got)
	}
}

// head is the Volume's current head Generation id.
func (a *volumeAPI) head(volumeID string) *string {
	a.t.Helper()
	return want[volumeDTO](a.t, a.do(http.MethodGet, "/volumes/"+volumeID, nil), http.StatusOK).HeadGenerationID
}

func manifestPaths(t *testing.T, a *volumeAPI) []string {
	t.Helper()
	var volume volumeDTO
	raw := a.do(http.MethodGet, "/volumes", nil)
	raw.want(t, http.StatusOK)
	var list volumeList
	if err := json.Unmarshal(raw.body, &list); err != nil || len(list.Items) != 1 {
		t.Fatalf("list Volumes = %s", raw.body)
	}
	volume = list.Items[0]
	tree := want[volumeManifestDTO](t, a.do(http.MethodGet, "/volumes/"+volume.ID+"/manifest", nil), http.StatusOK)
	paths := make([]string, 0, len(tree.Entries))
	for _, entry := range tree.Entries {
		paths = append(paths, entry.Path)
	}
	return paths
}

// Entry and delete paths are relative and clean; types are file, dir or
// symlink, and a large file is split into 4 MiB blocks.
func TestVolumeUploadPathRules(t *testing.T) {
	a := newVolumeAPI(t)
	v := a.createVolume("data")
	digest := a.store.putContent(a.user, []byte("x"))
	file := func(path string, size int64) manifest.Entry {
		return manifest.Entry{Path: path, Type: manifest.TypeFile, Size: &size, SHA256: digest}
	}
	bad := []map[string]any{
		{"entries": []manifest.Entry{file("../escape", 1)}},
		{"entries": []manifest.Entry{file("/absolute", 1)}},
		{"entries": []manifest.Entry{file("a//b", 1)}},
		{"entries": []manifest.Entry{{Path: "link", Type: manifest.TypeSymlink}}},
		{"entries": []manifest.Entry{file("big", manifest.BlockSize+1)}},
		{"delete": []string{"../escape"}},
		{"delete": []string{"/absolute"}},
		{"delete": []string{"a//b"}},
	}
	for _, body := range bad {
		r := a.do(http.MethodPost, "/volumes/"+v.ID+"/uploads", body)
		if r.code != http.StatusBadRequest && r.code != http.StatusRequestEntityTooLarge {
			t.Fatalf("upload %v = %d %s, want 400", body, r.code, r.body)
		}
	}
	// A symlink target is required and recorded.
	upload := a.openUpload(v.ID, map[string]any{"entries": []manifest.Entry{
		{Path: "link", Type: manifest.TypeSymlink, Target: "target"},
	}})
	want[volumeCommitDTO](t, a.commitUpload(v.ID, upload.UploadID), http.StatusCreated)
	tree := want[volumeManifestDTO](t, a.do(http.MethodGet, "/volumes/"+v.ID+"/manifest", nil), http.StatusOK)
	if len(tree.Entries) != 1 || tree.Entries[0].Target != "target" || tree.Entries[0].Mode != 0o777 {
		t.Fatalf("symlink entry = %+v", tree.Entries)
	}
}

// The same manifest resumes its session for 24 hours; it signs only objects
// that are still missing.
func TestVolumeUploadResumes(t *testing.T) {
	a := newVolumeAPI(t)
	v := a.createVolume("data")
	sum := sha256.Sum256([]byte("content"))
	digest := hex.EncodeToString(sum[:])
	size := int64(len("content"))
	body := map[string]any{
		"entries": []manifest.Entry{{Path: "a.txt", Type: manifest.TypeFile, Size: &size, SHA256: digest}},
	}
	first := a.openUpload(v.ID, body)
	second := a.openUpload(v.ID, body)
	if first.UploadID != second.UploadID {
		t.Fatalf("resumed upload id = %s, want %s", second.UploadID, first.UploadID)
	}
	a.store.put(a.user, digest)
	third := a.openUpload(v.ID, body)
	if third.UploadID != first.UploadID || len(third.Puts) != 0 {
		t.Fatalf("resumed upload = %+v, want the same id and no puts", third)
	}
}

// A running read-only mount keeps the Generation it pinned; a new mount sees
// the new head.
func TestVolumeUploadPinsMountedGeneration(t *testing.T) {
	a := newVolumeAPI(t)
	v := a.createVolumeMode("shared", "ro")
	head1 := a.uploadVolumeFile(v.ID, "one", "1")
	first := want[sandboxDTO](t, a.createSandbox(mountReq{v.ID, "/data"}), http.StatusCreated)
	head2 := a.uploadVolumeFile(v.ID, "two", "2")
	second := want[sandboxDTO](t, a.createSandbox(mountReq{v.ID, "/data"}), http.StatusCreated)
	if got := a.pinnedGeneration(first.ID, v.ID); got == nil || got.String() != head1 {
		t.Fatalf("running mount = %v, want %s", got, head1)
	}
	if got := a.pinnedGeneration(second.ID, v.ID); got == nil || got.String() != head2 {
		t.Fatalf("new mount = %v, want %s", got, head2)
	}
}

// Downloads are presigned only for objects the head manifest references.
func TestVolumeUploadDownloads(t *testing.T) {
	a := newVolumeAPI(t)
	v := a.createVolume("data")
	sum := sha256.Sum256([]byte("hello"))
	digest := hex.EncodeToString(sum[:])
	size := int64(5)
	upload := a.openUpload(v.ID, map[string]any{
		"entries": []manifest.Entry{{Path: "a.txt", Type: manifest.TypeFile, Size: &size, SHA256: digest}},
	})
	a.store.put(a.user, digest)
	want[volumeCommitDTO](t, a.commitUpload(v.ID, upload.UploadID), http.StatusCreated)

	got := want[urlsResponse](t, a.do(http.MethodPost, "/volumes/"+v.ID+"/files/downloads",
		map[string]any{"sha256": []string{digest}}), http.StatusOK)
	if len(got.URLs) != 1 || !strings.Contains(got.URLs[0], digest) {
		t.Fatalf("downloads = %+v", got)
	}
	// An object stored in the CAS but not referenced by the head manifest is
	// not downloadable: the check is the manifest, not object existence.
	unreferenced := a.store.putContent(a.user, []byte("unreferenced"))
	a.do(http.MethodPost, "/volumes/"+v.ID+"/files/downloads",
		map[string]any{"sha256": []string{unreferenced}}).want(t, http.StatusBadRequest)
}

type urlsResponse struct {
	URLs []string `json:"urls"`
}
