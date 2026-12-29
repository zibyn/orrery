package agent

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"

	nodev1 "github.com/zibyn/orrery/gen/node/v1"
	"github.com/zibyn/orrery/internal/nodeproto"
	"github.com/zibyn/orrery/internal/supervisor"
)

// noGenerationFence skips the stale-generation check. CancelExec uses it: the
// persistent cancel intent outlives the Sandbox generation it was created
// under (runtime.md §5). Real generations start at 1, so -1 never collides.
const noGenerationFence int64 = -1

// commandRunner applies Control commands. Commands are idempotent and the
// generation is the fence: a command older than the last one seen for that
// resource is rejected. Slow commands run off the receive loop and
// serialize per resource (runtime.md §9).
type commandRunner struct {
	ctx  context.Context
	rt   *Runtime
	send func(*nodev1.AgentMessage)

	mu    sync.Mutex
	gens  map[string]int64
	locks map[string]*sync.Mutex
	// checked is closed once the startup self-check has reported Capabilities.
	checked chan struct{}
	// The Control Plane sends each set once, so a failed apply is retried here.
	peers, links latestApply
}

// networkRetryMin and networkRetryMax bound the backoff between re-applies of
// a failed MeshPeers or SandboxLinks set.
var networkRetryMin, networkRetryMax = time.Second, 30 * time.Second

// latestApply applies full sets in order and re-applies the latest one with
// backoff until it succeeds, a newer set supersedes it, or ctx ends (#252).
type latestApply struct {
	mu    sync.Mutex
	seq   int
	timer *time.Timer
}

func (l *latestApply) apply(ctx context.Context, what string, fn func() error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.seq++
	if l.timer != nil {
		l.timer.Stop()
	}
	l.try(ctx, what, l.seq, networkRetryMin, fn)
}

// try runs fn under l.mu, so a retry cannot overtake a newer set.
func (l *latestApply) try(ctx context.Context, what string, seq int, delay time.Duration, fn func() error) {
	if seq != l.seq || ctx.Err() != nil {
		return
	}
	err := fn()
	if err == nil {
		return
	}
	slog.Warn("apply "+what, "error", err, "retry_in", delay)
	l.timer = time.AfterFunc(delay, func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.try(ctx, what, seq, min(delay*2, networkRetryMax), fn)
	})
}

func newCommandRunner(ctx context.Context, rt *Runtime, send func(*nodev1.AgentMessage)) *commandRunner {
	return &commandRunner{
		ctx: ctx, rt: rt, send: send,
		gens:    make(map[string]int64),
		locks:   make(map[string]*sync.Mutex),
		checked: make(chan struct{}),
	}
}

// selfChecked releases the commands that wait for the Capabilities.
func (c *commandRunner) selfChecked() { close(c.checked) }

// afterSelfCheck orders a command that places new work after the self-check:
// Create and Build depend on the capability state (egress_policy,
// template_build), while commands for running Sandboxes are served at once.
// The Reconciler re-sends a command lost to a dropped stream.
func (c *commandRunner) afterSelfCheck() error {
	select {
	case <-c.checked:
		// A stream that ended after its self-check releases nothing.
		return c.ctx.Err()
	case <-c.ctx.Done():
		return c.ctx.Err()
	}
}

func (c *commandRunner) handle(msg *nodev1.ControlMessage) {
	switch m := msg.Message.(type) {
	case *nodev1.ControlMessage_CreateSandbox:
		cmd := m.CreateSandbox
		sbID, err := uuid.Parse(cmd.SandboxId)
		if err != nil {
			c.result(cmd.CommandId, "invalid sandbox id")
			return
		}
		go c.run("sandbox:"+cmd.SandboxId, cmd.CommandId, cmd.Generation, func() error {
			if err := c.afterSelfCheck(); err != nil {
				return err
			}
			cause, err := c.rt.createSandbox(c.ctx, &createSandboxSpec{
				sandboxID:   sbID,
				generation:  cmd.Generation,
				imageDigest: cmd.ImageDigest,
				cpu:         cmd.Limits.GetCpu(),
				memory:      cmd.Limits.GetMemory(),
				disk:        cmd.Limits.GetDisk(),
				gpuUUIDs:    cmd.GpuUuids,
				volumes:     volumeMounts(cmd.Volumes),
				egress:      egressModeOf(cmd.Egress),
				linkTarget:  cmd.LinkTarget,
				dnsZone:     cmd.DnsZone,
				restore:     cmd.GetRestore().GetGenerationId(),
			})
			if err != nil {
				c.reportSandbox(cmd.SandboxId, cmd.Generation, nodeproto.SandboxPhaseCreateFailed, cause, false, "sandbox_create", supervisor.FailureReason(err))
				return err
			}
			c.observeSandbox(cmd.SandboxId, cmd.Generation, nodeproto.SandboxPhaseRunning, "")
			return nil
		})
	case *nodev1.ControlMessage_StopSandbox:
		cmd := m.StopSandbox
		sbID, err := uuid.Parse(cmd.SandboxId)
		if err != nil {
			c.result(cmd.CommandId, "invalid sandbox id")
			return
		}
		go c.run("sandbox:"+cmd.SandboxId, cmd.CommandId, cmd.Generation, func() error {
			return c.stopSandbox(sbID, cmd.Generation)
		})
	case *nodev1.ControlMessage_CommitSandbox:
		cmd := m.CommitSandbox
		sbID, err := uuid.Parse(cmd.SandboxId)
		if err != nil {
			c.result(cmd.CommandId, "invalid sandbox id")
			return
		}
		// Its own key: a commit must not hold up the Sandbox's Execs, and the
		// commitLock orders it with the periodic and stop commits.
		go c.run("commit:"+cmd.SandboxId, cmd.CommandId, cmd.Generation, func() error {
			return c.rt.commitSandbox(c.ctx, sbID, cmd.Generation, cmd.Request)
		})
	case *nodev1.ControlMessage_DropSandboxDisk:
		cmd := m.DropSandboxDisk
		sbID, err := uuid.Parse(cmd.SandboxId)
		if err != nil {
			c.result(cmd.CommandId, "invalid sandbox id")
			return
		}
		// Sent once the Sandbox is deleted: no generation follows, so the
		// Sandbox's lock is taken without a fence.
		go c.run("disk:"+cmd.SandboxId, cmd.CommandId, noGenerationFence, func() error {
			return c.rt.dropSandboxDisk(c.ctx, sbID)
		})
	case *nodev1.ControlMessage_StartExec:
		cmd := m.StartExec
		sandboxID, err := uuid.Parse(cmd.SandboxId)
		if err != nil {
			c.result(cmd.CommandId, "invalid sandbox id")
			return
		}
		execID, err := uuid.Parse(cmd.ExecId)
		if err != nil {
			c.result(cmd.CommandId, "invalid exec id")
			return
		}
		// StartExec shares the Sandbox key: it must not overtake a Stop or run
		// against a newer generation.
		go c.run("sandbox:"+cmd.SandboxId, cmd.CommandId, cmd.Generation, func() error {
			return c.rt.driver.startExec(c.ctx, sandboxID, execID, cmd)
		})
	case *nodev1.ControlMessage_CancelExec:
		cmd := m.CancelExec
		execID, err := uuid.Parse(cmd.ExecId)
		if err != nil {
			c.result(cmd.CommandId, "invalid exec id")
			return
		}
		sandboxID, err := uuid.Parse(cmd.SandboxId)
		if err != nil {
			c.result(cmd.CommandId, "invalid sandbox id")
			return
		}
		go c.run("exec:"+cmd.ExecId, cmd.CommandId, noGenerationFence, func() error {
			return c.rt.cancelExec(c.ctx, sandboxID, execID)
		})
	case *nodev1.ControlMessage_BuildTemplate:
		cmd := m.BuildTemplate
		versionID, err := uuid.Parse(cmd.VersionId)
		if err != nil {
			c.result(cmd.CommandId, "invalid version id")
			return
		}
		sandboxID, err := uuid.Parse(cmd.SandboxId)
		if err != nil {
			c.result(cmd.CommandId, "invalid sandbox id")
			return
		}
		execID, err := uuid.Parse(cmd.ExecId)
		if err != nil {
			c.result(cmd.CommandId, "invalid exec id")
			return
		}
		// TemplateVersions have no generation; the version id keys the lock.
		// Buildx is canceled through the Exec id, not a Supervisor socket.
		go c.run("build:"+cmd.VersionId, cmd.CommandId, noGenerationFence, func() error {
			if err := c.afterSelfCheck(); err != nil {
				return err
			}
			return c.rt.buildTemplate(c.ctx, cmd, versionID, sandboxID, execID)
		})
	case *nodev1.ControlMessage_OpenTunnel:
		cmd := m.OpenTunnel
		var serve func(context.Context, string) error
		switch {
		case cmd.GetAgentHttp() != nil:
			serve = c.rt.openTunnel
		case cmd.GetSandboxPort() != nil:
			target := cmd.GetSandboxPort()
			serve = func(ctx context.Context, tunnelID string) error {
				return c.rt.forwardSandboxPort(ctx, tunnelID, target)
			}
		default:
			c.result(cmd.CommandId, "unsupported tunnel target")
			return
		}
		go c.run("tunnel:"+cmd.TunnelId, cmd.CommandId, noGenerationFence, func() error {
			return serve(c.ctx, cmd.TunnelId)
		})
	case *nodev1.ControlMessage_MeshPeers:
		// Applied inline so successive full sets land in order; a Node
		// without Mesh ignores it (runtime.md §15).
		if c.rt.mesh != nil {
			c.peers.apply(c.ctx, "mesh peers", func() error { return c.rt.mesh.apply(m.MeshPeers.Peers) })
		}
	case *nodev1.ControlMessage_SandboxLinks:
		// Inline for the same reason: each set replaces the last whole.
		c.links.apply(c.ctx, "sandbox links", func() error { return c.rt.driver.setLinks(c.ctx, m.SandboxLinks.Links) })
	case *nodev1.ControlMessage_Services:
		// Inline: each set replaces the last whole, and the resolver reads the
		// latest snapshot per query (node-protocol.md).
		if d, ok := c.rt.driver.(serviceDNSDriver); ok {
			d.setServices(m.Services.Services)
		}
	case *nodev1.ControlMessage_SandboxAccessTarget:
		cmd := m.SandboxAccessTarget
		sbID, err := uuid.Parse(cmd.SandboxId)
		if err != nil {
			slog.Warn("SandboxAccessTarget with an invalid sandbox id", "sandbox_id", cmd.SandboxId)
			return
		}
		// Serialized with the Sandbox's other commands so a Stop cannot race the
		// mark; there is no command id, so nothing is reported back.
		go func() {
			err := c.serialize("sandbox:"+cmd.SandboxId, noGenerationFence, func() error {
				return c.rt.driver.markAccessTarget(c.ctx, sbID)
			})
			if err != nil {
				slog.Warn("mark Access Edge target", "sandbox_id", sbID, "error", err)
			}
		}()
	}
}

func (c *commandRunner) run(key, commandID string, generation int64, fn func() error) {
	err := c.serialize(key, generation, fn)
	commandFailed(commandID, err)
	c.result(commandID, errString(err))
}

// stopSandbox ends a Sandbox and commits its filesystem, reporting under the
// stop's generation.
func (c *commandRunner) stopSandbox(id uuid.UUID, generation int64) error {
	return c.rt.stopSandbox(c.ctx, id, generation, func(phase nodeproto.SandboxPhase, cause string, retrying bool) {
		c.reportSandbox(id.String(), generation, phase, cause, retrying, "", "")
	})
}

// runtimeDied takes a dead Runtime through the stop's commit path, in line
// with the Sandbox's commands (runtime.md §16).
func (c *commandRunner) runtimeDied(sandboxID string, generation int64) {
	id, err := uuid.Parse(sandboxID)
	if err != nil {
		return
	}
	if err := c.serialize("sandbox:"+sandboxID, generation, func() error {
		return c.stopSandbox(id, generation)
	}); err != nil {
		slog.Warn("commit a dead Runtime", "sandbox_id", sandboxID, "error", err)
	}
}

var (
	errStaleGeneration = errors.New("stale generation")
	errSuperseded      = errors.New("superseded by a newer generation")
)

// serialize runs fn under key's lock unless a newer generation was seen. A
// noGenerationFence command shares the lock but neither checks nor updates the
// generation fence.
func (c *commandRunner) serialize(key string, generation int64, fn func() error) error {
	c.mu.Lock()
	if generation != noGenerationFence {
		if generation < c.gens[key] {
			c.mu.Unlock()
			return errStaleGeneration
		}
		c.gens[key] = generation
	}
	lock := c.locks[key]
	if lock == nil {
		lock = &sync.Mutex{}
		c.locks[key] = lock
	}
	c.mu.Unlock()

	lock.Lock()
	defer lock.Unlock()
	if generation != noGenerationFence {
		c.mu.Lock()
		stale := c.gens[key] != generation // a newer command arrived while waiting
		c.mu.Unlock()
		if stale {
			return errSuperseded
		}
	}
	return fn()
}

// commandFailed logs the error a command reports to the Control Plane; without
// it the Agent's log says nothing about a command that never applied.
func commandFailed(commandID string, err error) {
	if err != nil {
		slog.Warn("command failed", "command_id", commandID, "error", err)
	}
}

// observeSandbox reports a phase; `running` carries the address recorded at
// Create (node-protocol.md).
func (c *commandRunner) observeSandbox(id string, generation int64, phase nodeproto.SandboxPhase, cause string) {
	c.reportSandbox(id, generation, phase, cause, false, "", "")
}

// reportSandbox is observeSandbox with commit_retrying for `committing`.
func (c *commandRunner) reportSandbox(id string, generation int64, phase nodeproto.SandboxPhase, cause string, retrying bool, stage, reason string) {
	var address string
	if phase == nodeproto.SandboxPhaseRunning {
		if sbID, err := uuid.Parse(id); err == nil {
			address = recordedAddress(c.rt.dataRoot, sbID)
		}
	}
	c.send(&nodev1.AgentMessage{Message: &nodev1.AgentMessage_SandboxObserved{
		SandboxObserved: &nodev1.SandboxObserved{
			SandboxId: id, Generation: generation, Phase: string(phase), Cause: cause, Address: address,
			CommitRetrying: retrying, Stage: stage, Reason: reason,
		},
	}})
}

func (c *commandRunner) result(commandID, detail string) {
	c.send(&nodev1.AgentMessage{Message: &nodev1.AgentMessage_CommandResult{
		CommandResult: &nodev1.CommandResult{CommandId: commandID, Error: detail},
	}})
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
