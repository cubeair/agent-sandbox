# Workspace VFS PoC 独立验收报告

验证对象：`poc/workspacevfs` + `cmd/sandbox-workspace-vfs` + `docs/poc-workspace-vfs.md`
基线 commit：`92f7e358dcd597397163041082b44fe58c90bcb2`　交付提交：`41fe9a70199e31dd13e6501e98b0d4ec27bae856`
验证日期：2026-12-17　验证方：测试工程师（独立执行）　工作语言：中文

---

## 0. 结论（先行）

**核心判断：补丁与材料完整性、门禁、跨平台编译三项全部符合交付报告；但独立黑盒测试发现 6 处与"产品级"要求不符的行为，其中 2 处会直接打断 overlay→snapshot 主流程。因此不建议按"产品级"验收，建议作为技术 PoC 有条件交付（修复 P1 后转正式验收）。**

| 严重度 | 数量 | 摘要 |
| --- | --- | --- |
| P1（阻断主流程） | 2 | ①`O_CREATE` 创建空文件后 `Snapshot` 必然失败；②`O_TRUNC` 清空文件后 `Snapshot` 同样失败（同一根因） |
| P2（功能/健壮性） | 3 | ③CLI `cat --length` 失效，README 示例输出可被证伪；④同一 spool 目录被两个卷复用会静默串写；⑤tree/file 元数据尺寸不一致时读路径 panic |
| P3（契约/语义） | 2 | ⑥`ReadAt` 在 EOF 返回 `(0,nil)`、越界返回错误，不符合 `io.ReaderAt`；⑦`rename(file, 非空目录)` 返回 `ErrNotEmpty` 而非 `ErrIsDir` |

可直接采信的部分：52 文件补丁干净应用、与 `files.txt` 逐项一致、与 bundle 提交树完全相同、未触碰任何共享文件；`gofmt`/`go vet`/`golangci-lint` 全绿；76 个单测稳定通过；darwin arm64+amd64 交叉编译与 vet 通过；CLI 主链路（snapshot/stat/ls/cat/verify/restore/diff）与退出码 0/1/2/3/4 实测正确。

---

## 1. 材料与环境

材料目录 `/trae/shared/agv2_c8682b99c0e34eb84cad34afa36d375d34ea13ea/vfs-poc-20261217/`：`REPORT.md`、补丁、bundle、`files.txt`、`commit.txt`、`stat.txt`。

> **前置说明（影响验收判定）**：材料中没有 handoff 原文，`§3.3 验收标准` 的具体条文无法逐字比对。本报告的验收项取自任务书的 10 个测试域 + `REPORT.md` §3 的自述覆盖，并在第 4 节逐项标注判定依据。若 handoff 另有量化阈值，需要补充比对。

环境（与交付方不同，属独立复现）：

| 项 | 值 |
| --- | --- |
| Go | 1.25.1 引导，按 `go.mod` 的 `toolchain go1.27.4` 自动下载 go1.27.4 |
| 内核/CPU/内存 | Linux amd64 / 5 vCPU / 9 GiB |
| C 工具链 | **无 gcc/cc**，`apt` 镜像不可达 → `-race` 不可用（`go: -race requires cgo`） |
| 缓存 | `GOCACHE=/workspace/gocache`、`GOMODCACHE=/workspace/gomodcache` |
| 仓库 | `/workspace/vfs-verify`（独立 clone，未 push，未改动既有分支） |
| 黑盒测试 | `/workspace/wsvfs-blackbox`（独立 module，仅 import 交付包导出 API） |

---

## 2. 补丁与仓库边界（任务 1）

| 检查 | 命令 | 结果 |
| --- | --- | --- |
| clone | `git clone https://github.com/cubeair/agent-sandbox.git` | HEAD `472e3b5b` |
| 检出基线+建分支 | `git checkout -b poc/verify-vfs 92f7e358` | 分支 `poc/verify-vfs`，非 detached |
| 补丁可应用 | `git apply --check <patch>` / `git apply <patch>` | 退出码 0 / 0；仅 1 条告警“new blank line at EOF”（位于 `bench/results/.../w1/report.md`，Markdown，无影响） |
| 文件数 | `git status --porcelain -uall` | 52 项，**全部为新增（`??`）** |
| 与清单一致 | `diff files.txt <(实际列表)` | **完全一致，无差异** |
| 共享文件 | `git status` 过滤 `go.mod go.sum Makefile controllers internal extensions api clients sandbox-router helm k8s olm cmd/agent-sandbox-controller` | **0 改动** |
| 规模 | `wc -l` | 52 文件 52,755 行；Go 43 个（10 个测试），非测试 8,848 行 + 测试 3,381 行；文档 727+115 行 —— 与 `stat.txt`/`REPORT.md` 一致 |
| bundle | `git bundle verify` | 通过；需 `92f7e358`，含 `41fe9a70` |
| 补丁 ≡ bundle | `git write-tree`（补丁工作树）vs `git rev-parse FETCH_HEAD^{tree}` | 均为 `2658be99c290f4346cd3bedf527865f2eab64a44`，**内容完全一致** |

**判定：通过。** 交付物自洽，改动面严格限定在 `poc/`、`cmd/sandbox-workspace-vfs/`、`docs/`，与主工作区无冲突面。

---

## 3. 门禁与跨平台（任务 2、4）

| 命令 | 结果 |
| --- | --- |
| `gofmt -l poc cmd/sandbox-workspace-vfs` | 无输出 |
| `go vet ./poc/... ./cmd/sandbox-workspace-vfs/` | 通过（9.4 s） |
| `go test ./poc/... -count=1` | 5 包全 ok：access 0.23 s / bench 0.46 s / format 0.006 s / store 0.09 s / vfs 1.96 s |
| 用例数 | **76 个顶层 Test，0 FAIL，0 SKIP**（access 14、bench 4、format 8、store 12、vfs 38） |
| 稳定性 | `-shuffle=on` 连跑 3 次全绿，无顺序依赖/无抖动 |
| 覆盖率 | access 74.2%、bench 67.1%、format 71.9%、store 57.6%、vfs 73.4% |
| `golangci-lint`（仓库固定 v2，经 `go tool -modfile dev/tools/go.mod`） | **0 issues**（与报告一致） |
| `GOOS=darwin GOARCH=arm64 go build/go vet` | 通过；产物 Mach-O `cf fa ed fe 0c ...`（ARM64） |
| `GOOS=darwin GOARCH=amd64 go build/go vet` | 通过；产物 `cf fa ed fe 07 ...`（x86_64） |
| `-race` | **不可用**：无 cgo 工具链，`go test -race` 报 `-race requires cgo` |
| 微基准复核 | `ReadAtWarm 1753 ns/0 allocs`、`ReadAtCold 764 µs/85.8 MB/s`、`CacheGetWarm 16.7 ns`、`BuildChunking 791 MB/s` —— 与报告 §5 同数量级（机器不同，数值不必一致） |
| CLI 主链路 | `snapshot`（53 文件/3 目录/1 链接/3.0 MiB）→ `stat`（含空文件、symlink）→ `ls` → `cat` 整文件 `cmp` 一致 → `verify` → `restore` + `diff -r` 字节一致 → 重复 snapshot `newObjects=0 reusedObjects=110`（对象复用成立） |
| 退出码 | 无参数=2、路径不存在=1、非法 digest=1、头部损坏=3、缺块=4 —— 与文档语义一致（3/4 分类准确） |

**判定：通过。** 报告 §3 全部声明可复现；唯一差异是本环境无 `-race`，报告已如实标注。

---

## 4. 覆盖矩阵（验收项逐项）

判定口径：通过＝有交付测试且有独立复核；部分＝主路径通过但存在缺口；失败＝独立用例证伪。

| # | 验收项 | 交付自带证据（测试名） | 独立验证 | 判定 |
| --- | --- | --- | --- | --- |
| 1 | 格式与校验（版本/未知字段/尾随数据/块边界/确定性） | `format` 8 个：Digest/ChunkRange/Decode 严格/Entry 校验/FileObject 校验 | 两次构建同 ID、跨布局 Diff 拒绝 | 通过 |
| 2 | 元数据 stat/list/readdir 不物化内容 | `TestStatAndListDoNotFetchContent`、`TestOpenIsLazy` | `TestMetadataOpsFetchNoContent`：Stat/ReadDir/Open 后 `FetchedBytes` 增量为 0 | 通过 |
| 3 | 按需读与范围读（只取覆盖块、EOF/Seek） | `TestReadAtFetchesOnlyCoveringChunks`、`TestReadPastEndAndSeek` | `cat --stats` 显示只取覆盖块；**CLI `--length` 失效**；EOF 契约不符 | 部分（库通过，CLI 失败） |
| 4 | 缓存配额与淘汰 | `TestCacheEvictsDownToQuota`、`TestCacheRetentionSkipsEviction`、`TestCacheDetectsCorruptDiskEntry` | `TestCacheQuotaEviction`：8×32 KiB 灌入 96 KiB 配额，`L2Bytes ≤ 配额` 且有淘汰，字节正确 | 通过 |
| 5 | overlay create/mkdir/write/truncate/rename/remove | overlay 11 个 + `TestRenameIntoOwnSubtreeIsRejected`、`TestRemoveAndNotEmpty` | `TestRenameMatrix` 大部分通过；**创建空文件/O_TRUNC 后 snapshot 失败**；rename 错误码偏差 | 部分（存在 P1） |
| 6 | snapshot/diff/restore | `TestSnapshotFromOverlay`、`TestRestoreRoundTrip`、`TestDiffTypeChanged`、`TestVerify*` | `TestDiffMatrix`（增/删/改/类型变更/字节）、`TestReadOnlySnapshotRoundTrip`（同 ID）、`TestVerifyCatchesTamperedChunk` 全通过；空文件场景失败 | 部分（存在 P1） |
| 7 | 路径逃逸（`..`、symlink） | `TestNormalize`、`TestSymlinkEscapesAreRejected`、`TestSymlinkLoopIsRejected`、`TestRestoreRefusesHostileTarget` | `TestSymlinkBoundaries`：绝对/上跳/`self/../../x` 全部 `ErrPathEscapes`；40 跳放行、41 跳 `ErrSymlinkLoop`；restore 不越界 | 通过 |
| 8 | 缺块/损坏 | `TestMissingAndCorruptChunks`、`TestVerifyDetectsMissingChunk`、`TestLocalDetectsCorruption` | 删块后 `cat`/`verify` 均退出码 4；改头部后 `verify` 退出码 3；篡改等长块 → `ErrChunkCorrupt` | 通过 |
| 9 | 并发读 | `TestConcurrentReadsOfOneFile`、`TestCacheSingleflightFetchesOnce`、`TestSessionConcurrentObserve` | `TestConcurrentReadersWithWriter`（8 读 + 1 写）无错误；**无 `-race`，竞态未证实** | 部分（缺竞态检测） |
| 10 | 进程重启后持久数据复用 | `TestCacheSurvivesRestart` | `TestCrossProcessCacheReuse`：新进程 + 离线 source，整文件从 L2 读出，源取回 0 次 | 通过（缓存层）；spool 层不安全（见 §6 P2-2） |
| 11 | 跨 session 策略隔离与失效 | `TestPrefetchPlanUsesLearnedModel`、`TestPlanSkipsChangedContent`、`TestCorruptModelDegradesToColdStart`、`TestLockIsExclusiveAndStale` 等 14 个 | 仅代码走查：状态目录按 workspace 哈希分目录、模型按 snapshot 哈希 + 内容哈希双重校验 | 部分（隔离无测试） |
| 12 | 补丁/清单/共享文件边界 | — | 见 §2 | 通过 |
| 13 | darwin arm64/amd64 交叉编译与 vet | — | 见 §3 | 通过 |

---

## 5. 独立边界用例（任务 3）

位置：`/workspace/wsvfs-blackbox/vfs_blackbox_test.go`（独立 module，`replace` 到打过补丁的 checkout，**未改动交付代码**）。运行方式见附录 A。

| 用例 | 期望（按 README/docs 承诺） | 实际 | 结论 |
| --- | --- | --- | --- |
| `TestReadAtEOFContract` | EOF 处 `(0, io.EOF)` | `(0, nil)`；越界返回 `invalid read range` | **失败（P3-1）** |
| `TestCraftedSizeMismatch` | 元数据不一致时返回错误 | **panic：`index out of range [1] with length 1`** | **失败（P2-3）** |
| `TestSnapshotAfterCreateEmptyFile` | `touch` 后 snapshot 成功 | `chunk new.txt: open .../f-2: no such file or directory` | **失败（P1-1）** |
| `TestSnapshotAfterZeroLengthWrite` | 写 0 字节可绕过 | 通过（可作临时规避手段） | 通过 |
| `TestSnapshotAfterTruncate` | `O_TRUNC` 后 snapshot 成功 | `chunk a.txt: open .../f-1: no such file or directory` | **失败（P1-2）** |
| `TestSpoolReuseAcrossVolumes` | 两个卷互不干扰 | 新句柄读到另一卷写入的 `BBB...` | **失败（P2-2）** |
| `TestRenameMatrix` | POSIX 语义 | 9/10 通过；`rename(file, 非空目录)` 返回 `ErrNotEmpty` | **部分失败（P3-2）** |
| `TestSymlinkBoundaries` | 40 跳放行、41 跳拒绝、逃逸拒绝 | 全部符合 | 通过 |
| `TestDiffRejectsLayoutMismatch` | 跨布局拒绝 | `ErrUnsupported` | 通过 |
| `TestDiffMatrix` | 增/删/改/类型变更/字节统计 | 全部符合 | 通过 |
| `TestCacheQuotaEviction` | 不超配额、发生淘汰、数据正确 | 符合 | 通过 |
| `TestCrossProcessCacheReuse` | 新进程零回源 | 符合 | 通过 |
| `TestVerifyCatchesTamperedChunk` | 等长篡改被检出 | `ErrChunkCorrupt` | 通过 |
| `TestReadOnlySnapshotRoundTrip` | 只读卷拒绝写、快照同 ID | 符合 | 通过 |
| `TestMetadataOpsFetchNoContent` | 元数据操作不取内容 | 符合 | 通过 |

统计：**9 通过 / 5 失败 / 1 部分失败**（15 个用例）。

---

## 6. 缺陷与风险清单

### P1-1 创建空文件后 `Snapshot` 必然失败

- 复现：`Open(p, O_CREATE|O_RDWR)` → `Close()` → `Snapshot()` → 报 `chunk <name>: open <spool>/f-N: no such file or directory`。
- 根因：`handle.go` 的 `openNode` 把新节点标为 `spooled=true` 并算好 `spoolPath`，但**不创建文件**；`snapshot.go` 对 `spooled` 节点直接 `chunkFile(spoolPath)`，`os.Open` 失败。
- 影响：`touch` 是 agent 最常见动作之一（占位文件、`>` 重定向、先创建后异步写）。一旦 overlay 里出现空文件，整个快照写入失败，`snapshot → diff → restore` 链路中断。
- 临时规避：对空文件写一次 0 字节（`Write(nil)`）会创建 spool 文件，之后快照成功（已用 `TestSnapshotAfterZeroLengthWrite` 证实）。
- 建议修复点：`handle.go` 创建/`resetToEmpty` 时 `os.OpenFile(spoolPath, O_CREATE, 0600)`；或 `snapshot.go` 对不存在的 spool 文件按空内容处理。

### P1-2 `O_TRUNC` 清空后 `Snapshot` 失败（同源）

- 复现：`Open(existing, O_RDWR|O_TRUNC)` → `Close()` → `Snapshot()` → 同上错误。
- 根因：`resetToEmpty` 只置标志、不落文件；与 P1-1 共用 `snapshot.go` 的 `chunkFile(spoolPath)` 路径。
- 影响：截断是日志/结果文件重写的常规操作，与 P1-1 合并计为"overlay 空内容不可快照"。
- 备注：交付测试 `TestTruncDoNotTouchSpoolForOTrunc` 在 `O_TRUNC` 后**总是再写一次**，因此未暴露该缺陷。

### P2-1 CLI `cat --length` 失效（且 README 示例被证伪）

- 复现（3.0 MiB 文件，README 原样命令）：
  `cat --offset 1048576 --length 4096 --stats` → 实际输出 **2,097,152 字节**，`read: bytes=2097152`；README 承诺 `read: bytes=4096`。
  另一例：11 字节文件 `--offset 2 --length 3` 输出 9 字节。
- 根因：`cmd/sandbox-workspace-vfs/snapshot.go` 的 cat 循环在 `remaining` 减到 0 后，把 0 当作"读到文件尾"，继续按 64 KiB 读，直到 EOF。
- 影响：任何依赖 `--length` 做范围读取/断点续读的脚本会拿到整个文件尾；README 快速上手示例输出不可复现。库层 `ReadAt` 本身正确，`session`/bench 不受影响。
- 加固建议：区分"未指定 length"与"remaining==0"，并在 `remaining==0` 时 `break`；`cmd` 包目前**没有任何测试**，建议至少补一条 CLI 范围读用例。

### P2-2 同一 spool 目录被两个卷（或两个进程）复用会静默串写

- 复现：卷 A 写 `a.txt="AAA3456789"`；卷 B 用**同一 `SpoolDir`** 写 `a.txt="BBB3456789"`；卷 A 重新打开句柄读到 `"BBB3456789"`。
- 根因：spool 文件名是进程内自增序号 `f-%d`（`read.go`），新进程序号从头开始，`os.Rename` 覆盖同路径；`Close()` 在调用方提供 spool 时保留目录，明确允许"写入数据存活"。
- 影响：`SpoolDir` 若被当作跨 session 的持久目录复用（这是文档暗示的用法），会**静默返回其他会话的字节**，属数据正确性问题；已打开的旧句柄因 inode 未变而不受影响，更隐蔽。
- 建议：spool 文件加入卷/进程唯一前缀（如随机 nonce 或 snapshot ID），或在文档中明确"SpoolDir 必须每会话独立，不是持久化机制"。

### P2-3 tree/file 元数据尺寸不一致时读路径 panic

- 复现（crafted snapshot：tree 声明文件 1 MiB+4 字节，file object 只有 4 字节/1 块）：首次 `ReadAt` 正常（用 object.Size），**第二次** `ReadAt(off=1 MiB)` panic：`index out of range [1] with length 1`。
- 根因：`read.go` 的 `fileChunks` 首次返回 `object.Size`、命中缓存后返回 `n.size`（tree 尺寸），两次语义不一致；`readBaseAt` 直接用该尺寸算块区间并 `chunks[index]` 取值，**无边界检查**。
- 影响：进程级崩溃。当前威胁模型"存储可信"降低了触发概率，但部分写入、未来 S6/远端适配器、手工修复都可能产生该不一致；`Verify` 能检出（`entry.Size != object.Size`），但读路径不应以 panic 收场。
- 建议：`fileChunks` 统一返回 object.Size 并与 tree 尺寸比对；`readBaseAt` 取块前做 `index < len(chunks)` 防御。

### P3-1 `ReadAt` 的 EOF 契约

- `off == size` 返回 `(0,nil)`；`off > size` 返回 `ErrInvalidRange`。`io.ReaderAt` 约定应为 `io.EOF`。`io.Copy`/`io.ReadFull` 等组合器遇到 `(0,nil)` 会空转（CLI 自己的 cat 循环已特判，故 CLI 未受影响）。
- 交付测试 `TestReadPastEndAndSeek` 显式断言了 `(0,nil)`，说明是**有意取舍**，但与标准库契约冲突，README 也未声明。建议改返回 `io.EOF`（内部错误仍可保留 `ErrInvalidRange`）。

### P3-2 `rename(file, 非空目录)` 的错误码

- 返回 `ErrNotEmpty`，POSIX 为 `EISDIR`。仅影响按错误类型分支的调用方；`rename(file, 空目录)` 能正确返回 `ErrIsDir`。

### P3-3 CLI 语义细节（不阻断）

- `stat` 对 symlink 会跟随（无 `lstat` 开关），想要链接自身元数据只能靠 `ls`。
- 非法 snapshot ID（如 `deadbeef`）退出码为 1，而不是"用法错误"2；报告只承诺了 0/1/2/3/4 的存在，未定义映射，属可选改进。

---

## 7. 缺口与无法验证项

1. **handoff §3.3 原文缺失**，只能按任务书 10 个测试域与报告 §3 自述比对；量化门槛（如 P95 首读、内存上限）无法判定。
2. **`-race` 不可用**（无 gcc，apt 源不可达），并发正确性只做了无错运行，未做竞态检测。**代码走查发现两处可疑数据竞争**，建议在有 C 工具链的环境补跑：
   - `n.chunks`：`read.go` 在 `chunkMu` 下读，`fs.go` 的 `resetToEmpty` 在 `n.mu` 下写（两把锁保护同一字段），`O_TRUNC` 与并发读可能触发。
   - `cmd/session.go` 的 `observerSlot.inner`：`set()` 写入与 `access.Start` 启动的预取 goroutine 的 `Observe` 读之间没有同步。
3. **macOS 实机未跑**：APFS 大小写、目录 fsync、`os.Root` 行为、时间精度均只做了交叉编译与代码推理（报告已如实标注）。
4. **CLI 包零测试**（`cmd/sandbox-workspace-vfs/` 无 `_test.go`），P2-1 正是该缺口的直接后果。
5. **跨 workspace 策略隔离无测试**：隔离靠状态目录按 workspace 哈希分区（代码可读性好），但没有"两个 WorkspaceID 不共享模型"的用例；模型失效侧有 `TestPlanSkipsChangedContent` 覆盖。
6. **规模与形态**：仅 8k 文件/160 MiB 与 201 文件/52 MiB；百万文件、TB 级、远端对象存储、FUSE 挂载、K8s 多成员合并均未验证（报告已列为未完成项）。
7. **持久性语义**：对象写入不 fsync、无 `gc` 清理孤儿对象/缺块快照；崩溃后依赖 `verify` 报错，无自愈路径（报告已承认）。
8. **S6 加载器直接对比未做**；变体 A 用本包 `Restore` 等价实现（handoff 允许）。
9. 基准只复核了数量级，未复跑 A/B/C 三变体（需约 7 GB 工作负载与数分钟），报告 §4 的结论未独立证伪。
10. **P1 缺陷的可达性**：CLI 没有写入类命令，P1-1/P1-2 只影响库调用方（未来 FUSE/agent SDK 接入路径），不影响当前 CLI 演示；这也是交付自测未发现的原因。

---

## 8. 是否建议交付

| 档位 | 结论 |
| --- | --- |
| 作为"技术 PoC / 可行性验证" | **建议接受**。架构、按需读、缓存、overlay、快照差异、路径逃逸防护、跨平台编译均达到 PoC 目标，且有可复现的量化数据。 |
| 作为"产品级交付" | **不建议**。需先修复 P1-1/P1-2（空内容不可快照）与 P2-1（CLI 范围读），并为 P2-3 增加边界检查；同时把 spool 的单进程约束写进 README"Guarantees and limits"。 |

交付前的最小整改清单（按优先级）：

1. 修复空文件/`O_TRUNC` 的 spool 落盘，补两条回归测试（失败用例已备：`TestSnapshotAfterCreateEmptyFile`、`TestSnapshotAfterTruncate`）。
2. 修复 `cat --length`，补 cmd 包首个测试，并回归 README 示例输出。
3. `readBaseAt` 增加块索引边界检查，`fileChunks` 统一尺寸语义，补 crafted-metadata 用例（`TestCraftedSizeMismatch`）。
4. spool 文件名加会话唯一前缀，或显式声明"SpoolDir 必须每会话独立"。
5. （可选）`ReadAt` 返回 `io.EOF`；`rename` 错误码对齐 POSIX；补 `-race` 与 macOS 实机回归。

---

## 附录 A：黑盒测试复现方式

```bash
# 1) 在打补丁的 checkout 旁建立独立 module
mkdir wsvfs-blackbox && cd wsvfs-blackbox
cat > go.mod <<'EOF'
module wsvfs-blackbox
go 1.26.0
require sigs.k8s.io/agent-sandbox v0.0.0
replace sigs.k8s.io/agent-sandbox => /workspace/vfs-verify
EOF
cat > go.work <<'EOF'
go 1.26.0
toolchain go1.27.4
use .
use /workspace/vfs-verify
EOF
cp <本报告附件 vfs_blackbox_test.go> .
GOCACHE=/workspace/gocache go test ./... -count=1 -v
```

本次实际结果：`9 PASS / 5 FAIL / 1 部分 FAIL`，失败项即 §6 的 P1-1、P1-2、P2-2、P2-3、P3-1、P3-2（P2-1 由 CLI 手工用例覆盖）。

## 附录 B：关键命令

```bash
git clone https://github.com/cubeair/agent-sandbox.git vfs-verify
git -C vfs-verify checkout -b poc/verify-vfs 92f7e358dcd597397163041082b44fe58c90bcb2
git -C vfs-verify apply --check <patch> && git -C vfs-verify apply <patch>
gofmt -l poc cmd/sandbox-workspace-vfs
go vet ./poc/... ./cmd/sandbox-workspace-vfs/
go test ./poc/... -count=1
go test ./poc/... -count=1 -cover
go test ./poc/... -count=1 -shuffle=on        # ×3
go tool -modfile dev/tools/go.mod golangci-lint run --config=dev/tools/.golangci.yaml ./poc/... ./cmd/sandbox-workspace-vfs/
GOOS=darwin GOARCH=arm64 go build -o /tmp/vfs-darwin-arm64 ./cmd/sandbox-workspace-vfs/
GOOS=darwin GOARCH=amd64 go build -o /tmp/vfs-darwin-amd64 ./cmd/sandbox-workspace-vfs/
GOOS=darwin GOARCH=arm64 go vet ./poc/... ./cmd/sandbox-workspace-vfs/
GOOS=darwin GOARCH=amd64 go vet ./poc/... ./cmd/sandbox-workspace-vfs/
git bundle verify <bundle>
git fetch <bundle> refs/heads/poc/workspace-vfs-20261217 && git rev-parse FETCH_HEAD^{tree}
```
