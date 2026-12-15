// Package nodeproto holds the version, capability, and observation-phase
// vocabulary shared by the Control Plane and the Node Agent
// (docs/spec/node-protocol.md).
package nodeproto

import "encoding/json"

// Protocol version of this implementation. The Control Plane upgrades first,
// so an older Agent minor is accepted and an Agent from a newer minor is
// refused.
const (
	Major uint32 = 1
	Minor uint32 = MinorServiceNetwork
)

// Feature minors group messages and capabilities introduced by one protocol
// minor (node-protocol.md). A gate should name the minor whose feature it
// needs rather than repeating a literal.
const (
	// MinorSandboxLinks carries SandboxLinks (compiled Access Edges).
	MinorSandboxLinks uint32 = 5
	// MinorCommitSandbox carries CommitSandbox.
	MinorCommitSandbox uint32 = 8
	// MinorDiskQuota carries immutable disk quota accounting.
	MinorDiskQuota uint32 = 9
	// MinorServiceNetwork carries Services, CreateSandbox.dns_zone,
	// SandboxAccessTarget and the service_dns capability.
	MinorServiceNetwork uint32 = 10
)

// MinorAtLeast reports whether an Agent's reported protocol minor is at least
// minor. An Agent that never reported a minor is older than every feature.
func MinorAtLeast(agentMinor *int32, minor uint32) bool {
	return agentMinor != nil && *agentMinor >= int32(minor)
}

// Capability names are the Runtime Provider facts a Node self-checks
// Values are "enforced", "best_effort" or "unsupported".
const (
	ValueEnforced    = "enforced"
	ValueBestEffort  = "best_effort"
	ValueUnsupported = "unsupported"

	CapProcessMountNamespace = "process_mount_namespace"
	CapCPUMemoryPIDLimits    = "cpu_memory_pid_limits"
	CapWorkdirWritable       = "workdir_writable"
	CapGPUDeviceVisibility   = "gpu_device_visibility"
	CapGPUMemoryLimit        = "gpu_memory_limit"
	CapDiskCapacityQuota     = "disk_capacity_quota"
	CapExecSupervisor        = "exec_supervisor"
	CapArbitraryMounts       = "arbitrary_mounts_privileged_mode"
	// CapTemplateBuild is the Runtime's ability to run a Template build on the
	// host build API. It is optional: Local Runtime reports it unsupported and
	// the Scheduler filters build rows to Nodes that enforce it.
	CapTemplateBuild = "template_build"
	// CapKernelIsolation is enforced only by a runsc containerd Node
	//
	CapKernelIsolation = "kernel_isolation"
	// CapEgressPolicy is enforced only after the registration egress
	// self-check passes (runtime.md §13).
	CapEgressPolicy = "egress_policy"
	// CapSandboxLinks is enforced only after the registration Access Edge
	// self-check passes (runtime.md §13).
	CapSandboxLinks = "sandbox_links"
	// CapServiceDNS is enforced only after the registration gateway DNS
	// self-check passes (runtime.md §13).
	CapServiceDNS = "service_dns"
)

// Required lists the capabilities a container Runtime must enforce before the
// Scheduler places work there.
var Required = []string{
	CapProcessMountNamespace,
	CapCPUMemoryPIDLimits,
	CapWorkdirWritable,
	CapExecSupervisor,
}

// RequiredFor is the capability set a Node's Provider must enforce. Local
// Runtime reports process/mount namespace unsupported by design, and a caller
// accepts that by requesting runtime: local, so that one capability is not
// required of it. Everything else still is.
func RequiredFor(provider string) []string {
	if provider == "local" {
		return []string{CapCPUMemoryPIDLimits, CapWorkdirWritable, CapExecSupervisor}
	}
	return Required
}

// SandboxPhase is what a Node observes about a Sandbox's Runtime. Phases are
// not SandboxState values: a running Runtime maps to a ready Sandbox.
type SandboxPhase string

const (
	SandboxPhaseRunning      SandboxPhase = "running"
	SandboxPhaseGone         SandboxPhase = "gone"
	SandboxPhaseCreateFailed SandboxPhase = "create_failed"
	// The Runtime ended and the filesystem is being committed (runtime.md §16).
	SandboxPhaseCommitting   SandboxPhase = "committing"
	SandboxPhaseCommitFailed SandboxPhase = "commit_failed"
	// The Node evicted a stopped Sandbox's cached diff (runtime.md §16), so
	// it is no longer the placement preference.
	SandboxPhaseDiskDropped SandboxPhase = "disk_dropped"
)

// Compatible applies the protocol version rule: a different major or a newer
// minor is refused; an older minor is accepted and the Node is `outdated`.
func Compatible(major, minor uint32) (accepted, outdated bool) {
	return compatible(Major, Minor, major, minor)
}

func compatible(cpMajor, cpMinor, agentMajor, agentMinor uint32) (accepted, outdated bool) {
	if agentMajor != cpMajor || agentMinor > cpMinor {
		return false, false
	}
	return true, agentMinor < cpMinor
}

// CapabilityReport is the stored form of the Capabilities message. GPUs live
// in their own table, so they are not repeated here.
type CapabilityReport struct {
	RuntimeProvider string            `json:"runtime_provider"`
	Entries         []CapabilityEntry `json:"entries"`
}

type CapabilityEntry struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// CoreEnforced reports whether every capability the Node's Provider requires
// is enforced in the stored report.
func CoreEnforced(raw json.RawMessage) bool {
	values := storedValues(raw)
	for _, name := range RequiredFor(RuntimeProvider(raw)) {
		if values[name] != ValueEnforced {
			return false
		}
	}
	return true
}

// CapabilityEnforced reports whether one capability is enforced in the stored
// report. An absent capability is not enforced.
func CapabilityEnforced(raw json.RawMessage, name string) bool {
	return storedValues(raw)[name] == ValueEnforced
}

// CapabilityValue returns a stored capability's value, or "" when the Node
// never reported it.
func CapabilityValue(raw json.RawMessage, name string) string {
	return storedValues(raw)[name]
}

// RuntimeProvider is the Node's one Runtime Provider (containerd or
// local), or "" when the Node has not reported Capabilities.
func RuntimeProvider(raw json.RawMessage) string {
	var report CapabilityReport
	if len(raw) == 0 || json.Unmarshal(raw, &report) != nil {
		return ""
	}
	return report.RuntimeProvider
}

func storedValues(raw json.RawMessage) map[string]string {
	var report CapabilityReport
	if len(raw) == 0 || json.Unmarshal(raw, &report) != nil {
		return nil
	}
	values := make(map[string]string, len(report.Entries))
	for _, entry := range report.Entries {
		values[entry.Name] = entry.Value
	}
	return values
}
