# PostgreSQL 表清单

PostgreSQL 是权威状态。本文列出表、关键列和约束；迁移 SQL 由实现编写，执行方式见 golang-migrate。

## 约定

- 状态列用 `text` 加 `CHECK`，不用 PG enum。
- Exec 的状态是从时间戳派生的 generated column。
- 逻辑删除就是 `deleting`/`deleted` 状态加 `deleted_at`；物理清理由 Reconciler 或 purge 完成。两者不是同一事实：Sandbox 的 `deleted_at` 在删除请求时写入并立即释放名字，`state` 要等拆除完成才到 `deleted`。
- 部分索引的谓词必须与查询的过滤条件逐字一致，规划器才会用它：查"活的行"用 `state <> 'deleted'` 的查询，配 `WHERE state <> 'deleted'` 的索引（迁移 000026），不能指望 `WHERE deleted_at IS NULL` 的索引。
- 外键一律 `ON DELETE RESTRICT`：只要还有引用，行就删不掉。
- Idempotency Key 不建通用表。每张可创建资源的表各有一个可空列 `idempotency_key`，对 (owner_id, key) 建部分唯一索引，purge 在 24 小时后把它置空。`PUT /secrets/{name}` 由调用方命名、天然幂等（新建 201、覆盖 200），不参与该规则。
- 凭据只存哈希（API Token、Session、Node Token、Enrollment Packet）或密文（Secret）。密文旁边带 `key_id`，加密方式见 `defaults.md` 的 `encryption_keys`。
- 执行日志相关的表不建成 `UNLOGGED`。

## 表

| 表 | 关键列 | 约束与说明 |
|---|---|---|
| `users` | `id`, `name`, `email`, `is_admin`, `oidc_issuer`, `oidc_subject`, `gpu_quota`, `sandbox_quota`, `disabled_at`, `polaris_event_at`, `polaris_disabled_at`, `deleted_at` | `name` 在未删除的 User 中唯一（删除即释放名字，和 Sandbox、卷一样）；`disabled_at` 由 Polaris Webhook 设置和清除，非空期间该 User 的一切凭据都被拒绝；`polaris_event_at` 是最近一次应用的 `user.disabled`/`user.enabled` 的事件时间，更早的启用/禁用被忽略（Role 变更和删除只会收回权限，随时应用且不推进它）；`polaris_disabled_at` 是最近一次应用的 `user.disabled` 的事件时间，同一秒的 `user.enabled` 不撤销它；`email` 可空，非空时唯一；(`oidc_issuer`, `oidc_subject`) 唯一，两者同时为空（Machine User）或同时非空（Polaris User）；不是 admin 的 User 签发不了 `admin` scope 的 token |
| `api_tokens` | `id`, `user_id`, `kind`, `name`, `secret_hash`, `scope`, `expires_at`, `last_used_at`, `sid` | `kind` 取 `token`/`session`；`sid` 只在 `kind=session` 上有值，是签发它的 Polaris Session（ID token 的 `sid`），供 Back-Channel Logout 使用；(`user_id`, `name`) 在 `kind=token` 上部分唯一；Session 每次使用把 `expires_at` 顺延到 now + 闲置期限 |
| `polaris_webhook_deliveries` | `id` PK（`webhook-id`）, `received_at` | 与它应用的事件同一事务写入；同一 `webhook-id` 再次送达时什么都不改 |
| `enrollment_packets` | `id`, `secret_hash`, `expires_at`, `used_at`, `created_by` | 兑换就是 `UPDATE … WHERE used_at IS NULL AND expires_at > now()` |
| `cli_logins` | `device_hash` PK, `user_code`, `user_id`, `expires_at` | `orrery login` 的设备登录；`device_hash` 是 `device_code` 的 sha256，`user_code` 唯一；授权时写 `user_id`，CLI 领取 token 时删行；过期行由 purge 删除 |
| `nodes` | `id`, `name`, `token_hash`, `paused`, `lost_at`, `agent_version`, `proto_major`, `proto_minor`, `last_seen_at`, `runtime_health`, `capabilities`, `hardware`, `mesh_public_key`, `mesh_endpoint`, `sandbox_subnet`, `reserved_cpu`, `reserved_memory`, `cpu_per_gpu`, `memory_per_gpu`, `created_at`, `deleted_at` | Unreachable 在读取时由 `last_seen_at` 派生，不落库；宣告 lost 和删除都把 `token_hash` 置空；删除只写 `deleted_at`，行留作墓碑，不清理，`sandboxes.node_id` 仍可能引用它；放置同等条件下按 `created_at` 排序；`mesh_*` 和 `sandbox_subnet` 取自最近一次 `Hello`，连通矩阵不落库 |
| `gpus` | `uuid` PK, `node_id`, `model` | Node 删除时删掉对应的行 |
| `volumes` | `id`, `owner_id`, `name`, `mode`, `state`, `head_generation_id`, `idempotency_key`, `deleted_at` | `mode` 取 `rw`/`ro`，创建时确定；`state` 取 `ready`/`deleted`；(`owner_id`, `name`) 在未删除行上部分唯一；不绑 Node；经 API 上传写入新的 head Generation |
| `generations` | `id`, `owner_id`, `sandbox_id`, `volume_id`, `seq`, `kind`, `manifest_key`, `size`, `created_at` | `sandbox_id` 与 `volume_id` 恰有一个非空；`kind` 取 `diff`（Sandbox：相对 TemplateVersion 的差异）/`tree`（卷、Local Sandbox：完整树）；`seq` 在同一 Sandbox 或卷内单调递增；`manifest_key` 为 `generations/<owner_id>/<id>`；只保留 head 和进行中的 `generation_uploads` 引用的行，其余由 purge 删除 |
| `generation_objects` | `generation_id`, `sha256` | PK (`generation_id`, `sha256`)；CAS 清扫按它判断对象是否仍被引用 |
| `generation_uploads` | `id`, `owner_id`, `sandbox_id`, `volume_id`, `node_id`, `generation`, `base_generation_id`, `missing`, `expires_at` | `SubmitGeneration` 开的提交会话；卷的提交 `volume_id` 是该卷，`sandbox_id` 是持有它的 Sandbox（Presign 按它的 Node 和 fence 授权）；`id` 就是提交成功后 Generation 的 `id`；`missing` 是 Presign 可以签 PUT 的对象；`CommitGeneration` 在同一事务里删掉它；过期（`defaults.md`，同 upload 会话）一小时后由 purge 连同已上传的 manifest 删除 |
| `sandboxes` | `id`, `owner_id`, `kind`, `name`, `labels`, `runtime`, `desired_state`, `state`, `cause`, `node_id`, `template_digest`, `conditions`, `cpu`, `memory`, `disk`, `gpu_count`, `gpu_model`, `idle_stop_seconds`, `egress_mode`, `egress_allow`, `link_target`, `address`, `last_activity_at`, `head_generation_id`, `commit_requested`, `commit_done`, `commit_idempotency_key`, `secret_env_ct`, `generation`, `deleted_at` | 未删除行按 (`owner_id`, `name`) 唯一；`kind` 取 `user`/`build`，`build` 行是 Template 构建的内部行，没有 Runtime 容器，只承载 Allocation 和构建 Exec，不出现在 API 里，不计入 User Quota；`conditions` 取 `commit_stalled`、`changes_lost`；`node_id` 是上次运行它的 Node，只作放置偏好，不再约束放置；那台 Node 淘汰了它的缓存差异（`disk_dropped`）后置空；`head_generation_id` 是最近一次提交的文件系统，没有提交过时为空；`commit_requested` 和 `commit_done` 是 `POST …/commit` 的请求号，默认 0，每次请求让 `commit_requested` 加一，`CommitSandbox` 的成功回复把 `commit_done` 推进到它的 `request`，进入 `stopped`、`failed` 或 Node 丢失时置为 `commit_requested`；API 的 `commit_pending` 即 `commit_done < commit_requested`；`commit_idempotency_key` 是最近一次带 `Idempotency-Key` 的提交请求的 key，同一个 key 重放不再加一（只记最近一个）；`secret_env_ct` 是 start 时拷贝的 Secret 密文（见下）；`disk` 是创建时确定且重启不变的非负 bigint 字节硬上限，0 不限；迁移 000044 保持既有行 0，不在 Allocation 上预留或再次扣除已用量；`gpu_model` 是创建时请求的型号，`runtime` 取 `container`/`local`，两者重启后仍作为准入约束；`egress_mode` 取 `open`/`none`/`allowlist`，`egress_allow` 是 `allowlist` 的条目（其余为空），创建后不变，每次 start 原样下发；`link_target` 是持久布尔列，Sandbox 第一次成为 Service endpoint 时置真，之后不再清除；`address` 是 Agent 上报的当前地址，不在运行时为空 |
| `sandbox_volumes` | `sandbox_id`, `volume_id`, `path`, `held`, `mode`, `generation_id` | 创建时写入，之后不变；(`sandbox_id`, `path`) 唯一，每个 Sandbox 最多 16 行；`mode` 复制 Volume 的 `rw`/`ro`；`generation_id` 是挂载钉住的 Generation：`ro` 行在创建和每次 start 时钉住当时的 head，`rw` 行在被持有时钉住 head；`held` 与 Sandbox 的状态在同一事务里改：进入 `pending` 时置真，到 `stopped`、`failed` 或 `deleted` 时置假（`failed` 且 cause 为 `commit_failed` 时不变：未提交的写入还在 Node 上，`runtime.md` §17；迁移 `000036`），从 `stopped`/`failed` 删除不重新置真；部分唯一索引 (`volume_id`) `WHERE held` 即「一个 `rw` 卷同一时间只被一个 Sandbox 持有」（沿用 #220 的做法），`ro` 行永远不设 `held`；`held` 由 `sandboxes.state` 上的触发器在改状态的同一语句里维护 |
| `services` | `id`, `owner_id`, `name`, `ports`, `allowed_consumers`, `idempotency_key`, `deleted_at` | `name` 是 RFC 1123 label，(`owner_id`, `name`) 在未删除行上部分唯一；`ports` 是非空整数数组，最多 16 项，每项 1–65535（迁移 `000053` 的 `services_ports_limit` 与 API 上限一致）；`allowed_consumers` 是非空 uuid 数组时只允许这些 Sandbox Binding，空表示同 owner 任意 Sandbox 可 Binding；`name` 和 `ports` 创建后不变；删除写 `deleted_at`，名字立即释放，tombstone 由 purge 清理；Service 不拥有 Sandbox，不存镜像、资源、生命周期或日志 |
| `service_endpoints` | `service_id`, `sandbox_id`, `ready` | PK (`service_id`, `sandbox_id`)；`ready` 默认假，只有为真才进入 DNS 和 Access Edge；Service 删除时删行，Sandbox 停止、失败或删除时 Control Plane 清 `ready` 或删行；endpoint 与 Service 必须同 owner |
| `sandbox_bindings` | `sandbox_id`, `service_id` | PK (`sandbox_id`, `service_id`)；consumer 与 Service 必须同 owner；Service 或 consumer Sandbox 删除时删行；不存端口，授权范围取 Service 的 `ports`；重复创建幂等 |
| `legacy_dirs` | `id`, `node_id`, `sandbox_id`, `volume_id`, `started` | 迁移 `000035` 写入，之后只删不增：升级前 Node 上还没上传的目录（`id` 是原来的目录 ID），`sandbox_id`/`volume_id` 恰好一个，是它要合并进去的 Sandbox 或卷。存在时准入把该 Sandbox 和挂着该卷的 Sandbox 只放到 `node_id`；准入时置 `started`，之后这个 Sandbox 的提交删除 `started` 的行；卷被删除、Node 被宣告 lost 或删除时删除对应的行（`runtime.md` §16）|
| `admission_requests` | `id`, `sandbox_id`, `priority`, `enqueued_at`, `deadline_at`, `ended_at`, `outcome` | FIFO 按 (`priority`, `enqueued_at`) 排序 |
| `allocations` | `sandbox_id` PK, `node_id`, `cpu`, `memory`, `disk`, `generation` | |
| `gpu_allocations` | `gpu_uuid` PK, `sandbox_id`, `created_at` | 主键本身保证整卡独占；随 `allocations` 一起释放 |
| `execs` | `id`, `sandbox_id`, `argv`, `env`, `cwd`, `pty`, `timeout_seconds`, `accepted_at`, `started_at`, `cancel_requested_at`, `deadline_at`, `finished_at`, `cause`, `exit_code`, `signal`, `log_truncated`, `stored_seq`, `secret_env_ct`, `state` generated | `env` 里不放 Secret；`secret_env_ct` 是创建时拷贝的 Exec 级 Secret 密文（见下），Exec 结束时置空 |
| `exec_log_chunks` | `exec_id`, `first_seq`, `last_seq`, `frames` | PK (`exec_id`, `first_seq`) |
| `secrets` | `id`, `owner_id`, `name`, `ciphertext`, `key_id`, `size` | (`owner_id`, `name`) 唯一；每个 User 最多 50 个 |
| `cas_objects` | `owner_id`, `sha256`, `size`, `created_at` | PK (`owner_id`, `sha256`)，对应对象 `cas/<owner_id>/sha256/<hex>`；CAS 清扫用 `NOT EXISTS` 判断对象是否还被同一 owner 的 `generation_objects` 或未过期的 `generation_uploads`、`volume_uploads` 会话引用 |
| `templates` | `id`, `owner_id`, `name`, `description`, `current_version_id`, `deleted_at` | `owner_id` 为空即平台 Template；`description` 是 `text NOT NULL DEFAULT ''`，用户 Template 在创建时写入（trim 后最多 1024 字符）后不可改，平台 Template 由启动同步覆盖；(`owner_id`, `name`) 在未删除行上部分唯一，`NULLS NOT DISTINCT`；版本变成 `ready` 时移动 current 指针 |
| `template_versions` | `id`, `template_id`, `digest`, `state`, `cause`, `source`, `build_sandbox_id`, `build_exec_id`, `provenance`, `idempotency_key`, `request`, `deleted_at` | `request` 是创建它的 `POST /templates/{id}/versions` 请求体（`{build}` 或 `{import}`，Secret 只存名字），新版本可以从它开始；`state` 取 `building`/`ready`/`failed`/`cancelled`；`source` 取 `import`/`build`；`build_sandbox_id` 指向 `kind=build` 的 Sandbox 行；被 Sandbox（含 stopped；build Sandbox 在构建结束前算作对其 base 的引用）引用或是 current 时不能删除；显式删除只写 `deleted_at`，由 purge 删 registry 里的 manifest 后再删行，同一 Template 有进行中的 import 时 purge 等它结束再删；Template 删除后，被引用的版本保留到最后一个引用消失，再删 registry 里的 manifest |
| `audit_records` | `id` bigserial, `at`, `actor_user_id`, `actor_token_id`, `action`, `target_type`, `target_id`, `correlation_id`, `detail` | 在提交后插入 |

**Template 改名**。迁移 `000054` 在保留数据的前提下把 `snapshots` 重命名为 `templates` 并新增 `description text NOT NULL DEFAULT ''`（既有行为空串），把 `snapshot_versions` 重命名为 `template_versions`，把 `snapshot_versions.snapshot_id` 重命名为 `template_id`，把 `sandboxes.snapshot_digest` 重命名为 `template_digest`；相关索引与约束同步改名为 `templates_*` / `template_versions_*`。不保留旧名视图或兼容列。

**Sandbox Service**。`services`、`service_endpoints`、`sandbox_bindings` 承载 Service、Endpoint 和 Binding；`sandboxes` 没有 raw Link 列，只有持久列 `sandboxes.link_target`。`services` 接受 `Idempotency-Key`；endpoint 和 Binding 由主键自然幂等，不设 `idempotency_key`。三张表的外键沿用 `ON DELETE RESTRICT`，级联由应用完成：删除 Service 时先删它的 endpoint 和 Binding 行，删除 Sandbox 时先删引用它的 endpoint 和 Binding 行。Service 删除不删 Sandbox。

**启动诊断**。迁移 `000043` 为 `sandboxes` 和 `execs` 增加可空的 `stage`、`reason`（text）。旧行保持 NULL；写入前按 `api.md` §3 的安全枚举过滤。Exec 与终态同一语句首次写入，Sandbox 与 generation 下的首次失败同写，重复交付不覆盖；Sandbox 再次 start 清除这两列。

**Secret 快照**。Sandbox 每次 start 时，按名字把 Secret 的密文拷进 `sandboxes.secret_env_ct`；创建 Exec 时，按名字把它的 `secrets` 引用的密文拷进 `execs.secret_env_ct`。两者都取 Sandbox owner 的 Secret。Control Plane 每次下发 `StartExec` 都解密两者，同名时 Exec 的覆盖 Sandbox 的，这样一来：

- Node Agent 重启不会丢失这些值；
- 运行中改了 Secret，Sandbox 的只在下一次 start 时更新，Exec 的在下一个新建的 Exec 上就是新值。

**没有命令表**。下发给 Node 的命令由 Reconciler 从期望状态派生，期望状态的表本身就是队列。
