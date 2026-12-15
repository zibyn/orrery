# 公开 REST API

REST/OpenAPI 是唯一语义权威。本文锁定资源、路径、错误码和约定；逐字段的 OpenAPI 文档由代码生成，以本文为准。数字默认值以 `defaults.md` 为准。

## 1. 约定

- **前缀**：`/api/v1`。`api` 监听面上另有 `/metrics`（`admin`）、端口转发子域名（§6）和 `/` 下的 Web 控制台（§8）。
- **ID**：服务端生成的 UUIDv7，不带类型前缀。Sandbox 的 `name` 每个 User 内唯一，只用于过滤，不进路径。
- **认证**：`Authorization: Bearer <token>`，或者浏览器的 Session cookie。API Token 形如 `orr_<id>_<secret>`；服务端按 id 取行，比较 secret 的哈希（`schema.md`）。前缀便于 secret scanning。User 在 Polaris 被停用（`disabled_at` 非空）期间，它的 Session 和 API Token 都按 `401` 拒绝。
- **Session cookie**：`orrery_session; HttpOnly; Secure; SameSite=Lax; Path=/`，不带 `Domain`，端口转发子域名收不到。值的格式同 API Token，对应 `api_tokens` 里 `kind=session` 的一行。cookie 与 Bearer 等价；用 cookie 认证时，非安全方法要过 `http.CrossOriginProtection`，WebSocket 升级要求 `Origin` 等于 `api` 自己的源。
- **Scope**：`read_only` 只能 `GET`，也不能 attach PTY（`GET /execs/{id}/pty`）或开端口隧道（`GET /sandboxes/{id}/ports/{port}/tunnel`）：这两个 WebSocket 会写入 Sandbox；`user` 能操作自己的资源；`admin` 另能调用标 **admin** 的接口。Session 的 scope 是 `user`，admin User 是 `admin`；Session 的 admin 权限始终随 User 当前的 admin 状态，不受创建时 scope 限制。
- **存在性**：非 owner 访问别人的资源一律 `404 not_found`，不透露是否存在。`admin` 可读写所有资源。
- **创建**返回 `201` 和初始状态的资源；**动作**（`POST /{资源}/{id}/{动词}`）返回 `202` 和当前资源；删除用 `DELETE`，返回 `202`，资源进入 `deleting`。
- **幂等**：创建接口接受 `Idempotency-Key` 请求头，按 (User, 接口, key) 唯一（接口含路径参数，所以沙箱下的创建按 (Sandbox, key) 唯一），重复请求返回已有资源，不比较请求体；key 保留 24 小时。例外是 `POST /enrollment-packets`：响应里的 secret 只存哈希，重试拿不回旧值，只能新发一个，所以不读该头。
- **等待**：`GET /sandboxes/{id}?wait_for=<state>` 最多挂起 60 秒，到期返回当前状态，不报错。`wait_for=committed` 等的是 `commit_pending` 变为假。
- **分页**：`?limit=`（默认 50，上限 200）和不透明的 `?cursor=`；响应 `{items, next_cursor}`。

## 2. 错误

错误体是 RFC 9457 `application/problem+json`，扩展字段 `code` 取自下表，这是封闭目录：

| `code` | HTTP | 含义 |
|---|---|---|
| `invalid_request` | 400 | 请求不合法（含保留的 Secret 名、路径穿越；Service 的 name、ports、allowed_consumers 校验） |
| `unauthenticated` | 401 | 没有 token、token 无效、过期或已吊销 |
| `permission_denied` | 403 | token 的 scope 不够；修改平台 Template；consumer 不在 Service 的 `allowed_consumers` 里 |
| `not_found` | 404 | 不存在，或不属于调用方 |
| `conflict` | 409 | 与当前状态冲突：卷已被另一个 Sandbox 持有、删除仍被持有的卷、Sandbox 不在 `ready`、Node 删除前提不满足、宣告可达的 Node lost、删除 current 版本、删除被引用或构建中（build 来源）的 TemplateVersion、发布时对象缺失或 sha256 不符、所用平台 Template 没有 `ready` 版本、Service name 在 owner 内重复、endpoint 置 `ready` 时 Sandbox 不在 `ready`、Service/Endpoint/Binding 的放置条件不满足 |
| `precondition_failed` | 412 | 请求带的前提条件不满足（当前没有接口使用） |
| `payload_too_large` | 413 | 单文件超过 1 TiB、Secret 超过 24 KiB |
| `unsupported` | 422 | 所选 Runtime 不能 `enforced` 一项必需能力；`runtime: local` 带了 `template`、Service endpoint/consumer 或 Binding；`egress.mode` 不是 `open`，但没有 Node 的 `egress_policy` 为 `enforced` |
| `quota_exceeded` | 429 | 创建时已超出 User Quota、Secret 个数上限或每 owner Service 上限；未过期的 CLI 登录达到上限 |
| `internal` | 500 | 平台缺陷 |
| `unavailable` | 503 | 运行中的 Sandbox 所在 Node 不可达，OIDC 登录、Back-Channel Logout 时 Polaris discovery 失败，或 import 的源 registry 在解析期限内没有响应；可以重试 |

`incompatible` 只出现在 Node Agent 的 gRPC 握手里（`node-protocol.md`）。

生命周期原因不是错误码：它们写在资源的 `cause` 字段里（Sandbox 的 `admission_timeout`、`unsatisfiable`、`quota_exceeded`、`runtime_create_failed`、`image_pull_failed`、`volume_fetch_failed`、`commit_failed`、`runtime_lost`、`node_lost`；Exec 见 §4；TemplateVersion 的 `timed_out`、`build_interrupted`、`node_lost`、`import_failed`、`build_failed`）。创建时的配额判定只是预检：能确定超限时直接返回 `429`，不创建行、不入队。是否占用配额由 admission 权威判定，并发下预检通过仍可能在 admission 失败；`start` 一个 `stopped` 的 Sandbox 时重新准入，超限则以 `failed/quota_exceeded` 结束。

## 3. 资源与路径

未标注的接口要求 `user` scope，作用于调用方自己的资源。

**User 与 token**

| 方法与路径 | 说明 |
|---|---|
| `GET /users` · `GET /users/{id}` · `PATCH /users/{id}` · `DELETE /users/{id}` | **admin**。User 带 `machine`：没有 Polaris 身份的 Machine User 为 `true`。`PATCH` 只改 `{name?, email?}`；admin 身份来自 Polaris 的 `orrery:admin`，Machine User 的来自 `user-token --admin`。API 不能建 User：人在首次 Polaris 登录时建号，Machine User 只由服务器上的 `orrery-server user-token --name` 建。第一个 admin 用 `user-token --sub` 或 `--name --admin` 拿 token |
| `PUT /users/{id}/quota` | **admin**。`{gpus, sandboxes}` |
| `GET /users/me` · `GET /users/me/quota` | quota 返回上限与当前用量 |
| `POST /users/me/tokens` · `GET /users/me/tokens` · `DELETE /users/me/tokens/{id}` | `{name, scope, expires_at?}`；`scope: admin` 只能由有 admin 权限的凭据（admin User 的 Session 或 `admin` scope 的 token）申请；明文只在创建响应里出现一次；列表带 `kind`（`token`/`session`）和 `last_used_at`，发起请求的那个凭据带 `current: true`，Session 也能单独吊销 |

**登录**（不需要已有凭据）

| 方法与路径 | 说明 |
|---|---|
| `DELETE /sessions/current` | 退出登录，删掉当前 Session |
| `POST /cli-logins` | 不需要认证，`orrery login` 调用。返回 `{device_code, user_code, verification_uri, expires_in, interval}`：`device_code` 是密钥，只用来轮询；`user_code` 是 8 个辅音字母 `XXXX-XXXX`；`verification_uri` 是控制台的 `/cli-auth`，CLI 打印它加 `?code=<user_code>`，不打开浏览器。未过期的登录超过上限（`defaults.md`）时返回 `429` |
| `POST /cli-logins/approve` | 需要登录。`{user_code}`，大小写、空格和 `-` 不计。把未过期、未授权的登录记到调用方 User 名下，返回 `204`；没有这样的登录返回 `404`。只做标记，不生成 token |
| `POST /cli-logins/token` | 不需要认证，CLI 每 `interval` 秒调一次。`{device_code}`：未授权返回 `{status: "pending"}`；已授权时在这次请求里给授权的 User 生成一个 `user` scope 的命名 API Token，删除这次登录，返回 `{status: "approved", token}`，只返回这一次；过期、不存在或已领取返回 `404` |
| `GET /oidc/login?return=` | 302 到 IdP（authorization code + PKCE），`state` 和 verifier 存在 HttpOnly cookie 里 |
| `GET /oidc/account` | 302 到 Polaris 账号中心 `{issuer}/account?client_id=`，控制台的「编辑资料」链接指向这里 |
| `GET /oidc/callback` | 只按 (`issuer`, `sub`) 匹配 User，匹配不到就建号，用部署默认 Quota。每次登录都从 claims 复制 name 和 email：name 被占用时用 `sub` 消歧，email 被占用时保留已存的值。用 `oidc.audience` 校验 code exchange 拿到的 access token，`entitlements` 含 `orrery:admin` 就设 `is_admin`，否则清掉；access token 无效或 audience 不对时 `400`。Session 记下 ID token 的 `sid`。已停用的 User 返回 `403`，不发 Session。成功后设 Session cookie 并 302 回 `return` |
| `POST /polaris/backchannel-logout` | 不需要认证，Polaris 调用。表单字段 `logout_token`，用 Polaris Go SDK 校验（`aud` = `oidc.client_id`），删掉 `sid` 与之相同的所有 Session，同一 User 的其他 Session 和 API Token 不受影响。没有匹配的 Session 也返回 `200`；token 无效、过期、audience 不对或未签名时 `400`；Polaris discovery 失败时 `503 unavailable`，Polaris 会重试 |
| `POST /polaris/webhook` | Polaris 的 User 事件。按 Standard Webhooks 校验 `webhook-id`、`webhook-timestamp`、`webhook-signature`（HMAC-SHA256，密钥为 `oidc.webhook_secret`，`whsec_` 前缀后是 base64，否则按原字节），时间戳偏差超过 5 分钟或签名不符返回 `401`。按 (`oidc.issuer_url`, `data.sub`) 找 User：`user.disabled` 设 `disabled_at`，`user.enabled` 清掉，`user.deleted` 逻辑删除，`user.updated` 的 `changed` 含 `roles` 时清掉 `is_admin`（下次登录重新判定）。每个应用的事件写审计记录。未知 `sub`、未知类型、比已应用事件更早的事件、Machine User 一律 `204` 并忽略；Polaris 会重试任何非 2xx。已应用过的 `webhook-id`（Polaris 重试时不变）再次送达时 `204` 且不改任何东西，不写审计、不动 `updated_at`。事件时间只到秒且投递乱序：同一秒的事件照常应用，但 `user.enabled` 不会撤销同一秒的 `user.disabled`，无论谁先到（fail closed）。每个事件（含 `user.deleted` 的逻辑删除）在一个事务里应用，失败不留痕迹，重试会重新应用 |

**Volume**

| 方法与路径 | 说明 |
|---|---|
| `POST /volumes` · `GET /volumes` · `GET /volumes/{id}` · `DELETE /volumes/{id}` | `{name, mode?}`，`mode` 取 `rw`（默认）或 `ro`，创建后不变；名字在调用方未删除的卷里唯一，字符规则同 Sandbox 名字；接受 `Idempotency-Key`。卷不绑 Node，没有 provisioning，创建即 `ready`。被 Sandbox 持有时删除返回 `409`；删除立即变成 `deleted`，不向 Node 下发命令，对象由 CAS 清扫回收 |
| `GET /volumes/{id}/files?path=` · `/files/stat` · `/files/content` · `/files/archive` | 只读，参数和返回同 §5 的同名接口，路径相对卷根。由 Control Plane 读 head Generation 的 manifest，内容由 Control Plane 经对象存储的内部地址读取并校验 sha256（预签名 URL 签的是给 Node 和客户端的公开地址），不经 Node，不要求有 Sandbox，不推迟任何 Sandbox 的 Idle Stop。卷被持有时看到的是最近一次提交；还没有 Generation 时是空目录；卷已删除时返回 `409`。`files/content` 同样支持 `Range` |
| `POST /volumes/{id}/uploads` | `{base_generation_id, entries[], delete[]}` → `201` 上传会话、过期时间和缺失对象的预签名 PUT（带 `x-amz-checksum-sha256`）。24 小时内带同一份清单重复提交即续传：只为仍然缺失的对象重新签发 PUT |
| `POST /volumes/{id}/uploads/{upload_id}/commit` | 对每个对象做 `HeadObject`（`ChecksumMode`），把 entries/delete 应用到 base manifest，写入新的 `kind=tree` Generation 并推进 head；返回 `{generation_id, size}`。`base_generation_id` 与当前 head 不一致、卷是 `rw` 且正被 Sandbox 持有、或对象缺失时返回 `409` 并列出问题对象 |
| `GET /volumes/{id}/manifest` | head Generation 的规范化条目 |
| `POST /volumes/{id}/files/downloads` | `{sha256[], filename?}` → 预签名 GET。`sha256` 是对象的摘要：不超过 4 MiB 的文件，或大文件的块。`filename` 只能配一个 sha256，只用于整个是一个对象的文件，是单段名字，对象存储按它返回 `Content-Disposition: attachment`，浏览器存成这个名字而不是 sha256；tar 由 CLI 在本地拼装，Control Plane 不读内容 |

卷是唯一的持久数据面。`rw` 卷同一时间只被一个 Sandbox 持有，持有期间可写；`ro` 卷可被任意多个 Sandbox 同时只读挂载，每个挂载在创建和每次 `start` 时钉住当时的 head Generation，运行中不随后续上传变化。`ro` 挂载内写入失败；`rw` 卷被持有时经 API 写入返回 `409`，停止后再写。上传文件按 0644（可执行 0755）、uid/gid 0、mtime 为提交时间写入，大文件按 4 MiB 分块，单文件上限 1 TiB。

卷经 FUSE 挂载，写开销是本地盘的 2.5–16 倍，有改动时每 60 秒和停止时提交，Node 丢失时丢掉最近一次提交之后的写入。Git 仓库和构建应放在 Sandbox 自己的文件系统里（`runtime.md` §17），平台不拦。

字段：`name`、`mode`（`rw`、`ro`）、`state`（`ready`、`deleted`）、`head_generation_id`、`held_by`（持有它的 Sandbox，没有时为 `null`）、`committed_at`（head Generation 的提交时间，没有时为 `null`）、`size`（head Generation 的字节数）、`pending_migration`（从 Workspace 迁移来、目录还在原 Node 上没有上传：挂着它的 Sandbox 在那台 Node 上启动并提交之后才有内容，在此之前文件接口看到的是空目录；`runtime.md` §16 的升级迁移）。

上传的条目是 `{path, type: file|dir|symlink, size?, sha256?, blocks?, executable?, target?}`：权限只记可执行位，空目录保留，最多 1,000,000 条。超过 4 MiB 的文件带 `blocks`：按 4 MiB 切分后各块的 sha256，按顺序排列，最后一块可以更短。这种文件的 `sha256` 由服务端按 `SHA-256("orrery-blocks-v1\n" ‖ 各块 32 字节原始摘要按序拼接)` 计算，客户端提交时不填。加前缀，是为了不与内容恰好等于这串摘要的小文件撞上。

**Sandbox**

| 方法与路径 | 说明 |
|---|---|
| `POST /sandboxes` | 见下文请求体 |
| `GET /sandboxes` | 过滤：`owner`（admin）、`state`、`label`、`node`、`has_gpu` |
| `GET /sandboxes/{id}` | 支持 `?wait_for=` |
| `GET /sandboxes/{id}/usage` | 复用 Sandbox 归属权限；只返回当前 Node、当前运行代次的最新采样。包含采样时间、新鲜度和不可用项；未知值不是零 |
| `DELETE /sandboxes/{id}` | 先取消正在跑的 Exec，再删除；它的 Generation 和上次运行它的 Node 上的缓存一并删除（`DropSandboxDisk`），持有的卷随之释放 |
| `POST /sandboxes/{id}/commit` | `202`，`commit_pending` 置真；Agent 冻结 Sandbox 取一个时间点，把文件系统和它持有的卷都提交成新的 Generation，两者都成为 head 后 `commit_pending` 变为假（`runtime.md` §16、§17）。用来让写入离开 Node：之后 Node 丢失，也只丢这个时间点之后的写入。Sandbox 必须是 `ready`，否则 `409`；它所在 Node 的 Agent 协议 minor 低于 8（不认识 `CommitSandbox`）时也返回 `409`，detail 说明须先升级这台 Node 的 Agent，`commit_requested` 不增加（`node-protocol.md`）。请求在已有请求未完成时到达，会在它之后再提交一次，所以 `commit_pending` 变为假时，覆盖了所有已返回 `202` 的请求。接受 `Idempotency-Key` |
| `POST /sandboxes/{id}/start` · `POST /sandboxes/{id}/stop` | `start` 重新进入 `pending` |
| `POST /sandboxes/{id}/execs` · `GET /sandboxes/{id}/execs` | 见 §4 |
| `/sandboxes/{id}/files/...` | 见 §5 |
| `POST /sandboxes/{id}/ports/{port}/ticket` · `GET /sandboxes/{id}/ports/{port}/tunnel` | 见 §6 |

创建请求体：

```
name?, labels?
runtime?: container|local       # 默认 container；调用方分不出 runc Node 和 runsc Node
volumes?: [{volume, path}]        # 最多 16 个，创建后不变；卷 id 或名字；挂载时按卷的 mode 持有或只读挂载，见下
template?: TemplateVersion id 或 Template 名   # 名字解析到 current 版本，先找自己的再找平台的；container 不写就用 `platform_templates` 的默认项（`gpu.count > 0` 时用 `default_gpu` 项，没有则退回 `default`），local 没有 Template
secrets?: {ENV_NAME: secret_name}
cpu, memory, gpu?: {count, model?}
disk?: 非负整数字节                # 单 Sandbox 本地磁盘硬上限；下文定义默认值
idle_stop?: 秒数，默认 900，0 表示关闭
egress?: {mode: open|none|allowlist, allow?: [CIDR[:port]]}   # 不写等于 {mode: open}
```

`disk` 创建后不可变，响应返回生效值。省略取部署默认；部署默认不限时 `0` 表示不限。部署默认有限时，它也是请求上限，显式 `0` 或超过默认值返回 `400 invalid_request`。升级前的 Sandbox 保持不限。有限请求只允许在已自检可强制限额的 Node 上启动；按既有期限排队，`blocked_reason` 区分缺少能力与磁盘空间不足，不降级为不限。限额计入根文件系统的可写层和持有卷的本地 `data/` 分配块，不是物理容量预留。

`usage` 中 CPU 是采样间的平均占用核数，内存以字节返回实例实际用量与上限；GPU 只按分配给该实例的整卡 UUID 返回利用率及显存。磁盘样本仅来自限额项目；实例停止、换代、Node 离线或未能可靠归因时不返回旧值或整机值。`/metrics` 只允许 admin 抓取，以 Prometheus 文本提供平台汇总，不含 Sandbox、owner 等标识。

`GET /sandboxes/{id}/usage` 响应字段固定为：`sampled_at`（RFC 3339，无样本时 `null`）、`freshness`（`fresh`：样本在 Node 可达窗口内；`stale`：样本仍属当前实例但已超出该窗口；`unavailable`：没有可归属样本）、`cpu_cores`、`memory_bytes`、`memory_limit_bytes`、`gpus[]`（`uuid` 与可空的 `utilization_percent`、`memory_used_bytes`、`memory_total_bytes`）、`disk_bytes`、`unavailable[]`。除 UUID 外的测量值都可为 `null`，表示未知而不是 0；`unavailable[]` 列出本轮缺失的项（`cpu`、`memory`、`memory_limit`、`gpu`、`disk`）。`disk_bytes` 只来自实例自己的有限项目内核计量；不限、无可靠读数或已换代时 `null`，不代替整盘数字。`/metrics` 至少包含 `orrery_nodes{status}`、`orrery_sandboxes_queued` 与 `orrery_usage_samples{status="fresh"|"stale"}`，均为低基数平台汇总。

Sandbox 的文件系统属于它自己：根文件系统里写下的一切（装的包、`/workspace` 里的文件）跨 stop 和 start 保留，删除 Sandbox 时才删；停止时提交为 Generation，之后可以在任意可行的 Node 上启动（Volumes，`runtime.md` §16）。`/workspace` 是普通目录，是 Exec 的默认 cwd。

`volumes`：

- `path` 是绝对路径，规范化后不能是 `/`，不能落在 `/proc`、`/sys`、`/dev`、`/.orrery` 之下，彼此不能互相包含；可以是 `/workspace`，这时卷盖住根文件系统里的 `/workspace`。`/resources/<mount>` 不再是保留路径，迁移出的卷可以挂在那里，但只作为普通卷路径。不合规返回 `400`。
- 卷的 `mode` 在创建时确定：`rw` 卷同一时间只被一个 Sandbox 持有，总是读写，从进入 `pending` 起，到 `stopped`、`failed` 或删除完成为止（以 `failed/commit_failed` 结束的保持持有，直到删除，`runtime.md` §17）；从 `stopped`/`failed` 删除不重新持有。创建或 `start` 时 `rw` 卷被别人持有返回 `409`。`ro` 卷可被任意多个 Sandbox 同时挂载，挂载只读并钉住创建或 `start` 时的 head Generation。
- 卷不增加放置约束。卷的写入每 60 秒、停止时和 `POST /sandboxes/{id}/commit` 时提交，Node 丢失时丢掉最近一次提交之后的写入；`fsync` 过的写入能扛住守护进程崩溃和 Node 重启（`runtime.md` §17）。

响应字段另有 `template`（创建时解析到的 TemplateVersion digest）、`runtime`、`egress`（不写时也回 `{mode: open}`）、`address`（Sandbox 当前的 IPv4 地址，每次 start 都会变，不在运行时为空）、`volumes`、`state`、`cause`、`node_id`（运行中为所在 Node；停止后为上次运行它的 Node，只作放置偏好；那台 Node 淘汰了它的缓存后为 `null`）、`commit_pending`（有 `POST …/commit` 还没完成；Sandbox 停止时，停止时的提交覆盖它，置假；Node 丢失时也置假，同时挂上 `changes_lost`）、`conditions`（`commit_stalled`：提交在重试，停止时 Sandbox 停在 `stopping`，运行中的提交照常运行；`changes_lost`：所在 Node 丢失，最近一次提交之后的改动没了），`pending` 时还有 `queue_position` 和 `blocked_reason`。

`runtime`：

- `container` 只放到 containerd Node 上（runc 和 runsc 都算），`local` 只放到 Local Node 上；重启后仍作为准入约束。Isolation Runtime 不能在请求里选；要全部跑在 gVisor 下，就只注册 runsc Node。
- `local` 带了 `template` 时返回 `422 unsupported`。
- Local 上没有 `/workspace`：cwd 是 Sandbox 工作目录在宿主上的路径，也写在环境变量 `ORRERY_WORKSPACE` 里；Exec 的 `cwd` 相对于这个路径，停止后保留的只有这个目录。卷不挂到 `path`，而是 `ORRERY_VOLUMES` 指向的目录下每个卷名一个子目录；只读挂载同样以只读方式出现。
- Local 上所有 User 共用 Node 配置里的同一个非特权 uid，User 之间没有隔离（文件、信号、loopback 端口都互通），只给可信的内部用户用。GPU 可见性为 `best_effort` 时也接受。

`egress`：

- 它是调用方的 Egress Mode，只能在 Egress Rules 允许的范围内再收窄。实际生效的 Egress Policy 按 Egress Rules `allow` → Egress Rules `deny` → Mode 的顺序求出（`runtime.md` §13）；Rules 的 `allow` 对 `none` 和 `allowlist` 也生效。
- `open`：Rules 之外全部放行。`none`：Rules `allow` 之外全部丢弃。`allowlist`：Rules 之外只放行 `allow` 所列条目。
- 校验，不合法一律 `400 invalid_request`：带了 `egress` 就必须带 `mode`，取值只能是上面三种；`allowlist` 必须带非空的 `allow`；其他 mode 带了 `allow`（哪怕是空列表）也拒绝；`allow` 的每一项是 IPv4 CIDR（单个地址等于 `/32`），可带 `:port`（1–65535），项数上限见 `defaults.md`。没有「空 `allow` 等于不出网」的写法，不出网用 `none`。
- 创建后不可改，存在 Sandbox 上，每次 start 原样重新应用。Egress Rules 变了，只影响此后创建或 start 的 Sandbox。
- `mode` 不是 `open` 时，只放到 `egress_policy` 为 `enforced` 的 Node 上，重启后仍作为准入约束；创建时没有这样的 Node 就返回 `422 unsupported`。`runtime: local` 带这样的 `egress` 同样是 `422 unsupported`。`open` 不约束放置。

Sandbox 和 Exec 保留原有 `cause`；已确认的失败可附带白名单枚举 `stage` 和 `reason`，区分命令、工作目录、权限和可确认的磁盘限额或文件系统空间不足。未知或来自旧 Agent 的结果可不带诊断字段；不发布宿主路径、环境、Secret、原始错误或从用户 stderr 猜测的原因。

启动诊断在 Sandbox 响应顶层、Exec 的 `result` 内；普通输出的末尾 `result` 帧和 PTY 的 `exit` 帧使用同样的枚举：

| 字段 | 值 | 含义 |
|---|---|---|
| `stage` | `sandbox_create` | Agent 应用 Sandbox Create 失败；更细的既有分类仍由 `cause` 表达 |
| `stage` | `exec_prepare` | Supervisor 在启动命令之前准备控制规格、输出或 PTY 失败 |
| `stage` | `exec_start` | Supervisor 尝试启动命令失败，`cause` 仍为 `start_failed` |
| `reason` | `command_not_found` | 命令查找失败，或确认命令路径不存在；不把已有文件的缺解释器/动态加载器归到这里 |
| `reason` | `cwd_not_found` | 已确认工作目录不存在 |
| `reason` | `permission_denied` | 类型化权限错误（如 EACCES/EPERM） |
| `reason` | `disk_quota_exceeded` | 类型化 EDQUOT；03 的存储路径可复用，不等于 User 配额 `cause=quota_exceeded` |
| `reason` | `filesystem_full` | 类型化 ENOSPC；不等于已确认命中单实例磁盘限额 |

只确认阶段时仅带 `stage`；不能可靠确认的原因省略 `reason`，裸错误或相似文本不作为证据。旧行/旧 Agent 允许两字段都缺失；未知枚举在信任边界丢弃。Exec 的首次终态结果与 Sandbox 同 generation 的首次失败持久化后，重复交付不覆盖；Sandbox 再次 start 清除上一次诊断。用户 GET 重读无需 Agent 在线。

**Sandbox Service**

Sandbox Service 是一个 owner 作用域内稳定的服务名和端口集合，用来承载依赖服务。它不拥有 Sandbox，也没有镜像、资源、生命周期、状态机或日志。**Endpoint** 是 Service 的成员 Sandbox；**Binding** 是消费者 Sandbox 对 Service 的显式授权。Service、Endpoint 和 Binding 必须属于同一个 owner。`runtime: local` 不支持，相关接口返回 `422 unsupported`。

| 方法与路径 | 说明 |
|---|---|
| `POST /services` · `GET /services` · `GET /services/{id}` · `DELETE /services/{id}` | `{name, ports, allowed_consumers?}`；`name` 是 RFC 1123 label，在 owner 未删除的 Service 里唯一，创建后不可变；`ports` 非空，每项 1–65535，创建后不可变；`allowed_consumers` 可选，是同一 owner 的 Sandbox id 列表，空表示同 owner 任意 Sandbox 都可 Binding。删除 Service 不删除 Sandbox，级联移除它的 endpoint 和 Binding。接受 `Idempotency-Key` |
| `POST /services/{id}/endpoints` · `PATCH /services/{id}/endpoints/{sandbox_id}` · `DELETE /services/{id}/endpoints/{sandbox_id}` | `POST {sandbox_id}` 加入一个同一 owner、非 Local 的 Sandbox，`ready` 初始为假；`PATCH {ready}` 只改 `ready`，Sandbox 不是 `ready` 时置真返回 `409`。只有 `ready` endpoint 进入 DNS 和 Access Edge。Sandbox 停止、失败或删除时，Control Plane 清除 `ready` 或移除 endpoint |
| `POST /sandboxes/{id}/bindings` · `GET /sandboxes/{id}/bindings` · `DELETE /sandboxes/{id}/bindings/{service}` | `POST {service}`；`{id}` 是 consumer Sandbox，`service` 是 Service id。不携带端口：Service 的 `ports` 就是授权范围。consumer 与 Service 必须同 owner；`allowed_consumers` 非空时只允许列表内的 consumer。重复 Binding 幂等 |

Service 响应字段：`id`、`name`、`ports`、`allowed_consumers`、`endpoints`。`endpoints` 每项是 `{sandbox_id, state, address, ready}`，`state` 和 `address` 取 Sandbox 的当前值，没有运行时 `address` 为空。owner 之外一律 `404 not_found`。`POST /services` 接受 `Idempotency-Key`；endpoint 和 Binding 的主键就是自然键，重复创建返回已有资源，不读该头。所有 Service、Endpoint、Binding 变更写 Audit Record，`action` 分别为 `service.create`、`service.delete`、`service.endpoint.create`、`service.endpoint.ready`、`service.endpoint.delete`、`sandbox.binding.create`、`sandbox.binding.delete`；target 是 Service 或 Sandbox。Service 删除只删 Service 和它的 endpoint/binding 行，不删 Sandbox；Sandbox 删除级联移除它的 endpoint 和 Binding。

名字解析：

- 每个 Sandbox 属于其 owner 的 DNS zone `<owner-uuid-without-hyphens>.orrery`。`/etc/resolv.conf` 的 `search` 把该 zone 放在最前，`nameserver` 顺序是网桥网关在前、宿主 upstream 在后；所以 `postgres` 经 search 解析为 `postgres.<ownerzone>`。
- Agent 在网关 `:53`（UDP 和 TCP）回答该 zone 内 Service 的 ready endpoint A 记录，TTL 5 秒（`defaults.md`）。zone 外返回 SERVFAIL，让 libc 继续尝试宿主 upstream；Service 存在但没有 ready endpoint 时返回 NODATA（名字存在、没有 A 记录）；Service 不存在时返回 NXDOMAIN（名字不存在）。
- DNS 只回答来源 Sandbox 所属 owner 的 zone，并且只回答来源地址在该 Service 的 `consumer_addresses`（该 Node 上绑定该 Service 的 consumer 地址）中的查询；Agent 按来源地址检查 zone 和 Binding，避免跨 owner 枚举。Control Plane 只把该 Node 上已有 consumer Binding 的 Service 推给 Agent；未 Binding 的 consumer 解析不到名字，也没有 Access Edge。
- Egress 链在 Access Edge 放行之后、Egress Policy 之前隐式放行到网桥网关的 UDP/TCP 53。它是平台内部地址，不放开外部网络，也不属于运维的 Egress Rules。

Access Edge 与放置：

- 每个 (Binding, ready endpoint) 编译成一条 Access Edge：target 是 endpoint，source 是 consumer，端口是 Service 的 `ports`。未 Binding 的 consumer 没有边；endpoint 即使没有 Binding 也保留 drop-all 入站链（`runtime.md` §13）。
- `sandboxes.link_target` 在 Sandbox 第一次成为 endpoint 时置真并持久保留；之后动态加入的 endpoint 由 Agent 的 access-target 命令记录并重渲染（`node-protocol.md`）。
- 删除 Binding、移除或失活 endpoint、删除 Service 时，Control Plane 重算并下发 Access Edge，同时按 (source, target) flush conntrack，使已建立的连接也立即断开。DNS 和 Access Edge 都是 fail-closed。
- 能力门禁：Binding 的 consumer 与 Endpoint 只能放在满足 Service participant capability 的 Node 上：Agent 协议 minor ≥ 10，且能力自检同时报告 `service_dns=enforced` 与 `sandbox_links=enforced`（两者缺一不可）。没有满足条件的 Node，或已放置的参与方所在 Node 不满足时，返回 `422 unsupported`。
- 放置：consumer 的 Binding 要求它的 Node 与每个 ready endpoint 的 Node 相同或有 Node Mesh 通路；endpoint 加入 Service 时要求它与每个已放置 consumer 满足同一条件。`pending` 的一端不约束；候选 Node 优先同一 Node。违反返回 `409 conflict`。已建立的 Access Edge 不因 Mesh 通路消失而拆除，只是连不上。

**Service 与 #183**

本设计修订 #183 对“独立 Service 资源”的否决：那个 Service 会复制 Sandbox 的生命周期、配额、状态机和日志；这里的 Sandbox Service 只提供名字、端口和 endpoint 集合，不拥有 Sandbox，也不复制生命周期、配额、日志或状态机，授权仍由编译后的 Access Edge 执行。

它取代此前“Link 创建后不可改、地址不做 DNS”的契约；那两条已删除。用户面的 Link 已移除：`POST /sandboxes` 不接受 `links`，Sandbox 响应不返回 `links`，数据库没有 raw Link 列，client、CLI、MCP 和 SDK 都没有 raw Link 入口。`SandboxLinks` 消息、nft 渲染和 `sandbox_links` 能力只作为 Access Edge 的执行机制保留，不是用户概念。现有 raw Link 数据不回填；这是破坏性变更。

**Exec**：`GET /execs/{id}` · `POST /execs/{id}/cancel` · `GET /execs/{id}/output` · `GET /execs/{id}/pty`，见 §4。

**Node 与容量**

| 方法与路径 | 说明 |
|---|---|
| `POST /enrollment-packets` | **admin**。返回一次性 Packet，写审计 |
| `GET /nodes` · `GET /nodes/{id}` · `DELETE /nodes/{id}` | **admin**。删除见下 |
| `POST /nodes/{id}/pause` · `/resume` · `/declare-lost` | **admin**。宣告 lost 见下 |
| `GET /capacity` | 所有 scope 可读：每个 Node 的 GPU 型号、总数、已分配、状态（`ready`、`paused`、`unavailable`、`outdated`、`lost`），以及 CPU、内存、磁盘，见下 |

Node 的 `status_reason` 说明它为什么 `unavailable`：`heartbeat_stale`（心跳过期或从未上报）、`runtime_unhealthy`、`capability_missing`（缺少必需的 Runtime Capability）；其余状态时为 `null`。

**容量**：`cpu`、`memory` 是 Resource Allocation，不是使用率，形如 `{gpu_pool: {total, allocated}, general_pool: {total, allocated}}`，划分与准入一致：`gpu_pool.total` = GPU 数 × 每卡份额，`general_pool.total` = 扣除宿主预留后的可分配量 − `gpu_pool.total`；`allocated` 分别是有 GPU、无 GPU 的 Sandbox 的 Allocation 之和。没有 GPU 的 Node `gpu_pool` 为 `null`，`general_pool` 即全部可分配量。CPU 单位是核，内存是字节。`disk` 保留 `{total, free, watermark}`（字节、字节、比例），没有 `allocated`。磁盘按实际承载写入的文件系统及水位把关，同盘只计一次；公开受限存储区域，不暴露宿主路径。取数失败不视为空间充足。尚未上报硬件的 Node 这三项都是 `null`。

`disk.regions` 是可选数组（旧 Agent 不提供），每项为 `{areas, total, free, available, limiting}`。`areas` 包含同一文件系统承载的区域名：`agent_data`（Agent 数据）、`containerd`（可写快照）、`containerd_content`（镜像内容）、`buildkit`（构建存储）。`available=false` 时该项的字节值为 0；`limiting=true` 表示低于水位或无法取样。旧 `disk.total/free` 取剩余比例最低的区域，不累加；任何区域不可用时二者为 0。可用且正好达到水位时不受限。排队详情可返回 `waiting for disk space: <区域列表>` 或 `waiting for disk observation: <区域列表>`；暂时受压或未知仍按排队期限等待，不据此判为 `unsatisfiable`。

Paused Node 不接收新的 Sandbox（包括重新启动的）和构建，已经在运行的不受影响。

**宣告 lost**：

- Node 当前可达时返回 `409`。
- 不可撤回：同时清空 Node Token 并置 `paused`。Agent 重连时收到 `UNAUTHENTICATED`，清掉本地身份；这台宿主只能作为新 Node 重新注册。
- 级联在一个事务里完成：
  - 这台 Node 上运行中、`stopping` 和已绑定到这台 Node 的 `pending` 的 Sandbox 变成 `stopped`，cause 为 `node_lost`，挂上 `changes_lost`，释放 Allocation、GPU 和卷的持有；之后 `start` 从各自的 head Generation 在别处启动。已经 `stopped` 的不受影响，它们的数据在 head Generation 里；`deleting` 的直接变成 `deleted`；
  - 未结束的 Exec 以 `node_lost` 结束；
  - 进行中的构建变成 `failed/node_lost`。

**删除 Node**：

- 前提：已 paused，没有在这台 Node 上运行、`stopping` 或已绑定到它的 `pending` 的 Sandbox（含构建行），否则 `409`。停止的 Sandbox 不阻止删除，它们的放置偏好随之失效。
- 这一行留作墓碑：写 `deleted_at`，清空 Node Token，删掉它的 `gpus` 行；墓碑不清理。
- 删除后的 Node 不出现在 `GET /nodes` 和 `/capacity` 里。
- 还连着的 Agent 收到 `UNAUTHENTICATED`，流被关闭。

**Template**

| 方法与路径 | 说明 |
|---|---|
| `POST /templates` · `GET /templates` · `GET /templates/{id}` · `DELETE /templates/{id}` | `POST` 接受 `{name, description?}`；`description` 可选，trim 后最多 1024 字符，空串表示没有，用户 Template 创建后不可改。Template 响应（列表与详情）始终包含 `description`（空时为空串）、`default`（布尔）、`default_gpu`（布尔）；`default` / `default_gpu` 只在平台 Template 且名字等于配置中的默认项时为真，用户 Template 恒假 |
| `POST /templates/{id}/versions` | `{import: {ref, auth_secret?}}` 或 `{build: {dockerfile, base?, contexts?, secrets?}}`，见下；接受 `Idempotency-Key` |
| `GET /templates/{id}/versions` · `GET /templates/{id}/versions/{v}` · `DELETE /templates/{id}/versions/{v}` | current 版本、有 Sandbox（含 stopped）引用、或 build 来源且仍在 `building`（先 cancel）时删除返回 `409`；否则写墓碑，见下 |
| `PUT /templates/{id}/current` | `{version}`，用于回滚；版本变成 `ready` 时指针自动移过去 |
| `POST /templates/{id}/versions/{v}/cancel` | 取消构建或导入 |

- **状态**：`building → ready | failed | cancelled`，导入和构建共用。
- **request**：TemplateVersion 带上创建它的请求体 `request`（`{import}` 或 `{build}`，原样保存，Secret 只有名字），用来从某个版本开始填新版本；原样再提交一次即重新构建，tag 导入会重新解析 tag。
- **删除 Template**：写墓碑；被引用的版本保留到最后一个引用消失，然后删掉 registry 里的 manifest。名字只在未删除的 Template 间唯一。
- **删除 TemplateVersion**：写墓碑，返回 `202`，此后它不出现在 API 里。purge 删掉 registry 里的 manifest，再删这一行；同一 Template 的其他版本仍用同一 digest 时保留 manifest。删除 manifest 失败时下一轮重试。
- **平台 Template**：来自部署配置的 `platform_templates`（`defaults.md`），出现在每个 User 的 `GET /templates` 里；对它增删改返回 `403`。`description` 来自配置，Control Plane 每次启动按配置同步（即使 digest 未变也更新）；环境变量模式没有 `description`，为空串。
- **审计**：Template 与 TemplateVersion 的变更写 Audit Record，`action` 为 `template.create`、`template.delete`、`template.current`、`template.version.create`、`template.version.cancel`、`template.version.delete`、`template.version.build`、`template.version.build.failed`，target 是 `template`。
- **import**：`ref` 是 `ref:tag`（省略 tag 即 `latest`）或 `ref@sha256:…`。tag 在请求里用调用方凭据解析成 digest，解析失败返回 `invalid_request`，之后只按该 digest 复制，审计记录原始 ref 和解析结果；部署配置的 `platform_templates` 仍只认 digest。`auth_secret` 是调用方一个 Secret 的名字，值为 docker `config.json`。Control Plane 用 go-containerregistry 把整个 index 流式复制到平台 registry，保留原 digest。Node 只从平台 registry 拉镜像。
- **build**：
  - `dockerfile` 是文本；没有默认构建上下文。
  - `base?` 是平台内的 Template 引用（同 Sandbox 的 `template`），解析为该 Template 的 current 版本 digest。带 `base` 时构建是单阶段：`dockerfile` 只写该阶段的构建步骤，不得包含任何 `FROM`；平台把 `FROM base` 拼在步骤前，`base` 以命名上下文 `docker-image://<registry>/…@<digest>` 注入。不带 `base` 时 `dockerfile` 必须自带至少一条 `FROM`，可写外部镜像 `ref:tag` 或 `ref@sha256:…`、`scratch`、前面的 stage 或 `contexts` 里的命名上下文；tag 由 BuildKit 在构建时解析，provenance 记录解析出的 digest。`base` 与 Dockerfile 的 `FROM` 同时出现或都没有，返回 `invalid_request`；多阶段构建不写 `base`，在 Dockerfile 里自己写 `FROM`。
  - `contexts?: {name: volume}`，创建时钉住该卷的 head Generation，作为命名上下文只读传入。
  - `secrets?: {id: secret_name}`：Dockerfile 里每个 `RUN --mount=type=secret,id=<id>` 引用的 id 都必须映射到一个 Secret；`secrets` 里未被 Dockerfile 引用的 id 返回 `invalid_request`。带 `secrets` 的构建不用缓存。
  - 构建以 `system` 优先级准入，资源上限和超时见 `defaults.md`，不计入 User Quota；只放到 `template_build` 为 `enforced` 的 Node 上，与 Node 用哪种 Runtime 无关。provenance 记录 BuildKit 实际解析出的 FROM digest 和各 context 钉住的 Generation。执行细节见 `runtime.md` §12。

构建中的 TemplateVersion 带 `build_exec_id`，构建日志用 `GET /execs/{id}/output` 读。

**Secret**：`PUT /secrets/{name}`（创建或覆盖，只写）· `GET /secrets`（只返回名字和更新时间）· `DELETE /secrets/{name}`。

**审计**：`GET /audit`，**admin**，过滤 `actor`、`action`、`target`、时间区间。

## 4. Exec

`POST /sandboxes/{id}/execs`：

```
argv: [string]        # 不经过 shell
env?: {k: v}
secrets?: {ENV_NAME: secret_name}   # 见下
cwd?: 相对 /workspace 的路径（Local 上相对 Sandbox 工作目录的宿主路径）
timeout?: 秒数
stdin?: string        # 一次性写入后关闭；PTY 模式下忽略
pty?: {rows, cols}    # 带上就是 PTY 模式
```

`secrets`：

- 按名字引用 Sandbox owner 的 Secret，与请求者是谁无关。
- 创建 Exec 时解析一次，值加密存在 Exec 上（`schema.md`），不进 `env` 和 `stdin`。之后改了 Secret，下一个 Exec 就拿到新值，Sandbox 不用重启。
- 键的校验、引用不存在的 Secret、没有 `encryption_keys` 时的错误，都与 `POST /sandboxes` 的 `secrets` 相同。
- 与 Sandbox 的 `secrets` 同名时，Exec 的覆盖 Sandbox 的（`node-protocol.md`）。
- 用同一个 `Idempotency-Key` 重放时返回已有的 Exec，不重新解析。
- 带非空 `secrets` 创建的 Exec 写一条 Audit Record：`action` 为 `sandbox.exec.create`，target 是 Sandbox，actor 是请求者，`detail` 为 `{exec, owner, secrets}`，即 Exec id、Sandbox owner 和引用的 Secret 名字，不含值。重放不写，不带 `secrets` 的 Exec 也不写。

Sandbox 不在 `ready` 时返回 `409`。字段：`state` 从时间戳派生（`pending`、`running`、`canceling`、`finished`）；`result: {cause, exit_code?, signal?}`；`log_truncated`。

`cause` 的取值：`exited`、`canceled`、`timed_out`、`oom_killed`、`runtime_lost`、`node_lost`、`pty_idle`、`start_failed`。`start_failed` 表示命令从未开始，可以重试。在 runsc Node 上撞到内存上限，Exec 报 `oom_killed`，但也可能整个 Sandbox 随之停止（`stopped/runtime_lost`，runtime.md §9）。

**输出**（仅限非 PTY）：`GET /execs/{id}/output?after=<offset>` 返回一页 `[{seq, stream, data, encoding?}]`。`offset` 是上一帧末尾在 Node 记录里的字节偏移（`seq + 5 + len(data)`，base64 帧按解码后的长度算）；首屏省略或传 `0`。`stream` 取 `stdout`、`stderr`、`truncated` 之一。`data` 是 UTF-8 文本，Exec Supervisor 只在字符边界上切分；遇到非法字节时，该帧带 `encoding: base64`。加 `&follow=true` 就升级为 WebSocket，推送同样的帧，Exec 结束后以一条 `{type: "result", ...}` 帧收尾。

**PTY**：`GET /execs/{id}/pty` 是 WebSocket，子协议为 `sandbox.v1`。二进制帧传终端字节，文本帧传控制消息（`resize {rows, cols}`）。服务端先回放 Node 上的环形缓冲；进程退出时，在关闭连接之前发送 `{type: "exit", ...}` 文本帧。多个连接可以同时写入。

## 5. 文件

挂在 Sandbox 下，访问它自己的文件系统。路径参数 `path` 相对于 `/workspace`，以 `/` 开头时是根文件系统里的绝对路径（Local 上一律相对 Sandbox 工作目录的宿主路径）。卷的挂载点下不可访问（`400`）：卷用 `/volumes/{id}/files`。前提条件：Sandbox 必须是 `ready`，否则 `409`；Node 不可达返回 `503`。

| 方法与路径 | 说明 |
|---|---|
| `GET /sandboxes/{id}/files?path=` | 列目录 |
| `GET /sandboxes/{id}/files/stat?path=` | |
| `GET /sandboxes/{id}/files/content?path=` | 支持 `Range`；`Content-Type` 按文件名，另带 `Content-Disposition: attachment`、`X-Content-Type-Options: nosniff`、`Content-Security-Policy: sandbox`：文件由 Sandbox 写入，在控制台源上只下载不渲染 |
| `PUT /sandboxes/{id}/files/content?path=` | 写到临时文件后原子 rename |
| `POST /sandboxes/{id}/files/mkdir` · `POST /sandboxes/{id}/files/move` | `{path}` · `{from, to}` |
| `DELETE /sandboxes/{id}/files?path=` | |
| `GET /sandboxes/{id}/files/archive?path=` · `PUT /sandboxes/{id}/files/archive?path=` | tar 下载 · tar 上传并解包 |

路径用 `os.Root` 解析，越界一律拒绝，不做改写；只处理普通文件、目录和符号链接（`file-transfer-mechanics-and-path-safety.md`）。

## 6. 端口转发

只有 owner 或 admin 能访问，子域名格式为 `<port>--<sandbox_id>.<apps_domain>`。泛域名和证书由部署配置。

- 浏览器：`POST /sandboxes/{id}/ports/{port}/ticket` 返回一个带签名票据的 URL，票据有效期不超过 1 分钟。Gateway 收到票据后，把它换成该子域名上的 cookie。转发前去掉 API Token 和 cookie。
- CLI：`orrery port-forward` 带 API Token 打开 `GET /sandboxes/{id}/ports/{port}/tunnel` WebSocket，承载原始 TCP 字节。

非 owner 且非 admin 访问一律返回 `404`。

## 7. MCP Tool API

工具集手写精选，不按 OpenAPI 生成；长时间跑的 Exec 用 handle 加轮询；没有 PTY 工具。

**传输与认证**

- 只走 stdio，命令是 `orrery mcp`。
- 凭据解析和其它 CLI 子命令一致：`--token` > `ORRERY_SANDBOX_TOKEN` > config 文件。

**协议**

- 用 go-sdk v1.8.0 协商版本：优先 2026-07-28，也接受旧修订。
- capability 只声明 `tools`，不声明 `logging`；诊断信息写 stderr。
- 不提供 Resources、Prompts、completions、Elicitation 和 Tasks。
- `tools/list` 的顺序固定，并标为可缓存。
- 提供 server `instructions`，用一小段话说明典型流程：`sandbox_create` → `exec_run` → `exec_output` → `sandbox_delete`。

**工具清单**（共 19 个，名字都是 snake_case）

| 工具 | 对应 REST | annotations |
|---|---|---|
| `sandbox_create` | `POST /sandboxes`，然后 `wait_for=ready` | |
| `sandbox_list` | `GET /sandboxes` | readOnly |
| `sandbox_get` | `GET /sandboxes/{id}?wait_for=` | readOnly |
| `sandbox_usage` | `GET /sandboxes/{id}/usage` | readOnly |
| `sandbox_start` | `POST …/start` | idempotent，destructive=false |
| `sandbox_stop` | `POST …/stop` | idempotent |
| `sandbox_commit` | `POST …/commit`，然后 `wait_for=committed` | idempotent，destructive=false |
| `sandbox_delete` | `DELETE /sandboxes/{id}` | idempotent，destructive |
| `exec_run` | `POST /sandboxes/{id}/execs`，然后读输出 | destructive |
| `exec_output` | `GET /execs/{id}/output`，`GET /execs/{id}` | readOnly |
| `exec_cancel` | `POST /execs/{id}/cancel` | idempotent，destructive |
| `file_list` / `file_stat` / `file_read` | §5 | readOnly |
| `file_write` | `PUT …/files/content` | idempotent，destructive |
| `file_mkdir` | `POST …/files/mkdir` | idempotent，destructive=false |
| `file_move` | `POST …/files/move` | destructive |
| `file_delete` | `DELETE …/files` | idempotent，destructive |
| `port_url` | `POST …/ports/{port}/ticket` | readOnly=false，destructive=false |

每个工具都要有：

- `title`；
- JSON Schema 2020-12 的 `inputSchema`（无参数时用 `{"type":"object","additionalProperties":false}`）和 `outputSchema`；
- 返回的 `structuredContent` 必须符合 `outputSchema`，同时附一个 text content，内容是同一份 JSON。

不写 `openWorldHint`，沿用默认值 true：Sandbox 里的命令可以访问网络。

**参数与语义**

- `sandbox_create`：
  - 参数照搬 `CreateSandboxRequest` 的全部字段，包含 `disk`：省略取部署默认，`0` 仅在部署默认不限时表示不限。
  - 创建后用 `wait_for=ready` 等待，每次最多 60 秒；超时就返回 `pending`，带上 `queue_position` 和 `blocked_reason`。
  - 想继续等，就调用 `sandbox_get{id, wait_for}`。
- `sandbox_usage{sandbox_id}`：对应 `GET /sandboxes/{id}/usage`，返回当前 Node、当前运行代次的最新采样；可空测量值保持 `null`，缺失项列在 `unavailable`，不能读作 0。`sandbox_get` 与 `exec_run` 的 `stage`/`reason` 是同一份白名单诊断，供调用方给出下一步动作。
- `exec_run{sandbox_id, command, cwd, env, secrets, stdin, timeout, wait_seconds}`：
  - `command` 是一个字符串，执行为 argv `["sh","-c",command]`。
  - `timeout` 是 Exec 自己的超时，到点会杀掉进程；`wait_seconds` 只决定这次调用等多久，默认 30，上限 300，不等后进程照常跑。工具描述里写清两者的区别。
  - Exec 结束时，返回 `exec_id`、`state`、`result`、输出尾部 32 KiB（stdout 和 stderr 按帧顺序分开返回）、`log_truncated`，以及下一次读取用的 `after`。
  - 没结束就返回 `exec_id`、`state: running` 和到目前为止的输出尾部。
  - 等待期间，如果请求带了 `progressToken`，就发进度通知：已输出的字节数和当前状态。
- `exec_output{exec_id, after, wait_seconds}`：
  - 给了 `after`：从 `after` 开始，最多返回 32 KiB，附 `next_after`。
  - 没给 `after`：返回尾部 32 KiB。
  - 带 `wait_seconds` 时，一直等到有新输出或 Exec 结束为止。
- `exec_id` 的有效期跟 Exec 本身一样，写在 `exec_run` 的描述里。id 查不到时，用 `isError` 返回 `not_found`。
- `file_read{sandbox_id, path, offset, limit}`：
  - 上限 1 MiB。
  - UTF-8 内容返回 text content；`image/*` 返回 image content；其它二进制放进 `structuredContent.content_base64`，并标出 `encoding: base64`。
- `file_write{sandbox_id, path, content, encoding: text|base64}`：上限 1 MiB。
- 不提供 tar 归档工具，大文件和归档走 CLI。
- `port_url{sandbox_id, port}`：返回带票据的 URL，交给人在浏览器里打开；在描述里写明票据 1 分钟内有效。

**错误**

- REST 返回的 problem+json 转成 `isError: true` 的结果，带上 `code`（取自 §2 的封闭目录）和 `detail`。
- 参数校验失败也用 `isError` 返回。
- 只有工具名不存在、请求格式错误、进程内部错误，才用 JSON-RPC 错误。

**配置**：README 给出 `claude mcp add orrery -- orrery mcp` 和通用 JSON 配置示例，不做 `mcp init`。

## 8. Web 控制台

独立源码，构建成静态文件后嵌进 `orrery-server`，由 `api` 监听面在 `/` 下提供，与 `/api/v1` 同源，不开 CORS。它只调用本文列出的接口，用 Session cookie 认证。范围以下面的页面清单为准，不追求与每个 operation 对等；清单外的操作用 CLI。

技术栈与构建：

- Vite + React + TypeScript + TanStack Router（文件路由）+ TanStack Form + TanStack Query + Zod + shadcn/ui + Paraglide（i18n）。
- 纯 SPA，不引入 TanStack Start 运行时；目录结构参考 Start 模板。
- 源码在 `web/`，产物经 `go:embed` 嵌入，未命中静态文件的路径回退到 `index.html`。仓库提交一个占位 `index.html`，不装 node 也能 `go build`；真正的构建放在 Makefile 和 Dockerfile 的多阶段构建里，`dist` 不进仓库。

约定：

- **语言**：控制台支持中文和英文，默认跟随浏览器偏好，用户的选择存在浏览器本地（`localStorage` 的 `PARAGLIDE_LOCALE`），不进入 URL。服务端只返回机器值（枚举、`code`、`cause`），显示标签由控制台负责；错误 `detail`、`blocked_reason`、日志和终端输出保持服务端原文。
- **刷新**：没有推送，控制台轮询。资源处于非终态时，详情 2 秒、列表 5 秒刷新一次；进入终态后停止。
- **终端与日志**：用同一个终端模拟器渲染，日志用只读实例。`base64` 帧解码后显示，`truncated` 帧显式标出；超出 scrollback 的部分用 CLI 看。

| 页面 | 用到的接口 |
|---|---|
| 登录 `/login?return=` | `GET /oidc/login`，只有「使用 Polaris 登录」 |
| CLI 授权 `/cli-auth?code=` | `POST /cli-logins/approve`：页面预填 `code`，提示与终端核对，点「授权」才调用；打开或刷新页面不生成任何东西，token 不在页面上出现。不在侧边栏里，只由 `orrery login` 打印的链接进入 |
| Sandbox 列表与详情 | `GET /sandboxes`（admin 多一个 owner 下拉，选项来自 `GET /users`，默认自己）；创建、start、stop、删除；`queue_position`、`blocked_reason`、`conditions`。创建表单：name、template（`GET /templates`，自己的和平台的；选项显示名称和描述）、“部署默认”（显示解析到的 Template 名称和描述，按是否请求 GPU 取 `default_gpu` 或 `default`）、cpu、memory、disk（留空取部署默认，0 在部署默认不限时表示不限）、gpu 数量与型号（`GET /capacity`）、卷（从 `GET /volumes` 选，可加多个，每个填挂载路径）、idle_stop。详情另显示 `GET /sandboxes/{id}/usage` 的采样与新鲜度，并把单沙箱已用/上限和节点剩余空间分开展示。secrets、labels 用 CLI |
| Exec | `GET /sandboxes/{id}/execs`、`output?follow=true` 跟随、`POST /execs/{id}/cancel` |
| 终端 | `POST /sandboxes/{id}/execs` 带 `pty`，argv 默认 `["/bin/sh", "-l"]`，可改；然后 `GET /execs/{id}/pty`。不提供非 PTY 的运行表单 |
| 文件 | §5 的列目录；单文件上传 `PUT files/content`；下载走同源链接，文件用 `files/content`，目录用 `files/archive`。不做浏览器内 tar 上传、删除、移动、mkdir、编辑 |
| 卷 | 列表与详情：`GET /volumes`、`GET /volumes/{id}`，显示名字、模式、state、持有它的 Sandbox、最近一次提交时间、大小；`POST /volumes` 新建（可选 `rw`/`ro`）；删除（`rw` 被持有时禁用并说明原因）。详情页用 §5 同样的浏览组件只读浏览 `GET /volumes/{id}/files`（标明「截至最近一次提交」），经 `POST /volumes/{id}/uploads` 上传文件和目录并提交，下载文件和目录归档，另有「用这个卷新建 Sandbox」 |
| 端口 | 详情页输入端口号，`POST /sandboxes/{id}/ports/{port}/ticket` 后打开返回的 URL |
| Template | 列表、创建（可填 description）、删除；列表与详情显示 description 和平台 Template 的 default / default_gpu 徽标；版本：构建（base、dockerfile、secrets）、导入、cancel、删除、设为 current；构建日志。构建表单选 `base` 时 Dockerfile 只写步骤（不写 `FROM`），不选时 Dockerfile 自带 `FROM`；构建密钥只在 Dockerfile 引用 `RUN --mount=type=secret,id=<id>` 时按 id 显示对应的 Secret 选择，没有引用时不显示，绑定密钥会禁用构建缓存。构建的 contexts 用 CLI |
| Secret | 名字列表、覆盖写入、删除 |
| 我的 token 与 Session | `/users/me/tokens` 的列表（带 `kind`、`last_used_at`）、创建（明文只显示一次）、吊销；`DELETE /sessions/current`；非机器 User 有链到 `GET /oidc/account` 的「编辑资料」 |
| admin | User：列表（标出 Polaris 关联或机器 User）、Quota、删除。Node：`/nodes` 和 `/capacity` 列表、pause/resume、删除。`GET /audit` 按 actor、action、target、时间区间过滤并分页。declare-lost 和 Enrollment Packet 用 CLI |

## 9. SDK

两个 SDK 都手写。

- **Go**：
  - 公开包 `github.com/zibyn/orrery/client`，用 `client.New(baseURL, token)` 创建。
  - 方法第一个参数都是 `ctx`，请求和响应的结构体手写。
  - 错误类型 `*client.Error{Status, Code, Detail}`。
  - 提供帮助函数 `RunExec` 和 `FollowOutput`。
  - 只用标准库。
  - CLI 和 `mcp` 都基于这个包，仓库里只有一个 Go 客户端。
  - 覆盖范围等于 CLI 能做的全部。
- **Python**：
  - 放在 `sdk/python/`，用 httpx 手写，只提供同步接口。
  - Python ≥ 3.10，唯一依赖是 httpx，模型用 `dataclasses`。
  - 错误类型 `OrreryError(status, code, detail)`。
  - 覆盖范围：Sandbox 生命周期（含 `wait_for`）、Exec（create、wait、按 `after` 跟随输出、cancel）、文件（§5 全部，包括 tar 上传和下载）、Secret、Service/Endpoint/Binding（§3，Service 是连接依赖的推荐入口）。
  - 不覆盖卷上传、端口转发和 PTY。
- **发布**：
  - 不发布到 PyPI，用 `pip install "git+…#subdirectory=sdk/python"` 安装。
  - 版本号与仓库 tag 锁步，不维护兼容矩阵。
  - 不提交生成的 `openapi.json`。
