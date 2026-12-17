# Workspace VFS PoC 第三轮验收报告（P3 修复复验）

复验对象：commit `fe45959`（父 `8dfc9bc`，祖父 `41fe9a7`）
基线：`92f7e358dcd597397163041082b44fe58c90bcb2`　分支：`poc/workspace-vfs-20261217`
复验日期：2026-12-17　复验方：测试工程师（独立执行）　工作语言：中文

---

## 0. 结论（先行）

**通过，可交付（PoC 标准）。** 上一轮 3 个 P3 全部按预期修复：

| 项 | 结论 | 独立证据 |
| --- | --- | --- |
| R2-1 EOF 成功短读的计时/命中/策略学习 | **已修复** | 超额缓冲读 `(10, io.EOF)`：`firstReadUs=957µs`（上一版为 0）；journal 有 `readat` 记录且无 `err`；dry-run 模型写入 `a.txt`；热缓存下同一读 `hits=1` |
| R2-2 只读卷 O_CREATE 三种情形 | **已修复** | 缺失路径→`ErrReadOnly`；已存在文件→打开成功且可读；已存在+`O_EXCL`→`ErrExists`；已存在目录→`ErrIsDir`；`O_RDWR`→`ErrReadOnly`；CWD 无残留文件 |
| R2-3 `cat` 越尾 offset | **已修复** | `offset==size`→退出 0、0 字节；`offset>size`→退出 1（`invalid read range`）；负 offset→退出 1；README 示例仍精确输出 4096 字节 |

门禁全绿（85 个测试、lint 0 issues、darwin 双架构编译+vet），产物与 `files.txt`/`stat.txt` 自洽，共享文件零改动；3 个新增回归测试在父提交 `8dfc9bc` 上均失败，证明测试真正锁住根因。**未发现阻塞性回归。**

剩余为非阻塞项：`-race` 与 macOS 实机仍缺、基准未重跑、只读卷 O_CREATE 与 symlink 的行为不对称（P3 观察，见 §4）。

---

## 1. 产物还原与一致性

| 检查 | 结果 |
| --- | --- |
| 0001+0002+0003 顺序打补丁 | 三次 `apply --check`/`apply` 全部通过（0001 仍有 1 条 Markdown 尾随空行告警，无影响） |
| 补丁后 tree | `d5a75e3cde671815d9ef08d84f3cc5c4d2c73709` |
| bundle 路径 | `git bundle verify` 通过；HEAD `fe45959`，tree `d5a75e3c…`，与补丁路径**完全一致** |
| commit 链 | `fe45959` → `8dfc9bc` → `41fe9a7`，与 `commit.txt` 一致 |
| 文件清单 | 53 项，与 `files.txt` 逐项一致，全部为新增（无 M/D） |
| 共享文件 | `go.mod` `go.sum` `Makefile` `controllers` `internal` `extensions` `api` `clients` `sandbox-router` `helm` `k8s` `olm`：**零改动** |
| 本次改动 | 9 文件 +230/−15，限定在 `poc/workspacevfs/{access,vfs,README}`、`cmd/sandbox-workspace-vfs`、`docs/` |
| 分支状态 | 本地分支 `poc/verify-v3` / `poc/bundle-v3`，非 detached；未 push |

---

## 2. 三项聚焦验证（任务 2）

### 2.1 R2-1：EOF 成功短读不再被当作失败

独立探针（`access_eof_probe_test.go`，真实 `vfs.FS` 作为 Core，非交付测试）：

| 场景 | 上一轮（8dfc9bc） | 本轮（fe45959） |
| --- | --- | --- |
| 10 字节文件，`ReadAt(buf=10)` | `firstReadUs>0`，无 err | `firstReadUs=710µs`，journal 无 err |
| 同文件，`ReadAt(buf=20)` → `(10, io.EOF)` | `firstReadUs=0`，journal 写 `"err":"EOF"`，策略不学习 | `firstReadUs=957µs`，journal 为 `{"op":"readat","len":10,"blocks":[0]}`、**无 err**，dry-run 模型含 `a.txt` |
| 热缓存后 `ReadAt(buf=20)` → `(10, io.EOF)` | 命中不计 | `reads=2 hits=1`，第二次 `bytes_fetched=0`，`firstReadUs=755µs` |
| `ReadAt` 读满 0 字节（off==size） | — | 无 `readat` 记录（`Length==0` 不记录），与文档「returns no bytes and no error to record」一致 |

结论：计时、命中、journal、策略学习四条链路全部把「有字节的 EOF」视为成功读，与 README 新增的保证逐条吻合。

### 2.2 R2-2：只读卷 `O_CREATE` 的三种情形

| 情形 | 期望（v3 文档） | 实测 |
| --- | --- | --- |
| `new.txt` 不存在 + `O_RDONLY\|O_CREATE` | `ErrReadOnly` | `ErrReadOnly: create new.txt`；进程 CWD 未落文件 |
| `a.txt` 已存在 + `O_RDONLY\|O_CREATE` | 成功（POSIX open-or-create） | 成功，句柄读出 `"A"` |
| `a.txt` 已存在 + `O_CREATE\|O_EXCL` | `ErrExists` | `ErrExists` |
| `dir` 已存在 + `O_CREATE` | 本 VFS 不把目录当文件打开 | `ErrIsDir` |
| `a.txt` + `O_RDWR` | `ErrReadOnly` | `ErrReadOnly` |
| 父目录不存在 + `O_CREATE` | `ErrReadOnly`（路径需创建） | `ErrReadOnly`（`checkReadOnlyCreate` 先解析路径，`ErrNotFound` 映射为只读） |

### 2.3 R2-3：`cat` 越尾 offset 的退出码

| 调用 | 退出码 | 输出 | 判定 |
| --- | --- | --- | --- |
| `--offset 10`（=size）`--length 5` | 0 | 0 字节 | 符合文档 |
| `--offset 11`（>size）`--length 5` | 1 | stderr `invalid read range` | 符合文档 |
| `--offset 99`（>size） | 1 | 同上 | 符合文档 |
| `--offset -1 --length 2` | 1 | 参数/范围错误 | 符合文档 |
| `--offset 1048576 --length 4096 --stats`（README 示例） | 0 | 4096 字节，`cmp` 与源文件一致，`read: bytes=4096` | 回归通过 |
| `--offset 6 --length 999`（超尾 length） | 0 | 4 字节（读到尾） | 合理 |

---

## 3. 门禁与回归（任务 3）

| 命令 | 结果 |
| --- | --- |
| `gofmt -l poc cmd/sandbox-workspace-vfs` | 无输出 |
| `go vet ./poc/... ./cmd/sandbox-workspace-vfs/` | 通过 |
| `go test ./poc/... ./cmd/sandbox-workspace-vfs/ -count=1` | 6 包全 ok（access 0.32 s、bench 0.59 s、format 0.01 s、store 0.11 s、vfs 2.06 s、cmd 0.10 s） |
| 用例统计 | **85 个顶层 Test，85 PASS / 0 FAIL / 0 SKIP**（access 15、bench 4、format 8、store 12、vfs 43、cmd 3），较上轮 83 +2 |
| 稳定性 | `-shuffle=on` 连跑 2 次，每轮 6 包全 ok |
| 覆盖率 | access 74.3%（+0.1）、bench 67.1%、format 71.9%、store 57.6%、vfs 74.2%（+0.2）、cmd 14.6%（+1.0） |
| `golangci-lint`（仓库固定 v2） | **0 issues** |
| `GOOS=darwin GOARCH=arm64/amd64` | build、vet、`go test -exec /bin/true -run '^$'` 全部通过（Mach-O `cffaedfe 0c/07`） |
| `-race` | 仍不可用（无 gcc/cc，`-race requires cgo`） |
| 第一轮 16 个黑盒用例 | 全部通过（空文件快照、O_TRUNC、spool 隔离、panic 防护、EOF、rename、symlink、diff、配额、跨进程、只读往返、篡改块） |
| CLI 端到端 | `snapshot`→`stat`→`cat`→`verify`→`restore`+`diff -r` 字节一致；空文件 cat 正常 |

### 回归测试有效性反证

在父提交 `8dfc9bc`（tree `5354cc73…`）上只替换 v3 的测试文件后运行，3 个新增用例**全部失败**，症状与报告一致：

```
FAIL TestEOFShortReadIsASuccessfulRead  access_test.go: the policy did not learn a path read through a short EOF read
FAIL TestReadOnlyVolumeRejectsWrites    overlay_test.go: O_CREATE for an existing file on a read-only volume = read-only volume: create a.txt, want success
FAIL TestCatRejectsOffsetPastEOF        snapshot_test.go: command succeeded and printed "", want an error
```

### 实现走查

- `Observe`/`Record` 改为「`Err != nil && !(Length>0 && errors.Is(Err, io.EOF))` 才算失败」，`firstRead/lastRead/hits/model` 四个分支统一，未见遗漏。
- `checkReadOnlyCreate` 在 `openNode` 之前解析路径：`ErrNotFound → ErrReadOnly`、`O_EXCL → ErrExists`，其余放行并清掉 `O_CREATE`；放行后走的正是普通只读打开路径，不落任何 spool。
- CLI `runCat`：`offset > size` 或负 offset 直接 `format.ErrInvalidRange`，`offset == size` 走正常 EOF 分支；`limited` 语义未破坏。
- 文档（README「Guarantees and limits」、设计文档 §4.3）与实现逐条一致。

---

## 4. 新观察（非阻塞，P3）

1. **只读卷与可写卷对 symlink + `O_CREATE` 的行为不对称**：只读卷清掉 `O_CREATE` 后走解析路径，会**跟随** symlink 打开目标（返回 nil，符合 POSIX）；可写卷仍返回 `ErrUnsupported`（`openNode` 对 `O_CREATE` 只查 dirent）。这是既有差异在新路径上显形，只读侧无写风险，建议后续统一（可写侧改为「清掉 `O_CREATE` 再解析」）。
2. `-race` 仍不可用，第一轮指出的两处可疑竞态（`n.chunks` 双锁、`observerSlot.inner`）未变，仓库测试也未新增竞态用例。
3. 基准仍是 `8dfc9bc` 之前的数据；本次改动只增加 `errors.Is` 判断与一次 `resolveLocked`，不在热路径块循环内，预期无实质影响，但未复测。
4. `cmd` 覆盖率 14.6%：`snapshot/stat/ls/restore/diff/session/bench` 的 CLI 参数与退出码仍由黑盒脚本覆盖，未进单测。
5. 大规模（百万文件/TB）、FUSE、K8s 多成员、S6 直接对比、持久性（无 fsync/gc）与 macOS 实机仍未验证，与前两轮一致。

---

## 5. 交付判定

| 档位 | 判定 |
| --- | --- |
| P3 修复验收 | **通过**。三项均在根因修复，新增回归测试在父提交上可复现失败。 |
| 作为 PoC 交付 | **达到标准，建议交付**。产物自洽、门禁全绿、文档同步、无阻塞回归。 |
| 作为产品级交付 | 仍缺 `-race`、macOS 实机、大规模/FUSE 验证；建议顺手统一 §4.1 的 symlink 语义。 |

**结论：本轮可交付。** 前两轮发现的 9 处问题（6 缺陷 + 3 行为回归）至此全部关闭；遗留项均为环境限制或规模类验证，不阻塞 PoC 结论。

---

## 附录：本轮独立用例

- 第一轮 16 个边界/并发用例（未改动，全部通过）
- 第二轮 5 个行为探针（`regression_probe_test.go`，全部通过；`TestReadOnlyCreatePolicy` 已扩展为六种情形）
- 第三轮新增/改写：
  - `TestAccessEOFShortReadIsSuccess`（计时 + journal + 模型学习）
  - `TestAccessEOFShortReadCountsAsHit`（热缓存 EOF 读的命中计数）
  - `TestCreateOnSymlink`（只读/可写卷的 symlink O_CREATE 对照）
  - `TestReadOnlyCreateMissingParent`（父目录不存在时仍返回 `ErrReadOnly`）
- 运行方式：独立 module + `go.work` 指向打过 `0001+0002+0003` 的 checkout，`GOCACHE=/workspace/gocache go test ./... -count=1 -v`
