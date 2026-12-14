# Sandbox Service 网关 DNS spike：runsc 可达性、SERVFAIL 回退与 NXDOMAIN

日期 **2026-12-14**（ticket 04，spec #328 的 sub-issue）。本文回答四个问题：

1. Agent 在网桥网关 `:53` 上跑平台 resolver，在 runc 和 runsc 下能否稳定回答 owner zone 的 Service A 记录；
2. `search <ownerzone>` 在前、网关 nameserver 在前、宿主 upstream 在后的 `resolv.conf`，能否让 `getent hosts postgres` 解析到平台答案；
3. 平台对 zone 外名字返回 SERVFAIL 后，glibc、musl、Go 是否都会继续用宿主 upstream 解析外部名字；NXDOMAIN 是否不会回退；
4. 绑定网关 53 的权限、端口冲突、Agent 重启与配置更新的行为。

实验代码全部在仓库外（宿主 `/root/service-dns-spike`），没有改 `internal/`，也没有动宿主上其它团队的 Agent 容器、`orrery0` 网桥、`orrery`/`orrery_mesh`/`orrery_nat` nft 表。实验结束后临时容器、netns、网桥、nft 表和目录均已清理。

## 环境与方法

- 宿主 `xzai-a800-8-4`（hostname `d1n41a27g03`）：Ubuntu 22.04，内核 5.15.0-119，128 CPU；glibc 2.35，runc 1.4.3，runsc `release-20261026.0`（与 CI 的 `GVISOR_VERSION` 一致）。
- systemd-resolved 只监听 `127.0.0.53:53`（UDP/TCP）；宿主 upstream 是 `223.5.5.5`、`223.6.6.6`、`114.114.114.114`（`/run/systemd/resolve/resolv.conf`）。由于共享宿主上 Docker 把 `ip filter` 的 `FORWARD` 设成 `policy drop`，实验额外只为自己的网桥加了两条 accept，并在结束时删除；这不是 Agent 的规则，生产 Node 不跑 Docker。
- 私有拓扑：
  - 网桥 `br-dnsspike0`，网关 `10.213.99.1/24`；平台 resolver 绑定 `<gateway>:53`。
  - 第二个宿主地址 `10.213.99.2/32` 上跑 mock resolver，用于 NXDOMAIN 回退对照。
  - runc/runsc Sandbox：netns `/run/netns/spikedns0`，veth `veth-spike0` ↔ `eth0`，地址 `10.213.99.100/24`，默认路由 `10.213.99.1`；第二个 netns `spikedns2` 地址 `.101`，用于跨 owner zone 检查。
  - 容器 rootfs 是 `alpine:3.22` 导出，和 Agent 的 containerd overlay 形状不同，但 netns、veth、地址、默认路由与 `runtime.md` §13 一致；OCI spec 直接以 `create/start` 跑，`/etc/resolv.conf`、`/etc/hosts`、`/etc/hostname` 只读 bind mount，进程为 `sleep 3600`，stdout/stderr 重定向到文件（否则 runtime 进程持有 ssh 的 fd，ssh 不退出）。
  - runsc 参数与 `internal/agent/containerd.go` 的 `runscOptions` 相同：`--overlay2=none --file-access=shared --host-uds=create --network=sandbox`，root 单独放在 `/root/service-dns-spike/runsc-root`。
- 平台 resolver 是一个临时 Go 程序（UDP+TCP 53），语义按 spec：
  - zone `00112233445566778899aabbccddeeff.orrery` 只回答来源地址 `10.213.99.100`；`postgres` → A `10.213.99.42`，TTL 5；`noready` → NODATA（NOERROR，0 答案）；`missing` 或 zone 内其它名字 → NXDOMAIN。
  - 任何 zone 外名字 → SERVFAIL。来源地址与 zone 不匹配 → SERVFAIL（防跨 owner 枚举）。
  - mock resolver 对任何 A 查询返回 `192.0.2.99`，用来证明“第二个 nameserver 会被查到”。
- `resolv.conf` 按 Agent 将要写的样子（当前 `writeSandboxEtc` 还没有 search/gateway，05 实现）：

  ```
  search 00112233445566778899aabbccddeeff.orrery
  nameserver 10.213.99.1
  nameserver 223.5.5.5
  nameserver 223.6.6.6
  nameserver 114.114.114.114
  ```

- 沙箱内的 libc 是 musl（Alpine busybox `getent`）；glibc 用宿主的 `getent`，在 `ip netns exec spikedns0` + mount namespace 里换 `resolv.conf`，使源地址仍是 `10.213.99.100`；Go 用 `CGO_ENABLED=0` 的静态 `net.LookupHost` 程序（纯 Go resolver）。另有一个静态 `dnsq` 直接查指定 nameserver，打印 rcode/AA/TTL，用于 runsc 里没有 `dig`、且宿主 netns 已被 runsc 搬空的情况。

## 结果

### 1. 绑定网关 53、权限与冲突

```
$ ss -lntup | grep -E ':53\b'
udp UNCONN 0 0 10.213.99.1:53  0.0.0.0:* users:(("dnsserver",pid=...,fd=3))
udp UNCONN 0 0 127.0.0.53%lo:53 0.0.0.0:* users:(("systemd-resolve",pid=2289,fd=13))
tcp LISTEN 0 4096 10.213.99.1:53 0.0.0.0:* users:(("dnsserver",pid=...,fd=6))
tcp LISTEN 0 4096 127.0.0.53%lo:53 0.0.0.0:* users:(("systemd-resolve",pid=2289,fd=14))
```

- root 绑定网关 53 成功。`systemd-resolved` 只占 `127.0.0.53`，与网关地址不冲突。
- 再绑同一地址：`bind udp 10.213.99.1:53: bind: address already in use`。
- 绑 resolved 的 stub 地址：`bind udp 127.0.0.53:53: bind: address already in use`。
- 非 root 绑 53：`bind udp 127.0.0.1:53: bind: permission denied`（`net.ipv4.ip_unprivileged_port_start = 1024`）。Agent 以 root 运行，前提成立。
- root 绑高位端口正常；`:53` 监听进程只有一个能存在，Agent 重启期间端口短暂空缺（见 §7）。

### 2. runc：search 解析、显式 zone、宿主 upstream 回退

```
$ runc exec spike-runc cat /etc/resolv.conf
search 00112233445566778899aabbccddeeff.orrery
nameserver 10.213.99.1
nameserver 223.5.5.5
nameserver 223.6.6.6
nameserver 114.114.114.114

$ runc exec spike-runc getent hosts postgres
10.213.99.42  postgres.00112233445566778899aabbccddeeff.orrery  ...  postgres

$ runc exec spike-runc getent ahosts postgres
10.213.99.42    STREAM postgres.00112233445566778899aabbccddeeff.orrery
10.213.99.42    DGRAM  postgres.00112233445566778899aabbccddeeff.orrery

$ runc exec spike-runc /spike-golookup postgres
golookup postgres: [10.213.99.42] (0s)

$ runc exec spike-runc getent hosts postgres.00112233445566778899aabbccddeeff.orrery
10.213.99.42  postgres.00112233445566778899aabbccddeeff.orrery

$ runc exec spike-runc getent ahosts example.com
104.20.23.154   STREAM example.com
104.20.23.154   DGRAM  example.com
172.66.147.243  STREAM example.com
...（另有 IPv6）

$ runc exec spike-runc /spike-golookup example.com
golookup example.com: [172.66.147.243 104.20.23.154 2606:4700:10::ac42:93f3 2606:4700:10::6814:179a] (18ms)
```

平台日志确认外部名字先到网关、被 SERVFAIL 后才到 upstream：

```
19:49:01.521 postgres.<zone> qtype=1 -> A 10.213.99.42
19:49:01.537 example.com qtype=1 -> SERVFAIL
19:49:01.537 example.com qtype=28 -> SERVFAIL
```

直接查询平台（在 Sandbox netns 里用 `dig`，源地址 `.100`）：

```
$ dig @10.213.99.1 postgres.<zone> A
status: NOERROR, flags: qr aa rd ra
postgres.<zone>. 5 IN A 10.213.99.42

$ dig @10.213.99.1 noready.<zone> A
status: NOERROR, ANSWER: 0          # NODATA

$ dig @10.213.99.1 missing.<zone> A
status: NXDOMAIN

$ dig +tcp @10.213.99.1 postgres.<zone> A
status: NOERROR, ANSWER: 1          # TCP 53 可查
```

结论：runc 下网关 resolver、search、显式 zone、TTL 5、UDP/TCP 53 全部符合 spec；外部名字在 SERVFAIL 后由 musl 和 Go 继续用 upstream 解析。

### 3. 三种 resolver 的 SERVFAIL 回退

| resolver | 命令 | 结果 |
|---|---|---|
| musl（Alpine getent） | `getent ahosts example.com` | 解析出 4 个地址（A+AAAA） |
| Go（静态） | `/spike-golookup example.com` | `[172.66.147.243 104.20.23.154 ...] (18–21ms)` |
| glibc（宿主 getent，源 `.100`，bind `resolv.conf`） | `getent ahosts example.com` | 解析出 `104.20.23.154` 等，exit 0 |

三种 resolver 都会在收到 SERVFAIL 后换下一个 nameserver。glibc 和 Go 是顺序换；musl 会把查询同时发给多个 nameserver（见 §6 的竞态）。平台日志显示外部名字只收到 SERVFAIL，没有任何 zone 内答案被外部解析覆盖。

### 4. NODATA 与 NXDOMAIN

直接看 rcode（`dnsq`，runsc 内同样成立）：

```
postgres.<zone>  A     -> NOERROR aa=true answers=[A 10.213.99.42 ttl=5]
noready.<zone>   A     -> NOERROR aa=true answers=[]          # NODATA
missing.<zone>   A     -> NXDOMAIN aa=true answers=[]
postgres.<zone>  AAAA  -> NOERROR aa=true answers=[]          # AAAA 不存在，NODATA
```

libc 观察到的是：

| 名字 | musl getent | glibc getent | Go |
|---|---|---|---|
| `noready` | exit 2，无输出 | exit 2 | `no such host`（约 1.1s） |
| `missing` | exit 2，无输出 | exit 2 | `no such host`（约 1.1s） |

注：短名字会走 search。Go 的最终错误里出现的服务器是第二个 search 候选（裸 `missing.`）回退到 upstream 后的最后一个服务器，不是平台；平台对 zone 内 `noready` 的 NODATA 和 `missing` 的 NXDOMAIN 是分别产生的，可用 `dnsq`/`dig` 区分。

NXDOMAIN 是否回退，用“网关第一、mock 第二”的 `resolv.conf` 验证（mock 对任何 A 都返回 `192.0.2.99`）：

- **glibc**：`getent hosts missing.<zone>` → exit 2，mock 日志为空。NXDOMAIN 是最终结果，没有问第二个服务器。
- **Go**：`golookup missing.<zone>` → `no such host`，源服务器为网关，mock 日志为空。NXDOMAIN 同样是最终结果。
- **musl**：两个服务器都被查询。两边都立即响应时，平台的 NXDOMAIN 胜出，`getent` 返回 exit 2（mock 的 A 被忽略）；把平台响应人为延迟 200ms 后，mock 的 A 先到，`getent` 返回 `192.0.2.99`。也就是说 musl 的 NXDOMAIN 不是严格的“最终”语义，而是与其它 nameserver 竞速。

生产里第二个 nameserver 是宿主 upstream，它不认识 `<ownerzone>`，对 zone 内名字只会返回 NXDOMAIN，所以两种 libc 的最终结果都是“解析不到”：Service 删除后名字仍然 fail-closed。真正的风险是 §6 的慢 resolver 竞态，不是错误的外部答案。

### 5. runsc：netstack 差异与 53 可达性

runsc 启动前后，宿主侧 netns：

```
# start 前
eth0@if8270  UP  10.213.99.100/24 fe80::...
default via 10.213.99.1 dev eth0
10.213.99.0/24 dev eth0 proto kernel scope link src 10.213.99.100

# start 后
eth0@if8270  UP                  # 地址没有了
                                 # 路由也没有了
```

Sandbox 内（netstack）看到的是搬进去的配置：

```
$ runsc exec spike-runsc ip route
::1 dev lo scope link
fe80::/64 dev eth0 scope link
10.213.99.0/24 dev eth0 scope link
127.0.0.0/8 dev lo scope link
default via 10.213.99.1 dev eth0 scope link
```

`/proc/net/route` 同样有 `10.213.99.0/24` 和默认路由。这是 `runtime.md` §13 已记录的“runsc 把 netns 里的地址和路由搬进自己的网络栈，netns 不能复用”。由此有两个操作差异：

- runsc 启动后，宿主上再 `ip netns exec spikedns0 dig @10.213.99.1 ...` 会得到 `network unreachable`。网关 53 自检必须在 Sandbox 内发查询（探针容器），不能用宿主 netns 代查。
- 53 在 netstack 里可达，UDP 和 TCP 都通。用静态 `dnsq` 在 Sandbox 内查询：

```
$ runsc exec spike-runsc getent hosts postgres
10.213.99.42  postgres.00112233445566778899aabbccddeeff.orrery  ... postgres

$ runsc exec spike-runsc getent hosts postgres.<zone>
10.213.99.42  postgres.<zone>

$ runsc exec spike-runsc getent ahosts example.com
104.20.23.154  STREAM example.com ...      # SERVFAIL 后回退成功

$ runsc exec spike-runsc /spike-dnsq postgres.<zone>
dnsq udp 10.213.99.1:53 ... rcode=NOERROR aa=true answers=[A 10.213.99.42 ttl=5]

$ runsc exec spike-runsc /spike-dnsq noready.<zone>
... rcode=NOERROR aa=true answers=[]

$ runsc exec spike-runsc /spike-dnsq missing.<zone>
... rcode=NXDOMAIN aa=true answers=[]

$ runsc exec spike-runsc /spike-dnsq -tcp postgres.<zone>
dnsq tcp 10.213.99.1:53 ... rcode=NOERROR answers=[A 10.213.99.42 ttl=5]
```

runc 与 runsc 的 DNS 结果一致；差别只在网络栈位置和宿主 netns 的可观察性。宿主 veth 计数正常（多次查询后 RX 213 / TX 153 个包），说明 netstack 的 DNS 包是普通 veth 帧经过宿主 netfilter。

`/proc/net/nf_conntrack` 在这台内核上不存在（`CONFIG_NF_CONNTRACK_PROCFS` 未开；`nf_conntrack`、`nf_nat` 模块已加载，`conntrack` 工具也没装），所以没能用 proc 记录 runc/runsc 的 conntrack 差异。Agent 的 `flushConntrack` 走 netlink，不依赖这个文件；这一点留给 e2e 验证。

### 6. Egress Mode `none`：隐式放行网关 53

用与 `internal/agent/egress.go` 相同形状的 bridge-family 规则（每 Sandbox 一条链，prelude、网关 53 放行、最后 drop）：

```
table bridge spikedns {
  chain forward { type filter hook forward priority filter; policy accept;
                  iifname "veth-spike0" jump egress-spike }
  chain input   { type filter hook input priority filter; policy accept;
                  iifname "veth-spike0" jump egress-spike }
  chain egress-spike {
    ct state established,related accept
    meta protocol arp accept
    meta protocol != ip drop
    ip daddr 10.213.99.1 udp dport 53 accept
    ip daddr 10.213.99.1 tcp dport 53 accept
    drop
  }
}
```

runc 与 runsc 结果相同：

```
$ getent hosts postgres
10.213.99.42  postgres.<zone> ...                 # 平台名字可以查
$ /spike-golookup postgres
golookup postgres: [10.213.99.42] (0–4ms)
$ timeout 15 getent ahosts example.com
[exit=2]                                           # 外部名字失败
$ timeout 15 /spike-golookup example.com
[exit=143]                                         # Go 依次等 4 个 upstream，超时被杀
$ /spike-dnsq -server 223.5.5.5:53 example.com
ERROR read udp 10.213.99.100:...->223.5.5.5:53: i/o timeout
$ /spike-dnsq -tcp -server 223.5.5.5:53 example.com
ERROR dial tcp 223.5.5.5:53: i/o timeout
```

删掉表后外部解析立即恢复。网关 53 的放行在 bridge `input` 钩子上生效，先于 Egress Policy；外部 UDP/TCP 53 在 `drop` 处被拦，符合 `runtime.md` §13。

### 7. 运行期行为：重启、配置更新、缓存

- **Agent 重启**：resolver 是 Agent 进程内的监听者。杀掉进程后，Sandbox 的 `getent hosts postgres` 失败（exit 2）；重新启动后同一命令返回 `10.213.99.42`。resolver 没有落盘状态，重启不需要恢复缓存；端口在重启窗口内短暂不可用。
- **配置/endpoint 更新**：改 resolver 的 state 文件（`postgres` 从 `.42` 改成 `.44`）后，下一次 `getent hosts postgres` 立即返回 `.44`；`dnsq` 显示 TTL 5；改回后立即恢复。glibc、musl、Go 都不在本地缓存 DNS（宿主 `nscd` 未安装且 inactive），所以 TTL 不影响它们。TTL 5 约束的是应用层/JVM/Node 之类的缓存；这些客户端在 5 秒后应重新解析。
- **端口冲突**：见 §1。Agent 以 root 运行，绑定网关 53 不需要额外 capability；与 systemd-resolved 不冲突。
- **runsc 差异**：重启/更新行为一致；唯一差异是宿主 netns 被搬空，所以 Agent 侧任何“从宿主 netns 查一下”的实现都不成立，`service_dns` 自检要在 Sandbox 内完成。

### 8. 慢 resolver 竞态：musl 会输给宿主 upstream

正常运行时平台 resolver 是本机进程，响应在亚毫秒级，远快于 upstream 的几十毫秒，所有测试都通过。把平台响应人为延迟 **200ms**（模拟 Agent 卡顿/GC/CPU 饥饿）后：

```
$ getent hosts postgres      # musl，5 次
run1 exit=2 ... run5 exit=2   # 全部失败

$ /spike-golookup postgres    # Go
golookup postgres: [10.213.99.42] (1.12s)

$ getent hosts postgres       # glibc，源 .100
10.213.99.42  postgres.<zone>
```

平台日志显示它确实在 200ms 后返回了 `A 10.213.99.42`，但 musl 已经把同一查询发给宿主 upstream，并采纳了 upstream 更早到达的 NXDOMAIN。glibc 和 Go 顺序等待第一个 nameserver，所以不受影响。

含义：网关方案在正常负载下可靠；但如果 Agent 的 resolver 响应慢于宿主 upstream 的 RTT，musl 客户端可能把一个本可解析的 Service 名判成 NXDOMAIN。它是 fail-closed（不会连错地址），但会影响可用性。05 应保证 resolver 查询路径无阻塞、每查询独立处理、不持有全局锁；如果未来对 musl 在 Agent 卡顿下的可用性有硬要求，再评估每 Sandbox stub，而不是现在改锁定决策。

## 结论：Go（保留网关方案）

网关 resolver + `search <ownerzone>` + SERVFAIL 回退的方案在 runc 和 runsc 下都成立；没有触发 spec 的 No-go 备选（每 Sandbox stub / VIP）。锁定的 spec 决策（`runtime.md` §2/§13、`node-protocol.md` 的 `Services`/`dns_zone`/`service_dns`、`defaults.md` 的网关与 TTL）不需要改。验证到的参数：

- **监听**：网桥网关 `<subnet 第一个地址>:53`，UDP+TCP；root 绑定，无 systemd-resolved 冲突。
- **resolv.conf**：`search <ownerzone>` 第一、网关 nameserver 第一、宿主 upstream 在后；`getent hosts postgres` 和显式 `postgres.<zone>` 都返回平台 A。
- **行为**：A TTL 5；Service 无 ready endpoint 为 NODATA；Service 不存在为 NXDOMAIN；zone 外为 SERVFAIL；来源地址与 zone 不匹配为 SERVFAIL。
- **回退**：glibc、musl、Go 都能在 SERVFAIL 后解析外部名字（实测 `example.com`）。NXDOMAIN 对 glibc/Go 是最终结果；musl 会与其它 nameserver 竞速，但宿主 upstream 对 zone 内名字只会返回 NXDOMAIN，结果仍是 fail-closed。
- **Egress `none`**：放行网关 UDP/TCP 53 后平台名字可查，外部 DNS（UDP 和 TCP）被 drop。
- **runsc**：netstack 搬走 netns 的地址与路由；Sandbox 内 UDP/TCP 53 可达，A/NODATA/NXDOMAIN/TTL 5 与 runc 一致。注册时的 `service_dns` 自检必须在 Sandbox 内发查询，不能从宿主 netns `ip netns exec` 代查。

对 ticket 05 的实现提示（不改变锁定决策）：

1. 网关 53 的隐式放行必须排在 Access Edge 之后、Egress Policy 之前，UDP 和 TCP 各一条；实验用的规则形状与 `egress.go` 一致。
2. resolver 必须快速返回（本地内存查表、无阻塞、每查询独立）；避免让 musl 在与宿主 upstream 的竞速中输掉。
3. `service_dns` 自检用探针容器在 Sandbox 内查一个保留探针名，runsc 上尤其不能依赖宿主 netns。
4. TTL 固定 5；不要依赖客户端缓存，删除 Binding/endpoint 后靠下一次解析和 conntrack flush 生效。

## 未确认、需要实测

- **生产宿主没有 Docker**：本次共享宿主有 Docker 的 `FORWARD policy drop`，实验额外为网桥加了 accept。裸 Node 上 `FORWARD` 默认放行，外部 DNS 是否能通由运维的 Egress Rules 和宿主防火墙决定，与平台无关。
- **conntrack**：这台内核没有 `/proc/net/nf_conntrack`，没法直接观察 runc/runsc 的 conntrack 条目与 flush；留给 e2e。
- **应用层缓存**：只验证了 glibc/musl/Go 不缓存；JVM、Node、libpq 等客户端是否遵守 TTL 5 没测。
- **慢 resolver 的阈值**：只测了 200ms（musl 失败）和亚毫秒（成功）；upstream RTT 和 Agent 停顿的交叉点没有细测。
- **真实 containerd 路径**：本次直接跑 runc/runsc OCI bundle，没有经过 containerd/shim；runsc 的选项和 netns 形状与 Agent 一致。
- **跨 owner、跨 Node**：单 Node 的 zone 检查已验证；跨 Node 放置与 Mesh 不在本 spike 范围。
