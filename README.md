# Orrery

面向 agent 的远程开发与 GPU 执行平台。Control Plane 统一管理身份、Workspace、Sandbox、Exec 和资源；Node Agent 在受信任的主机上通过 containerd（runc 或 gVisor 的 runsc）或 Local Runtime 实际执行命令。

- **Workspace**：可变工作目录，永久绑定一个 Node，可以是持久的，也可以随 Sandbox 一起删除（临时 Workspace）。
- **Sandbox**：短期隔离执行实例，挂载一个 Workspace 和若干只读 Resource，按 CPU、内存、GPU 分配。
- **Exec**：持久执行意图。输出按序落盘，Node Agent 重启后可重新接上；另有可重连的 PTY。
- **Template**：可复用的软件环境定义，支持按 digest 导入和 BuildKit 构建。
- **Resource**：内容寻址的稳定产物，由 Workspace `publish` 或 CLI 上传产生。
- **多用户与凭据**：API Token、Session、OIDC、User Quota、Secret 和审计记录。

完整术语以 [`GLOSSARY.md`](GLOSSARY.md) 为准；架构决策见 [`docs/spec/`](docs/spec/)。

## 架构

```
                 ┌──────────────── Control Plane ────────────────┐
  Web / CLI /    │  api：REST + Gateway + Web console            │
  SDK / MCP ───▶ │  node：Node Agent 流 + Enrollment Packet      │
                 │  PostgreSQL · 对象存储 · registry · nginx     │
                 └───────────────────┬───────────────────────────┘
                                     │ Node Agent 出站连接
                          ┌──────────▼──────────┐
                          │      Node Agent     │
                          │ containerd /        │
                          │ Local Runtime       │
                          └─────────────────────┘
```

- **Control Plane**（`orrery-server`）：身份、调度、生命周期、配额、审计，以及 API、Gateway 和 Web 控制台。它只决策和执行状态，不直接进入 Sandbox。
- **Node Agent**（`orrery-agent`）：在 Node 上落地 Sandbox、Exec、文件、端口转发和构建；用 Enrollment Packet 注册后长期出站连接。
- **Gateway**：文件、Exec 输出、PTY 和端口隧道都走已授权的 Data Plane，不暴露 Sandbox 的网络地址。
- 部署只有**一个公开端口**：nginx 终止 TLS，按路径分流到 registry（`/v2/`）、Node gRPC（`/orrery.node.v1.Node/`）和其余 API/控制台。

## 部署

部署是 pull 式的：服务器从 release tag 取 `deploy/install.sh` 执行，GitHub 不持有服务器凭据。详见 [`docs/deploy.md`](docs/deploy.md)（前置条件、TLS、Node 注册、升级与回滚），所有配置项见 [`docs/spec/defaults.md`](docs/spec/defaults.md)。

首次安装后还需要：配置平台 Template、在 Polaris 里配好 Orrery（见 `docs/deploy.md`），用 `orrery-server user-token` 给第一个 admin 签 token、签发 Enrollment Packet 注册 Node。Node 只需要 root、systemd 和 cgroup v2：containerd、runc、buildkitd 和 runsc 都在 node 包里，见 [`docs/deploy.md`](docs/deploy.md)。

## 客户端

### Web 控制台

与 API 同源，由 `orrery-server` 在 `/` 下提供；Sandbox 创建、终端、文件浏览、Template、用户与节点管理都在这里。控制台支持中文和英文，可在侧栏、移动端顶栏或登录页切换；偏好存在浏览器本地（`PARAGLIDE_LOCALE`），不进入 URL。

### CLI

`orrery` 只调用公开 REST API 和 Gateway。凭据解析顺序：`--token` > `ORRERY_SANDBOX_TOKEN` > 配置文件（`--config`、`ORRERY_SANDBOX_CONFIG` 或 `$XDG_CONFIG_HOME/orrery/config.json`）；API 地址同理用 `--api-url` / `ORRERY_SANDBOX_API_URL`。

Sandbox 的创建走控制台、REST API、SDK 或 MCP；CLI 负责创建之后的操作：

```sh
orrery login                           # 打印授权链接，在任意浏览器里经 Polaris 登录后授权
orrery exec run <sandbox-id> -- uname -a
orrery shell <sandbox-id> -- /bin/bash
orrery files ls <sandbox-id> src
orrery files cp ./config.toml <sandbox-id>:src/config.toml
orrery files cp <sandbox-id>:out/report.txt .
orrery port-forward <sandbox-id> 8080:3000
orrery service create --ports 5432 postgres
orrery service endpoint add <service-id> <sandbox-id>
orrery service endpoint ready <service-id> <sandbox-id>
orrery sandbox bind <sandbox-id> <service-id>
```

Sandbox Service 是连接依赖服务的推荐入口：应用先运行，之后再创建 Service、加入 ready Endpoint，消费者用 `sandbox bind` 授权并按服务名连接；解绑、移除 endpoint 或删除 Service 会按 (source, target) flush conntrack，已建立的连接也立即断开。授权由 Service Binding 编译出的内部 Access Edge 执行，没有用户面的 raw Link。

`orrery` 还覆盖 Template 导入/构建、Resource 上传/发布、Secret、token、用户和节点管理；`orrery` 无参数时打印全部命令。

### REST API

```sh
curl -fsS -X POST https://cp.example.com/api/v1/sandboxes \
  -H "Authorization: Bearer $ORRERY_SANDBOX_TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"name":"demo","cpu":1,"memory":1073741824,"disk":1073741824}'
```

`disk` 是单 Sandbox 的本地磁盘硬上限（字节，创建后不变）：省略取部署默认；部署默认不限时 `0` 表示不限；有限值只在能强制执行 XFS project quota 的节点上启动。运行中的 Sandbox 可用 `GET /api/v1/sandboxes/{id}/usage` 读取当前实例的 CPU、内存、GPU 与磁盘用量；未知值返回 `null` 并列在 `unavailable`，不会当成 0。失败响应里的 `stage`/`reason` 是可安全展示的白名单诊断。

约定、资源路径、错误码和 Gateway 语义见 [`docs/spec/api.md`](docs/spec/api.md)。`orrery-server openapi` 输出由代码生成的 OpenAPI 文档。

### MCP Tool API

`orrery mcp` 通过 stdio 提供 MCP 工具（工具清单与语义见 `docs/spec/api.md` §7）。凭据解析与其它子命令一致。诊断信息写 stderr，stdout 只有协议帧。

Claude Code：

```sh
claude mcp add orrery -- orrery mcp
```

通用 JSON 配置（Claude Desktop 等）：

```json
{
  "mcpServers": {
    "orrery": {
      "command": "orrery",
      "args": ["mcp"],
      "env": {
        "ORRERY_SANDBOX_API_URL": "https://orrery.example",
        "ORRERY_SANDBOX_TOKEN": "orr_<id>_<secret>"
      }
    }
  }
}
```

典型流程：`sandbox_create`（可用 `disk` 声明上限）→ `exec_run` → `exec_output`（长命令超时后重新接上）→ `sandbox_usage`（当前实例的实际用量）→ `sandbox_delete`。`sandbox_get`、`exec_run` 的 `stage`/`reason` 是白名单失败原因，可直接据此调整命令、工作目录或磁盘上限。

### SDK

Python SDK 见 [`sdk/python`](sdk/python/README.md)，用 `pip install "git+https://github.com/zibyn/orrery#subdirectory=sdk/python"` 安装。

Go SDK 在 [`client`](client) 包，CLI 和 MCP 都构建在它之上。两个 SDK 的创建请求都接受 `disk`（Go 用 `Disk *int64` 区分省略与 `0`），并分别提供 `GetSandboxUsage` / `get_sandbox_usage`；Sandbox 与 Exec 结果暴露 `stage`/`reason`。Service/Endpoint/Binding 也都有对应方法（Go `CreateService`、`AddServiceEndpoint`、`SetServiceEndpointReady`、`CreateSandboxBinding` 等；Python `create_service`、`add_service_endpoint`、`set_service_endpoint_ready`、`create_sandbox_binding` 等）。这是连接依赖的推荐入口。

## 开发

需要 Go 1.26+；Web 控制台需要 pnpm。

```sh
make build     # go build ./...
make test      # go test ./...
make vet

make web       # 构建 Web 控制台
make console   # 构建并嵌入控制台后再编译
make e2e       # 起 PostgreSQL + Control Plane，跑黑盒 e2e，再清理
make e2e-console  # 同一部署上跑 Playwright
```

`make e2e` 需要 Docker（Control Plane 的 compose 栈）和用到的镜像；测试里的 Agent 是 containerd Node，所以要以 root 运行，并像生产 Node 一样跑着 Agent 私有的 `orrery-containerd` 和 `orrery-buildkitd`，PATH 上有 `ctr` 和 `buildctl`，构建场景另需 `ORRERY_E2E_BUILDKIT=unix:///run/orrery/buildkit/buildkitd.sock`（CI 的做法见 `scripts/ci-e2e-node.sh`，它用 install.sh 的配置和 unit 起这两个服务，不动宿主的 containerd）。它自带 compose 项目，不会碰现有部署。修改 proto 后 `make proto`，修改 SQL 后 `make sqlc`。

仓库布局：

| 路径 | 内容 |
|---|---|
| `cmd/` | `orrery`（CLI）、`orrery-server`、`orrery-agent` |
| `internal/` | Control Plane、Node Agent、API、调度、Exec、CLI、MCP |
| `client/` | Go SDK |
| `sdk/python/` | Python SDK |
| `web/` | Web 控制台（React + Vite + Paraglide） |
| `proto/` | Node Agent gRPC 协议 |
| `deploy/` | compose、安装脚本、release 配置 |
| `e2e/` | 黑盒场景测试 |
| `docs/` | 规格、调研与部署指南 |

## 文档

- [`GLOSSARY.md`](GLOSSARY.md)：领域词汇，代码和文档都以此为准。
- [`docs/spec/`](docs/spec/)：`api.md`（REST 语义权威）、`schema.md`、`runtime.md`、`node-protocol.md`、`defaults.md`。
- [`docs/research/`](docs/research/)：与 Coder、Daytona 等厂商的一手资料对比。
- [`docs/deploy.md`](docs/deploy.md)：部署、TLS、升级与回滚。
- [`AGENTS.md`](AGENTS.md)、[`docs/agents/`](docs/agents/)：agent 协作约定。

`GLOSSARY.md` 和 `docs/spec/` 是锁定的规格：规格是事实来源，代码跟随规格。规格本身有问题时先开 issue，再改文档，最后改代码。
