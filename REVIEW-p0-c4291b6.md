# P0 复核：热集堆方向 + 惰性树锁缺口（`c4291b65` / tree `0483496c`）

评审日期：2026-12-17　评审人：代码评审工程师（只读审查 + 独立反证 + 同机 A/B 复跑）
评审对象：`/trae/shared/agv2_c8682b99c0e34eb84cad34afa36d375d34ea13ea/vfs-poc-20261217/`
（`0011` 补丁、`REPORT-v8.md`、`evidence-p0-round2-20261217.log`、两份 fold CSV、`poc-workspace-vfs-20261217.bundle`）

---

## 0. 结论

**有条件通过。** 上一轮唯一阻塞项（`hotHeap.push` 选反）已确认修好，并且与 P0 之前的排序实现逐字段等价；`SetRetention`、bundle、补丁链、文档、真实 harness 数字都可复现。

条件（两条，都不影响本轮性能结论，但影响「并发安全」的说法）：

1. **`ReadDir` × `Rename` 的崩溃没有修掉，报告却写成已修**。`REPORT-v8.md` §2.3 的标题是「`ReadDir` 与 `Rename` 并发 nil map panic」，实际改的是 `Mkdir`/`Open(O_CREATE)`/`Rename`/`Remove` 写路径的 **nil map 赋值**；我上一轮指出的**读路径 nil 指针**（`byName[name]` 取到 nil 后 `.attr()`）在 `c4291b65` 上仍可稳定复现：0.03 s 内 panic 于 `node.go:174` / `fs.go:466`。这是既有缺陷、不是本轮引入，但必须修掉或者把报告改成「只修了写入路径」，否则「并发 panic 已修」「惰性树锁缺口已关闭」不成立。
2. 新增的并发测试只能偶发命中写路径 panic（旧树上 50 次跑出 1 次），不能锁住读路径 panic；建议补一个 `ReadDir` 与同目录 `Rename` 对拉的用例，并把 `byName` 的构造移到 `f.mu.RLock` 内（或直接用 map 的 key 建表）。

除此之外没有阻塞项。

---

## 1. 还原与完整性

| 项目 | 结果 |
| --- | --- |
| bundle 自包含 | **干净目录 `git clone` 成功**，`HEAD = c4291b6558fb…`、`tree = 0483496c1b4c9218c07ae4dbbdcbf06fde52c3bc`、`1573` 个提交。上一轮缺 `7d46398` 的问题已消失 |
| 补丁链 | `0001…0011` 顺序 `git apply --index` 到 `92f7e358`，`git write-tree = 0483496c…`，**与声明 tree 完全一致**；83 文件、+59 121 行 |
| 本轮改动 | 7 文件：`access/model.go`（1 行）、`vfs/fs.go`（3 处）、`vfs/handle.go`（1 处）、`vfs/read.go`（1 处）、两个测试文件、`docs/poc-workspace-vfs.md` |
| 提交元数据 | `parent = d3f8cfb6`，`stat.txt`/`files.txt` 与 `git show` 一致 |

> 说明：`PUSH-STATUS.md` 里「远端分支 tip 是 `36858b8`，请以 bundle/patch 为准」与实测一致，不是推脱。

---

## 2. 第 1 项：`hotHeap.push` 方向修复（原阻塞项）

### 2.1 代码

`poc/workspacevfs/access/model.go:416-420`：

```go
if h.ranksBelow(c, h.items[0]) {
    return
}
h.items[0] = c
h.down(0)
```

`ranksBelow` 是「分数低、路径字典序大 = 更差」，`up`/`down` 都维护「根 = 最差」，所以「新候选比根差就丢弃，否则替换根」正确。方向确实只错在这一行。

### 2.2 回归在旧提交上失败、现在通过

把 `fold_heap_test.go` 原样拷到 `d3f8cfb6` 的 worktree 运行：

```text
--- FAIL: TestFoldHeapKeepsBestSameScore   entry 14 is p0015, want p0014
--- FAIL: TestFoldHeapKeepsHighestScores   entry 12: kept q0586 (410.9), want q0587 (411.6)
--- PASS: TestFoldHeapKeepsEverythingUnderCap
```

在 `c4291b65` 上三个全部 PASS。注意失败位置（entry 14 / entry 12）与交付证据里的 entry 1 / entry 7 不同：>`cap` 时保留哪一批取决于 map 遍历顺序，所以断言的**行号**不稳定，但「保留的不是按 (score, path) 排序的前 512」这一失败结论稳定。

### 2.3 与 P0 之前排序实现的等价性（我自己的差分）

我另写了差分探针：60 组随机用例（cap 取 1/7/64/512/513，前一模型 0/10/300/512/600 条，本会话读 0/3/300/600/1200 条，含大量同分），同一份确定性输入分别跑：

- `19119267`（P0 之前、`slices.SortFunc` + 截断的排序实现）
- `c4291b65`（有界堆）
- `d3f8cfb6`（有界堆、方向反）

比对 `hot` 的顺序、`path/freq/score/last_session/read_sessions/hot_blocks`：

| 树 | 与 P0 前排序实现的差异 |
| --- | --- |
| `c4291b65` | **13 212 行全部一致（0 差异）** |
| `d3f8cfb6` | 13 093 / 13 212 行不同（保留低分、丢掉高分） |

唯一不是逐字节一致的是 `size`/`hash`：P0 前对「本会话没读、只从旧模型继承」的条目保留旧值，新代码对存活条目统一 `lookup` 一次、写入当前快照的 `size/hash`（`model.go:546-551`，注释已说明理由）。这是有意变化且方向更正确（workspace 级模型靠 hash 守护内容），不是回归。若票面要求「逐字段等价」，需要在报告里显式写出这一点。

### 2.4 真实数据

cilium bulk 两个学习会话后（我本机复跑）：新模型 `entries=512`，`score` 全为 `1.7`、`read_sessions` 全为 `2`（每条都被两次会话读过）；旧模型 `entries=512`，`score=1` 的有 495/498 条、`score=1.7` 的只有 17/14 条。交付报告写的「500 冷 + 12 暖」数字略有出入，但现象与结论一致：旧堆把冷路径留在了热集里。

---

## 3. 第 2 项：`SetRetention` 惰性 resolve

`poc/workspacevfs/vfs/read.go:279-284` 改为 `f.resolve(context.Background(), rel)`。

- 交付测试 `lazytree_test.go:299-312` 覆盖 grade 1、grade 0、缺失路径，通过；把 `read.go` 的改动还原后该测试确实失败（错误信息 `path not found: d03/a.txt`）。
- 我另加了一个只看**副作用**的探针（不看返回值）：从未列过的 `d03/a.txt` 上 grade 1 后 `f.retained` 非空、grade 0 后清空、`d03`（目录）返回 `ErrNotFile`、`d02/b.txt`（另一个未列目录）grade 2 成功、缺失路径 `ErrNotFound`。全部通过。
- 唯一注意点：`SetRetention` 现在会做目录取回，但用的是 `context.Background()`，调用方无法取消；`SetRetention` 是在 `access` 预取成功后才调用（祖先目录必已加载），实际不产生额外 IO，但 API 契约上「设置保留」变成了可能阻塞的操作，建议在导出方法注释里写一句。

> 另外：§2.3 里「`remove` 顺带修正未加载时误报 `ErrNotFound`」这一条**不成立**。`remove` 在拿锁前已经 `ensurePath(parentRel)`，`ensurePath` 会加载父目录（`fs.go:773-782`）。我在 `d3f8cfb6` 上跑「未列过的父目录里删除文件」也成功，说明该场景本来就没有这个 bug。`loadDirLocked` 在这里是并发防护，不是修 `ErrNotFound`。

---

## 4. 第 3 项：`ReadDir`/`Rename` 并发 panic（未根治）

### 4.1 修住的那条：写路径 nil map

新增的 4 处 `loadDirLocked`（`fs.go:511` mkdir、`fs.go:561` remove 父目录、`fs.go:635/649` rename 源/目标父目录、`handle.go:144` `O_CREATE` 父目录）都在持有 `f.mu` 写锁时调用，方向正确（`loadDirLocked` 不取 `dirLoadMu`，避免与 `loadDir` 互等）。

- 旧树 `d3f8cfb6` 跑交付里的并发测试：**50 次复现 1 次** `panic: assignment to entry in nil map`（`fs.go:521`，`Mkdir`），与交付证据的栈一致。也就是说该测试是「偶发命中」，不是稳定反证。
- 新树同一测试 `-count=50` 通过；我另写的加强版（5 000 轮、`Rename` 往返 + `Mkdir`/`O_CREATE` 两个写者）`-count=3` 通过。写路径这条确实修住了。

### 4.2 没修的那条：读路径 nil 指针（阻塞条件）

`fs.go:447-468`：

```go
f.mu.RLock()
...  // names / children 快照
f.mu.RUnlock()
slices.Sort(names)
byName := make(map[string]*node, len(children))
for _, child := range children {
    byName[child.name] = child      // child.name 可能在解锁后被 rename 改写
}
for _, name := range names {
    out = append(out, DirEntry{Name: name, Attr: byName[name].attr()})   // nil 解引用
}
```

`rename` 在 `f.mu` 下执行 `source.name = targetName`（`fs.go:674`），而这里在解锁后读 `child.name`，两者既构成数据竞争，也会让 `byName` 缺少快照里的旧 key。

我的探针（64 个文件、一个 goroutine `ReadDir("")` 3 万次、另一个 `Rename("f000","f000.bak")` 往返 3 万次）在 `c4291b65` 上 **0.029 s 就 panic**：

```text
panic: runtime error: invalid memory address or nil pointer dereference
vfs.(*node).attr(0x0?)
    poc/workspacevfs/vfs/node.go:174
vfs.(*FS).readDir(...)
    poc/workspacevfs/vfs/fs.go:466
```

这不是 P0 引入（eager 树同样有），但：

- `fuseadapter` 是 `SingleThreaded: false`（`transport_linux.go:52`），`CoreProvider.ReadDir` 直接转发 `FS.ReadDir`，所以挂载点上一旦「一边 `ls` 一边 `mv`」，服务进程会崩，挂载随即失效——这是生产语义问题，不是测试洁癖。
- 交付报告把它写成已修，属于**结论与证据不一致**。

修法很小：把 `byName` 的构造和 `attr()` 取用放进同一个 `RLock`，并用 map 的 key 而不是 `child.name` 作为 key。

### 4.3 死锁与代价

- 锁序：`loadDir` 取 `dirLoadMu` → 再取 `f.mu`；`loadDirLocked` 只取 `f.mu`、不取 `dirLoadMu`，不存在环，**没有新的死锁风险**。我用 `-timeout 120s` 反复跑全量 vfs 测试与两个压力探针，没有挂起。
- 代价：`loadDirLocked` 在 `f.mu` 写锁内 `decodeDir`（object 取回 + JSON 解码），这段时间所有读操作都会阻塞。正常路径（父目录已加载）是空操作，只有「rename 把未加载目录换到父路径」这一罕见窗口才付这笔钱，可以接受；但如果以后把写路径用于高频场景，建议改成「锁外加载 + 锁内校验重试」。

---

## 5. 第 4 项：bundle 与补丁链

见 §1，两项都通过。补充：bundle 14.5 MiB 含完整历史（1573 提交）与 `HEAD`；clone 后 `git log` 能看到 `92f7e358`、`7d46398`，不再依赖任何前置仓库。

---

## 6. 第 5 项：真实 harness 复跑

环境：5 vCPU、网络可用。harness 取共享目录 `wsvfs-rwbench-final2`，未改代码；`prepare --snapshot-reps 1` 重新准备两个仓库，然后用**同一份数据**分别链接 `c4291b65`（new）与 `d3f8cfb6`（old）构建两个二进制，串行跑 `bulk B,C proc`。

### 6.1 数据与快照（与交付一致）

```text
cilium: objects=45957 bytes=217659615 build=24534ms id=8ab37721…   (交付: 45 957 / 217.66 MB / 26.1–26.6 s / 同 id)
trace bulk ops=47832 files=25154 bytes=212684737
agent-sandbox: objects=4705 bytes=20724593 build=2878ms
```

### 6.2 热集与 hit ratio（同一份数据，旧/新各跑）

| 指标（cilium bulk） | 旧 `d3f8cfb6` | 新 `c4291b65` | 交付值（旧/新） |
| --- | --- | --- | --- |
| 学习两轮后 `hot` 的 score 分布 | 1.0 × 495–498 + 1.7 × 14–17 | **1.7 × 512** | 1.0×500+1.7×12 / 1.7×512 |
| 测量会话后 | — | 2.19 × 512 | — |
| `planFiles` | 11–17 | **256** | 12 / 256 |
| C 的 hit ratio | 0.0901 / 0.0903 / 0.0904 | **0.0925（4/4 次）** | 0.0902 / 0.0925 |
| C 的 journal | 3 496 279 / 3 496 415 / 3 496 554 B | 3 494 093 / 3 494 095 / 3 494 155 B | 3 496 521 / 3 494 336 B |
| B 的 journal | 0 | 0 | 0 |

「热集 512 条全暖」「hit ratio 0.0925（旧 0.0903 左右）」「planFiles 256」均复现。旧模型「500 冷 + 12 暖」我这里是「≈496 冷 + ≈16 暖」，同一现象。

### 6.3 时间与 C/B

| 轮次 | B 会话 | C 会话 | C/B |
| --- | --- | --- | --- |
| 新，reps=2 中位 | 26 702 ms | 25 816 ms | **0.967** |
| 旧，reps=2 中位 | 25 701 ms | 26 072 ms | 1.014 |
| 新，干净单次 | 28 316 ms | 29 508 ms | 1.042 |
| 旧，干净单次 | 26 128 ms | 28 847 ms | 1.104 |
| 交付 | 29 280 / 29 471（新） | 30 126 / 28 687（旧） | 1.006 |

结论「C 相对 B 没有超出回退阈值」站得住（各轮 C/B 在 0.97–1.10 之间摆动，旧代码同样如此）。但**交付里的 1.006 与「+2.7%」不能当作可复现的定值**：我无法复现恰好 1.006；同一份数据上「旧 C 28 687 → 新 31 898（+11%）」与「旧 C 28.7 s → 新 29.2/29.7/31.9（+2.7%）」混用了跨轮数据，噪声大于结论。建议报告改成「同轮 C/B 与配对差值范围」，不要再给单个百分比。

bulk 首读：新 2.64–3.40 s、旧 2.36–3.36 s，持平；与交付「bulk 首读未改善」一致，也符合机制（bulk 先遍历全部目录，惰性只把解码从 `Open` 摊到 list 上）。

fold：我跑新代码 `fold --repo cilium --class bulk` 得到 `fold=39 ms`、`journal=3 494 155 B`、`hit=0.0925`、`planFiles=256`；交付 52/47 ms，同一量级。（该次 B 会话因我同时跑 darwin 全仓编译被拖到 45.5 s，这条只用于 fold 成本，不用于会话时间。）

---

## 7. 第 6 项：文档与实现一致性

`docs/poc-workspace-vfs.md` 本轮改动与代码逐条对照：

| 文档 | 实现 | 结论 |
| --- | --- | --- |
| 4.2「Open 只读根目录对象」、`DirLoads()` | `fs.go:147` 只 `loadDir(root)`；`decodeDir` 计数 | 一致 |
| 4.2「metadata 操作不会取文件对象或 chunk」 | `vfs_test.go:219-239` 有对应断言 | 一致 |
| journal 只记 read/readat/write/create/truncate | `record.go:261-265` | 一致 |
| `mode=off` 不写 journal | `policy.go` `ModeOff` 清空 state、`JournalPath()==""` | 一致 |
| header `v=2/kind=header` + 每路径一行 `kind=usage`（`path/first/reads/bytes_fetched/written/blocks`） | `record.go:202-230`、`flush` | 一致 |
| 「每秒追加变更路径、后行覆盖前行、崩溃最多丢 1 秒」 | `journalFlushInterval = time.Second`（`record.go:53`）、`journalAggregate.flush` | 一致 |
| 「旧版 v1 逐事件 journal 仍可读」 | `loadSummary` 兼容分支 | 一致（上一轮已端到端验证过 v1 真实文件） |
| 12.3「元数据惰性加载；全树扫描仍需逐目录解码，L6 的空间」 | `loadAllDirs`/`loadSubtree` | 一致 |

文档里没有再出现「≤6 MiB」这类与时长无关的上界口径，上一轮的口径问题已消失。

---

## 8. 门禁（在 `0483496c` 上实测）

| 门禁 | 结果 |
| --- | --- |
| `gofmt -l poc cmd` | 干净 |
| `go vet ./poc/... ./cmd/sandbox-workspace-vfs/` | 通过 |
| `go test ./poc/... ./cmd/sandbox-workspace-vfs/` | 全绿（access/bench/format/store/vfs/cmd） |
| `poc/workspacevfs/fuseadapter` 独立模块 | `go vet`、`go test` 通过；`GOOS=darwin` arm64/amd64 编译通过 |
| 主模块 darwin arm64/amd64 | `go build ./poc/... ./cmd/sandbox-workspace-vfs/` 通过 |
| 补丁链/bundle | 见 §1 |
| `golangci-lint` | **未安装，未运行**（与交付一致） |
| `-race` | **跑不了**（无 gcc），并发结论只靠崩溃复现与锁序分析 |

---

## 9. 剩余问题

| # | 级别 | 位置 | 问题 |
| --- | --- | --- | --- |
| 1 | **阻塞条件（既有）** | `poc/workspacevfs/vfs/fs.go:447-468`、`node.go:174` | `ReadDir` 与同目录 `Rename` 并发仍 panic（nil 指针），0.03 s 复现；`fuseadapter` 多线程，挂载点可触发。报告 §2.3 写成已修，需改口径或修代码 |
| 2 | 中 | `poc/workspacevfs/vfs/fs.go:466` | 解锁后读 `child.name`，与 `rename` 的 `source.name = targetName`（`fs.go:674`）构成数据竞争（`-race` 不可用，未实测，代码可判定） |
| 3 | 中 | `poc/workspacevfs/vfs/lazytree_test.go:244-289` | 新增并发测试对写路径 panic 是偶发命中（旧树 50 次中 1 次），不能作为稳定反证；也没有覆盖读路径 panic |
| 4 | 低 | `poc/workspacevfs/vfs/fs.go:508-513` 等 4 处 | `loadDirLocked` 在 `f.mu` 写锁内做对象取回/解码，罕见窗口会阻塞全部并发操作；无死锁，但建议注释说明或改「锁外加载」 |
| 5 | 低 | `poc/workspacevfs/vfs/read.go:281` | `SetRetention` 用 `context.Background()` 做 IO，调用方无法取消；建议注释说明 |
| 6 | 低（报告口径） | `REPORT-v8.md` §2.3、§2.6 | ①「remove 顺带修正未加载时误报 ErrNotFound」不成立（`ensurePath` 已加载父目录，旧树也通过）；②C/B=1.006 与「+2.7%」不可复现为定值，跨轮数据混用，建议给配对差值范围 |
| 7 | 低（报告口径） | `REPORT-v8.md` §2.1 | 与 P0 前实现的差异还有「未读条目的 size/hash 被 lookup 覆盖」这一处有意变化，应写明，否则「与旧实现一致」不严谨 |

---

## 10. 未验证清单

- **mount 模式**：无 `/bin/fusermount`，未跑；因此「FUSE 下 ReadDir panic 的实际影响」是从代码与 `SingleThreaded: false` 推断，未在真实挂载上复现。
- **e2e / kind**：无集群、无 Docker，未跑。
- **`-race`**：无 gcc，未跑；并发结论基于崩溃复现、锁序与代码审查。
- **macOS 实机**：只做了 `GOOS=darwin` 交叉编译，未在 macOS 上运行；FUSE 行为未验证。
- **`fix` 类轨迹、冷启动 fold / mount 指标**：未跑。
- **`golangci-lint`**：未安装，未运行。
- **cilium 数据**：本轮由我 `prepare` 复现（45 957 对象 / 217.66 MB / 同一 snapshot id），hit ratio、planFiles、journal、热集分布均复现；但会话绝对时间受机器负载影响（±10%），不作为结论。

---

## 11. 复现命令摘要

```bash
# 还原
git clone <bundle> cleanclone && git -C cleanclone rev-parse HEAD^{tree}   # 0483496c…
git -C cleanclone worktree add -b review-chain /tmp/wt 92f7e358
for p in 00*.patch; do git -C /tmp/wt apply --index --whitespace=nowarn "$p"; done
git -C /tmp/wt write-tree                                                  # 0483496c…

# 堆回归：旧树失败
cp fold_heap_test.go /tmp/wt-old/poc/workspacevfs/access/
go test ./poc/workspacevfs/access/ -run 'TestFoldHeapKeeps' -v

# 读路径 panic（新树）
go test ./poc/workspacevfs/vfs/ -run TestZZReadDirRenameRace -count=1

# harness
rwbench prepare --repo-root /tmp/wt --data D --results R --snapshot-reps 1
rwbench run --repo-root /tmp/wt --data D --results R --repos cilium \
  --classes bulk --variants B,C --modes proc --reps 2 --run-id v8new
rwbench run --repo-root /tmp/wt-old --data D --results R --repos cilium \
  --classes bulk --variants B,C --modes proc --reps 2 --run-id v8old
```

探针文件（`zz_*_test.go`、差分探针）只在 `/tmp` 的审查 worktree 中存在，未进入被评审的树；`/workspace` 仓库未做任何提交或分支变更。
