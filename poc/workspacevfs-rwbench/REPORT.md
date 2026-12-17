# Workspace VFS 真实工作区评测与性能审计

- 运行标识：`final2`（2026-12-17，本机）
- 修订：v2（评审后修正落盘口径、T2 表述与预取结论；时间数据未重跑）
- 评测版本：共享补丁包 `vfs-poc-20261217` 的 7 个补丁（本地重建 `fe45959` / tree `d5a75e3`），代码在 `poc/workspacevfs/`；远端分支 `poc/workspace-vfs-20261217` 的 HEAD 为 `36858b8`，不含 0002–0007，见 §7。
- 基准代码：`poc/workspacevfs-rwbench/`（独立 Go module，未改根 `go.mod`、`Makefile` 与 PoC 源码）
- 自动生成的完整表格：[results/report.md](results/report.md)、[results/summary.csv](results/summary.csv)、[results/raw.csv](results/raw.csv)

## 0. 结论摘要

本次把 PoC 放到两个真实仓库上重测（中等 19.9 MiB / 2 110 文件，较大 202.8 MiB / 21 456 文件），每个任务重复 3 次，进程内与 FUSE 挂载两种口径分开报告。

1. **局部任务收益明确**：cilium 上「定位」与「修复」的首读从 34.1–34.4 s 降到 2.8–3.0 s（约 11.5 倍），会话从 34.1 s 降到 2.8–6.1 s；agent-sandbox 上首读从 2.6–2.7 s 降到 0.41–0.45 s（约 6 倍）。
2. **全量扫描（T2）没有数量级收益**：cilium 上 B 会话快 17.4%（29.8 s vs 36.1 s），C 快 19.0%，评审独立复跑为 −15.2%，同量级；agent-sandbox 上 B 慢 6.8%（3.12 s vs 2.92 s），C 慢 5.0%。**字节与落盘都没有下降**：cilium 取数 207.6 MiB vs A 202.8 MiB，落盘 234.8 MiB vs 202.8 MiB（+15.8%，journal 计入，见 §5.1）。
3. **T2 的成本结构由系统调用与每对象搬运决定**：cilium 全量扫描要取出 45 956 个对象，A 要写 26 162 个条目（21 456 文件 + 4 706 目录）并把 217.7 MB 再读一遍，B 写 45 956 个 L2 对象文件。两边 CPU 都是 7.3–7.5 s，61–78% 落在 `Syscall6`，sha256 各约 4%；差别在字节搬运量（A 约 643 MB，B 约 464 MB），不在 CPU。
4. **首读时延里最大的一块不是数据**：cilium 的 B 首读 2.93 s，其中约 2.9 s 是 `vfs.Open` 递归加载整棵目录树元数据（4 706 个目录各一个 tree 对象，约 0.62 ms/目录），文件数据只读了第一个请求的 64 KiB。挂载口径的 3.0 s「挂载建立」也是同一件事。
5. **预取争抢未证实**：干净环境下 C 与 B 的会话、首读在 ±3% 内，worker 1→4 不再出现旧审计的 2.5 倍劣化；但 4 worker 在反向轮最慢（30.6 s），预取实际只有 146 KB（0.07%），因此只能写「未证实存在显著争抢」，不能写「不抢槽位」。旧数据的劣化来自测量工具本身（见 §6.2）。
6. **落盘峰值**：512 MiB 配额下 B/C 为 234.8 MiB（缓存 207.6 + journal 27.3），比 A 的 202.8 MiB **多 15.8%**，不是「没有节省」。64 MiB 配额下为 91.3 MiB（缓存 64 + journal 27.3），但 B 会话 +49%、C +77%；该实验同时下调了 L1 与 L2，不能把代价归因于单一配额（见 §5.5）。

## 1. 环境与可复现性

| 项目 | 值 |
| --- | --- |
| CPU | 5 vCPU 可见，cgroup 配额 4 核，`GOMAXPROCS=4`；FUSE 子进程单独设 16 |
| 内存 | 8 GiB |
| 磁盘 | 1.3 TiB 可用，根文件系统为 virtiofs |
| Go | go1.27.4（`go.mod` 要求 1.26；`GOTOOLCHAIN=local` 不可用） |
| 缓存 | `GOCACHE=/workspace/.cache/go-build`、`GOMODCACHE=/workspace/.cache/gomod` |
| 权限 | 可 `sudo`，`/dev/fuse` 已创建；FUSE 会话跑在 `unshare -Urm` 内 |
| 集群 | 无容器运行时、无 KVM，kind/e2e/S6 均不可运行 |

`--drop-caches` 未开启（容器内无法可靠丢弃页缓存），因此重复之间页缓存是热的；绝对时间只在本机内比较，不应当作集群容量数字。

数据来源与复核：时间、取数、缓存指标来自 2026-12-17 的 `final2` 运行（原始行见 `results/raw.csv`）。复评时运行目录已被环境重置清理，逐会话 journal 文件无法重新计量；本版按 §4 的口径补算落盘，并在 `journalSource` 列标注实测/估算/未测。

## 2. 工作区与快照

| 仓库 | 类型 | commit | 文件 | 目录 | 字节 | 快照对象 | 构建（3 次中位数） |
| --- | --- | --- | ---: | ---: | ---: | ---: | ---: |
| agent-sandbox | 中等 | `92f7e358dcd5` | 2 110 | 594 | 19.9 MiB | 4 705 | 2 910 ms |
| cilium | 较大 | `274205f001bb`（v1.18.0） | 21 456 | 4 706 | 202.8 MiB | 45 957 | 26 755 ms |

- agent-sandbox 用 `git archive 92f7e358` 抽取，不含 `.git`，也不含工作区里未跟踪的 PoC 目录；cilium 从 `https://github.com/cilium/cilium.git` 取 `v1.18.0`，保留 `vendor/` 以便离线跑 `go build`。
- 快照构建重复 3 次、每次新建 store：agent-sandbox 2.744/2.947/2.910 s（极差 7.0%），cilium 27.267/26.220/26.755 s（极差 3.9%）。

## 3. 访问轨迹

固定 seed `20261217`，全部落成 JSONL（`seq, tsUs, op, path, offset, length, note`），可重放；时间戳是 agent 的思考时间，回放为闭环保留顺序但不 sleep，因而会话时间衡量的是存储工作量。

| 仓库 | 类别 | 操作数 | 涉及文件 | 读取字节 | 写入 |
| --- | --- | ---: | ---: | ---: | ---: |
| agent-sandbox | locate | 559 | 519 | 5.8 MiB | 0 |
| agent-sandbox | fix | 9 | 3 | 4.6 KiB | 2 |
| agent-sandbox | bulk | 4 843 | 2 640 | 19.9 MiB | 0 |
| cilium | locate | 2 387 | 2 351 | 14.9 MiB | 0 |
| cilium | fix | 15 | 4 | 176.7 KiB | 3 |
| cilium | bulk | 47 832 | 25 154 | 202.8 MiB | 0 |

- **locate（定位）**：先 `list` 全树，再按路径顺序 grep 候选 `.go`（排除 `vendor/`、`third_party/`、`node_modules/`、`testdata/`，候选上限 2 500），随后对匹配最多的 8 个文件 stat 并读 4 KiB 窗口。
- **fix（修复）**：读 `FixDir` 下前 3 个 `.go`，在文末追加一行注释并回读校验，然后在该仓库的可构建包上跑 `go build` 与 `go test`。
- **bulk（批量分析）**：`list` 只覆盖「直接包含普通文件的目录」，不列空目录与只含子目录的目录（cilium 3 698/4 706）；随后按 64 KiB 顺序读完全部文件，再对 200 个文件做稀疏 4 KiB 采样。
- 读校验：每个会话的前 32 个读与源文件逐字节比较，写入后校验 payload，`readErrors`/`mismatches` 记录在 `raw.csv`。

## 4. 对比组与口径

| 组 | 含义 | 口径 |
| --- | --- | --- |
| A | 全量快照恢复（S6 基线等价物）：`vfs.Restore` 落到本地目录，再用普通文件 API 读 | 进程内 |
| B | 按需 VFS，策略 `off`：`vfs.Open` + L1/L2 缓存按需取数 | 进程内 + FUSE 挂载 |
| C | 按需 VFS，策略 `auto`：学习两次会话后开启预取与留存 | 进程内 + FUSE 挂载 |

- **进程内**：A/B/C 都在基准进程里，直接调用 PoC API；A 的读走恢复出来的目录。
- **挂载**：B/C 在 `unshare -Urm` 子进程里用 go-fuse `DirectMount: true` 挂载，轨迹用普通 `open/read/write` 访问挂载点，结束时 `unmount`。A 没有挂载形态；挂载表中的 `A*` 是从进程内表搬来的同一基线，只作参照，**不与 B/C 混算**。
- **FUSE 单线程**：go-fuse 在请求 reader 达到上限时会 retire reader，突发请求可能把 reader 全部退光并让挂载永久无响应。基准改为 `SingleThreaded: true`，稳定复现，但请求是串行处理的，这一点会在挂载数字里体现。另有 3 次重试与会话 watchdog 兜底。
- **首读**：会话开始到第一个返回 ≥1 字节的读。A 包含整次恢复；挂载口径包含挂载建立（agent-sandbox 约 0.42 s，cilium 约 3.0 s，主要就是 §6 说的整树元数据加载）。
- **缓存峰值**：每 100 ms 读一次缓存自身的 L2 字节计数，会话结束再加上 spool；A 用恢复目录的大小。此前用「每 100 ms 遍历缓存目录」的写法，在 cilium 的 46 k 对象上自身就是最大 CPU 热点，已废弃（见 §6.2）。
- **落盘**：`diskFootprintBytes = 缓存 L2 峰值 + spool + 本会话 access journal`。journal 是会话真实写到磁盘的数据，不能漏：cilium bulk 每个会话 27.3 MiB。A 没有缓存也没有 journal，落盘就是恢复树。
- **journal 口径**：`journalSource=measured` 表示直接量了 journal 文件（cilium bulk 进程内会话，28 579 958 B）；`estimated` 表示按实测的 597.5 B/条 × 轨迹 ops 估算（定位/修复轨迹，误差约 ±5%，占落盘 ≤2%）；`estimated-lower-bound` 表示挂载会话只按轨迹 ops 估算，内核 getattr/lookup 产生的记录未计入，实际只会更大；`not-measured` 表示挂载修复会话含 `go build`/`go test` 的读，journal 无法从轨迹推算，落盘按缓存计。
- **重复与缓存**：每组 3 次；每次会话从空 L1/L2 开始；C 的两次学习会话不计入，缓存删除，学习状态复制给 C 的进程内与挂载会话。重复顺序按奇偶反转，减少单调整带来的偏差。
- **离散度**：n=3 时按最近秩计算的 25/75 分位就是最小值与最大值，因此表里的 `range` 是极差（max−min），不是四分位距。
- **取数字节**：`FetchedBytes` 是去重后从源取出的字节，包含预取；A 的取数就是整份快照。

## 5. 结果

### 5.1 进程内（n=3，中位数）

cilium：

| 类别 | 组 | 首读（ms） | 会话（ms） | 取数 | 落盘（缓存+journal） | 命中 | 读 p50（ms） |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: |
| locate | A | 34 412 | 34 714 | 202.8 MiB | 202.8 MiB | n/a | 0.1 |
| locate | B | 2 986 | 6 032 | 19.6 MiB | 20.9 MiB（journal 1.4） | 2% | 1.2 |
| locate | C | 2 956 | 6 062 | 19.6 MiB | 20.9 MiB（journal 1.4） | 5% | 1.2 |
| fix | A | 34 113 | 34 114 | 202.8 MiB | 202.8 MiB | n/a | 0.1 |
| fix | B | 2 934 | 2 938 | 4.5 MiB | 4.7 MiB | 62% | 0.1 |
| fix | C | 2 823 | 2 825 | 4.5 MiB | 4.7 MiB | 100% | 0.0 |
| bulk | A | 33 577 | 36 077 | 202.8 MiB | 202.8 MiB | n/a | 0.1 |
| bulk | B | 2 931 | 29 796 | 207.6 MiB | **234.8 MiB**（journal 27.3） | 9% | 1.2 |
| bulk | C | 2 897 | 29 232 | 207.6 MiB | **234.8 MiB**（journal 27.3） | 9% | 1.2 |

agent-sandbox：

| 类别 | 组 | 首读（ms） | 会话（ms） | 取数 | 落盘（缓存+journal） | 命中 | 读 p50（ms） |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: |
| locate | A | 2 728 | 2 794 | 19.9 MiB | 19.9 MiB | n/a | 0.1 |
| locate | B | 447 | 1 142 | 6.3 MiB | 6.6 MiB（journal 0.3） | 7% | 1.2 |
| locate | C | 410 | 1 033 | 6.3 MiB | 6.6 MiB（journal 0.3） | 19% | 1.2 |
| fix | A | 2 587 | 2 587 | 19.9 MiB | 19.9 MiB | n/a | 0.0 |
| fix | B | 409 | 411 | 463.7 KiB | 0.5 MiB | 50% | 0.1 |
| fix | C | 406 | 407 | 463.7 KiB | 0.5 MiB | 100% | 0.1 |
| bulk | A | 2 727 | 2 924 | 19.9 MiB | 19.9 MiB | n/a | 0.1 |
| bulk | B | 419 | 3 124 | 19.8 MiB | **22.5 MiB**（journal 2.8） | 7% | 1.2 |
| bulk | C | 435 | 3 070 | 19.8 MiB | **22.5 MiB**（journal 2.8） | 10% | 1.2 |

落盘的中位数按 §4 口径：cilium bulk 的 journal 是实测值，其余定位/修复行为估算（≤2% 落盘），挂载修复会话的 journal 未测（落盘下界）。

离散度（会话极差，n=3 时等于 max−min）：cilium bulk A 791 ms、B 1 610 ms、C 771 ms；locate B 613 ms；fix B 64 ms。重复间最大偏差出现在 bulk（约 ±5%），与 virtiofs 写回抖动一致。完整 min/max 与首读 p50/p90 见 `results/report.md`。

### 5.2 FUSE 挂载（n=3，中位数）

| 仓库 | 类别 | 组 | 首读（ms，含挂载） | 挂载建立（ms） | 会话（ms） | 读 p50（ms） | 任务 |
| --- | --- | --- | ---: | ---: | ---: | ---: | --- |
| agent-sandbox | locate | B | 423 | 420 | 1 158 | 1.3 | n/a |
| agent-sandbox | locate | C | 435 | 434 | 1 114 | 1.3 | n/a |
| agent-sandbox | fix | B | 423 | 422 | 427 | 0.1 | pass |
| agent-sandbox | fix | C | 425 | 424 | 427 | 0.1 | pass |
| agent-sandbox | bulk | B | 467 | 410 | 3 575 | 1.3 | n/a |
| agent-sandbox | bulk | C | 484 | 426 | 3 384 | 1.3 | n/a |
| cilium | locate | B | 3 277 | 3 273 | 6 797 | 1.4 | n/a |
| cilium | locate | C | 2 932 | 2 930 | 6 358 | 1.4 | n/a |
| cilium | fix | B | 2 961 | 2 955 | 2 966 | 0.1 | pass |
| cilium | fix | C | 3 065 | 3 062 | 3 068 | 0.1 | pass |
| cilium | bulk | B | 3 522 | 2 998 | 34 488 | 1.3 | n/a |
| cilium | bulk | C | 3 450 | 2 961 | 34 581 | 1.3 | n/a |

- cilium 的挂载首读几乎全部是 `vfs.Open` 的整树元数据加载（约 3.0 s），挂载本身的系统调用只占几十毫秒；agent-sandbox 同口径约 0.42 s。
- A 无挂载形态，因此挂载表不给 A 行；上表中的 `A*` 参照见 `results/report.md`，不与 B/C 混比。
- 挂载 bulk 比进程内 bulk 慢约 15%（cilium 34.5 s vs 29.8 s；agent-sandbox 3.4 s vs 3.1 s），这是 FUSE 单线程串行处理与内核路径的代价。挂载 bulk 的落盘为 234.9 MiB（journal 为下界），与进程内同口径。

### 5.3 任务正确性

- 内容校验：`verify` 对每个仓库抽 40 个文件完整读取，A/进程内 B/挂载 B 三组全部 `pass`（46/46、41/41 次读，`mismatches=0`，`readErrors=0`），见 `results/verify.csv`。
- 修复任务的 `go build`/`go test`：A 在恢复目录上通过（agent-sandbox 1.92 s，cilium 14.2 s）；挂载 B/C 通过（agent-sandbox 约 1.96 s，cilium 约 16.2 s，含 FUSE 路径开销）。进程内 B/C 没有可供 `go` 工具使用的 POSIX 路径，记为 `not-run-inprocess`，不作通过或失败统计。
- 全部 90 个测量会话 `readErrors=0`、`mismatches=0`，无 FUSE 重试（`fuse: attempt` 0 次）。

### 5.4 结论

- **局部访问（locate/fix）**：收益来自「不再整份恢复」。cilium 首读 34 s → 2.8–3.0 s，agent-sandbox 2.6 s → 0.41 s；取数字节也降到实际访问量（cilium locate 19.6 MiB vs 202.8 MiB），落盘 20.9 MiB vs 202.8 MiB。
- **全量扫描（bulk）**：没有「按需」的空间——T2 把所有文件都读一遍，B 的取数量与 A 同级（cilium 207.6 MiB vs 202.8 MiB），只是把「写工作区」换成了「写 L2 缓存 + journal」。cilium 上 B/C 时间快 17%/19%，但落盘反增 15.8%（234.8 MiB vs 202.8 MiB）；agent-sandbox 上时间慢 7%/5%，落盘多 13.1%。结论应写成「时间快 15–19% 或慢 5–7%，字节与落盘均无下降」。
- **C 相对 B**：locate 的会话 −9.5%（agent-sandbox）/ +0.5%（cilium），fix 基本持平，bulk −1.9%（cilium，29232 vs 29796 ms）。C 的收益只在重复访问占比高的轨迹上出现，本次冷启动口径下有限。

### 5.5 有界缓存：cilium bulk，L1/L2 同时降到 64 MiB（n=3）

| 组 | 首读（ms） | 会话（ms） | 取数 | 缓存峰值 | journal | 落盘 | 命中 | 读 p50 / p90（ms） |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| A（基线） | 32 878 | 35 186 | 202.8 MiB | 202.8 MiB | 0 | 202.8 MiB | n/a | 0.1 / 0.1 |
| B（64 MiB） | 3 228 | 44 309 | 207.6 MiB | 64.0 MiB | 27.3 MiB | 91.3 MiB | 9% | 1.3 / 2.6 |
| C（64 MiB） | 2 852 | 51 732 | 207.6 MiB | 64.0 MiB | 27.3 MiB | 91.3 MiB | 9% | 1.2 / 3.3 |

- 落盘从 234.8 MiB 降到 91.3 MiB（−61%），代价是 B 会话 29.8 s → 44.3 s（+49%）、C 29.2 s → 51.7 s（+77%），读 p90 从 1.4 ms 升到 2.6–3.3 ms。
- **归因限制**：这个实验同时把 `memory-bytes`（L1）和 `cache-bytes`（L2）从 256/512 MiB 降到 64 MiB，因此不能把 +49%/+77% 归因于 L2 配额一个因素。单遍扫描没有重复读，L1 变小的直接影响应当很小，但没有单独跑「只降 L2」的对照，不能定量拆分。
- 机制上，对象平均 4.7 KiB，64 MiB 只放得下约 1.4 万个（共 45 956 个），约 3.2 万个对象写入后很快被淘汰，创建/删除与 LRU 记账进入关键路径；C 的留存保护让可淘汰集合更小，所以反而比 B 慢。这一段是机制解释，不是从对照实验得出的定量归因。
- 结论：有界缓存压低了落盘，但在 T2 这种一次性全量扫描上以 49–77% 的会话时间换 61% 的落盘；是否值得取决于配额与尾延迟要求。

## 6. 性能审计

### 6.1 方法

- CPU profile：cilium bulk 的 A/B 各 2 次会话，`pprof.StartCPUProfile` 覆盖 open + 重放，`go tool pprof -top`（flat 与 cum 两份）落在 `results/audit/`。
- IO 计数：会话前后读 `/proc/self/io`，记录 `rchar/wchar/read_bytes/write_bytes/syscr/syscw` 的增量，写入 `results/audit/scan-summary.csv`。`write_bytes` 是下界（回写可能晚于会话结束）。
- L2 校验成本：同一 bulk 轨迹，B 分别开/关 `VerifyDiskRead`（`results/audit/l2-verify.csv`）。
- 预取：C 在 worker=1/2/4 下各跑一次，并按 `1,2,4` 与 `4,2,1` 两个顺序各跑一轮（`results/audit/prefetch-sweep.csv`），每轮之间删掉缓存与 spool。
- 每次会话后清理 cache/spool/restore/mount，避免上一次的 4.6 万次写回污染下一次。

### 6.2 发现

**A. 早前审计有两处测量污染，本次已修复**

1. 旧版每 100 ms 用 `filepath.WalkDir` 遍历缓存目录来测磁盘峰值。cilium 有 45 957 个对象，B 的 profile 里 `path/filepath.walkDir` 累计 49.7%、`unixDirent.Info` 31.9%、`Syscall6` flat 65.1%，15.1 s 的 CPU 样本里约 7.5 s 花在测量自己。改成读缓存计数器（`CacheStats.L2Bytes`）后，同一 trace 的 B 组 CPU 降到 7.34 s，会话 31.6 s → 29.5 s。
2. 旧 sweep 在每个会话后不清理 cache/spool，4.6 万个对象文件的回写会压到下一轮。旧数字 C@2 = 46.0 s、C@4 = 78.3 s 主要是这个原因，而不是预取争抢。
3. 旧报告只统计了缓存 L2 峰值，漏掉每次会话 27.3 MiB 的 access journal，导致 T2 的落盘被低估 12%，并写成「没有节省」。本版按 §4 口径改为缓存 + spool + journal，T2 的实际结论是**多 15.8%**。

**B. T2 与全量恢复为什么同量级**

cilium bulk 的两次 profile（A 37.2/37.2 s，B 29.5/30.0 s）：

| 指标 | A（全量恢复） | B（按需 VFS） |
| --- | ---: | ---: |
| 会话 | 37.2 s | 29.5 s |
| rchar（read 系统调用字节） | 430.4 MB | 217.7 MB |
| wchar（write 系统调用字节） | 212.7 MB | 246.3 MB（含 28.6 MB journal） |
| CPU 样本 | 7.50 s（19.7%） | 7.34 s（24.9%） |
| 其中 Syscall6 flat | 77.6% | 61.4% |
| 其中 sha256 flat | 4.5% | 4.6% |
| 系统调用次数（读/写） | 114 707 / 21 540 | 92 159 / 46 712 |

- A 的 rchar 是 B 的两倍：恢复时读一遍对象（212.7 MB），轨迹再按 64 KiB 块把恢复出来的文件读一遍（实际请求 217.7 MB）；B 只读一遍对象（217.7 MB），轨迹的读由 L1/L2 直接服务，不再产生 read 系统调用。
- A 写入 26 162 个目录项（21 456 个文件 + 4 706 个目录），并对每个文件再做 `chmod`/`chtimes`；B 写入 45 956 个 L2 对象文件，另有 27.3 MiB journal。A 的 wchar 是 212.7 MB，B 是 246.3 MB。
- 两边的 `write_bytes` 都是 0：所有写都停在页缓存，块层写入发生在会话计时之后。因此这组数据能说明「谁搬了多少字节、发了多少系统调用」，**不能**说明「谁的磁盘写带宽被打满」。本报告不据此下磁盘带宽结论。
- CPU 几乎相同（7.50 s vs 7.34 s），差距在字节搬运量：A 约 643 MB（430.4 读 + 212.7 写），B 约 464 MB（217.7 读 + 246.3 写）。会话时间差 6.3 s（矩阵中位数 36.1 vs 29.8 s）与字节差 179 MB 同向，但两者都不是因果证明；profile 能确认的是两边都系统调用密集（`Syscall6` 77.6% / 61.4%），不是 JSON 解码或 GC。
- **不再用「会话 ÷ 源文件数」比较两组的每文件成本**：B 的写对象数是 45 956，A 的写条目数是 26 162，分母不同，商不可比。此前报告里的「1.4–1.7 ms/文件」作废。
- 结构上的结论：T2 读全部数据，B 不存在「少读」的空间，只是把「写工作区再读回」换成「写缓存 + journal」。所以 T2 的胜负取决于两组各自动用了多少系统调用与字节搬运，而不是按需层本身；早前合成 W1 上「B 比 A 慢 46%」在本次环境没有复现（未重跑 W1/W2），不能作为同一结论的证据。

**C. B 的首读几乎全是元数据，不是数据**

- `vfs.Open` 递归调用 `loadTree`，把整棵目录树读进内存：cilium 需要 4 706 个 tree 对象（每个目录一个），耗时 2.93–3.04 s，约 0.62 ms/目录；agent-sandbox 594 个目录对应 0.41–0.45 s，约 0.7 ms/目录。
- 挂载口径的「挂载建立」2.96–3.27 s 就是同一段代码；`vfs.Open` 完成后到第一次 `read` 只差几十毫秒。
- 也就是说按需只对文件内容成立，目录元数据是急加载的；首读时真正取的文件数据只有第一个读请求的 64 KiB。若改成惰性树加载或目录项缓存，cilium 首读有约 2.9 s 的理论头寸（这是按 `loadTree` 耗时推算的上限，本次未实现也未验证）。

**D. 预取争抢：未证实，不能断言「不抢」**

- 双向 sweep，B 基线 29.9 s：C `fwd` 1/2/4 = 29.8/29.0/29.6 s，`rev` 4/2/1 = 30.6/29.5/29.5 s；读 p50 1.18–1.23 ms（B 为 1.21 ms）。没有出现旧审计里 2.5 倍的劣化，但 4 worker 在两轮里都比 2 worker 慢（+0.8% / +3.7%），且 `rev` 轮 4 worker 是全场最慢。
- 预取实际只做了 146 KB / 64 个文件，计划 256 个、丢弃 192 次，占 207.6 MB 取数量的 0.07%。预取量太小，本身就不足以对前台造成可测影响，因此这个 sweep **无法回答「预取命中率高时是否抢槽位」**。
- C 另有一笔会话计时之外的账：`session.Close` 要把本会话 27.3 MiB 的 journal fold 进模型，耗时 288 ms（B 为 0 ms）。把它算进去，C 为 29.4 + 0.3 = 29.7 s，相对 B 的 29.4 s 高 1.3%。
- 能支持的结论只有两条：(1) 旧审计里 C 的 2.5 倍劣化不能复现，且可以用 §6.2.A 的测量污染解释；(2) 在本 trace 上预取规模不足以造成显著争抢。**不能**据此写「预取不抢占前台槽位」；要回答这个问题，需要一条预取命中率高、前后台同时有压力的轨迹（例如 T3 跨会话重复 + 小缓存），本轮未做。

**E. L2 校验在 T2 冷会话里没有成本**

- 同一条 bulk 轨迹，B 开/关 `VerifyDiskRead`：29.90 s vs 29.23 s（−2.2%，落在重复偏差内），两次的 `L2Hits` 都是 0。冷缓存下每个对象都是 miss，校验路径根本不触发。
- profile 里约 4% 的 sha256 来自 `Local.Get` 对源对象的校验，A 与 B 都要付。因此「L2 校验降级」对 T2 的收益预期应为 0；它只可能改善 L2 命中率高的重复会话（T3），本轮没有测 T3。

**F. access journal 的写放大**

- 每次 B/C 会话都写一份 JSONL journal：cilium bulk 27.3 MiB（47 832 条记录，约 600 B/条），相当于缓存写量的 13%、会话落盘的 12%。
- C 还会在 Close 时把它读回来 fold，额外 28.6 MB 读，耗时 288 ms（未计入会话时间）。
- 计入 journal 后，cilium bulk 的落盘是 234.8 MiB，比 A 的 202.8 MiB 多 15.8%；agent-sandbox bulk 是 22.5 MiB，比 A 的 19.9 MiB 多 13.1%。「按需」在 T2 上不省磁盘。
- 如果后续把 journal 作为默认开启的功能，建议按记录数或字节数滚动/压缩，否则 T2 上会持续多出约 13% 的写与（C）13% 的读。

### 6.3 审计未测

- 远程 CAS / 网络 RTT 下的 T2：预期每对象一次往返会显著放大 B 的成本，但本环境没有对象存储，未测。
- 多线程 FUSE、内核请求队列深度、cgroup CPU 限流：userns 与容器内不可见，未测。
- 构建期 syscall 分布、W1/W2 合成基准在同一台机器上的复跑：未测。

## 7. 一键复跑

评测代码版本：本轮跑的是共享补丁包 `vfs-poc-20261217` 的 7 个补丁（本地重建为 `fe45959` / tree `d5a75e3`）。远端分支 `poc/workspace-vfs-20261217` 的 HEAD 是 `36858b8`，其 `poc/workspacevfs` **不包含**补丁 0002–0007（例如 `fuseadapter`、EOF 短读、只读 `O_CREATE`、`Lstat`），与评测代码不等价。harness 本身未提交到任何分支。要复跑：

```bash
# 1. 在 main 上应用补丁包，得到评测代码
git archive main | tar -x -C /tmp/vfsbase
for p in .../vfs-poc-20261217/000*.patch; do (cd /tmp/vfsbase && git apply "$p"); done

# 2. 把 harness 放进补丁树（模块用 replace ../.. 指向它）
cp -a poc/workspacevfs-rwbench /tmp/vfsbase/poc/

# 3. 运行
cd /tmp/vfsbase/poc/workspacevfs-rwbench && ./run.sh
```

工作区里的 `poc/workspacevfs-rwbench/` 是未跟踪目录；`run.sh` 默认在当前仓库根运行，如果当前 checkout 没有 `poc/workspacevfs`，需要按上面的方式使用补丁树。本目录的 `reference/workspacevfs/` 是应用补丁 0001–0007 后的评测代码快照，复制到 `<repo>/poc/workspacevfs` 后即可用本 harness 模块编译（go-fuse 依赖在 harness 自己的 `go.mod` 里）。

`run.sh` 会构建 `rwbench`、按需创建 `/dev/fuse`、跑 3 次重复，并在 `results/` 下生成 `raw.csv`、`summary.csv`、`report.md`、`report-bounded64.md`、`verify.csv` 与 `audit/`。可用环境变量裁出子集：

```bash
REPS=1 CLASSES=locate VARIANTS=B MODES=proc ./run.sh          # 快速冒烟
SKIP_PREPARE=1 SKIP_VERIFY=1 SKIP_BOUNDED=1 SKIP_AUDIT=1 ./run.sh
DATA=/workspace/wsvfs-rw RESULTS=$PWD/results RUN_ID=myrun ./run.sh
```

单步命令（`--results` 指向本模块 `results/`）：

```bash
rwbench prepare --repo-root <repo> --results results --snapshot-reps 3
rwbench verify  --repo-root <repo> --results results
rwbench run     --repo-root <repo> --results results --run-id myrun --reps 3 \
                --repos agent-sandbox,cilium --classes locate,fix,bulk --variants A,B,C --modes proc,mount
rwbench audit   --repo-root <repo> --results results --repo cilium --class bulk --reps 2 --concurrency 1,2,4
rwbench fold    --repo-root <repo> --results results --repo cilium --class bulk
rwbench report  --repo-root <repo> --results results --run-id myrun
```

准备阶段会 clone cilium（约 416 MiB，缓存在 `$DATA/src`）并抽取工作区到 `$DATA/workspaces`，快照写入 `$DATA/stores`。所有运行数据在 `$DATA`（默认 `/workspace/wsvfs-rw`），交付物在 `results/`。

## 8. 局限与未测

- **无集群**：没有 kubelet、容器运行时、KVM，S6 分片加载器、控制器、warm pool、真实网络与 cgroup 限流都未运行；本报告只覆盖单机 PoC 的文件层。
- **源是本地 CAS**：`store.OpenLocal` 在同一块 virtiofs 盘上，没有网络 RTT、没有对象存储吞吐上限。远程 CAS 下 B 的每对象一次取数会变成每对象一次往返，T2 可能显著慢于全量恢复；本环境无法验证。
- **页缓存未丢弃**：重复之间源对象与工作区仍在页缓存里，重复次数越多越偏乐观；`--drop-caches` 在容器内不可用。
- **FUSE 单线程**：为避免 go-fuse reader 退光导致的挂起，挂载服务是串行的；多线程 FUSE 的吞吐未测。
- **FUSE 内核统计不可见**：userns 内拿不到 `/sys/fs/fuse` 的请求数/队列深度，无法给出内核侧排队时间。
- **进程内变体的任务**：B/C 进程内没有 POSIX 路径，`go build`/`go test` 只在 A 与挂载口径下验证。
- **评测版本与分支 HEAD 不一致**：本轮代码是共享补丁包的 7 个补丁（本地 `fe45959` / tree `d5a75e3`），远端分支 HEAD `36858b8` 缺少其中的 0002–0007；因此本报告不能声明「分支 HEAD 的性能」。要得到分支结论，需在 `36858b8` 上补跑。
- **journal 落盘的口径**：只有 cilium bulk 进程内会话是逐会话实测；定位/修复按 600 B/条估算，挂载修复未测。T2 的 +15.8% 是实测值，其余行的落盘是近似或下界，已在 `journalSource` 列标注。
- **有界缓存未做单变量对照**：64 MiB 实验同时下调 L1 与 L2，+49%/+77% 不能拆分到单一配额。
- **未测项**：mmap 与 exec 虚拟文件（VFS 不支持）、只降 L2 的配额曲线、预取命中率高的轨迹（T3）下的争抢、构建期 syscall 分布、多会话并发的公平性。
- **单机噪声**：virtiofs 写回抖动使 bulk 的重复间偏差达 ±5%，跨机器比较请以同机、同盘、同重复数为准。

## 9. 交付物

| 内容 | 路径 |
| --- | --- |
| 一键 harness 与全部源码 | `poc/workspacevfs-rwbench/`（`run.sh`、`main.go`、`tracegen.go` 等） |
| 轨迹（JSONL + manifest） | `results/traces/{agent-sandbox,cilium}/{locate,fix,bulk}.jsonl`、`*.json` |
| 原始结果 | `results/raw.csv`（90 个主矩阵会话 + 9 个 64 MiB 有界缓存会话；含 `journalBytes`、`journalSource`、`diskFootprintBytes`）、`results/summary.csv`、`results/summary-bounded64.csv`、`results/verify.csv` |
| 报告 | `results/report.md`（自动表格）、`results/report-bounded64.md`、本文件 |
| 审计 | `results/audit/`（pprof 与 top/cum、`scan-summary.csv`、`prefetch-sweep.csv`、`l2-verify.csv`、`fold.csv`） |
| 评测代码快照 | `reference/workspacevfs/`（补丁 0001–0007 应用后的 `poc/workspacevfs`） |
| 归档 | `results/archive-final1/`（旧采样器口径的 final1，仅作对照，不用于结论） |

共享目录副本：`/trae/shared/agv2_6977cf4df093733066a5cdf75a84b33231042387/wsvfs-rwbench-final2/`（源码、轨迹、CSV、报告、审计）。
