# 按目录分组并行 `LookupBatch`：复测报告

被测源码：`61bca5c0`，tree `55dfff1d6cb54aa75f37e1ea505da4e0d9d48daa`（`poc: cut policy start-up with grouped metadata lookups`）。
基线源码：`ea30f587`，tree `40e35ac6a34923f217f6337e4d5a25e95b725527`；更早基线 `2350c619`，tree `e01bf0d1`。
环境：5 vCPU 可见，默认 `GOMAXPROCS=4`，另跑一轮 `GOMAXPROCS=5`；8 GiB；Go 1.27.4；`cacheBytes` 512 MiB（L2 配额），`memoryBytes` 256 MiB（L1）。
负载：W1，scale 0.3（2,400 文件 / 104 目录 / 50,095,458 字节），B/C/H × T1/T2/T3，**3 次重复**。每条 arm 的 cache 与 spool 都是新建空目录，54 个会话全部 `isolationOK`，0 invalid。除 bench 自带的 warm-up 会话外没有额外预热，也没有清页缓存（见 §5）。

## 0. 交付数字核对

| 交付声明 | 本轮实测（4 核） | 本轮实测（5 核） | 结论 |
| --- | --- | --- | --- |
| C/T3 首读 28.88 → 17.1 / 20.1 ms | **21.16 ms** [14.91, 25.46]，逐 rep 21.16 / 24.76 / 15.63 | **22.46 ms** [19.75, 39.50] | 20.1 可复现（中位 21.2）；17.1 只对应最好的那个 rep（15.6–16.4），不是常态 |
| C 测量会话 `Start` 27.7（4 核）/ 29.8（5 核）→ 18.0 ms，15–25 | **20.41 ms**（n=18，`retentionFiles<512`），单 rep 最大 **37.31 ms** | **21.11 ms**，单 rep 最大 **44.06 ms** | 4 核确实落在 20 上下（中位 20.4）；**但 tail 不止 25 ms**，单次实测到 37.3 / 44.1 ms |
| H s3–s5 冷启动后续会话 | 首读 14.48 / 23.27 / 20.28 ms；`Start` 19.93 [11.86, 32.68] | 17.54 / 20.03 / 20.40 ms；`Start` 19.29 [12.19, 27.51] | 比基线（`Start` 17.3–48.8 ms）收窄，但仍由 retention 掩码支配 |

## 1. C/T3 首读

| 变体 | 4 核 | 5 核 | 基线 `40e35ac6`（4 核） |
| --- | ---: | ---: | ---: |
| B/T3 s4–s5（对照） | 0.91 ms [0.87, 2.16] | 1.15 ms [0.83, 2.44] | 0.97 ms |
| **C/T3 s4–s5** | **21.16 ms** [14.91, 25.46] | **22.46 ms** [19.75, 39.50] | 28.88 ms [27.39, 35.88] |
| H/T3 s4–s5 | 21.15 ms [15.04, 33.05] | 20.21 ms [15.65, 27.93] | — |

逐 rep（C/T3，6 个测量会话）：

| rep | 4 核 | 5 核 |
| --- | ---: | ---: |
| 1 | 21.16 ms [20.32, 22.00] | 29.62 ms [19.75, 39.50] |
| 2 | 24.76 ms [24.05, 25.46] | 22.46 ms [21.53, 23.40] |
| 3 | 15.63 ms [14.91, 16.36] | 22.67 ms [20.38, 24.96] |

4 核中位从 28.88 降到 21.16 ms（−26.7%），方向与交付一致，但幅度小于交付所述（−31%~−41%）。rep 之间的离散度（15.6–24.8 ms）大于基线（28.5–31.9 ms），说明改善后剩余时间更多由调度与磁盘状态决定，而不是一个稳定的常数项。5 核没有更快（22.46 ms），rep1 还出现 39.5 ms 的单次尖峰。

## 2. C 测量会话的 `Start`

打点方式与上一轮相同（`WSVFS_START_TRACE` 每会话追加一行，逐阶段墙钟；补丁见 `profiles/grouped/instrumentation-55dfff1d.patch`，仅测量，不属于交付代码）。样本为 `sessionID` 含 `W1-C-`、`mode=auto` 的 21 个测量会话，按 `retentionFiles<512` 再分小/大两组。

| 阶段 | `40e35ac6`（4 核） | `55dfff1d`（4 核） | `55dfff1d`（5 核） | 变化（4 核） |
| --- | ---: | ---: | ---: | ---: |
| recorder | 0.27 ms | 0.28 ms [0.19, 1.05] | 0.31 ms | 持平 |
| loadModel | 2.05 ms | 1.88 ms [0.08, 3.59] | 1.87 ms | 持平 |
| **buildPlan** | 14.52 ms | **7.51 ms** [0, 18.52] | 7.93 ms | **−48%** |
| **applyRetention** | 14.36 ms | **6.87 ms** [0, 19.44] | 6.29 ms | **−52%** |
| 合计（`retentionFiles<512`，n=18） | 27.72 ms | **20.41 ms** [1.55, 37.31] | 21.11 ms | −26% |
| 合计（全部 C 测量会话，n=21） | — | 21.70 ms [1.55, 170.60] | 23.04 ms [1.66, 145.87] | — |
| 大热集会话（`retentionFiles=512`，n=3） | 167.3–196.4 ms | 158.84 ms [143.12, 170.60] | 132.13 ms [115.14, 145.87] | −5%~−15% |

`buildPlan` 的下降可以直接对应本次改动：`LookupBatch` 从「逐路径 resolve + 局部 memo」换成「按父目录分组 + 分组并行 resolve」，一条目录只 decode 一次，4 核上 4 个 worker。`applyRetention` 减半则**不能**由本次 diff 解释——`SetRetentionBatch` 一行未改，且 retention 预算从 32 MiB 放宽到 128 MiB（见 §3.3），工作量只会变多。合理猜测是 `LookupBatch` 已把父目录全部解码，随后 `SetRetentionBatch` 的逐路径 `resolve` 只需走已加载的树；但本轮没有单独打点验证，也可能混入了运行间差异。这一项不作为本次提交的结论。

### 单 rep 最大值（4 核）

| 口径 | 值 | 来源会话 |
| --- | ---: | --- |
| C 小热集 `Start`，全程最大 | **37.31 ms** | `W1-C-r1-s1`（T1 测量会话，`plan=52`，`buildPlan=18.5` + `applyRetention=17.8`） |
| 逐 rep 最大 | 37.31 / 35.70 / 32.73 ms | 三个 rep 都是 T1 测量会话 |
| T3 会话最大 | 25.10 ms | `W1-C-r2-s4`（`retentionFiles=160`） |
| 5 核全程最大 | 44.06 ms | `W1-C-r3-s1`（T1，`applyRetention=28.4`） |

所以「tail 到 25 ms」是对的，而且还有更高的：T1 测量会话因为要真正解析 52 个预取候选，稳定落在 32–37 ms；5 核有一轮到 44 ms。**中位 20 ms 成立，尾部 20 ms 不成立。**

`judgement.json` 的 6 项检查里 2 项 FAIL，都不是回归：`bytes_fetched` 要求自适应比基线少取 20%，而 W1 的 T1 预取换来的是同量取回，不可能达标；`coldstart_bytes` 报「no measured cold-start session in the C/B set」，因为 C/B 组没有冷启动会话。两项在上一轮同样为 FAIL，不是本次引入。

## 3. H 冷启动后续会话

H 每个 rep 有 5 个会话：s1 是冷缓存冷启动（`modelSessions=0`、`coldPlanFiles=64`），s2 是同快照第二次（`modelSessions=1`、`retentionFiles=0`），s3–s5 才是「冷启动后续会话」（`retentionFiles=131/160/205`）。

| 会话 | 4 核首读 | 5 核首读 | 4 核 `Start` | `Start` 主要构成 |
| --- | ---: | ---: | ---: | --- |
| H s1（冷缓存） | 25.24 ms [17.11, 95.56] | 27.45 ms [21.27, 70.59] | 21.40 ms [15.85, 26.07] | coldstart 20.62 ms [15.25, 25.17] |
| H s2（同快照第二次） | 2.46 ms [2.35, 3.45] | 2.64 ms [2.46, 3.00] | 1.67 ms [1.62, 2.53] | 只读模型，0 计划 |
| **H s3** | **14.48 ms** [12.12, 25.90] | 17.54 ms [12.46, 19.94] | 19.93 ms [11.86, 32.68]（s3–s5 合并） | applyRetention 16.99 ms [9.65, 27.91] |
| **H s4** | **23.27 ms** [15.04, 33.05] | 20.03 ms [16.29, 23.93] | 同上 | 同上 |
| **H s5** | **20.28 ms** [15.48, 22.02] | 20.40 ms [15.65, 27.93] | 同上 | 同上 |

与基线（H s3–s5 `Start` 17.3–48.8 ms、其中 retention 15–45 ms）相比，区间收窄到 11.9–32.7 ms，但**没有数量级变化**：s5 首读仍是 20 ms 量级，时间几乎全部在 retention 掩码（17.0 ms 中位）。冷启动计划本身（s1）与基线持平（20.6 vs 23.1 ms），本次改动不针对它。

## 4. 代码核对

### 4.1 `LookupBatch` 按目录分组并行，没有引入跨会话缓存

`poc/workspacevfs/vfs/batch.go`：

- `groups` 与 `order` 是 `LookupBatch` 的局部变量，函数返回即丢弃；`FS` 上没有新增字段。上一版的 `resolveMemo`/`memo` 已整体删除，只剩分组逻辑。
- `lookupGroup` 只读树（`resolve`→`loadDir`→`children`），写回调用方传入的 `sizes/hashes/ok` 三个切片，各分组的 `slots` 互不相交，没有共享可写状态。
- 树的懒加载（`loadDir`）会把解出的目录节点留在 `FS` 上，但 bench 每个会话都 `vfs.Open` 一个新 `FS` 并在结束时 `Close`（`poc/workspacevfs/bench/run.go:308`，`defer volume.Close()`）。跨会话复用的只有 L2 对象缓存，那是 T3 本来就要测的设计，不是 `LookupBatch` 带进来的。
- `TestLookupBatchMatchesLookup` 覆盖了 `""`、目录、缺失路径，并逐项与单条 `Lookup` 比对；`TestSetRetentionBatchMatchesSingular` 覆盖逐条错误位置。本轮 `go test ./poc/workspacevfs/vfs/ -run Batch` 与 `./poc/workspacevfs/access/` 均通过。

结论：**不产生跨会话缓存**。两处小瑕疵：`batch_test.go:22` 的注释仍写 “memoized batch”，与实现不符；没有覆盖「分组内出现符号链接」的用例（见下）。

### 4.2 符号链接末段仍回退 `resolve`

`lookupGroup` 先按名字取 `children`，若 `child.kind == KindSymlink` 则调用 `f.resolve(ctx, joinPath(group.dir, name))`，即**末段仍然走完整 resolve**，与单条 `Lookup` 的跟随语义一致；路径中间的符号链接由 `f.resolve(ctx, group.dir)` 处理，分组键只是原始路径的父目录字符串，不会把链接目标当成目录。代码层面确认。

测试缺口：`batch_test.go` 没有任何符号链接用例，`lazytree_test.go` 的 `f.symlink("link","d01")` 只用于 `Stat` 测试。建议补一条「组内同时含链接与普通文件」的对照用例——成本 S，能防止后续把 `resolve` 回退删掉。

### 4.3 retention 预算与 L2 实际容量

代码里没有 `RetentionCapBytes` 字段，实际是 `Config.L2Bytes` × `Config.RetentionCapRatio`：

- `retentionBudget()`（`access/policy.go:670`）：`quota = L2Bytes`，为 0 时退到 `CacheMaxBytes`，再为 0 才退到 `HotSetCapBytes`；返回 `quota × RetentionCapRatio`。
- `RetentionCapRatio` 默认 `DefaultRetentionRatio = 0.25`（`access/model.go:74`），CLI 的 `--retention-ratio` 默认同为 0.25（`cmd/sandbox-workspace-vfs/policy.go:51`）。
- `cmd/sandbox-workspace-vfs/policy.go:82` 把 `cfg.L2Bytes` 设为 `cacheBytes`（默认 512 MiB）；同一轮 bench 用 `DiskBytes: opts.CacheBytes` 打开 L2（`bench/run.go:269`），`store.openL2` 按这个值执行 LRU 驱逐。本轮报告 meta 记录 `cacheBytes=536870912`。

所以预算是 128 MiB，L2 真实配额是 512 MiB，**上限一致，比例 25% 名副其实**。

需要记录的一处行为变化：改动前预算是 `min(HotSetCapBytes, cache/4)`，而 `HotSetCapBytes` 默认被压到 `min(32 MiB, cache/4)`，所以实际只有 **32 MiB**。改动后变成 128 MiB，**放宽了 4 倍**。W1 的热集只有约 7.5 MiB，两种预算都不生效，因此本轮数据看不出差别；只有热集在 32–128 MiB 之间的工作区才会看到 pin 得更多。如果那不是预期，需要确认这是有意为之。

### 4.4 `L1 ≥ 热集 p50` 的 FAILS 断言是否生效

断言本身存在且会渲染：`bench.HotSetP50`（`bench/report.go:311`）取各行 `HotBytes` 中位的中位，`renderCacheSizing`（`:328`）输出 holds / FAILS，`TestCacheSizingRule` 同时验证了通过、失败、以及「没有热字节就不出结论」。

**但在本轮这种 B/C/H 混排的报告里它是空转的**：`HotSetP50` 的过滤条件是 `row.HotBytes.N > 0`，而 B 行的 `hotBytes` 是 `N=3, median=0`，会被计入。18 行里有 10 行是 0（B 全部 7 行 + H 的 T1、T2、T3-s1），中位自然落在 0：

```
4c rows 18 zero-rows 10 p50_all=0 p50_adaptive=7028155
5c rows 18 zero-rows 10 p50_all=0 p50_adaptive=7028155
```

报告因此写出 “L1 (in-process) = 268435456 bytes; hot-set p50 = 0 bytes. The rule L1 ≥ hot-set p50 holds.”——结论碰巧正确，但**这条规则在当前数据形状下永远不会 FAIL**。`cmd/sandbox-workspace-vfs/bench.go:338` 用同一个 `HotSetP50` 打 stderr 警告，同样失效。只统计自适应行后 p50 = 7,028,155 字节（≈ 6.7 MiB），仍远小于 256 MiB 的 L1，所以修正后结论不变，但这属于「测量规则没有真正生效」，应修（成本 S：过滤条件改为只取 C/H 行或 `median>0`，并补一条含 B 行的回归测试）。

## 5. 口径与不能验证的部分

- 两个数据目录来自同一次构建的二进制：`/workspace/agent-bench/grp-4c-q225di`（`GOMAXPROCS=4`）、`grp-5c-Rd5iAi`（`GOMAXPROCS=5`）。`results.json` 记录 `cpus=5`、`gomaxprocs=4/5`、`l1Bytes=268435456`。
- 不预热、不特判 trace：W1 由 `bench` 按固定参数生成，trace 由固定种子产生；每个 rep 的每个 arm 使用全新 cache/spool；bench 自带校验把 54 个会话全部判为 valid。没有清页缓存的能力（`/proc/sys/vm/drop_caches` 只读），所以 B 的绝对值和挂载路径的冷读都受页缓存状态影响；两个 tree 的数字是同环境下先后测的，能比较方向，不能当作跨机器的绝对值。
- 打点是墙钟分段，阶段之间有微小空隙（`layout+origin` 未单独统计，落在 0–0.2 ms），因此「合计」略大于各阶段之和。
- `-race` 不可用：环境无 gcc，`go test -race` 报 “requires cgo”。并发正确性只由非 race 单测和代码审查保证。
- 5 核数字来自 `GOMAXPROCS=5`，物理核仍是 4 核配额 + 1 个可见 vCPU，不能解释为 5 个独占核。
- 交付数字的来源（另一台机器或另一种采样口径）无法在本沙箱判定；本文只报本环境可复现的值。

## 6. 复现命令

```console
# 构建（Go 缓存必须在 /workspace 下，否则 virtiofs 上会卡）
cd /workspace/poc-build/poc-new            # HEAD = 61bca5c0
export GOMODCACHE=/workspace/go-mod GOCACHE=/workspace/go-build
go build -o /workspace/poc-build/bin/vfs-55dfff1d ./cmd/sandbox-workspace-vfs

# 4 核（5 核把 GOMAXPROCS 改成 5，换一个空 work 目录）
W=$(mktemp -d /workspace/agent-bench/grp-4c-XXXXXX)
GOMAXPROCS=4 WSVFS_START_TRACE=$W/start-trace.jsonl \
  /workspace/poc-build/bin/vfs-55dfff1d bench --scale 0.3 --repeats 3 \
  --variants B,C,H --workload W1 --trace all --work "$W" --out "$W/reports"
```

## 7. 证据索引

- `results/profiles/grouped/start-trace-4c.jsonl`、`start-trace-5c.jsonl`：逐会话 `Start` 阶段耗时与 `modelSessions`/`coldPlanFiles`/`planFiles`/`retentionFiles`。
- `results/profiles/grouped/report-4c.md`、`report-5c.md`：bench 原始报告（含环境与命令）。
- `results/profiles/grouped/judgement-4c.json`、`judgement-5c.json`：6 项检查与逐 pair 指标。
- `results/profiles/grouped/sessions-4c.csv`、`sessions-5c.csv`、`results-4c.json`、`results-5c.json`：原始会话数据，`results-*.json` 的 `rows` 里含 `hotBytes`，用于 §4.4。
- `results/profiles/grouped/summary.json`：本报告的统计汇总（阶段、冷/热会话、逐 rep）。
- `results/profiles/grouped/starttrace.go`、`instrumentation-55dfff1d.patch`：测量用的打点实现与 diff。
