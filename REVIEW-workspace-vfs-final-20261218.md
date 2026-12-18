# Workspace VFS 最终验收评审

评审日期：2026-12-18
评审方式：只读审查 + 独立复跑；未修改交付代码。
评审对象：`2350c619`，tree `e01bf0d17a1506b95a0a53caed9da633507d1938`，补丁 `0001`–`0021`，基线 `92f7e358`。
证据位置：bundle `/trae/shared/agv2_c8682b99c0e34eb84cad34afa36d375d34ea13ea/vfs-poc-20261217/`；基准 `/trae/shared/agv2_6977cf4df093733066a5cdf75a84b33231042387/wsvfs-agentbench/`；算法/架构文档各在对应共享目录。
环境：Linux amd64，Go 1.27.4，无 gcc；评审时创建 `/dev/fuse` 后可用 `unshare -Urm` 做真实 FUSE 挂载。

## 总体结论

**有条件通过。** 实现和核心指标经独立复跑基本成立，未发现伪造基准数据；但交付证据与文档存在 3 个必须在验收/合并前修正的阻塞项，均为材料层面问题，修复成本低：

1. toolcheck 证据自相矛盾：`verdict.json` 把失败的 truncate 块标成 `equal: true`，与原始 `mount.txt` 和生成器判定式不一致；报告据此写成 16/18 通过。
2. 主文档与 README 仍宣称“无 FUSE、无挂载、元数据在 open 时急加载、依赖 bazil.org/fuse”，与交付代码/tree 直接矛盾。
3. 最终 tree 缺少对应的门禁日志头；bench 报告/judgement 没有 commit/tree 字段。证据无法仅凭交付物追溯到 `e01bf0d1`。

如果验收硬性要求“证据必须可追溯到最终 tree，且不得把失败块标为通过”，当前应判为**阻塞**；修正上述三项后可转为通过。功能代码本身未发现需要重写架构的缺陷。

## 逐项结论

| # | 验收标准 | 结论 | 摘要 |
| --- | --- | --- | --- |
| 1 | 指标客观、无伪造作弊 | 有条件通过 | A/B/C/H 原始 CSV 与聚合一致；C 的 model.json 真实存在；真实模型会话与 key 检查通过。toolcheck 后处理造成数据与结论不一致（阻塞 B1）。 |
| 2 | 无死代码、无过期文档、无冗长注释 | 不通过 | staticcheck 干净；deadcode 发现 2 个未使用导出函数；主文档/README 有多处与实现矛盾（阻塞 B2）；flag/版本位/示例输出测试通过。 |
| 3 | 对接方式正确 | 通过 | FUSE 与 NFS 共用 `ops` 层；挂载参数、DirectMount 回退、只读、statfs、NFS WRITE/COMMIT/SETATTR 均按设计工作。存在少量语义差异（非阻塞）。 |
| 4 | 功能正确 | 通过 | 全量测试通过；真实 FUSE 挂载集成测试通过（含 truncate、只读、并发、statfs）；truncate 回归测试可反证。存在 2 个未覆盖边界（非阻塞）。 |
| 5 | DeepSeek harness 在 VFS 上可用 | 通过 | 2 个真实模型会话 exit 0、工具调用与 `go test` 有日志；mock 对照成立；key 落盘 0 命中。 |
| 6 | 性能与使用方无感 | 有条件通过 | 数字与原始 CSV/复跑一致；小仓库变慢如实报告；限制列清。自适应验收行本身未达标且 `session_done` 噪声大，报告已如实标注。 |
| 7 | 交付完整性 | 有条件通过 | 补丁链重放到 `e01bf0d1`；bundle 裸 clone 可用但 HEAD 缺失；PR #2 停在 `98b95ef1`，落后 8 个提交。 |

## 1. 指标客观、无伪造作弊

### 1.1 A/B/C/H 原始 CSV 与聚合

复核 `wsvfs-agentbench/raw-agent.csv`（36 行，3 仓库 × 4 变体 × 3 次）与 `summary-agent.csv`、`REPORT-agent.md`：

- 所有行 `taskResult=pass`，`readErrors=0`，`mismatches=0`。
- 中位数可复算且与报告一致：
  - agent-sandbox：A 4504 ms、B 5184 ms、C 5056 ms、H 5112 ms。
  - cilium：A 44900 ms、B 22397 ms、C 21739 ms、H 21532 ms。
  - client_golang：A 2567 ms、B 2659 ms、C 2544 ms、H 2631 ms。
- 报告 Headline 的百分比与上述数字吻合（例如 cilium B 22397/44900 = −50.1%，client_golang B 2659/2567 = +3.6%）。
- 小仓库确实变慢，报告如实写出：agent-sandbox B 相对 A +15.1%，client_golang B +3.6%；没有包装成全面收益。

### 1.2 C 组 state dir / 模型确实存在

- 9 个 `model-agentbench-v2/*/model-*/model.json` 均存在，`sessions_observed=3`，`hot` 非空；例如 agent-sandbox rep1：`hot=512`，`folded_journals=3`。
- 原始 CSV 的 C 行：`planFiles=256`（client_golang 为 49），`modelSessions=3`，`prefetchFiles=49–65`，`policyMode=auto`。
- 评审机从最终 tree 重建 CLI 后复跑 W1，也在每个 C 运行目录下生成了 `ws-*/snap-*/model.json`（T1 sessions=3/hot=52，T2 sessions=3/hot=512，T3 sessions=5/hot=365），说明模型不是报告里的占位符。
- W1 的 C/T3 第 4、5 次 `planFiles=0` 不是模型缺失，而是 G1 重叠门禁拦截（实测 Jaccard 0.516854 < 0.75）；`evidence-bench-20261218-final.md` 已单独解释，报告表格也显示 `prefetch_bytes=0`。

### 1.3 预热、缓存清理、seed

- `harness/agent.go` 的 `ensureAgentLearned` 为 C 跑两次未计量学习会话，然后把 state 目录拷入测量会话；学习会话使用独立 cache。
- 每次会话前 `cleanupAgentDirs` 删除 `spool`、`cache` 与 restore 目录；`agent-run-meta-agentbench-v2.json` 记录 `seed=20261217`，三个 `agent/<repo>/session.json` 内的 seed 也是 20261217。
- 未发现“复用旧 cache 却写成冷启动”的证据。

### 1.4 真实模型会话只作语义证据

`REPORT-agent.md` 第 79–80 行明确写明：两个真模型会话不是 A/B/C/H 矩阵行，因为模型选择会变化、会破坏固定轨迹对比。实际执行也符合：真模型会话单独放在 `agent-traces/real-model-*`，未混入 `raw-agent.csv`。标注正确。

### 1.5 阻塞项 B1：toolcheck 证据自相矛盾

这是本次评审最严重的数据一致性问题：

- `wsvfs-agentbench/toolcheck/client_golang/mount.txt:54-56` 明确记录：
  `=== truncate` → `truncate: failed to truncate ... 不支持的操作` → `=== exit 1`。
- 但 `toolcheck/client_golang/verdict.json:157-164` 的 truncate 块是：
  `equal: true`、`mountExit: 0`、`baselineHash: "1:8"`、`mountHash: "80:truncate: failed..."`。
- `harness/mountexec.go:770` 的判定式是
  `Equal = lok && rok && lb.exit == rb.exit && lb.body == rb.body`。
  哈希和退出码都不同时，生成器不可能产出 `equal: true`、`mountExit: 0`。该块只能来自后处理（把 11:23 的 truncate 重跑结果合并进 11:10 的旧 verdict），但哈希/退出码未同步，形成自相矛盾。
- `REPORT-agent.md:87` 写“16 of 18 blocks are identical”，`:106` 写 `truncate | true | 0 / 0`，与 `mount.txt` 的 exit 1 冲突。按生成器判定式，原始 18 块实际是 **15/18**。

需要说明：truncate 功能本身是真的。独立重跑记录 `truncate-rerun/mount-phaseA.txt`、`mount-remount-B.txt`、`mount-readonly-C.txt` 显示 600→100→600、零填充、ftruncate、O_TRUNC、重挂载、只读 EROFS 均通过；评审机的真实挂载集成测试也覆盖了 truncate。问题在于交付材料的呈现方式：不能把“另一次重跑的通过结果”写进旧 18 块 verdict 并标成同一次运行的 equal，也不能在报告里写 16/18 而不披露合并过程。

**复现命令**

```bash
grep -n -A3 '^=== truncate' /trae/shared/agv2_6977cf4df093733066a5cdf75a84b33231042387/wsvfs-agentbench/toolcheck/client_golang/mount.txt
sed -n '155,165p' /trae/shared/agv2_6977cf4df093733066a5cdf75a84b33231042387/wsvfs-agentbench/toolcheck/client_golang/verdict.json
grep -n 'block.Equal =' /trae/shared/agv2_6977cf4df093733066a5cdf75a84b33231042387/wsvfs-agentbench/harness/mountexec.go
```

**修复建议**：用 `mountcheck-e01bf0d1` 在最终 tree 上重跑完整 18 块，覆盖 `mount.txt`；或在报告中改成“主运行 15/18 + truncate 单独重跑通过”，并让 verdict 保留 `equal:false` 和真实 exit 码，另加 `rerun` 字段。

### 1.6 证据日志头与 tree 的对应关系（阻塞项 B3 的一部分）

- `evidence-gates-20261218-round5.log:1` 的 HEAD 是 `a8965c71`、tree `e5847eea`，不是最终 `2350c619`/`e01bf0d1`。bundle 中没有最终 tree 的门禁日志。
- `bench-c-h-20261218-final-report.md` 只有 `Started` 和命令行，没有 commit/tree；`bench-c-h-20261218-final-judgement.json` 的键是 `pairs/rows`，也没有 tree/commit。
- `REPORT-v15.md:113-114` 声称“以 92f7e358 重放 0001–0021，tree e01bf0d1 与 HEAD 一致”，这一点我复现成功；但门禁与 bench 产物本身不能自证来自该 tree。

评审机已独立复跑并通过（见附录），所以**功能结论不依赖这些缺失的头**；但作为交付证据，它们应补上 tree/commit 字段或重跑。这一项与 B1 一起构成“证据可追溯性”阻塞。

## 2. 无死代码、无过期文档、无冗长注释

### 2.1 静态检查结果

- `staticcheck`（devel v0.7.0，Go 1.27.4 构建）：
  - 根模块 `./poc/... ./cmd/sandbox-workspace-vfs/`：0 findings。
  - 嵌套模块 `fuseadapter`：0 findings。
- `deadcode -test`（x/tools v0.54.1）在嵌套模块：
  - `adapter.go:243: unreachable func: Adapter.Root`
  - `nfs/server.go:151: unreachable func: Server.Wait`
- 根模块 `deadcode` 在当前 Go 1.27.4 工具链下无法运行（x/tools 对 1.27 标准库报 `requires go1.27 or later`）。因此根模块的**导出符号**未做穷尽死代码分析，仅由 staticcheck 的 U1000 覆盖未导出符号。

`Adapter.Root` 的注释写“Tests call node methods on it directly”，但全仓没有任何测试或生产代码调用它；`Server.Wait` 也没有调用者。这是明确的死代码/失实注释，但两者都是导出 API，是否必须删除可由维护者决定（非阻塞 N1）。

注释整体偏长，但多数在解释设计决策（如为什么按路径分块、为什么 NFS 无状态写要每次 open），符合仓库“解释 why”的风格；未发现需要成段删除的复述式注释。唯一的失实注释是 `Adapter.Root`。

`ops.Link`/`ops.link` 在生产路径上也没有调用者：FUSE 的 `Node.Link` 直接返回 `EOPNOTSUPP`，NFS 不注册 link；只有测试调用 `ops.link`。这同时带出 N2 的语义问题。

### 2.2 阻塞项 B2：过期/错误文档

以下内容与交付 tree 直接矛盾，属于验收标准 2 的“过期文档”：

| 位置 | 文字 | 实际实现 |
| --- | --- | --- |
| `docs/poc-workspace-vfs.md:15-17` | “The tool is user space only. It does not mount anything... A FUSE adapter can be built ... later” | tree 已包含 `fuseadapter` 与 NFS 传输，且测试/真实挂载均存在 |
| `docs/poc-workspace-vfs.md:49-51` | “`fuseadapter` is its own module because it needs `bazil.org/fuse`” | `fuseadapter/go.mod` 使用 `github.com/hanwen/go-fuse/v2 v2.12.1`，没有 bazil |
| `docs/poc-workspace-vfs.md:880` | “**Eager metadata.** Tree objects are loaded at open rather than lazily.” | 补丁 0010 已改为懒加载，§4.2 与 README 也写懒加载；代码 `fs.go`/`lazytree_test.go` 为懒加载 |
| `docs/poc-workspace-vfs.md:953` | “FUSE or kernel mount behaviour; none exists in this PoC” | `TestMountIntegration` 与 `testdata/mount-integration.sh` 已在真实 `/dev/fuse` 上运行 |
| `poc/workspacevfs/README.md:5` | “No FUSE, no kernel mount, no cluster.” | 同仓库 `fuseadapter` 已提供 FUSE 与 NFS 挂载 |
| `poc/workspacevfs/README.md:138-140` | 冷启动“scores the root and **one level** of subdirectories” | `access/coldstart.go:49` `coldMaxDepth=2`，`:423-424` 注释明确“two levels, not one” |

这些不是“旧版本报告”，而是随 tree 交付的当前文档。`docs_test.go` 只校验 flag 默认值、版本位和示例输出，覆盖不到上述叙述。

### 2.3 flag/默认值/版本位/示例输出

- `TestDocsFlagsMatchDefaults`、`TestDocsVersionBitsMatchCode`、`TestDocsSampleOutputMatchesMetrics` 全部通过。
- `docs/poc-workspace-vfs.md:465-478` 的 flag 表与代码一致（`--adaptive=off`、`--prefetch=off`、`--coldstart=shadow` 等）。
- 版本位 `model_version=1`、`stat_version=2`、`feature_version=1` 与测试一致。

### 2.4 files.txt / stat.txt / 补丁链

- `files.txt` 110 行，与 `git diff --name-status --diff-filter=A 92f7e358 HEAD` 完全一致。
- `stat.txt` 的 HEAD `2350c619`、tree `e01bf0d1`、父提交 `e49cebc8`、subject 与最终提交一致。
- 补丁链从 `92f7e358` 重放 `0001`–`0021` 得到 tree `e01bf0d1`（复现命令见附录）。重放需 `git add -f dev/tools/ai-label dev/tools/ai-review`，`PUSH-STATUS.md` 已说明；这是基线重建的坑，不是本轮引入。
- `commit.txt` 仍是 `98b95ef1`，与 `stat.txt` 不一致；`PUSH-STATUS.md` 解释它是远端 PR 分支 tip。建议把 `commit.txt` 改名为 `pr-head.txt` 或补一行说明，避免误读（N6，非阻塞）。

## 3. 对接方式正确

### 3.1 FUSE 与 NFS 共用 ops

- FUSE 在 `fuseadapter/adapter.go:191` 构造 `wops.New`；NFS 在 `fuseadapter/nfs/handler.go:49` 构造 `wops.New`。
- NFS 的 `FileSystem`、`File`、`Change` 只调用 `ops`，没有第二套 `os.Stat` 宿主路径或自己的 `IsNotExist` 判断（`nfs/billyfs.go:30-34`、`nfs/status.go:29-42`）。
- FUSE 的 `node.go`/`file.go` 只做协议结构转换，错误统一走 `wops.Errno`。
- 结论：共用同一 ops 语义成立。

### 3.2 挂载参数、DirectMount、只读、statfs

评审机创建 `/dev/fuse` 后运行 `testdata/mount-integration.sh`，两条路径都 PASS：

- 直接 `/dev/fuse` 挂载：读目录、3.5 MiB 文件逐字节一致、EOF、只读 mmap、可写 mmap `ENODEV`、fallocate `EOPNOTSUPP`、statfs、写入+fsync+重开读回、rename/truncate/mkdir/rmdir/unlink、unlinked fstat、rw/ro 选项、8 goroutine × 50 轮并发读、卸载后 `/proc/mounts` 无残留。
- 无 fusermount 时的 DirectMount 回退：同样 PASS。
- 只读挂载：写与 mkdir 返回 `EROFS`，读正常。
- statfs：`bavail/bfree` 与 spool 文件系统一致，`blocks` 加上快照逻辑大小；无 spool 时 FUSE 返回 `ENOSYS`（fail closed）。
- 挂载参数在集成日志中为 `rw nosuid nodev relatime max_read=131072`；`ReadOnly` 时追加 `ro`。

### 3.3 errno 映射

- `ops/errors.go` 是唯一种类映射；FUSE 用 `Errno`，NFS 用 `NFSStatus`。
- 已验证：`ENOENT`、`EISDIR`、`ENOTDIR`、`ENOTEMPTY`、`EROFS`、`EEXIST`、`EOPNOTSUPP`、`ELOOP` 均有明确分支；hardlink `EOPNOTSUPP`、xattr `ENOTSUP`、只读 chmod/truncate `EROFS`、目录 truncate `EISDIR` 在真实挂载/协议测试中通过。

发现两处非阻塞差异：

- **N2**：`fuseadapter/node.go:277-279` 的 `Node.Link` 直接返回 `EOPNOTSUPP`，没有走 `ops.Link`；因此在只读挂载上 hardlink 返回 `EOPNOTSUPP` 而不是 `EROFS`，而 `ops.Link` 本身是有 `ReadOnly → EROFS` 分支的（`ops/ops.go:273-280`）。共享层的这条路径在生产上未被使用。
- **N5**：`ClassInvalidName` 在 FUSE 映射为 `EINVAL`（`ops/errors.go:128-129`），在 NFS 映射为 `NFS3ERR_NAME_TOO_LONG`（`nfs/status.go:69-70`）。同一个“名字非法/大小写冲突”在两个传输上语义不同；NFS 有 `NFSStatusInval` 可用。类似地，`ClassPermission`（路径逃逸）在 FUSE 是 `EPERM`，而 billy 路径经 `osPathError` 变成 `fs.ErrPermission`，go-nfs 可能报 `ACCES`。

### 3.4 NFS 的 WRITE / COMMIT / SETATTR

- WRITE：NFS 无状态，go-nfs 每次请求 open/seek/write/close；`billyfile.go` 的 `WriteAt` 使用请求 offset，不共享游标；`TestWriteAtOffsets` 断言重复 open 只 hydrate 一次（spool 文件数=1）。
- COMMIT：`billyfile.go:115-125` 的 `Close` 不 fsync；`mountcmd.go:35` 的 `DurabilityWarning` 明确写“COMMIT is a no-op”；`TestDurabilityWarningIsExplicit` 与 `TestCommitIsAccepted` 通过。
- SETATTR(size)：`billyfs.go:76-87` 只在没有 `O_CREATE` 时剥掉孤立的 `O_EXCL`；`TestSetattr` 验证 size 生效。
- SETATTR(mode)：`nfs/change.go:48-53` 走 `ops.Chmod`，并在只读导出上返回 `NFS3ERR_ROFS`；chown `NFS3ERR_PERM`、utimes `NFS3ERR_NOTSUPP`（`change.go:58-76`）。
- mknod/link 未注册，go-nfs 返回 `NFS3ERR_ACCES`；这一库行为已在帮助、文档和测试中写明，不是静默成功。
- 协议测试 `go test ./nfs/ ./ops/` 全部通过（无 root、无内核挂载）。

## 4. 功能正确

### 4.1 全量测试

- `go test ./poc/... ./cmd/sandbox-workspace-vfs/ -count=1`：access、bench、format、store、vfs、CLI 全部 ok。
- 嵌套模块 `cd poc/workspacevfs/fuseadapter && go test ./... -count=1`：fuseadapter、nfs、ops 全部 ok。
- `gofmt -l poc cmd/sandbox-workspace-vfs`：无输出。
- `go vet`：通过。
- `GOOS=darwin GOARCH=arm64` / `amd64` 构建：通过。
- 覆盖了 snapshot/restore/verify（`TestRestoreRoundTrip`、`TestVerifyDetectsMissingChunk`、`TestSnapshotFromOverlay`）、symlink/chmod/truncate/rename/remove、只读、并发（`TestConcurrentReadsOfOneFile`、`TestConcurrentStructuralWritesAndListings`、`TestConcurrentWrites`、`TestSessionConcurrentObserve`）等。

### 4.2 真实挂载

见 3.2。真实 FUSE 挂载集成测试在评审环境通过，包含 truncate、只读 EROFS、并发读、statfs 和 DirectMount 回退。这是本次评审新增的独立证据，交付物中的 `REPORT-v15` 没有在真实挂载上重跑这部分。

### 4.3 反证

把 `node.go`/`file.go` 的最终检查改回 `in.Valid&^handled != 0` 后：

```text
--- FAIL: TestNodeSetattrTruncateThroughHandle
    setattr size with kernel bits = operation not supported, want success
```

说明 `TestNodeSetattrTruncateThroughHandle` 确实锁住了 toolcheck 第 18 项的原缺陷，不是为通过而写的空测试。

### 4.4 toolcheck 18 项

- hardlink 与可写 mmap 是已知限制，报告如实列出。
- 其余 16 项中，truncate 在主运行里失败、在单独重跑里通过（见 B1）；不能把两者混成一次 16/18。
- 评审机没有重跑完整 18 块（缺少 client_golang 快照仓库），但真实挂载集成测试独立覆盖了 truncate、只读、并发、statfs、rename/unlink 等关键行为。

### 4.5 未覆盖的边界（非阻塞）

- **N3**：`fuseadapter/file.go:168-175` 的 `File.chmod` 用 `f.handle.Path()` 做路径 chmod；`vfs.Handle` 的 path 在 rename 后不会更新（`vfs/handle.go:92` 只保存打开时的 `rel`）。因此 `fchmod` 在 rename 之后会 chmod 旧路径（通常 ENOENT），在 unlink 之后也无法对已打开 fd 生效。POSIX 期望 fd-based chmod 不受 rename/unlink 影响。建议给 `vfs.Handle` 增加按 node 的 chmod，或让 File 保存 live node。
- **N4**：`fuseadapter/node.go:178-185` 的 `Unlink` 与 `Rmdir` 走同一个 `ops.remove`，没有按类型区分；`vfs.Remove` 允许删除空目录。正常内核会按 dirent 类型发 UNLINK/RMDIR，但类型竞争时 FUSE 可能把 unlink 目录当成成功。NFS 侧 `nfs_onremove.go` 有显式 ISDIR/NOTDIR 检查。建议在 FUSE 侧补 kind 检查。
- NFS `FSStat` 在无 spool 时经 `statusOf` 落到 `NFSStatusIO`，FUSE 则是 `ENOSYS`；传输间错误码不完全一致（N7）。
- `ops/errors.go:141-148` 的 `ClassIO` 分支两个返回值都是 `EIO`，其中 `io.EOF` 特判是冗余的（N8）。

## 5. DeepSeek harness 在 VFS 上可用

- 真实模型会话 2 个，均 `exitCode=0`：
  - `client_golang`：`session-f319ec9a...`，2 步，6921/302 tokens，工具 read×1 + bash×1，`go test` 输出 `ok ... testutil 0.016s`，40.177 s。
  - `agent-sandbox`：`session-b9abb906...`，6 步，63725/2571 tokens，工具 glob×2、grep×2、read×6，15.120 s。
- 会话日志是 DSH v4 事件流（`tool/call`、`tool/result`、`turn/end` 等），不是自造的简化 JSONL；报告也明确写了真模型会话只作语义证据、不进入固定轨迹矩阵。
- mock 对照：`agent-traces/agentbench-v2/dsh/agent-sandbox.run.json` exit 0、5.545 s；会话日志 6 个工具调用（bash×3、glob×1、grep×1、read×1），与 `dsh-script.json` 的 6 步一致。
- key 落盘检查：
  - `real.json` 的 `apiKey` 字段是 `"not-recorded"`；
  - 对全部 `agent-traces` 文本、`.jsonl`、`.zstd` 解压内容做 `sk-`/`api_key`/`authorization` 扫描，只命中仓库文档正文里的 “authorization” 单词，没有任何 key 值；
  - 未发现 `mount-exec.json` 或日志中保存凭据。

结论：harness 在 VFS 上可用，且 key 未落盘。

## 6. 性能与使用方无感

### 6.1 数字一致性

- `raw-agent.csv` 与 `summary-agent.csv`、`REPORT-agent.md` 的中位数逐项一致（见 1.1）。
- `bench-c-h-20261218-final-report.md` 的关键行与评审机复跑同量级：
  - 交付报告 B T3 s4/s5 = 232/206 ms，C = 289/209 ms，H = 280/258 ms；
  - 评审机同命令复跑 B = 247/236 ms，C = 214/220 ms，H = 206/225 ms。
  - 快照 ID 每次不同（构建记录源文件 mtime），绝对时延不可引用；报告和 `evidence-bench-20261218-final.md` 已说明。
- 首读、会话、取数、disk peak 的字段定义和表头一致；`prefetch_wasted=0`、`readErrors=0` 与原始数据一致。

### 6.2 自适应验收行

交付报告自己的判定：

- `session_done`：C 289 vs B 232 = +24.6%，FAIL；
- `bytes_fetched`：0% 改善，FAIL（要求 ≥20%）；
- `prefetch_waste`、`t2_regression`、`disk_peak`：PASS；
- `coldstart_bytes`：无测量样本，FAIL。

评审机复跑把 `session_done` 翻成 −10.9% PASS。这说明该行在单 rep、无 think time 下噪声极大；`evidence-bench-20261218-final.md` 已明确写“单 rep、无 think time 时该行不可用于结论”。**因此不能对外宣称自适应带来了稳定收益**，报告目前也没有这样宣称，这一点是诚实的。

### 6.3 小仓库变慢

- agent-sandbox：B +15.1%、C +12.3%（相对 A）。
- client_golang：B +3.6%、C −0.9%（相对 A）。
- cilium 大幅变快（−50% 左右）。

报告在 Headline 和正文中如实写出小仓库变慢，没有只挑 cilium 报喜。

### 6.4 限制标注

- `REPORT-agent.md` 的 “Not measured here” 列了集群、远端 CAS、cgroup、并发工具进程、真模型矩阵、git 语义等。
- 文档/README 列了 macOS、`-race`、真实 NFS 挂载、集群等。
- 但 `REPORT-agent.md:301` 说“the mount runs `SingleThreaded`”，与 `transport_linux.go:52` 的 `SingleThreaded: false` 矛盾（N6）。这条是关于并发能力的限制描述，应改成“mount 是多线程的，但工具检查是串行单进程，未测并行读者”。
- `bench-c-h-20261218-final-report.md` 的 Notes 写 T1/T2“one unmeasured warm-up session”，但 `harness/agent.go:774` 实际跑两次，`modelSessions=3`，`evidence-bench-20261218-final.md:29` 也写“两次”；报告此处应改为两次（N13，不影响模型真实性，但影响复现预期）。

## 7. 交付完整性

### 7.1 补丁链重放

从 bundle clone 后 checkout `92f7e358`，依次 `git apply --index 0001..0021`，再 `git add -f dev/tools/ai-label dev/tools/ai-review`，提交后的 tree：

```text
e01bf0d17a1506b95a0a53caed9da633507d1938
```

与交付 HEAD 一致。`0001` 有一个 EOF 空行 whitespace 警告，不影响重放。

### 7.2 bundle

- `git clone --bare bundle bare` 后 `refs/heads/poc/workspace-vfs-20261217` = `2350c619`，tree `e01bf0d1`，可用。
- 普通 `git clone bundle dir` 会落在未出生的 `master` 上（bundle 没有 HEAD ref），工作区为空；需要显式 `git checkout poc/workspace-vfs-20261217`。建议在 bundle 里加 HEAD，或在使用说明中写清（N9，非阻塞）。

### 7.3 PR #2 差距

`98b95ef1`（tree `7a890f8c`）到 `2350c619`（tree `e01bf0d1`）：

- 8 个提交；
- 62 个文件变更，+7733/−694；
- 主要缺口：M1 `ops` 抽取（`98a42a80`）、自适应门禁/模型哈希（`a98e62c8`、`65023c47`、`1b7772f4`）、overlay link/mode（`a8965c71`）、NFSv3 传输（`e49cebc8`）、truncate（`2350c619`）。

`PUSH-STATUS.md` 与 `commit.txt` 已说明 PR 停在 `98b95ef1`，与本评审一致。未联网核对 GitHub 当前 head，标记为未验证。

## 阻塞项（必须在验收/合并前修正）

| ID | 问题 | 位置 | 复现/修复 |
| --- | --- | --- | --- |
| B1 | toolcheck 把失败的 truncate 块标成 `equal:true`、`mountExit:0`，报告写成 16/18 | `toolcheck/client_golang/verdict.json:157-164`、`mount.txt:54-56`、`REPORT-agent.md:87,106`、`harness/mountexec.go:770` | 用最终 tree 重跑完整 18 块；或改成“主运行 15/18 + truncate 单独重跑通过”，保留真实 exit 码与哈希 |
| B2 | 主文档/README 与交付代码矛盾：无 FUSE/无挂载、bazil.org/fuse、eager metadata、one level | `docs/poc-workspace-vfs.md:15-17,49-51,880,953`；`poc/workspacevfs/README.md:5,139` | 按 FUSE/NFS/懒加载/两级冷启动改文；补一条“FUSE/NFS 已实现”的状态 |
| B3 | 最终 tree 无门禁日志头；bench 报告/judgement 无 commit/tree 字段 | `evidence-gates-20261218-round5.log:1`；`bench-c-h-20261218-final-report.md:1-5`；`bench-c-h-20261218-final-judgement.json` | 在最终 tree 上重跑门禁并写 HEAD/tree；在 bench 报告和 judgement 增加 `commit`/`tree` |

## 非阻塞建议

1. **N1** 删除或使用 `Adapter.Root`（`adapter.go:243`）与 `Server.Wait`（`nfs/server.go:151`）；至少修正 `Root` 的“tests call it”注释，因为测试没有调用。
2. **N2** 让 `Node.Link` 走 `ops.Link`（或显式在只读时返回 `EROFS`），避免只读挂载上 hardlink 返回 `EOPNOTSUPP` 而共享层语义是 `EROFS`；同时消除 `ops.Link` 仅有测试调用的问题。
3. **N3** 修复 `fchmod` 在 rename/unlink 后使用旧路径的问题（`file.go:172`）；建议 `vfs.Handle` 提供按 node 的 chmod。
4. **N4** 在 FUSE `Unlink`/`Rmdir` 中补 kind 检查，避免依赖内核一定发对操作码。
5. **N5** 统一 `ClassInvalidName` 的 NFS 映射为 `NFSStatusInval`（或 `NFSStatusNameTooLong` 仅用于真正的超长名）；检查 `ClassPermission` 在 billy 路径上的 `ACCES`/`PERM` 漂移。
6. **N6** 修正 `REPORT-agent.md:301` 的 `SingleThreaded` 说法；代码是 `SingleThreaded:false`。
7. **N7** `nfs/handler.go:93` 的 `FSStat` 在无 spool 时返回 `NFSStatusIO`，FUSE 返回 `ENOSYS`；建议统一为 `NOTSUPP`/`IO` 并在文档写明。
8. **N8** 删除 `ops/errors.go:141-148` 中两个分支都返回 `EIO` 的冗余判断，或让 EOF 真正走不同错误。
9. **N9** 给 bundle 增加 HEAD ref，或在 `PUSH-STATUS.md` 写清“普通 clone 后必须 checkout 分支”。
10. **N10** `commit.txt` 与 `stat.txt` 不同源；建议改名为 `pr-head.txt` 或加注释，避免读者把 `98b95ef1` 当成交付 HEAD。
11. **N11** 根模块 `deadcode` 在当前 Go 1.27.4 下不可用；若要在文档中继续声称“deadcode 只报 in-memory store/readJournal”，需固定可运行的 x/tools 版本并附命令输出。
12. **N12** 不要引用 `session_done` 的单次结果（交付 FAIL、复跑 PASS）；`bytes_fetched` 明确 FAIL，自适应收益仍未成立。
13. **N13** 把 bench 报告 Notes 的 T1/T2 warm-up 次数从“one”改为“two”，与 `agent.go:774`、`modelSessions=3` 和 `evidence-bench-20261218-final.md:29` 对齐。

## 未验证清单

以下结论本次**没有**实测，不能写成已通过：

1. **macOS 真机**：APFS 大小写、Finder/Spotlight、`os.Root` 成本、NFS 客户端挂载、卸载；只有 `MACOS-CHECKLIST.md` 和交叉编译。
2. **NFS 内核挂载**：Linux/macOS 的真实 `mount -t nfs`；本次只跑了 go-nfs-client 协议级测试。
3. **有可用 fusermount 的普通主机**：本次在 userns 内验证了直接挂载和无 fusermount 的回退；没有验证 helper 成功路径、多用户、普通主机挂载。
4. **集群/kind/e2e**：controller、router、sandboxd、S6 快照路径、cgroup 隔离与内存压力。
5. **`-race`**：环境无 gcc，仅跑了无 race 的并发测试。
6. **多进程并发写 / 并行读者**：mount 配置为多线程，但 toolcheck 与集成测试的工具进程基本串行；未测并行工具负载。
7. **golangci-lint**：评审环境未安装，`REPORT-v15` 的“0 issues”未独立复核；staticcheck 已独立通过。
8. **根模块 deadcode 穷尽分析**：工具链不兼容，只有嵌套模块结果。
9. **PR #2 的 GitHub 当前 head**：未联网，依据 `commit.txt`/`PUSH-STATUS.md` 与本地 `98b95ef1`。
10. **完整 18 块 toolcheck 在最终 tree 上的一次运行**：本次用交付 transcript + truncate 重跑 + 独立真实挂载集成测试交叉验证，但没有重跑完整 18 块。

## 附录：本次复跑命令与结果

```text
# 1. bundle 还原
git clone <bundle> vfs && git -C vfs checkout -b review poc/workspace-vfs-20261217
git -C vfs rev-parse HEAD^{tree}
=> e01bf0d17a1506b95a0a53caed9da633507d1938

# 2. 补丁链重放
git checkout 92f7e358 && git checkout -b chain
for p in 0001..0021; do git apply --index "$p"; done
git add -f dev/tools/ai-label dev/tools/ai-review && git commit
=> e01bf0d17a1506b95a0a53caed9da633507d1938

# 3. 静态检查
staticcheck ./poc/... ./cmd/sandbox-workspace-vfs/          => 0
(cd poc/workspacevfs/fuseadapter && staticcheck ./...)      => 0
deadcode -test ./...（嵌套模块）                              => Adapter.Root, Server.Wait

# 4. 测试
go test ./poc/... ./cmd/sandbox-workspace-vfs/ -count=1      => all ok
(cd poc/workspacevfs/fuseadapter && go test ./... -count=1)  => all ok
gofmt -l poc cmd/sandbox-workspace-vfs                       => 无输出
GOOS=darwin GOARCH={arm64,amd64} go build ...                => ok

# 5. 真实 FUSE 挂载（创建 /dev/fuse 后）
sh poc/workspacevfs/fuseadapter/testdata/mount-integration.sh
=> TestMountIntegration PASS（直接挂载 + 无 fusermount 回退）

# 6. 基准复跑
go build -o sandbox-workspace-vfs ./cmd/sandbox-workspace-vfs
sandbox-workspace-vfs bench --scale 0.3 --repeats 1 --variants B,C,H \
  --workload W1 --trace all --work /tmp/bench --out /tmp/bench/reports
=> 结构与报告一致；C 的 state 下生成 model.json（sessions=3/5，hot>0）
=> session_done 220 vs 247（-10.9%），bytes_fetched 0%，coldstart FAIL

# 7. 交付差距
git log --oneline 98b95ef1..HEAD | wc -l                     => 8
git diff --stat 98b95ef1 HEAD | tail -1                      => 62 files, +7733/-694
```

## 附：关键正面证据

- PoC 目录下的测试全绿（本次只跑了 `./poc/...` 与 `./cmd/sandbox-workspace-vfs/`，未跑仓库其他包）；`TestNodeSetattrTruncateThroughHandle` 在还原修复后失败，证明回归测试有效。
- 真实挂载下 3.5 MiB 文件逐字节一致，写入+fsync+重开读回一致，8×50 并发读通过，只读 EROFS，statfs 与 spool 一致。
- C 组 model.json 与 W1 复跑模型均真实存在；真模型会话 exit 0、工具调用与 `go test` 有日志；key 0 命中。
- 补丁链、`files.txt`、`stat.txt` 与最终 tree 一致；bundle bare clone 可还原 `e01bf0d1`。
