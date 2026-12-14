# Agent Sandbox Platform

This context defines the resources and trust boundaries for agent-driven remote development and GPU execution.

## Resources and execution

**Sandbox**:
A short-lived isolated execution instance that runs commands and interactive sessions over its own filesystem and optional Volumes. Its filesystem belongs to it: it survives stop and start, can start again on another Node, and is deleted with the Sandbox. It does not own the lifecycle of Volumes.
_Avoid_: Workspace, container (when referring to the platform resource)

**Volume**:
A named directory a User creates, mounts into Sandboxes, and deletes explicitly. It is bound to no Node and is not owned by any Sandbox. Its mode is fixed at creation: a `rw` Volume has one Sandbox holder and is writable there; a `ro` Volume may be mounted read-only by any number of Sandboxes, each mount pinned to the head Generation it read when created or started. A User may also write a Volume through the API without a Sandbox.
_Avoid_: Workspace, persistent Workspace, Drive, Resource

**Generation**:
An immutable committed state of a Sandbox's filesystem or of a Volume, kept in object storage. A Sandbox or Volume restores from its head Generation on any Node; what was written after it is lost with the Node.
_Avoid_: checkpoint, backup, Snapshot

**Snapshot**:
An immutable, reusable software-environment template. It excludes what a Sandbox writes to its filesystem, Volumes, Secrets, and running processes.
_Avoid_: Generation, process checkpoint

**SnapshotVersion**:
An immutable image of a Snapshot, built from a base and declared build inputs or imported by digest. Its inputs are traceable; rebuilding them is not promised to yield the same result.
_Avoid_: Generation, running Sandbox

**Platform Snapshot**:
A Snapshot given by deployment configuration and readable by every User. It is a recommended starting point for Sandboxes and builds, not a restriction.
_Avoid_: platform base image, base layer, approved image

## Execution and infrastructure

**Exec**:
A durable execution intent representing one requested command or interactive operation.
_Avoid_: terminal session, process

**Idempotency Key**:
A caller-supplied identity for one requested operation, used to make a repeat return the existing result instead of performing the operation again.
_Avoid_: retry token

**Cancellation**:
A durable request to stop an Exec; it is distinct from the eventual observation that the execution has stopped.
_Avoid_: immediate termination

**Timeout**:
A platform-enforced execution deadline that produces a timed-out terminal result when the command does not finish in time.
_Avoid_: cancellation (when the cause matters)

**Execution Log**:
The ordered, durable output record of a non-interactive Exec, resumable by sequence and distinct from a live stream attachment. A PTY's output is not an Execution Log.
_Avoid_: terminal session

**PTY Attachment**:
A live input/output connection to an Exec running in PTY mode. Reattaching observes the same execution and does not start another one. Any number of attachments may send input; a PTY left with no attachment for its idle period is terminated.
_Avoid_: terminal session

**Log Spool**:
The Node-local record of Exec output kept until the Control Plane has stored it. It survives a Node Agent restart, preserves ordering, and ends in an explicit truncation marker rather than silent loss when capacity is exhausted.
_Avoid_: best-effort logs

**Exec Supervisor**:
The platform process inside a Sandbox's Runtime that starts an Exec's command and records its output and exit status on the Node, so the Exec outlives a Node Agent restart.
_Avoid_: init process, sidecar, daemon

**Execution Result**:
The durable outcome of an Exec, including its platform cause and, when available, process exit code or terminating signal.
_Avoid_: transport status

**Grace Period**:
The bounded interval after cancellation or timeout during which an Exec may exit normally before forced termination.
_Avoid_: execution timeout

**Reconciler**:
The control-plane process that compares durable desired state with Node-observed state and drives idempotent actions until they converge.
_Avoid_: event handler

**Node Unreachable**:
A condition in which the Control Plane cannot currently confirm Node Agent state; it is not itself proof that a running Exec stopped, nor that the Node is lost. Only an administrator declares a Node lost.
_Avoid_: Exec failure, Node lost

**Log Retention Policy**:
The rule that determines which ordered portions of an Execution Log remain resumable or available as a snapshot.
_Avoid_: log deletion event

**Output Frame**:
One ordered piece of Exec output tagged with its source stream, such as stdout, stderr, or PTY output.
_Avoid_: WebSocket message

**Termination Confirmation**:
An observation that an Exec process is no longer running, distinct from sending a cancellation or kill request.
_Avoid_: cancellation request

**Idle Stop**:
The automatic stopping of a Sandbox that has had no running Exec and no live connection for its idle period.
_Avoid_: hibernation, eviction

**Desired State**:
The lifecycle a caller asked a resource to reach. The Reconciler derives commands from it; it is an input to reconciliation, not an observation of what exists.
_Avoid_: target state, requested status

**Sandbox State**:
The lifecycle condition of a Sandbox independently of its Runtime instance: pending, provisioning, ready, stopping, stopped, deleting, deleted, or failed with a cause. A stopped Sandbox can be started again; an unreachable Node is an unavailable condition, not a state.
_Avoid_: Runtime state

**Node**:
A registered compute host whose Node Agent reports its Runtime Provider, hardware, and capabilities.
_Avoid_: worker container, Sandbox

**Paused Node**:
A Node that receives no new Sandboxes, restarted ones included, and no builds, while running Sandboxes continue undisturbed. A paused Node with no running Sandbox is drained; drained is a fact, not a separate state.
_Avoid_: cordoned, draining state, evicting

**Node Agent**:
The trusted process on a Node that connects outbound to the Control Plane and performs authorized runtime, file, and execution operations.
_Avoid_: Runner, Docker daemon

**Control Plane**:
The platform authority for identity, resource state, scheduling, leases, lifecycle commands, and audit records.
_Avoid_: Node Agent, data plane

**Deployment**:
A Control Plane and the Nodes enrolled to it, installed and operated as one unit.
_Avoid_: cluster, installation, instance

**Deployment Configuration**:
The deployment-level settings an operator supplies for a Deployment, distinct from User-owned resources and Secrets.
_Avoid_: environment variables, config file

**Data Plane**:
The authorized path for high-frequency operations inside a Sandbox, such as files, Git, Exec output, and PTY traffic. It carries operations that have already been authorized by the Control Plane and does not create independent durable execution intent.
_Avoid_: Control Plane

**Gateway**:
The authorized service boundary that connects callers to a Sandbox Data Plane, including live Exec output and PTY traffic. It does not become a second source of lifecycle or execution semantics.
_Avoid_: Node Agent, Control Plane

**Runtime Provider**:
An adapter that realizes Sandbox and Exec contracts using containerd or a trusted Local Runtime.
_Avoid_: container runtime (when referring to the platform abstraction)

**Isolation Runtime**:
The OCI runtime a containerd Node runs every Sandbox under: `runc`, sharing the host kernel, or `runsc` (gVisor's OCI runtime), a user-space kernel. It is a Node's configuration, not a caller's choice.
_Avoid_: container runtime, runtime class, sandbox kernel

**Local Runtime**:
A Runtime Provider that executes in the Node's host environment without container namespace isolation; it is usable only where the Node is trusted for that execution.
_Avoid_: fake runtime, test-only runtime

**Capability**:
A declared operation or security property that a Node/Runtime Provider can enforce; unsupported capabilities must fail explicitly.
_Avoid_: best-effort feature

**Runtime Capabilities**:
The facts a Node Agent self-checks and reports about what a Runtime Provider can enforce on that Node now. Each capability is `enforced`, `best_effort`, or `unsupported`; the Scheduler uses these facts for placement.
_Avoid_: provider promise, static feature list

**Lease**:
A fenced claim over a Volume or schedulable compute resource. It ends by an explicit act, never by expiry; its fencing token rejects work from a holder that has been superseded. Resource Allocation generations are monotonic counters, not fences: the Control Plane is its only writer. Admission compares `sandboxes.generation` as its CAS guard.
_Avoid_: timed lock, TTL

**User**:
A human or automation principal that owns resources and acts through scoped credentials. A person's User is linked to their Polaris identity and created at their first login; Polaris says who they are, Orrery decides what they may do.
_Avoid_: Tenant, global administrator, account (except in Polaris's own terms, such as its account center)

**Machine User**:
A User with no Polaris identity, for automation such as CI and bots. It holds only API Tokens, is created only by `orrery-server user-token` on the server host, and is never touched by Polaris events.
_Avoid_: service account, bot user

## Access and reachability

**API Token**:
A named credential a User presents to the Control Plane or the Gateway. A User may hold several; each is scoped to that User and to a level of authority, and is revoked on its own.
_Avoid_: login, key pair

**Session**:
A browser's credential, obtained by a User logging in through Polaris. It is a kind of API Token that lapses when left idle, and it ends when the person logs out of the console or their Polaris Session ends.
_Avoid_: cookie, login token

**Polaris Session**:
Polaris's own login state for a person, named by the ID token's `sid`. A Session records the Polaris Session it was issued for, and Polaris's Back-Channel Logout of it ends that Session. It is not an Orrery credential.
_Avoid_: Session (for the Polaris side), SSO session

**Web console**:
The browser client of the public API and the Gateway. It has no semantics of its own, so nothing is possible only through it.
_Avoid_: dashboard, admin UI

**Enrollment Packet**:
A single-use, short-lived credential by which an unregistered Node obtains its Node Token. Redeeming it is the platform's only unauthenticated entry point.
_Avoid_: join token, registration token, bootstrap secret

**Node Token**:
The credential by which an enrolled Node Agent authenticates to the Control Plane. Deleting the Node or declaring it lost revokes it.
_Avoid_: certificate, runner key

**Port Forward**:
An owner-or-admin connection from outside to a port a process listens on inside a Sandbox, made through the Gateway without exposing the Sandbox on a network address.
_Avoid_: preview URL, public link, ingress

**Sandbox Service**:
An owner-scoped stable DNS name and set of ports that consumers reach through Bindings. It is a discovery and authorization surface, not a workload: it owns no Sandbox and has no image, resources, lifecycle, quota, state machine, or logs.
_Avoid_: service (unqualified), sidecar, workload, Sandbox Link

**Endpoint**:
A Sandbox that is an explicit member of a Sandbox Service. Only a ready Endpoint appears in that Service's DNS answers and Access Edges; readiness is set by the caller after its own health check.
_Avoid_: target, backend, replica, Service pod

**Binding**:
A consumer Sandbox's explicit authorization to use a Sandbox Service. It carries no ports and covers the Service's full port set; consumer and Service share an owner, and the Service may restrict which consumers may bind.
_Avoid_: link, connection, allowlist, Service membership

**Access Edge**:
The internal policy edge compiled from one Binding and one ready Endpoint: the consumer may reach the endpoint on the Service's ports. It is pushed to Node Agents as `SandboxLinks` and enforced with nftables; removing it flushes matching conntrack entries. It is an execution mechanism, never a user-facing resource or a wire name users should reason about.
_Avoid_: Sandbox Link, Service, network policy

**Sandbox Link**:
A removed user-facing concept: an owner's fixed declaration that one Sandbox may connect to another, carrying identity, membership and authorization in one object. It is replaced by Sandbox Service, Endpoint, and Binding, and existing raw Link data is not migrated. The internal `SandboxLinks` message and `sandbox_links` capability keep that wire name for compiled Access Edges; the wire name is not a user concept.
_Avoid_: using Link for a Service, Endpoint, Binding, or Access Edge

**Node Mesh**:
The direct encrypted network between Nodes that carries Access Edge traffic across Nodes. The Control Plane coordinates it but never relays it; two Nodes that cannot reach each other directly have no path.
_Avoid_: overlay, tailnet, VPN

**Egress Rules**:
The operator-written allow and deny entries that every Sandbox's outbound traffic is subject to and that a caller cannot override.
_Avoid_: baseline, guardrail, Node Egress Rules

**Egress Mode**:
A caller's creation-time choice of how a Sandbox's outbound traffic is narrowed: open, none, or an allowlist. It can only narrow what Egress Rules permit.
_Avoid_: egress allowlist (for the whole choice), network policy

**Egress Policy**:
The outbound traffic a Sandbox is actually allowed, resolved from Egress Rules and its Egress Mode. Access Edge traffic is outside it.
_Avoid_: firewall, Egress Opening

**Secret**:
Caller-originated credential material that the platform holds for a User and may deliver into the User's Sandboxes. Its value can be written but never read back.
_Avoid_: environment variable, config value, password

**Audit Record**:
An append-only statement that a platform mutation happened, recorded after the change and kept for a configured period.
_Avoid_: log line, telemetry event, metric

**Deletion**:
The removal of a resource, preceded by a logical deletion that withholds it while references remain. It is authorized by ownership, not by role.
_Avoid_: purge, cleanup, garbage collection

## Scheduling

**Scheduler**:
The Control Plane authority that chooses a Node and admits a Sandbox's requested compute resources.
_Avoid_: Node Agent, Runtime Provider

**Resource Allocation**:
The committed assignment of requested compute resources to one Sandbox on one Node.
_Avoid_: Reservation, quota

**Resource Reservation**:
A held amount of compute capacity associated with an accepted request before the Sandbox is ready.
_Avoid_: Allocation, lease

**Node Utilization**:
How busy a Node's hardware actually is, as observed on the host. The Scheduler places CPU, memory and GPUs by Resource Allocations, never by utilization, so a Node can be fully allocated yet idle, or lightly allocated yet busy. Disk is the one exception: observed free disk below the Node's watermark stops new allocations there.
_Avoid_: load, usage (unqualified), allocated

**GPU UUID**:
The stable platform-visible identity of one physical GPU on a Node.
_Avoid_: GPU index, device ordinal

**User Quota**:
A User-specific upper bound on the GPUs and concurrent Sandboxes they may have accepted or allocated.
_Avoid_: priority, billing limit

## Chinese console terms

The console's Chinese locale (`web/messages/zh.json`) uses these names for the terms above. Acronyms and proper names (CLI, SDK, API, MCP, GPU, CPU, SSO, Git, Dockerfile, ID) and anything typed verbatim (commands, Dockerfile syntax) stay in English.

| Term | 中文 |
| --- | --- |
| Sandbox | 沙箱 |
| Snapshot | 快照 (an environment template, never a Generation) |
| SnapshotVersion | 快照版本 |
| Platform Snapshot | 平台快照 |
| Volume | 卷 |
| Secret | 密钥 |
| Node | 节点 |
| Node Agent | 节点代理 |
| Exec | 执行 (a list of them is 执行记录) |
| API Token | 令牌 |
| Session | 会话 |
| Runtime | 运行时 |
| Control Plane | 控制面 |
| Enrollment Packet | 注册包 |
| User Quota | 配额 |
| Resource Allocation | 已分配 (as a Node's amount; never 使用) |
| Node Utilization | 使用率 |
| Audit Record | 审计记录 |
| image ref / tag / digest / registry | 镜像地址 / 标签 / 摘要 / 镜像仓库 |
