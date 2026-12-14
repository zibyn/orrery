package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/zibyn/orrery/internal/generation"
	"github.com/zibyn/orrery/internal/manifest"
	"github.com/zibyn/orrery/internal/objectstore"
	"github.com/zibyn/orrery/internal/store"
)

// uploadTTL is how long an upload session resumes (defaults.md, 24 hours).
const uploadTTL = 24 * time.Hour

// maxManifestBytes bounds the manifest body. One million entries need well
// over the shared 1 MiB JSON limit (defaults.md).
const maxManifestBytes = 256 << 20

// writeManifestError maps a manifest validation failure to a problem code.
func (s *Server) writeManifestError(w http.ResponseWriter, err error) {
	if errors.Is(err, manifest.ErrTooLarge) || errors.Is(err, manifest.ErrTooManyEntries) {
		writeProblem(w, "payload_too_large", err.Error())
		return
	}
	writeProblem(w, "invalid_request", err.Error())
}

type uploadPut struct {
	SHA256 string `json:"sha256"`
	URL    string `json:"url"`
}

type uploadDTO struct {
	UploadID  string      `json:"upload_id"`
	ExpiresAt time.Time   `json:"expires_at"`
	Puts      []uploadPut `json:"puts"`
}

// volumeUploadRequest is POST /volumes/{id}/uploads: the entries to add or
// replace and the paths to delete, applied to base_generation_id.
type volumeUploadRequest struct {
	BaseGenerationID *string          `json:"base_generation_id"`
	Entries          []manifest.Entry `json:"entries"`
	Delete           []string         `json:"delete"`
}

// volumeUploadManifest is the normalized session body. Its canonical encoding
// is the session's address, so a resubmitted manifest resumes it.
type volumeUploadManifest struct {
	BaseGenerationID *uuid.UUID       `json:"base_generation_id"`
	Entries          []manifest.Entry `json:"entries"`
	Delete           []string         `json:"delete"`
}

type volumeCommitDTO struct {
	GenerationID string `json:"generation_id"`
	Size         int64  `json:"size"`
}

type volumeManifestDTO struct {
	GenerationID *string            `json:"generation_id"`
	Entries      []generation.Entry `json:"entries"`
}

// decodeVolumeUploadRequest reads the session body. The shared decoder's 1 MiB
// cap is too small for the manifest entry limit.
func (s *Server) decodeVolumeUploadRequest(w http.ResponseWriter, r *http.Request) (volumeUploadRequest, bool) {
	r.Body = http.MaxBytesReader(w, r.Body, maxManifestBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	var request volumeUploadRequest
	if err := dec.Decode(&request); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeProblem(w, "payload_too_large", "manifest body is too large")
			return volumeUploadRequest{}, false
		}
		writeProblem(w, "invalid_request", "invalid upload: "+err.Error())
		return volumeUploadRequest{}, false
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		writeProblem(w, "invalid_request", "body must contain exactly one JSON object")
		return volumeUploadRequest{}, false
	}
	return request, true
}

// normalizeVolumeUpload validates a request and returns the deterministic
// session body. Entries are validated one at a time: the parent directory may
// already be in the base manifest, so the full tree is checked only at commit.
func normalizeVolumeUpload(request volumeUploadRequest) (volumeUploadManifest, error) {
	if len(request.Entries) > manifest.MaxEntries {
		return volumeUploadManifest{}, manifest.ErrTooManyEntries
	}
	out := volumeUploadManifest{
		Entries: make([]manifest.Entry, 0, len(request.Entries)),
		Delete:  make([]string, 0, len(request.Delete)),
	}
	if request.BaseGenerationID != nil && *request.BaseGenerationID != "" {
		id, err := uuid.Parse(*request.BaseGenerationID)
		if err != nil {
			return volumeUploadManifest{}, fmt.Errorf("%w: base_generation_id must be a UUID", manifest.ErrInvalid)
		}
		out.BaseGenerationID = &id
	}
	seen := make(map[string]bool, len(request.Entries))
	for _, entry := range request.Entries {
		if entry.Blocks != nil && entry.SHA256 == "" {
			entry.SHA256 = manifest.FileAddress(entry.Blocks)
		}
		if err := manifest.ValidateEntry(entry); err != nil {
			return volumeUploadManifest{}, err
		}
		if seen[entry.Path] {
			return volumeUploadManifest{}, fmt.Errorf("%w: duplicate path %q", manifest.ErrInvalid, entry.Path)
		}
		seen[entry.Path] = true
		out.Entries = append(out.Entries, entry)
	}
	if err := manifest.RequireBlocks(manifest.Manifest{Entries: out.Entries}); err != nil {
		return volumeUploadManifest{}, err
	}
	deleted := make(map[string]bool, len(request.Delete))
	for _, path := range request.Delete {
		if err := validateVolumeDeletePath(path); err != nil {
			return volumeUploadManifest{}, err
		}
		if !deleted[path] {
			deleted[path] = true
			out.Delete = append(out.Delete, path)
		}
	}
	sort.Slice(out.Entries, func(i, j int) bool { return out.Entries[i].Path < out.Entries[j].Path })
	sort.Strings(out.Delete)
	return out, nil
}

// validateVolumeDeletePath accepts a clean path relative to the Volume root.
func validateVolumeDeletePath(path string) error {
	if path == "" || strings.HasPrefix(path, "/") || strings.ContainsRune(path, 0) || !utf8.ValidString(path) {
		return fmt.Errorf("%w: %q is not a relative path in the Volume", manifest.ErrInvalid, path)
	}
	for _, segment := range strings.Split(path, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return fmt.Errorf("%w: %q is not a clean path", manifest.ErrInvalid, path)
		}
	}
	return nil
}

// address is the session's content address: the SHA-256 of its canonical
// JSON. A resubmission with the same base, entries and deletes reuses it.
func (m volumeUploadManifest) address() (string, error) {
	data, err := json.Marshal(m)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

func (s *Server) handleCreateVolumeUpload(w http.ResponseWriter, r *http.Request, p *principal) {
	v, ok := s.volumeFromPath(w, r, p)
	if !ok {
		return
	}
	if v.State == VolumeDeleted {
		writeProblem(w, "conflict", "the Volume is deleted")
		return
	}
	if s.generations == nil {
		writeProblem(w, "unavailable", "object storage is not configured")
		return
	}
	request, ok := s.decodeVolumeUploadRequest(w, r)
	if !ok {
		return
	}
	normalized, err := normalizeVolumeUpload(request)
	if err != nil {
		s.writeManifestError(w, err)
		return
	}
	ctx := r.Context()
	if !s.volumeWritable(w, ctx, s.q, v) {
		return
	}
	if !sameGeneration(v.HeadGenerationID, normalized.BaseGenerationID) {
		writeProblem(w, "conflict", "base_generation_id does not match the Volume head")
		return
	}
	address, err := normalized.address()
	if err != nil {
		s.internal(w, "address Volume upload", err)
		return
	}
	expiresAt := time.Now().Add(uploadTTL)
	upload, err := s.q.ReusableVolumeUpload(ctx, store.ReusableVolumeUploadParams{
		VolumeID: v.ID, Address: address,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		id, idErr := uuid.NewV7()
		if idErr != nil {
			s.internal(w, "generate Volume upload id", idErr)
			return
		}
		body, encodeErr := json.Marshal(normalized)
		if encodeErr != nil {
			s.internal(w, "encode Volume upload", encodeErr)
			return
		}
		err = s.q.CreateVolumeUpload(ctx, store.CreateVolumeUploadParams{
			ID: id, OwnerID: v.OwnerID, VolumeID: v.ID,
			BaseGenerationID: normalized.BaseGenerationID, Address: address,
			Manifest: body, ExpiresAt: pgtype.Timestamptz{Time: expiresAt, Valid: true},
		})
		upload = store.VolumeUpload{ID: id, ExpiresAt: pgtype.Timestamptz{Time: expiresAt, Valid: true}}
	}
	if err != nil {
		s.internal(w, "open Volume upload", err)
		return
	}

	response := uploadDTO{UploadID: upload.ID.String(), ExpiresAt: upload.ExpiresAt.Time.UTC(), Puts: []uploadPut{}}
	for _, object := range manifest.FileObjects(manifest.Manifest{Entries: normalized.Entries}) {
		stored, err := s.generations.HeadSHA256(ctx, v.OwnerID.String(), object.SHA256)
		if err == nil && stored == object.SHA256 {
			continue
		}
		if err != nil && !errors.Is(err, objectstore.ErrNotFound) {
			s.internal(w, "check Volume upload object", err)
			return
		}
		url, err := s.generations.PresignPutURL(ctx, v.OwnerID.String(), object.SHA256)
		if err != nil {
			s.internal(w, "presign Volume upload", err)
			return
		}
		response.Puts = append(response.Puts, uploadPut{SHA256: object.SHA256, URL: url})
	}
	writeJSON(w, http.StatusCreated, response)
}

// volumeWritable applies the write rule: a read-write Volume refuses API
// writes while a Sandbox holds it; a read-only Volume accepts them anytime.
func (s *Server) volumeWritable(w http.ResponseWriter, ctx context.Context, q *store.Queries, v store.Volume) bool {
	if v.Mode != VolumeModeReadWrite {
		return true
	}
	_, err := q.GetVolumeHolder(ctx, v.ID)
	if err == nil {
		writeProblem(w, "conflict", "a Sandbox holds the Volume; stop it before writing")
		return false
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		s.internal(w, "check Volume holder", err)
		return false
	}
	return true
}

func (s *Server) handleCommitVolumeUpload(w http.ResponseWriter, r *http.Request, p *principal) {
	v, ok := s.volumeFromPath(w, r, p)
	if !ok {
		return
	}
	if v.State == VolumeDeleted {
		writeProblem(w, "conflict", "the Volume is deleted")
		return
	}
	if s.generations == nil {
		writeProblem(w, "unavailable", "object storage is not configured")
		return
	}
	uploadID, ok := pathUUID(r, "upload_id")
	if !ok {
		writeProblem(w, "invalid_request", "upload_id must be a UUID")
		return
	}
	ctx := r.Context()
	upload, err := s.q.GetVolumeUpload(ctx, uploadID)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && upload.VolumeID != v.ID) {
		writeProblem(w, "not_found", "no such upload session")
		return
	}
	if err != nil {
		s.internal(w, "get Volume upload", err)
		return
	}
	if time.Now().After(upload.ExpiresAt.Time) {
		writeProblem(w, "conflict", "upload session has expired; submit the manifest again")
		return
	}
	var request volumeUploadManifest
	if err := json.Unmarshal(upload.Manifest, &request); err != nil {
		s.internal(w, "decode Volume upload", err)
		return
	}
	base, err := s.volumeBaseManifest(ctx, v)
	if err != nil {
		s.internal(w, "read Volume base manifest", err)
		return
	}
	merged, err := mergeVolumeUpload(base, request, time.Now())
	if err != nil {
		s.writeManifestError(w, err)
		return
	}
	// Verify only the objects this upload names: the base head's objects are
	// already committed.
	objects := manifest.FileObjects(manifest.Manifest{Entries: request.Entries})
	bad, err := verifyObjects(objects, func(digest string) (string, error) {
		return s.generations.HeadSHA256(ctx, v.OwnerID.String(), digest)
	})
	if err != nil {
		s.internal(w, "verify Volume upload objects", err)
		return
	}
	if len(bad) > 0 {
		writeProblemWithExtras(w, "conflict", "some objects are missing or do not match their declared sha256", map[string]any{
			"objects": bad,
		})
		return
	}
	data, err := generation.Encode(merged)
	if err != nil {
		s.writeManifestError(w, err)
		return
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.internal(w, "begin Volume upload commit", err)
		return
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
	q := s.q.WithTx(tx)
	locked, err := q.LockGenerationVolume(ctx, v.ID)
	if err != nil {
		s.internal(w, "lock Volume", err)
		return
	}
	if locked.State == VolumeDeleted {
		writeProblem(w, "conflict", "the Volume is deleted")
		return
	}
	if !sameGeneration(locked.HeadGenerationID, request.BaseGenerationID) {
		writeProblem(w, "conflict", "the head moved since base_generation_id")
		return
	}
	if !s.volumeWritable(w, ctx, q, locked) {
		return
	}
	// The head is still the base, so the manifest belongs to this commit. A
	// refused commit above wrote nothing.
	if err := s.generations.PutGeneration(ctx, v.OwnerID.String(), uploadID.String(), data); err != nil {
		s.internal(w, "store Volume Generation", err)
		return
	}
	row := store.InsertGenerationParams{
		ID: uploadID, OwnerID: v.OwnerID, VolumeID: &v.ID, Kind: generation.KindTree,
		ManifestKey: objectstore.GenerationKey(v.OwnerID.String(), uploadID.String()), Size: generation.Size(merged),
	}
	if row.Seq, err = q.NextVolumeGenerationSeq(ctx, &v.ID); err != nil {
		s.internal(w, "next Volume generation sequence", err)
		return
	}
	if err := q.InsertGeneration(ctx, row); err != nil {
		s.internal(w, "insert Volume Generation", err)
		return
	}
	for _, object := range generation.Objects(merged) {
		if err := q.InsertGenerationObject(ctx, store.InsertGenerationObjectParams{
			GenerationID: uploadID, Sha256: object.SHA256,
		}); err != nil {
			s.internal(w, "link Volume Generation object", err)
			return
		}
		if err := q.UpsertCASObject(ctx, store.UpsertCASObjectParams{
			OwnerID: v.OwnerID, Sha256: object.SHA256, Size: object.Size,
		}); err != nil {
			s.internal(w, "record Volume CAS object", err)
			return
		}
	}
	moved, err := q.SetVolumeHeadGeneration(ctx, store.SetVolumeHeadGenerationParams{
		ID: v.ID, Head: uploadID, Base: locked.HeadGenerationID,
	})
	if err != nil {
		s.internal(w, "move Volume head", err)
		return
	}
	if moved != 1 {
		// The transaction rolls back; the manifest just written has no row.
		if err := s.generations.DeleteGeneration(ctx, v.OwnerID.String(), uploadID.String()); err != nil {
			s.log.Warn("delete orphan Volume Generation", "generation_id", uploadID, "error", err)
		}
		writeProblem(w, "conflict", "the head moved since base_generation_id")
		return
	}
	if err := q.DeleteVolumeUpload(ctx, uploadID); err != nil {
		s.internal(w, "finish Volume upload", err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.internal(w, "commit Volume upload", err)
		return
	}
	s.audit(ctx, p, "volume.upload.commit", "volume", v.ID.String(), map[string]any{
		"generation": uploadID.String(), "size": generation.Size(merged),
	})
	s.changed(ctx)
	writeJSON(w, http.StatusCreated, volumeCommitDTO{GenerationID: uploadID.String(), Size: generation.Size(merged)})
}

// volumeBaseManifest reads the base Generation's entries; a never-committed
// Volume is the empty tree.
func (s *Server) volumeBaseManifest(ctx context.Context, v store.Volume) (generation.Manifest, error) {
	empty := generation.Manifest{Kind: generation.KindTree, Entries: []generation.Entry{}}
	if v.HeadGenerationID == nil {
		return empty, nil
	}
	data, err := s.generations.GetGeneration(ctx, v.OwnerID.String(), v.HeadGenerationID.String())
	if err != nil {
		return generation.Manifest{}, err
	}
	return generation.Decode(data)
}

// mergeVolumeUpload applies deletes and then the requested entries to base,
// and normalizes the resulting tree. Uploaded entries take the modes the
// Volume API fixes (0644, executable 0755, symlink 0777) and the commit time.
func mergeVolumeUpload(base generation.Manifest, request volumeUploadManifest, now time.Time) (generation.Manifest, error) {
	byPath := make(map[string]generation.Entry, len(base.Entries)+len(request.Entries))
	for _, entry := range base.Entries {
		byPath[entry.Path] = entry
	}
	for _, deleted := range request.Delete {
		for path := range byPath {
			if path == deleted || strings.HasPrefix(path, deleted+"/") {
				delete(byPath, path)
			}
		}
	}
	mtime := now.UnixNano()
	for _, entry := range request.Entries {
		// Mode holds the executable bit; a Generation entry must not also
		// carry the manifest's executable flag.
		mode := volumeEntryMode(entry)
		entry.Executable = false
		byPath[entry.Path] = generation.Entry{
			Entry: entry, Mode: mode, UID: 0, GID: 0, Mtime: mtime,
		}
	}
	entries := make([]generation.Entry, 0, len(byPath))
	for _, entry := range byPath {
		entries = append(entries, entry)
	}
	return generation.Normalize(generation.Manifest{Kind: generation.KindTree, Entries: entries})
}

func volumeEntryMode(entry manifest.Entry) uint32 {
	switch entry.Type {
	case manifest.TypeFile:
		if entry.Executable {
			return 0o755
		}
		return 0o644
	case manifest.TypeDir:
		return 0o755
	case manifest.TypeSymlink:
		return 0o777
	default:
		return 0o644
	}
}

func (s *Server) handleGetVolumeManifest(w http.ResponseWriter, r *http.Request, p *principal) {
	v, ok := s.volumeFromPath(w, r, p)
	if !ok {
		return
	}
	if v.State == VolumeDeleted {
		writeProblem(w, "conflict", "the Volume is deleted")
		return
	}
	response := volumeManifestDTO{Entries: []generation.Entry{}}
	if v.HeadGenerationID != nil {
		if s.generations == nil {
			writeProblem(w, "unavailable", "object storage is not configured")
			return
		}
		data, err := s.generations.GetGeneration(r.Context(), v.OwnerID.String(), v.HeadGenerationID.String())
		if err != nil {
			s.internal(w, "read Volume Generation", err)
			return
		}
		m, err := generation.Decode(data)
		if err != nil {
			s.internal(w, "decode Volume Generation", err)
			return
		}
		id := v.HeadGenerationID.String()
		response.GenerationID, response.Entries = &id, m.Entries
	}
	writeJSON(w, http.StatusOK, response)
}

func (s *Server) handleCreateVolumeDownloads(w http.ResponseWriter, r *http.Request, p *principal) {
	v, ok := s.volumeFromPath(w, r, p)
	if !ok {
		return
	}
	if v.State == VolumeDeleted {
		writeProblem(w, "conflict", "the Volume is deleted")
		return
	}
	if s.generations == nil {
		writeProblem(w, "unavailable", "object storage is not configured")
		return
	}
	var request struct {
		SHA256 []string `json:"sha256"`
	}
	if !decodeJSON(w, r, &request) {
		return
	}
	ctx := r.Context()
	known := map[string]struct{}{}
	if v.HeadGenerationID != nil {
		data, err := s.generations.GetGeneration(ctx, v.OwnerID.String(), v.HeadGenerationID.String())
		if err != nil {
			s.internal(w, "read Volume Generation", err)
			return
		}
		m, err := generation.Decode(data)
		if err != nil {
			s.internal(w, "decode Volume Generation", err)
			return
		}
		for _, object := range generation.Objects(m) {
			known[object.SHA256] = struct{}{}
		}
	}
	urls := make([]string, 0, len(request.SHA256))
	for _, digest := range request.SHA256 {
		if _, ok := known[digest]; !ok {
			writeProblem(w, "invalid_request", fmt.Sprintf("%q is not part of this Volume", digest))
			return
		}
		url, err := s.generations.PresignGetURL(ctx, v.OwnerID.String(), digest)
		if err != nil {
			s.internal(w, "presign Volume download", err)
			return
		}
		urls = append(urls, url)
	}
	writeJSON(w, http.StatusOK, map[string]any{"urls": urls})
}
