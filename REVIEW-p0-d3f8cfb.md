# P0 独立评审：惰性树加载 + journal 写放大（`d3f8cfb` / tree `e8a4071b`）

评审日期：2026-12-17　评审人：代码评审工程师（只读审查 + 独立复算 + 同机 A/B 复跑）
评审对象：`/trae/shared/agv2_c8682b99c0e34eb84cad34afa36d375d34ea13ea/vfs-poc-20261217/`
（补丁 0001–0010、bundle、`REPORT-v7.md`、`evidence-p0-20261217.log`、两份 CSV）

---

## 0. 结论

**不通过（1 个阻塞项）。**

- **阻塞**：`foldSummary` 新的有界堆选反了方向。候选路径超过 `HotSetCap`（512）时，模型保留的是**分数最低**的路径，不是最高的。报告 §3.2「改为有界堆选 top-`HotSetCap`」与 §4.3「对仍然存在的文件，结果与旧实现一致」都不成立。cilium/agent-sandbox 的 bulk 轨迹读 2 100–25 000 条路径，全部落在 >512 的区间，因此**真实基准里场景 C 学到的模型本身就是错的**（实测新模型 512 条中 379 条是只读一次的冷路径）。
- **惰性树加载（L1）这部分我认为成立**：`Open` 只解码根、`readdir`/`stat`/`open`/`rename`/`remove`/写路径对未加载目录的处理逐项等价，`Snapshot` 确实整树加载，12 层深路径不劣化，并发读取无重复解码。给出的反证测试与我的独立复跑一致。
- 另有 1 个**语义回归**（`FS.SetRetention` 在未访问目录上返回 `ErrNotFound`，与报告 §2.2 的表述相反）、1 个 journal 预算口径问题（「≤6 MiB」只对 ~30 s 会话成立）、3 处文档/证据口径问题，均为非阻塞，但建议同批修掉。

复跑结论：报告的时间量级与相对收益**可以复现**（同机新旧 A/B：locate 首读 344 ms → 4.2 ms；bulk 首读持平 377 → 382 ms；journal −88.7%；fold 57 → 26 ms；落盘 −10%）。即：**性能结论可信，模型正确性结论不可信。**

---

## 1. 还原与完整性

| 项目 | 结果 |
| --- | --- |
| 补丁链 | 0001–0010 顺序 `git apply` 到 `92f7e358`，`git write-tree` = `e8a4071bc865e99a37ccf08e56d0836c16dc0260`，**与声明的 tree 完全一致** |
| `stat.txt` / `files.txt` | 与 tree 差异一致（14 文件，+1514/−195） |
| bundle | 在已含 `7d46398` 的仓库里 `git bundle verify` 通过；**在干净目录 `git clone` 失败**：`Could not read 7d463982...`（thin pack，头里没有 prerequisite 行）。bundle 不是自包含的，交付说明「bundle 可还原」只在特定仓库成立 |
| 还原方式 | 我用「补丁 + 基线」还原，未依赖 bundle；后续所有结论基于该 tree |

> 建议：要么交付非 thin bundle（`git bundle create --all`，或明确写 prerequisite），要么在 `REPORT-v7.md` 里注明「必须已有 `92f7e358` 的父提交」。

---

## 2. 数字复核（同机 A/B，真 harness）

harness 取共享目录 `wsvfs-rwbench-final2`，只把 `repos.go` 裁成 agent-sandbox（避免 200 MB clone），其余不改；`prepare` 1 次生成快照与轨迹，然后用**同一份数据**分别链接 `d3f8cfb`（new）与 `92f7e358+0001..0009`（old，即 P0 前）构建两个二进制复跑。变体 B/C、proc、3 次重复。

快照：`objects=4705`、`20 724 593 B`、`build=2549 ms`，轨迹 `locate ops=559 / bulk ops=4843`，与报告的对象数、轨迹规模一致。

| 指标（agent-sandbox） | old | new | 报告值（cilium / agent-sandbox） |
| --- | --- | --- | --- |
| locate 首读（3 次中位数） | **344 ms**（331/344/513） | **4.2 ms**（3.7/4.2/7.5） | 447 → 6.13 ms（agent-sandbox） |
| bulk 首读 | 377 ms | 382 ms | 2 931 → 2 805/3 280 ms（cilium，见下） |
| locate 会话 | 889 ms | 664 ms | 3 023 → 960 ms（agent-sandbox，量级一致） |
| bulk 会话 | 2 780 ms | 2 696 ms | 3 106 → 2 890 ms |
| journal（bulk C） | 2 646 KB | **312 KB**（−88.7%） | 27.3 → 3.33 MiB（cilium）；2.8 → 0.30 MiB（agent-sandbox，**逐项吻合**） |
| journal（bulk B，off） | 2 647 KB | **0 B** | off → 0 |
| journal（locate C） | 416 KB | 74 KB | 1.4 → 0.31 MiB（cilium，方向一致） |
| `Close` fold（bulk C） | **57 ms** | **26 ms** | 288 → 43 ms（cilium） |
| 落盘（bulk C） | 23.37 MB | 21.04 MB（−10%） | 234.8 → 210.9 MiB（cilium） |
| 落盘（locate B） | 7.02 MB | 6.31 MB | — |
| 目录加载多次重放 | — | locate **176**、bulk **594** | 176 / 594（agent-sandbox，**数字完全相同**） |
| `verify`（proc） | pass | pass | pass |

补充独立测量（`go test -bench ... -benchtime=40x -count=3`）：

```text
BenchmarkFirstReadWideTree/lazy    1.50–1.58 ms   2 dirs/op
BenchmarkFirstReadWideTree/eager   4.76–4.96 ms   1001 dirs/op
BenchmarkFirstReadDeepPath/lazy    65–96 µs       13 dirs/op
BenchmarkFirstReadDeepPath/eager   108–118 µs     25 dirs/op
```

报告写 lazy 1.72–1.86 / deep 83.5–88.4，eager 5.04–5.30 / 116.3–153.8；同一方向、同一量级，深路径同样 **不劣化（−20%~−30%）**。

**口径检查**：`firstReadUs` 是「会话开始到第一次成功 read 的耗时」，harness 里 A=restore、B=VFS、C=VFS+策略，B 的 `Open` 在计时窗内，不存在缓存预热作弊：快照从磁盘 store 重新打开，rep 间不共享内存缓存。bulk 首读没有改善也符合机制（bulk 先 list 531 个目录，惰性只是把解码从 `Open` 摊到 list 上），报告 §1.1 对此的说明我认可。

**唯一需要纠正的**：cilium 的那组数字（2 986 ms、567 目录、27.3 MiB、234.8 MiB、288 ms、43 ms）我没有数据可复跑，只能确认「同一 harness、同一轨迹形状下 agent-sandbox 的对应值逐项吻合」。这些属于**未验证**，不是「已复现」。

---

## 3. 语义反证

### 3.1 阻塞：`hotHeap.push` 选反了（新引入）

`poc/workspacevfs/access/model.go:407-421`：

```go
if len(h.items) < h.cap { ... }
if !h.ranksBelow(c, h.items[0]) {   // c 不比根差（即 c 更好）→ 直接丢弃
    return
}
h.items[0] = c                      // 否则用更差的 c 替换根
h.down(0)
```

`up`/`down`（`model.go:424-452`）维护的是「根 = 最差」，`ranksBelow` 定义为「排在后面 = 更差」。因此满堆后，**更好的候选被丢弃、更差的候选被换进来**，与函数注释「keeps the hotSetCap best candidates」（`model.go:391-392`）正好相反。

反证（新增探针，与被评审代码隔离，仅测试内比对）：

| 场景 | 新实现保留 | 旧实现（对照 oracle） |
| --- | --- | --- |
| 600 条同分路径（都读 1 次），cap 512 | 74 条是 `p0512..p0599`，丢掉 74 条低编号路径 | `p0000..p0511` |
| 600 条不同分（上一会话 freq 递减），cap 512 | 保留条目的**最低分 0.70** | 最低分 **62.30** |
| ≤512 条（1/10/100/512） | 与旧实现**逐字段相同**（Hot/Totals/Affinity） | — |

真实基准的模型（`new/.../bulk/.../model.json`）：

```text
hot=512  score 分布: 1.0×379, 1.7×99, 2.19×34
```

bulk 轨迹每次读 2 109 条路径、三个会话近似同集合，正确结果应是满 512 条高分路径；实际 74% 是只读一次的冷路径。这也解释了为什么 reburn 里 C 的 hit ratio（0.09）几乎等于 B（0.07）：**策略拿到的热集是错的，预取自然没有命中收益**，性能表里的「fold 43 ms」只是「更快地算错」。

我按「把 `return` 与替换分支对调」改了一行后，上面三个场景全部与旧实现一致（`only in new: 0`、`only in ref: 0`，最低分 62.30 对齐），证明诊断与修法都对：

```go
if !h.ranksBelow(c, h.items[0]) {
    h.items[0] = c
    h.down(0)
}
```

**这必须修，并补一个 >cap 且分数不全相同的回归测试**（当前 `journal_compact_test.go` 只覆盖 ≤512 与「行数/字节数」，所以没有锁住这个缺陷）。

### 3.2 非阻塞：`SetRetention` 在未加载目录上失败（新引入，与报告不符）

`poc/workspacevfs/vfs/read.go:279-282` 从 `resolveLocked` 改成了 `resolveLoadedLocked`，但这里**没有**像其它结构操作那样先 `ensurePath`：

```go
f.mu.RLock()
n, err := f.resolveLoadedLocked(rel)   // 不会加载任何目录
f.mu.RUnlock()
```

实测：`FS.SetRetention("d02/a.txt", 2)`（`d02` 从未列过）→ `path not found: d02/a.txt`。P0 前是 `resolveLocked`，整树已加载，等价于「任何存在的路径都能设置保留」。

实际影响有限：`access` 只在**预取成功之后**调用它（`policy.go:488`，且忽略错误），而预取成功必然已经把祖先目录加载进来，所以基准不受影响。但这是导出 API 的静默行为变化，且报告 §2.2 明确写了「Lookup/Prefetch/**SetRetention**/Truncate 改用惰性 resolve」，**代码与报告相反**。修法：把这两行换成 `f.resolve(ctx, rel)`（或先 `ensurePath`）。

### 3.3 并发：读者 vs 结构操作会把同一目录解码两次

- 读者 vs 读者：40 个目录 × 4 并发 `ReadDir`，`DirLoads()` 恰好 41（根 + 40），**没有重复**，与 `loadDir` 的「先查原子标志、再拿目录锁、装锁后再查」一致。
- 读者 vs 结构操作：`Remove` 在持有 `f.mu` 写锁时调用 `loadDirLocked`（`fs.go:232-243`），它**故意不拿** `dirLoadMu`（避免与 `loadDir` 互等死锁），于是可以和 `loadDir` 并行解码同一目录。400 次同目录 `ReadDir`+`Remove` 竞速中 **4 次** `DirLoads()` 超出下限。
- 结果是浪费一次对象取回 + 一份被丢弃的 `node`，**没有发现状态被踩**（后装者看到 `dirLoaded` 直接放弃）。属于设计取舍，但注释「a burst of lookups fetches its tree object once」只对读者成立，建议注明。

### 3.4 未加载目录的逐项等价（结论：成立）

| 操作 | 结论 | 依据 |
| --- | --- | --- |
| `ReadDir` | 等价 | 先 `resolve` 再显式 `loadDir(目标)`；重复列不增加加载（`TestOpenLoadsOnlyTheRootDirectory`） |
| `Stat` | 等价 | 只加载路径祖先，不加载目标（`resolve` 循环末尾不 load 最后一个节点） |
| `Lstat` | 等价 | 只加载父目录，最后一段不加载、不跟随链接 |
| `Open`（含 `O_CREATE`） | 等价 | `ensurePath(parent)` → 锁内 `resolveLoadedLocked`；创建走 `dirLoaded=true` 的空目录 |
| `Mkdir` | 等价 | 同上，且父目录未加载时先加载 |
| `Remove` | 等价 | 目标为目录时 `loadDirLocked` 后再判空，**未加载不会被当成空**（`TestLazyDirectoryMutationsSeeUnloadedEntries`） |
| `Rename` | 等价 | 两个父路径都 `ensurePath`；覆盖目标目录前 `loadDirLocked` 判非空（同一测试） |
| `Truncate` | 等价 | 用惰性 `resolve` |
| `Snapshot` | **整树加载保持** | `snapshot.go:60` 在拿 `RLock` 前 `loadAllDirs`；`TestLazySnapshotMatchesEagerSnapshot` 对比快照 ID/统计 |
| `Verify` | 不受影响 | `verify.go` 是包级函数，从 header 走 store，不经过 `FS` |
| `Lookup` / `Prefetch` / `PrefetchBlocks` | 等价 | 均改惰性 `resolve`（`SetRetention` 例外，见 3.2） |
| `glob` | **不存在该 API** | PoC 没有 glob 实现，harness 的遍历走 `ReadDir`；报告里「glob 语义」没有对应物，无法也无需验证 |

一处**语义变化需要写进契约**（报告没有明说）：P0 前 `Open` 会整树解码，深层的 tree 对象损坏在 `Open` 就失败；现在 `Open` 成功，损坏在第一次访问该目录或 `Snapshot` 时才报 `ErrCorruptManifest`。仍然是 fail-closed（不会降级成半可见的树），但失败时机后移。

12 层深路径：13 次目录解码（根 + 12），兄弟目录不碰；`TestDeepPathLoadsBounded` 通过，benchmark 与报告方向一致。

### 3.5 一个已存在的崩溃（不是本提交引入，但 P0 碰过这段代码）

`ReadDir` 在 `f.mu.RUnlock()` 之后才用 `child.name` 建 `byName`，并用 `byName[name].attr()`（`fs.go:447-468`）。并发 `Rename` 会改 `source.name`，此时 `byName` 缺少某个键 → **nil pointer dereference**。我用同一压力测试在**新旧两棵树上都复现**（`panic` 于 `node.go:174` / `fs.go:466`），所以属于既有缺陷，不构成本次阻塞；但它就在 P0 改动的函数里，建议一起修（输出改为在锁内按值快照，或 e2e 前至少加注释）。

---

## 4. journal 改造审查

| 检查项 | 结论 |
| --- | --- |
| `record=off` 不建 journal | **符合预期**，且是真实浪费：同一 bulk 轨迹 B 从 2 647 KB → 0 B。`Start` 在 `ModeOff` 时清空 `StateDir`（`policy.go:179-185`），`JournalPath()==""` |
| 旧 v1 journal 兼容 | **真的可用（端到端实测）**：拿 P0 前二进制的真实 v1 journal（6 952 行）交给新 `loadSummary`，得到 `paths=2641 reads=2202 fetched=19987238 firstReads=2109`；同一轨迹的新紧凑 journal 得到 `paths=2109 reads=2202 fetched=19987238 firstReads=2109`。fold 只消费 read 路径，两者等价 |
| 1 s flush 覆盖语义 | 每行是**累计值**，后行覆盖前行；崩溃最多丢最后一秒（`record.go:297-316`）。实测：2.5 s、单路径连续读 → 3 行 usage、468 B，覆盖逻辑成立 |
| 是否重复计数 | 不会：本会话用内存聚合（`own`），`fold` 用 `ownName` 跳过自己的 journal（`policy.go:624-642`）；`FoldedJournals` 保证一条 journal 只折一次。v1/v2 混合文件是唯一没处理的边角（会漏 `Totals`，不会重复），现实中不会出现 |
| fold 用内存聚合 vs 读回 journal | `TestRecorderSummaryMatchesJournal` 通过；我实测真实 v1/v2 两条路径的 `reads/fetched/firstReads` 完全一致 |
| fold 结果 vs 旧实现 | **≤512 条候选：完全一致**；**>512：不一致**（见 3.1，阻塞） |
| journal 体积上界 | 报告「≤6 MiB/会话」只在 ~30 s 会话成立。每个 flush 重写所有 dirty 路径，行数上界 ≈ `MaxRecords`（20 万）≈ 数十 MB；长会话反复读同一批热文件时按「时长 × 活跃路径数」增长。建议要么加字节预算，要么把文档口径改成「与路径数、会话时长相关」 |
| `Close` 落盘 | `close(queue)` 后关闭前仍会排空缓冲区并 flush，`wg.Wait()` 等文件关闭，然后才 `Summary()`/`fold`，顺序正确 |
| 死代码 | `readJournal` 已不在生产路径（只有 `TestJournalToleratesTruncatedLine` 用），断行容错实际发生在 `loadSummary`；建议把该测试改指向 `loadSummary`，否则「容忍截断」并没有锁住真正在跑的读取器 |

---

## 5. 门禁（在还原出的 `e8a4071b` 上实测）

| 门禁 | 结果 |
| --- | --- |
| `gofmt -l poc cmd` | 干净 |
| `go vet ./poc/... ./cmd/sandbox-workspace-vfs/` | 通过 |
| `go test ./poc/... ./cmd/sandbox-workspace-vfs/` | 全部通过（access / bench / format / store / vfs / cmd） |
| `poc/workspacevfs/fuseadapter`（**独立模块**） | `go vet` 通过、`go test` 通过、darwin arm64/amd64 编译通过 |
| `GOOS=darwin GOARCH=arm64|amd64 go build`（主模块） | 通过 |
| `golangci-lint` | **未安装，未运行**（与报告一致） |

> 口径问题：`fuseadapter` 是嵌套模块，`go test ./poc/...` **不会**包含它（`go list ./poc/...` 里没有它）。`REPORT-v7.md:161` 把 `ok ... fuseadapter` 写进同一条 `go test ./poc/...` 的结果里，证据日志也是拼接的，建议分开写命令。

---

## 6. 未达标项与未测项的如实性

**如实**（我认可，且这几点写得比很多报告清楚）：

- bulk 首读 3 280 ms 未达 0.6 s：明确写「不算通过、也不算回退」，并给出原因（bulk 必须先遍历全部目录，需 L6）。我同机测得 bulk 新旧持平（377 → 382 ms），支持这个判断。
- cilium locate 567 目录 > 500：明确标「未达标」，并给出「该轨迹下限」的理由。我用独立重放工具在 agent-sandbox 上得到 **176 / 594**，与报告的 176 / 594 完全一致，说明计数方法没有作弊。
- mount、fix、冷启动 fold、e2e/kind **未测**：§7 全部单列，没有把推断写成实测。我复跑 `verify` 时 mount 分支确实因 `/bin/fusermount` 缺失失败，与描述一致。

**需要注意的三处口径**：

1. `REPORT-v7.md:148`「bundle `git bundle verify` 通过」：在含基线的仓库里成立，**干净目录 clone 失败**（见 §1）。
2. `REPORT-v7.md:161` 把嵌套模块的测试结果并入 `./poc/...` 的结论（见 §5）。
3. `REPORT-v7.md` §2.1 的「先加计数器再写测试、旧实现输出 `Open decoded 21 directory objects`」在交付物里**无法复现**：`lazytree_test.go` 依赖 `DirLoads`/`loadAllDirs`，在旧 tree 上根本编译不过（我也是这样撞到的）。数值本身与旧 `loadTree` 的递归结构一致，可信，但交付物里没有留下可重放的脚本。

---

## 7. 未验证清单（不做推断，明确标注）

- **cilium 全部数字**：无 `/workspace/wsvfs-after` 数据目录，复现需 clone 200 MB + 3 次快照构建，本轮未做。包括：locate 首读 2 986→5.40 ms、27.3→3.33 MiB journal、234.8→207.6 MiB 落盘、288→43 ms fold、567 目录加载、bulk 2 931→3 280 ms。
- **mount / FUSE 路径**：本沙箱无 `/bin/fusermount`（无 `/dev/fuse` 能力），`verify` 的 mount 分支必然失败；挂载首读未测。
- **-race**：无 gcc，无法开竞态检测器。§3.3 的并发结论来自计数与压力测试，**不是** race detector 结论。
- **macOS 实机**：只做了交叉编译，未在 Darwin 上运行。
- **fix 类轨迹的完整运行**：只重放了 `fix.jsonl`（3 次目录解码），未跑 restore+任务。
- **冷启动 fold**（无既有模型）、**e2e / kind / benchmark 套件**：未跑。

---

## 8. 修复建议（按优先级）

1. **阻塞**：修 `hotHeap.push`（一行，已验证），补 >cap 且分数不同的回归测试；重跑 bulk C，确认模型热集变成高分路径、hit ratio 与 planFiles 合理后再更新报告里的 fold/收益结论。
2. `SetRetention` 改回惰性 `resolve(ctx, rel)`，并补「未访问目录也能设置保留」的测试；同步修正报告 §2.2。
3. journal 增加总量上界（或把「≤6 MiB」限定为「~30 s 会话、单次遍历形状」），并把 `docs/poc-workspace-vfs.md:284-294` 的「逐事件 JSONL / `access.Record` 字段表」更新为紧凑格式。
4. `loadDirLocked` 的重复解码要么接受并在注释里写明，要么用「加载中」标志让读者等待；`ReadDir` 的 `byName` nil 解引用（既有缺陷）建议同批修掉。
5. 门禁命令与 bundle 交付方式按 §1/§5 修正说明。

---

## 9. 一句话总结

惰性树加载这一半做得干净、可复现、语义等价（除 `SetRetention` 一处漏加载）；journal 压缩与 `record=off` 的收益也是真的。但同一提交里替换进来的有界堆把「留最热」写成了「留最冷」，让模型在两个真实 bulk 轨迹上都是错的，而报告把它写成了「与旧实现一致」——**修掉这一行、补上回归测试并重跑 bulk C 之前，本提交不应进入下一阶段（L6）**。
