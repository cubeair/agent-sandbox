# P0 评审：算法补齐与冷启动（`a98e62c8` / tree `5ee3fec4`）

评审日期：2026-12-18　评审人：代码评审工程师（只读审查 + 独立复现 + 真实 trace 抽查）
评审对象：`/trae/shared/agv2_c8682b99c0e34eb84cad34afa36d375d34ea13ea/vfs-poc-20261217/`
（`0013`/`0014` 补丁、`REPORT-v10.md`、`evidence-algo-20261218.log`、bundle）

---

## 0. 结论

**不通过（4 个阻塞项）。**

算法主体写得很完整，spec 的版本位、`score` 派生、留存重算、冷启动打分/预算/学习/回滚都有实现和测试；门禁、doc/code 一致性测试也真的跑得起来。但有三处**功能失效**、一处**交付不可还原**，都是本轮新代码直接导致的：

1. **bench 从不把 `StateDir` 传给 `access.Config`**，`Start` 因此把 C/H 全部降级为 `mode=off`。实测 C 的 `mode=off / modelSessions=0 / gate 空 / 无模型、无 journal、无 coldstart 记录`——本轮新增的 H 变体、`judgement.json` 的 C/B 行、shadow 数据在交付的 bench 里都不可能产生。
2. **G1 用「上一 session 被 512 条上限截断后的 hot 集」与「本 session 全量读集」求 Jaccard**。任何单 session 读超过约 683 条路径的轨迹，G1 数学上不可能达到 0.75；我用 2 109 条读、hot 全部命中复现出 **0.243**。真实 T3 轨迹上 `g1_overlap` 直接拦掉（0.534），bulk 更不可能通过。
3. **冷启动权重 clamp 把负的 penalty 权重翻成正数**：`universalPrior().Penalty = -1.0`，第一次 `updateColdWeights` 后 `clamp()` 把 -1 抬到 **+0.2**，此后 vendor/testdata 等目录从「降分」变成「加分」。测试还把这个行为写进了断言（`[0.2, 5]` 全量夹紧）。
4. **补丁链重放不出交付 tree**：`0001–0014` 从 `92f7e358` 应用后是 `8f3f2335`，不是 `5ee3fec4`；缺 `3e8a2cf1`（自动提交）与 `98a42a80`（M1 ops 抽取）的补丁（`0013` 对应 `98b95ef1`，`0014` 的父是 `98a42a80`，中间两个提交没有补丁）。bundle 本身能还原，但**没有 HEAD 引用**，直接 `git clone` 失败，必须 `-b poc/workspace-vfs-20261217`。

另有一个口径级问题：`--decay-half-life-sessions` 被解析、被写进 `Config`，但 `scoreOf` 只用常量 `DefaultDecayHalfLifeSessions`，**该 flag 实际无效**，报告却标「已实现」。我把它列在阻塞项 5（改动很小，但报告不能这么写）。

---

## 1. 还原与完整性

| 项目 | 结果 |
| --- | --- |
| bundle | `git clone -b poc/workspace-vfs-20261217` 成功：`a98e62c8`、tree `5ee3fec4`、1 578 提交；**裸 `git clone` 失败**（`远程 HEAD 指向一个不存在的引用`），bundle 只有分支 ref、无 HEAD |
| `git bundle verify` | 在已有仓库中通过（「完整历史」） |
| 补丁链 | `0001–0014` 应用到 `92f7e358` → `8f3f2335`，**与 `5ee3fec4` 不等**。`0001–0013` 对应 `98b95ef1`（tree `7a890f8c`，即 `commit.txt` 里的值）；`0014` 的父是 `98a42a80`，中间的 `3e8a2cf1`、`98a42a80` 没有任何补丁 |
| 差异内容 | 主要缺 `fuseadapter/ops/*`（M1 抽取）、`vfs_test.go`、`helpers_test.go` 等 6 个文件差异；`0014` 因为不碰这些文件而「恰好」应用成功，造成重放结果看似完整的假象 |
| `stat.txt` / `files.txt` | `stat.txt` 与提交一致（19 文件、+3 028/−373）；`files.txt` 只列 4 个 vfs 文件，与 `stat.txt` 自相矛盾（像是上一轮 0013 的残留） |

> 最小修法：补一个 `0013a`（`3e8a2cf1`）与 `0013b`（`98a42a80`），或声明「补丁链只到 `98b95ef1`，`a98e62c8` 用 bundle 还原」；bundle 用 `git bundle create --all` 或在说明里明确 `-b`。

---

## 2. 5 处补齐

### 2.1 留存提示每 session 重算（成立）

`policy.go:537-568`：`applyRetention` 在 `Start` 里每次重算，`SetRetention(path,2)` 记入新掩码，`model.Retention.Paths` 中掉出的路径逐个发 grade 0；`fold` 在 `maskChanged` 时重写 `model.Retention`（`policy.go:924-936`）。测试 `coldstart_test.go:405` 断言了「新热路径 grade 2、旧路径 grade 0、掩码被重写」。真实运行里 `retention paths=200`、`retentionFiles=158`，与 hot 集一致。

一个非阻塞点：`applyRetention` 遇到第一个超预算的条目就 `break`（`policy.go:545-547`），和 hot 集截断同样的「前缀截断」语义，见 §4.3。

### 2.2 G1–G4 门槛（G1 有阻塞缺陷）

代码在 `policy.go:495-522`：

- G1：`totals.OverlapSessions == 0` → `g1_warmup`；否则 `Overlap < 0.75` → 失败。
- G2：`CacheMaxBytes <= 0` → `g2_unknown_cache`；`cache < 2*hotBytes` → 失败。
- G3：`cache <= 0` → 未知；`BudgetBytes > cache/8` → 失败。
- G4：`PrefetchSession == 0` → `g4_warmup`；`wasted/bytes > 0.20` → 失败。

**G1 的分母错了。** `model.go:633-648` 的 `prior` 只取 `model.Hot` 中 `LastSession == sessionNumber-1` 的条目，而 `model.Hot` 已被 `hotSetCap`（默认 512）与字节 cap 截断；`current` 是本 session 的**全量**读集。于是 bulk 形状（2 109 条读）的 Jaccard 上界是 `512/2109 = 0.243`。我用「上一轮 512 条 hot 全被本 session 重读」构造，实测：

```text
overlap=0.243 overlap_sessions=1 hot=512
```

真实 T3 轨迹（203 条读/session）在 `--prefetch=hybrid` 下也被拦：

```text
C T3 s4 gate=g1_overlap  overlap=0.534
C T3 s5 gate=g1_overlap
```

T3 的轨迹设计本身就是 0.5 重叠，所以这条 gate 在现有 bench 轨迹上永远不过；对真实 bulk（重叠可能 0.8）又会因 cap 被误判为 0.24。**这是功能级缺陷**：自适应预取在主要工作负载上永远开启不了。修法二选一：模型里存上一 session 的读集规模（或 `hot∩current` 的分子与并集规模），按真实读集算 Jaccard；或者把 G1 改成「hot 集的命中率」`|hot∩current|/|hot|`。

其余门槛本身没问题，但有两处口径：

- G2 在 `hotBytes == 0`（首次折叠前）时静默通过，没有 `gate_notes`，与「无证据要记 note」不一致（`policy.go:503-508`）。
- `--prefetch=off` 时 `buildPlan` 直接返回 `Gate=["prefetch_off"]`（`policy.go:445-448`）。它不是 G1–G4 之一，却写进 `gate_blocked`；文档说 `gate_blocked` 只列失败的门槛（docs 397-401）。

### 2.3 `judge.go` 的 (trace, session, rep) 配对（成立）

`bench.go:327-357` 以 `{TraceKind, Session, Rep}` 建 baseline 映射，再给每个 C 结果取同键的 B；`Judge` 只消费这些配对。真实跑 `--variants B,C --trace T3 --repeats 2` 得到 4 个 pair：`(T3,4,1) (T3,5,1) (T3,4,2) (T3,5,2)`，行结果与逐对数据一致；无数据的行判 FAIL 并带 `note`（`judge.go:72-75`、`128-131`、`169-172`）。这部分我认可。

`judgeRegression` 把 `pair.Trace == "T2"` 写死（`judge.go:124`）。当前 `TraceFullScan` 的字面量就是 `"T2"`，能工作，但判据应该引用常量而不是字符串。

### 2.4 hot 按字节 cap 截断（实现存在，语义是前缀截断）

`model.go:689-716` 按 `(-score, path)` 累加 `size`，`hotBytes+size > cap` 就 `break`，`Totals.HotBytes` 写实际和。用 10 MiB、10 MiB、1 MiB 三个条目、cap 15 MiB 实测：**只留下第一个 10 MiB，1 MiB 的小文件也被丢掉**（`hot=1`）。如果这是 spec 的「按 score 降序累加截断」的字面意思，那没问题；但它会让「头部有一个大文件」直接清空后面的热集，建议改成 `continue`（跳过放不下的、继续装小的）并在文档写明。当前测试只覆盖默认字符串，没有覆盖截断行为。

### 2.5 配置键与 spec 一致性

| 键 | 状态 |
| --- | --- |
| `--adaptive` / `--policy` / `--cache-max-bytes` / `--prefetch*` / `--keep-journals` / `--coldstart` / `--retention` / `--min-score` | 已接上，`docs_test` 会比对名字与默认值 |
| `--decay-half-life-sessions` | **无效**：`cmd/.../policy.go:46` 解析、`policy.go:162-163` 存进 Config，但 `scoreOf`（`model.go:315-322`）只用常量 `DefaultDecayHalfLifeSessions`；全仓没有别处读 `cfg.DecayHalfLifeSessions` |
| `--hot-set-cap` | 名字对应 spec 的条目数 cap，实现却绑到 `HotSetCapBytes`（`policy.go:47`），`Config.HotSetCap`（512）没有 CLI；文档 `docs 438` 也写成字节 |
| `--chunk-size` | 仍是 1 MiB（报告已列为已知项） |

---

## 3. 新版 spec 约束

- **`score` 不落盘**：`saveModel` 深拷贝后清零（`model.go:337-342`）；`loadModel` 用 `scoreOf(freq, sessionsObserved-lastSession)` 重算（`model.go:305-309`）。真实模型文件里 `hot[0]` 的键是 `freq/hash/last_session/origin_id/path/read_sessions/size`，**没有 `score`**。测试 `coldstart_test.go:447` 断言了文件里不出现 `"score"` 且重算值正确。
- **四个版本位**：`loadModel` 顺序为 `model_version`（不符→整份作废）→ `chunk_config`（不符→整份作废）→ TTL → `stat_version`（清 hot/affinity/totals/retention/folded_journals/sessions，保留 identity）→ `feature_version`（保留统计，只置 `FeatureReset`）。`coldstart_test.go:477-519` 逐位验证，行为与报告 §2.2 一致。
- 一个细节：`feature_version` 变化只把 `modelFeatureNew` 写进 metrics（`policy.go:411/791`），冷启动权重的重置实际由 `coldstart.json` 自己的 `feature_version` 完成（`coldstart.go:286-294`），两条链路没有互相驱动；只要两边常量一起改，结果正确，但「模型位变化 → 冷启动权重重置」不是由模型位触发的。报告说「`feature_version` 不符 → 权重重置为 universal prior」，字面上对，机制上要读两处才成立。
- **`origin_id`**：模型头与 `HotEntry` 都有（`model.go:92/121`），fold 写入（`model.go:699-706`），真实文件确认存在。取值是 `keyOf("origin:"+workspaceDir)`（`policy.go:317-320`），报告 §6.3-5 已如实标注是占位。

---

## 4. 冷启动

### 4.1 9 特征、权重、tie-break（主体成立）

`coldstart.go:93-105` 的 prior 与 `tokens.go` 的通用词元表一致；9 个特征在 `scoreColdFiles` 里逐项计算（`coldstart.go:485-499`），排序键是 `(-round(score,3), path)`（`coldstart.go:508-516`），测试 `coldstart_test.go:107-112` 锁住顺序。打分只用元数据（`Lister`）。

### 4.2 预算与 shadow（实现有，bench 里拿不到）

- `min(4 MiB, cache/8)`、≤64 文件、≤200 ops、单文件 ≤1 MiB 都在 `coldstart.go:328-368/531-547`。
- shadow 报告在 `settleColdstart` → `writeColdstartReport` 写 `ws-<key>/coldstart/cold-<session>.json`（`coldstart.go:694-721`）。
- **但交付的 bench 产生不了它**，原因见 §5.1。我临时给 `bench/run.go` 补上 `StateDir`（只改审查 worktree）后，T3 的 s1 真的写出了报告：

```text
mode=shadow plan=64 hits=0 wasted=1352917 truncated=true
plan: docs/module89/file-07989.txt(2.5) docs/module93/file-07993.txt(2.5) ...
trace t3-s1: 203 次 readat、203 个不同路径；plan∩reads = 0；hit 标记 0 个
```

内部一致（hit/wasted 与 `metrics` 的 cold 字段同源），**但与轨迹完全对不上**：64 个计划没有一个被读。原因是 T3 的读集是 repeat pool（lib/docs/src/tests 均有），而 9 特征在无历史时基本退化为「浅层、较小、较新」，选中的是新生成的 `docs/module*` 文件。这不是 bug，但说明「冷启动在这些合成轨迹上没有收益」；报告没有声称收益，口径是对的。

### 4.3 学习、回滚、版本重置（有 bug）

- 回滚：连续 3 次 hit ratio 下降 → 恢复 `WeightsPrev`、清 `DropStreak`（`coldstart.go:678-688`）；每 5 session 归一化（`:675-677`）；`feature_version` 不符 → prior + 清回滚状态、保留 stats（`:286-294`）。测试覆盖。
- **penalty 符号翻转（阻塞）**：`coldWeights.clamp()` 对 9 个权重统一夹到 `[0.2, 5]`（`coldstart.go:156-168`），而 prior 的 `Penalty = -1.0`（`:102`）。第一次 `updateColdWeights` 后 `clamp()` 把它抬成 `+0.2`，`vendor`/`testdata` 等排除目录从「降分」变成「加分」。我直接调 `updateColdWeights` 复现：

```text
prior penalty=-1.00
after one miss: penalty=0.20 manifest=2.95
```

`coldstart_test.go:194-198` 用 `[0.2, 5]` 断言全部权重，等于把这个错误行为固化。修法：penalty 用 `[-5, -0.2]`，或 clamp 保持符号（`sign(w) * clamp(|w|)`），并补一条「vendor 路径在两次 session 后仍然降分」的回归。

### 4.4 反过拟合

- `TestColdstartTokensAreGeneric`（`coldstart_test.go:307`）用 `go/parser` 扫 `coldstart.go/tokens.go/core.go` 的字符串字面量，匹配 `名字.扩展名` 即失败，并检查词元表小写、≤12 字符、无分隔符、禁用 `readme/agents/claude/license`。**能挡住「整文件名」**，但挡不住单个仓库词（比如 `kubernetes`、`cilium`）——没有点号的字面量不会被这条正则抓到；词元表本身是通用的，实际风险低。
- 改名 τ≥0.8（`coldstart_test.go:239`）：把 24 个文件名替换成 `x%04d` 后重排，τ<0.8 失败。测试有效但偏弱：目录名（`pkg%02d`）、大小、mtime、深度都不变，天然保序；它证明的是「名字不是唯一信号」，不是「名字完全不参与」。作为反过拟合的最低门槛可以接受。
- **H 变体注入接口存在但实际不工作**：`bench.VariantColdstart`（`bench/run.go:49-51`）、`--variants` 解析（`bench.go:95-114`）、`variantPolicy` 的 `ColdstartOn`（`bench.go:131-135`）都齐了；但受 §5.1 影响，H 和 C 一样跑成 `mode=off`，coldstart 一次都没执行。

---

## 5. 阻塞项与真实复现

### 5.1 bench 丢失 `StateDir`：C/H 全部退化为 B（阻塞）

`poc/workspacevfs/bench/run.go:269-272`：

```go
policyCfg := opts.Policy
policyCfg.SessionID = opts.SessionID
policyCfg.SnapshotID = string(opts.SnapshotID)
session, err := access.Start(ctx, policyCfg, access.VFSCore{FS: volume})
```

`RunOptions.StateDir`（`run.go:72-75` 注释明确「persist across the sessions」）从未赋给 `policyCfg`。`Start` 在 `StateDir == ""` 时把 `Mode` 改成 `ModeOff`（`policy.go:306-309`），于是：

- 没有 journal、没有模型、没有 retention、没有 coldstart；
- `metrics.Mode` 是 `"off"`，`modelSessions=0`，`gateBlocked` 为空；
- `judgement.json` 的 C/B「配对」实际是 B vs B。

我按交付的 bench 原样跑 `--workload w1 --trace T3 --variants C --repeats 1`，结果目录里**没有任何 `state/`、没有 `cold-*.json`**，`results.json` 里：

```text
C T3 s4 mode=off cold=shadow coldFiles=0 gate=None modelSessions=0 retFiles=0
C T3 s5 mode=off ... 同上
```

临时给 `bench/run.go` 补上 `policyCfg.StateDir = opts.StateDir`（并补 `WorkspaceID`）后，同样命令立刻出现 `model sessions 1/2/3`、`gate=prefetch_off`、`retentionFiles=158`、`cold-*.json`——证明就是这一处漏传。`session` 子命令没有这个问题（`session.go:111` 设置了 `cfg.StateDir`），所以模块本身没错，**坏的是本轮新增的 benchmark 注入**。

影响：REPORT-v10 §1.4/§4 宣称的「H 变体」「judgement.json C/B 判定」「shadow 数据」在交付代码上全部不成立；本轮又恰好没有重跑 bulk，所以没人发现。

### 5.2 G1 分母（见 §2.2，阻塞）

### 5.3 penalty clamp 符号（见 §4.3，阻塞）

### 5.4 补丁链 / bundle（见 §1，阻塞）

### 5.5 `--decay-half-life-sessions` 空转（阻塞，口径）

`grep DecayHalfLifeSessions` 只命中定义、默认值和 CLI 赋值；`scoreOf` 用常量。也就是说改这个 flag 对 hot 排序毫无影响，而报告 §2.1 第 4 行写「已实现；`scoreOf` 是唯一衰减点」。要么把 half-life 作为参数传进 `scoreOf`（load/fold/plan 三处），要么把这个 flag 删掉并改报告。

---

## 6. 真实挂载与对比口径

- 未测：无 `/dev/fuse`、无 `fusermount`，`TestMountIntegration` 按设计 skip；报告 §7 如实列出，没有拿进程内测试替代挂载结论。
- 本轮没有 bulk 重跑，报告明确说「文档第 9 节仍是旧口径，不能当新策略成绩」，这点认可。
- 我用真实 T3 轨迹跑了 C（修好 StateDir 后）：`sessionMs` 中位 207 ms vs B 176 ms（**+17.6%**），`firstReadUs` 53.9 ms vs 0.9 ms——session 启动时加载模型 + 200 次 `SetRetention` 的代价直接算进首读。`judgement` 的 `session_done` 行如实 FAIL。这是当前策略的真实成本，报告里没有这组数据（因为它没跑），建议补上，别让「C/B=1.006」的旧印象继续流传。
- `judgement` 的 `coldstart_bytes` 行在现有 bench 上永远是空的或无效的：T3 的 session 1–3 是 learning（被排除，没有 C 结果），T1/T2 的 C session 1 前面跑了 2 个 warm-up、模型已存在，不是冷启动。真正的冷启动只有 H 变体（每 session 都无模型？不，H 跑 5 个 session 会积累模型；只有 s1 是冷启动），而 H 不参与判定。建议把 H 的 s1 纳入 `coldstart_bytes`，或明确这一行只在「无 warm-up 的首次 session」上评估。
- `prefetch_waste` 在 prefetch 关闭时 `bytes == 0` 判 FAIL（`judge.go:108-111`）。如果接受「默认不预取」，这一行应当算 PASS（waste 为 0）或标 N/A；否则六行判定在默认配置下永远不可能全过。

---

## 7. 已知不一致逐条判断

| # | 项 | 判断 |
| --- | --- | --- |
| 1 | `--chunk-size` 仍 1 MiB，spec 64 KiB | **可延后，但必须先定**：改它会重建全部快照 ID 并作废模型/基准；`chunk_config` 已能识别。属于格式迁移，不是本轮算法缺陷。建议单独立项并写迁移步骤 |
| 2 | `tinylfu` 只报错未实现 | **可延后**：显式报错、不静默降级，可接受 |
| 3 | retention 段 `paths` vs spec `chunks[]` | **可延后（建议保留 `paths`）**：掩码元素确实是路径，叫 `chunks` 会误导；如果要对齐 spec，应在下一个 `model_version` 里改名，不要静默改 |
| 4 | G4 无历史通过（`g4_warmup`） | **可接受**，但要在文档写清「首次通过是为了收集证据，不是安全默认」。同类问题 G1/G2 也要写 |
| 5 | `origin_id` 暂用 state 目录 hash | **可延后到网络同步**，但要写清语义：state 目录搬家会让旧条目变成「外来条目」。`origin_id == 文件名`（S-23）也未做 |
| 6 | 无 snap 模型但存在 ws 兜底模型时也跑冷启动 | **需要决策**：设计原文是「无可用模型」；现在会对每个新快照重新打分。既然 ws 模型提供 history 特征，建议明确「只有 ws 模型也没有时才跑」，或把这条写进 spec |
| 7 | 文档第 9 节旧基准 | **已如实标注**，可接受；重跑后替换 |

---

## 8. 复跑的门禁与观察

| 项目 | 结果 |
| --- | --- |
| `gofmt -l poc cmd` | 干净 |
| `go vet ./poc/... ./cmd/sandbox-workspace-vfs/` | 通过 |
| `go test ./poc/... ./cmd/sandbox-workspace-vfs/ -count=1` | 六包全绿 |
| `go test ./poc/workspacevfs/access/ -count=3` | 通过 |
| `GOOS=darwin` arm64/amd64 `go build ./poc/... ./cmd/...` | 通过 |
| `staticcheck` | **本环境未安装，未复现「0 findings」** |
| `deadcode` | 未安装；`readJournal` 确实只被测试使用（报告已列） |
| 删除项 | `AppendCSV`/`CountTree`/`VariantName` 无残留；`stateLayout.snapshotDir` 已无方法；`DefaultDecay` 只是在 `DefaultDecayHalfLifeSessions` 里匹配到子串 |
| `docs_test.go` | 能锁 flag 表、`Metrics.String()` 样例、版本字符串；**锁不住**预算公式、gate 名、冷启动权重表——文档漂移仍有盲区 |

额外观察（非阻塞）：

- `judge.go:190-198` 注释说偶数取「lower middle」，实际 `sorted[len/2]` 是 upper middle。
- `judge.go:91-95` 的 `if limit < 0 { ... } else { ... }` 两个分支完全相同。
- `policy.go:463` 变量名 `twentieth`，实际除以 10（文档也写 10%）。
- `coldstart.go:414-444` 实际会列到**两层**子目录（root + depth1 + depth2 的目录与文件），文档/报告写的是「根 + 一层」。
- `coldGate`（`coldstart.go:389-409`）的 G2/G3 在 `budget = min(4 MiB, cache/8)` 下恒成立（`planBytes ≤ cache/8`），实际上只有 G4 和「未知 cache」会拦截；`coldGated` 也只在 `on` 模式填充，shadow 的 `cold_gate` 永远是空。

---

## 9. 未验证清单

- **真实挂载 / FUSE**：无 `/dev/fuse`、无 `fusermount`，未测。
- **e2e / kind / 集群**：无集群，未测。
- **`-race`**：无 gcc，未测。
- **macOS 实机**：只做交叉编译。
- **`staticcheck` / `deadcode`**：环境未安装，报告里的「staticcheck 0 findings」与 deadcode 清单无法复现。
- **bulk 轨迹上的新策略**：本轮没有重跑，报告也明确未测；我用 T3 跑了 C（修 StateDir 后），不是 bulk。
- **冷启动收益**：只有一个合成 T3 s1 的 shadow 抽样（plan 64、hit 0），不足以判断收益；真实 agent 轨迹（带 think time）未测。
- **patch 链之外的 M1（`98a42a80`）**：M1 的 fuseadapter 改动不在补丁里，我没有逐行评审它（只看它与 `a98e62c8` 的交互）。

---

## 10. 复现命令摘要

```bash
# 还原
git clone -b poc/workspace-vfs-20261217 <bundle> clean   # 裸 clone 会因缺 HEAD 失败
git -C clean rev-parse HEAD^{tree}                        # 5ee3fec4
git -C clean worktree add -b review-chain /tmp/wt 92f7e358
for p in 00*.patch; do git -C /tmp/wt apply --index --whitespace=nowarn "$p"; done
git -C /tmp/wt write-tree                                 # 8f3f2335 ≠ 5ee3fec4

# bench StateDir 缺失（交付代码原样）
go build -o bin/ws-vfs ./cmd/sandbox-workspace-vfs
bin/ws-vfs bench --workload w1 --trace T3 --variants C --repeats 1 --work /tmp/w
# → results.json: mode=off, modelSessions=0, 无 state/、无 cold-*.json

# G1
# 2 109 条读 + 512 条 hot 全命中 → overlap=0.243
bin/ws-vfs bench ... --prefetch hybrid   # T3 → gate=g1_overlap, overlap=0.534

# penalty
# universalPrior().Penalty=-1.0 → updateColdWeights 一次 → +0.2
```

探针（`zz_*_test.go`）只在 `/tmp/r5/wt-new` 的审查 worktree 中存在，未进入被评审的树；`/workspace` 仓库未做提交或分支变更。
