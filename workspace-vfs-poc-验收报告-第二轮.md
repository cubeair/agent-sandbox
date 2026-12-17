# Workspace VFS PoC 第二轮验收报告（修复复验）

复验对象：commit `8dfc9bc581a50f4fcfdf30631d29fc65a1a18e04`（父 `41fe9a70199e31dd13e6501e98b0d4ec27bae856`）
基线：`92f7e358dcd597397163041082b44fe58c90bcb2`　分支：`poc/workspace-vfs-20261217`
复验日期：2026-12-17　复验方：测试工程师（独立执行）　工作语言：中文

---

## 0. 结论（先行）

**通过。上一轮 6 处缺陷（P1×2 同源、P2×3、P3×2）全部在根因处修复，独立黑盒用例全部转绿，新增回归测试在旧提交上确实会失败。门禁全绿，产物自洽，未发现阻塞交付的回归。**

同时发现 **1 处由 EOF 契约修复带来的下游行为回归**（access/观测层把“返回字节 + io.EOF”的成功短读当作失败读）和 **2 处语义收窄/变化**，均为 P3、不影响数据正确性，建议在进入产品级前处理：

| 级别 | 项 | 状态 |
| --- | --- | --- |
| 已修复 | P1 空文件快照、P1 O_TRUNC 快照、P2 CLI `--length`、P2 spool 跨卷串写、P2 尺寸不一致 panic、P3 EOF 契约、P3 rename 错误码 | **全部验证通过** |
| 新增 P3 | access 层对 `(n>0, io.EOF)` 的短读计为失败：`firstReadUs=0`、`hits` 不计、journal 写 `"err":"EOF"`、策略不学习该路径 | 仅影响使用“超额缓冲”的外部调用方；交付内 trace 用精确长度，不受影响 |
| 新增 P3 | 只读卷对 `O_RDONLY\|O_CREATE` 一律 `ErrReadOnly`，**即便目标文件已存在**（POSIX 允许对已存在文件做无副作用的 O_CREAT 打开）；README 未记录该收窄 | 内部无调用方使用该组合 |
| 新增 P3 | `cat --offset` 越过文件尾由“报错退出 1”变为“输出 0 字节、退出 0” | 与 EOF 契约一致，但会掩盖 offset 笔误 |

**交付判定：达到 PoC 交付标准，可接受。产品级仍缺 `-race`、macOS 实机与上述 P3 处理。**

---

## 1. 产物还原与一致性（任务 1）

| 检查 | 结果 |
| --- | --- |
| 补丁路径 | `0001` `git apply --check`/`apply` 通过（1 条 Markdown 尾随空行告警，无影响）；`0002` check/apply 通过 |
| 补丁后 tree | `5354cc7322e3f7dd71f73af4a24906fe77312c4e` |
| bundle 路径 | `git bundle verify` 通过（需 `92f7e358`）；fetch 后 HEAD `8dfc9bc5…`，tree `5354cc73…` |
| commit 与父 | HEAD `8dfc9bc5…`，父 `41fe9a70…`，与 `commit.txt` 一致 |
| 文件清单 | 实际 53 项，与 `files.txt` **逐项一致**，全部为新增 |
| 共享文件 | `go.mod` `go.sum` `Makefile` `controllers` `internal` `extensions` `api` `clients` `sandbox-router` `helm` `k8s` `olm`：**零改动** |
| 规模 | 53 文件 53,224 行；44 个 Go 文件（11 个测试），与 `stat.txt` 一致 |
| 本提交改动 | 9 文件，+506/−37，全部落在 `poc/`、`cmd/sandbox-workspace-vfs/`、`docs/` |
| 分支状态 | 本地分支 `poc/verify-v2` / `poc/bundle-check`，非 detached；未 push |

**判定：通过。** 两条还原路径产出同一 tree，产物与清单、stat 完全自洽。

---

## 2. 六处缺陷的独立复验（任务 2）

使用第一轮同一套黑盒用例（独立 module，仅 import 导出 API，未改交付代码），另补 5 个行为探针。

| 缺陷 | 用例 | 第一轮（41fe9a7）实测 | 第二轮（8dfc9bc）实测 | 结论 |
| --- | --- | --- | --- | --- |
| P1-1 空文件快照 | `TestSnapshotAfterCreateEmptyFile` + `TestEmptyFileSnapshotRoundTrip` | `chunk new.txt: open ...f-2: no such file` | 冲突破除；快照后 `Verify` 通过，新卷读回空内容、size=0 | 已修复 |
| P1-2 O_TRUNC 快照 | `TestSnapshotAfterTruncate` | `chunk a.txt: open ...f-1: no such file` | 快照成功，读回空内容 | 已修复 |
| P2-1 CLI `--length` | CLI 实测 + 交付新增 `TestCat*` | `--offset 2 --length 3` 输出 98 字节 | `--length 3` 输出 3 字节；README 原样命令输出 `bytes=4096`，与源文件 `cmp` 一致 | 已修复 |
| P2-2 spool 跨卷串写 | `TestSpoolReuseAcrossVolumes` | 新句柄读到 `BBB3456789` | 旧句柄、新句柄均读回自己的 `AAA3456789`；spool 中两个文件 | 已修复 |
| P2-3 尺寸不一致 panic | `TestCraftedSizeMismatch` | `panic: index out of range [1] with length 1` | 两次读均返回 `ErrCorruptManifest`，无 panic | 已修复 |
| P3-1 ReadAt EOF | `TestReadAtEOFContract` + `TestEOFSemantics` | `(0,nil)` / `invalid read range` | 精确读 `(4,nil)`；短读 `(2,io.EOF)`；`off==size`、`off>size` 均 `(0,io.EOF)`；`len(p)==0` 为 `(0,nil)`；`io.ReadFull` → `ErrUnexpectedEOF`；`io.Copy` 正常终止 | 已修复 |
| P3-2 rename 错误码 | `TestRenameMatrix` | `rename(file,非空目录)` = `ErrNotEmpty` | 返回 `ErrIsDir`；`rename(dir,文件)` 仍 `ErrNotDir`，`rename(dir,非空目录)` 仍 `ErrNotEmpty`，被拒操作不改内容 | 已修复 |

第二轮黑盒结果：**原 16 个用例全部 PASS**（含零字节写、symlink 边界、diff 矩阵、缓存配额、跨进程复用、只读卷往返、篡改块校验等），新增 5 个探针全部 PASS（`TestReadOnlyCreatePolicy`、`TestEOFSemantics`、`TestEmptyFileSnapshotRoundTrip`、`TestTruncateGrowThenSnapshot`、`TestCreateExclStillExists`），另 1 个 access 层探针 **FAIL**（见 §5 R2-1）。

### 回归测试是否真正锁住根因（反证）

在干净检出 `41fe9a7`（tree `2658be99…`）上只替换交付的新测试文件后运行，7 个目标用例中 **6 个失败**，症状与第一轮报告逐字一致：

```
FAIL TestSnapshotAfterCreateEmptyFile  open .../f-2: no such file or directory
FAIL TestSnapshotAfterTruncate         open .../f-1: no such file or directory
FAIL TestSharedSpoolDirKeepsVolumesSeparate  first volume reads "BBB3456789"
FAIL TestCraftedFileSizeMismatch       (1, <nil>), want (0, ErrCorruptManifest)
FAIL TestReadPastEndAndSeek            2 byte read ending in io.EOF missing
FAIL TestRenameOntoDirectoryUsesPOSIXErrors  directory not empty: nonempty, want ErrIsDir
FAIL TestCatRangeReadsOnlyRequestedLength    98 bytes / 100 bytes, want 3 / 7
PASS TestCatEmptyFile                  （旧版空文件 cat 本就正确）
```

说明回归测试是“锁缺陷”而非“跟随实现”。

---

## 3. 门禁复跑（任务 3）

| 命令 | 结果 |
| --- | --- |
| `gofmt -l poc cmd/sandbox-workspace-vfs` | 无输出 |
| `go vet ./poc/... ./cmd/sandbox-workspace-vfs/` | 通过 |
| `go test ./poc/... ./cmd/sandbox-workspace-vfs/ -count=1` | 6 包全部 ok（access 0.31 s、bench 0.66 s、format 0.01 s、store 0.15 s、vfs 2.00 s、cmd 0.07 s） |
| 用例统计 | **83 个顶层 Test，83 PASS / 0 FAIL / 0 SKIP**（access 14、bench 4、format 8、store 12、vfs 43、cmd 2），与报告 76→83 一致 |
| 稳定性 | `-shuffle=on` 连跑 2 次，每轮 6 包全 ok |
| 覆盖率 | access 74.2%、bench 67.1%、format 71.9%、store 57.6%、vfs 74.0%（+0.6）、cmd 13.6%（从 0 起步） |
| `golangci-lint`（仓库固定 v2，`go tool -modfile dev/tools/go.mod`） | **0 issues** |
| `GOOS=darwin GOARCH=arm64` build / vet / `go test -exec /bin/true -run '^$'` | 全部通过（Mach-O `cffaedfe 0c`） |
| `GOOS=darwin GOARCH=amd64` 同上 | 全部通过（`cffaedfe 07`） |
| `-race` | 仍不可用：无 gcc/cc，`-race requires cgo` |

CLI 端到端（新二进制）：`snapshot`（3 文件/1 目录/1 链接/3 MiB）→ `stat` → `cat` 整文件与区间 `cmp` 一致 → `verify` → `restore` + `diff -r` 字节一致；空文件 `cat` 退出 0、0 字节；`--length 0` 读到尾、`--length` 超尾返回剩余、`--offset` 越尾输出 0 字节。

---

## 4. 修复实现走查（回归面）

| 变更 | 走查结论 |
| --- | --- |
| `createSpoolFile` 在 `openNode` / `resetToEmpty` 落 0 字节文件 | 建立“spooled ⇒ 磁盘有文件”不变量；失败时节点不入树，无半成品；`resetToEmpty` 删除对 `ENOENT` 的容忍，正确 |
| spool 路径统一 `spoolFile(seq)` + 每卷随机前缀 | 三处拼接全部收敛；`crypto/rand` 失败回退 pid+纳秒；`Close` 对自有 spool 的清理逻辑未变 |
| `fileChunks` 比对 `object.Size != n.size` | 与 `Verify` 判定一致；首次与缓存命中两条路径语义统一 |
| `readBaseAt` 增加 `last >= len(chunks)` 防御 | 越界返回 `ErrCorruptManifest`，不再崩溃 |
| EOF 语义 | `len(p)==0` → `(0,nil)`；`off>=size` → `io.EOF`；`copied<len(p)` → `io.EOF`；spool 路径去掉“抹掉 EOF”的特判，两条路径一致 |
| rename 判定顺序 | 先 `source 非目录 && 目标目录 → ErrIsDir`，再 `ErrNotEmpty`；其余分支不变 |
| CLI `limited` 语义 | 区分“未指定”与“已读满”，递减按实际读出字节，无死循环 |
| 只读卷 `O_CREATE` | 在 `openNode` 之前拦截，避免在进程 CWD 落相对路径文件；代价是见 §5-R2 |

文档：README 新增 EOF 契约、spool 前缀、空文件 spool 三条保证；设计文档 §4.3/§4.4 同步。内容与实现一致。

---

## 5. 新增行为变化与回归（P3）

### R2-1 access/观测层把“成功短读 + io.EOF”当作失败读（真实回归）

- 复现（独立探针 `TestAccessTreatsEOFReadAsFailure`）：
  - 10 字节文件，`ReadAt(buf=10, 0)` → `(10, nil)`：`firstReadUs=700`，journal 无 `err`；
  - 同文件，`ReadAt(buf=20, 0)` → `(10, io.EOF)`：`firstReadUs=0`，`hits` 不增，journal 记录 `"err":"EOF"`。
- 根因：`access/policy.go` 的 `Observe` 开头 `if ev.Err != nil || ev.Length == 0 { return }`；`record.go` 用 `ev.Err == nil` 统计 `firstRead/lastRead/hits`。上一版短读返回 nil，现在返回 `io.EOF`，语义正确但下游按“任何错误＝失败”处理。
- 影响：使用“超额缓冲”的外部调用方（未来 FUSE 适配器按页读、`io.Reader` 包装器）每次尾读都被记为失败：`firstReadUs`、命中率失真，策略不学习该路径（`seen/read` 不记录，后继预取不触发）；journal 里出现伪错误。交付内 bench/session trace 的 `Length` 由 `min(size-offset, chunk)` 生成，读满即 nil，**不受影响**。
- 建议：`Observe`/`Record` 把 `(Length>0 && errors.Is(Err, io.EOF))` 视为成功；或在 `emitRead` 中把“有字节的 EOF”转成 nil 而仅在 `n==0` 时保留 EOF。

### R2-2 只读卷 `O_CREATE` 语义收窄

- 只读卷对 `O_RDONLY|O_CREATE` 一律 `ErrReadOnly`，包括目标已存在（POSIX 下等价于普通打开）。探针 `TestReadOnlyCreatePolicy` 记录该行为，并确认不会在 CWD 落文件。
- 影响：交付内无调用方使用该组合；外部“open or create”惯用法在只读卷会失败。建议仅在文件不存在时拒绝，或至少在 README「Guarantees and limits」写明。

### R2-3 `cat --offset` 越尾从报错变为静默成功

- `cat --offset 99 --length 5`（10 字节文件）现在退出 0、输出 0 字节；上一版退出 1（`invalid read range`）。
- 与 `io.ReaderAt` 对齐后属预期，但会把 offset 笔误当成空文件。建议 CLI 对“零字节且 offset 超过 size”给出 stderr 提示或非零退出。

### R2-4 其他观察（不构成缺陷）

- `openNode` 在持 `f.mu` 写锁期间创建 spool 文件，属一次磁盘 IO 落在结构锁内；正确性无影响，高并发创建时可能有轻微阻塞。
- `newSpoolPrefix` 失败回退 `pid+纳秒`：同一进程内两卷同一纳秒极不可能，可接受。
- 第一轮 P3-3（`stat` 跟随 symlink、非法 snapshot ID 退出码 1）按 v2 报告说明未改，仍为可选改进。
- 第一轮指出的两处可疑数据竞争（`n.chunks` 双锁、`observerSlot.inner`）未改，v2 报告已明确说明理由。

---

## 6. 剩余缺口

1. **`-race` 仍不可用**（无 C 工具链），并发与竞态未在检测器下验证；两处已知可疑点仍在。
2. **macOS 实机未跑**：仅交叉编译、vet、测试二进制编译。
3. **基准未重跑**：`bench/results/20261217/` 仍是 41fe9a7 的数据；修复只增加尺寸比对与边界判断，性能特征应无实质变化，但未复测。bench trace 读满即 nil，不受 EOF 变更影响（已核对生成逻辑）。
4. **新 P3 三项**（R2-1/2/3）待决策与处理。
5. 跨 workspace 策略隔离仍无专门测试；百万文件/TB 级、FUSE、K8s 多成员、S6 直接对比、持久性（无 fsync、无 gc）均与第一轮一致，未在本轮范围内。
6. `cmd` 包覆盖率 13.6%：仅覆盖 `cat` 路径，`snapshot/stat/ls/restore/diff/session/bench` 的 CLI 参数与退出码仍无自动化测试（本轮已用黑盒脚本覆盖主链路）。

---

## 7. 交付判定

| 档位 | 判定 |
| --- | --- |
| 缺陷修复验收 | **通过**。6 处缺陷均在根因处修复，回归测试有效（旧提交上 6/7 失败，症状一致），无阻塞性回归。 |
| 作为 PoC 交付 | **达到标准，建议接受**。产物自洽、门禁全绿、跨平台编译通过、文档同步。 |
| 作为产品级交付 | 仍需：`-race` + macOS 实机、R2-1 的 EOF 语义贯通（access 层）、R2-2/R2-3 决策，以及大规模与 FUSE 验证。 |

建议的最小后续动作（按优先级）：

1. 修 R2-1：把“有字节的 io.EOF”在 access/record 层视为成功读（改动小、影响指标与策略准确性）。
2. 补 R2-2 的处理或文档；给 `cat` 越界 offset 一个明确信号（R2-3）。
3. 在有 C 工具链与 macOS 的环境补 `-race` 与实机回归，顺带处理两处已知竞态。

---

## 附录：本轮使用/新增的独立用例

- 第一轮 15 个边界用例 + 1 个并发读写用例（未改动，全部通过）
- 新增 `regression_probe_test.go`：`TestReadOnlyCreatePolicy`、`TestEOFSemantics`、`TestEmptyFileSnapshotRoundTrip`、`TestTruncateGrowThenSnapshot`、`TestCreateExclStillExists`
- 新增 `access_eof_probe_test.go`：`TestAccessTreatsEOFReadAsFailure`（暴露 R2-1）

运行方式与第一轮相同：独立 module + `go.work` 指向打过 `0001+0002` 的 checkout，`GOCACHE=/workspace/gocache go test ./... -count=1 -v`。
