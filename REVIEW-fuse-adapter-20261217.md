# Workspace VFS FUSE 适配层 独立评审报告

- 日期：2026-12-17
- 评审对象：`agent-sandbox` 分支 `poc/workspace-vfs-20261217`，HEAD `48f48ddd`（tree `9eadd16df7542b3651373f786cf8517c7d75717f`）
- 涉及提交：`0806edba`（适配层主体）、`2fb833a4`（lseek 修正）、`48f48ddd`（真实挂载修复与集成测试）
- 评审方式：只读代码审查；在本任务沙箱独立构建、跑单测、做真实内核挂载复现。未修改交付代码，未 push。
- 代码基线说明：本任务工作区仓库停在 `trae/agent-152ade485fe0cd64`，不含该 POC 分支。评审对象从共享目录 `vfs-poc-20261217/poc-workspace-vfs-20261217.bundle` 还原；bundle HEAD 的 tree 与报告一致。另外，`origin` 上存在同名分支，但 tip 是 `36858b8`（`41fe9a7` + “feat: update workspace”），**不包含** `0806edba`/`2fb833a4`/`48f48ddd`，且改了同一个 `poc/workspacevfs/vfs/fs.go`。后续不要以远端同名分支为基线，否则会丢掉本次评审的适配层提交（详见 §8）。

## 1. 结论

**有条件通过。建议作为下一阶段基线接收，但三个阻塞项必须在下一提交修复；B1 修复前不得对外提供 statfs。**

理由：

- 主体路径（协议无关层 + Linux 传输层）已在真实内核挂载下工作。我独立复跑 `TestMountIntegration` 通过（0.06s），并独立验证了 mount/read/write/unmount、`SEEK_DATA/SEEK_HOLE`、缺 helper 时的回退。
- 但存在 3 个可复现的契约缺陷：空 `SpoolDir` 下 statfs 自递归导致进程挂死（B1）、`Config.ReadOnly` 完全无效（B2）、DirectMount 回退会绕过“存在但失败”的 fusermount 并吞掉原错误（B3）。三者都不是推断，均已在本沙箱复现。
- 另有若干“报告/README 的说法与实现或实测不一致”的问题（fstat 孤儿文件、ENOSYS/ENOTSUP、bfree 断言等），不影响主路径，但会误导下一阶段。

## 2. 阻塞项

### B1. statfs 在 `SpoolDir` 为空时回退到挂载点，形成自递归（已复现）

位置：

- `poc/workspacevfs/fuseadapter/statfs.go:64-70`：`spoolPath()` 在 `cfg.SpoolDir == ""` 时返回 `cfg.Mountpoint`。
- `poc/workspacevfs/fuseadapter/statfs.go:40-44`：随后对这个路径调用 `diskSpaceOf`，即 `unix.Statfs(挂载点)`。
- 挂载点正是本 FUSE 挂载自身，`statfs` 会再次进入 `Node.Statfs` → 递归。
- `poc/workspacevfs/fuseadapter/provider.go:61-75`：`CoreProvider.SpoolDir` 保存后从未被读取；`NewCoreProvider` 的注释写“an empty value makes statfs report no writable space”，与实现相反。
- `poc/workspacevfs/fuseadapter/adapter.go:41-43`、`155-184`：`Config.SpoolDir` 是可选项，`New`/`Mount` 都不校验。

复现（本沙箱，真实挂载，`SpoolDir=""`，然后 `syscall.Statfs(mountpoint)`）：

```text
runtime: failed to create new OS thread (have 7208 already; errno=11)
runtime: may need to increase max user processes (ulimit -u)
fatal error: newosproc
```

进程随后停在 `D` 状态、7204 个线程，`SIGKILL` 无法回收（`/proc/<pid>/status` 为 `State: D`），只能丢弃所在 mount namespace。也就是说，一次普通的 `df` 就能把挂载进程打死，而且留下无法回收的进程。

影响：任何调用方漏传 `SpoolDir`（或把 `SpoolDir` 放在挂载点内部）都会遇到挂死；这不是“返回错误”，而是资源耗尽。

修复建议：

1. `New` 或 `Mount` 阶段要求 `SpoolDir` 非空，并拒绝位于 `Mountpoint` 内的路径；或让 `Provider` 暴露真实的 spool 目录，删掉 `Config.SpoolDir` 这个第二事实来源。
2. 空值不要回退到挂载点；返回明确错误（`EIO`/`ENOSYS` 均可，但要能读到原因）。
3. 加单测：`spoolPath`/statfs 在空 SpoolDir 下必须返回错误而不是测量挂载点；条件允许再加一个真实挂载的 `df` 反证。

### B2. `Config.ReadOnly` 完全没有生效（已复现）

位置：

- `poc/workspacevfs/fuseadapter/adapter.go:63-64`：声明 `ReadOnly`，注释说“marks the mount read-only in the options passed to the kernel”。
- `poc/workspacevfs/fuseadapter/transport_linux.go:40-64`：`fs.Options`/`fuse.MountOptions` 里没有任何地方使用 `cfg.ReadOnly`；go-fuse 的 `MountOptions` 也没有 `ReadOnly` 字段，只认 `Options: []string{"ro"}` 这类挂载选项。
- `poc/workspacevfs/fuseadapter/node.go:209-211`：`Access` 恒返回 0，连 `W_OK` 的探测也会放行。

实测：`ReadOnly: true` 挂载后：

```text
READONLY_CREATE_ERR <nil>
READONLY_WRITE_ERR <nil>
```

即创建文件和写入都成功。调用方以为设置了一个只读保护，实际仍是可写挂载。这属于“安全开关静默失效”，不是文档小问题。

修复建议：要么实现（在挂载选项里加 `ro`，并让 core 以只读卷打开，使写入返回 `EROFS`），要么删除字段并在 README 明确“没有只读挂载”。删除比留一个假开关安全。

### B3. DirectMount 回退的条件比声明宽：会绕过“存在但失败”的 fusermount，并丢掉原错误；交付证据也没有覆盖回退

位置：

- `poc/workspacevfs/fuseadapter/transport_linux.go:69-90`：回退条件是 `errors.Is(err, exec.ErrNotFound)` **或** 错误文本包含 `"fusermount"`（第 83-90 行）。
- 第 72-79 行：回退失败时执行 `err = directErr`，原始错误被丢弃；提交信息和报告声称“a genuine mount error is still reported unchanged”，与实际不符。
- `poc/workspacevfs/fuseadapter/mount_integration_test.go:95-100`：集成测试固定 `DirectMount: true`，所以 `!cfg.DirectMount` 为假，**回退分支从未在交付证据中执行过**。

我的复现：

1. 本沙箱没有 fusermount，直接不设 `DirectMount` 挂载：成功（`MOUNT_OK_WITHOUT_FUSERMOUNT`），说明“helper 缺失 → 直接挂载”这一条本身可用。
2. 在 `PATH` 放一个存在但故意失败的 `fusermount3`/`fusermount`（stderr 打印 `fusermount: mount failed: Operation not permitted`，exit 1），仍不设 `DirectMount`：适配层没有把失败原样返回，而是再次直接挂载并成功。

第 2 条证明回退并不仅覆盖“helper 缺失”：一个真实 helper 的拒绝（权限、mountpoint、`allow_other` 策略等）会被绕过；在直接挂载同样失败的主机上，用户看到的会是 direct 的错误，而不是 helper 给出的原因。

修复建议：

1. 只按 `errors.Is(err, exec.ErrNotFound)`（必要时加 `fs.ErrNotExist`）判断“helper 缺失”，不要匹配字符串。
2. 回退也失败时用 `errors.Join(original, directErr)` 保留两条原因。
3. 加测试：`missingFusermount` 的分类单测；再跑一次不设 `DirectMount` 的真实挂载（我这边已证明可行），把回退写进证据。

## 3. 非阻塞项（按优先级）

### N1. `O_APPEND` 的“进程内原子”声明与实现不符

- `file.go:31-42`、`71-86`：`append` 只由**每个 File 自己的** `mu` 保护，`Stat()` 取 size 再 `WriteAt`。
- `README.md:60-62`、`REPORT-v4.md` §6.5：都写成“atomic within the process”。
- 同一进程内两个 `O_APPEND` 句柄各自持锁，这个锁无法让“读 size → 写”跨句柄原子；注释和 README 的因果解释是错的。
- 当前没炸，很可能是因为所有写句柄都带 `FOPEN_DIRECT_IO`，内核把 direct 写按 inode 串行化并已经算好了 append 偏移（`fuse_direct_write_iter` 路径），而不是因为句柄锁。这是未写进文档的依赖。
- 建议：直接用内核给的 `off`（或用 state 级锁），补一个“两个 `O_APPEND` fd 并发写”的真实挂载测试；三处文档改成“单个句柄内串行”。

### N2. `File.Getattr` / `File.Setattr` 是死代码；孤儿文件 `fstat` 实测返回 `ENOENT`

- `file.go:114-125`（Getattr）、`127-140`（Setattr）永远不会被 go-fuse 调用：`rawBridge.getattr` 优先 `Node.Getattr`，`rawBridge.SetAttr` 优先 `Node.Setattr`（go-fuse v2.12.1 `fs/bridge.go:642-651`、`665-680`），而 `Node` 两个接口都实现了。
- 后果：`fstat(2)` 走 `Node.Getattr` → `o.stat(n.path())` → 文件已 unlink，返回 `ENOENT`。
- 我在真实挂载上实测：

```text
ORPHAN ino before=2 after=0 statErr=stat .../mnt/o.txt: no such file or directory
```

- 这与 `file.go:114-115`（“so fstat works on a file that was unlinked after it was opened”）和 `REPORT-v4.md` §7.6（“句柄上的 fstat/读写可用”）矛盾；`README.md:97-98` 也自相矛盾（先说能 fstat，再说 orphan 的 getattr 是 ENOENT）。
- 建议：删掉不可达的两个方法，或者把 `Node.Getattr` 改成“有 `*File` 时用 `f.handle.Stat()`，否则按路径”，这样孤儿文件的 `fstat` 才真正可用；同时修正 README 和报告。

### N3. `FOPEN_KEEP_CACHE` 的前提说明不成立，但没有复现数据错误

- `flags.go:43-44`、`60-64`：注释说 KEEP_CACHE 只给“content cannot change within a mount”的只读虚拟文件；但挂载是可写的（core 支持写、truncate、rename），这个前提不成立。
- 我在真实挂载上用“先读 → 另一个句柄覆盖写同长度内容 → 再读”复现：第二次读到的是新内容（`CACHE_COHERENT`），说明当前内核在 direct 写后做了失效，没有数据错误。
- 结论：**不要按“数据损坏”阻塞**，但注释的理由是错的，也没有测试锁定；一旦将来启用 writeback cache 或去掉写的 DIRECT_IO，就需要重新评估。建议加一条“覆盖写后重开读”的集成断言。

### N4. 集成测试的断言有多处“改坏也不会失败”

- `mount_integration_test.go:184-193`：mmap 只要求“返回了错误”，不校验 `ENODEV`；报告 §9.3 却写“返回 ENODEV”。错误码改成 `EPERM` 也能通过（日志会不同）。
- `mount_integration_test.go:195-215`：只断言 `Bsize` 相等、`Bavail` 在 ±1024 内、`Blocks > spool.Blocks`；**完全没有断言 `Bfree`**，也不校验 `Blocks` 的增量等于快照逻辑大小。报告 §9.3 的“bavail/bfree/bsize 与 spool 完全相同”只对 bavail/bsize 成立，bfree 只是日志。
- `mount_integration_test.go:164-172`、`276-287`：窗口读和并发读只比较 `n` 字节，不要求 `n == len(buf)`；一个在合法 offset 返回 0 字节的实现也能通过这两段。
- `TestMountWithoutDeviceFails`（`adapter_test.go:43-54`）断言“挂载必然失败”，与环境强相关；在能挂载的主机上会失败（并且留下挂载）。注释“This sandbox has no /dev/fuse”已过时。
- `mount_integration_test.go:45-47` 在 `WSVFS_IN_USERNS != 1` 时 `t.Skip`：如果有人直接 `go test -tags wsvfsfuse`（不经过脚本），测试会静默跳过并显示绿色，属于“假通过”风险。脚本路径没问题，但 tag 本身不等于执行。
- 失败路径的清理顺序：`mount_integration_test.go:93` 的 `defer volume.Close()` 早于 `t.Cleanup`（107-112）的 unmount，测试中途失败时会先关 core 再卸载。
- 覆盖缺口：`O_APPEND`、对已存在文件的 `O_TRUNC`、覆盖写已有文件、unlink 后 fstat、`SEEK_DATA/SEEK_HOLE`、目录 rename、`ReadOnly`、`AllowOther` 都没有真实挂载断言。

### N5. mock 的 `Lstat` 就是 `Stat`，锁不住 `48f48ddd` 修的 bug

`mock_test.go:86-88` 直接 `return p.Stat(ctx, path)`。这样即使有人把 `ops.stat` 改回 `Provider.Stat`，全部单测仍然通过；唯一能发现回归的是带 `wsvfsfuse` tag 的真实挂载测试。建议让 mock 的一个条目“Stat 解析、Lstat 不解析”，并断言 lookup 返回 symlink。

### N6. inode 表没有回收路径，readdir 会为每个条目分配号

- `node.go:104-112`：每次 readdir 对每个 entry 调用 `inodes.ino(...)`，分配并永久保存。
- 只有 `ops.remove`/`ops.rename` 会 `forget`（`ops.go:140`、`161`）；适配层没有实现 `NodeOnForgetter`，也没有别的收缩逻辑。
- 结果：`find`/`ls -R` 一个大工作区会把所有访问过的路径留在内存里，直到卸载。设计文档 `docs/poc-workspace-vfs.md:477-479` 明确提到需要 lookup/forget 计数，这里只做了前者。
- 正确性目前没问题（同一挂载内 rename 保持、复用路径换号都有单测），属于容量/生命周期问题。若按 N2 把 fstat 接到句柄上，`File.Getattr` 里 `inodes.ino(handle.Path())` 会在 unlink 后重新分配一个号，届时要一起处理。

### N7. 文档/报告与实现不一致的其余点

- `README.md:81-83` 与 `REPORT-v4.md` §3：说 `copy_file_range`/`fallocate` 未注册会返回 `ENOSYS`。go-fuse v2.12.1 对两者都返回 `ENOTSUP`（`fs/bridge.go:1083-1093`、`1336-1341`）。行为可接受（`cp` 仍会回退），文字要改。
- `errno.go:29` 注释写“covered by errno_test.go”，仓库里没有这个文件；用例在 `helpers_test.go:31-67`。
- 报告 §5 说 `TestErrnoMapping` 覆盖 18 个分支，但 `errno.go` 有 20 个分支：`io.EOF → EIO`、`fs.ErrNotExist`/`fs.ErrExist` 别名没有直接用例。
- `REPORT-v4.md` §6.4 说 lseek 修正后“由内核返回 ENOSYS”：实测用户态拿到的是 `SEEK_DATA=0`、`SEEK_HOLE=8`（内核在首次 LSEEK 收到 ENOSYS 后按“无空洞”模拟），语义正确，表述要改。
- `transport_linux.go:60-63` 对 `NullPermissions` 的解释（“Keep the permission bits out of kernel-side access checks”）与 go-fuse 的定义相反：它只是“零权限不要补成 0644/0755”，并不关闭内核检查。行为无害（`Access` 恒 0），理由要改。
- `adapter.go:74-78` 说 DirectMount 是“instead of” fusermount；go-fuse 的语义是“先 direct，失败再 fusermount”（`fuse/api.go:326-343`、`mount_linux.go:180-197`）。适配层又加了一层反向回退，文档应说清两层关系。

### N8. statfs 口径的两个说明项

- `statfs.go:49-55`：`Blocks = spool.Blocks + 快照逻辑块`，`Bfree/Bavail` 取 spool。文件一旦物化，其字节既在 spool 的已用空间里，又被算进快照的虚拟总量，`df` 的“已用”会重复计入这部分。对“别把快照当可用空间”的目标是安全的，但应在 README 说明。
- `statfs.go:58-59`：`Files/Ffree` 是 spool 文件系统的，不是工作区的；`df -i` 会误导。

### N9. 次要语义/健壮性

- `ops.go:99-102`、`flags.go:52-57`：mode 为 0 时静默改成 0644/0755；内核正常都会传 mode，风险低，但不符合 POSIX。
- `node.go:190-204`：`Setattr` 同时带 size 和 mode 时只处理 size，mode 被静默忽略并返回成功（`File.Setattr` 同样，但它是死代码）。
- `errno.go:60-61`：core 对“rename 到自身/根”返回 `ErrUnsupported`，映射成 `ENOTSUP`，POSIX 期望 `EINVAL`。
- `errno.go:32-74`：`os.ErrClosed` 落到 `EIO`（应为 `EBADF`），只在误用时出现。
- `adapter.go:145-200`：`Mount`/`Unmount`/`Server` 对 `a.server` 无同步；当前调用方式单线程，属于潜在问题。

## 4. 需求点对照（评审重点 1–6）

| 评审重点 | 结论 |
| --- | --- |
| ReadAt/WriteAt 无 Seek | 通过。全包 `grep "\.Seek("` 无匹配；读写在 FUSE 层只带 offset |
| O_APPEND 句柄锁的进程内原子性边界 | **声明不成立**（N1）；行为未在交付测试中验证 |
| mmap/exec 的 DIRECT_IO | 设计成立：写句柄与 ≥1 MiB 文件带 `FOPEN_DIRECT_IO`，真实挂载 mmap 返回 ENODEV（我复跑一致）；但测试不断言 ENODEV（N4），exec 未实测 |
| statfs 的 bavail/bfree/blocks 口径 | 口径本身合理（可用空间取 spool）；空 SpoolDir 会自递归（B1）；Blocks 的重复计入需说明（N8） |
| errno 映射（ENOTSUP/ENOSYS） | 主分支正确；fallocate/copy_file_range 实际是 ENOTSUP 而非 ENOSYS（N7）；`io.EOF`/`fs.Err*` 别名缺直接用例 |
| inode 生命周期 | 路径分配、rename 保持、unlink 回收、复用换号、并发安全都有实现与单测；缺 forget 回收（N6）；`File.Getattr` 死代码（N2） |
| Release 幂等 | 通过。`File.Release` 每次调 core `Close`，core `Handle.Close` 幂等（`vfs/handle.go:387-401`），单测用 mock 计数验证 |
| DirectMount 回退 | **条件过宽、吞原错误、交付证据未覆盖**（B3） |
| core 新增 Lstat | 通过。`vfs/fs.go:312-345` 只解析父路径、最后分量不跟随；`Stat` 未改；`security_test.go:100-127` 同时断言 Stat 仍解析。真实挂载 readlink 正常。补充：该测试没有覆盖“父路径含 symlink”和带尾斜杠的形态，属小缺口 |
| 集成测试质量 | 见 N4/N5：主路径断言强（3.5 MiB 逐字节、EOF、rename/unlink、unmount），但有 3 处“改坏也过”的弱断言和若干覆盖缺口 |
| build tag / 编译矩阵 | 通过（见 §6） |
| 嵌套 module 对 CI 的影响 | 单测/格式化/tidy 会覆盖；golangci-lint 不会覆盖（见 §6） |

## 5. 证据与反证

我独立复跑的结果（本沙箱，Linux 6.18 x86_64，Go 1.27.4，`unshare -Urm`，`/dev/fuse` mode 666）：

- `go build ./...`：退出 0。
- `go test ./... -count=1`：`ok ... 0.035s`（31 个 Test，不含 `wsvfsfuse` 集成测试）。
- 项目自带集成测试：`TestMountIntegration` PASS（0.06s），我这次的关键日志：

```text
statfs: mount bavail=353061500 bfree=372726396 blocks=386763706 bsize=4096;
        spool bavail=353061500 bfree=372726396 blocks=386762809
mmap of a DIRECT_IO file failed as intended: no such device
--- PASS: TestMountIntegration (0.06s)
```

`Blocks` 差值 897×4096 ≈ 3.67 MB，与 `big.bin`（3.5 MiB）+ `small.txt` 的量级一致，和实现、交付日志里的 897 也一致。卸载后 `/proc/mounts` 无 fuse 条目。

- 交付证据日志可信度：`evidence-mount-20261217.log` 里的行号（118/144/157/179/191/203/224/257/316）与 `mount_integration_test.go` 的 `t.Logf` 行号逐条对应；statfs 数值与实现算法一致。**但**它只证明“单次、单用户命名空间、DirectMount=true”的一次运行，不覆盖回退、`ReadOnly`、`AllowOther`、`fusermount` 路径。
- 交付链：bundle HEAD = `48f48ddd`，tree `9eadd16...`；我把 0001–0006 补丁按序打到 `92f7e358` 上，`git write-tree` 也是 `9eadd16...`，与报告一致（0001 有一个 EOF 空行 warning，不影响 tree）。

反证清单（哪些断言“改坏也不会失败”）：

- mmap：错误码改成 `EPERM` 仍通过（只判非 nil）。
- statfs：`Bfree` 设成 0 仍通过（只打日志）；`Blocks` 只要求大于 spool，少算也通过。
- 窗口读/并发读：合法 offset 返回 0 字节仍通过（只比较 n 字节）。
- `TestMountWithoutDeviceFails`：在能挂载的环境会失败，说明它测的是环境而不是代码。
- 回退：测试固定 `DirectMount: true`，删掉整段回退代码也不会失败。

## 6. 构建、测试与 CI

我实际执行的矩阵（Go 1.27.4，`CGO_ENABLED=0`）：

| 检查 | 结果 |
| --- | --- |
| `go build ./...`（linux/amd64） | 通过 |
| `go test ./...` | 通过（31 个） |
| `GOOS=linux GOARCH=arm64 go build ./...` | 通过 |
| `GOOS=darwin GOARCH=arm64 go build` + `go vet` | 通过 |
| `GOOS=darwin GOARCH=amd64 go build` + `go vet` | 通过 |
| cgo 依赖扫描（`go list -deps -f '{{if .CgoFiles}}...'`） | 空（无 cgo） |
| `go test -tags wsvfsfuse -c` | 编译通过 |
| 真实挂载 `TestMountIntegration` | PASS |

CI 影响（读仓库脚本确认）：

- `dev/tools/test-unit:284-340` 用 `git ls-files '**/go.mod'` 枚举所有 module，会在新 module 里跑 `go test -race`。所以 31 个单测会进入 CI（`-race` 我本地无 gcc，未验证）。
- `dev/tools/fix-go-format`、`dev/tools/fix-gomod` 都通过 `golang.for_each_module` 逐 module 执行 `go fmt` / `go mod tidy`；`test-autogen-up-to-date` 会跑所有 `dev/tools/fix-*` 并要求工作树干净。也就是说格式和 go.mod/go.sum 的 tidy 状态会被 CI 强制校验（未在本环境跑 tidy，见 §7）。
- **golangci-lint 不会覆盖这个 module**：`dev/tools/lint-go:22-29` 只在仓库根跑一次 `golangci-lint run ./...`，Go 的 `./...` 不进入嵌套 module。报告里的“0 issues”是手工执行的结果，CI 不会复验；`make build` 也不会编译它。建议把 `lint-go` 改成逐 module，或加一个显式 target，否则下一阶段这个 module 的 lint 是无人看守的。

## 7. 本环境无法验证 / 未验证清单

以下结论我没有证据，不作为评审结论：

1. `-race`：本沙箱没有 gcc（`which gcc` 为空），31 个单测只在无 race 情况下跑过。CI 会加 `-race`，竞态覆盖未验证。
2. `golangci-lint 0 issues`：未运行（依赖下载/时间）；且如上，CI 不会对嵌套 module 执行。
3. `go mod tidy` 是否干净：未运行（需要解析根模块的完整依赖图）。CI 的 autogen presubmit 会执行，存在失败风险。
4. 普通主机经 `fusermount` 的挂载、`AllowOther` 多用户、`/etc/fuse.conf` 策略：未验证。本沙箱是无 helper 的 `unshare -Urm` + 直接挂载。
5. macOS 真实挂载：未实现（`transport_darwin.go` 只返回 `ErrUnsupported`）；只验证了 darwin/arm64、amd64 交叉编译和 vet。
6. 集群 e2e / controller 集成：本环境无 Kubernetes；适配层没有被任何 CLI/controller 引用（module 外 `grep fuseadapter` 为空），所以也没有真实调用方路径可测。
7. `O_APPEND` 多句柄并发、`SEEK_HOLE/SEEK_DATA` 的边界、目录 rename、`O_TRUNC` 已存在文件、覆盖写已有文件：交付测试未覆盖；我只验证了 `SEEK_DATA=0`/`SEEK_HOLE=8`。
8. 报告声称的 `-count=20` 压测、“两次不同工作树各跑一次”：未复现（我只跑了单次）。
9. `SpoolDir` 位于挂载点内部的情形：未单独运行，但与 B1 同源，修复时应一并拒绝。

附带说明：B1 的复现进程在本沙箱留下了 7204 个 `D` 状态线程、无法 `SIGKILL`（`pids.current` 一度到 7504/7504）。这是该缺陷严重性的直接证据，不是评审工具本身的问题；该沙箱任务结束后会随环境销毁。

## 8. 交付链与分支状态

- bundle：`48f48ddd`，tree `9eadd16...`，与报告一致。
- 补丁链：0001–0006 顺序应用到 `92f7e358` 得到同一 tree（我实跑）。
- **远端不一致**：`git ls-remote origin` 显示 `refs/heads/poc/workspace-vfs-20261217 = 36858b8`，其父是 `41fe9a7`；`48f48ddd` 不是它的祖先。`36858b8` 只改了 `cmd/sandbox-workspace-vfs/*` 和 `poc/workspacevfs/vfs/{fs,handle,read}.go`（其中 `fs.go` 与本次新增 Lstat 的文件相同），不包含适配层三个提交。
- 影响：如果下一阶段直接从远端同名分支拉取/合并，会得到“没有 FUSE 适配层”的树，且 `vfs/fs.go` 会产生冲突。建议在推送前明确目标分支（新分支名或强制更新同名分支），并说明 bundle 是当前唯一完整来源。

## 9. 建议的修复顺序

1. B1：先校验 `SpoolDir`（非空、且不在挂载点内），删掉回退到 Mountpoint 的分支；补单测。修复前不要在任何入口暴露 statfs。
2. B2：实现 `ro` + core 只读，或删除 `ReadOnly` 字段；补一条“只读挂载写失败”的断言。
3. B3：收窄 `missingFusermount` 为 `exec.ErrNotFound`，回退失败 `errors.Join` 原错误；把“不设 DirectMount 的真实挂载”加入证据。
4. N2/N4：把 fstat 孤儿文件的语义和断言补上（或改文档），并加强 mmap/statfs/短读断言。
5. N5/N6：mock 的 Lstat 与 Stat 分离；补 forget 回收或在 README 明确上限。
6. N1/N7：统一 O_APPEND、ENOSYS/ENOTSUP、NullPermissions、lseek 的表述，避免下一阶段按错误前提做设计。

在上述 1–3 完成后，我建议接受该提交进入下一阶段（Workspace VFS 的缓存/挂载集成）；在此之前，可以把它当作“已真实挂载验证的 PoC 基线”，但不要对外承诺 statfs 或只读挂载能力。
