package client

import (
	"encoding/json"
	"time"
)

// Quota is a User's hard limit for GPUs and Sandboxes.
type Quota struct {
	GPUs      int32 `json:"gpus"`
	Sandboxes int32 `json:"sandboxes"`
}

// User is an account in the Control Plane.
type User struct {
	ID        string     `json:"id"`
	Name      string     `json:"name"`
	Email     *string    `json:"email"`
	IsAdmin   bool       `json:"is_admin"`
	Machine   bool       `json:"machine"` // no Polaris identity, API Tokens only
	Quota     Quota      `json:"quota"`
	CreatedAt time.Time  `json:"created_at"`
	DeletedAt *time.Time `json:"deleted_at"`
}

// UserList is one page of Users.
type UserList struct {
	Items      []User  `json:"items"`
	NextCursor *string `json:"next_cursor"`
}

// QuotaUsageItem is one resource family's limit and current usage.
type QuotaUsageItem struct {
	Limit int32 `json:"limit"`
	Used  int32 `json:"used"`
}

// UserQuota is the caller's quota and usage.
type UserQuota struct {
	GPUs      QuotaUsageItem `json:"gpus"`
	Sandboxes QuotaUsageItem `json:"sandboxes"`
}

// Token is an API Token's metadata; the bearer value is never returned here.
type Token struct {
	ID         string     `json:"id"`
	Kind       string     `json:"kind"`
	Name       string     `json:"name"`
	Scope      string     `json:"scope"`
	ExpiresAt  *time.Time `json:"expires_at"`
	LastUsedAt *time.Time `json:"last_used_at"`
	CreatedAt  time.Time  `json:"created_at"`
}

// CreatedToken is a Token together with its plaintext value, which the API
// returns only at creation time.
// CLILogin is a started device login (api.md §3).
type CLILogin struct {
	DeviceCode      string `json:"device_code"`
	UserCode        string `json:"user_code"`
	VerificationURI string `json:"verification_uri"`
	ExpiresIn       int    `json:"expires_in"`
	Interval        int    `json:"interval"`
}

// CLILoginToken is one poll's answer: Status is "pending" or "approved".
type CLILoginToken struct {
	Status string `json:"status"`
	Token  string `json:"token,omitempty"`
}

type CreatedToken struct {
	Token
	// Plaintext is the bearer value; the API never returns it again.
	Plaintext string `json:"token"`
}

// TokenList is one page of API Tokens.
type TokenList struct {
	Items      []Token `json:"items"`
	NextCursor *string `json:"next_cursor"`
}

// Secret is a named value available to Sandboxes as an environment variable.
type Secret struct {
	Name      string    `json:"name"`
	UpdatedAt time.Time `json:"updated_at"`
}

// SecretList is one page of Secrets.
type SecretList struct {
	Items      []Secret `json:"items"`
	NextCursor *string  `json:"next_cursor"`
}

// Audit is one audit log entry.
type Audit struct {
	ID            int64           `json:"id"`
	At            time.Time       `json:"at"`
	ActorUserID   *string         `json:"actor_user_id"`
	ActorName     *string         `json:"actor_name"`
	ActorTokenID  *string         `json:"actor_token_id"`
	Action        string          `json:"action"`
	TargetType    string          `json:"target_type"`
	TargetID      string          `json:"target_id"`
	CorrelationID *string         `json:"correlation_id"`
	Detail        json.RawMessage `json:"detail"`
}

// AuditList is one page of audit entries.
type AuditList struct {
	Items      []Audit `json:"items"`
	NextCursor *string `json:"next_cursor"`
}

// EnrollmentPacket lets an agent enroll with the Control Plane.
type EnrollmentPacket struct {
	ID        string    `json:"id"`
	Packet    string    `json:"packet"`
	ExpiresAt time.Time `json:"expires_at"`
}

// GPU is one card reported by a Node.
type GPU struct {
	UUID  string `json:"uuid"`
	Model string `json:"model"`
}

// Node is a compute node running the agent.
type Node struct {
	ID            string          `json:"id"`
	Name          string          `json:"name"`
	Status        string          `json:"status"`
	Paused        bool            `json:"paused"`
	LostAt        *time.Time      `json:"lost_at"`
	AgentVersion  *string         `json:"agent_version"`
	ProtoMajor    *int32          `json:"proto_major"`
	ProtoMinor    *int32          `json:"proto_minor"`
	LastSeenAt    *time.Time      `json:"last_seen_at"`
	RuntimeHealth *string         `json:"runtime_health"`
	Capabilities  json.RawMessage `json:"capabilities"`
	Hardware      json.RawMessage `json:"hardware"`
	GPUs          []GPU           `json:"gpus"`
	CreatedAt     time.Time       `json:"created_at"`
}

// NodeList is one page of Nodes.
type NodeList struct {
	Items      []Node  `json:"items"`
	NextCursor *string `json:"next_cursor"`
}

// CapacityGPU is the total and allocated count for one GPU model.
type CapacityGPU struct {
	Model     string `json:"model"`
	Total     int    `json:"total"`
	Allocated int    `json:"allocated"`
}

// CapacityNode is one Node's GPU capacity.
type CapacityNode struct {
	NodeID string        `json:"node_id"`
	Name   string        `json:"name"`
	Status string        `json:"status"`
	GPUs   []CapacityGPU `json:"gpus"`
}

// CapacityList is one page of Node capacity.
type CapacityList struct {
	Items      []CapacityNode `json:"items"`
	NextCursor *string        `json:"next_cursor"`
}

// UploadPut is one object an upload still needs, with its presigned URL.
type UploadPut struct {
	SHA256 string `json:"sha256"`
	URL    string `json:"url"`
}

// Upload is the server's answer to a manifest: the objects still missing.
type Upload struct {
	UploadID  string      `json:"upload_id"`
	ExpiresAt time.Time   `json:"expires_at"`
	Puts      []UploadPut `json:"puts"`
}

// DownloadURLs holds presigned URLs in the order the digests were requested.
type DownloadURLs struct {
	URLs []string `json:"urls"`
}

// Volume is a named directory in object storage, held by at most one
// Sandbox at a time (read-write) or mounted read-only by many.
type Volume struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	State string `json:"state"`
	Mode  string `json:"mode"`
	// HeadGenerationID is the Generation a new mount pins; null before the
	// first commit. A write names it as base_generation_id.
	HeadGenerationID *string    `json:"head_generation_id"`
	HeldBy           *string    `json:"held_by"`
	CommittedAt      *time.Time `json:"committed_at"`
	Size             int64      `json:"size"`
	// PendingMigration: migrated from a Workspace whose directory is still
	// on its Node (api.md §3).
	PendingMigration bool       `json:"pending_migration"`
	CreatedAt        time.Time  `json:"created_at"`
	DeletedAt        *time.Time `json:"deleted_at"`
}

// VolumeList is one page of Volumes.
type VolumeList struct {
	Items      []Volume `json:"items"`
	NextCursor *string  `json:"next_cursor"`
}

// SandboxVolume mounts a Volume (id, or name in a request) at an absolute
// Path in a Sandbox. Mode is "rw" or "ro" in a response.
type SandboxVolume struct {
	Volume string `json:"volume"`
	Path   string `json:"path"`
	Mode   string `json:"mode,omitempty"`
}

// Snapshot is a named image with versions.
type Snapshot struct {
	ID               string     `json:"id"`
	OwnerID          *string    `json:"owner_id"`
	Name             string     `json:"name"`
	CurrentVersionID *string    `json:"current_version_id"`
	CreatedAt        *time.Time `json:"created_at"`
	DeletedAt        *time.Time `json:"deleted_at,omitempty"`
}

// SnapshotList is one page of Snapshots.
type SnapshotList struct {
	Items      []Snapshot `json:"items"`
	NextCursor *string    `json:"next_cursor"`
}

// SnapshotVersion is one image version, built or imported.
type SnapshotVersion struct {
	ID             string          `json:"id"`
	SnapshotID     string          `json:"snapshot_id"`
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

// SnapshotVersionList is one page of Snapshot Versions.
type SnapshotVersionList struct {
	Items      []SnapshotVersion `json:"items"`
	NextCursor *string           `json:"next_cursor"`
}

// SnapshotImport imports an image from a registry.
type SnapshotImport struct {
	Ref        string  `json:"ref"`
	AuthSecret *string `json:"auth_secret,omitempty"`
}

// SnapshotBuild builds an image from a Dockerfile.
type SnapshotBuild struct {
	Dockerfile string            `json:"dockerfile"`
	Base       *string           `json:"base,omitempty"`
	Contexts   map[string]string `json:"contexts,omitempty"`
	Secrets    map[string]string `json:"secrets,omitempty"`
}

// SnapshotVersionRequest creates a Snapshot Version by import or build.
type SnapshotVersionRequest struct {
	Import *SnapshotImport `json:"import,omitempty"`
	Build  *SnapshotBuild  `json:"build,omitempty"`
}

// Service is a stable owner-scoped service name and port set. It owns no
// Sandbox; its ServiceEndpoints are the Sandboxes that serve it (api.md §3).
type Service struct {
	ID               string            `json:"id"`
	Name             string            `json:"name"`
	Ports            []int32           `json:"ports"`
	AllowedConsumers []string          `json:"allowed_consumers"`
	Endpoints        []ServiceEndpoint `json:"endpoints"`
}

// ServiceEndpoint is one member Sandbox of a Service. State and Address are the
// Sandbox's current values; Address is empty while it is not running. Only a
// Ready Endpoint enters DNS and the Access Edge.
type ServiceEndpoint struct {
	SandboxID string `json:"sandbox_id"`
	State     string `json:"state"`
	Address   string `json:"address"`
	Ready     bool   `json:"ready"`
}

// ServiceList is one page of Services.
type ServiceList struct {
	Items      []Service `json:"items"`
	NextCursor *string   `json:"next_cursor"`
}

// CreateServiceRequest is the body of POST /services.
type CreateServiceRequest struct {
	Name             string   `json:"name"`
	Ports            []int32  `json:"ports"`
	AllowedConsumers []string `json:"allowed_consumers,omitempty"`
}

// SandboxBinding is a consumer Sandbox's authorisation to use a Service. It
// stores no ports: Ports is the Service's whole port set.
type SandboxBinding struct {
	SandboxID   string  `json:"sandbox_id"`
	ServiceID   string  `json:"service_id"`
	ServiceName string  `json:"service_name"`
	Ports       []int32 `json:"ports"`
}

// SandboxBindingList is one page of a Sandbox's Bindings.
type SandboxBindingList struct {
	Items      []SandboxBinding `json:"items"`
	NextCursor *string          `json:"next_cursor"`
}

// SandboxGPU requests GPUs for a Sandbox.
type SandboxGPU struct {
	Count int32   `json:"count"`
	Model *string `json:"model,omitempty"`
}

// SandboxEgress is a Sandbox's Egress Mode: open (the default), none, or
// allowlist with a non-empty Allow of CIDR[:port] entries.
type SandboxEgress struct {
	Mode  string   `json:"mode"`
	Allow []string `json:"allow,omitempty"`
}

// SandboxLinks are the Sandboxes allowed to connect to this one (the
// target) on Ports; no Ports means every TCP and UDP port.
//
// Deprecated: raw Link is a low-level access edge that ticket 09 removes from
// the API. Create a Service, add the target as an Endpoint and let the consumer
// create a Binding instead.
type SandboxLinks struct {
	From  []string `json:"from"`
	Ports []int32  `json:"ports,omitempty"`
}

// CreateSandboxRequest is the body of POST /sandboxes.
type CreateSandboxRequest struct {
	Name     *string           `json:"name,omitempty"`
	Labels   map[string]string `json:"labels,omitempty"`
	Runtime  *string           `json:"runtime,omitempty"`
	Volumes  []SandboxVolume   `json:"volumes,omitempty"`
	Snapshot *string           `json:"snapshot,omitempty"`
	Secrets  map[string]string `json:"secrets,omitempty"`
	CPU      *float64          `json:"cpu,omitempty"`
	Memory   *int64            `json:"memory,omitempty"`
	// Disk is the immutable local hard ceiling in bytes. nil omits it and takes
	// the deployment default; 0 is unlimited only when that default is
	// unlimited, otherwise it is rejected (api.md §3).
	Disk     *int64         `json:"disk,omitempty"`
	GPU      *SandboxGPU    `json:"gpu,omitempty"`
	IdleStop *int32         `json:"idle_stop,omitempty"`
	Egress   *SandboxEgress `json:"egress,omitempty"`
	// Deprecated: use Service and SandboxBinding; raw Link is removed in 09.
	Links *SandboxLinks `json:"links,omitempty"`
}

// Sandbox is one running or pending Sandbox.
type Sandbox struct {
	ID      string            `json:"id"`
	Name    string            `json:"name"`
	Labels  map[string]string `json:"labels"`
	Runtime string            `json:"runtime"`
	Egress  SandboxEgress     `json:"egress"`
	// Deprecated: use Service and SandboxBinding; raw Link is removed in 09.
	Links   *SandboxLinks `json:"links,omitempty"`
	Address string        `json:"address"`
	State   string        `json:"state"`
	Cause   *string       `json:"cause"`
	// Stage and Reason are the safe startup diagnostic enums (api.md §3).
	// Both are absent on old records and old Agents.
	Stage    *string `json:"stage,omitempty"`
	Reason   *string `json:"reason,omitempty"`
	NodeID   *string `json:"node_id"`
	Snapshot string  `json:"snapshot"`
	CPU      float64 `json:"cpu"`
	Memory   int64   `json:"memory"`
	// Disk is the effective immutable hard ceiling in bytes; 0 is unlimited.
	// A Server that predates the field omits it, which also decodes as 0.
	Disk          int64           `json:"disk"`
	GPU           *SandboxGPU     `json:"gpu,omitempty"`
	IdleStop      int32           `json:"idle_stop"`
	Volumes       []SandboxVolume `json:"volumes"`
	Conditions    []string        `json:"conditions"`
	CommitPending bool            `json:"commit_pending"`
	QueuePosition *int64          `json:"queue_position,omitempty"`
	BlockedReason *string         `json:"blocked_reason,omitempty"`
	CreatedAt     time.Time       `json:"created_at"`
}

// SandboxList is one page of Sandboxes.
type SandboxList struct {
	Items      []Sandbox `json:"items"`
	NextCursor *string   `json:"next_cursor"`
}

// PTY is the terminal size requested when creating a PTY Exec.
type PTY struct {
	Rows uint16 `json:"rows"`
	Cols uint16 `json:"cols"`
}

// ExecRequest creates an Exec.
type ExecRequest struct {
	Argv    []string          `json:"argv"`
	Env     map[string]string `json:"env,omitempty"`
	Secrets map[string]string `json:"secrets,omitempty"`
	Cwd     string            `json:"cwd,omitempty"`
	Timeout *int64            `json:"timeout,omitempty"`
	Stdin   *string           `json:"stdin,omitempty"`
	PTY     *PTY              `json:"pty,omitempty"`
}

// ExecResult is how an Exec ended.
type ExecResult struct {
	Cause string `json:"cause"`
	// Stage and Reason are the safe diagnostic enums (api.md §3); absent when
	// the failure is not confirmed or the result predates them.
	Stage    *string `json:"stage,omitempty"`
	Reason   *string `json:"reason,omitempty"`
	ExitCode *int32  `json:"exit_code,omitempty"`
	Signal   *int32  `json:"signal,omitempty"`
}

// SandboxGPUUsage is one whole card allocated to the Sandbox. A nil field means
// the driver could not report it this round.
type SandboxGPUUsage struct {
	UUID               string   `json:"uuid"`
	UtilizationPercent *float64 `json:"utilization_percent"`
	MemoryUsedBytes    *uint64  `json:"memory_used_bytes"`
	MemoryTotalBytes   *uint64  `json:"memory_total_bytes"`
}

// SandboxUsage is the latest runtime sample attributed to the Sandbox's
// current Node and generation. A nil measurement means unknown, never zero;
// Freshness is fresh, stale or unavailable (api.md §3).
type SandboxUsage struct {
	SampledAt        *time.Time        `json:"sampled_at"`
	Freshness        string            `json:"freshness"`
	CPUcores         *float64          `json:"cpu_cores"`
	MemoryBytes      *uint64           `json:"memory_bytes"`
	MemoryLimitBytes *uint64           `json:"memory_limit_bytes"`
	GPUs             []SandboxGPUUsage `json:"gpus"`
	DiskBytes        *int64            `json:"disk_bytes"`
	Unavailable      []string          `json:"unavailable"`
}

// Exec is one command execution.
type Exec struct {
	ID           string      `json:"id"`
	SandboxID    string      `json:"sandbox_id"`
	Argv         []string    `json:"argv"`
	Cwd          string      `json:"cwd"`
	Timeout      *int32      `json:"timeout"`
	State        string      `json:"state"`
	Result       *ExecResult `json:"result"`
	LogTruncated bool        `json:"log_truncated"`
	AcceptedAt   time.Time   `json:"accepted_at"`
	StartedAt    *time.Time  `json:"started_at"`
	FinishedAt   *time.Time  `json:"finished_at"`
	DeadlineAt   *time.Time  `json:"deadline_at"`
}

// ExecList is one page of Execs.
type ExecList struct {
	Items      []Exec  `json:"items"`
	NextCursor *string `json:"next_cursor"`
}

// Frame is one page of an Execution Log (api.md §4).
type Frame struct {
	Seq      int64  `json:"seq"`
	Stream   string `json:"stream"`
	Data     string `json:"data"`
	Encoding string `json:"encoding,omitempty"`
}

// FileEntry is one directory entry of a Sandbox or Volume.
type FileEntry struct {
	Path       string    `json:"path"`
	Name       string    `json:"name"`
	Type       string    `json:"type"`
	Size       int64     `json:"size"`
	Mode       uint32    `json:"mode"`
	ModTime    time.Time `json:"mod_time"`
	LinkTarget *string   `json:"link_target,omitempty"`
}

// FileList is one directory listing.
type FileList struct {
	Items []FileEntry `json:"items"`
}

// PortTicket is a short-lived URL for a Sandbox port.
type PortTicket struct {
	URL string `json:"url"`
}

// Request bodies.

// TokenRequest creates an API Token.
type TokenRequest struct {
	Name      string     `json:"name"`
	Scope     string     `json:"scope"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

// UpdateUserRequest patches a User; nil fields are left unchanged.
type UpdateUserRequest struct {
	Name  *string `json:"name,omitempty"`
	Email *string `json:"email,omitempty"`
}

// AuditParams filters GET /audit.
type AuditParams struct {
	Actor      string
	Action     string
	Target     string
	TargetType string
	From       string
	To         string
	Limit      int
	Cursor     string
}

// ListSandboxesParams filters GET /sandboxes.
type ListSandboxesParams struct {
	Owner  string
	State  string
	Label  string
	Node   string
	HasGPU bool
	Limit  int
	Cursor string
}
