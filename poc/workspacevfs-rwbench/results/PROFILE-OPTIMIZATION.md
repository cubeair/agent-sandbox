# Workspace VFS 性能画像与优化候选（tree `e01bf0d1`）

日期：2026-12-18
源码：`2350c619` / tree `e01bf0d17a1506b95a0a53caed9da633507d1938`（补丁 0001–0021）
环境：4 核配额（5 vCPU 可见，GOMAXPROCS=4）/ 8 GiB / 1.3 T 磁盘；`/dev/fuse` 由 `mknod` 恢复；无 KVM、无容器运行时。

本文只做两件事：给出证据，给出按收益/成本排序的候选。凡标“预期”的数字都是推断，不是实测。

## 0. 结论摘要

| # | 候选 | 实测证据 | 预期收益（推断） | 成本 | 风险 |
| --- | --- | --- | --- | --- | --- |
| 1 | 小对象打包 + 批量读（pack 文件替代每对象一个文件） | 单会话缓存写入 `syscw`：agent-sandbox 4.8k、cilium 46.2k；CPU 中 `rename` 15.2%、`CreateTemp` 10.6%、`Close` 12.8% | cilium B 会话 −10~20%（约 3–6 s）；agent-sandbox `rg` 扫描 −20~35% | M | 中：原子写、回收/压实、损坏恢复语义要重做 |
| 2 | `applyRetention` 改为批量接口 | W1 C 测量会话 `applyRetention` 中位 42.2 ms（[15.5, 557.9] ms） | C 首读 −30 ms 左右（约 −50%） | S | 低–中：`access.Core` 接口变更，需审计全部实现 |
| 3 | 冷启动计划复用已解码目录树，不再二次 `List` | W1 冷会话 `coldstart` 中位 62.1 ms（[42.2, 93.0] ms） | 首读 −40~50 ms | M | 中：Lister 与挂载树必须同源，否则计划漂移 |
| 4 | `buildPlan` / `loadModel` 异步或惰性 | `buildPlan` 中位 15.0 ms（[0, 55.9]）；`loadModel` 中位 2.2 ms（[0.6, 6.3]） | 首读再 −15~17 ms | S–M | 中：首次读需屏障，不能读到半成品计划 |
| 5 | 目录局部批量取数（受门控的 scan readahead） | 冷读单文件 p50 1.51 ms，源目录 0.11 ms（13.5×）；agent-sandbox `rg` 阶段 170→2775 ms | `rg` 阶段 −1.3~2.0 s；B 会话 −25~40%（可低于 A） | M | 中–高：浪费字节，必须限目录/限文件数并计量 |
| 6 | 读缓冲池 + 对象元数据缓存（少一次 JSON/hex/path 分配） | 分配量：agent-sandbox B 170.9 MB/会话，cilium 1.74 GB/会话；`readFileContents` 604 MB、JSON 57.6 MB、hex 31 MB、`ByteSliceFromString` 82 MB | 分配 −30~50%，GC CPU 随之下降 | S | 低：注意缓冲生命周期，勿跨并发复用 |
| 7 | 修正 `l2-verify` 实验（先制造 L2 命中再比较） | 两次实验 `l2hits=0`，且 on/off 差符号在两个仓库相反（4.6/2.7 s、3.5/3.7 s） | 无直接性能收益，避免错误结论 | S | 低 |
| 8 | 让 rwbench 的 core 实现 `Lister` | `coldstart` 在 rwbench 中恒为 1–2 µs、`coldPlanFiles=0`、prefetch 恒为 0 | 无直接收益，消除测量盲区 | S | 低 |
| 9 | 目录项/属性缓存（readdirplus 一类） | stat p50 1.31 µs（挂载）vs 2.11 µs（源）；readdir 47 µs vs 159 µs | 本环境无收益；元数据已不慢于源 | — | 低优先，不建议现在做 |
| 10 | 哈希加速 | `sha256` 仅占 CPU 3.5–3.6% | 上限 3–4%，且当前 L2 命中为 0 | — | 低优先 |

排序依据是“预期收益 ÷ 实现成本”，不是绝对收益。第 9、10 项列出来是为了明确“先别做”。

## 1. 启动开销：C/H 首读为什么比 B 高一个量级

证据：`results/profiles/bench-w1-start-trace.jsonl`（PoC 自带 `sandbox-workspace-vfs bench`，W1，scale 0.3，3 次重复，B/C/H 全 trace），`results/profiles/start-trace.jsonl` 与 `start-trace-mount.jsonl`（rwbench，proc 与 FUSE 两条路径）。

`Start` 的墙钟拆解（同一进程、逐阶段打点；打点补丁见 `profiles/starttrace-instrumentation.patch`，仅测量用，不属于交付代码）：

| 会话类型 | recorder | loadModel | coldstart | buildPlan | applyRetention | 合计（中位） |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| B（mode=off） | 0.029 ms | — | — | — | — | **约 0.03 ms** |
| C/H 冷会话（无快照模型） | 0.74 ms | 0.09 ms | **62.1 ms** [42.2, 93.0] | 0 | 0 | **约 63 ms** |
| C 测量会话（模型已存在） | 0.28 ms | 2.2 ms [0.6, 6.3] | 0.001 ms | 15.0 ms [0, 55.9] | **42.2 ms** [15.5, 557.9] | **约 60 ms** |

对应的首读中位数（同一批 W1 运行，`sessions.csv`）：

- B/T3：1.10 ms [0.70, 11.74]
- C/T3：51.66 ms [36.86, 69.07]
- H/T3：52.69 ms [2.73, 71.34]

结论：C 的启动开销不是模型解码（2 ms），而是 **retention 掩码逐文件调用 + 计划构建**；冷会话则是 **两层级目录遍历**。`applyRetention` 对每个文件调用一次 `Core.SetRetention`：中位 160 个文件耗时 42 ms，约 237 µs/文件；到 512 文件上限时出现 558 ms 的长尾（约 1.1 ms/文件）。这条长尾比中位数更值得处理，因为它在“热集较大”的真实会话里会先出现。

优化项与预期：

1. **批量 retention**：新增 `SetRetention(ctx, paths, grade)` 一次性设置，内核/缓存侧合并持久化。预期 42 ms → 5–10 ms（−30 ms 左右）。成本 S，风险低–中（接口变更）。
2. **复用挂载树做冷启动计划**：`collectTree` 通过 `Lister` 重新列两层层级；FUSE 适配器在挂载时已经解码过目录，复用同一份 entry（含 size/mtime）即可。预期 62 ms → 10–20 ms。成本 M，风险中（必须与快照元数据完全一致）。
3. **计划/模型异步**：`buildPlan` 15 ms、`loadModel` 2 ms 可以与挂载并行，在第一次数据读前设屏障。预期再省 15–17 ms。成本 S–M，风险中（屏障语义）。
4. **retention 落盘异步化**：558 ms 长尾更像同步写状态目录，建议批量合并后异步 flush，并在崩溃时允许重算。成本 M，风险中。

## 2. 小仓库变慢：agent-sandbox 的 +15% 不在哈希

证据：`results/raw-agent.csv`（3 次重复的中位数）、`profiles/agent-sandbox/`（CPU、alloc、syscall 计数）、`profiles/op-source.json` 与 `op-mount.json`。

agent session 分阶段中位数（A 全量恢复 vs B 按需挂载）：

| 阶段 | A | B | 差 |
| --- | ---: | ---: | ---: |
| explore | 143 ms | 550 ms | +407 ms |
| search（rg） | 170 ms | 2775 ms | **+2605 ms** |
| read | 2 ms | 3 ms | +1 ms |
| edit | 1 ms | 2 ms | +1 ms |
| verify（go build/test） | 1755 ms | 1846 ms | +91 ms |
| restore / mount | 2437 ms | 4.2 ms | — |
| session 合计 | 4504 ms | 5184 ms | **+15.1%** |

bulk trace 的进程内画像（`profiles/agent-sandbox/scan-summary.csv`）：A 3.36/3.57 s，B 3.39/3.55 s，首读 A 3.5 s vs B 0.49/0.56 s；`syscr` A 11.7k vs B 9.5k，`syscw` A 2.18k vs B 4.81k。B 的 CPU 里 `Syscall6` 占 76.5%，`store.Cache.Get` 累计 81%，`os.OpenFile` 25.9%、`os.ReadFile` 24.7%、`os.CreateTemp` 10.6%、`os.Rename` 8.2%；`sha256` 只占 3.5%。分配 170.9 MB/会话（A 43.5 MB），其中 `os.readFileContents` 49.8 MB、`vfsView.ReadAt` 约 27.8 MB（累计）、JSON 4.5 MB、hex 3 MB。

每 op 成本（agent-sandbox 快照，FUSE 挂载 vs 源目录；单位 µs，p50/p99）：

| 操作 | 挂载 | 源目录 | 说明 |
| --- | --- | --- | --- |
| stat | 1.3 / 3.0 | 2.3 / 5.0 | 挂载不慢 |
| lstat | 1.8 / 3.2 | 1.9 / 3.9 | 持平 |
| open（重复同一文件） | 28.4 / 58.4 | 65.5 / 320.3 | 挂载更快（源在 overlay/virtiofs 上） |
| open_once（300 个不同文件） | 49.3 / 223.7 | 79.3 / 120.1 | 持平到更快 |
| readdir（200 次） | 47.3 / 79.2 | 158.7 / 241.2 | 挂载更快 |
| read4k（页缓存命中） | 0.5 / 0.9 | 0.5 / 2.0 | 持平 |
| **read_once（300 个不同文件，open+read+close）** | **1513.8 / 6852.5** | **112.0 / 180.1** | **13.5×，问题在这里** |

结论：目录查找、属性、哈希都不是主因；`rg` 对每个文件做一次冷 `open+read+close`，而挂载上每次冷读 p50 1.5 ms（对象取回、spool 拷贝、页缓存填充），源目录 0.11 ms。2,640 个文件 × 约 1 ms 量级，正好对应 search 阶段多出的 2.6 s。

优化项：小对象打包 + 批量读（第 1 项）；目录局部 readahead（第 5 项，必须门控并记录浪费字节）；缓冲池与元数据缓存（第 6 项）。不做目录项缓存：实测元数据已不慢。

## 3. 大仓库：cilium 的剩余时间分布

证据：`profiles/cilium/scan-summary.csv`、`cpu-B-r1.top.txt`、`mem-B-r1.alloc.txt`、`prefetch-sweep.csv`、`l2-verify.csv`。

- bulk trace：A 36.3/43.1 s（首读 33.8/39.9 s，`restoreMs` 33.2/39.1 s）；B 31.8/27.9 s（首读 3.0/3.1 s），命中率 8.97%。
- 取回字节：B 212.7 MB → 写缓存 217.7 MB（按块取整，+2.3%）；`syscr` 92.1k、`syscw` 46.2k。
- CPU（B）：`Syscall6` 75.2%，`Cache.Get` 累计 85.3%，`os.ReadFile` 25.4%、`os.OpenFile` 18.7%、`os.Rename` 15.2%、`Close` 12.0%，`sha256` 3.6%。
- 分配（B）：1.74 GB/会话；`readFileContents` 604 MB、`osView.ReadAt` 443 MB（基准自身校验用）、`vfsView.ReadAt` 累计 363 MB、`ByteSliceFromString` 82 MB、JSON 57.6 MB、hex 31 MB。
- agent 矩阵：cilium A 44.9 s vs B 22.4 s（−50.1%）；B 的 search 3.46 s、verify 14.7 s 是剩余大头，restore 31.2 s 被省掉。

10% 级别的空间：

1. **对象打包**：46.2k 次缓存写对应 45,974 个对象文件，每个对象至少一次临时文件写 + rename。打包后 `syscw` 可降一个数量级，`rename` 的 15.2% CPU 基本消失。按 CPU 占比与系统调用结构推算，B 会话 −10~20%（3–6 s）是保守区间。
2. **缓冲与元数据复用**：分配 1.74 GB 主要来自“每个对象整文件读入 + 每层拷贝 + 每对象 JSON/hex/path 解析”。缓冲池 + 索引化元数据可望把分配压到 1 GB 量级，GC 与 `memmove` 同步下降。
3. **并发**：`prefetch-sweep.csv` 显示 workers=4 比 1 快约 4%（28.6 vs 29.9 s），但 `prefetchFiles=0`，说明预取从未启动，这 4% 只是顺序噪声。不要据此下“并发有效”的结论（见 §5）。

## 4. FUSE / NFS 每 op 成本：哪些不可避

FUSE 的内核路径是：VFS → fuse 内核模块 → `/dev/fuse` 读写 → 适配层 → `vfs.FS` → `store.Cache`（L1/L2/快照）。每次冷读至少包含一次内核–用户态往返、一次协议帧编解码和一次对象取回。

实测（同一快照，挂载 vs 源目录，p50）：

- 元数据：stat 1.3 µs、lstat 1.8 µs、open_once 49 µs、readdir 47 µs。这些已经与源目录持平或更快，**协议往返约 10–50 µs 量级，不是瓶颈**。
- 冷数据读：read_once 1.51 ms，其中协议部分只占几十 µs，其余是对象定位、读取、解压/拷贝与缓存写入。**可优化的是适配层与存储层，不是 FUSE 协议本身。**
- 页缓存命中后：read4k 0.5 µs，与本地文件相同。

因此不建议在协议层做文章（readdirplus、属性缓存等在当前实现下没有实测收益）；应把预算放在对象打包、批量取数与缓冲复用上。

NFS：**本轮没有测**。`ws-vfs-nfs` 的内核客户端挂载需要 CAP_SYS_ADMIN，而本沙箱只有用户命名空间；`/dev/fuse` 能手工恢复，内核 NFS 客户端不能。任何 NFS 每 op 数字都需要在具备真实挂载权限的机器上补测，本文不推断。

## 5. 口径、不能验证的部分

- 所有测量都是 tree `e01bf0d1` 上重新构建的二进制；runId：`prof-start-20261218`（proc）、`prof-start-mount`（FUSE/agent）、`prof-bench-Q4rmz7`（W1 合成）、`toolcheck-e01bf0d1`（工具验证）。
- 不预热、不特判 trace：trace 由固定种子生成，agent 脚本固定；每个 session 使用新的工作目录、缓存与 spool；audit 在每个 rep 之间清理会话目录。**但**本容器 `/proc/sys/vm/drop_caches` 只读，无法清页缓存；源目录的读可能偏热，挂载路径的页缓存随新挂载天然冷。表中同时给出 p50 与 p99，源路径的绝对值应视为偏乐观。
- `rwbench` 的 core 没有实现 `Lister`，所以 `coldstart` 恒被 `no_lister` 短路（1–2 µs），`prefetchFiles` 恒为 0。C 的预取扫描与 rwbench 里的冷启动数据**无效**；冷启动结论来自 PoC 自带 `sandbox-workspace-vfs bench`（其 core 实现了 `Lister`）。这本身是一个应修的测量盲区（候选 8）。
- `l2-verify.csv` 的 on/off 对比在 `l2hits=0` 时无法隔离哈希成本，且两个仓库的差值符号相反（agent-sandbox 3.55/3.67 s，cilium 32.0/26.9 s）。该实验结论作废，不用于任何优化排序（候选 7）。
- FUSE 适配层进程没有单独采集 CPU profile；§4 的“协议 vs 存储”划分来自端到端 syscall 延迟与适配层代码路径，属于推断，已在文中标注。
- 没有 `perf`/`strace`/`/usr/bin/time`，系统调用计数来自 `/proc/self/io`（`syscr`/`syscw`），只能到进程级。
- 无 gcc 时 `-race` 不可用，本轮未跑 race。

## 6. 复现命令

```console
# 构建（Go 缓存必须在 /workspace 下）
GOMODCACHE=/workspace/go-mod GOCACHE=/workspace/go-build \
  go build -o bin/rwbench ./poc/workspacevfs-rwbench
go build -o bin/sandbox-workspace-vfs ./cmd/sandbox-workspace-vfs

# 启动拆解（W1，3 次重复）
WSVFS_START_TRACE=$W/start-trace.jsonl bin/sandbox-workspace-vfs bench \
  --scale 0.3 --repeats 3 --variants B,C,H --workload W1 --trace all \
  --work "$W" --out "$W/reports"

# A/B CPU + alloc + syscall 画像
bin/rwbench audit --repo agent-sandbox --class bulk --reps 2 --concurrency 1,2,4 \
  --data /workspace/agent-bench/data --results <results>
bin/rwbench audit --repo cilium --class bulk --reps 2 --concurrency 1,2,4 \
  --data /workspace/agent-bench/data --results <results>

# 每 op 延迟（挂载 vs 源）
unshare -Urm bin/mountcheck-e01bf0d1 --store <store> --snapshot <id> \
  --mount <mnt> --spool <spool> --cache <cache> --result <json> -- \
  python3 opprobe.py . <out.json>
```

## 7. 证据索引

- `results/profiles/bench-w1-start-trace.jsonl`：W1 B/C/H 逐会话 Start 阶段耗时。
- `results/profiles/start-trace.jsonl`、`start-trace-mount.jsonl`：rwbench proc / FUSE 启动打点。
- `results/profiles/starttrace-instrumentation.patch`：测量补丁（仅打点）。
- `results/profiles/agent-sandbox/`、`results/profiles/cilium/`：`cpu-*.pprof`、`cpu-*.top.txt`、`cpu-*.cum.txt`、`mem-*.pprof`、`mem-*.alloc.txt`、`scan-summary.csv`、`l2-verify.csv`、`prefetch-sweep.csv`。
- `results/profiles/op-source.json`、`op-mount.json`、`opprobe.py`：每 op 延迟与探针脚本。
- `results/raw-agent.csv`、`results/summary-agent.csv`：agent 矩阵（含 `runId`/`pocCommit`/`pocTree`）。
- `results/toolcheck/client_golang/`：18 项工具验证（单一 run `toolcheck-e01bf0d1`）。
