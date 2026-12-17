# Workspace VFS 真实工作区评测与性能审计（定版）

- 运行标识：`final3`（2026-12-18，本机）
- 评测版本：共享补丁包 `vfs-poc-20261217` 的补丁 0001–0012，本地重建为 `3dea4325` / tree `eb473c72`（由自包含 bundle 还原，未使用远端 `36858b8`）
- 基准代码：`poc/workspacevfs-rwbench/`（独立 Go module，未改根 `go.mod`、`Makefile` 与 PoC 源码；`reference/workspacevfs/` 已同步为 `3dea4325` 的 `poc/workspacevfs`）
- 原始数据：99 个会话（主矩阵 90 + 有界缓存 9），见 `results/raw.csv`；聚合见 `results/summary.csv`、`results/report.md`、`results/report-bounded64.md`
- 本版为对外引用的定版数据。上一版（`final2`，代码 `fe45959`）的数字仅用于说明版本差异，不再作为结论依据。

**引用限制（务必与数字一起引用）**

1. cilium 的数字**未经独立评审复核**。独立复跑发生在上一版数据集（`final2`）上；本版方法与 harness 相同，但没有第二方重跑。
2. 绝对时间受宿主页缓存影响。容器内不能可靠执行 `drop_caches`，重复之间源对象与工作区仍在页缓存中；数字只在本机、同盘、同重复数下可比。
3. 旧问题清单中的「journal 漏算」「每文件 ms 推断」「n=3 的 IQR」在本版已按实测口径重算，见 §4。

## 0. 结论摘要

1. **局部任务（定位/修复）的首读进入毫秒级**：cilium 首读从 32.7 s（A，全量恢复）降到 6.2 ms（B）/ 92 ms（C），修复从 30.4 s 降到 5.3 ms；agent-sandbox 从 2.6–2.8 s 降到 5–6 ms。主要原因是 `3dea4325` 的惰性目录树（补丁 0010）：`vfs.Open` 不再递归解码整棵树，只有被 list/open 的目录才付解码成本。**这是相对 `fe45959` 的代码行为变化，不是同一版本的测量差异。**
2. **全量扫描（T2）没有数量级收益**：cilium bulk 会话 A 35.4 s → B 29.0 s（−18.1%）、C 27.2 s（−23.1%）；取数字节 207.6 MiB vs A 202.8 MiB（+2.4%）；落盘 B 207.6 MiB（+2.4%）、C 210.9 MiB（+4.0%，含实测 journal 3.49 MB）。agent-sandbox bulk 为 +2.6%（B）/ −2.0%（C），落盘 19.8/20.1 MiB vs 19.9 MiB。**结论是「时间快 15–23%，字节与落盘没有下降」，不是「塌陷」，也不是「节省」。**
3. **T2 的成本由系统调用与每对象搬运决定**：A 的 `rchar` 430.4 MB、`wchar` 212.7 MB、114 670 次读系统调用；B 为 217.7 MB、217.7 MB、92 026 次。CPU 样本里 `Syscall6` 占 78.2%（A）/ 75.6%（B），sha256 各约 4.5%。本次 `write_bytes` 实测非 0（212.7 MB / 217.7 MB），回写落在会话计时窗口内，但本报告仍不据此下「磁盘带宽打满」的结论。
4. **首读的构成仍然是元数据**，但只有被访问的目录才付：cilium bulk 必须先 list 3 698 个目录，触发 4 705 次目录解码，首读 2.8 s；cilium locate 只解码 567 个目录，首读 6.2 ms；fix 只解码 3 个目录，首读 5.3 ms。
5. **C 相对 B**：bulk −6.1%，locate +8.0%，fix 在毫秒级无可比意义；agent-sandbox locate −18.1%、bulk −4.5%。C 的代价集中在 open 阶段做计划：挂载口径 setup 98–143 ms（B 为 5–10 ms），locate 首读 92 ms vs 6.2 ms。
6. **有界缓存 64 MiB**：落盘 B 207.6 → 64.0 MiB（−69.2%）、C 210.9 → 67.3 MiB（−68.1%）；代价是 B 会话 +27.7%、C 会话 +70.2%，紧配额下 C 比 B 慢 25.2%。该实验同时下调 L1 与 L2，不能把代价归因于单一配额。
7. **journal 已按代码行为分口径**：`3dea4325` 在 `ModeOff`（B）下不写 journal，落盘 = 缓存 + spool；C 的 journal 实测为 cilium bulk 3 494 094 B（约 1.6% 落盘），比 `fe45959` 的 27.3 MiB 小一个量级（紧凑 journal，补丁 0011）。
8. **预取争抢仍未证实**：C 实际只预取 147 KB（占取数 0.07%），worker 4 比 worker 2 在正反两轮慢 3.9–8.9%，不足以回答「预取命中率高时是否抢前台」。

## 1. 环境与可复现性

| 项目 | 值 |
| --- | --- |
| CPU | 5 vCPU 可见，cgroup `cpu.max = 400000 100000`（4 核），`GOMAXPROCS=4`；FUSE 子进程单独设 16 |
| 内存 | cgroup `memory.max = 8 GiB`（宿主可见 9 GiB） |
| 磁盘 | 1.4 TiB 可用，工作区与缓存均在 virtiofs |
| 内核 / Go | Linux 6.18.5；go1.27.4（`go.mod` 要求 1.26） |
| 缓存 | `GOCACHE=/workspace/.cache/go-build`、`GOMODCACHE=/workspace/.cache/gomod` |
| 权限 | 可 `sudo`，本轮新建 `/dev/fuse`（c 10 229）；FUSE 会话在 `unshare -Urm` 内运行 |
| 集群 | 无容器运行时、无 KVM，kind/e2e/S6 均不可运行 |

- `--drop-caches` 未开启：容器内 `drop_caches` 不可用，重复之间页缓存是热的。cilium 的 A 组 bulk 三次为 32.8/35.4/36.2 s（极差 3.3 s），没有随重复次数单调变快，说明本机 I/O 抖动与页缓存效应混在一起；因此重复只用于估计离散度，不解释为缓存预热曲线。
- 所有绝对时间只用于本机内 A/B/C 对比，不应当作集群容量或跨机器数字。**cilium 的数字未经第二方复跑复核。**
- 运行命令见 §7；每次会话的原始行（含 `foldMs`、`journalBytes`、`journalSource`、`dirLoads`）都在 `results/raw.csv`，可重算报告中的任何统计量。

## 2. 工作区与快照

| 仓库 | 类型 | commit | 文件 | 目录 | 字节 | 快照对象 | 构建（3 次） |
| --- | --- | --- | ---: | ---: | ---: | ---: | --- |
| agent-sandbox | 中等 | `92f7e358dcd5` | 2 110 | 594 | 19.9 MiB | 4 705 | 2 756 / 2 762 / 2 847 ms（极差 3.3%） |
| cilium | 较大 | `274205f001bb`（v1.18.0） | 21 456 | 4 706 | 202.8 MiB | 45 957 | 29 479 / 28 459 / 29 918 ms（极差 5.1%） |

- agent-sandbox 用 `git archive 92f7e358` 从评测树抽取，不含 `.git`；cilium 从 `https://github.com/cilium/cilium.git` 取 `v1.18.0`（commit `274205f001bb`），保留 `vendor/` 以便离线跑 `go build`。
- 快照对象数（`NewObjects`）包含目录/文件清单对象与内容对象，不能简单等于文件数加目录数：cilium 45 957 个对象、agent-sandbox 4 705 个对象。

## 3. 访问轨迹

固定 seed `20261217`，全部落成 JSONL（`seq, tsUs, op, path, offset, length, note`），可重放；时间戳是 agent 的思考时间，回放保持顺序但不 sleep，因此会话时间衡量存储工作量。

| 仓库 | 类别 | 操作数 | 不同路径 | 读取字节 | 写入 | 目录解码（B，实测） |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| agent-sandbox | locate | 559 | 519 | 5.8 MiB | 0 | 176 |
| agent-sandbox | fix | 9 | 3 | 4.6 KiB | 2 | 3 |
| agent-sandbox | bulk | 4 843 | 2 640 | 19.9 MiB | 0 | 594 |
| cilium | locate | 2 387 | 2 351 | 14.9 MiB | 0 | 567 |
| cilium | fix | 15 | 4 | 176.7 KiB | 3 | 3 |
| cilium | bulk | 47 832 | 25 154 | 202.8 MiB | 0 | 4 705 |

- **locate（定位）**：list 搜索根（cilium 为 `pkg`），按路径顺序 grep 候选 `.go`（排除 `vendor/`、`third_party/`、`node_modules/`、`testdata/`，候选上限 2 500），再对匹配最多的 8 个文件 stat 并读 4 KiB 窗口。目录解码次数等于候选文件所在目录的并集（cilium 567）。
- **fix（修复）**：list `FixDir`，读前 3 个 `.go`，在文末追加一行注释并回读校验，然后跑 `go build`/`go test`。只解码 3 个目录。
- **bulk（批量分析）**：list 所有「直接含普通文件」的目录（cilium 3 698 / 4 706），按 64 KiB 顺序读完全部文件，再对 200 个文件做稀疏 4 KiB 采样；解码 4 705 个目录。注意 bulk 的「不同路径」含目录，不等于文件数（cilium 21 456 文件 + 3 698 目录 = 25 154）。
- 读校验：每个会话的前 32 个读与源文件逐字节比较，写入后校验 payload；本轮 99 个会话 `readErrors=0`、`mismatches=0`。

## 4. 对比组与口径

| 组 | 含义 | 口径 |
| --- | --- | --- |
| A | 全量快照恢复（S6 基线等价物）：`vfs.Restore` 落到本地目录，再用普通文件 API 读 | 进程内 |
| B | 按需 VFS，策略 `off`：`vfs.Open` + L1/L2 缓存按需取数 | 进程内 + FUSE 挂载 |
| C | 按需 VFS，策略 `auto`：学习两次会话后开启预取与留存 | 进程内 + FUSE 挂载 |

- **进程内**：A/B/C 都在基准进程里直接调用 PoC API；A 的读走恢复出来的目录。
- **挂载**：B/C 在 `unshare -Urm` 子进程里用 go-fuse `DirectMount: true` 挂载，轨迹用普通 `open/read/write` 访问挂载点，结束时 `unmount`。A 没有挂载形态；挂载表中的 `A*` 是从进程内表搬来的同一基线，只作参照，**不与 B/C 混算**。
- **FUSE 单线程**：go-fuse 在请求 reader 达到上限时会 retire reader，突发请求可能退光 reader 并让挂载永久无响应。基准固定 `SingleThreaded: true`，稳定复现，但请求串行处理，这一点在挂载数字里体现。另有 3 次重试与会话 watchdog 兜底（本轮 0 次重试）。
- **首读**：会话开始到第一个返回 ≥1 字节的读。A 包含整次恢复；挂载口径包含挂载建立。挂载表中的「setup」单列 mount 就绪时间（`mountSetupUs`）。
- **缓存峰值**：每 100 ms 读缓存自身的 L2 字节计数，会话结束再加上 spool；A 用恢复目录大小。旧版「遍历缓存目录」的采样器已废弃。
- **落盘**：`diskFootprintBytes = 缓存 L2 峰值 + spool + 本会话 access journal`。
  - **B（`ModeOff`）不写 journal**：`access.Start` 在策略关闭时把状态目录置空，这是 `3dea4325` 的代码行为，因此 B 的 `journalSource=none-mode-off`、`journalBytes=0`，落盘 = 缓存 + spool。
  - **C 的 journal 是逐会话实测**：`journalSource=measured`，直接量 `state/journals/journal-<session>.jsonl` 的大小；cilium bulk 为 3 494 094 B。
  - A 无缓存无 journal，`journalSource=none`，落盘 = 恢复树。
- **fold**：`session.Close` 的耗时，发生在 `sessionMs` 采样之后。C 在这里把 journal fold 进模型（cilium bulk 41 ms），B 为 0。
- **planFiles**：自适应策略规划预取的文件数（C 的 bulk/locate 为 256，fix 为 2–3）；B 关闭策略，为 0。
- **dirLoads**：`vfs.FS.DirLoads()`，本次会话解码的 tree 对象数。A 恢复的是目录树本身，无此计数，报告为 n/a。
- **重复与缓存**：每组 3 次；每次会话从空 L1/L2 开始；C 的两次学习会话（`r0-s1`、`r0-s2`）不计入，缓存删除，学习状态复制给 C 的进程内与挂载会话。重复顺序按奇偶反转，减少单调整偏差。
- **离散度**：n=3 时按最近秩计算的 25/75 分位就是最小值与最大值，因此表里的 `range` 是极差（max−min），**不是四分位距**。
- **取数字节**：`FetchedBytes` 是去重后从源取出的字节，包含预取；A 的取数就是整份快照。

## 5. 结果

### 5.1 进程内（n=3，中位数）

cilium：

| 类别 | 组 | 首读（ms） | 会话（ms） | 取数 | 落盘（缓存+journal） | 命中 | 读 p50（ms） | fold（ms） | 目录解码 |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| locate | A | 32 730 | 33 016 | 202.8 MiB | 202.8 MiB | n/a | 0.1 | n/a | n/a |
| locate | B | 6.2 | 3 012 | 15.7 MiB | 15.7 MiB | 2% | 1.1 | 0 | 567 |
| locate | C | 92 | 3 254 | 15.7 MiB | 16.0 MiB（journal 0.30） | 5% | 1.3 | 19 | 567 |
| fix | A | 30 439 | 30 440 | 202.8 MiB | 202.8 MiB | n/a | 0.1 | n/a | n/a |
| fix | B | 5.3 | 9 | 0.2 MiB | 0.4 MiB | 62% | 0.0 | 0 | 3 |
| fix | C | 5.5 | 7 | 0.2 MiB | 0.4 MiB | 88% | 0.0 | 4 | 3 |
| bulk | A | 32 998 | 35 367 | 202.8 MiB | 202.8 MiB | n/a | 0.1 | n/a | n/a |
| bulk | B | 2 836 | 28 968 | 207.6 MiB | 207.6 MiB | 9% | 1.2 | 0 | 4 705 |
| bulk | C | 2 765 | 27 214 | 207.6 MiB | **210.9 MiB**（journal 3.33） | 9% | 1.1 | 41 | 4 705 |

agent-sandbox：

| 类别 | 组 | 首读（ms） | 会话（ms） | 取数 | 落盘（缓存+journal） | 命中 | 读 p50（ms） | fold（ms） | 目录解码 |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| locate | A | 2 774 | 2 821 | 19.9 MiB | 19.9 MiB | n/a | 0.1 | n/a | n/a |
| locate | B | 6.0 | 839 | 6.0 MiB | 6.0 MiB | 7% | 1.4 | 0 | 176 |
| locate | C | 110 | 687 | 6.0 MiB | 6.1 MiB（journal 0.07） | 18% | 1.1 | 13 | 176 |
| fix | A | 2 624 | 2 624 | 19.9 MiB | 19.9 MiB | n/a | 0.1 | n/a | n/a |
| fix | B | 5.3 | 8 | 13.2 KiB | 17.7 KiB | 50% | 0.1 | 0 | 3 |
| fix | C | 5.4 | 6 | 13.2 KiB | 18.1 KiB | 75% | 0.1 | 3 | 3 |
| bulk | A | 2 477 | 2 663 | 19.9 MiB | 19.9 MiB | n/a | 0.1 | n/a | n/a |
| bulk | B | 386 | 2 733 | 19.8 MiB | 19.8 MiB | 7% | 1.0 | 0 | 594 |
| bulk | C | 359 | 2 609 | 19.8 MiB | **20.1 MiB**（journal 0.30） | 10% | 1.0 | 18 | 594 |

会话极差（n=3，max−min）：cilium bulk A 3 347 ms、B 1 384 ms、C 2 804 ms；cilium locate B 603 ms、C 424 ms；agent-sandbox bulk A 114 ms、B 400 ms、C 296 ms。重复间偏差主要出现在 cilium bulk（±5%），与 virtiofs 写回抖动一致。

### 5.2 FUSE 挂载（n=3，中位数）

| 仓库 | 类别 | 组 | 首读（ms，含挂载） | 挂载建立（ms） | 会话（ms） | 读 p50（ms） | 任务 |
| --- | --- | --- | ---: | ---: | ---: | ---: | --- |
| agent-sandbox | locate | B | 9.8 | 5.3 | 922 | 1.5 | n/a |
| agent-sandbox | locate | C | 132 | 131 | 832 | 1.4 | n/a |
| agent-sandbox | fix | B | 9.6 | 4.9 | 13 | 0.1 | pass |
| agent-sandbox | fix | C | 9.3 | 7.9 | 11 | 0.1 | pass |
| agent-sandbox | bulk | B | 424 | 10.6 | 3 246 | 1.3 | n/a |
| agent-sandbox | bulk | C | 534 | 143 | 3 380 | 1.3 | n/a |
| cilium | locate | B | 14.8 | 8.4 | 4 023 | 1.5 | n/a |
| cilium | locate | C | 99.4 | 97.6 | 3 327 | 1.3 | n/a |
| cilium | fix | B | 10.1 | 4.6 | 16 | 0.1 | pass |
| cilium | fix | C | 10.2 | 8.1 | 13 | 0.1 | pass |
| cilium | bulk | B | 3 515 | 73 | 31 990 | 1.2 | n/a |
| cilium | bulk | C | 3 701 | 125 | 33 370 | 1.3 | n/a |

- 挂载建立已从旧版的约 3 s 降到毫秒级：B 为 5–10 ms（cilium bulk 为 66–79 ms，是打开本地 store 索引的成本），`vfs.Open` 不再解码整棵树，惰性解码推迟到第一次 list/open。cilium bulk 的 3.5 s 首读不是挂载，而是轨迹开头的目录 list（4 705 次解码）。
- C 的挂载建立为 98–143 ms，是它在 open 阶段构建计划与预取决策的成本；对应地，C 在挂载后到首读的间隔很小：locate/fix 为 0.8–3.0 ms，bulk 因为要先 list 目录，为 387 ms（agent-sandbox）/ 3.58 s（cilium）。
- 挂载比进程内慢：cilium bulk B +10.4%、C +22.6%；cilium locate B +33.6%、C +2.2%；agent-sandbox bulk B +18.8%、C +29.5%。FUSE 服务串行处理与内核路径是主要代价。

### 5.3 任务正确性

- 内容校验：`verify` 对每个仓库抽 40 个文件完整读取，A、进程内 B、挂载 B 三组全部 `pass`（agent-sandbox 46/46 次读，cilium 41/41 次读，`mismatches=0`，`readErrors=0`），见 `results/verify.csv`。
- 修复任务的 `go build`/`go test`：所有可执行任务均 `pass`。A（恢复目录）cilium 1.67–1.76 s、agent-sandbox 1.45–1.54 s；挂载 B cilium 3.33–3.71 s、C 3.39–3.61 s；agent-sandbox 挂载约 1.5–1.6 s。任务时间不计入 `sessionMs`。
- 进程内 B/C 没有可供 `go` 工具使用的 POSIX 路径，记为 `not-run-inprocess`，不参与通过率统计。
- 主矩阵 90 个会话与有界缓存 9 个会话全部 `readErrors=0`、`mismatches=0`，FUSE 重试 0 次。

### 5.4 分场景结论

- **定位（locate）**：收益来自「不再整份恢复，也不再整树解码」。cilium 首读 32.7 s → 6.2 ms（B），会话 33.0 s → 3.0 s（−90.9%），取数与落盘 15.7 MiB（−92.3%）。agent-sandbox 首读 2.77 s → 6.0 ms，会话 −70.3%。
- **修复（fix）**：cilium 首读 30.4 s → 5.3 ms，会话 30.4 s → 9 ms（任务另计 1.7–3.7 s）；agent-sandbox 2.62 s → 5.3 ms。挂载口径同样通过 `go build`/`go test`。
- **批量分析（bulk，T2）**：没有「按需」的空间——所有文件都要读一遍。cilium 上 B/C 会话快 18.1%/23.1%，但字节与落盘都没有下降（+2.4%/+4.0%）；agent-sandbox 上为 +2.6%/−2.0%。胜负取决于「写工作区再读回」与「写缓存 + journal」各自搬运了多少字节与系统调用，而不是按需层本身。
- **C 相对 B**：只在高重复占比时有小幅收益（agent-sandbox locate −18.1%、cilium bulk −6.1%）；在 cilium locate 上 C 反而慢 8.0%，因为 open 阶段做了计划与预取（挂载建立 98 ms vs 8 ms）。本次预取规模只有 0.07%，收益与代价都很小。

### 5.5 有界缓存：cilium bulk，L1/L2 同时降到 64 MiB（n=3）

| 组 | 首读（ms） | 会话（ms） | 取数 | 缓存峰值 | journal | 落盘 | 命中 | 读 p50 / p90（ms） |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| A（基线） | 30 186 | 32 646 | 202.8 MiB | 202.8 MiB | 0 | 202.8 MiB | n/a | 0.1 / 0.1 |
| B（64 MiB） | 3 182 | 36 982 | 207.6 MiB | 64.0 MiB | 0 | 64.0 MiB | 9% | 1.1 / 2.0 |
| C（64 MiB） | 2 408 | 46 311 | 207.6 MiB | 64.0 MiB | 3.34 MiB | 67.3 MiB | 9% | 1.1 / 2.8 |

- 相对 512/256 MiB 的默认配额：落盘 B 207.6 → 64.0 MiB（−69.2%），C 210.9 → 67.3 MiB（−68.1%）。
- A 基线在本次对照中重跑（32.6 s），与 §5.1 的 35.4 s 的差异属重复间波动，两组不混算。
- 代价：B 会话 29.0 → 37.0 s（+27.7%），C 27.2 → 46.3 s（+70.2%）；读 p90 从 1.3–1.4 ms 升到 2.0–2.8 ms。
- **归因限制**：该实验同时把 `memory-bytes`（L1）和 `cache-bytes`（L2）从 256/512 MiB 降到 64 MiB，不能把 +27.7%/+70.2% 归因于 L2 配额一个因素。单遍扫描没有重复读，L1 变小的直接影响应当有限，但没有单独跑「只降 L2」的对照，不能定量拆分。
- 机制解释（不是对照结论）：对象平均 4.7 KiB，64 MiB 只放得下约 1.4 万个（共 45 955 个），淘汰与 LRU 记账进入关键路径；C 的留存保护让可淘汰集合更小，因此在紧配额下反而比 B 慢 25.2%。
- 有界缓存在 T2 上以 28–70% 的会话时间换约 69% 的落盘；是否值得取决于配额与尾延迟要求。

## 6. 性能审计

### 6.1 方法

- CPU profile：cilium bulk 的 A/B 各 2 次会话，`pprof.StartCPUProfile` 覆盖 open + 重放，`go tool pprof -top`（flat 与 cum 两份）与按子系统归类的 `cpu-categories.csv` 在 `results/audit/`。
- IO 计数：会话前后读 `/proc/self/io`，记录 `rchar/wchar/read_bytes/write_bytes/syscr/syscw` 的增量（`scan-summary.csv`）。
- L2 校验成本：同一 bulk 轨迹，B 分别开/关 `VerifyDiskRead`（`l2-verify.csv`）。
- 预取：C 在 worker=1/2/4 下各跑一次，并按 `1,2,4` 与 `4,2,1` 两轮（`prefetch-sweep.csv`），每轮之间删缓存与 spool，模型重新学习。
- fold：单独跑 B/C 各一次，量 `session.Close` 与 journal 大小（`fold.csv`）。
- 每次会话后清理 cache/spool/restore/mount，避免上一次的 4.6 万次写回污染下一次。

### 6.2 发现

**A. 口径与测量修正（本版）**

1. 旧的「每 100 ms 遍历缓存目录」采样器会自己成为最大 CPU 热点，已改为读缓存计数器，本版沿用。
2. 旧报告的落盘漏算 journal，且 journal 大小是 `fe45959` 的 27.3 MiB；`3dea4325` 的紧凑 journal 只有 3.49 MB，B 则不写 journal。本版按代码行为分口径，并把 `journalSource` 写进 CSV。
3. 旧报告用「会话 ÷ 源文件数」比较 A 与 B 的每文件成本，但 B 写 45 955 个对象、A 写 26 162 个条目（21 456 文件 + 4 706 目录），分母不同，商不可比。该结论作废，T2 的成本解释改由 profile 的 `Syscall6` 与 IO 计数支撑。
4. n=3 的离散度一律报极差，不再称 IQR。

**B. T2 与全量恢复为什么同量级**

cilium bulk 的两次 profile（A 32.1/31.7 s，B 27.8/26.0 s）：

| 指标 | A（全量恢复） | B（按需 VFS） |
| --- | ---: | ---: |
| 会话 | 32.1 / 31.7 s | 27.8 / 26.0 s |
| rchar（read 系统调用字节） | 430.4 MB | 217.7 MB |
| wchar（write 系统调用字节） | 212.7 MB | 217.7 MB |
| write_bytes（块层） | 212.7 MB | 217.7 MB |
| 读 / 写系统调用次数 | 114 670 / 21 546 | 92 026 / 46 071 |
| 其中 `Syscall6` flat | 78.2% | 75.6% |
| 其中 sha256 flat | 4.6% | 4.4% |
| 其中 dir-walk flat | 0.35% | 0.75% |
| 其中 GC flat | 0.9% | 1.4% |

- A 的 rchar 是 B 的两倍：恢复时读一遍对象（212.7 MB），轨迹再按 64 KiB 块把恢复出来的文件读一遍（217.7 MB 请求）；B 只读一遍对象（217.7 MB），轨迹的读由 L1/L2 直接服务。
- A 写 26 162 个目录项（21 456 文件 + 4 706 目录），并对每个文件做 `chmod`/`chtimes`；B 写 45 955 个 L2 对象文件。两边 wchar 相近，但 B 的写系统调用次数是 A 的 2.1 倍（46 071 vs 21 546）。
- 本次 `write_bytes` 与 `wchar` 基本相等，说明回写落在会话计时窗口内（上一版为 0，是写回时机不同）。即便如此，本报告只把它当作「搬运量」证据，不据此推断磁盘带宽饱和。
- CPU 都系统调用密集（78.2% / 75.6%），不是 JSON 解码或 GC；差距在字节搬运量（A 约 643 MB，B 约 435 MB）与系统调用结构。
- 结构上的结论：T2 读全部数据，B 不存在「少读」的空间，只是把「写工作区再读回」换成「写缓存 + journal」。所以 T2 的胜负取决于两组各自动用了多少系统调用与字节搬运。

**C. 首读的构成：只解码被访问的目录**

- `vfs.Open` 本身不再递归加载整棵树（补丁 0010）。目录在第一次被 list，或第一次有文件路径穿过它时才解码，一次约 0.6 ms。
- cilium bulk 的轨迹开头 list 3 698 个目录，触发 4 705 次解码，首读 2.8 s；cilium locate 只解码 567 个目录，首读 6.2 ms；fix 只解码 3 个目录，首读 5.3 ms。
- 旧版 `fe45959` 的 `vfs.Open` 会一次性加载全部 4 706 个目录（约 2.9 s），这是 `final2` 中 locate/fix 首读约 2.9 s 的原因；`3dea4325` 把这段成本从「每次 open」移到「实际 list」，是本次首读从秒级降到毫秒级的直接原因。
- 结论：按需层对文件内容成立，对目录元数据现在是「按访问解码」；T2 仍然要解码全部目录，因此 bulk 的首读仍在 2.8 s 量级。

**D. 预取争抢：未证实，不能断言「不抢」**

- 双向 sweep，B 基线 24.7 s：C `fwd` 1/2/4 = 25.8/24.6/26.8 s，`rev` 4/2/1 = 25.8/24.8/25.8 s；读 p50 1.00–1.08 ms（B 为 1.005 ms）。
- 4 worker 比 2 worker 在 `fwd` 慢 8.9%（26 791 vs 24 604 ms）、在 `rev` 慢 3.9%（25 823 vs 24 847 ms）；1 worker 在反向轮为 25 843 ms。没有出现旧审计里 2.5 倍的劣化。
- 预取实际只做了 146–155 KB / 64–65 个文件，计划 256 个、丢弃 191–192 次、浪费 0，占 207.6 MiB 取数量的 0.07%。预取量太小，本身就不足以对前台造成可测影响，因此这个 sweep **无法回答「预取命中率高时是否抢槽位」**。
- C 另有一笔会话计时之外的账：`session.Close` 把 3.49 MB 的 journal fold 进模型，耗时 41 ms（B 为 0）。把它算进去，C 为 24.9 + 0.04 = 24.9 s，比 B 的 27.4 s 低 9.2%；本轮 C 的会话本身也更快，差值不是 fold 造成的。
- 能支持的结论只有两条：(1) 旧审计里 C 的 2.5 倍劣化不能复现，且可用测量污染解释；(2) 在本 trace 上预取规模不足以造成显著争抢。**不能**据此写「预取不抢占前台槽位」。

**E. L2 校验在 T2 冷会话里没有成本**

- 同一条 bulk 轨迹，B 开/关 `VerifyDiskRead`：24.66 s vs 26.57 s（开比关快 7.2%，方向与「校验有成本」相反，落在重复偏差内），两次 `L2Hits` 都是 0。冷缓存下每个对象都是 miss，校验路径根本不触发。
- profile 里约 4.5% 的 sha256 来自 `Local.Get` 对源对象的校验，A 与 B 都要付。因此「L2 校验降级」对 T2 的收益预期应为 0；它只可能改善 L2 命中率高的重复会话（T3），本轮没有测 T3。

**F. access journal 的写放大**

- `3dea4325` 在 `ModeOff` 下不写 journal：B 的落盘等于缓存 + spool。
- C 每次会话写一份紧凑 journal：cilium bulk 3 494 094 B（约为该会话落盘的 1.6%），agent-sandbox bulk 312 074 B，locate 74–320 KB，fix 为 0.4–330 KB。
- C 在 Close 时把它读回来 fold，额外 3.5 MB 读，耗时 41 ms（未计入会话时间）。
- 与 `fe45959` 的 27.3 MiB 相比，紧凑 journal 把 T2 的 journal 写放大降了约 87%；计入 journal 后 cilium bulk 的落盘仍比 A 高 4.0%（210.9 vs 202.8 MiB），但已从上一版的 +15.8% 收窄。

### 6.3 审计未测

- 远程 CAS / 网络 RTT 下的 T2：本环境没有对象存储，未测。
- 多线程 FUSE、内核请求队列深度、cgroup CPU 限流：userns 与容器内不可见，未测。
- 构建期 syscall 分布、W1/W2 合成基准在同一台机器上的复跑：未测。
- 预取命中率高的轨迹（T3 跨会话重复）下的争抢：未测。
- 只降 L2、不降 L1 的配额曲线：未测。

## 7. 一键复跑

评测代码版本：共享补丁包 `vfs-poc-20261217` 的补丁 0001–0012，重建后为 `3dea4325` / tree `eb473c72`。harness 本身未提交到任何分支，随本目录交付。远端分支 `poc/workspace-vfs-20261217` 的 HEAD 是 `36858b8`，**不含**补丁 0008–0012（惰性目录树、紧凑 journal、readdir 修复等），与本次评测代码不等价；因此本报告只声明 `3dea4325` 的性能，不声明分支 HEAD 的性能。

```bash
# 1. 从共享 bundle 还原评测提交
git clone /trae/shared/.../vfs-poc-20261217/poc-workspace-vfs-20261217.bundle /tmp/vfs-final
cd /tmp/vfs-final && git checkout 3dea4325   # tree eb473c72

# 2. 把 harness 放进评测树（模块用 replace ../.. 指向它）
cp -a <workspace>/poc/workspacevfs-rwbench /tmp/vfs-final/poc/

# 3. 运行
cd /tmp/vfs-final/poc/workspacevfs-rwbench
./run.sh
```

`run.sh` 会构建 `rwbench`、按需创建 `/dev/fuse`、跑 prepare/verify/矩阵/有界缓存/审计/fold/report，并在 `results/` 下生成 `raw.csv`、`summary.csv`、`report.md`、`report-bounded64.md`、`verify.csv` 与 `audit/`。可用环境变量裁出子集：

```bash
REPS=1 CLASSES=locate VARIANTS=B MODES=proc ./run.sh          # 快速冒烟
SKIP_PREPARE=1 SKIP_VERIFY=1 SKIP_BOUNDED=1 SKIP_AUDIT=1 ./run.sh
DATA=/workspace/wsvfs-rw RESULTS=$PWD/results RUN_ID=myrun ./run.sh
```

本轮实际使用的单步命令（`--results` 指向本模块 `results/`）：

```bash
rwbench prepare --repo-root /tmp/vfs-final --results results --snapshot-reps 3
rwbench verify  --repo-root /tmp/vfs-final --results results
rwbench run     --repo-root /tmp/vfs-final --results results --run-id final3 --reps 3 \
                --repos agent-sandbox,cilium --classes locate,fix,bulk --variants A,B,C --modes proc,mount
rwbench run     --repo-root /tmp/vfs-final --results results --run-id final3-bounded64 --reps 3 \
                --repos cilium --classes bulk --variants A,B,C --modes proc \
                --cache-bytes 67108864 --memory-bytes 67108864
rwbench audit   --repo-root /tmp/vfs-final --results results --repo cilium --class bulk --reps 2 --concurrency 1,2,4
rwbench fold    --repo-root /tmp/vfs-final --results results --repo cilium --class bulk
rwbench report  --repo-root /tmp/vfs-final --results results --run-id final3
rwbench report  --repo-root /tmp/vfs-final --results results --run-id final3-bounded64 \
                --out results/report-bounded64.md --summary results/summary-bounded64.csv
```

准备阶段会 clone cilium（约 416 MiB，缓存在 `$DATA/src`）并抽取工作区到 `$DATA/workspaces`，快照写入 `$DATA/stores`。所有运行数据在 `$DATA`（默认 `/workspace/wsvfs-rw`），交付物在 `results/`。Go 缓存必须指向 `/workspace`（`GOCACHE=/workspace/.cache/go-build`、`GOMODCACHE=/workspace/.cache/gomod`），否则 virtiofs 上的遍历会卡死。

## 8. 局限与未测

- **无集群**：没有 kubelet、容器运行时、KVM，S6 分片加载器、控制器、warm pool、真实网络与 cgroup 限流都未运行；本报告只覆盖单机 PoC 的文件层。
- **源是本地 CAS**：`store.OpenLocal` 在同一块 virtiofs 盘上，没有网络 RTT、没有对象存储吞吐上限。远程 CAS 下 B 的每对象一次取数会变成每对象一次往返，T2 可能显著慢于全量恢复；本环境无法验证。
- **页缓存未丢弃**：重复之间源对象与工作区仍在页缓存里，重复次数越多越偏乐观；`drop_caches` 在容器内不可用。绝对时间不是冷存储数字。
- **FUSE 单线程**：为避免 go-fuse reader 退光导致的挂起，挂载服务是串行的；多线程 FUSE 的吞吐未测。
- **FUSE 内核统计不可见**：userns 内拿不到 `/sys/fs/fuse` 的请求数/队列深度，无法给出内核侧排队时间。
- **进程内变体的任务**：B/C 进程内没有 POSIX 路径，`go build`/`go test` 只在 A 与挂载口径下验证。
- **cilium 未经独立复核**：独立复跑发生在上一版（`fe45959`）的数据集上；本版（`3dea4325`）数字由本 harness 单次完整运行产生，没有第二方重跑。
- **与旧版不可直接相减**：`final2` 的首读约 2.9 s 是 `fe45959` 的急加载行为；`3dea4325` 的毫秒级首读来自惰性树。两版之间的差异是代码变化，不能当作测量改进或回退。
- **有界缓存未做单变量对照**：64 MiB 实验同时下调 L1 与 L2，+27.7%/+70.2% 不能拆分到单一配额。
- **journal 口径**：B 不写 journal（代码行为）；C 为实测；A 无 journal。报告中的落盘已按此区分，不再统一按「缓存 + journal」外推。
- **未测项**：S6/集群、远程 CAS、多线程 FUSE、mmap 与 exec 虚拟文件（VFS 不支持）、cgroup 限流、只降 L2 的配额曲线、预取命中率高的轨迹（T3）、多会话并发的公平性。
- **单机噪声**：virtiofs 写回抖动使 cilium bulk 的重复间偏差达 ±5%，跨机器比较请以同机、同盘、同重复数为准。

## 9. 可用于优化决策 / 不可用于决策

**可用于优化决策**

| 结论 | 支撑数据 |
| --- | --- |
| 定位/修复类任务的首读与会话收益是两个数量级以上 | cilium locate 32.7 s → 6.2 ms、fix 30.4 s → 5.3 ms；agent-sandbox 2.6–2.8 s → 5–6 ms；verify 全通过 |
| 首读的元数据成本已从「每次 open 加载整树」变为「按访问解码」 | 目录解码 567（locate）/ 3（fix）/ 4 705（bulk），单目录约 0.6 ms |
| T2 全量扫描没有数量级收益，时间快 15–23%，字节与落盘不降 | cilium bulk 35.4 → 29.0/27.2 s；取数 +2.4%；落盘 +2.4%/+4.0% |
| T2 的瓶颈是系统调用与每对象搬运，不是 JSON/GC | `Syscall6` 78.2%/75.6%，sha256 约 4.5%，GC < 1.5% |
| C 的自适应在当前轨迹上收益有限，且 open 阶段有固定成本 | C vs B：bulk −6.1%、locate +8.0%；预取 0.07%；挂载 setup 98–143 ms |
| 64 MiB 有界缓存能把 T2 落盘压到约 1/3，代价是 28–70% 会话时间 | 落盘 207.6 → 64.0 MiB（B）、210.9 → 67.3 MiB（C）；会话 +27.7%/+70.2% |
| 紧凑 journal 把 T2 的 journal 写放大降低约 87% | 27.3 MiB（`fe45959`）→ 3.49 MB（`3dea4325`），占落盘 1.6% |

**不可用于决策**

| 结论 | 原因 |
| --- | --- |
| 「按需在 T2 上省磁盘」或「按需在 T2 上塌陷」 | 两者都不成立：cilium 落盘 +2.4%/+4.0%，时间是 −18.1%/−23.1% |
| 「B 的每文件成本是 A 的 X 倍」 | 分母不同（45 955 对象 vs 26 162 条目），商不可比；成本解释见 §6.2.B |
| 「C 不抢前台槽位」 | 预取仅 0.07%，sweep 无法回答高命中率场景；只能说「本轨迹上未观察到显著争抢」 |
| 「有界缓存的代价来自 L2 配额」 | L1 与 L2 同时下调，未做单变量对照 |
| 「分支 HEAD `36858b8` 的性能」 | 该提交不含补丁 0008–0012，与评测代码不等价 |
| 「集群 / S6 / 远程 CAS 下的表现」 | 本环境无集群、无对象存储，全部未测 |
| 「挂载路径与进程内路径可直接相加/混比」 | FUSE 串行处理，cilium bulk 挂载比进程内慢 10–23%，口径必须分开 |
| 「绝对时间可跨机器比较」 | 页缓存未丢弃，且宿主 I/O 抖动使 bulk 重复间偏差达 ±5% |

## 10. 交付物

| 内容 | 路径 |
| --- | --- |
| 一键 harness 与全部源码 | `poc/workspacevfs-rwbench/`（`run.sh`、`main.go`、`tracegen.go` 等） |
| 轨迹（JSONL + manifest） | `results/traces/{agent-sandbox,cilium}/{locate,fix,bulk,verify}.jsonl`、`*.json` |
| 原始结果 | `results/raw.csv`（90 个主矩阵会话 + 9 个 64 MiB 有界缓存会话；含 `foldMs`、`journalBytes`、`journalSource`、`diskFootprintBytes`、`dirLoads`）、`results/summary.csv`、`results/summary-bounded64.csv`、`results/verify.csv` |
| 报告 | `results/report.md`（自动表格）、`results/report-bounded64.md`、本文件 |
| 审计 | `results/audit/`（pprof 与 top/cum、`cpu-categories.csv`、`scan-summary.csv`、`prefetch-sweep.csv`、`l2-verify.csv`、`fold.csv`） |
| 评测代码快照 | `reference/workspacevfs/`（`3dea4325` 的 `poc/workspacevfs`，提交号见 `reference/COMMIT.txt`） |
| 归档 | `results/archive-final1/`、`results/archive-final2/`（旧采样器/旧代码口径，仅作对照，不用于结论） |

共享目录副本：`/trae/shared/agv2_6977cf4df093733066a5cdf75a84b33231042387/wsvfs-rwbench-final3/`（源码、轨迹、CSV、报告、审计、reference 快照）。
