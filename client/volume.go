package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/google/uuid"

	"github.com/zibyn/orrery/internal/castransfer"
	"github.com/zibyn/orrery/internal/generation"
	"github.com/zibyn/orrery/internal/manifest"
)

// VolumeUploadRequest is one Volume write: entries to add or replace and
// paths to delete, applied to base_generation_id.
type VolumeUploadRequest struct {
	BaseGenerationID *string          `json:"base_generation_id,omitempty"`
	Entries          []manifest.Entry `json:"entries"`
	Delete           []string         `json:"delete,omitempty"`
}

// VolumeCommit is the Generation a committed Volume upload created.
type VolumeCommit struct {
	GenerationID string `json:"generation_id"`
	Size         int64  `json:"size"`
}

// VolumeManifest is a Volume's head Generation.
type VolumeManifest struct {
	GenerationID *string            `json:"generation_id"`
	Entries      []generation.Entry `json:"entries"`
}

// downloadBatch is how many objects one downloads request signs.
var downloadBatch = 1000 // a var so tests can shrink it

// putObjects uploads puts in order. It reports expired, meaning sign again,
// when a URL is rejected after at least one object of this round went through,
// so each round makes progress; a fresh round's first rejection is an error.
func (c *Client) putObjects(ctx context.Context, puts []UploadPut, files map[string]manifest.Source) (expired bool, err error) {
	for i, put := range puts {
		source, ok := files[put.SHA256]
		if !ok {
			return false, fmt.Errorf("the server asked for an object this tree does not contain: %s", put.SHA256)
		}
		err := c.putObject(ctx, put.URL, source, put.SHA256)
		if i > 0 && errors.Is(err, castransfer.ErrForbidden) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
	}
	return false, nil
}

// buildManifest walks root deterministically. Symlinks are recorded, never
// followed; devices, FIFOs and sockets are rejected.
func buildManifest(root string) (manifest.Manifest, map[string]manifest.Source, error) {
	info, err := os.Stat(root)
	if err != nil {
		return manifest.Manifest{}, nil, err
	}
	if !info.IsDir() {
		return manifest.Manifest{}, nil, fmt.Errorf("%s is not a directory", root)
	}
	dir, err := os.OpenRoot(root)
	if err != nil {
		return manifest.Manifest{}, nil, err
	}
	defer dir.Close()
	m, files, err := manifest.Walk(dir.FS(), ".")
	if err != nil {
		return manifest.Manifest{}, nil, err
	}
	// The walker reports filesystem paths; uploads open host paths.
	for digest, source := range files {
		source.Path = filepath.Join(root, filepath.FromSlash(source.Path))
		files[digest] = source
	}
	return m, files, nil
}

// putObject sends one CAS object, a whole file or one block of it, through a
// presigned URL. The store verifies x-amz-checksum-sha256.
func (c *Client) putObject(ctx context.Context, url string, source manifest.Source, digest string) error {
	f, err := os.Open(source.Path)
	if err != nil {
		return err
	}
	defer f.Close()
	return castransfer.Put(ctx, c.transfers, url, io.NewSectionReader(f, source.Offset, source.Size), source.Size, digest)
}

// downloadFile writes one file entry, fetching its blocks in order when it
// has them; each object is verified against its digest.
func downloadFile(root *os.Root, path string, entry manifest.Entry, get func(io.Writer, string) error, mode os.FileMode) error {
	f, err := root.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	digests := entry.Blocks
	if digests == nil {
		digests = []string{entry.SHA256}
	}
	for _, digest := range digests {
		if err := get(f, digest); err != nil {
			f.Close() //nolint:errcheck // report the transfer error instead
			return err
		}
	}
	if err := f.Close(); err != nil {
		return err
	}
	return root.Chmod(path, mode)
}

// PushVolume uploads the tree at dir into name[:path] and commits it as the
// Volume's new head. A concurrent write based on the same head gets 409.
func (c *Client) PushVolume(ctx context.Context, dir, ref string) (*VolumeCommit, error) {
	name, prefix := splitVolumeRef(ref)
	volume, err := c.ResolveVolume(ctx, name)
	if err != nil {
		return nil, err
	}
	m, files, err := buildManifest(dir)
	if err != nil {
		return nil, err
	}
	entries, err := prefixManifest(m.Entries, prefix)
	if err != nil {
		return nil, err
	}
	request := VolumeUploadRequest{BaseGenerationID: volume.HeadGenerationID, Entries: entries}
	for {
		// Resubmitting the manifest resumes the session: the server signs
		// fresh PUTs for the objects still missing.
		upload, err := c.CreateVolumeUpload(ctx, volume.ID, request)
		if err != nil {
			return nil, err
		}
		expired, err := c.putObjects(ctx, upload.Puts, files)
		if err != nil {
			return nil, err
		}
		if !expired {
			return c.CommitVolumeUpload(ctx, volume.ID, upload.UploadID)
		}
	}
}

// prefixManifest moves a walked tree under prefix and adds the directory
// entries that lead to it, so the Volume API can merge it into the base.
func prefixManifest(entries []manifest.Entry, prefix string) ([]manifest.Entry, error) {
	if prefix == "" {
		return entries, nil
	}
	byPath := make(map[string]manifest.Entry, len(entries)+4)
	dir := ""
	for _, segment := range strings.Split(prefix, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return nil, fmt.Errorf("volume path %q is not clean", prefix)
		}
		if dir == "" {
			dir = segment
		} else {
			dir += "/" + segment
		}
		byPath[dir] = manifest.Entry{Path: dir, Type: manifest.TypeDir}
	}
	for _, entry := range entries {
		entry.Path = prefix + "/" + entry.Path
		byPath[entry.Path] = entry
	}
	out := make([]manifest.Entry, 0, len(byPath))
	for _, entry := range byPath {
		out = append(out, entry)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

// PullVolume downloads name[:path] from the Volume's head into dest.
func (c *Client) PullVolume(ctx context.Context, ref, dest string) error {
	name, prefix := splitVolumeRef(ref)
	volume, err := c.ResolveVolume(ctx, name)
	if err != nil {
		return err
	}
	tree, err := c.VolumeManifest(ctx, volume.ID)
	if err != nil {
		return err
	}
	entries, err := filterVolumeEntries(tree.Entries, prefix)
	if err != nil {
		return err
	}
	byPath := make(map[string]generation.Entry, len(tree.Entries))
	for _, entry := range tree.Entries {
		byPath[entry.Path] = entry
	}
	var digests []string
	position := map[string]int{}
	add := func(entry generation.Entry) {
		if entry.Type == generation.TypeHardlink {
			entry = byPath[entry.Target]
		}
		if entry.Type != manifest.TypeFile {
			return
		}
		blocks := entry.Blocks
		if blocks == nil {
			blocks = []string{entry.SHA256}
		}
		for _, digest := range blocks {
			if _, seen := position[digest]; !seen {
				position[digest] = len(digests)
				digests = append(digests, digest)
			}
		}
	}
	for _, entry := range entries {
		add(entry)
	}
	urls := map[string]string{}
	sign := func(from int) error {
		batch := digests[from:min(from+downloadBatch, len(digests))]
		downloads, err := c.CreateVolumeDownloads(ctx, volume.ID, batch)
		if err != nil {
			return err
		}
		if len(downloads.URLs) != len(batch) {
			return fmt.Errorf("got %d download URLs for %d objects", len(downloads.URLs), len(batch))
		}
		clear(urls)
		for i, digest := range batch {
			urls[digest] = downloads.URLs[i]
		}
		return nil
	}
	get := func(dst io.Writer, digest string) error {
		for attempt := 0; ; attempt++ {
			if _, ok := urls[digest]; !ok {
				if err := sign(position[digest]); err != nil {
					return err
				}
			}
			err := castransfer.Get(ctx, c.transfers, urls[digest], dst, digest, 0)
			if attempt > 0 || !errors.Is(err, castransfer.ErrForbidden) {
				return err
			}
			clear(urls)
		}
	}
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return err
	}
	root, err := os.OpenRoot(dest)
	if err != nil {
		return err
	}
	defer root.Close()
	// Directories first so empty ones survive and file parents exist.
	for _, entry := range entries {
		if entry.Type == manifest.TypeDir {
			if err := root.MkdirAll(filepath.FromSlash(entry.Path), 0o755); err != nil {
				return err
			}
		}
	}
	for _, entry := range entries {
		content := entry
		if entry.Type == generation.TypeHardlink {
			content = byPath[entry.Target]
		}
		if content.Type != manifest.TypeFile {
			continue
		}
		target := filepath.FromSlash(entry.Path)
		if err := root.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		if err := downloadFile(root, target, content.Entry, get, volumePullMode(content)); err != nil {
			return err
		}
	}
	for _, entry := range entries {
		if entry.Type != manifest.TypeSymlink {
			continue
		}
		target := filepath.FromSlash(entry.Path)
		if err := root.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		if err := root.Symlink(entry.Target, target); err != nil {
			return err
		}
	}
	return nil
}

// filterVolumeEntries selects prefix and everything under it, stripping the
// prefix so the result is relative to dest.
func filterVolumeEntries(entries []generation.Entry, prefix string) ([]generation.Entry, error) {
	prefix = strings.Trim(prefix, "/")
	if prefix == "" {
		return entries, nil
	}
	found := false
	out := []generation.Entry{}
	for _, entry := range entries {
		switch {
		case entry.Path == prefix:
			found = true
			if entry.Type == manifest.TypeDir {
				continue
			}
			entry.Path = path.Base(prefix)
		case strings.HasPrefix(entry.Path, prefix+"/"):
			found = true
			entry.Path = strings.TrimPrefix(entry.Path, prefix+"/")
		default:
			continue
		}
		out = append(out, entry)
	}
	if !found {
		return nil, fmt.Errorf("no such path %q in Volume", prefix)
	}
	return out, nil
}

// volumePullMode is the permission a pulled entry gets: the executable bit
// survives, everything else is 0644.
func volumePullMode(entry generation.Entry) os.FileMode {
	if entry.Mode&0o111 != 0 {
		return 0o755
	}
	return 0o644
}

// DeleteVolumePath removes path (and, for a directory, everything under it)
// from the Volume's head.
func (c *Client) DeleteVolumePath(ctx context.Context, ref, p string) (*VolumeCommit, error) {
	name, _ := splitVolumeRef(ref)
	volume, err := c.ResolveVolume(ctx, name)
	if err != nil {
		return nil, err
	}
	p = strings.Trim(p, "/")
	if p == "" {
		return nil, fmt.Errorf("path must name an entry in the Volume")
	}
	upload, err := c.CreateVolumeUpload(ctx, volume.ID, VolumeUploadRequest{
		BaseGenerationID: volume.HeadGenerationID,
		Entries:          []manifest.Entry{},
		Delete:           []string{p},
	})
	if err != nil {
		return nil, err
	}
	return c.CommitVolumeUpload(ctx, volume.ID, upload.UploadID)
}

// ResolveVolume accepts an id directly or lists pages until the name
// matches.
func (c *Client) ResolveVolume(ctx context.Context, ref string) (*Volume, error) {
	if _, err := uuid.Parse(ref); err == nil {
		return c.GetVolume(ctx, ref)
	}
	cursor := ""
	for {
		page, err := c.ListVolumes(ctx, 200, cursor)
		if err != nil {
			return nil, err
		}
		for _, item := range page.Items {
			if item.Name == ref {
				return &item, nil
			}
		}
		if page.NextCursor == nil {
			return nil, fmt.Errorf("no Volume named %q", ref)
		}
		cursor = *page.NextCursor
	}
}

// splitVolumeRef recognizes NAME[:PATH]; a path may itself contain ':'.
func splitVolumeRef(ref string) (string, string) {
	if index := strings.IndexByte(ref, ':'); index >= 0 {
		return ref[:index], strings.Trim(ref[index+1:], "/")
	}
	return ref, ""
}
