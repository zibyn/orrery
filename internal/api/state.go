package api

// SandboxState is the lifecycle condition of a Sandbox independently of its
// Runtime instance (GLOSSARY.md). The database stores it as text and enforces
// the same set with a CHECK constraint (schema.md).
type SandboxState string

const (
	SandboxPending      SandboxState = "pending"
	SandboxProvisioning SandboxState = "provisioning"
	SandboxReady        SandboxState = "ready"
	SandboxStopping     SandboxState = "stopping"
	SandboxStopped      SandboxState = "stopped"
	SandboxDeleting     SandboxState = "deleting"
	SandboxDeleted      SandboxState = "deleted"
	SandboxFailed       SandboxState = "failed"
)

// SandboxKind distinguishes a caller's Sandbox from the internal row a
// Template build runs.
type SandboxKind string

const (
	SandboxKindUser  SandboxKind = "user"
	SandboxKindBuild SandboxKind = "build"
)

// SandboxDesiredState is the lifecycle the caller asked a Sandbox to reach.
type SandboxDesiredState string

const (
	SandboxDesiredRunning SandboxDesiredState = "running"
	SandboxDesiredStopped SandboxDesiredState = "stopped"
	SandboxDesiredDeleted SandboxDesiredState = "deleted"
)

// TemplateVersionState is the lifecycle of an import or build (api.md §3).
type TemplateVersionState string

const (
	TemplateVersionBuilding  TemplateVersionState = "building"
	TemplateVersionReady     TemplateVersionState = "ready"
	TemplateVersionFailed    TemplateVersionState = "failed"
	TemplateVersionCancelled TemplateVersionState = "cancelled"
)

// The wire names in lifecycle order, used by the OpenAPI document.
var (
	sandboxStateNames = []string{
		string(SandboxPending), string(SandboxProvisioning), string(SandboxReady),
		string(SandboxStopping), string(SandboxStopped), string(SandboxDeleting),
		string(SandboxDeleted), string(SandboxFailed),
	}
	templateVersionStateNames = []string{
		string(TemplateVersionBuilding), string(TemplateVersionReady),
		string(TemplateVersionFailed), string(TemplateVersionCancelled),
	}
)
