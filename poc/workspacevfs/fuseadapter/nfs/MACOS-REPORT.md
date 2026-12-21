# Workspace VFS NFSv3 transport — macOS real-machine acceptance

**结论：不可用（当前基线严格验收未通过）**。只读浏览、按需读取、基本写入、只读 `EROFS`、并发 append、stale handle 行为正常；但 `git init/add/commit`、`go build/go test`（默认 `nolocks` 挂载下）失败，`touch -m` 返回 `EIO`，hardlink 返回畸形的 RPC 错误。补上本分支的补丁后，`locallocks` 可让 Go/git 读操作工作，case-fold 与快照往返也可用；但上游 `go-nfs v0.1.0` 不支持 NFSv3 `CREATE EXCLUSIVE`，`git init/add/commit` 仍硬阻塞。

按清单规则「Any item that fails blocks the claim "macOS is supported"」，当前不能声明 macOS 可用；仅可视为**有条件可用（只读/简单读写、规避 `O_CREAT|O_EXCL` 与默认 `nolocks`）**。

## 1. 环境与基线

| Field | Value |
| --- | --- |
| 实机 | MacBook Pro `Mac17,2`，**Apple M5**（10 核，24 GB） |
| macOS | **27.2.1**（Build `26B131`），Darwin 27.2.0 arm64 |
| 根文件系统 | APFS（`Macintosh HD`）；用 `README.md` / `readme.md` 探针确认本机 APFS 为**大小写不敏感** |
| Go | `go1.26.4 darwin/arm64`（嵌套模块 `fuseadapter/go.mod` 声明 `go 1.26.0`，无需 1.27.4） |
| go-nfs | `v0.1.0` |
| 基线 commit | `2f22bd75ec38eec71d1e87474e7f3e1145a63a4d` |
| 基线 tree | `0b54861fb67c46a7fdc7617a4789f8aa9dfe4c75` |
| 验收分支 | `poc/workspace-vfs-macos-20261221` |
| 验收补丁 commit | `804511a6`（见 §5） |
| 原始证据目录 | `/Users/hudi/Documents/novo cube/AgentSandbox 优化/work/sandbox-optimize/bench/20261221-vfs-macos/logs/` |

基线测试快照：`82effc38c559f688074722a26e97fc665ecf52bbbb696b496b27c095a4f6d541`（含 `README.md`、`hello.txt`、`empty.txt`、64 MiB `big.bin`、嵌套目录、`goproj`、symlink、UTF-8 文件）。事后快照：`93b85886f92f93fd3cb43a7e29e41a8f48163fb899a5d7e06bcc67418b8c90a0`。

## 2. 实际挂载命令

服务端只绑 loopback 高位端口（实际 `127.0.0.1:54547`），macOS 客户端接受高位端口，**不需要 2049 端口转发或 root 运行服务端**；只有 `mount` 本身需要管理员权限。

基线 `mountcmd.go` / `ws-vfs-nfs` 实际打印的命令（清单第 1 条原样）：

```sh
sudo mount -t nfs -o port=54547,mountport=54547,vers=3,tcp,nolocks,noacl,nobrowse,nosuid,nodev,rsize=131072,wsize=131072,hard,intr,actimeo=1 localhost:/ /Volumes/wsvfs
```

`mount` 输出：

```text
localhost:/ on /Volumes/wsvfs (nfs, nodev, nosuid, nobrowse)
```

`nfsstat -m` 关键参数（基线）：

```text
vers=3,tcp,port=54547,mountport=54547,hard,intr,noacl,nolocks,rsize=131072,wsize=131072,acregmin=1,acregmax=1,acdirmin=1,acdirmax=1
```

认证成功后的 `mount` 实测耗时 `real 0.03s`（< 5 s）。空闲 10 分钟复核见 §3 第 1 条。

补丁后 `mountcmd.go` 生成 `locallocks` 替代 `nolocks`（原因见 §4.1），已实测同一挂载点可正常 `go build/go test` 与 `flock`：

```sh
sudo mount -t nfs -o port=54547,mountport=54547,vers=3,tcp,locallocks,noacl,nobrowse,nosuid,nodev,rsize=131072,wsize=131072,hard,intr,actimeo=1 localhost:/ /Volumes/wsvfs
```

`/sbin/umount /Volumes/wsvfs` 在本机 macOS 27 即使 root 也返回 `Operation not permitted`；使用清单允许的替代命令成功（非 root 直接执行也可）：

```sh
diskutil unmount /Volumes/wsvfs
```

注意：`diskutil unmount` 会顺带移除空的 `/Volumes/wsvfs` 挂载点目录，重新挂载前需 `mkdir -p /Volumes/wsvfs`。无 `Resource busy`、无需杀进程。

## 3. 14 条清单结果

| # | 检查项 | 结果 | 证据与说明 |
| --- | --- | --- | --- |
| 1 | `mount` 成功、选项确认、记录 `nfsstat` | **通过**（基线命令） | `logs/01-mount-list.log`；`real 0.03s`；`rsize/wsize=131072`，`acregmin/max=1`、`acdirmin/max=1`。10 分钟空闲复核通过（下方注）。 |
| 2 | `ls -la` 完整虚拟树，spool 不增长 | **通过** | `logs/01-mount-list.log`、`logs/02-reads-find.log`；`ls -laR` 列出全部条目，spool 始终 `0` 个文件 / `0 KiB`。Finder/Spotlight：`open -g -a Finder` 0.04s 返回不挂起；`mdfind -onlyin` 0.09s 返回空、`mdls` 找不到（`nobrowse` 未索引），均无挂起。 |
| 3 | `dd` 读 64 MiB 文件前 1 KiB，spool 增长 ≤ 1 chunk | **通过** | `logs/02-reads-find.log`；前 1 KiB SHA-256 与本地一致；spool 增长 `0`（实际按需读甚至不落 spool，满足 ≤ 1 chunk）。 |
| 4 | `echo >> f`、`cp`、`mv`、`rm`、`mkdir -p a/b/c` 与 APFS 一致 | **有条件通过** | `logs/03-ops-chmod-caseoff.log`：命令全部成功。**差异**：macOS 会为 xattr/provenance 自动生成 AppleDouble 旁路文件 `._b`、`._c`、`._hello.txt` 等（见 §4.5），它们成为 VFS 中的真实普通文件。 |
| 5 | `truncate`、`chmod 600` 重挂载保持、`chown`/`touch -m` 失败 | **失败**（`touch -m` 错误码不符合） | `logs/03-ops-chmod-caseoff.log`：`truncate -s 0` 通过；`chmod 600` 显示 `-rw-------`，同快照客户端卸载重挂后仍为 `600`；`chown 0:0` -> `Operation not permitted`（符合）。`touch -m` 返回 `Input/output error`（EIO），不是 permission/NOTSUPP；服务端日志显示 `set times ... NFS3ERR_NOTSUPP`，macOS 客户端把它映射成 EIO。`logs/19-item13-restore.log` 也确认快照恢复保留 `600`。 |
| 6 | 挂载点 `git init && git add . && git commit` 成功且 `git status` 正确 | **失败** | `logs/09-locallocks.log`、`logs/20-git-readonly-repo.log`、`logs/22-exclusive-create.log`。`git init` 复制模板报 `Input/output error`；去掉模板后配置锁文件失败；`git add` 报 `index.lock: Input/output error`/`File exists`。**已有仓库**的 `git status`、`git diff`、`git rev-parse`、`git log` 在 `nolocks` 与 `locallocks` 下均成功。根因：go-nfs v0.1.0 不支持 NFSv3 `CREATE EXCLUSIVE`。 |
| 7 | Python open/read、`grep -r`、`head -1` | **通过** | `logs/02-reads-find.log`；均正常返回。 |
| 8 | `find . -name '*.go'` 不触发全量物化 | **通过** | `logs/02-reads-find.log`；spool 前后均 `0 KiB`、无 spool 文件；服务端未报告额外取块（仅元数据遍历）。 |
| 9 | 大小写行为：case-fold on 找到 `README.md`，off 返回 ENOENT | **基线缺开关；补丁后通过** | `logs/03-ops-chmod-caseoff.log`：off 时 `cat readme.md` -> `No such file or directory`（ENOENT）。基线 CLI 没有 `--case-fold` 开关（基线失败）。补丁加开关并修复写路径后：`logs/16-casefold-on.log` 证明旧代码 on 时能读但创建/建目录 `Permission denied`；`logs/17-casefold-patched.log` 证明修复后 `readme.md`、`README.MD` 均可读，创建/嵌套创建/rename/symlink 全部成功。 |
| 10 | `sync`/`fsync` 后 `kill -9`，确认 COMMIT 无屏障的诚实性 | **通过（诚实性）** | `logs/12-durability-kill9.log`、`logs/13-after-restart-data.log`：`fsync` 返回成功，字节存在于 spool 文件；`kill -9` 后 hard mount 访问阻塞（`timeout 5` 退出 124，需强制卸载）；用同一原快照重启后 `sync-test.txt` 与 `append.txt` 均消失，只有原快照内容。**结论：fsync 成功不等于持久化**，与文档一致；未落快照的 overlay 写入在进程被杀后丢失。 |
| 11 | 两进程并发 append，不结构性损坏且可 `cat` | **通过** | `logs/07-concurrent-append.log`：两进程各 300 行，共 600 行，600 行全部合法、无撕裂/损坏，`cat` 成功；本次未观察到丢写（丢写仍可能在其它时序发生）。 |
| 12 | `umount`（或 `diskutil unmount`）成功，无 busy | **通过** | `logs/08-unmount1.log`：普通 `umount` 非 root 报 `Operation not permitted`；管理员下普通 `/sbin/umount` 本机也报 `Operation not permitted`；`diskutil unmount` 成功（包括**非 root 直接执行**，`logs/24-final-unmount-unprivileged.log`），无 `Resource busy`、无需杀进程。 |
| 13 | 卸载后 `snapshot`/`restore` 吸收 spool，无大小写冲突或 symlink 逃逸 | **基线缺能力；补丁后通过** | 基线 CLI 没有把挂载写入保存为快照的入口（基线失败/阻塞）。补丁新增 `--snapshot-on-exit`：`logs/server6-casefold-patched.log` 退出时保存 `93b8588...`；`logs/18-item13-pre.log` 记录卸载前状态；`logs/19-item13-restore.log` 恢复得到 18 files / 5 dirs / 2 symlinks，`new-moved.txt`（600、内容正确）、`trunc.txt`（size 0）、`CaseDir/inner.txt`、两个 symlink 目标 `hello.txt`、`big.bin` SHA-256 与本地一致；恢复目录无大小写冲突、无 symlink 逃逸。恢复也包含 `._*` AppleDouble 文件。 |
| 14 | 服务端重启后旧挂载 stale，客户端重挂后恢复可读 | **通过** | `logs/14-stale-handles.log`：同一端口重启服务端后旧挂载 `cat`/`ls` 均报 `Stale NFS file handle`；卸载并重新挂载后 `hello.txt` 与目录树可读。 |

**第 1 条 10 分钟空闲复核**：开始时间 `2026-12-21 10:26:46 +0800`，结束时间 `2026-12-21 10:36:50 +0800`（实际空闲 10 分 04 秒，期间未访问挂载点）；`logs/23-idle-10min.log` 记录 `mount` 仍在、`cat /Volumes/wsvfs/hello.txt` 返回 `hello world`、`ls` 正常（exit 0），未被自动断开。

**额外：只读挂载**（验收标准要求）：`--read-only` 服务端 + `ro` 挂载，`logs/15-readonly-erofs.log`：`touch`、`mkdir`、`chmod`、`truncate`、`rename`、`unlink`、`open(O_WRONLY|O_CREAT)` 全部返回 `EROFS`（errno 30），读取正常。

## 4. 失败、限制与根因

### 4.1 默认 `nolocks` 导致 `go build` / `go test` 失败（已修复为 `locallocks`）

- 现象：`go build ./...` 报 `go: RLock /Volumes/wsvfs/goproj/go.mod: operation not supported`；Python `flock` 返回 `errno 45 ENOTSUP`。
- 根因：macOS `nolocks` 关闭 NFS 锁后，本地 `flock(2)` 直接返回 ENOTSUP，而 Go 的文件锁与部分 git 操作依赖 `flock`/`fcntl`。之前 `billyfile.go` 注释把 `nolocks` 误解为「客户端本地锁」。
- 修复：`nfs/mountcmd.go` 改为 `locallocks`（macOS 客户端在本地 VFS 满足 flock/fcntl）。实测 `logs/09-locallocks.log`：`flock ok`、`go build ./...` exit 0、`go test -count=1 ./...` 通过。**取舍**：锁只在单客户端本地生效，多客户端/多挂载不协调（与 loopback 单用户设计一致，需在文档保留说明）。

### 4.2 NFSv3 `CREATE EXCLUSIVE` 不被 go-nfs v0.1.0 支持（硬阻塞，未修复）

- 现象：`git init` 失败：`fatal: cannot copy '.../templates/info/exclude' ...: Input/output error`；`git add`：`Unable to create '.../.git/index.lock': Input/output error` 或 `File exists`，并遗留 0 字节 `index.lock`。
- 诊断：`logs/22-exclusive-create.log`：Python `os.open(path, O_WRONLY|O_CREAT|O_EXCL)` 返回 `errno 5 EIO`，但 **路径随后存在（0 字节）**。服务端日志（`logs/server1.log`、`logs/server7-gitrepo.log`）出现 `failing create to indicate lack of support for 'exclusive' mode.`。
- 根因：`go-nfs v0.1.0` 的 `onCreate` 对 `CREATE EXCLUSIVE` 固定返回 `NFS3ERR_NOTSUPP`，macOS 客户端回退/重试后把文件留下但向上返回 EIO；这破坏 `O_EXCL` 语义，导致 git 锁文件/模板复制不可用。
- 范围限制：修复需要改 `go-nfs` 依赖（本任务明确禁止改 `go.mod`），因此未动；建议上游补丁或允许 vendor/fork 后再验收。**这是当前不能判 macOS 可用的首要阻塞**。

### 4.3 case-fold 写路径缺陷（已修复，涉及共享文件）

- 现象：基线 `ws-vfs-nfs` 无 `--case-fold` 开关；补丁初版开启后，读 `readme.md` 成功，但创建文件/目录报 `Permission denied`（`logs/16-casefold-on.log`）。
- 根因：`ops.Resolve` 在大小写折叠时要求路径**每一段（包括新文件名）**都已存在，创建/建目录/symlink/rename 目标因此被折叠成 ENOENT；NFS `billyfs` 的 open/mkdir/rename/symlink 也先做了全路径 Resolve。
- 修复（最小共享文件改动，已列入 §5）：`ops/ops.go` 增加 `ResolveParent` 与 `resolveWrite`，创建类操作只折叠已存在父目录、保留新文件名；`nfs/billyfs.go` 增加 `resolvePath` 在不存在时回退父目录折叠。`logs/17-casefold-patched.log` 实测创建、嵌套创建、大小写查找、rename、symlink 全部成功。同时新增单测 `TestCaseFoldLookupAndCreate`。

### 4.4 `touch -m` 返回 EIO

- `touch -m /Volumes/wsvfs/f` -> `Input/output error`；服务端返回 `NFS3ERR_NOTSUPP`（`set times`），macOS 客户端映射为 EIO。清单要求「permission 或 not-supported error」，按严格措辞记为失败；`chown` 返回 EPERM 符合。未改服务端时间语义。

### 4.5 AppleDouble `._*` 旁路文件

- macOS 客户端把 xattr/provenance 以 `._<name>` 普通文件写入服务端（`xattr -w user.test value` 成功，`xattr -l` 可见 `user.test` 与 `com.apple.provenance`；`mkdir`/创建文件也会产生 `._*`）。因此目录树、快照与 restore 均多出这些文件（`logs/19-item13-restore.log` 中 `files=18` 包含它们）。不影响读写正确性，但会污染工作区树、影响后续快照体积/比较；当前未做过滤，需在设计里明确是否忽略或保留。

### 4.6 hardlink 错误

- `ln /Volumes/wsvfs/hello.txt /Volumes/wsvfs/hardlink.txt` -> `ln: ...: RPC struct is bad`（exit 1），不是清晰的 `EOPNOTSUPP`/`EACCES`；`LINK` 过程未注册时客户端遇到畸形/未支持响应。按已知限制记录；不影响普通读写。

### 4.7 `umount` 异常

- 本机 macOS 27 上 `/sbin/umount` 即使通过管理员授权也报 `Operation not permitted`，`diskutil unmount` 正常；未进一步定位系统原因。清单允许 `diskutil unmount`，因此第 12 条通过，但应在自动化脚本中优先尝试 `diskutil unmount`。

### 4.8 服务端日志与稀疏性

- 服务端没有请求计数/字节数日志，清单第 8 条「bytes fetched if the server reports them」只能记录「未报告」；以 spool 0 KiB + find 快速完成作为元数据-only 证据。`logs/server1.log` 记录了 `set times` NOTSUPP 与 exclusive create 失败。

## 5. 交付的补丁与改动范围

分支：`poc/workspace-vfs-macos-20261221`（基于 `2f22bd75ec38eec71d1e87474e7f3e1145a63a4d`），commit `804511a6`。

允许范围内的改动：

- `poc/workspacevfs/fuseadapter/nfs/mountcmd.go`：`nolocks` → `locallocks`，并修正帮助说明。
- `poc/workspacevfs/fuseadapter/nfs/mountcmd_test.go`：断言同步，并检查 Linux 命令不误用 `locallocks`。
- `poc/workspacevfs/fuseadapter/nfs/billyfile.go`：修正锁相关注释。
- `poc/workspacevfs/fuseadapter/nfs/billyfs.go`：写路径通过 `resolvePath` 在新目标不存在时仅折叠父目录。
- `poc/workspacevfs/fuseadapter/nfs/nfs_test.go`：新增 `TestCaseFoldLookupAndCreate` 回归测试。
- `poc/workspacevfs/fuseadapter/cmd/ws-vfs-nfs/main.go`：新增 `--case-fold` 与 `--snapshot-on-exit`（退出时保存快照并打印新 ID/统计）。
- `poc/workspacevfs/fuseadapter/ops/ops.go`：新增 `ResolveParent` / `resolveWrite`，修复 case-fold 创建路径（**共享文件最小改动**）。
- `poc/workspacevfs/fuseadapter/helpers_test.go`、`ops/ops_test.go`：`ErrUnsupported` 期望改为 `syscall.EOPNOTSUPP`（Darwin 上 `ENOTSUP` 与 `EOPNOTSUPP` 不同；**共享测试改动**）。

测试结果：`cd poc/workspacevfs/fuseadapter && go build ./... && go test ./... -count=1` 在 macOS 上全绿（`logs/tests-patched.log`）；`go test ./nfs/ -v` 全部 PASS（含新增 `TestCaseFoldLookupAndCreate`，`logs/nfs-protocol-tests.log`）。基线工作区自带测试在 macOS 上原有多个失败（FUSE `CaseFold` 创建缺陷 + errno 常量差异），上述修复后消除。

## 6. 工具矩阵（挂载点实测）

| 工具/操作 | 结果 | 说明 |
| --- | --- | --- |
| `ls` / `find` / 元数据遍历 | 通过 | 不物化 spool；完整虚拟树 |
| `cat` / `head` / `grep -r` / Python `open` | 通过 | 按需读正常 |
| `dd` 64 MiB 首 1 KiB | 通过 | `0.002s`，SHA 一致，spool 0 |
| `echo >>` / `cp` / `mv` / `rm` / `mkdir -p` | 有条件通过 | 产生 `._*` AppleDouble 旁路文件 |
| `truncate` / `chmod` | 通过 | 重挂载与快照恢复保持 |
| `chown` | 通过（按预期失败） | `EPERM` |
| `touch -m` | 失败 | `EIO`（服务端 NOTSUPP） |
| symlink 创建/读取往返 | 通过 | 相对 target 正确，快照恢复一致 |
| hardlink | 失败 | `RPC struct is bad`（未支持/未注册） |
| xattr | 有条件通过 | 通过 `._*` AppleDouble 文件持久化 |
| `git status` / `git diff` / `git rev-parse` / `git log` | 通过（已有仓库） | `nolocks` 与 `locallocks` 均通过 |
| `git init` / `git add` / `git commit` | **失败** | `CREATE EXCLUSIVE` 不支持（go-nfs v0.1.0） |
| `go build` / `go test` | **仅 `locallocks` 通过** | 默认 `nolocks` 下 `RLock ... operation not supported` |
| Finder（`open -g -a Finder`） | 无明显挂起 | 0.04s 返回 |
| Spotlight（`mdfind` / `mdls`） | 无明显挂起（未索引） | `nobrowse` 设计；mdfind 0.09s 空结果 |
| 只读挂载 | 通过 | 所有写入返回 `EROFS` |
| 并发 append（2×300 行） | 通过 | 600 行合法无损坏 |
| `fsync` + `kill -9` | 通过（诚实性） | fsync 成功但未快照写入丢失；可能需强卸 |
| snapshot + restore | 通过（补丁后） | 18 files / 5 dirs / 2 symlinks，校验一致 |
| server 重启 stale handle | 通过 | `Stale NFS file handle`，重挂恢复 |

## 7. 原始日志路径（均位于证据目录 `logs/`）

- `system-info.txt`：macOS/芯片/APFS/Go/commit/tree。
- `snapshot-build.json`、`snapshot-git-build.json`：快照构建统计。
- `server1.log`、`server2.log`、`server3.log`、`server4-readonly.log`、`server5-casefold.log`、`server6-casefold-patched.log`、`server7-gitrepo.log`：各轮服务端日志（含 `set times`、exclusive create 错误）。
- `01-mount-list.log`、`02-reads-find.log`、`03-ops-chmod-caseoff.log`：挂载选项、元数据/读取、基础操作、chmod/truncate、case-off。
- `04-git-go-dir.log`：基线 `git init`、`go build/test` 失败与目录内容。
- `05-diagnostics.log`、`06-locks-appledouble.log`、`07-concurrent-append.log`、`08-unmount1.log`：锁/errno/AppleDouble、并发 append、卸载。
- `09-locallocks.log`、`10-git-locallocks-template.log`、`11-symlink-hardlink-xattr-finder.log`：`locallocks` 修复验证、git 模板限制、symlink/hardlink/xattr/Finder/Spotlight。
- `12-durability-kill9.log`、`13-after-restart-data.log`、`14-stale-handles.log`、`15-readonly-erofs.log`：耐久性、重启丢写、stale handle、只读 EROFS。
- `16-casefold-on.log`、`17-casefold-patched.log`：case-fold 基线/补丁验证。
- `18-item13-pre.log`、`19-item13-restore.log`、`23-idle-10min.log`、`24-final-unmount-unprivileged.log`：快照前状态、restore 校验、10 分钟空闲复核、最终非 root 卸载。
- `20-git-readonly-repo.log`、`21-git-nolocks.log`、`22-exclusive-create.log`：已有 git 仓库、nolocks 对照、CREATE EXCLUSIVE 诊断。
- `tests-patched.log`、`nfs-protocol-tests.log`：macOS 上 `go test ./...` 与 NFS 协议测试输出。
- `big-first-1k.bin`：`dd` 读出的 1 KiB 校验样本。

## 8. 未验证项

- 大小写敏感 APFS 卷（仅验证了本机大小写不敏感 APFS 上 case-fold on/off）。
- 多客户端/多挂载并发锁协调（`locallocks` 只保证本地）。
- Linux 侧回归（本次仅 macOS 实机；现有 Go 单测在 macOS 通过，Linux 未复跑）。
- 超过 10 分钟的长稳、服务端 OOM/磁盘压力、soft mount 可用性取舍、`mknod`/设备文件。
- `git init/add/commit` 在上游修复前无法验收。
