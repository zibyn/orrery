package agent

import (
	"strings"

	"github.com/zibyn/orrery/internal/nodeproto"
	"github.com/zibyn/orrery/internal/supervisor"
)

const (
	probeImage      = "alpine:3.22"
	probeMemory     = int64(64 << 20)
	probeWorkdir    = "/workspace"
	probeSupervisor = "/.orrery/bin/supervisor"
	probeLinkPort   = 8080 // the Link self-check target listens here
	probePrefix     = "orrery-probe-"
)

// probeTargetName is the Link self-check's target probe, named after the
// source probe so adopt leaves both alone. The source's ID must not prefix
// the target's: runsc resolves container IDs by prefix (#237).
func probeTargetName(probe string) string {
	return strings.Replace(probe, probePrefix, probePrefix+"target-", 1)
}

// withTemplateBuild adds the BuildKit endpoint self-check to a Runtime report.
// It is independent of the Runtime type (runtime.md §12): a Local Node with a
// reachable BuildKit endpoint builds too.
func withTemplateBuild(report nodeproto.CapabilityReport, ok bool) nodeproto.CapabilityReport {
	report.Entries = append(report.Entries, nodeproto.CapabilityEntry{
		Name: nodeproto.CapTemplateBuild, Value: capValue(ok),
	})
	return report
}

// capValue is the capability value a self-check's ok maps to.
func capValue(ok bool) string {
	if ok {
		return nodeproto.ValueEnforced
	}
	return nodeproto.ValueUnsupported
}

// probeChecks are the probe's checks beyond the Supervisor's readback.
type probeChecks struct {
	limits, gpuVisible, egress, links, serviceDNS, runsc, diskQuota bool
}

// capabilities is the containerd Node's Runtime report from its probe.
// kernel_isolation is enforced only under runsc.
func capabilities(r supervisor.Result, checks probeChecks) nodeproto.CapabilityReport {
	pidNS, mntNS := supervisor.NamespaceID("/proc/self/ns/pid"), supervisor.NamespaceID("/proc/self/ns/mnt")
	isolated := r.PIDNamespace != "" && r.PIDNamespace != pidNS &&
		r.MountNamespace != "" && r.MountNamespace != mntNS
	return nodeproto.CapabilityReport{
		RuntimeProvider: ProviderContainerd,
		Entries: []nodeproto.CapabilityEntry{
			{Name: nodeproto.CapProcessMountNamespace, Value: capValue(isolated)},
			{Name: nodeproto.CapCPUMemoryPIDLimits, Value: capValue(checks.limits)},
			{Name: nodeproto.CapWorkdirWritable, Value: capValue(r.WorkdirWritable)},
			{Name: nodeproto.CapExecSupervisor, Value: nodeproto.ValueEnforced},
			// Whole-card visibility is enforced by CDI; GPU memory limits stay
			// unsupported.
			{Name: nodeproto.CapGPUDeviceVisibility, Value: capValue(checks.gpuVisible)},
			{Name: nodeproto.CapGPUMemoryLimit, Value: nodeproto.ValueUnsupported},
			{Name: nodeproto.CapDiskCapacityQuota, Value: capValue(checks.diskQuota)},
			{Name: nodeproto.CapArbitraryMounts, Value: nodeproto.ValueUnsupported},
			{Name: nodeproto.CapKernelIsolation, Value: capValue(checks.runsc)},
			{Name: nodeproto.CapEgressPolicy, Value: capValue(checks.egress)},
			{Name: nodeproto.CapSandboxLinks, Value: capValue(checks.links)},
			{Name: nodeproto.CapServiceDNS, Value: capValue(checks.serviceDNS)},
			// template_build is added by the Agent from the BuildKit endpoint
			// self-check, independent of the Runtime (runtime.md §12).
		},
	}
}
