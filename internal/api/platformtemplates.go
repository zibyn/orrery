package api

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/zibyn/orrery/internal/registry"
	"github.com/zibyn/orrery/internal/store"
)

// importPlatformTemplates imports configured platform_templates entries that
// are not already in the registry and syncs their descriptions (defaults.md).
// It runs in the background: a failing import must not block startup, and a
// Sandbox that needs the missing Template fails at create time.
func (s *Server) importPlatformTemplates(ctx context.Context) {
	if len(s.cfg.PlatformTemplates) == 0 {
		return
	}
	if s.cfg.RegistryPushAddr == "" {
		s.log.Warn("platform Templates configured without a registry; syncing descriptions only")
		for _, configured := range s.cfg.PlatformTemplates {
			if ctx.Err() != nil {
				return
			}
			if err := s.syncPlatformTemplateDescription(ctx, configured); err != nil {
				s.log.Error("sync platform Template description", "name", configured.Name, "error", err)
			}
		}
		return
	}
	for _, configured := range s.cfg.PlatformTemplates {
		if ctx.Err() != nil {
			return
		}
		if err := s.importPlatformTemplate(ctx, configured); err != nil {
			s.log.Error("import platform Template", "name", configured.Name, "ref", configured.Ref, "error", err)
		}
	}
}

// syncPlatformTemplateDescription writes the configured description onto an
// existing platform Template; a missing row is created by the importer.
func (s *Server) syncPlatformTemplateDescription(ctx context.Context, configured PlatformTemplate) error {
	template, err := s.q.GetPlatformTemplateByName(ctx, configured.Name)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return s.writePlatformTemplateDescription(ctx, template, configured.Description)
}

func (s *Server) writePlatformTemplateDescription(ctx context.Context, template store.Template, description string) error {
	if template.Description == description {
		return nil
	}
	return s.q.SetPlatformTemplateDescription(ctx, store.SetPlatformTemplateDescriptionParams{
		ID: template.ID, Description: description,
	})
}

func (s *Server) importPlatformTemplate(ctx context.Context, configured PlatformTemplate) error {
	pinned, err := registry.ParseSourceRef(configured.Ref)
	if err != nil {
		return err
	}
	// A configuration that names the platform registry by its Node-reachable
	// address must still be readable from the Control Plane.
	rewritten, err := registry.RewriteRegistry(pinned, s.cfg.RegistryAddr, s.cfg.RegistryPushAddr)
	if err != nil {
		return err
	}
	// Configuration is digest-only, so this never reaches the network.
	source, err := registry.Resolve(ctx, rewritten, nil)
	if err != nil {
		return err
	}
	digest := source.DigestStr()
	snap, err := s.q.GetPlatformTemplateByName(ctx, configured.Name)
	if err == nil {
		if err := s.writePlatformTemplateDescription(ctx, snap, configured.Description); err != nil {
			return err
		}
		snap.Description = configured.Description
		if snap.CurrentVersionID != nil {
			// Idempotent across restarts: the current ready version already
			// carries the configured digest.
			current, versionErr := s.q.GetTemplateVersion(ctx, store.GetTemplateVersionParams{
				ID: *snap.CurrentVersionID, TemplateID: snap.ID,
			})
			if versionErr == nil && current.State == string(TemplateVersionReady) &&
				current.Digest != nil && *current.Digest == digest {
				return nil
			}
		}
	}
	if errors.Is(err, pgx.ErrNoRows) {
		id, idErr := uuid.NewV7()
		if idErr != nil {
			return idErr
		}
		snap, err = s.q.CreateTemplate(ctx, store.CreateTemplateParams{
			ID: id, Name: configured.Name, Description: configured.Description,
		})
		if err != nil {
			if uniqueViolation(err) != "templates_owner_name" {
				return err
			}
			// Another instance won the race; use its row and still sync its
			// description.
			snap, err = s.q.GetPlatformTemplateByName(ctx, configured.Name)
			if err == nil {
				if descErr := s.writePlatformTemplateDescription(ctx, snap, configured.Description); descErr != nil {
					return descErr
				}
				snap.Description = configured.Description
			}
		}
	}
	if err != nil {
		return err
	}
	id, err := uuid.NewV7()
	if err != nil {
		return err
	}
	request, err := json.Marshal(createTemplateVersionRequest{Import: &templateImportRequest{Ref: configured.Ref}})
	if err != nil {
		return err
	}
	version, err := s.q.CreateTemplateVersion(ctx, store.CreateTemplateVersionParams{
		ID: id, TemplateID: snap.ID, State: string(TemplateVersionBuilding), Source: "import",
		Request: request,
	})
	if err != nil {
		return err
	}
	// runImport is synchronous here; the caller is already a background
	// goroutine, and the platform list is small.
	s.runImport(version.ID, snap.ID, registry.Repo(snap.ID, configured.Name), source, nil)
	return nil
}
