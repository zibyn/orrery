# 运行中提交的冻结开销与 runsc 写入可见性 spike

日期 **2026-12-08**（#310，spec #309）。`runtime.md` §16「运行中提交」的做法是：冻结 Sandbox 的 cgroup，对 upperdir 做 stat 扫描，把变化的文件复制到 staging（有 reflink 用 reflink），再解冻。本文回答三件事：

1. 冻结时长（冻结生效 + stat 扫描 + 复制 + 解冻）随脏集的文件数和字节数怎么变，ext4（整份复制）和 XFS（reflink）、runc 和 runsc 下各是多少；
2. runsc 下，容器里不 `fsync` 的写入，冻结那一刻在宿主 upperdir 里是不是已经是最新的；不是的话要做什么刷新、要多久；
3. 据此 `defaults.md` 的「Sandbox 文件系统运行中提交间隔」和「无 reflink 时冻结下复制上限」该取多少。

## 环境与方法

- 主机 `xzai-a800-8`：内核 5.15.0-119，128 CPU，1 TiB 内存，cgroup v2；runc 1.5.2，runsc `release-20261026.0`。
- 文件系统：a800 上现成的只有 ext4（`/`、`/ssd`，都已满到只剩 root 预留空间），没有 XFS。所以在 `/var/tmp`（`/dev/sda2`，SATA SSD）上建了两个 12 GiB 的 loop 镜像，`losetup --direct-io=on`（避免双重页缓存），一个 `mkfs.ext4` 默认参数，一个 `mkfs.xfs -m reflink=1`（xfsprogs 5.13）。upperdir、workdir 和 staging 都在被测的文件系统上，对应 Node 上 containerd 根目录和 `<data-root>` 同在 `/var/lib/orrery-agent` 下（`deploy/install.sh`）。
- 容器：不经 containerd，直接用 runc / runsc 跑 OCI bundle。rootfs 是宿主上的 overlay 挂载（lower 是 `alpine:3.22` 导出的目录），和 containerd overlayfs 快照加 shim 的形状一样。runsc 选项与 Agent 相同（`--overlay2=none --file-access=shared --host-uds=create`，`internal/agent/containerd.go` 的 `runscOptions`），另加 `--network=none`。cgroup 路径 `/spike310/<id>`；runsc 下这个 cgroup 里有 5 个进程（Sentry、gofer 等），全都会被冻结。
- 冻结：向 `cgroup.freeze` 写 `1`，轮询 `cgroup.events` 直到 `frozen 1`；解冻写 `0`。两种运行时用同一个写法（containerd 的 `Task.Pause` 在 runsc 上走 `runsc pause`，那只停任务、不冻结 cgroup，`running-sandbox-commit-vendor-practice.md` §3.2）。
- 脏集：在容器里生成，不 `fsync`。文件数 1k / 10k / 30k 乘以总量 100 MiB / 500 MiB / 2 GiB，共 9 组。大小服从对数正态分布（σ = 1.5，和 node_modules 一样多数几 KiB、带长尾），每个目录 8 个文件。整个 upperdir 都算变化，相当于启动后第一次提交。
- 冻结段：`filepath.WalkDir` 加 lstat 扫描整个 upperdir，在 staging 里建目录，逐个文件先试 `FICLONE`，失败（ext4 返回 `EOPNOTSUPP`）就用 `copy_file_range` 整份复制。复制分 1 路和 8 路并行两种。每组跑 3 次，取中位数；每次之间清空 staging。
- 源文件刚写完，都在页缓存里；staging 的复制只写进页缓存，1 TiB 内存下碰不到脏页限流。冷缓存没有测。
- runsc 可见性：两种检查，都在容器里写、宿主上冻结后读 upperdir。`vis` 做一遍各种写入后保持 fd 和映射不关；`race` 不停地按顺序写，在随机时刻冻结，检查程序顺序。详见第 2 节。
- 工具在 `docs/research/freeze-bench/`：`freezebench.go`（`//go:build ignore`，`CGO_ENABLED=0 go build -o freezebench freezebench.go`）、驱动脚本 `run.sh`（`setup | up | grid | vis | race | down | cleanup`）、汇总脚本 `summarize.py`，原始输出 `grid.txt`（主网格）和 `pre.txt`（XFS 先刷盘的对照组）。跑完已用 `run.sh cleanup` 清掉 loop 设备、挂载、cgroup 和容器。

## 结果

### 1. 冻结时长

冻结生效（写 `cgroup.freeze` 到 `frozen 1`）在两种运行时下都是 0.1–1.3 ms，解冻约 0.1 ms，可以忽略。下表是冻结段总时长，毫秒，3 次的中位数；先写 8 路并行复制，括号里是 1 路。XFS 一列是数据已经写回磁盘之后的数字，刚写完、还是脏页时见下一小节。

| 文件数 | 总量 | ext4 runc | ext4 runsc | XFS runc | XFS runsc | 其中 stat 扫描 |
|---|---|---|---|---|---|---|
| 1k | 100 MiB | 30（105） | 33（113） | 16（49） | 16（33） | 4–5 |
| 1k | 500 MiB | 73（462） | 73（539） | 16（47） | 12（33） | 4–5 |
| 1k | 2 GiB | 241（1,720） | 218（1,473） | 16（35） | 15（38） | 4–5 |
| 10k | 100 MiB | 176（700） | 169（644） | 146（558） | 176（542） | 40–55 |
| 10k | 500 MiB | 257（1,307） | 218（1,135） | 148（634） | 163（639） | 40–55 |
| 10k | 2 GiB | 428（3,326） | 438（3,566） | 163（648） | 164（564） | 40–55 |
| 30k | 100 MiB | 758（2,093） | 704（2,049） | 829（2,068） | 779（2,024） | 160–200 |
| 30k | 500 MiB | 857（2,584） | 778（2,732） | 824（2,033） | 663（2,028） | 160–200 |
| 30k | 2 GiB | 974（4,950） | 1,076（4,628） | 821（2,008） | 821（1,914） | 160–200 |

- **runc 和 runsc 没有差别。** 冻结段全在宿主上做，运行时只影响冻结生效那不到 2 ms。
- **8 路并行是必须的。** ext4 上 2 GiB 从 1.5–5 秒降到 0.2–1.1 秒，XFS 上 30k 文件从 2 秒降到 0.8 秒。
- **文件数比字节数更要紧。** 8 路时每个文件的固定开销（扫描约 6 µs，建 staging 文件、复制、关闭约 20 µs）在 30k 文件时已经是 0.7–0.8 秒，和总量是 100 MiB 还是 2 GiB 关系不大。字节只在 ext4 上有成本，按 1k 文件那三行算，8 路复制约 0.1 秒每 GiB（页缓存命中时）。reflink 不看字节，所以 XFS 只剩文件数那一部分。
- **stat 扫描本身**随 upperdir 里的文件总数增长，不随脏集：30k 个文件约 0.2 秒。哪怕只改了一个文件，只要 upperdir 里有 30k 个文件，在冻结里扫一遍就是 0.2 秒。

### 2. XFS：reflink 会先把源文件的脏页写回磁盘

上表 XFS 列每组的第 1 次（1 路）明显慢，因为那时源文件刚写完，还是脏页。XFS 的 `FICLONE` 要先把源文件的脏数据写回磁盘再共享 extent，这一步就落在冻结里了（毫秒，runc，runsc 相近）：

| 文件数 | 100 MiB | 500 MiB | 2 GiB |
|---|---|---|---|
| 1k | 759 | 3,073 | 7,278 |
| 10k | 1,708 | 4,035 | 14,605 |
| 30k | 4,263 | 6,017 | 17,571 |

对照组（`pre.txt`）：冻结之前先对每个文件 8 路并行 `fdatasync`，不冻结。之后冻结加 reflink 只要 16–23 ms（1k）、0.28–0.33 秒（10k）、0.9–1.4 秒（30k），和数据早已写回时一个量级。刷盘这一步本身在 loop 加 SATA SSD 上要 2–37 秒，但这时 Sandbox 照常运行，冻结只碰到这一步和冻结之间新写的那一点。ext4 上同样先刷盘，冻结时长不变（整份复制本来就不用等写回）。

真实 Node 上，上一轮提交之后超过 `dirty_expire_centisecs`（a800 是 30 秒）的写入一般已经被内核写回了，所以不刷也只有最近 30 秒的写入落在冻结里。但装包、解压刚结束时正好就是这种情况，所以要刷。

### 3. runsc：不刷新，冻结那一刻 upperdir 已是最新

`vis`（`freezebench vis`，在容器里，不 `fsync`）：写一个 4 KiB 和一个 64 MiB 的文件；写 1 MiB 后不关 fd；追加写后不关；覆盖中间 4 KiB 后不关；`MAP_SHARED` 映射写 1 MiB 后不 `msync`、不解除映射；`chmod`、`utimes`、`rename`、`unlink`、`truncate`、`symlink`、`mkdir`；再写 1,000 个 4 KiB 的小文件。打印 READY 之后不退出，fd 和映射都留着。宿主看到 READY 立刻冻结，读 upperdir 逐项比对内容、大小、mode、mtime。

`race`（`freezebench race`）：在一个 1,024 槽的环形文件里按序号不停地 `pwrite` 4 KiB 记录，每写一条就把计数 `pwrite` 进另一个文件、再存进一个 `MAP_SHARED` 映射页，全都不同步。宿主在随机时刻冻结，检查 upperdir 里每个槽都是它最新的一条、最大序号和计数文件、映射页里的计数符合程序顺序（Sentry 缓存了哪一步，这里就会出现落后或乱序）。

| 运行时 | `file-access` | `vis` | `race` |
|---|---|---|---|
| runc | — | 1 次，全部一致 | 10 次冻结，全部一致 |
| runsc | `shared`（Agent 的配置） | 2 次，全部一致 | 15 次冻结，全部一致 |
| runsc | `exclusive`（runsc 默认） | 3 次，全部一致 | 10 次冻结，全部一致 |

在 Agent 的 runsc 选项下（`overlay2 = "none"`，`file-access = "shared"`），`write(2)` 返回时数据已经在宿主文件里，`MAP_SHARED` 的写入也直接落在宿主页缓存里，元数据操作是同步的 gofer 调用。普通文件走的是 gofer 交给 Sentry 的宿主 fd（`running-sandbox-commit-vendor-practice.md` §3.2 的源码读出），冻结 cgroup 之后在宿主上读 upperdir，看到的就是冻结那一刻进程写下的内容，不需要任何刷新。连 `exclusive` 也一样，但 Agent 不用它。

调研时考虑过的刷新做法是冻结前在容器里 `sync`，测出来既不需要也不划算：

- `runsc exec <id> true` 本身 10–27 ms；
- `runsc exec <id> sync` 在 ext4 上 0.35–8.1 秒：它把这个文件系统上的脏数据真正写盘，2 GiB 刚写完时最慢。XFS 上数据已被 reflink 写回时，只要 18–36 ms；
- 而且 `sync` 和冻结之间还有竞态，`sync` 之后、冻结之前的写入照样不受它保护。

冻结时一个正在进行的大 `write(2)` 可能只写了一部分，这和 runc 的冻结、和断电一样，属于崩溃一致的范围，与 runsc 无关。

## 结论

1. **runsc 下冻结前不做刷新。** 在 Agent 的 runsc 选项和 runsc `release-20261026.0` 下，冻结 cgroup 时 upperdir 已经是进程看到的内容，和 runc 一样直接冻结就行。不要在容器里 `sync`：没必要，还要 0.35–8 秒的写盘。这个结论绑定在 `overlay2 = "none"`、`file-access = "shared"` 和这一版 runsc 上，改动其中任何一个，都要重跑 `run.sh vis` 和 `run.sh race`。
2. **冻结直接写 cgroup 文件**：`/sys/fs/cgroup/<cgroupsPath>/cgroup.freeze` 写 `1`，等 `cgroup.events` 出现 `frozen 1`，runc 和 runsc 都这样做，不用 containerd 的 `Task.Pause`（runsc 上那是 `runsc pause`，只停任务、不冻结 cgroup）。
3. **冻结里的复制要 8 路并行**，和卷提交的「卷提交并行处理的文件数」同一个数。
4. **用 reflink 时，冻结之前先刷盘**：不冻结先扫一遍，对变化的文件并行 `fdatasync`，再冻结、重扫、reflink。不刷的话 2 GiB 刚写完的数据会让冻结长到 7–17 秒；刷了之后 XFS 的冻结只随文件数增长。
5. **先不冻结扫一遍，stat 表没变就跳过**，不冻结。空闲的 Sandbox 每个间隔只花一次扫描的 CPU（30k 个文件约 0.2 秒），不停顿。有变化才冻结、重扫。
6. **reflink 的判断**：每次提交第一个文件的 `FICLONE` 成功就用 reflink，返回 `EOPNOTSUPP`、`EINVAL`（文件系统不支持）或 `EXDEV`（staging 和 upperdir 不在同一个文件系统）就整份复制。XFS 要在 mkfs 时开 reflink（`xfs_info` 显示 `reflink=1`，xfsprogs 5.1 起是默认），Btrfs 天然支持，ext4 不支持。
7. **`defaults.md`**：
   - 「Sandbox 文件系统运行中提交间隔」**保持 5 分钟**。最坏情况（30k 个文件变了）一次冻结约 1 秒，平时增量几 MB 时只有几十毫秒，每 5 分钟一次的停顿占比不到 0.4%。再缩短，限制就是解冻之后的哈希和上传，而不是冻结。
   - 「无 reflink 时冻结下复制上限」**从 256 MiB 改为 1 GiB**。8 路并行、页缓存命中时，1 GiB 的复制约 0.1–0.15 秒，加上文件数那部分，最坏也在 1 秒左右。上限只管字节：文件数那部分 reflink 也省不掉，30k 个文件约 0.8 秒，在 ext4 和 XFS 上一样，所以没有单独设文件数上限。

## 未确认、需要实测

- **冷页缓存**：脏集已被挤出页缓存时，复制要从盘上读，ext4 上 1 GiB 在 SATA SSD 上估计 2 秒左右。没有测。
- **真实块设备**：这次是 loop 镜像（direct-io）在 SATA SSD 上，NVMe 上刷盘会快，但冻结里的数字主要是页缓存和元数据操作，预计差别不大。
- **更大的文件数**：10 万个文件（大型 monorepo 的 node_modules）按每个文件约 26 µs 外推，冻结约 2.7 秒；扫描约 0.6 秒。如果实际中常见，可以考虑加文件数上限，或者用预复制把大部分复制挪到冻结之外。
- **冻结对 Exec、PTY 和 Supervisor 计时的影响**：1 秒级的停顿是否会让心跳、超时误判，没有测，留给 #315 的 e2e。
- **经 containerd 和 shim 的完整路径**：这次直接跑 runc / runsc，cgroup 路径的形状和 Agent 一致（`/<namespace>/<id>`），但没有经过 Agent。
