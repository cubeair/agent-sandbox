# P0 复核：读路径并发崩溃 + 结构写锁重构（`3dea4325` / tree `eb473c72`）

评审日期：2026-12-18　评审人：代码评审工程师（只读审查 + 独立反证 + 同机复跑）
评审对象：`/trae/shared/agv2_c8682b99c0e34eb84cad34afa36d375d34ea13ea/vfs-poc-20261217/`
（`0012` 补丁、`REPORT-v9.md`、`evidence-p0-round3-20261217.log`、`poc-workspace-vfs-20261217.bundle`）

---

## 0. 结论

**通过（无阻塞项）。**

上一轮的阻塞条件（`ReadDir` × `Rename` 读路径 nil 指针崩溃）已被真正修掉：用同一测试在 `c4291b65` 上 3/3 复现 panic，在 `3dea4325` 上 `-count=10` 全绿；修法是锁内拷贝「map 键名 + 子节点」，没有再读 `node.name`，不是绕过。`lockLoadedDirs` 的锁外解码 + 锁内重解析重试在语义上成立，我做了 3 轮高争用压测（约 55–79 万次结构操作 / 3 秒）没有活锁、没有 panic、锁没有被破坏。bundle、补丁链、门禁、harness 数字均可复现。

非阻塞建议 5 条（§7），主要是 `lockLoadedDirs` 重试循环缺 ctx 检查/重试上限，以及报告两处措辞。

---

## 1. 读路径 panic（第 1 项）

### 1.1 修法确认

`poc/workspacevfs/vfs/fs.go:488-509`：

```go
type listed struct { name string; child *node }
f.mu.RLock()
entries := make([]listed, 0, len(n.children))
for name, child := range n.children {
    if child.removed { continue }
    entries = append(entries, listed{name: name, child: child})
}
f.mu.RUnlock()
slices.SortFunc(entries, ...)
for _, entry := range entries {
    out = append(out, DirEntry{Name: entry.name, Attr: entry.child.attr()})
}
```

名字来自 `children` 的键（`Rename` 不改键，只在锁内 `delete`/插入并改 `node.name`），子节点指针也来自同一临界区，解锁后不再读 `node.name`。`attr()` 自带 `n.mu`，节点被删/改名后字段仍有效。我检查了 vfs 包内 `node.name` 的全部使用点，只剩 `fs.go:681-682`（`Rename` 写锁内），没有其它解锁后读取的路径。这是根治，不是降级或绕过。

### 1.2 反证（旧提交必须失败）

把 `TestConcurrentReadDirAndRename` 原样拷到 `c4291b65` 的 worktree（只加测试、不改实现）：

```text
panic: runtime error: invalid memory address or nil pointer dereference
vfs.(*node).attr(0x0?)            node.go:174
vfs.(*FS).readDir(...)            fs.go:466
vfs.(*FS).ReadDir(...)            fs.go:427
```

3 次运行 3 次 panic（不是偶发），与交付的 0.079 s 复现一致。

### 1.3 修复后

- `TestConcurrentReadDirAndRename`：`-count=5`、`-count=10` 全过（单次 0.32–0.38 s）。
- 三个并发测试一起 `-count=5`：全过。
- 整个 `vfs` 包 `-count=2`：通过（14.8 s）。
- 测试结束还校验列表仍是 256 项，能同时发现「少项/空名/nil 属性」这类静默错误。

---

## 2. `lockLoadedDirs`（第 2 项）

### 2.1 实现

`poc/workspacevfs/vfs/fs.go:254-282`：锁外对每个路径 `resolve` + `loadDir`，拿写锁后用 `resolveLoadedLocked` 逐路径比较**指针身份**，全部一致才返回（锁仍持有）；否则解锁重来。四个结构写入口全部改用它（`handle.go:130`、`fs.go:538` mkdir、`fs.go:581` remove、`fs.go:647` rename 的源/目标父目录），`ensurePath` 已删除且无残留引用。

语义核对：

- 路径在锁外被 rename 换成**另一个已加载**目录 → 指针不同 → 重试，正确。
- 换成**未加载**目录 → 指针不同（且后续解析会失败）→ 重试；重试的 `resolve` 会加载它，正确。
- 换走又换回（ABA）→ 指针相同，放行；此时子 map 仍是那个已加载节点的 map，加锁后看到的是最新内容，正确。
- 目标路径变成文件/不存在 → `resolve` 返回 `ErrNotDir`/`ErrNotFound`。
- 错误路径不会带着锁返回：只有 `stable` 分支返回值时锁才被持有，调用方在 `err != nil` 之后才 `defer f.mu.Unlock()`。

顺带的行为修正是对的：旧代码 `remove`/`rename` 在父路径是文件时会把文件节点当目录补 `children`，最终报 `ErrNotFound`；新代码先判 kind，返回 `ErrNotDir`，与 POSIX 一致。

### 2.2 活锁 / 饥饿 / 重试上界

- **重试没有上界，也没有 `ctx.Done()` 检查**（`fs.go:255-281` 的 `for` 循环只依赖指针复核）。如果调用方在重试期间取消，目录已加载时 `resolve` 不碰 store，就不会返回取消错误，循环可以继续。这是本轮唯一的新增风险点，但它是「取消不及时」而不是「永不返回」：真正让循环退出的是 rename 停止或路径变化。
- 我用压测验证了实际行为：2 个 goroutine 反复 `b↔c` 改名父目录，2 个 goroutine 在其下 `Mkdir`/`Remove`/`Open(O_CREATE)`/`ReadDir`，跑 3 秒。

```text
ops=791724 renameRounds=531669   PASS (4.23s)
ops=664706 renameRounds=474667   PASS (4.35s)
ops=546020 renameRounds=446603   PASS (4.01s)
```

没有挂起、没有 panic，结构操作持续有进展；结束时 `b`/`c` 之一仍存在。结合 Go mutex 的饥饿模式，单次重试窗口又只有「解锁→重新加锁」这一小段，实际饥饿风险很低。但「没有形式化无饥饿证明」这句话报告写得准确；建议补两件事：循环开头 `if err := ctx.Err(); err != nil { return nil, err }`，以及一个重试上限（例如 1000 次后返回 `ErrBusy` 或 `ctx.Err()`）。

### 2.3 反证测试是否有效

`TestStructuralWriteDecodesOutsideTheLock`（`lazytree_test.go:383`）用 `blockingSource` 卡住 `d01` tree 对象的取回，然后另起 goroutine 抢 `f.mu`；解码占锁则 5 s 超时。这个性质正是本轮要保的，测试设计成立。

但它有两点局限，报告已部分披露，我确认属实：

- 突变（把取回包进 `f.mu.Lock/Unlock`）会因 `loadDir` 再次取读锁而自锁，所以失败原因是自死锁而不是「旧实现」；本质上它是性质测试 + 突变检查，不是能在 `c4291b65` 上跑的回归测试（旧树没有 `lockLoadedDirs`，编译不过）。
- 它直接调用内部 helper，不经过 `Mkdir`；如果以后有人在 `Mkdir` 里绕过 helper 自行解码，这个测试不会发现。可接受，但别把它当成「结构写路径整体不占锁」的证明。

### 2.4 仍留在锁内的两处解码

`fs.go:598`（`Remove` 检查待删目录是否为空）与 `fs.go:671`（`Rename` 检查被替换目标目录是否为空）仍在写锁内 `loadDirLocked`。代码注释与 `docs/poc-workspace-vfs.md:210-222` 都写明了理由和触发条件（目标目录从未被列过）。我核对后确认：这两处只影响「对未列过的目录执行删除/覆盖」这一罕见路径，且 `loadDirLocked` 不取 `dirLoadMu`，不会与 `loadDir` 互等。文档与实现一致。

---

## 3. `SetRetention` 的上下文（第 3 项）

- 签名改为 `SetRetention(ctx, path, grade)`（`read.go:275`）；`resolve` 与 `fileChunks` 都用传入 ctx。
- `access.Core` 接口同步（`policy.go:71`），实现方只有 `vfs.FS` 与测试里的 `fakeCore`（`access_test.go:96`），全仓无其它实现或调用点（`grep SetRetention` 只剩这两处 + 测试）。`go build ./...`、`go vet ./...` 通过。
- `onPrefetched(ctx, job)` 由 worker 传入 `p.ctx`（`policy.go:815`）；`p.ctx = context.WithCancel(context.WithoutCancel(sessionCtx))`，`Close` 里 `pool.stop()` 先 `cancel()` 再 `wg.Wait()`（`policy.go:520-523`、`stop` 实现）。
- **goroutine 泄漏**：池只有固定 worker，`stop()` 取消 + `wg.Wait()` 后 worker 退出；`stop()` 还会清空缓冲队列。retention 本身不另起 goroutine。没有新增泄漏路径。`onDone` 在 worker 内同步执行，若 `SetRetention` 正在取对象，`Close` 会等它返回——是有界等待，不是泄漏。
- 语义变化（非阻塞）：`Close` 取消后，最后一批完成的预取的 retention 提示会以 `context.Canceled` 失败并被忽略（`policy.go:488` 本来就忽略错误）。retention 只影响淘汰偏好，不影响读写，可以接受；但报告里「改为传会话上下文」的说法不够准确——传的是**池上下文**（脱离了会话 ctx，由 `Close` 取消），不是调用方传进 `Session` 的那个 ctx。建议措辞改为「传池上下文，`Close` 时取消」。

---

## 4. 报告口径（第 4 项）

### 4.1 对 v8 的更正

- `REPORT-v8.md` 文首已加更正块，明确指出 §2.3 标题与正文不符、读路径 panic 当时仍在、§2.6 的 C/B 已改为逐对数据。核对属实。
- `v9 §2.4` 说「删除『remove 顺带修正未加载时误报 ErrNotFound』的表述」——v9 里确实没有这句，但 **v8 §2.3 里那句仍在**，v8 的更正块只提了标题和 C/B，没有覆盖它。建议在 v8 更正块补一句，避免旧文档继续带错。

### 4.2 C/B 逐对数据

交付给的四个比值我先复算了一遍，**全部与 CSV 吻合**：

```text
fold  pair1 26899/28624 = 0.940   pair2 29199/27012 = 1.081
bulk  rep1  26732/27378 = 0.976   rep2  26802/27156 = 0.987
```

我和上一轮的 0.967、1.042 **不是同一轮**：0.967 是「两次重复的中位数相除」，1.042 是另一轮的单对；数据也是我自己 `prepare` 的。因此不能直接对齐比较，这一点报告说得没错。

本轮我在同一份新数据上又跑了两个 `--reps 2` 矩阵与一次 fold：

| 轮 | B 会话（rep1/rep2） | C 会话（rep1/rep2） | 逐对比值 | 两 rep 平均 |
| --- | --- | --- | --- | --- |
| r4a | 30 495 / 24 645 ms | 24 905 / 25 678 ms | 0.817 / 1.042 | 0.917 |
| r4b | 24 547 / 26 517 ms | 26 196 / 24 419 ms | 1.067 / 0.921 | 0.991 |
| fold | 25 203 ms | 25 922 ms | 1.029 | — |
| 交付 | 27 378 / 27 156 ms | 26 732 / 26 802 ms | 0.976 / 0.987 | 0.982 |

结论：

- 所有逐对值落在 **0.82–1.08**，两 rep 平均落在 **0.92–0.99**，说明 C 与 B 的差异被运行噪声主导。**「任何小于约 8% 的差异都不应解读为收益」成立**，我的数据甚至更宽（第一轮 rep1 的 B 是整轮第一个会话，OS 页缓存冷，30.5 s，明显离群）。
- 方法上还可以再严一点：harness 每轮会**交替**变体顺序（rep1 B→C，rep2 C→B），所以单个 rep 的比值天然一边偏向 C、一边偏向 B；把两个 rep 平均后才抵消顺序偏差。报告给的是逐对值，读者容易拿单对下结论，建议同时给「两 rep 平均」并注明交替顺序。
- fold 的 0.940 与 1.081 来自两次独立的 fold 调用（每次都跑 B、C），不是同一轮的 rep 对；「fold 的两对」这个说法容易误解，建议写成「两次 fold 各一对」。

---

## 5. bundle、补丁链、门禁、压力

| 项目 | 结果 |
| --- | --- |
| bundle | 干净目录 `git clone` 成功：`3dea4325`、tree `eb473c72b6ea…`、1 574 个提交 |
| 补丁链 | `0001…0012` 顺序 `git apply --index` 到 `92f7e358`，`git write-tree = eb473c72…`，与声明 tree 一致（83 文件、+59 277 行） |
| `gofmt -l poc cmd` | 干净 |
| `go vet ./poc/... ./cmd/sandbox-workspace-vfs/` | 通过（全仓 `go vet ./...` 也通过） |
| `go test ./poc/... ./cmd/sandbox-workspace-vfs/` | 六个包全绿 |
| `fuseadapter` 独立模块 | `go vet`、`go test` 通过；darwin arm64/amd64 编译通过 |
| 主模块 darwin | `./poc/...` + `cmd/sandbox-workspace-vfs` arm64/amd64 编译通过 |
| `golangci-lint` | 未安装，未运行（与报告一致） |
| 并发压力 | 交付测试 `-count=10` 通过；自写争用压测 3 轮通过（见 §2.2） |

harness（重新 `prepare`，与交付数字一致）：

```text
cilium objects=45957 bytes=217659615 snapshot=8ab37721… bulk trace ops=47832
hit ratio C=0.0925（4/4 次）  planFiles=256  journal=3 494 091–138 B
fold 38 ms（交付 35/40 ms）
B journal=0
```

---

## 6. 真实挂载未测（第 6 项）

确认标注如实，没有拿进程内测试冒充挂载结论：

- 环境实测无 `/dev/fuse`、无 `fusermount`/`fusermount3`；`TestMountIntegration` 无 `WSVFS_IN_USERNS=1` 时明确 `t.Skip`，输出「run testdata/mount-integration.sh」。
- 报告 §2.5 与 §3 都写明「读路径的并发正确性只在进程内压力测试中验证，没有在真实挂载上验证」，并指出 `fuseadapter` 的 `SingleThreaded: false`（`transport_linux.go:52`）意味着真实挂载会并发进入 `ReadDir`/`Rename`，单元测试覆盖的是同一代码路径但不能替代挂载实测。
- harness 的 fuse 模式失败信息（`/bin/fusermount` 缺失）也贴出来了，没有把 mount 行写进结果表。

---

## 7. 剩余问题（均为非阻塞）

| # | 级别 | 位置 | 问题 |
| --- | --- | --- | --- |
| 1 | 低 | `poc/workspacevfs/vfs/fs.go:255-281` | 重试循环无 `ctx.Err()` 检查、无重试上限；取消可能不及时。压测未见饥饿，建议补 ctx 检查 + 上限 |
| 2 | 低 | `poc/workspacevfs/access/policy.go:747`、`REPORT-v9.md` §2.3 | 传给 `SetRetention` 的是池上下文（`WithoutCancel` + `Close` 取消），不是会话 ctx；报告措辞应改。另：`Close` 期间完成的预取，其 retention 提示会被取消，属可接受的行为变化，建议写明 |
| 3 | 低 | `poc/workspacevfs/vfs/lazytree_test.go:383` | 锁外解码测试直接调内部 helper、突变靠自死锁生效；性质成立，但不覆盖「调用方绕过 helper」的情形 |
| 4 | 低（文档） | `REPORT-v8.md` §2.3 | v8 仍保留「remove 顺带修正 ErrNotFound」的错误表述，v8 的更正块没有覆盖它；v9 只是不再重复该说法 |
| 5 | 低（口径） | `REPORT-v9.md` §2.4/§2.5 | 逐对 C/B 未给「两 rep 平均」与顺序交替说明；fold 的「两对」来自两次独立调用，措辞易误解 |

---

## 8. 未验证清单

- **真实挂载**：无 `/dev/fuse`、无 `fusermount`，未跑；并发正确性只在进程内验证。
- **e2e / kind**：无集群、无 Docker，未跑。
- **`-race`**：无 gcc，未跑；并发结论基于 panic 反证、压测与代码审查，不等于数据竞争检测器结果。
- **macOS 实机**：只做 `GOOS=darwin` 交叉编译，未运行。
- **`fix` 类轨迹、冷启动 fold/mount 指标**：未跑。
- **`golangci-lint`**：未安装，未运行。
- **harness 绝对时间**：受宿主机页缓存与负载影响（我第一轮 rep1 的 B 为 30.5 s，第二轮同变体 24.5 s），只用于判断「差异是否被噪声主导」，不作为收益/回退结论。

---

## 9. 复现命令摘要

```bash
git clone <bundle> clean && git -C clean rev-parse HEAD^{tree}          # eb473c72…
git -C clean worktree add -b review-chain /tmp/wt 92f7e358
for p in 00*.patch; do git -C /tmp/wt apply --index --whitespace=nowarn "$p"; done
git -C /tmp/wt write-tree                                               # eb473c72…

# 旧树反证（只加测试）
git -C clean worktree add -b review-old /tmp/wt-old c4291b65
cp <新测试> /tmp/wt-old/poc/workspacevfs/vfs/zz_probe_test.go
go test ./poc/workspacevfs/vfs/ -run TestZZConcurrentReadDirAndRename -count=1
# → panic at node.go:174 / fs.go:466

# 新树稳定性
go test ./poc/workspacevfs/vfs/ -run TestConcurrentReadDirAndRename -count=10
go test ./poc/workspacevfs/vfs/ -count=2

# 争用压测：父目录 b↔c 改名 + 结构写 3 秒

# harness
rwbench prepare --repo-root /tmp/wt --data D --results R --snapshot-reps 1
rwbench run  --repo-root /tmp/wt --data D --results R --repos cilium \
  --classes bulk --variants B,C --modes proc --reps 2 --run-id r4a
rwbench run  ... --run-id r4b
rwbench fold --repo cilium --class bulk
```

探针文件（`zz_*_test.go`）只存在于 `/tmp` 的审查 worktree，未进入被评审的树；`/workspace` 仓库未做任何提交或分支变更。
