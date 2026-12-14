# 数字默认值

规格里每个数字都以本表为准。「谁能改」一列：**常量**写死在代码里，改了就要发版；**部署**指 Control Plane 的部署配置；**Node** 指 Node Agent 的配置；**请求**指单次 API 请求的字段。等到真有人需要改某个常量时，再把它升级成开关。purge 类的配置项里，`0` 都表示不删。

## Node 与 Control Plane

| 名称 | 默认值 | 谁能改 | 说明 |
|---|---|---|---|
| 心跳间隔 | 15 秒 | 常量 | 与 Coder 一致 |
| 判定 Unreachable | 30 秒 | 常量 | 心跳间隔的 2 倍 |
| Enrollment Packet 有效期 | 1 小时 | 部署 | 对应 GitHub runner 注册令牌的有效期；Coder 和 Daytona 只有长期 key，相当于我们的 Node Token |
| purge 周期 | 10 分钟 | 常量 | — |
| 磁盘水位 | 剩余低于 10% | Node | 低于水位就不接新分配，开始按 LRU 淘汰卷的块缓存、已等于 head 的停止 Sandbox 缓存差异、Agent 的 containerd namespace 里未被本 Node 上任何 Sandbox（含 stopped）引用的镜像和 BuildKit 缓存（`runtime.md` §11、§16）；对应 kubelet 的 `nodefs.available<10%` |
| 宿主预留 | 1 CPU + 2 GiB | Node | 从总量里扣掉，不参与分配 |
| 每 GPU 份额 | 可分配量 × 3/4 ÷ 卡数 | Node | CPU 和内存各算一份；剩下的 1/4 给无 GPU 的 Sandbox |
| containerd socket | `/run/orrery/containerd/containerd.sock` | Node | `--containerd`，Agent 私有的 containerd（`runtime.md` §9）；改它只用于开发和测试 |
| BuildKit 端点 | `unix:///run/orrery/buildkit/buildkitd.sock` | Node | `--buildkit`，捆绑的 buildkitd（`runtime.md` §12）；`--buildkit=` 关掉 Template 构建 |
| Sandbox 子网 | `10.213.0.0/24` | Node | `--sandbox-subnet`，containerd Node 的 CNI 地址池（`runtime.md` §13）。多台 Node 必须各用一段、互不重叠，例如都从 `10.213.0.0/16` 里各取一个 `/24`；默认值只适合单 Node。重叠的两台 Node 不会互为 Mesh peer |
| 平台 DNS 网关 | `--sandbox-subnet` 的第一个地址 | Node | 网桥 `orrery0` 的网关，也是 Sandbox `/etc/resolv.conf` 的第一个 nameserver；Agent 在它的 UDP/TCP 53 上跑平台 DNS resolver（`runtime.md` §13）。默认子网 `10.213.0.0/24` 时为 `10.213.0.1` |
| DNS TTL | 5 秒 | 常量 | Service 的 ready endpoint A 记录（`api.md` §3） |
| Mesh 端点 | 不设 | Node | `--mesh-endpoint host:port`，其他 Node 能直接访问到的 WireGuard UDP 地址；不设表示这台 Node 只主动发起（`runtime.md` §15） |
| Mesh 监听端口 | `51820` | Node | `--mesh-port`；设了 `--mesh-endpoint` 时它就是要对其他 Node 开放的 UDP 端口 |
| Mesh keepalive | 25 秒 | 常量 | 对每个带端点的 peer 发送，维持 NAT 映射 |
| Mesh 上报间隔 | 30 秒 | 常量 | `MeshReport` |
| Mesh 通路判定 | 最近一次握手在 180 秒内 | 常量 | WireGuard 每 120 秒重新握手，再留一个上报间隔的余量 |

## 调度与生命周期

| 名称 | 默认值 | 谁能改 | 说明 |
|---|---|---|---|
| 准入期限 | 1 小时 | 部署 | 到期后以 `failed/admission_timeout` 结束 |
| Idle Stop | 900 秒 | 部署给默认值，请求可覆盖 | `idle_stop`，`0` 表示关闭；与 Daytona 一致 |
| 卷 manifest 读取重试 | 5 次，间隔 1、2、4、8、16 秒 | 常量 | 用尽后 Sandbox 以 `failed/volume_fetch_failed` 结束 |
| Generation 提交重试 | 间隔从 1 秒起翻倍，封顶 5 分钟，直到成功 | 常量 | 第 3 次失败起挂上 `commit_stalled`；Sandbox 停在 `stopping` |
| 卷的提交间隔 | 60 秒 | 常量 | 有未提交的写入才提交；Sandbox 停止时和 `POST …/commit` 时另提交一次 |
| Sandbox 文件系统运行中提交间隔 | 5 分钟 | 常量 | stat 表没有变化就跳过，不冻结；有变化时一次冻结最多约 1 秒（30k 个文件），平时几十毫秒（`runtime.md` §16，`docs/research/running-commit-freeze-spike.md`） |
| 无 reflink 时冻结下复制上限 | 1 GiB | 常量 | 8 路并行复制时约 0.15 秒（页缓存命中）；超过时定期提交跳过这一轮，应请求的提交不受限（`runtime.md` §16，`docs/research/running-commit-freeze-spike.md`） |
| 卷提交并行处理的文件数 | 每个卷 CPU 数，最多 8；一个 Node 上所有卷的 seal 共用一个 CPU 上限 | 常量 | 切块和算 SHA-256 吃 CPU；单个 seal 封顶 8，多个卷同时提交时也共用这一个上限，不占满 Node 上 Sandbox 的 CPU（`runtime.md` §17） |
| 每个 Sandbox 挂载的卷 | 最多 16 个 | 常量 | 创建时超出返回 `400` |
| MeshPeers / SandboxLinks 重新应用 | 间隔从 1 秒起翻倍，封顶 30 秒，直到成功 | 常量 | Agent 应用一份失败时重试最新一份；新的一份到达或控制流断开即停 |
| 构建资源上限 | 4 CPU + 8 GiB | 部署 | 构建不计入 User Quota |
| 构建超时 | 1 小时 | 部署 | 超时以 `failed/timed_out` 结束 |

## Exec

| 名称 | 默认值 | 谁能改 | 说明 |
|---|---|---|---|
| Exec `timeout` | 无（不限时） | 请求 | |
| 取消与超时的 grace | 10 秒 | 常量 | 先 SIGTERM，过了 grace 再 SIGKILL；与 `docker stop` 一致 |
| Supervisor 等待 `spec` 的超时 | 30 秒 | 常量 | 超时就以 `start_failed` 结束 |
| Execution Log 上限 | 16 MiB | 部署 | 按 `output` 文件的字节数算，帧头也计入。只由 Supervisor 执行（`spec.log_cap`），所以 Node 上的 Spool 和 PG 里的日志是同一个上限 |
| PTY 空闲回收 | 300 秒 | 部署 | 与 Coder 一致 |
| PTY 环形缓冲 | 64 KiB | 常量 | 与 Coder 一致 |

## 保留与对象存储

| 名称 | 默认值 | 谁能改 | 说明 |
|---|---|---|---|
| Execution Log 保留期 | 30 天 | 部署 | 从 Exec 进入终态起算 |
| Audit Record 保留期 | 0（永久） | 部署 | 与 Coder 一致 |
| CAS 对象与未完成上传的 GC 宽限 | 24 小时 | 部署 | 必须长于预签名 URL 的有效期 |
| 预签名 URL 有效期 | 1 小时 | 常量 | 上传和 Node 拉取都用它 |
| 单文件上传上限 | 1 TiB | 常量 | 1 TiB 是 262,144 块，条目约 17 MB，在 manifest 大小限制以内 |
| 块大小 | 4 MiB | 常量 | 不超过它的文件整个是一个对象 |
| 卷顺序读预取 | 4 块 | 常量 | 单流冷读预取 1 块只有 228 MiB/s，预取 4 块是 585 MiB/s（`docs/research/resource-lazy-read-spike.md`） |
| Node 并发对象下载 | 200 | 常量 | 与 JuiceFS `--max-downloads` 一致 |
| Node 并发对象上传 | 20 | 常量 | 整台 Node 共用一个上限，发布、Sandbox 和卷的提交共享；周期性提交（卷和 Sandbox 文件系统）最多用其中一半，其余留给停止和显式提交；与 JuiceFS `--max-uploads` 一致 |
| 单次对象 GET 超时 / 重试 | 60 秒 / 10 次 | 常量 | 与 JuiceFS `--get-timeout`、`--io-retries` 一致；用尽后读取返回 `EIO` |
| 每次 `Presign` 的对象数 | 最多 1,000 | 常量 | 响应留在 gRPC 默认的 4 MiB 以内（一个 URL 约 443 字节） |
| manifest 条目上限 | 1,000,000 | 常量 | — |
| upload 会话有效期 | 24 小时 | 常量 | 期内带同一份 manifest 重复提交即续传 |

## API 与 Gateway

| 名称 | 默认值 | 谁能改 | 说明 |
|---|---|---|---|
| `wait_for` 最长挂起 | 60 秒 | 常量 | |
| 分页 | 默认 50，上限 200 | 常量 | |
| Idempotency Key 保留期 | 24 小时 | 常量 | |
| import 解析 tag 期限 | 20 秒 | 常量 | 源 registry 不响应时返回 `unavailable`；短于 CLI 的 30 秒请求超时 |
| Gateway 端口票据有效期 | 60 秒 | 常量 | — |
| 每个 User 的 Secret | 最多 50 个，每个最大 24 KiB | 常量 | — |
| 每个 owner 的 Service | 最多 32 个 | 常量 | 创建时超出返回 `429 quota_exceeded`（`api.md` §3） |
| 每个 Service 的端口 | 最多 16 项 | 常量 | 每项在 consumer 和 endpoint 两边各渲染成 Access Edge 的端口匹配 |
| 每个 Service 的 endpoint | 最多 16 个 | 常量 | 超出返回 `400 invalid_request` |
| 每个 Sandbox 的 Binding | 最多 16 个 | 常量 | 超出返回 `400 invalid_request` |
| `egress.allow` 项数 | 最多 64 项 | 常量 | 创建请求里的 allowlist；每一项在 Node 上渲染成 nftables 规则（`api.md` §3） |

## 身份

| 名称 | 默认值 | 谁能改 | 说明 |
|---|---|---|---|
| Session 闲置期限 | 24 小时 | 常量 | 每次使用顺延；与 Coder 浏览器 session 一致 |
| CLI 登录有效期 | 10 分钟 | 常量 | 与 GitHub device flow 的 15 分钟同量级 |
| CLI 登录轮询间隔 | 5 秒 | 常量 | RFC 8628 的默认值 |
| 未过期 CLI 登录上限 | 1000 | 常量 | 全部署合计；匿名接口的防刷上限，超过时 `POST /cli-logins` 返回 `429` |
| 新 User 的默认 Quota | `{gpus: 0, sandboxes: 0}`；`install.sh` 写入 `{gpus: 1, sandboxes: 5}` | 部署 | Polaris 首次登录建号和 `user-token` 建 Machine User 时都用它 |

## 部署配置

Control Plane 的应用配置只有一个文件：`ORRERY_CONFIG_FILE` 指向的 YAML。安装脚本写入 `/etc/orrery/config/config.yaml`，容器内为 `/config/config.yaml`；文件 `0600`、属主为 server 运行用户，以目录只读挂载。未设置 `ORRERY_CONFIG_FILE` 时，server 读取现有的环境变量，供测试与 CI 使用；那不是部署契约。

键名去掉 `ORRERY_` 前缀、使用 snake_case，按功能分组。标量键可以被「覆盖变量」列的环境变量覆盖；列表和映射只从文件读取。被覆盖的键在启动时逐行打印。未知键、非法值、`database.url` 与结构化字段同时出现，都会让启动失败。不做环境变量插值，没有热加载。

### `access`

| 键 | 默认 | 覆盖变量 | 说明 |
|---|---|---|---|
| `url` | 空 | `ORRERY_ACCESS_URL` | 外部可达的 `api` 地址，对应 Coder 的 `CODER_ACCESS_URL`。OAuth `redirect_uri` 和沙箱内的 `ORRERY_URL` 都由它拼出。沙箱内的 CLI 只信任镜像自带的 CA，部署指南要写明：用私有 CA 时，镜像里得装上它 |
| `apps_domain` | 空 | `ORRERY_APPS_DOMAIN` | 端口转发的泛域名，子域名为 `<port>--<sandbox_id>.<apps_domain>`（`api.md` §6）；空时浏览器 Gateway 关闭，CLI 隧道仍可用 |
| `ticket_key` | 空 | `ORRERY_PORT_TICKET_KEY` | 端口转发票据与 Gateway cookie 的 HMAC-SHA256 密钥；空时每个进程随机生成，重启后已签发的票据和 cookie 失效 |

### `database`

| 键 | 默认 | 覆盖变量 | 说明 |
|---|---|---|---|
| `url` | 空 | `ORRERY_DATABASE_URL` | 完整 DSN，与下面的结构化字段互斥；接外部 PostgreSQL（TLS、额外参数）时用它 |
| `host` | 空 | `ORRERY_DATABASE_HOST` | 内置 PostgreSQL 为 `postgres`；`url` 为空时必填 |
| `port` | `5432` | `ORRERY_DATABASE_PORT` | |
| `user` | 空 | `ORRERY_DATABASE_USER` | `url` 为空时必填 |
| `password` | 空 | `ORRERY_DATABASE_PASSWORD` | `url` 为空时必填 |
| `name` | 空 | `ORRERY_DATABASE_NAME` | `url` 为空时必填 |

### 生命周期、配额、日志与构建

| 键 | 默认 | 覆盖变量 | 说明 |
|---|---|---|---|
| `enrollment_packet_ttl` | `1h` | `ORRERY_ENROLLMENT_PACKET_TTL` | Enrollment Packet 有效期 |
| `quotas.default_gpu` | `0` | `ORRERY_DEFAULT_GPU_QUOTA` | 新 User 的默认 GPU Quota |
| `sandbox.disk` | `0` | `ORRERY_SANDBOX_DISK` | Sandbox 创建时默认本地磁盘硬上限，非负整数字节；0 不限。有限时也作为普通请求上限，显式 0 或更大的请求拒绝；不改写旧 Sandbox |
| `quotas.default_sandbox` | `0` | `ORRERY_DEFAULT_SANDBOX_QUOTA` | 新 User 的默认 Sandbox Quota |
| `lifecycle.pty_idle_seconds` | `300` | `ORRERY_PTY_IDLE_SECONDS` | PTY 空闲回收，秒 |
| `lifecycle.idle_stop_seconds` | `900` | `ORRERY_IDLE_STOP_SECONDS` | Idle Stop，秒，`0` 表示关闭 |
| `lifecycle.admission_timeout` | `1h` | `ORRERY_ADMISSION_TIMEOUT` | 准入期限 |
| `builds.cpu` | `4` | `ORRERY_BUILD_CPU` | 构建 CPU 上限 |
| `builds.memory` | `8589934592`（8 GiB，字节） | `ORRERY_BUILD_MEMORY` | 构建内存上限 |
| `builds.timeout` | `1h` | `ORRERY_BUILD_TIMEOUT` | 构建超时 |
| `logs.exec_cap` | `16777216`（16 MiB，字节） | `ORRERY_EXEC_LOG_CAP` | Execution Log 上限 |
| `logs.exec_retention` | `720h` | `ORRERY_EXEC_LOG_RETENTION` | Execution Log 保留期，`0` 表示永久 |
| `logs.audit_retention` | `0` | `ORRERY_AUDIT_RETENTION` | Audit Record 保留期，`0` 表示永久 |
| `logs.cas_grace` | `24h` | `ORRERY_CAS_GRACE` | CAS 对象与未完成上传的 GC 宽限 |

带 `_seconds` 的键是整数秒；其余时长使用 Go duration 语法（`1h`、`720h`）。字节数以整数表示。

### `egress`

Egress Rules。两个列表，只从文件读取，没有覆盖变量：

| 键 | 默认 | 说明 |
|---|---|---|
| `allow` | `[]` | 一定放行的目的地，优先于 `deny`，对任何 Egress Mode 的 Sandbox 都生效 |
| `deny` | `[]` | 一定丢弃的目的地；Egress Mode 无法越过它 |

每一项是 `CIDR[:port]`：IPv4 CIDR（单个地址等于 `/32`），可带端口 1–65535；带端口时只匹配该端口的 TCP 和 UDP。启动时只校验语法，不要求任何条目，非法项让启动失败。Control Plane 经 `HelloAck` 下发给每个 Node（`node-protocol.md`），只作用于此后创建或 start 的 Sandbox。Local Node 不受 Egress Rules 约束。

> **空的 Egress Rules 等于完全放开。** 不写 `egress`，或两个列表都为空时，Sandbox 能到达 Node 能到达的一切：云 metadata、PostgreSQL、对象存储、registry、Node 所在内网，以及其他 Sandbox。平台只加两类隐含条目：编译后的 Service Access Edge，以及到网桥网关的 UDP/TCP 53（`runtime.md` §13）；除此之外不加条目，`api` 和外部 DNS 能否访问仍完全由这里决定。部署时应当从下面的推荐配置开始。

**推荐配置**。`deny` 照抄即可；`allow` 是示例，按部署填写：

```yaml
egress:
  allow:
    # 填 Sandbox 的 resolv.conf 里的宿主 upstream nameserver（runtime.md §2）。
    # 平台网关的 53 由平台隐式放行，不需要列在这里；它在私有网段里时不放行，
    # Sandbox 就解析不了外部域名。
    # - 10.0.0.2/32:53
  deny:
    - 169.254.169.254/32   # 云 metadata
    - 10.213.0.0/16        # Sandbox 子网（与各 Node 的 --sandbox-subnet 一致），Sandbox 之间互不可达；Service Access Edge 不受它约束，网关 53 隐式放行
    - 10.0.0.0/8           # RFC 1918 私有网段：PostgreSQL、对象存储、registry 和 Node 所在内网
    - 172.16.0.0/12
    - 192.168.0.0/16
```

- Control Plane 或 Node 用公网地址时，把这些地址也加进 `deny`，再按需 `allow` `api`。
- 改了 Sandbox 子网，同步改这里的条目。

### `encryption_keys`

列表，每项 `{id, key}`；`key` 是 base64 编码的 32 字节。第一项用于加密，所有项都可用于解密。AES-256-GCM，AAD 为 owner 的 user id（`schema.md`）。空列表时 Secret 相关功能返回明确错误。不提供 rewrap 命令。

### `oidc`

| 键 | 默认 | 覆盖变量 | 说明 |
|---|---|---|---|
| `issuer_url` | 无 | `ORRERY_OIDC_ISSUER_URL` | 必填；Polaris 的 issuer |
| `client_id` | 无 | `ORRERY_OIDC_CLIENT_ID` | 必填；Orrery Web Application 的 client id |
| `client_secret` | 无 | `ORRERY_OIDC_CLIENT_SECRET` | 必填；直接写在文件里 |
| `audience` | 无 | `ORRERY_OIDC_AUDIENCE` | 必填；Orrery API 在 Polaris 里的标识，如 `api://orrery`，即登录拿到的 access token 的 `aud` |
| `webhook_secret` | 无 | `ORRERY_OIDC_WEBHOOK_SECRET` | 必填；Polaris 里 Orrery Application 的 Webhook secret，校验 `POST /polaris/webhook` |

`email_domains` 和 `allow_signups` 已移除，写了就拒绝启动：谁能用 Orrery 改在 Polaris 里给 Orrery Application 打开 require Role。环境变量模式下对应 `ORRERY_OIDC_ISSUER_URL`、`ORRERY_OIDC_CLIENT_ID`、`ORRERY_OIDC_CLIENT_SECRET_FILE`、`ORRERY_OIDC_AUDIENCE`、`ORRERY_OIDC_WEBHOOK_SECRET`，同样必填。

### `s3`

| 键 | 默认 | 覆盖变量 | 说明 |
|---|---|---|---|
| `endpoint` | `http://rustfs:9000` | `ORRERY_S3_ENDPOINT` | Control Plane 容器可达的内部地址；空表示对象存储关闭 |
| `public_endpoint` | 同 `endpoint` | `ORRERY_S3_PUBLIC_ENDPOINT` | 预签名 URL 的基址（Node 可达） |
| `bucket` | `orrery` | `ORRERY_S3_BUCKET` | 只用一个 bucket |
| `region` | `us-east-1` | `ORRERY_S3_REGION` | |
| `access_key` | `orrery` | `ORRERY_S3_ACCESS_KEY` | |
| `secret_key` | 空 | `ORRERY_S3_SECRET_KEY` | 启用对象存储时必填 |

### `registry`

| 键 | 默认 | 覆盖变量 | 说明 |
|---|---|---|---|
| `addr` | 空 | `ORRERY_REGISTRY_ADDR` | Node 拉取镜像的地址；空时平台 registry 相关功能失败 |
| `push_addr` | 同 `addr` | `ORRERY_REGISTRY_PUSH_ADDR` | Control Plane 推送的地址；容器网络与主机视角不同时覆盖 |
| `username` | 空 | `ORRERY_REGISTRY_USERNAME` | 与 password 一起拼出 auth JSON |
| `password` | 空 | `ORRERY_REGISTRY_PASSWORD` | 与 username 一起拼出 auth JSON |

### `platform_templates`

列表，每项 `{name, ref, description?, default, default_gpu}`。`ref` 形如 `…@sha256:…`，`name` 是 registry 里的 `platform/<name>`。`description` 可选，简述镜像内容；不写时为空串。Control Plane 每次启动按配置同步平台 Template：导入还没导入的条目，并把配置中的 `description` 写入已有行（即使 digest 未变也更新）；导入失败不影响启动，只让用到它的 Sandbox 创建失败。平台 Template 所有 User 可读，API 不能增删。`default: true` 最多一项，多于一项启动失败；它是不带 `template` 的 `runtime: container` 创建请求的默认值；没有默认项时该请求返回错误，`runtime: local` 不用 Template。`default_gpu: true` 同样最多一项，多于一项启动失败；`gpu.count > 0` 且不带 `template` 的创建请求用它，没有这一项时退回 `default`。是否默认只看这两个标志。空列表表示没有平台 Template。

`install.sh server` 首次安装写两项，都按 digest 固定到该版本发布的 Orrery 沙箱镜像（`deploy/sandbox/Dockerfile`），并各带一段简述镜像内容的 `description`：`ubuntu-24.04`（`ghcr.io/zibyn/orrery-sandbox`，Ubuntu 24.04 加 bash、git、openssh-client、curl、jq、ripgrep、build-essential、python3、uv、nodejs 等工具，`default: true`）和 `cuda-12.8-ubuntu-24.04`（`ghcr.io/zibyn/orrery-sandbox-cuda`，同样的工具层，基于 `nvidia/cuda:12.8.1-runtime-ubuntu24.04`，仅 amd64，`default_gpu: true`）。digest 在安装时向 ghcr 查询，查不到则安装失败。

**不出现在 `config.yaml` 的键**。`api_addr`、`node_addr`、`node_tls_cert`、`node_tls_key` 由代码默认值给出，只可用环境变量（`ORRERY_API_ADDR`、`ORRERY_NODE_ADDR`、`ORRERY_NODE_TLS_CERT`、`ORRERY_NODE_TLS_KEY`）覆盖。

**环境变量模式**。`ORRERY_CONFIG_FILE` 未设置时保留现有变量名，包括 `ORRERY_ENCRYPTION_KEYS_FILE`、`ORRERY_OIDC_CLIENT_SECRET_FILE`、`ORRERY_PLATFORM_TEMPLATES`、`ORRERY_DEFAULT_TEMPLATE`、`ORRERY_DEFAULT_GPU_TEMPLATE`，用于测试和 CI；此模式下平台 Template 的 `description` 为空串。`ORRERY_TEST_PURGE_INTERVAL` 和 Agent 读取的 `ORRERY_TEST_VOLUME_COMMIT_INTERVAL`、`ORRERY_TEST_SANDBOX_COMMIT_INTERVAL` 是测试钩子，不属于部署配置。

**对象存储布局**。只用一个 bucket：CAS 对象在 `cas/<owner_id>/sha256/<hex>`，manifest 在 `manifests/<owner_id>/<address>`，registry 的 s3 driver 用 `rootdirectory: /registry`。registry 里用户 Template 在 `templates/<template_id>`，平台 Template 在 `platform/<name>`，一律按 digest 引用，不打 tag。e2e 和参考部署用 RustFS 1.0.2；安装脚本用一个一次性容器建 bucket。
