package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/zibyn/orrery/internal/registry"
	"github.com/zibyn/orrery/internal/store"
)

// Template import (api.md §3). The Control Plane copies a whole
// index into the platform registry while keeping its digest; the copy runs
// in-process, so a restart turns a still-building import into a failed one.

type createTemplateRequest struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

// maxTemplateDescriptionLen bounds a Template description in characters after
// trimming (api.md §3).
const maxTemplateDescriptionLen = 1024

// createTemplateVersionRequest is also template_versions.request: the version
// keeps the body it was created from, so a new version can start from it.
type createTemplateVersionRequest struct {
	Import *templateImportRequest `json:"import,omitempty"`
	Build  *templateBuildRequest  `json:"build,omitempty"`
}

type templateImportRequest struct {
	Ref        string  `json:"ref"`
	AuthSecret *string `json:"auth_secret,omitempty"`
}

type setTemplateCurrentRequest struct {
	Version string `json:"version"`
}

type templateDTO struct {
	ID               string     `json:"id"`
	OwnerID          *string    `json:"owner_id"`
	Name             string     `json:"name"`
	Description      string     `json:"description"`
	Default          bool       `json:"default"`
	DefaultGPU       bool       `json:"default_gpu"`
	CurrentVersionID *string    `json:"current_version_id"`
	CreatedAt        *time.Time `json:"created_at"`
	DeletedAt        *time.Time `json:"deleted_at,omitempty"`
}

type templateVersionDTO struct {
	ID             string          `json:"id"`
	TemplateID     string          `json:"template_id"`
	Digest         *string         `json:"digest"`
	State          string          `json:"state"`
	Cause          *string         `json:"cause"`
	Source         string          `json:"source"`
	BuildSandboxID *string         `json:"build_sandbox_id,omitempty"`
	BuildExecID    *string         `json:"build_exec_id,omitempty"`
	Provenance     json.RawMessage `json:"provenance,omitempty"`
	Request        json.RawMessage `json:"request,omitempty"`
	CreatedAt      *time.Time      `json:"created_at"`
}

type templateList struct {
	Items      []templateDTO `json:"items"`
	NextCursor *string       `json:"next_cursor"`
}

type templateVersionList struct {
	Items      []templateVersionDTO `json:"items"`
	NextCursor *string              `json:"next_cursor"`
}

func (s *Server) templateToDTO(t store.Template) templateDTO {
	return templateDTO{
		ID:               t.ID.String(),
		OwnerID:          uuidPtr(t.OwnerID),
		Name:             t.Name,
		Description:      t.Description,
		Default:          t.OwnerID == nil && s.cfg.DefaultTemplate != "" && t.Name == s.cfg.DefaultTemplate,
		DefaultGPU:       t.OwnerID == nil && s.cfg.DefaultGPUTemplate != "" && t.Name == s.cfg.DefaultGPUTemplate,
		CurrentVersionID: uuidPtr(t.CurrentVersionID),
		CreatedAt:        timePtr(t.CreatedAt),
		DeletedAt:        timePtr(t.DeletedAt),
	}
}

func templateVersionToDTO(v store.TemplateVersion) templateVersionDTO {
	return templateVersionDTO{
		ID:             v.ID.String(),
		TemplateID:     v.TemplateID.String(),
		Digest:         v.Digest,
		State:          v.State,
		Cause:          v.Cause,
		Source:         v.Source,
		BuildSandboxID: uuidPtr(v.BuildSandboxID),
		BuildExecID:    uuidPtr(v.BuildExecID),
		Provenance:     v.Provenance,
		Request:        v.Request,
		CreatedAt:      timePtr(v.CreatedAt),
	}
}

// templateVisible applies api.md §1: a platform Template is readable by
// everyone, a user Template by its owner and admins.
func templateVisible(p *principal, snap store.Template) bool {
	if snap.OwnerID == nil {
		return true
	}
	return p != nil && ownerOrAdmin(p, *snap.OwnerID)
}

// loadTemplate resolves a path id and writes not_found for a missing or
// invisible Template.
func (s *Server) loadTemplate(ctx context.Context, w http.ResponseWriter, p *principal, raw string) (store.Template, bool) {
	id, err := uuid.Parse(raw)
	if err != nil {
		writeProblem(w, "not_found", "no such Template")
		return store.Template{}, false
	}
	snap, err := s.q.GetTemplate(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && !templateVisible(p, snap)) {
		writeProblem(w, "not_found", "no such Template")
		return store.Template{}, false
	}
	if err != nil {
		s.internal(w, "get Template", err)
		return store.Template{}, false
	}
	return snap, true
}

// requireWritableTemplate rejects platform mutations (api.md §3: 403) and
// other Users' rows (404).
func (s *Server) requireWritableTemplate(w http.ResponseWriter, p *principal, snap store.Template) bool {
	if snap.OwnerID == nil {
		writeProblem(w, "permission_denied", "platform Templates cannot be changed")
		return false
	}
	if !ownerOrAdmin(p, *snap.OwnerID) {
		writeProblem(w, "not_found", "no such Template")
		return false
	}
	return true
}

func (s *Server) handleCreateTemplate(w http.ResponseWriter, r *http.Request, p *principal) {
	key, ok := idempotencyKey(r)
	if !ok {
		writeProblem(w, "invalid_request", "Idempotency-Key is too long")
		return
	}
	ctx := r.Context()
	lookup := func() (store.Template, error) {
		return s.q.GetTemplateByIdempotencyKey(ctx, store.GetTemplateByIdempotencyKeyParams{
			OwnerID: &p.user.ID, IdempotencyKey: key,
		})
	}
	if replayOr(s, w, "look up idempotent Template", key, lookup, func(snap store.Template) {
		writeJSON(w, http.StatusOK, s.templateToDTO(snap))
	}) {
		return
	}
	var req createTemplateRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if !validDisplayName(req.Name) {
		writeProblem(w, "invalid_request", "name must be non-empty, trimmed, without NUL characters, and at most 255 characters")
		return
	}
	description := strings.TrimSpace(req.Description)
	if strings.ContainsRune(description, '\x00') {
		writeProblem(w, "invalid_request", "description must not contain NUL characters")
		return
	}
	if utf8.RuneCountInString(description) > maxTemplateDescriptionLen {
		writeProblem(w, "invalid_request", "description must be at most 1024 characters")
		return
	}
	id, err := uuid.NewV7()
	if err != nil {
		s.internal(w, "generate Template id", err)
		return
	}
	snap, replayed, err := createIdempotent(key, lookup,
		func() (store.Template, error) {
			return s.q.CreateTemplate(ctx, store.CreateTemplateParams{
				ID: id, OwnerID: &p.user.ID, Name: req.Name, Description: description, IdempotencyKey: key,
			})
		})
	if err != nil {
		if writeConstraintProblem(w, err) {
			return
		}
		s.internal(w, "create Template", err)
		return
	}
	if replayed {
		writeJSON(w, http.StatusOK, s.templateToDTO(snap))
		return
	}
	s.audit(ctx, p, "template.create", "template", snap.ID.String(), map[string]any{"name": snap.Name})
	writeJSON(w, http.StatusCreated, s.templateToDTO(snap))
}

func (s *Server) handleListTemplates(w http.ResponseWriter, r *http.Request, p *principal) {
	page, next, ok := readPage(s, w, r, "list Templates", parseCursor,
		func(ctx context.Context, limit int32, after *uuid.UUID) ([]store.Template, error) {
			return s.q.ListTemplates(ctx, store.ListTemplatesParams{
				OwnerID: &p.user.ID, After: after, Limit: limit,
			})
		},
		func(s store.Template) string { return EncodeCursor(s.ID) })
	if !ok {
		return
	}
	items := make([]templateDTO, 0, len(page))
	for _, row := range page {
		items = append(items, s.templateToDTO(row))
	}
	writeJSON(w, http.StatusOK, templateList{Items: items, NextCursor: next})
}

func (s *Server) handleGetTemplate(w http.ResponseWriter, r *http.Request, p *principal) {
	snap, ok := s.loadTemplate(r.Context(), w, p, r.PathValue("id"))
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, s.templateToDTO(snap))
}

func (s *Server) handleDeleteTemplate(w http.ResponseWriter, r *http.Request, p *principal) {
	snap, ok := s.loadTemplate(r.Context(), w, p, r.PathValue("id"))
	if !ok {
		return
	}
	if !s.requireWritableTemplate(w, p, snap) {
		return
	}
	deleted, err := s.q.DeleteTemplate(r.Context(), store.DeleteTemplateParams{
		ID: snap.ID, OwnerID: snap.OwnerID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		writeProblem(w, "not_found", "no such Template")
		return
	}
	if err != nil {
		s.internal(w, "delete Template", err)
		return
	}
	// Versions stay until #90's GC finds them unreferenced.
	s.audit(r.Context(), p, "template.delete", "template", snap.ID.String(), map[string]any{"name": snap.Name})
	writeJSON(w, http.StatusAccepted, s.templateToDTO(deleted))
}

func (s *Server) handleCreateTemplateVersion(w http.ResponseWriter, r *http.Request, p *principal) {
	snap, ok := s.loadTemplate(r.Context(), w, p, r.PathValue("id"))
	if !ok {
		return
	}
	if !s.requireWritableTemplate(w, p, snap) {
		return
	}
	key, ok := idempotencyKey(r)
	if !ok {
		writeProblem(w, "invalid_request", "Idempotency-Key is too long")
		return
	}
	ctx := r.Context()
	lookup := func() (store.TemplateVersion, error) {
		return s.q.GetTemplateVersionByIdempotencyKey(ctx, store.GetTemplateVersionByIdempotencyKeyParams{
			TemplateID: snap.ID, IdempotencyKey: key,
		})
	}
	// The idempotent answer is the version DTO.
	if replayOr(s, w, "look up idempotent TemplateVersion", key, lookup, func(v store.TemplateVersion) {
		writeJSON(w, http.StatusOK, templateVersionToDTO(v))
	}) {
		return
	}
	var req createTemplateVersionRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if (req.Import == nil) == (req.Build == nil) {
		writeProblem(w, "invalid_request", "exactly one of import or build is required")
		return
	}
	if req.Build != nil {
		s.createBuild(w, r, p, snap, req, key)
		return
	}
	ref, err := registry.ParseImportRef(req.Import.Ref)
	if err != nil {
		writeProblem(w, "invalid_request", err.Error())
		return
	}
	// A ref naming the platform registry by its Node-reachable address is
	// reachable only through the Control Plane's push address.
	ref, err = registry.RewriteRegistry(ref, s.cfg.RegistryAddr, s.cfg.RegistryPushAddr)
	if err != nil {
		writeProblem(w, "invalid_request", "ref is not a valid image reference")
		return
	}
	if s.cfg.RegistryPushAddr == "" {
		writeProblem(w, "unavailable", "the platform registry is not configured; set ORRERY_REGISTRY_ADDR")
		return
	}
	sourceAuth, code, detail := s.sourceCredential(ctx, p.user.ID, req.Import.AuthSecret)
	if code != "" {
		writeProblem(w, code, detail)
		return
	}
	resolveCtx, cancel := context.WithTimeout(ctx, importResolveTimeout)
	source, err := registry.Resolve(resolveCtx, ref, sourceAuth)
	cancel()
	if errors.Is(err, context.DeadlineExceeded) {
		writeProblem(w, "unavailable", fmt.Sprintf("the source registry did not answer within %s: %v", importResolveTimeout, err))
		return
	}
	if err != nil {
		writeProblem(w, "invalid_request", err.Error())
		return
	}
	id, err := uuid.NewV7()
	if err != nil {
		s.internal(w, "generate TemplateVersion id", err)
		return
	}
	data, err := json.Marshal(req)
	if err != nil {
		s.internal(w, "encode import request", err)
		return
	}
	version, replayed, err := createIdempotent(key, lookup,
		func() (store.TemplateVersion, error) {
			return s.q.CreateTemplateVersion(ctx, store.CreateTemplateVersionParams{
				ID: id, TemplateID: snap.ID, State: string(TemplateVersionBuilding),
				Source: "import", IdempotencyKey: key, Request: data,
			})
		})
	if err != nil {
		s.internal(w, "create TemplateVersion", err)
		return
	}
	if replayed {
		writeJSON(w, http.StatusOK, templateVersionToDTO(version))
		return
	}
	s.audit(ctx, p, "template.version.create", "template", snap.ID.String(), map[string]any{
		"version": version.ID.String(), "source": version.Source, "ref": source.String(),
		"requested": req.Import.Ref,
	})
	go s.runImport(version.ID, snap.ID, registry.Repo(snap.ID, platformName(snap)), source, sourceAuth)
	writeJSON(w, http.StatusCreated, templateVersionToDTO(version))
}

// importResolveTimeout bounds the tag lookup well inside the client's 30s
// timeout, so a registry that never answers gets a controlled problem.
var importResolveTimeout = 20 * time.Second

// platformName returns the registry repository name for a platform Template,
// and "" for a user Template (whose repository is keyed by id).
func platformName(snap store.Template) string {
	if snap.OwnerID == nil {
		return snap.Name
	}
	return ""
}

// sourceCredential decrypts the caller's auth_secret: a Secret whose value is
// a Docker config.json for the source registry. No Secret means anonymous.
func (s *Server) sourceCredential(ctx context.Context, owner uuid.UUID, name *string) (*registry.Credential, string, string) {
	if name == nil || *name == "" {
		return nil, "", ""
	}
	if s.cfg.EncryptionKeys == nil {
		return nil, "unavailable", "Secret storage is not configured: set encryption_keys in the deployment configuration"
	}
	row, err := s.q.GetSecretByName(ctx, store.GetSecretByNameParams{OwnerID: owner, Name: *name})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, "not_found", "no such Secret"
	}
	if err != nil {
		s.log.Error("resolve auth Secret", "secret", *name, "error", err)
		return nil, "internal", "resolve auth Secret"
	}
	value, err := s.cfg.EncryptionKeys.Decrypt(row.Ciphertext, row.KeyID, []byte(owner.String()))
	if err != nil {
		s.log.Error("decrypt auth Secret", "secret", *name, "error", err)
		return nil, "internal", "decrypt auth Secret"
	}
	cred, err := registry.ParseCredential(string(value))
	if err != nil {
		return nil, "invalid_request", "auth_secret is not a Docker config.json"
	}
	// The source ref may have been rewritten to the Control Plane's push
	// address; accept the Node-reachable entry for it as well.
	cred.Alias(s.cfg.RegistryPushAddr, s.cfg.RegistryAddr)
	return cred, "", ""
}

// runImport copies the source index and records the outcome. The cancel
// handler may have moved the version out of building first; the conditional
// updates then leave it alone.
func (s *Server) runImport(versionID, templateID uuid.UUID, repo string, source name.Digest,
	sourceAuth *registry.Credential) {
	ctx, cancel := context.WithCancel(context.Background())
	s.templateMu.Lock()
	if s.templateCancels == nil {
		s.templateCancels = map[uuid.UUID]context.CancelFunc{}
	}
	s.templateCancels[versionID] = cancel
	s.templateMu.Unlock()
	defer func() {
		s.templateMu.Lock()
		delete(s.templateCancels, versionID)
		s.templateMu.Unlock()
		cancel()
	}()

	target, err := name.NewDigest(registry.Ref(s.cfg.RegistryPushAddr, repo, source.DigestStr()))
	if err == nil {
		err = registry.Import(ctx, source, target, sourceAuth, s.cfg.RegistryCredentialDoc)
	}
	if err != nil {
		s.log.Error("template import failed", "version", versionID, "source", source.String(), "error", err)
		if ctx.Err() != nil {
			// The cancel handler sets cancelled; this closes the race where
			// the import lost before the handler could move the row.
			_, _ = s.q.CancelTemplateVersion(context.Background(), versionID)
			return
		}
		_, markErr := s.q.MarkTemplateVersionFailed(context.Background(), store.MarkTemplateVersionFailedParams{
			ID: versionID, Cause: strPtr("import_failed"),
		})
		if markErr != nil && !errors.Is(markErr, pgx.ErrNoRows) {
			s.log.Error("record failed Template import", "version", versionID, "error", markErr)
		}
		return
	}

	if err := s.commitImport(context.Background(), versionID, templateID, source.DigestStr()); err != nil {
		s.log.Error("commit Template import", "version", versionID, "error", err)
	}
}

// commitImport marks a copied import ready and makes it current, unless it
// was deleted meanwhile: a tombstoned version still ends ready (purge needs
// its digest) but never becomes current.
func (s *Server) commitImport(ctx context.Context, versionID, templateID uuid.UUID, digest string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
	q := s.q.WithTx(tx)
	// Taken first, so the tombstone read below is the one a delete committed.
	if _, err := q.LockTemplate(ctx, templateID); err != nil {
		return fmt.Errorf("lock Template: %w", err)
	}
	ready, err := q.MarkTemplateVersionReady(ctx, store.MarkTemplateVersionReadyParams{
		ID: versionID, Digest: &digest,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // cancelled while copying
	}
	if err != nil {
		return fmt.Errorf("mark ready: %w", err)
	}
	// A tombstoned Template keeps its pointer; the version still ends ready.
	if !ready.DeletedAt.Valid {
		if _, err := q.SetTemplateCurrentVersion(ctx, store.SetTemplateCurrentVersionParams{
			ID: templateID, VersionID: &versionID,
		}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("move current pointer: %w", err)
		}
	}
	return tx.Commit(ctx)
}

func (s *Server) handleListTemplateVersions(w http.ResponseWriter, r *http.Request, p *principal) {
	snap, ok := s.loadTemplate(r.Context(), w, p, r.PathValue("id"))
	if !ok {
		return
	}
	page, next, ok := readPage(s, w, r, "list TemplateVersions", parseCursor,
		func(ctx context.Context, limit int32, after *uuid.UUID) ([]store.TemplateVersion, error) {
			return s.q.ListTemplateVersions(ctx, store.ListTemplateVersionsParams{
				TemplateID: snap.ID, After: after, Limit: limit,
			})
		},
		func(v store.TemplateVersion) string { return EncodeCursor(v.ID) })
	if !ok {
		return
	}
	items := make([]templateVersionDTO, 0, len(page))
	for _, row := range page {
		items = append(items, templateVersionToDTO(row))
	}
	writeJSON(w, http.StatusOK, templateVersionList{Items: items, NextCursor: next})
}

// loadVersion resolves {v} inside {id}, writing not_found when either is
// missing.
func (s *Server) loadVersion(ctx context.Context, w http.ResponseWriter, snap store.Template, raw string) (store.TemplateVersion, bool) {
	return s.loadVersionWith(ctx, s.q, w, snap, raw)
}

// loadVersionWith is loadVersion inside a transaction.
func (s *Server) loadVersionWith(ctx context.Context, q *store.Queries, w http.ResponseWriter, snap store.Template, raw string) (store.TemplateVersion, bool) {
	id, err := uuid.Parse(raw)
	if err != nil {
		writeProblem(w, "not_found", "no such TemplateVersion")
		return store.TemplateVersion{}, false
	}
	version, err := q.GetTemplateVersion(ctx, store.GetTemplateVersionParams{
		ID: id, TemplateID: snap.ID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		writeProblem(w, "not_found", "no such TemplateVersion")
		return store.TemplateVersion{}, false
	}
	if err != nil {
		s.internal(w, "get TemplateVersion", err)
		return store.TemplateVersion{}, false
	}
	return version, true
}

func (s *Server) handleGetTemplateVersion(w http.ResponseWriter, r *http.Request, p *principal) {
	snap, ok := s.loadTemplate(r.Context(), w, p, r.PathValue("id"))
	if !ok {
		return
	}
	version, ok := s.loadVersion(r.Context(), w, snap, r.PathValue("v"))
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, templateVersionToDTO(version))
}

func (s *Server) handleDeleteTemplateVersion(w http.ResponseWriter, r *http.Request, p *principal) {
	snap, ok := s.loadTemplate(r.Context(), w, p, r.PathValue("id"))
	if !ok {
		return
	}
	if !s.requireWritableTemplate(w, p, snap) {
		return
	}
	version, ok := s.loadVersion(r.Context(), w, snap, r.PathValue("v"))
	if !ok {
		return
	}
	if snap.CurrentVersionID != nil && *snap.CurrentVersionID == version.ID {
		writeProblem(w, "conflict", "the current TemplateVersion cannot be deleted")
		return
	}
	if version.Source == "build" && version.State == string(TemplateVersionBuilding) {
		// The build row and Exec reference the version; deleting it would
		// orphan a running build.
		writeProblem(w, "conflict", "cancel the build before deleting its TemplateVersion")
		return
	}
	if version.Digest != nil {
		ref := registry.Repo(snap.ID, platformName(snap)) + "@" + *version.Digest
		count, err := s.q.CountSandboxTemplateReferences(r.Context(), ref)
		if err != nil {
			s.internal(w, "count TemplateVersion references", err)
			return
		}
		if count > 0 {
			writeProblem(w, "conflict", "a Sandbox references this TemplateVersion")
			return
		}
	}
	// A copy in flight must not resurrect the row after it is gone.
	if cancel, ok := s.takeTemplateCancel(version.ID); ok {
		cancel()
	}
	tx, err := s.pool.Begin(r.Context())
	if err != nil {
		s.internal(w, "begin transaction", err)
		return
	}
	defer tx.Rollback(r.Context()) //nolint:errcheck // no-op after commit
	q := s.q.WithTx(tx)
	// The pointer read above may be stale: an import or set-current may have
	// moved it since. Under the lock it is final until commit.
	locked, err := q.LockTemplate(r.Context(), snap.ID)
	if err != nil {
		s.internal(w, "lock Template", err)
		return
	}
	if locked.CurrentVersionID != nil && *locked.CurrentVersionID == version.ID {
		writeProblem(w, "conflict", "the current TemplateVersion cannot be deleted")
		return
	}
	// purge removes the registry manifest, then the row (api.md §3, #151).
	version, err = q.TombstoneTemplateVersion(r.Context(), store.TombstoneTemplateVersionParams{
		ID: version.ID, TemplateID: snap.ID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		writeProblem(w, "not_found", "no such TemplateVersion")
		return
	}
	if err != nil {
		s.internal(w, "delete TemplateVersion", err)
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		s.internal(w, "commit TemplateVersion delete", err)
		return
	}
	s.audit(r.Context(), p, "template.version.delete", "template", snap.ID.String(), map[string]any{
		"version": version.ID.String(),
	})
	writeJSON(w, http.StatusAccepted, templateVersionToDTO(version))
}

func (s *Server) handleSetTemplateCurrent(w http.ResponseWriter, r *http.Request, p *principal) {
	snap, ok := s.loadTemplate(r.Context(), w, p, r.PathValue("id"))
	if !ok {
		return
	}
	if !s.requireWritableTemplate(w, p, snap) {
		return
	}
	var req setTemplateCurrentRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	tx, err := s.pool.Begin(r.Context())
	if err != nil {
		s.internal(w, "begin transaction", err)
		return
	}
	defer tx.Rollback(r.Context()) //nolint:errcheck // no-op after commit
	q := s.q.WithTx(tx)
	// Under the lock a concurrent delete has either tombstoned the version
	// (loadVersion then says not_found) or waits until this commits.
	if _, err := q.LockTemplate(r.Context(), snap.ID); err != nil {
		s.internal(w, "lock Template", err)
		return
	}
	version, ok := s.loadVersionWith(r.Context(), q, w, snap, req.Version)
	if !ok {
		return
	}
	if version.State != string(TemplateVersionReady) {
		writeProblem(w, "conflict", "only a ready TemplateVersion can be current")
		return
	}
	updated, err := q.SetTemplateCurrentVersion(r.Context(), store.SetTemplateCurrentVersionParams{
		ID: snap.ID, VersionID: &version.ID,
	})
	if err != nil {
		s.internal(w, "set Template current version", err)
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		s.internal(w, "commit Template current version", err)
		return
	}
	s.audit(r.Context(), p, "template.current", "template", snap.ID.String(), map[string]any{
		"version": version.ID.String(),
	})
	writeJSON(w, http.StatusOK, s.templateToDTO(updated))
}

func (s *Server) handleCancelTemplateVersion(w http.ResponseWriter, r *http.Request, p *principal) {
	snap, ok := s.loadTemplate(r.Context(), w, p, r.PathValue("id"))
	if !ok {
		return
	}
	if !s.requireWritableTemplate(w, p, snap) {
		return
	}
	version, ok := s.loadVersion(r.Context(), w, snap, r.PathValue("v"))
	if !ok {
		return
	}
	switch version.State {
	case string(TemplateVersionBuilding):
		updated, err := s.q.CancelTemplateVersion(r.Context(), version.ID)
		if errors.Is(err, pgx.ErrNoRows) {
			// The copy finished between the read and the update.
			writeProblem(w, "conflict", "the TemplateVersion is no longer building")
			return
		}
		if err != nil {
			s.internal(w, "cancel TemplateVersion", err)
			return
		}
		if cancel, ok := s.takeTemplateCancel(version.ID); ok {
			cancel()
		}
		// A build is stopped by the Reconciler through CancelExec (runtime.md
		// §12); the Exec's cancel intent is the durable form of that command.
		if version.Source == "build" && version.BuildExecID != nil {
			if _, err := s.q.CancelExec(r.Context(), *version.BuildExecID); err != nil && !errors.Is(err, pgx.ErrNoRows) {
				s.log.Warn("request build cancel", "version_id", version.ID, "error", err)
			}
			s.changed(r.Context())
		}
		s.audit(r.Context(), p, "template.version.cancel", "template", snap.ID.String(), map[string]any{
			"version": version.ID.String(),
		})
		writeJSON(w, http.StatusAccepted, templateVersionToDTO(updated))
	case string(TemplateVersionCancelled):
		writeJSON(w, http.StatusAccepted, templateVersionToDTO(version))
	default:
		writeProblem(w, "conflict", "only a building TemplateVersion can be cancelled")
	}
}

func (s *Server) takeTemplateCancel(versionID uuid.UUID) (context.CancelFunc, bool) {
	s.templateMu.Lock()
	defer s.templateMu.Unlock()
	cancel, ok := s.templateCancels[versionID]
	if ok {
		delete(s.templateCancels, versionID)
	}
	return cancel, ok
}

// resolveTemplatePin resolves a create request's `template` (a
// TemplateVersion id or a Template name, own first and then platform) to the
// digest to pin; an omitted one takes the default for gpuCount. A missing or
// unusable Template returns a problem code.
func resolveTemplatePin(ctx context.Context, q *store.Queries, cfg Config, owner uuid.UUID, raw *string, gpuCount int32) (string, string, string) {
	ref := cfg.defaultTemplateFor(gpuCount)
	platformOnly := true
	if raw != nil && *raw != "" {
		ref = *raw
		platformOnly = false
	}
	if ref == "" {
		return "", "internal", "no default Template is configured; set default: true on a platform_templates entry or pass template"
	}
	if id, err := uuid.Parse(ref); err == nil && !platformOnly {
		version, err := q.GetTemplateVersionByID(ctx, id)
		if err == nil {
			snap, err := q.GetTemplate(ctx, version.TemplateID)
			if err != nil || (snap.OwnerID != nil && *snap.OwnerID != owner) {
				return "", "not_found", "no such TemplateVersion"
			}
			return pinVersion(cfg, snap, version)
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return "", "internal", "resolve TemplateVersion"
		}
	}
	if platformOnly {
		snap, err := q.GetPlatformTemplateByName(ctx, ref)
		if errors.Is(err, pgx.ErrNoRows) {
			return "", "not_found", "no such platform Template"
		}
		if err != nil {
			return "", "internal", "resolve Template"
		}
		return pinTemplateCurrent(ctx, q, cfg, snap)
	}
	snap, err := q.GetTemplateByName(ctx, store.GetTemplateByNameParams{OwnerID: &owner, Name: ref})
	if errors.Is(err, pgx.ErrNoRows) {
		snap, err = q.GetPlatformTemplateByName(ctx, ref)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "not_found", "no such Template"
	}
	if err != nil {
		return "", "internal", "resolve Template"
	}
	return pinTemplateCurrent(ctx, q, cfg, snap)
}

// pinTemplateCurrent pins the Template's current version.
func pinTemplateCurrent(ctx context.Context, q *store.Queries, cfg Config, snap store.Template) (string, string, string) {
	if snap.CurrentVersionID == nil {
		return "", "conflict", "the Template has no ready version"
	}
	version, err := q.GetTemplateVersion(ctx, store.GetTemplateVersionParams{
		ID: *snap.CurrentVersionID, TemplateID: snap.ID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "conflict", "the Template has no ready version"
	}
	if err != nil {
		return "", "internal", "resolve Template current version"
	}
	return pinVersion(cfg, snap, version)
}

func pinVersion(cfg Config, snap store.Template, version store.TemplateVersion) (string, string, string) {
	if version.State != string(TemplateVersionReady) || version.Digest == nil {
		return "", "conflict", "the TemplateVersion is not ready"
	}
	if cfg.RegistryAddr == "" {
		return "", "internal", "the platform registry is not configured; set ORRERY_REGISTRY_ADDR"
	}
	return registry.Ref(cfg.RegistryAddr, registry.Repo(snap.ID, platformName(snap)), *version.Digest), "", ""
}
