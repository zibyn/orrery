package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/zibyn/orrery/internal/dockerfile"
	"github.com/zibyn/orrery/internal/registry"
	"github.com/zibyn/orrery/internal/store"
)

// Template builds (api.md §3 "build", node-protocol.md "构建", runtime.md §12,
// the CAS model). A build is an asynchronous job on a Node: this file validates the
// request, creates the internal kind=build Sandbox row, derives the
// BuildTemplate command, and applies the Agent's BuildObserved.

// templateBuildRequest is stored as given in template_versions.request. The
// Reconciler sends the Dockerfile on every tick until the build ends, so it
// must be durable; Secrets hold names only, never values.
type templateBuildRequest struct {
	Dockerfile string            `json:"dockerfile"`
	Base       *string           `json:"base,omitempty"`
	Contexts   map[string]string `json:"contexts,omitempty"`
	Secrets    map[string]string `json:"secrets,omitempty"`
}

// buildContext is one named build context resolved from a Volume: the mount
// reads the Generation the Volume had when the build was admitted.
type buildContext struct {
	Name         string     `json:"name"`
	VolumeID     uuid.UUID  `json:"volume_id"`
	GenerationID *uuid.UUID `json:"generation_id,omitempty"`
}

// buildContextName recovers the named context from a build Sandbox's
// sandbox_volumes path (`contexts/<name>`).
func buildContextName(path string) (string, bool) {
	const prefix = "contexts/"
	if !strings.HasPrefix(path, prefix) {
		return "", false
	}
	return strings.TrimPrefix(path, prefix), true
}

// buildContexts is a build's provenance record: every named context with the
// Volume Generation it read, taken from the build Sandbox's pinned mounts.
func buildContexts(mounts []store.ListSandboxVolumeMountsRow) []buildContext {
	contexts := make([]buildContext, 0, len(mounts))
	for _, mount := range mounts {
		name, ok := buildContextName(mount.Path)
		if !ok {
			continue
		}
		contexts = append(contexts, buildContext{Name: name, VolumeID: mount.VolumeID, GenerationID: mount.GenerationID})
	}
	return contexts
}

// buildProvenance is template_versions.provenance for a finished build:
// BuildKit's resolved FROM digests plus the Volume Generation of every context.
type buildProvenance struct {
	FromDigests []string       `json:"from_digests"`
	Contexts    []buildContext `json:"contexts,omitempty"`
}

var (
	buildNamePattern   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)
	dockerfileFromFlag = regexp.MustCompile(`--from=([^,\s]+)`)
	// RUN --mount=type=bind,from=<ref> can pull an external image too.
	dockerfileMountFrom = regexp.MustCompile(`(?:^|[,\s])from=([^,\s]+)`)
)

// validBuildName is the Dockerfile name grammar shared by context names and
// Secret ids. `base` is reserved for the injected Template context.
func validBuildName(name string) bool {
	return !strings.EqualFold(name, "base") && buildNamePattern.MatchString(name)
}

// resolveBuildContextVolume resolves one `contexts` value to the Volume it
// names (id or owner-scoped name). A build context mounts the Volume read-only,
// so the Volume must be `ro` or currently unheld: an unheld write-only Volume
// is safe because the build pins its head, and a read-only Volume allows any
// number of readers.
func (s *Server) resolveBuildContextVolume(w http.ResponseWriter, ctx context.Context, q *store.Queries, ownerID uuid.UUID, name, reference string) (store.Volume, bool) {
	var v store.Volume
	var err error
	if id, parseErr := uuid.Parse(reference); parseErr == nil {
		v, err = q.LockLiveVolumeShare(ctx, id)
	} else {
		v, err = q.GetLiveVolumeByNameShare(ctx, store.GetLiveVolumeByNameShareParams{OwnerID: ownerID, Name: reference})
	}
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && v.OwnerID != ownerID) {
		writeProblem(w, "not_found", "no such Volume: "+reference)
		return store.Volume{}, false
	}
	if err != nil {
		s.internal(w, "resolve build context Volume", err)
		return store.Volume{}, false
	}
	if v.Mode != VolumeModeReadOnly {
		if _, err := q.GetVolumeHolder(ctx, v.ID); err == nil {
			writeProblem(w, "conflict", "context "+name+": Volume "+reference+" is held by a Sandbox; a build context must be a read-only Volume or an unheld one")
			return store.Volume{}, false
		} else if !errors.Is(err, pgx.ErrNoRows) {
			s.internal(w, "check build context Volume holder", err)
			return store.Volume{}, false
		}
	}
	return v, true
}

// validateBuildDockerfile rejects every external image reference that is not
// digest-pinned, so a build can only pull through the platform registry or a
// named context. Stage aliases and numeric stage references are
// resolved as BuildKit would.
func validateBuildDockerfile(text string, contexts map[string]bool, hasBase bool) error {
	stages := map[string]bool{}
	sawFrom := false
	for _, line := range dockerfile.LogicalLines(text) {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if strings.EqualFold(fields[0], "FROM") {
			if hasBase {
				return errors.New("dockerfile must not contain FROM when base is set; write only build steps or omit base")
			}
			sawFrom = true
			image, alias, err := dockerfileFrom(fields[1:])
			if err != nil {
				return err
			}
			if err := validBuildBase(image, contexts, stages); err != nil {
				return err
			}
			if alias != "" {
				stages[strings.ToLower(alias)] = true
			}
			continue
		}
		for _, ref := range dockerfileFromFlag.FindAllStringSubmatch(line, -1) {
			if err := validBuildBase(ref[1], contexts, stages); err != nil {
				return err
			}
		}
		for _, ref := range dockerfileMountFrom.FindAllStringSubmatch(line, -1) {
			if err := validBuildBase(ref[1], contexts, stages); err != nil {
				return err
			}
		}
	}
	if !hasBase && !sawFrom {
		return errors.New("dockerfile must contain at least one FROM when base is not set")
	}
	return nil
}

// validateBuildSecrets requires every RUN --mount=type=secret id in the
// Dockerfile to map to a Secret and rejects unreferenced mappings.
func validateBuildSecrets(text string, secrets map[string]string) error {
	referenced := map[string]bool{}
	for _, id := range dockerfile.SecretIDs(text) {
		if !validBuildName(id) {
			return fmt.Errorf("secret ids must match %s and may not be base", buildNamePattern)
		}
		referenced[id] = true
		if strings.TrimSpace(secrets[id]) == "" {
			return fmt.Errorf("Dockerfile secret %q must map to a Secret in secrets", id)
		}
	}
	ids := make([]string, 0, len(secrets))
	for id := range secrets {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if !validBuildName(id) {
			return fmt.Errorf("secret ids must match %s and may not be base", buildNamePattern)
		}
		if !referenced[id] {
			return fmt.Errorf("secret %q is not referenced by the Dockerfile", id)
		}
	}
	return nil
}

func dockerfileFrom(tokens []string) (image, alias string, err error) {
	i := 0
	for i < len(tokens) && strings.HasPrefix(tokens[i], "--") {
		i++
	}
	if i >= len(tokens) {
		return "", "", errors.New("FROM needs an image or a named context")
	}
	image = tokens[i]
	if i+2 < len(tokens) && strings.EqualFold(tokens[i+1], "as") {
		alias = tokens[i+2]
	}
	return image, alias, nil
}

func validBuildBase(image string, contexts, stages map[string]bool) error {
	if image == "" {
		return errors.New("FROM needs an image or a named context")
	}
	lower := strings.ToLower(image)
	if contexts[lower] || stages[lower] || isStageIndex(lower) {
		return nil
	}
	switch lower {
	case "base":
		return errors.New(`"base" is reserved and cannot be used as an image or named context`)
	case "scratch":
		return nil
	}
	// BuildKit resolves a tag; provenance records the digest it got.
	if _, err := registry.ParseImportRef(image); err != nil {
		return fmt.Errorf("FROM %q must be a named context, an earlier stage, or an image ref (ref:tag or ref@sha256:…): %w", image, err)
	}
	return nil
}

func isStageIndex(value string) bool {
	if value == "" {
		return false
	}
	for _, r := range value {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// createBuild validates a POST /templates/{id}/versions build request and
// creates the building version, the kind=build Sandbox row, its Exec and the
// admission request in one transaction.
func (s *Server) createBuild(w http.ResponseWriter, r *http.Request, p *principal, snap store.Template, body createTemplateVersionRequest, key *string) {
	ctx := r.Context()
	req := *body.Build
	if strings.TrimSpace(req.Dockerfile) == "" {
		writeProblem(w, "invalid_request", "dockerfile is required")
		return
	}
	contextNames := make(map[string]bool, len(req.Contexts))
	for name := range req.Contexts {
		if !validBuildName(name) {
			writeProblem(w, "invalid_request", fmt.Sprintf("context names must match %s and may not be base", buildNamePattern))
			return
		}
		contextNames[strings.ToLower(name)] = true
	}
	hasBase := req.Base != nil && *req.Base != ""
	if err := validateBuildDockerfile(req.Dockerfile, contextNames, hasBase); err != nil {
		writeProblem(w, "invalid_request", err.Error())
		return
	}
	if err := validateBuildSecrets(req.Dockerfile, req.Secrets); err != nil {
		writeProblem(w, "invalid_request", err.Error())
		return
	}
	if s.cfg.RegistryAddr == "" {
		writeProblem(w, "unavailable", "the platform registry is not configured; set ORRERY_REGISTRY_ADDR")
		return
	}
	if len(req.Secrets) > 0 && s.cfg.EncryptionKeys == nil {
		writeProblem(w, "unavailable", "Secret storage is not configured: set encryption_keys in the deployment configuration")
		return
	}
	if s.cfg.BuildCPU <= 0 || s.cfg.BuildMemory <= 0 || s.cfg.BuildTimeout <= 0 {
		writeProblem(w, "internal", "the build limits are not configured")
		return
	}

	versionID, err := uuid.NewV7()
	if err != nil {
		s.internal(w, "generate TemplateVersion id", err)
		return
	}
	sandboxID, err := uuid.NewV7()
	if err != nil {
		s.internal(w, "generate build Sandbox id", err)
		return
	}
	execID, err := uuid.NewV7()
	if err != nil {
		s.internal(w, "generate build Exec id", err)
		return
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.internal(w, "begin build transaction", err)
		return
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
	q := s.q.WithTx(tx)

	var baseDigest string
	if hasBase {
		var code, detail string
		baseDigest, code, detail = resolveTemplatePin(ctx, q, s.cfg, p.user.ID, req.Base, 0) // a build has no GPUs
		if code != "" {
			writeProblem(w, code, detail)
			return
		}
	}
	// Contexts resolve to Volumes and pin their head Generation now; the rows
	// hold the pin for the build's life and are read back by the Reconciler
	// (schema.md).
	names := make([]string, 0, len(req.Contexts))
	for name := range req.Contexts {
		names = append(names, name)
	}
	sort.Strings(names)
	contexts := make([]buildContext, 0, len(names))
	for _, name := range names {
		volume, ok := s.resolveBuildContextVolume(w, ctx, q, p.user.ID, name, req.Contexts[name])
		if !ok {
			return
		}
		contexts = append(contexts, buildContext{Name: name, VolumeID: volume.ID, GenerationID: volume.HeadGenerationID})
	}
	secretEnvCt, secretEnv, ok := s.writeSecretSnapshot(w, ctx, q, p.user.ID, secretEnvRefs(req.Secrets), "invalid_request")
	if !ok {
		return
	}
	if _, err := q.CreateBuildSandbox(ctx, store.CreateBuildSandboxParams{
		ID: sandboxID, OwnerID: p.user.ID, Name: "build-" + versionID.String(),
		TemplateDigest: baseDigest, Cpu: s.cfg.BuildCPU, Memory: s.cfg.BuildMemory,
		SecretEnvCt: secretEnvCt,
	}); err != nil {
		s.internal(w, "create build Sandbox", err)
		return
	}
	argv, _ := json.Marshal([]string{"build"})
	timeout := int32(s.cfg.BuildTimeout / time.Second)
	if timeout < 1 {
		timeout = 1
	}
	if _, err := q.CreateExec(ctx, store.CreateExecParams{
		ID: execID, SandboxID: sandboxID, Argv: argv, Env: []byte("{}"),
		Cwd: "", TimeoutSeconds: &timeout, Generation: 1,
	}); err != nil {
		s.internal(w, "create build Exec", err)
		return
	}
	for _, buildCtx := range contexts {
		if err := q.CreateSandboxVolume(ctx, store.CreateSandboxVolumeParams{
			SandboxID: sandboxID, VolumeID: buildCtx.VolumeID,
			Path: "contexts/" + buildCtx.Name, Mode: VolumeModeReadOnly, GenerationID: buildCtx.GenerationID,
		}); err != nil {
			s.internal(w, "pin build context", err)
			return
		}
	}
	data, err := json.Marshal(body)
	if err != nil {
		s.internal(w, "encode build request", err)
		return
	}
	lookup := func() (store.TemplateVersion, error) {
		return s.q.GetTemplateVersionByIdempotencyKey(ctx, store.GetTemplateVersionByIdempotencyKeyParams{
			TemplateID: snap.ID, IdempotencyKey: key,
		})
	}
	version, replayed, err := createIdempotent(key, lookup,
		func() (store.TemplateVersion, error) {
			return q.CreateTemplateVersion(ctx, store.CreateTemplateVersionParams{
				ID: versionID, TemplateID: snap.ID, State: string(TemplateVersionBuilding),
				Source: "build", BuildSandboxID: &sandboxID, BuildExecID: &execID,
				IdempotencyKey: key, Request: data,
			})
		})
	if err != nil {
		s.internal(w, "create build TemplateVersion", err)
		return
	}
	if replayed {
		writeJSON(w, http.StatusOK, templateVersionToDTO(version))
		return
	}
	deadline := time.Now().Add(s.cfg.BuildTimeout)
	admissionID, err := uuid.NewV7()
	if err != nil {
		s.internal(w, "generate admission id", err)
		return
	}
	// Builds are system-priority work and hold an Allocation like any other
	// admitted Sandbox.
	if _, err := q.CreateAdmissionRequest(ctx, store.CreateAdmissionRequestParams{
		ID: admissionID, SandboxID: sandboxID, Priority: "system", DeadlineAt: timestamptzPtr(&deadline),
	}); err != nil {
		s.internal(w, "enqueue build admission", err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.internal(w, "commit build", err)
		return
	}
	detail := map[string]any{
		"version": version.ID.String(), "source": "build",
		"cpu": s.cfg.BuildCPU, "memory": s.cfg.BuildMemory,
	}
	if len(contexts) > 0 {
		names := make([]string, 0, len(contexts))
		for _, ctx := range contexts {
			names = append(names, ctx.Name)
		}
		detail["contexts"] = names
	}
	if baseDigest != "" {
		detail["base"] = baseDigest
	}
	if names := referencedSecretNames(secretEnv); len(names) > 0 {
		detail["secrets"] = names
	}
	s.audit(ctx, p, "template.version.create", "template", snap.ID.String(), detail)
	s.changed(ctx)
	writeJSON(w, http.StatusCreated, templateVersionToDTO(version))
}
