package client

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/zibyn/orrery/internal/generation"
	"github.com/zibyn/orrery/internal/manifest"
)

// fakeVolumeServer is the smallest Control Plane a Volume push and pull need:
// one Volume whose head is the last committed entry list, with CAS objects
// verified on PUT.
type fakeVolumeServer struct {
	mu      sync.Mutex
	objects map[string][]byte
	entries []manifest.Entry
	head    string
	request VolumeUploadRequest
}

func (f *fakeVolumeServer) volume() map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	var head any
	if f.head != "" {
		head = f.head
	}
	return map[string]any{"id": "v1", "name": "data", "state": "ready", "mode": "ro", "head_generation_id": head}
}

func (f *fakeVolumeServer) handler(t *testing.T, base func() string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/volumes", func(w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"items": []any{f.volume()}, "next_cursor": nil})
	})
	mux.HandleFunc("GET /api/v1/volumes/v1", func(w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode(f.volume())
	})
	mux.HandleFunc("POST /api/v1/volumes/v1/uploads", func(w http.ResponseWriter, r *http.Request) {
		var request VolumeUploadRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
		}
		f.mu.Lock()
		f.request = request
		f.mu.Unlock()
		puts := []map[string]string{}
		for _, object := range manifest.FileObjects(manifest.Manifest{Entries: request.Entries}) {
			f.mu.Lock()
			_, stored := f.objects[object.SHA256]
			f.mu.Unlock()
			if !stored {
				puts = append(puts, map[string]string{"sha256": object.SHA256, "url": base() + "/cas/" + object.SHA256})
			}
		}
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(map[string]any{"upload_id": "u1", "expires_at": "2030-01-01T00:00:00Z", "puts": puts})
	})
	mux.HandleFunc("PUT /cas/{digest}", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		sum := sha256.Sum256(body)
		if hex.EncodeToString(sum[:]) != r.PathValue("digest") ||
			r.Header.Get("x-amz-checksum-sha256") != base64.StdEncoding.EncodeToString(sum[:]) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		f.objects[r.PathValue("digest")] = body
		f.mu.Unlock()
	})
	mux.HandleFunc("POST /api/v1/volumes/v1/uploads/u1/commit", func(w http.ResponseWriter, _ *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		byPath := map[string]manifest.Entry{}
		for _, entry := range f.entries {
			byPath[entry.Path] = entry
		}
		for _, deleted := range f.request.Delete {
			for p := range byPath {
				if p == deleted || len(p) > len(deleted) && p[:len(deleted)+1] == deleted+"/" {
					delete(byPath, p)
				}
			}
		}
		for _, entry := range f.request.Entries {
			byPath[entry.Path] = entry
		}
		f.entries = f.entries[:0]
		for _, entry := range byPath {
			f.entries = append(f.entries, entry)
		}
		f.head = "g1"
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(map[string]any{"generation_id": "g1", "size": 0})
	})
	mux.HandleFunc("GET /api/v1/volumes/v1/manifest", func(w http.ResponseWriter, _ *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		entries := make([]generation.Entry, 0, len(f.entries))
		for _, entry := range f.entries {
			gen := generation.Entry{Entry: entry}
			switch entry.Type {
			case manifest.TypeFile:
				gen.Mode = 0o644
				if entry.Executable {
					gen.Mode = 0o755
				}
			case manifest.TypeDir:
				gen.Mode = 0o755
			case manifest.TypeSymlink:
				gen.Mode = 0o777
			}
			gen.Executable = false
			entries = append(entries, gen)
		}
		var head any
		if f.head != "" {
			head = f.head
		}
		json.NewEncoder(w).Encode(map[string]any{"generation_id": head, "entries": entries})
	})
	mux.HandleFunc("POST /api/v1/volumes/v1/files/downloads", func(w http.ResponseWriter, r *http.Request) {
		var request struct{ SHA256 []string }
		json.NewDecoder(r.Body).Decode(&request)
		urls := []string{}
		for _, digest := range request.SHA256 {
			f.mu.Lock()
			_, ok := f.objects[digest]
			f.mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			urls = append(urls, base()+"/cas/"+digest)
		}
		json.NewEncoder(w).Encode(map[string]any{"urls": urls})
	})
	mux.HandleFunc("GET /cas/{digest}", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		w.Write(f.objects[r.PathValue("digest")])
	})
	return mux
}

func TestVolumePushPullRoundTrip(t *testing.T) {
	fake := &fakeVolumeServer{objects: map[string][]byte{}}
	var server *httptest.Server
	server = httptest.NewServer(fake.handler(t, func() string { return server.URL }))
	defer server.Close()

	src := t.TempDir()
	big := make([]byte, 9<<20)
	for i := range big {
		big[i] = byte(i*7/4096 + i>>22*13)
	}
	if err := os.WriteFile(filepath.Join(src, "big.bin"), big, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "run.sh"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(src, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}

	c := New(server.URL, "token")
	ctx := context.Background()
	commit, err := c.PushVolume(ctx, src, "data:sub/dir")
	if err != nil {
		t.Fatal(err)
	}
	if commit.GenerationID != "g1" {
		t.Fatalf("commit = %+v", commit)
	}
	fake.mu.Lock()
	var paths []string
	for _, entry := range fake.request.Entries {
		paths = append(paths, entry.Path)
	}
	fake.mu.Unlock()
	want := "sub sub/dir sub/dir/big.bin sub/dir/empty sub/dir/run.sh"
	if got := joinPaths(paths); got != want {
		t.Fatalf("pushed paths = %s, want %s", got, want)
	}

	dst := filepath.Join(t.TempDir(), "out")
	if err := c.PullVolume(ctx, "data:sub/dir", dst); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"big.bin", "run.sh"} {
		want, _ := os.ReadFile(filepath.Join(src, name))
		got, err := os.ReadFile(filepath.Join(dst, name))
		if err != nil || string(got) != string(want) {
			t.Fatalf("%s: pulled %d bytes, want %d (err %v)", name, len(got), len(want), err)
		}
	}
	if info, _ := os.Stat(filepath.Join(dst, "empty")); !info.IsDir() {
		t.Fatal("empty directory did not survive the pull")
	}
	if info, _ := os.Stat(filepath.Join(dst, "run.sh")); info.Mode().Perm()&0o100 == 0 {
		t.Fatal("run.sh lost its executable bit")
	}

	if _, err := c.DeleteVolumePath(ctx, "data", "sub/dir/run.sh"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.DeleteVolumePath(ctx, "data", "sub/dir"); err != nil {
		t.Fatal(err)
	}
	if err := c.PullVolume(ctx, "data:sub/dir", filepath.Join(t.TempDir(), "out2")); err == nil {
		t.Fatal("pulling a deleted directory succeeded")
	}
}

func joinPaths(paths []string) string {
	out := ""
	for i, p := range paths {
		if i > 0 {
			out += " "
		}
		out += p
	}
	return out
}
