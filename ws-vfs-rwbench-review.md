# Workspace VFS 真实基准（wsvfs-rwbench final2）独立评审

- 评审对象：`/workspace/agent-sandbox-gu48wxr8/poc/workspacevfs-rwbench/`（本沙箱不存在该路径，实际评审共享副本 `/trae/shared/agv2_6977cf4df093733066a5cdf75a84b33231042387/wsvfs-rwbench-final2/`，下称"交付副本"）
- 评审方式：只读审查 + 独立重算 + 抽样复跑；未修改交付代码
- 评审日期：2026-12-17

## 0. 结论

**有条件通过（结论层面：有条件可信）。**

- **可信的部分**：快照构建、轨迹、确定性计数完全可复现；时间量级与相对结论可复现；"首读被整树元数据主导"、"T2 无数量级收益"、"L2 校验在冷 T2 无成本"、"journal 写放大"这几条有直接证据支撑。
- **不可直接采用的部分**：报告中有 3 处表述会直接误导优化决策（§0.2"没有收益"与 −17% 自相矛盾；磁盘峰值口径漏掉 journal；"每文件 1.4–1.7 ms 固定开销"是派生指标而非实测），另有 bounded64 双变量、C@4 结论、IQR 命名等 17 项问题（见 §5）。
- 因此：**数字可以作为"方向性输入"，但不能作为"定稿决策表"直接引用**；修正 §5 的阻塞项后可升级为"可信"。

复跑结果：在另一台沙箱上用同一 PoC 源码重建 `rwbench`，重建出的快照 ID、对象数、轨迹文件与交付副本**逐字节一致**；agent-sandbox 全矩阵（proc，3 次重复）与 cilium locate/bulk 的时间偏差在 −9.7%～+7.3%，关键比值（如 locate B−A −59% vs −60%、cilium bulk B−A −17.4% vs −15.2%）复现。详见 §4。

## 1. 范围、环境与未验证项

| 项目 | 状态 |
| --- | --- |
| 交付副本完整性 | 源码 20 个文件 + results/（raw、summary、verify、audit、traces、archive-final1）齐全 |
| 交付副本与报告引用路径 | 报告写的 `/workspace/agent-sandbox-gu48wxr8/...` 在本沙箱不存在；只能审共享副本 |
| PoC 源码 | 从 `poc/workspace-vfs-20261217` 浅克隆获得，HEAD `36858b8`；报告写 `fe45959`，**不一致**（见 F17） |
| 本沙箱能力 | 5 vCPU / 9 GiB / virtiofs；无 `/dev/fuse`、无 Kubernetes、无 gcc（不能 `-race`） |
| 已复跑 | 快照构建 + 轨迹生成 + agent-sandbox proc 矩阵（A/B/C × locate/fix/bulk × 3 次）+ verify；cilium locate/bulk（A/B/C，1 次） |
| 未复跑（明确标注未验证） | mount/FUSE 口径（无 `/dev/fuse`）；audit（pprof/sweep/fold）；bounded64；macOS 实机；`-race`；集群与 S6；cgroup 限流；mmap/exec；W1/W2 同机复跑 |

复跑用的临时副本只做了一处改动：把 `repos.go` 的仓库列表裁成单仓库，避免第二次 clone cilium；交付副本未动。

## 2. 方法学审查

### 2.1 可比性

两组仓库（agent-sandbox 19.9 MiB / 2 110 文件；cilium 202.8 MiB / 21 456 文件）的**构建与录制路径是同一套代码**，固定 commit、固定 seed `20261217`、`git archive` 抽取（无 `.git`），快照构建 3 次、每次新 store（`workspace.go:172-205`）。这一层没有发现可比性问题。

但两组**任务形状并不等价**，报告把它们并列时容易误读：

- `locate`：cilium 只 grep `pkg/`（2 351 个 .go，14.9 MiB），agent-sandbox grep 全树（519 个 .go，5.8 MiB）（`repos.go:26-54`，`tracegen.go:151-246`）。
- 因此 A（全量恢复 202.8 MiB）与 B（只碰 `pkg`）的差距里，同时包含"按需 vs 全量"和"只 grep 子树"两个因素；报告 §5.4 的 34 s→2.9 s 是两者叠加的结果，不能单独归因于按需层。

### 2.2 重复、中位数与离散度

- 主矩阵 30 组 × 3 次 = 90 行；我用 raw.csv 独立重算 `summary.csv`，30 组的 median/min/max/p50/p90/IQR **全部一致（0 处偏差）**。
- 奇偶反转顺序确实执行了（`run.go:103-106`；raw 中 rep1 = A,B,C、rep2 = C,B,A）。
- **"IQR" 在 n=3 时等于 max−min**：`util.go:88-107` 的最近秩四分位在 n=3 时取第 1、3 个样本，`IQR = max − min`；`util.go:129-141` 的 p90 在 n=3 时也等于 max。报告 §5.1 把 cilium bulk A 的 791 ms 称为 IQR，实际是极差。数值没错，**命名会让人高估统计含义**（F8）。
- §2 写"重复间偏差 <4%"：agent-sandbox 构建 2 744/2 947/2 910 ms，`(max−min)/median = 7.0%`，`max/min = 7.4%`，**该句不成立**（F7）。

### 2.3 缓存清理与 seed

- 每个会话前删 cache/state/spool（`run.go:187-200`），会话后删 cache/spool/restore/mnt（`run.go:283-288`）；A 的 restore 目录每次 `RemoveAll` 后重建（`runproc.go:194-207`）。
- C 的学习会话按 rep 独立重建、缓存删除、状态目录复制（`run.go:239-279`）。这一点做得比旧版好。
- 页面缓存未丢弃（`--drop-caches` 未开），报告 §1/§8 已披露；复跑时同样条件。
- **未披露的偏置**：C 的两次学习会话（cilium bulk 约 60 s）紧挨着 C 的测量会话，且学习会话的 45 k 个 L2 写入刚被删除；A/B 的测量前没有等价热身。报告只说了"学习会话不计入"，没说它们对下一次测量的页缓存/回写状态的影响。

### 2.4 测量工具自身开销

采样器已改为读 `CacheStats.L2Bytes`（`runproc.go:298-348`），不再遍历 46 k 个缓存文件；profile 中 `filepath.walkDir`/`unixDirent.Info` 已不再是热点（final2 的 B top 里 Syscall6 61.4%，无 walkDir）。**这一修复属实**。

但旧数字的原始产物没有保留：`results/audit/` 已被 final2 覆盖，`archive-final1/` 只有 raw/summary/report，没有旧 pprof、旧 sweep CSV。因此"旧 C@4=78 s"和"旧 B CPU 7.5 s"**无法复核**（F6）。我用 final1/final2 的矩阵交叉验证：cilium A 漂移 −0.4%～+5.2%，B bulk −4.0%，C bulk −7.0%；只能说明"方向与采样器污染一致"，不能证明它是唯一原因（报告本身也归因于采样器 + 未清理两个原因）。

### 2.5 其它方法学问题

- **A 的"取对象数"是推断**：raw.csv 中 A 的 `fetchedObjects=0`（未埋点），报告 §0.3/§6.2B 说"A 也要取出 45 956 个对象"，是从 `rchar≈430 MB` 反推。结论大概率对，但应标注为推断（F11）。
- **write_bytes=0**（`audit/scan-summary.csv`）：A/B 会话内没有任何字节真正到达块层，所有写都在页缓存里。报告 §6.2B 说"受 virtiofs 写带宽支配"与实测 IO 计数不符；真实瓶颈是页缓存拷贝 + 每对象系统调用。到真实节点（配额、脏页回写、fsync）排名可能变化（F13）。
- **磁盘峰值是逻辑字节**：`runproc.go:332-340` 只取 `L2Bytes`，再加 spool；不含 journal，也不含文件系统块/inode 开销。46 k 个小文件在真实文件系统上的占用会明显高于 207.6 MiB（F2、F12）。
- **mountSetup 包含 readTrace**：挂载口径的"建立"从会话 start 起算，包含 47 832 行 JSON 解析与 `openPolicyView`（`fuse.go:142-204`），不能全部记到 `vfs.Open` 头上（F19）。
- **FUSE 重试机制会隐藏失败**：`fuse.go:74-92` 最多重试 3 次，只有成功的一轮进 raw；本次 log 无 `fuse:` 行（重试 0 次成立），但报告没有把"尝试次数"写进 raw（F14）。

## 3. 报告数字与原始数据的一致性

我逐条核对了 §0/§5 的关键数字，**算术基本正确**，发现以下偏差：

| 报告位置 | 报告写法 | 原始数据 | 判定 |
| --- | --- | --- | --- |
| §2 第 41 行 | 构建"重复间偏差 <4%" | agent-sandbox 极差 7.0%（max/min 7.4%） | **错** |
| §0.2 第 13 行 | "没有塌陷，也没有收益"，同句 B 快 17.4% | 29 796 vs 36 077 = −17.4%，两组区间不重叠 | **自相矛盾** |
| §5.4 第 142 行 | C 相对 B：bulk −1.7% | 29 232/29 796 = −1.9% | 小偏差 |
| §3 第 54 行 | cilium bulk "涉及文件 25 154" | 21 456 文件 + 3 698 个目录（`tracegen.go:112-126` 把 list 路径也计入） | **口径错** |
| §5.1 第 109 行 | "会话 IQR" | n=3 时等于极差 | 命名错 |
| §0.3 第 14 行 | A 也取 45 956 个对象 | A 的 fetchedObjects=0，靠 rchar 反推 | 未标注推断 |
| §5.1 表 | cilium bulk A 会话 36 077、B 29 796 | 与 raw 一致 | 对 |
| §5.1 表 | agent-sandbox 全部 | 与 raw 一致 | 对 |
| §5.2 表 | mount 全部 | 与 raw 一致 | 对 |
| §5.5 表 | bounded64 全部 | 与 raw 一致 | 对 |
| §6.2B 表 | rchar/wchar/syscr/syscw | 与 scan-summary 一致 | 对 |
| §6.2C 第 195 行 | 4 706 个 tree 对象 ≈ 2.93–3.04 s | mountSetup 2.87–3.27 s，firstReadAfterMount 5–48 ms（locate） | 方向对，归因不精确 |
| §6.2D 第 201 行 | worker 增加"没有单调劣化" | fwd 1/2/4 = 29 784/29 011/29 600；rev 4/2/1 = 30 575/29 541/29 458 | **选择性表述** |
| §6.2F 第 213 行 | journal 28.6 MB | fold.csv 28 579 958 B，47 832 条 ≈ 597.5 B/条 | 对 |

补充：90 个会话 `readErrors=0` 是**构造事实**——读到错误即中止（`runproc.go:414-417`），不会写行；`mismatches=0` 只覆盖每会话前 32 个读（`runproc.go:447-478`），cilium bulk 的 22 677 个读里只有 32 个被逐字节比对（0.14%）。verify 覆盖 A 与 B（proc/mount），**未覆盖 C**（`verify.go:81-83`）。

## 4. 可复现性抽样（本次实测）

环境：本沙箱 5 vCPU / 9 GiB / virtiofs，Go 1.27.4；从 `poc/workspace-vfs-20261217` 取 PoC 源码，把交付的 harness 原样拷入后构建。命令（临时目录，未改交付代码）：

```bash
rwbench prepare --repo-root <poc 树> --data /tmp/wsvfs-data --results /tmp/wsvfs-results --snapshot-reps 3
rwbench run --run-id repro1 --reps 3 --repos agent-sandbox --classes locate,fix,bulk --variants A,B,C --modes proc
rwbench prepare ...（仅 cilium）--snapshot-reps 1
rwbench run --run-id repro-cilium --reps 1 --repos cilium --classes locate,bulk --variants A,B,C --modes proc
```

### 4.1 确定性部分：完全复现

| 项目 | 交付副本 | 本次重建 |
| --- | --- | --- |
| agent-sandbox 快照 ID | `dbf5c62e…` | `dbf5c62e…`（相同） |
| agent-sandbox objects / bytes | 4 705 / 20 724 593 | 4 705 / 20 724 593 |
| cilium 快照 ID | `8ab37721…` | `8ab37721…`（相同） |
| cilium objects / bytes | 45 957 / 217 659 615 | 45 957 / 217 659 615 |
| 轨迹文件 | — | 6 个 JSONL 与交付副本 `diff` **逐字节相同** |
| fetched bytes / hit ratio / disk peak | — | 与交付副本逐项相同（如 cilium B bulk 0.0897、217 659 569） |

快照构建耗时：agent-sandbox 2 612/2 691/2 630 ms（交付 2 744/2 947/2 910），cilium 25 894 ms（交付 26 220–27 267），同量级。

### 4.2 时间数字：agent-sandbox proc（中位数，3 次）

| 类别 | 组 | 交付 (ms) | 本次 (ms) | 偏差 |
| --- | --- | ---: | ---: | ---: |
| locate | A | 2 794 | 2 578 | −7.7% |
| locate | B | 1 142 | 1 031 | −9.7% |
| locate | C | 1 033 | 938 | −9.2% |
| fix | A | 2 587 | 2 556 | −1.2% |
| fix | B | 411 | 441 | +7.3% |
| fix | C | 407 | 388 | −4.7% |
| bulk | A | 2 924 | 2 728 | −6.7% |
| bulk | B | 3 124 | 3 009 | −3.7% |
| bulk | C | 3 070 | 2 939 | −4.3% |

关键比值：locate B−A −59.1% → **−60.0%**；locate C−B −9.5% → **−9.0%**；fix B−A −84.1% → **−82.7%**；bulk B−A +6.8% → **+10.3%**；bulk C−A +5.0% → **+7.7%**。方向全部一致；bulk 的"小仓库 B 略慢"在第二台机器上复现且幅度更大，说明它不是单纯噪声。

### 4.3 时间数字：cilium（1 次）

| 类别 | 组 | 交付会话 (ms) | 本次 (ms) | 交付首读 (ms) | 本次首读 (ms) |
| --- | --- | ---: | ---: | ---: | ---: |
| locate | A | 34 714 | 31 736 | 34 412 | 31 445 |
| locate | B | 6 032 | 5 560 | 2 986 | 2 801 |
| locate | C | 6 062 | 5 644 | 2 956 | 2 823 |
| bulk | A | 36 077 | 34 229 | 33 577 | 31 794 |
| bulk | B | 29 796 | 29 026 | 2 931 | 2 950 |
| bulk | C | 29 232 | 28 503 | 2 897 | 2 799 |

bulk B−A：交付 −17.4%，本次 **−15.2%**；C−A：−19.0% → **−16.7%**。locate 首读 A/B：交付 11.5×，本次 **11.2×**。单次测量，不能当统计结论，但足以说明**量级和方向真实**。

### 4.4 复跑未覆盖的环节

- mount/FUSE：本沙箱无 `/dev/fuse`，未复跑，**未验证**。
- audit（pprof、prefetch sweep、fold、L2 verify）：未复跑，**未验证**；只能做源码与 CSV 的交叉核对。
- bounded64：未复跑，**未验证**。

## 5. 发现的问题

严重度：阻塞 = 会让优化决策得出错误结论；高 = 结论需要收窄；中 = 数据/口径不严谨；低 = 表述与工程卫生。

**F1（阻塞，表述自相矛盾）** `REPORT.md:13` 写"没有塌陷，也没有收益"，同一句给出 B 快 17.4%、C 快 19.0%，且 A/B 两组 3 次的区间不重叠（A 35 907–36 698，B 29 176–30 786）。我复跑也是 −15.2%。应改为"没有数量级收益；本机时间上 B/C 快 15–19%，但字节与落盘量没有下降"。

**F2（阻塞，口径不完整）** 磁盘峰值只统计 L2 + spool（`runproc.go:144-169`、`runproc.go:332-340`），不含 access journal。fold.csv 给出 B 会话写 28 579 958 B journal；把它算进去，B/C 的落盘量约 246 MB，而 A 是 202.8 MB，即 **B/C 比 A 多约 16%**，与报告 §0.6/§5.1 的"207.6 vs 202.8，没有节省"给人的印象不同（"没有节省"字面成立，但少了"反而更多"）。§6.2F 自己又说 journal 是 13% 写放大，两节口径没有打通。

**F3（阻塞，派生指标当实测）** §6.2B 第 190 行的"每文件成本 A 1.73 ms / B 1.37 ms"是"会话时长 ÷ 21 456 个源文件"。B 实际写的是 45 956 个对象（chunk + file object + tree），按对象是 0.64 ms/对象；A 写 26 162 个条目（21 456 文件 + 4 706 目录），按条目是 1.42 ms/条目。两者不是同一分母，"都在 1.4–1.7 ms/文件"是分母选择造成的巧合，不能据此得出"每文件固定开销主导"的因果结论。可支持的表述是：profile 显示 A/B 的 Syscall6 flat 分别为 77.6%/61.4%，T2 由"每条目系统调用"支配。

**F4（高，双变量）** bounded64 用 `--cache-bytes 64MiB --memory-bytes 64MiB`（`run.sh:73-78`），同时缩小了 L2 与 L1；主矩阵是 512 MiB L2 + 256 MiB L1。+49%/+77% 不能归因于"L2 配额"单一变量。另外 64 MiB 峰值同样不含 journal（+28.6 MB），也不是物理占用。

**F5（高，过度断言）** "C 不抢前台槽位"（§0.5、§6.2D）。sweep 中 4 worker 在两个顺序都是最慢：fwd 29 600（1 worker 29 784）、rev 30 575（rev 末位 1 worker 29 458）；rev 顺序随 worker 减少单调变快。报告只强调 fwd"非单调"。更关键的是预取只做了 146 KB / 64 个文件（占取数 0.07%），这个实验对"抢占"几乎没有检验力。应写成"本轨迹下预取几乎未发生，无法判断抢占；4 worker 有约 2–4% 的弱负信号"。

**F6（中，证据缺失）** 旧的 C@4=78.3 s、旧 B CPU 7.5 s 的原始 pprof/sweep 已被 final2 覆盖，交付里没有对应文件；final1 的矩阵只能给出 B bulk −4.0%、C bulk −7.0%、A +0.4%～+5.2% 的漂移。因此"旧数字可用测量污染解释"是**合理但未复核**的解释；且报告归因是"采样器 + 未清理"两个原因，不是单独的"采样器假象"。

**F7（中，数字错误）** §2 第 41 行"重复间偏差 <4%"与 agent-sandbox 的 2 744/2 947/2 910 ms 不符（7.0%）。

**F8（中，命名）** n=3 时 `IQR = max − min`、`p90 = max`（`util.go:88-107`、`util.go:129-141`）。§5.1 的"IQR"应改为"极差"。

**F9（中，小偏差）** §5.4 "bulk −1.7%"应为 −1.9%（29 232/29 796）。

**F10（中，轨迹描述）** §3 的"涉及文件"把目录也算进去（`tracegen.go:112-126`）；且 bulk 只 list 了"直接含普通文件的目录"（`tracegen.go:296-330`）：cilium 3 698/4 706、agent-sandbox 530/594（各有 1 次根目录 list），与规则"list every directory"不符。对 A/B 影响相同，不改变对比，但轨迹不是它声称的全目录遍历。

**F11（中，推断未标注）** A 的对象数没有埋点（raw 中 fetchedObjects=0），A=45 956 个对象是 rchar 反推。

**F12（中，物理量缺失）** "磁盘峰值"是 L2 逻辑字节；46 k 个小文件的 inode/块开销未计入。"64.0 MiB"不能当物理峰值引用。

**F13（中，归因与 IO 计数冲突）** `write_bytes=0`，会话内没有真正落块层；"写带宽"不是本实验的约束，页缓存与系统调用才是。真实磁盘/配额下结论可能变化。

**F14（中，机制）** FUSE 会话最多重试 3 次（`fuse.go:74-92`），失败轮不进 raw，也没有尝试次数字段；本次 0 次重试（log 无 `fuse:` 行）成立，但机制本身会隐藏不稳定。

**F15（低，校验范围）** verify 不覆盖 C（`verify.go:81-83`）；`readErrors=0` 是构造事实（读错即中止）。

**F16（低，抽样深度）** 每会话只校验前 32 个读（`runproc.go:447-478`），cilium bulk 覆盖率 0.14%。

**F17（低，可交付性）** 报告 §7/§9 说 harness 在 `poc/workspacevfs-rwbench/`，但 PoC 分支 `36858b8`（报告写 `fe45959`）里没有该目录，`run.sh` 只存在于共享副本。`run.sh` 的 `REPOS` 也不作用于 `prepare`（`run.sh:59-62`），按文档裁子集仍会 clone cilium。

**F18（低，元数据）** `run-meta-*.json` 的 `startedAt` 实际在 run 结束时写入（`run.go:137-159`），字段名误导。

**F19（低，归因不精确）** mount 的 `mountSetupUs` 含 readTrace 和 `openPolicyView`（`fuse.go:142-204`）；"挂载建立就是 vfs.Open"只能靠 `firstReadAfterMount` 很小来推断，没有单独计时。

**F20（低，可读性）** 两仓库 locate 负载形状不同（只 grep `pkg` vs 全树），§0 并列两个加速比容易让读者跨仓库比较。

## 6. 审计结论逐条判定

| 结论 | 判定 | 依据 |
| --- | --- | --- |
| 采样器污染已修复 | **成立** | 采样器读 `CacheStats`（`runproc.go:298-348`）；profile 无 walkDir；旧数字缺失（F6） |
| T2 与全量恢复同量级 | **成立（但"没有收益"表述错）** | 36.1 vs 29.8 s；复跑 34.2 vs 29.0 s；差 15–17%，同量级 |
| 原因：对象数 + 字节搬运 | **成立** | rchar 430.4 vs 217.7 MB；wchar 212.7 vs 246.3 MB；syscw 21 540 vs 46 712 |
| 原因：每文件 1.4–1.7 ms 固定开销 | **不成立（派生指标）** | 分母混用文件/对象，见 F3 |
| 旧合成 W1"慢 46%"不可复现 | **成立（但解释是推测）** | 报告明确"未重跑"；"那台机器写盘更快"无证据，且与本机 write_bytes=0 的事实不吻合 |
| C 不抢前台槽位 | **不成立（证据不足）** | 4 worker 两轮都最慢；预取仅 0.07%，实验无检验力 |
| 首读大头是元数据（≈2.9 s / 4 706 目录） | **成立（归因略粗）** | `vfs.Open` 递归 `loadTree`（PoC `vfs/fs.go:190-231`）；mountSetup≈2.9 s 而 firstReadAfterMount 5–48 ms |
| L2 校验冷 T2 无成本 | **成立** | l2Hits=0；校验只在 L2 命中时执行（PoC `store/cache.go:147-156`） |
| journal 28.6 MB / 13% 写放大 | **成立** | fold.csv 28 579 958 B；28.6/217.7=13.1% |
| 64 MiB 有界缓存的代价 | **方向成立，数字不可归因** | 双变量（F4）；峰值口径（F2/F12） |

## 7. 不能从这组数据推出的结论

1. **远程 CAS / 网络 RTT 下的 T2**：源是本地 `store.OpenLocal`，没有往返、没有对象存储吞吐上限。
2. **集群 / kubelet / S6 分片加载 / warm pool**：完全未运行。
3. **多线程 FUSE / 内核队列深度**：挂载是 `SingleThreaded`，且 userns 内看不到 `/sys/fs/fuse`。
4. **cgroup CPU 限流**：GOMAXPROCS=4 只是软约束，没有 CPU quota 实验。
5. **mmap / exec**：PoC 不支持，未测。
6. **W1/W2 同机复跑**：未做，"慢 46%"既没被证实也没被证伪。
7. **跨机器绝对时间**：virtiofs、页缓存热、无 `drop_caches`；报告 §8 已声明，引用时必须带上。
8. **物理磁盘占用/磁盘配额结论**：峰值是逻辑字节，`write_bytes=0`。
9. **"预取不会抢占前台"**：本轨迹预取几乎未发生。
10. **长期/重复会话的收益（T3）**：本轮是冷启动口径，C 的命中率 9% 左右，重复会话未测。

## 8. 可以直接用于优化决策的数字

- **首读被目录元数据支配**：cilium `vfs.Open` ≈2.9 s（4 706 个 tree 对象，约 0.62 ms/目录），agent-sandbox ≈0.42 s（594 目录）。这条有 `loadTree` 源码 + mountSetup/firstReadAfterMount 互证，**可用于支持"惰性树加载/目录项缓存"的优先级**（但收益上限是推断，需实现后实测）。
- **局部访问收益**：cilium locate 首读 34.4 s → 2.8–3.0 s（复跑 11.2×），agent-sandbox 2.7 s → 0.41–0.45 s；取数字节降到实际访问量。**方向可用**，绝对倍数限本机。
- **T2 没有数量级收益**：B 取数 ≈ A 的 1.02×，落盘 ≈ A 的 1.02×（不含 journal）或 +16%（含 journal）。**可用于否定"按需能显著降低全量扫描成本"的预期**。
- **L2 校验在冷扫描无成本**：机制清晰（0 命中），**可用于把"校验降级"从 T2 优化项里去掉**。
- **journal 写放大 13%**：若默认开启 journal，需要滚动/压缩；**可直接作为工程项**。
- **有界缓存以延迟换峰值**：64 MiB 逻辑峰值换来 B +49%、C +77% 会话时间（双变量，幅度不可移植），**可用于"不要只按峰值选配额"的定性论证**。

**不可用于决策**：任何绝对时间；"每文件 1.4–1.7 ms"常数；"C 不抢槽位"；"W1 慢 46%"的归因；"64 MiB 峰值"作为物理占用；mount 数字作为多线程 FUSE 预期。

## 9. 建议改进项（按优先级）

1. 修正 §0.2 的"没有收益"表述，统一为"时间 −15～19%，字节/落盘无下降（含 journal 反而 +16%）"。
2. 把 access journal 计入磁盘峰值（至少单列一列 `journalBytes`），并区分"逻辑字节"和"块/inode 占用"；如能拿到 `stat` 的 `Blocks`，补一列物理占用。
3. 删除或改写"每文件 1.4–1.7 ms"；改为"每对象/每条目系统调用成本"，并给出 A/B 的实际条目数（26 162 vs 45 956）。
4. bounded64 拆成两个实验：只降 L2（L1 保持 256 MiB）与只降 L1，或至少标注双变量。
5. C@4 结论收窄为"本轨迹预取量 0.07%，无法判断抢占；4 worker 有 2–4% 弱负信号"，并补一条"预取启用但被限流"的对照。
6. 保留旧审计产物（pprof、sweep CSV）到 `archive-final1/audit/`，让"旧数字被污染"可复核。
7. n=3 时不叫 IQR，改"min–max/极差"；或把重复数提到 5 次再报四分位。
8. 修正"<4%"与"−1.7%"两处算术；"涉及文件"改为"文件 + 目录"；bulk 轨迹补上"只 list 含文件的目录"的说明，或真的 list 全部目录。
9. 给 A 补 `fetchedObjects` 埋点，或在报告里标注"A 的对象数为 rchar 反推"。
10. 把 harness 提交到 PoC 分支（或单独 PR），`run.sh` 支持 `prepare` 的 `REPOS` 子集；把"是否重试/尝试次数"写进 raw。
11. verify 增加 C，并把每会话内容校验从 32 个读提高到覆盖所有唯一文件的首块（或按比例抽样并报告覆盖率）。
12. `run-meta` 的 `startedAt` 改名或记录真实开始时间。

## 10. 复核材料

- 交付副本：`/trae/shared/agv2_6977cf4df093733066a5cdf75a84b33231042387/wsvfs-rwbench-final2/`
- 本次复跑产物（临时，未交付）：`/tmp/wsvfs-results/`、`/tmp/wsvfs-results-cilium/`
- 复跑用源码：`/tmp/poc-src`（`poc/workspace-vfs-20261217` @ `36858b8`）+ 交付 harness 原样拷贝
- 说明：mount、audit、bounded64、集群、`-race` 均未在本沙箱验证，相关结论只能引用交付方证据，不能视为本次独立复核通过。
