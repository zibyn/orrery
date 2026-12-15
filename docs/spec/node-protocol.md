# Node Agent 协议

Protobuf 是内部 gRPC 契约，只在 `node` 监听面上使用，并且全部走 TLS。连接由 Node Agent 主动拨出，Control Plane 是 gRPC 服务端。本文锁定 RPC 和消息的轮廓，字段编号与 `.proto` 由实现决定。

## 服务

```proto
service Node {
  // 唯一不需认证的入口：凭 Enrollment Packet 换取 Node Token
  rpc Redeem(RedeemRequest) returns (RedeemResponse);
  // 以下都带 Node Token
  rpc Control(stream AgentMessage) returns (stream ControlMessage);
  rpc ExecOutput(stream OutputBatch) returns (stream OutputAck);
  rpc Tunnel(stream TunnelFrame) returns (stream TunnelFrame);
  rpc Presign(PresignRequest) returns (PresignResponse);
  rpc SubmitGeneration(stream GenerationChunk) returns (GenerationAck);
  rpc CommitGeneration(CommitGenerationRequest) returns (CommitGenerationResponse);
}
```

## Control：控制流，一个 Agent 一条

Agent 发的第一条消息必须是 `Hello`；Control Plane 回 `HelloAck`，或用 `incompatible` 拒绝。

minor 9 起 `Limits.disk = 3`（非负整数字节，0 不限）表达创建后不变的本地磁盘硬上限。有限请求同时要求 Agent minor ≥ 9 和 `disk_capacity_quota=enforced`，不能仅靠其中一个条件放置；旧 Sandbox 的 0 不改写为有限值。

`proto_minor` 告诉 Control Plane 这个 Agent 认识哪些消息，Control Plane 不向更旧的 Agent 发它不认识的消息：minor 5 起有 `SandboxLinks`；minor 7 起 PTY 走带 `sandbox_id` 的路径（见下文 `agent_http`）；minor 8 起有 `CommitSandbox`，Reconciler 只向 minor ≥ 8 的 Agent 下发它，`POST /sandboxes/{id}/commit` 对更旧 Agent 上的 Sandbox 返回 `409`（`api.md` §3）；minor 10 起有 `Services`、`CreateSandbox.dns_zone`、`SandboxAccessTarget`，以及 `service_dns` 能力；Control Plane 只把 Service endpoint/consumer 放到满足 Service participant capability 的 Agent 上：minor ≥ 10 且 `service_dns` 与 `sandbox_links` 都为 `enforced`（`api.md` §3）。

`AgentMessage`（oneof）：
- `Hello{node_id, agent_version, proto_major, proto_minor, mesh?{public_key, sandbox_subnet, endpoint?}}`；`mesh` 只在 containerd Node 且内核有 WireGuard 时带，`endpoint` 是 `--mesh-endpoint`（`runtime.md` §15）
- `Heartbeat{runtime_health, disk_free, disk_total, disk_watermark, disk_regions[{areas[], total, free, available}], gpu_health[]}`；`disk_regions` 是可选的增量字段，区域名与旧标量的代表值口径见 `api.md` §3 容量。区域观测覆盖上次样本，存入现有 Node 硬件观测；没有该字段的旧 Agent 继续使用旧标量。
- `Capabilities{runtime_provider, entries[{name, value: enforced|best_effort|unsupported}], gpus[{uuid, model}]}`；`runtime_provider` 是这台 Node 唯一的 Runtime Provider（`containerd`、`local`，由 Agent 的 `--runtime` 选定）；`entries` 含 `template_build`、`kernel_isolation`、`egress_policy`、`sandbox_links` 和 `service_dns`；`sandbox_links` 由注册时的 Access Edge 自检决定，Local 上为 `unsupported`，这个 wire 名指编译后的 Access Edge，不是用户资源；`service_dns` 由注册时的网关 DNS 自检决定，Local 上为 `unsupported`；`kernel_isolation` 在 runsc Node 上为 `enforced`，runc 和 Local 上为 `unsupported`；`egress_policy` 由注册时的出网自检决定，Local 上为 `unsupported`（`runtime.md` §13）；`template_build` 由 BuildKit 端点的自检决定，与 Runtime 无关
- `SandboxObserved{sandbox_id, generation, phase: running|committing|gone|create_failed|commit_failed|disk_dropped, cause?, address?, commit_retrying?, stage?, reason?}`；`address` 随 `running` 上报，是 CNI 分给这次 Create 的地址，Control Plane 存为 Sandbox 的 `address`，`gone` 时清空；`create_failed` 的 cause 可以是 `volume_fetch_failed`，即卷的 manifest 读不到（`runtime.md` §11）。Runtime 结束后（`StopSandbox` 或 Runtime 死亡），Agent 先报 `committing`，文件系统和所挂卷的 Generation 都提交成功后才报 `gone`；`commit_retrying` 为真时 Control Plane 挂上 `commit_stalled`（运行中的提交在重试时，Agent 报 `running` 并带 `commit_retrying`，`runtime.md` §16）；upperdir 读不出时报 `commit_failed`（`runtime.md` §16）；`disk_dropped` 不带 `generation`，是 Agent 按磁盘水位淘汰了停止 Sandbox 的缓存差异，Control Plane 在该 Sandbox 没有 Allocation、`node_id` 仍是这台 Node 时把 `node_id` 置空，放置不再偏好这台 Node（不按 generation 过滤：有 Allocation 就说明已经重新放置）；消息丢了只多一次恢复
- `ExecObserved{exec_id, started_at, sandbox_id}`（结果不走这里，见 ExecOutput）
- `BuildObserved{version_id, digest?, from_digests[], cause?}`：TemplateVersion 构建结束时上报，见下文「构建」
- `MeshReport{peers[{node_id, last_handshake_at}]}`：每个上报间隔一次，Control Plane 据此维护内存里的连通矩阵（`runtime.md` §15）
- `SandboxUsage{samples[{sandbox_id, generation, sampled_at, cpu_cores?, memory_bytes?, memory_limit_bytes?, gpus[{uuid, utilization_percent?, memory_used_bytes?, memory_total_bytes?}], disk_bytes?}]}`：字段 10，随采样节奏（15 秒）上报，与 `Heartbeat` 分开，采样慢或失败不拖慢心跳。只包含本 Agent 能归属的 Sandbox；`sample` 缺失或字段 absent 分别表示无样本与该项未知，任何消费者都不得当作 0。`cpu_cores` 是两次样本间 CPU 时间差除以间隔的平均核数，本次运行的第一次采样没有差值时省略；`memory_bytes` 是实际用量，`memory_limit_bytes` 是实例上限，`max`（不限）或读不到时省略。`gpus` 只列分配给该 Sandbox 的整卡，按平台 UUID 匹配每轮一次批量 `nvidia-smi` 的结果；批量未返回的卡只带 `uuid`。`disk_bytes` 来自该 Sandbox 有限项目的内核已分配块（共享同一项目的 upperdir 与持有卷本地写缓存），不是 Allocation 或整盘数字；不限、能力缺失或读数不可靠时省略，absent 是未知而不是 0。该消息不新增 minor，旧 Control Plane 必须已经理解它（升级顺序为先 Control Plane 后 Agent）。
- `CommandResult{command_id, error?}`

`ControlMessage`（oneof）：
- `HelloAck{accepted, registry_credential, egress_rules{allow[], deny[]}}`；`egress_rules` 是部署配置里的 Egress Rules，原样下发，条目格式 `CIDR[:port]`（`defaults.md`）。部署配置没有热加载，所以 Rules 只在 Control Plane 重启后变化，而那时每个 Agent 都会重连、重新收到 `HelloAck`。Agent 只把它放在内存里，用于此后的每个 Create（`runtime.md` §13）
- `CreateSandbox{sandbox_id, generation, image_digest, limits, gpu_uuids[], restore?{generation_id}, volumes[{volume_id, path, head_generation_id?, name}], egress{mode: open|none|allowlist, allow[]}, link_target, dns_zone}`；manifest 在 Create 时经 `Presign` 读取，对象在读到时才经 `Presign` 拉取（`runtime.md` §11）；`restore` 是 Sandbox 的 head Generation，没有提交过时省略，Agent 本地缓存的差异等于它时直接复用，否则先恢复再起 Runtime（`runtime.md` §16）；`volumes` 交给 `orrery-volumefs`，按卷的 `rw`/`ro` 模式可写或只读挂载 pinned Generation（`runtime.md` §17）；`egress` 是 Sandbox 存下的 Egress Mode，每次（重新）下发都带同一份，Agent 拿它和当前的 Egress Rules 在 Create 时算出 Egress Policy。Mode 不是 `open` 时 Control Plane 只会把它下发给 `egress_policy` 为 `enforced` 的 Node；Agent 收到时自己的 `egress_policy` 不是 `enforced`，就以 `create_failed`、cause `runtime_create_failed` 上报，不降级。`link_target` 在 `sandboxes.link_target` 为真（Sandbox 是 Service endpoint）时为真，每次（重新）下发都一样；Agent 随 veth 记下它，在 Create 里、Sandbox 运行之前就渲染这个 endpoint 的入站链（此时没有任何来源规则，只以丢弃结尾），之后的 `SandboxLinks` 只往里加放行规则；Agent 重启时按记下的值重建。`dns_zone` 是 Sandbox owner 的 zone `<owner-uuid-without-hyphens>.orrery`；Agent 把它记进 `network.json`，写进 `/etc/resolv.conf` 的 `search`，并据此回答该 owner 的 Service 名（`runtime.md` §13）
- `StopSandbox{sandbox_id, generation}`
- `DropSandboxDisk{sandbox_id}`：Sandbox 删除后下发给它上次运行的 Node，删掉缓存的差异和容器快照；那台 Node 不可达或已删除时不下发，缓存由磁盘水位淘汰
- `MeshPeers{peers[{node_id, public_key, sandbox_subnet, endpoint?}]}`：除本机外所有带 `mesh` 的 Node，Sandbox 子网与本机重叠的除外；整份下发，由 Reconciler 的 sweep 在内容变化时发出（Node 注册、重连、删除或被宣告失联都会唤醒一次 sweep），命令 id 由内容派生，所以内容不变不重发，发送队列满或连接断开后下一轮 sweep 会重发
- `SandboxLinks{links[{target_id, target_address, source_id, source_address, ports[]}]}`：`SandboxLinks` 是编译后的 Access Edge（每个 consumer Binding × ready endpoint 一条），不是用户资源，消息名保留。它承载一端在本机的全部 Access Edge，只含 endpoint 有地址的条目；consumer 不在运行或已删除时 `source_address` 为空，Agent 不为它渲染放行规则，endpoint 的入站链照样以丢弃结尾；整份下发，任一端地址变化或 Access Edge 集合变化时重发。Agent 收到后重新渲染 `orrery` 和 `orrery_mesh` 两张表，并对不再存在的边按 (source, target) flush conntrack（`runtime.md` §13、§15）。整份下发的消息只发一次，Agent 应用失败时自己按退避重新应用最新一份，直到成功、被新的一份取代或流断开（`defaults.md`）
- `SandboxAccessTarget{sandbox_id}`：把一个已经在运行的 Sandbox 标记为 Access Edge 的 endpoint。Agent 在 `network.json` 里把 `link_target` 置真（之后不再清除），并立即重渲染入站链；幂等。用于 Sandbox 运行中加入 Service，避免之后删除 Binding 时重新打开同网桥入站
- `Services{services[{owner_zone, name, endpoints[{address?}], consumer_addresses[]}]}`：该 Node 上已有 consumer Binding 的 Service，只含 ready endpoint；endpoint 的 `address` 为空或缺失表示 endpoint 不在运行；`consumer_addresses` 是该 Node 上绑定该 Service 的 consumer 地址。整份下发，Binding 增删、endpoint 增删、`ready` 变化、地址变化或 Service 删除时重发。Agent 收到后在内存中整份替换网关 DNS resolver 的快照，应用总是成功，不走退避重试（重试机制只用于 `MeshPeers` 和 `SandboxLinks`，`defaults.md`）。resolver 只回答 `owner_zone` 与来源 Sandbox 的 `dns_zone` 相同、且来源地址在该 Service 的 `consumer_addresses` 中的服务名（`runtime.md` §13）；未 Binding、不在这台 Node 上或不在 `consumer_addresses` 里的来源地址都解析不到名字。
- `StartExec{exec_id, sandbox_id, generation, argv, env, secret_env, cwd, timeout, log_cap, stdin?, pty?}`
- `CancelExec{exec_id, sandbox_id}`
- `CommitSandbox{sandbox_id, generation, request}`：只对运行中的 Sandbox。`request` 是 `sandboxes.commit_requested`；`command_id` 由 (`sandbox_id`, `request`) 派生，所以重发不会多提交一次。Agent 收到后冻结 Sandbox 取时间点，提交文件系统和它持有的每个卷（`runtime.md` §16、§17）。都成为 head 后回 `CommandResult`，Control Plane 据此把 `commit_done` 推进到 `request`。同一个 Sandbox 已有提交在进行时，Agent 等它结束后再为这个 `request` 提交一次；已经为不小于 `request` 的请求提交过的，直接回成功。Reconciler 在 `commit_done < commit_requested` 且 Sandbox 为 `ready` 时反复下发
- `BuildTemplate{version_id, sandbox_id, exec_id, dockerfile, base_digest?, contexts[{name, address}], secrets[{id, value}], limits, timeout, push_repository}`（`ControlMessage` 的 oneof 字段 `build_template`，字段编号 10 不变）
- `OpenTunnel{tunnel_id, target: agent_http | sandbox_port{sandbox_id, port}}`

每条命令都带 `command_id`，并且是幂等的。`generation` 就是 fencing token：对于比当前代数旧的命令，Agent 一律拒绝。命令由 Reconciler 根据期望状态反复下发，所以单条命令丢了也没关系。

### Exec 的环境变量

- **Control Plane** 往 `secret_env` 先放 Sandbox 的 Secret 快照，再放这个 Exec 自己的 Secret（`schema.md`），同名时 Exec 的覆盖 Sandbox 的；往 `env` 放 `ORRERY_URL`（取部署配置的 `access.url`，未配置时不放）。这几项都不写入 `execs.env`。
- **Agent** 再追加 `PATH`：取调用方 `env` 里的 `PATH`，没有就取镜像配置里的 `PATH`（Local Runtime 取 Agent 自身的 `PATH`），在末尾追加 `<bin>`，不遮挡镜像里的同名命令。`<bin>` 是 `/.orrery/bin`；Local Runtime 没有 `/.orrery`，`<bin>` 是 Agent 自己的 bin 目录，即 Agent 可执行文件所在、旁边放着 `orrery` 的目录（`runtime.md` §2、§10）。
- **Local Runtime** 另设 `ORRERY_WORKSPACE`，值为 Sandbox 工作目录在宿主上的路径，以及 `ORRERY_VOLUMES`，值为每个卷一个子目录的挂载目录（`runtime.md` §10）。
- **合并顺序**：调用方的 Exec `env`，然后平台写入 `env` 的值，然后 Sandbox 的 Secret，最后 Exec 的 Secret（后两者由 Control Plane 合成一个 `secret_env`），同名时后者覆盖前者；唯一例外是 `PATH`，按上面的规则追加而不覆盖。平台不写 Git 配置，调用方在 Exec `env` 里写的 `GIT_CONFIG_*` 原样生效。Exec `env` 不做保留名校验，保留名只约束 Secret。PTY Exec 走同一条路径。

## Presign：Node 取放对象

`Presign{sha256[], manifests: address[], generations: generation_id[], method: GET|PUT} → urls[]` 是一元 RPC，用 Node Token 认证。一次最多签 1,000 个（`defaults.md`），超出整批返回 `INVALID_ARGUMENT`，这样响应留在 gRPC 默认的 4 MiB 以内；Agent 分批调用。`manifests` 只签 GET，指向 `manifests/<owner_id>/<address>`；`generations` 指向 `generations/<owner_id>/<id>`，GET 和 PUT 都可以。Control Plane 只为下面几类对象签名，其余整批返回 `INVALID_ARGUMENT`（不用 `NOT_FOUND`，它会让 Agent 清掉身份）：

- 分配给本 Node 的 Sandbox（含构建行）挂载的卷 Generation，及其中的对象（不超过 4 MiB 的文件和大文件的块），只签 GET；
- 分配给本 Node 的 Sandbox 的 head Generation 和它持有的卷的 head Generation，及其中的对象，只签 GET；
- 本 Node 上 Sandbox 和它持有的卷进行中的 Generation 提交，缺失的对象和 Generation manifest，只签 PUT，带 `x-amz-checksum-sha256`。

URL 有效期见 `defaults.md`。Node 读写对象存储只走这条路。

## Generation 提交

Volumes。Sandbox 的文件系统和卷都按 Generation 提交，流程相同：

1. Agent 扫描出变化的条目（`runtime.md` §16、§17），经 `SubmitGeneration` 分批上送；首批带 `{sandbox_id | volume_id, generation, base_generation_id?}`，`generation` 是持有者 Sandbox 的 fencing token，`base_generation_id` 是 Agent 据以做增量的 head。Control Plane 开一个提交会话，在 `GenerationAck{upload_id, missing sha256[]}` 里返回会话 id（也是提交后 Generation 的 id）和缺失的对象；`generation` 已过期、Sandbox 不在本 Node 或不持有该卷时返回 `FAILED_PRECONDITION`。
2. Agent 用 `Presign` 取 PUT，上传缺失的对象和完整 manifest（增量条目合入 base 之后的结果，格式同 Generation manifest，另带 mode、属主、mtime、xattr、硬链接、whiteout 和 opaque 目录），然后调 `CommitGeneration{upload_id}`。回复丢失后重试同一个 `upload_id`，只要它仍是 head 就照样成功。
3. Control Plane 在一个事务里：对每个对象做 `HeadObject`（`ChecksumMode`），核对 fencing token 仍是当前的、`head_generation_id` 仍等于 `base_generation_id`，写 `generations` 和 `generation_objects`，推进 head。任何一条不满足就整体失败，head 不动；Agent 按 `defaults.md` 退避重试。

## 构建

`BuildTemplate` 由 Reconciler 在构建准入、拿到 Allocation 之后下发。`version_id` 是 TemplateVersion id，`sandbox_id` 是承载 Allocation 的 `kind=build` 行，`exec_id` 是构建 Exec，构建输出按普通 Exec 写进 Log Spool，经 `ExecOutput` 上送。`contexts` 是 Node 上只读挂载的卷 Generation（`runtime.md` §11）；`base_digest` 和 `push_repository` 都指向平台 registry，拉取和推送用 `HelloAck` 的 registry 凭据。`dockerfile` 是 Control Plane 拼好的有效 Dockerfile：请求带 `base` 时已以 `FROM base` 开头且 `base_digest` 非空，否则 Dockerfile 自带 `FROM` 且 `base_digest` 为空。`secrets` 的值与 `StartExec.secret_env` 一样，由 Control Plane 解密后下发，只含 Dockerfile 引用的 id。Agent 推送成功后发 `BuildObserved{digest, from_digests}`，失败发 `cause`。`CancelExec{exec_id}` 中止构建会话。执行细节见 `runtime.md` §12。

## ExecOutput：每个 Exec 一条

Agent 推送 `OutputBatch{exec_id, frames[{seq, stream, data}], sandbox_id}`。`sandbox_id` 是记录所在的 Sandbox：每个 Sandbox 都能在自己的 run 目录里建 `run/<exec_id>`，所以 Agent 只在 Exec 自己的 Sandbox 里找记录（`CancelExec`、PTY attach 都带 Sandbox），Control Plane 也拒绝 `sandbox_id` 不是该 Exec 的 Sandbox 的流（`PermissionDenied`）和 `ExecObserved`；为空时（旧 Agent）不检查。Control Plane 写入 `exec_log_chunks` 后回 `OutputAck{exec_id, stored_seq}`。重连后，Agent 从 `stored_seq` 之后接着推。`seq` 是帧在 Node 记录文件里的字节偏移（`runtime.md`）。最后一帧的 `stream` 是 `exit`，携带 `{cause, exit_code?, signal?, stage?, reason?}`；它的 `OutputAck` 到达后，Agent 删除该 Exec 在 Node 上的记录。PTY 的输出不走这条流，PTY Exec 的这条流只传 exit 帧。

`SandboxObserved` 和退出 `OutputFrame` 的 `stage/reason` 是可选的向后兼容扩展（字段各为 7、8），不改变当前 minor。只传 `api.md` §3 的安全枚举，不传 `CommandResult.error`；Control Plane 丢弃未知诊断，Sandbox 上报继续按 Node/generation 校验，Exec 流继续按所属 Node/Sandbox 校验。

## Tunnel：反向拨号的字节流

Gateway 需要访问某个 Node 时，Control Plane 先在 `Control` 上下发 `OpenTunnel`，Agent 再用同一个 `tunnel_id` 发起一条 `Tunnel` 流作为回拨。之后的 `TunnelFrame{tunnel_id?, data}` 都只承载原始字节。

- `agent_http`：隧道另一端是 Agent 的内部 HTTP 接口。文件 API 和 PTY WebSocket 由 Gateway 原样反向代理过去。这个接口不对外，只能通过隧道访问。PTY 在 Agent 上的路径从 minor 7 起是 `/sandboxes/{sandbox_id}/execs/{id}/pty`，Agent 只在这个 Sandbox 的 run 目录里找记录；对 minor 7 以下的 Agent，Control Plane 仍用 `/execs/{id}/pty`。minor 7 同时给 `CancelExec`、`OutputBatch`、`ExecObserved` 加了 `sandbox_id`。
- `sandbox_port`：Sandbox 里的 Supervisor 经运行目录上的 unix socket 转到 `127.0.0.1:PORT`，Agent 连这个 socket，不进入 Sandbox 的网络命名空间（`runtime.md` §14）。用于端口转发。

这样文件、PTY 和端口共用一种机制，不必在 Protobuf 里各自定义消息。

## 错误映射

gRPC status 与 REST 错误码一一对应，`google.rpc.ErrorInfo.reason` 填同一个 `code`：

| gRPC | `code` |
|---|---|
| `INVALID_ARGUMENT` | `invalid_request` |
| `UNAUTHENTICATED` | `unauthenticated` |
| `NOT_FOUND` | `not_found` |
| `FAILED_PRECONDITION` | `conflict`，或握手时的 `incompatible` |
| `RESOURCE_EXHAUSTED` | `resource_exhausted` |
| `UNIMPLEMENTED` | `unsupported` |
| `UNAVAILABLE` | `unavailable` |
| `INTERNAL` | `runtime_failed`, `internal` |

`resource_exhausted` 和 `runtime_failed` 是 Runtime Provider 的错误，只在 Node 内部出现。对外它们会变成 Sandbox 的 `cause`，例如 `runtime_create_failed`。非对称失败规则不变：`NOT_FOUND`/`UNAUTHENTICATED` 会让 Agent 清掉本地身份，传输层失败则保留身份并退避重试。
