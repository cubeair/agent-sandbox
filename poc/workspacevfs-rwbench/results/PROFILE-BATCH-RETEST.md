# 批量 retention / 冷启动批量列目录：复测报告

被测源码：`ea30f587`，tree `40e35ac6a34923f217f6337e4d5a25e95b725527`（补丁 `poc: batch retention metadata and cold-start directory listing`）。
基线源码：`2350c619`，tree `e01bf0d1`。
环境：5 vCPU 可见，默认 `GOMAXPROCS=4`（与上一轮相同），另跑一轮 `GOMAXPROCS=5`；8 GiB；无页缓存清理权限。
负载：W1，scale 0.3（2,400 文件 / 100 MB），C/B/H，T1/T2/T3，**3 次重复**；每条 arm 的 cache/spool 均为空目录，首会话 L1/L2 命中为 0，bench 自身校验 54 个会话全部 valid，0 invalid。除 bench 定义的 warm-up 会话外没有额外预热。

## 0. 交付数字核对

| 交付声明 | 本轮实测 | 结论 |
| --- | --- | --- |
| C/T3 首读 51.7 → 24.0 ms（23.6–26.6） | 51.66 → **28.88 ms**（[27.39, 35.88]，6 个测量会话）；逐 rep 中位 28.5 / 31.9 / 29.6 ms；5 核 31.35 ms | 方向和量级对，**具体值不可复现**，实测比交付高约 20% |
| C 测量会话 `Start` 60 → 23 ms | 59.6 → **27.72 ms**（[17.31, 61.85]，n=21）；5 核 29.80 ms | 降幅确认（−53%），**23 ms 不可复现**；<20 ms 不是常态 |
| H 冷缓存 16–17 ms | `coldstart` 中位 **23.12 ms**（[19.65, 26.84]）；5 核 22.13 ms；最低 18.68 ms | **16–17 ms 不可复现**，实测下限 18.7–19.7 ms |
| H 同快照第二次会话 1–2 ms | **1.49 ms**（[1.41, 1.63]）；5 核 1.59 ms | 确认 |

差异来源无法在本沙箱判定：交付数字可能来自另一台机器或另一采样口径。本文只报本环境可复现的值，并给出原始文件。

## 1. C/T3 首读

| 变体/轨迹 | 旧 tree `e01bf0d1` | 新 tree `40e35ac6` | 变化 |
| --- | ---: | ---: | ---: |
| C/T1 | 90.03 ms [81.94, 102.71] | 50.79 ms [39.49, 62.17] | −43.6% |
| C/T2 | 440.67 ms [375.80, 654.40] | 233.05 ms [232.40, 266.99] | −47.1% |
| **C/T3** | **51.66 ms** [36.86, 69.07] | **28.88 ms** [27.39, 35.88] | **−44.1%** |
| B/T3（对照） | 1.10 ms [0.70, 11.74] | 0.97 ms [0.71, 5.70] | 持平 |

C/T3 的改善是稳定的：3 个 rep 的中位都落在 28.5–31.9 ms，5 核一轮为 31.35 ms，没有出现交付所称的 24 ms。

## 2. C 测量会话的 `Start` 拆解

`Start` 打点与上一轮同一补丁（`profiles/starttrace-instrumentation.patch` 的同构版本，仅测量）。取 retention 小于 512 的 21 个测量会话：

| 阶段 | 旧 tree 中位 | 新 tree 中位（4 核） | 新 tree 中位（5 核） |
| --- | ---: | ---: | ---: |
| recorder | 0.28 ms | 0.27 ms | 0.31 ms |
| loadModel | 2.16 ms | 2.05 ms | 2.10 ms |
| buildPlan | 15.02 ms | 14.52 ms | 13.28 ms |
| **applyRetention** | **42.16 ms** | **14.36 ms** | **11.08 ms** |
| **合计** | **59.6 ms** | **27.72 ms** | **29.80 ms** |

- retention 批量化本身达标：中位 −66%（42.2 → 14.4 ms），5 核再降到 11.1 ms。
- 512 文件上限的会话：旧 tree 单次 557.9 ms；新 tree 三次为 167.3 / 173.5 / 196.4 ms，其中 retention 135–160 ms。仍是长尾，但降了约 3.5 倍。
- 合计中位只到 27.7 ms，因为 `buildPlan` 没变（14.5 ms），它现在是最大单项。

### <20 ms 在 5 核上是否不可达

不是“不可达”，但不是常态：

- 观测到的最小 `Start` 为 **17.31 ms**（4 核）和 **17.86 ms**（5 核），说明 <20 ms 已经出现过；
- 中位仍在 28–31 ms。5 核只把 retention 从 14.4 降到 11.1 ms，合计中位没有下降（29.8 ms），说明瓶颈已从 retention 转到 `buildPlan` 和分布尾部；
- 剩余预算：buildPlan 13–15 ms + retention 11–14 ms + loadModel 2 ms。要稳定 <20 ms，需要把 `buildPlan` 压到 5 ms 量级。可行方向：`LookupBatch` 目前是串行遍历（memo 只省重复前缀，不并行），按目录并行解析有望到 5–7 ms；或者让模型直接保存 size、在 gate 已判定不预取的会话里跳过候选解析。前者改动局部、语义不变，后者要改模型 schema，风险更高。
- 结论：**“5 核上 <20 ms 不可达”证据不足**。当前下限已达标，中位不达标；是否能把中位做进 20 ms 取决于候选解析的并行化，需再测，本文不宣称已达成。

## 3. H 冷启动：区分冷缓存与同快照第二次会话

H 每个 rep 有 5 个会话，只有 s1 是冷缓存冷启动；s2 起复用同一快照的缓存与模型。实测（4 核）：

| 会话 | 判据 | 合计中位 | coldstart 中位 | 说明 |
| --- | --- | ---: | ---: | --- |
| H s1（冷缓存） | `coldPlanFiles=64`、`modelSessions=0` | **24.27 ms** [20.27, 27.48] | 23.12 ms [19.65, 26.84] | 真正的冷启动 |
| H s2（同快照第二次） | `modelSessions=1`、`retentionFiles=0` | **1.49 ms** [1.41, 1.63] | 0 ms | 不重建冷计划，只读模型 |
| H s3–s5（同快照后续） | `modelSessions=2..4`、`retentionFiles=131..205` | 17.3–48.8 ms | 0–2 µs | **不是冷启动**，时间花在 retention 掩码 15–45 ms |

5 核一轮：s1 冷启动 22.13 ms [18.68, 34.44]，s2 1.59 ms。旧 tree 的 H s1 `coldstart` 为 54.95 ms [42.24, 92.98]，所以冷启动计划本身降了约 58%；结论与 4 核一致。把 s3–s5 当冷启动会得到 20–50 ms 的错误数字，反过来把 s2 当冷启动会得到 1–2 ms 的虚假低值。

## 4. 批量接口的语义核对

代码路径：`access/policy.go`（`applyRetention`、`candidates`）、`access/coldstart.go`（`collectTreeBatch`）、`access/core.go`（`VFSCore` 适配）、`vfs/batch.go`（`LookupBatch`、`SetRetentionBatch`、`ReadDirBatch`）。

| 语义 | 核对结果 |
| --- | --- |
| 逐条 hint | `SetRetentionBatch` 返回与 paths 对齐的 `[]error`；失败项不加入 `keep`、不增加 `retainedFiles`，其余继续。core 不实现 `BatchCore` 时回退到逐条 `SetRetention`。保留 |
| 字节 cap | `applyRetention` 仍是 `bytes+item.size > budget → continue`，不会因为一个大文件停止后续小文件；`buildPlan` 的 `BudgetBytes`、`MaxFiles`、`MaxPrefetchFileBytes` 未改。保留 |
| 不 fit 跳过 | 与上一条同一分支；plan 侧 `Skipped++` 后继续。保留 |
| 冷却释放 | 上一会话 `model.Retention.Paths` 中不在本次 `keep` 的路径，批量 `grade=0`；错误仍被忽略（与旧行为一致）。保留 |
| 哈希校验 | `candidates` 仍保留 `entry.Hash != "" && hash != "" && entry.Hash != hash → skip`；`LookupBatch` 返回同样的 digest 字符串。保留 |
| `LookupBatch` memo | `memo` 是函数内局部 `map`，不写回 `FS`，不落盘；遇到 symlink 直接回退到 `resolve` 以避免错误复用。跨会话、跨 mount 均无共享，**不产生跨会话缓存**。运行期也是会话内的 lazy tree，随 `vfs.Open` 创建。 |
| 目录批量列举 | `collectTreeBatch` 仍是两层、`coldMaxDirs` 上限、按层 frontier；错误目录跳过；`coldPlanFiles` 与旧 tree 同为 64，计划没有漂移。 |

可执行证据：

```console
$ go test ./poc/workspacevfs/access/... ./poc/workspacevfs/vfs/...
ok  sigs.k8s.io/agent-sandbox/poc/workspacevfs/access  0.354s
ok  sigs.k8s.io/agent-sandbox/poc/workspacevfs/vfs     3.303s
```

新测试覆盖 `TestLookupBatchMatchesLookup`、`TestSetRetentionBatchMatchesSingular`、`TestReadDirBatchMatchesReadDir`（批量与逐条结果一致）。bench 的 6 条验收行在旧/新 tree 上 pass/fail 完全相同，冷计划文件数都是 64。

一处口径变化：`retainedBytes` 现在只累加成功 hint 的路径（旧代码在 hint 失败时也已计入 `bytes`）。它只出现在 `Session.Metrics()` 的 `retentionBytes`，不影响 pin 集合、计划或驱逐，但对比两版报告时不要把该字段当成完全同义。

## 5. 限制

- 与交付数字不同机，绝对值不可直接对齐；本报告给的是本沙箱 4 核/5 核可复现值。
- `/proc/sys/vm/drop_caches` 只读，无法清页缓存；bench 为进程内路径（无 FUSE 挂载），与上一轮口径一致。
- C/T3 的测量会话按 bench 定义排除前 3 个学习会话；T1/T2 各有一个 bench 定义的未测量 warm-up 会话。这是 bench 设计，不是额外预热。
- 3 次重复的离散度约 ±10%（C/T3 逐 rep 中位 28.5–31.9 ms），不要把 1 ms 级差异当结论。

## 6. 证据

- `profiles/new/start-trace-4c.jsonl`、`start-trace-5c.jsonl`：逐会话阶段耗时（含 cold/measured 判据字段）。
- `profiles/new/sessions-4c.csv`、`sessions-5c.csv`：首读、session、命中、valid 状态。
- `profiles/new/report-4c.md`、`report-5c.md`、`judgement-4c.json`、`judgement-5c.json`：bench 原始输出与验收行。
- `profiles/new/summary.json`：本报告用到的中位/范围汇总。
- 上一轮基线：`profiles/bench-w1-start-trace.jsonl`、`profiles/agent-sandbox/`、`PROFILE-OPTIMIZATION.md`。
