# Workspace VFS NFSv3 transport — macOS real-machine acceptance

**结论：有条件可用（14 条清单在补丁分支上全部通过，保留已声明的平台限制）**。

在真实 macOS 实机上，补丁分支完成了 NFSv3 挂载、按需读取、基础写入、`git init/add/commit/status/diff/rev-parse`、`go build/go test`、快照保存/恢复、只读 `EROFS`、并发 append、stale handle、10 分钟空闲和卸载复核。当前仍属**有条件可用**：需要本分支的 `locallocks` 挂载命令与协议兼容层；macOS 客户端会为 xattr/provenance 生成 AppleDouble `._*` 旁路文件；文件时间（`touch -m`）与 hardlink 按设计明确拒绝；`locallocks` 只协调本地单客户端。

此前基线的三个硬阻塞已在 `1f320e61` 解决：上游 `go-nfs v0.1.0` 不支持 NFSv3 `CREATE EXCLUSIVE`、`LINK/MKNOD` 错误响应畸形、以及 `CREATE EXCLUSIVE` 后 macOS 发送的带时间 `SETATTR` 被不可变快照时间拒绝。当前无需切换 macFUSE。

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
| 验收补丁 commits | `804511a6`（基础可用性/case-fold/快照 CLI）、`6c7c2083`（首轮报告）、`1f320e61`（NFSv3 兼容层） |
| 最终 commit / tree | `1f320e616303f5899b4b8f3cf17c1862d52f889d` / `58906b6b599f8c097193626c085958896d4a8dc1` |
| 原始证据目录 | `/Users/hudi/Documents/novo cube/AgentSandbox 优化/work/sandbox-optimize/bench/20261221-vfs-macos/logs/` |

基线测试快照：`82effc38c559f688074722a26e97fc665ecf52bbbb696b496b27c095a4f6d541`（含 `README.md`、`hello.txt`、`empty.txt`、64 MiB `big.bin`、嵌套目录、`goproj`、symlink、UTF-8 文件）。事后快照：`93b85886f92f93fd3cb43a7e29e41a8f48163fb899a5d7e06bcc67418b8c90a0`。

## 2. 实际挂载命令

服务端只绑 loopback 高位端口，macOS 客户端接受高位端口，**不需要 2049 端口转发或 root 运行服务端**；只有 `mount` 本身需要管理员权限。

基线 `mountcmd.go` / `ws-vfs-nfs` 实际打印的命令（清单第 1 条原样）：

```sh
sudo mount -t nfs -o port=54547,mountport=54547,vers=3,tcp,nolocks,noacl,nobrowse,nosuid,nodev,rsize=131072,wsize=131072,hard,intr,actimeo=1 localhost:/ /Volumes/wsvfs
```

最终补丁分支的挂载命令（`locallocks` 替代 `nolocks`，实测端口 `54560`）：

```sh
sudo mkdir -p /Volumes/wsvfs
sudo mount -t nfs -o port=54560,mountport=54560,vers=3,tcp,locallocks,noacl,nobrowse,nosuid,nodev,rsize=131072,wsize=131072,hard,intr,actimeo=1 localhost:/ /Volumes/wsvfs
```

`mount` 输出：

```text
localhost:/ on /Volumes/wsvfs (nfs, nodev, nosuid, nobrowse)
```

基线 `nfsstat -m` 参数（`logs/01-mount-list.log`；最终轮选项相同，只是 `nolocks` → `locallocks`）：

```text
vers=3,tcp,port=54547,mountport=54547,hard,intr,noacl,nolocks,rsize=131072,wsize=131072,acregmin=1,acregmax=1,acdirmin=1,acdirmax=1
```

认证成功后的 `mount` 实测耗时 `real 0.03s`（< 5 s）。空闲 10 分钟复核见 §3 第 1 条。

`/sbin/umount /Volumes/wsvfs` 在本机 macOS 27 即使 root 也返回 `Operation not permitted`；使用清单允许的替代命令成功（非 root 直接执行也可）：

```sh
diskutil unmount /Volumes/wsvfs
```

注意：`diskutil unmount` 会顺带移除空的 `/Volumes/wsvfs` 挂载点目录，重新挂载前需 `mkdir -p /Volumes/wsvfs`。本轮最终卸载使用非 root `diskutil unmount`，零密码弹窗。

## 3. 14 条清单结果

| # | 检查项 | 结果 | 证据与说明 |
| --- | --- | --- | --- |
| 1 | `mount` 成功、选项确认、记录 `nfsstat` | **通过**（最终用 `locallocks` 挂载） | 基线 `nolocks` 与最终 `locallocks` 均挂载成功；`logs/01-mount-list.log` 记录 `vers=3,tcp`、`rsize/wsize=131072`、`acregmin/max=1`、`acdirmin/max=1`；`logs/26-fix-verification-2.log` 对应最终轮。10 分钟空闲复核通过（下方注）。 |
| 2 | `ls -la` 完整虚拟树，spool 不增长 | **通过** | `logs/01-mount-list.log`、`logs/02-reads-find.log`；`ls -laR` 列出全部条目，spool 始终 `0` 个文件 / `0 KiB`。Finder/Spotlight：`open -g -a Finder` 0.04s 返回不挂起；`mdfind -onlyin` 0.09s 返回空、`mdls` 找不到（`nobrowse` 未索引），均无挂起。 |
| 3 | `dd` 读 64 MiB 文件前 1 KiB，spool 增长 ≤ 1 chunk | **通过** | `logs/02-reads-find.log`；前 1 KiB SHA-256 与本地一致；spool 增长 `0`（按需读甚至不落 spool，满足 ≤ 1 chunk）。 |
| 4 | `echo >> f`、`cp`、`mv`、`rm`、`mkdir -p a/b/c` 与 APFS 一致 | **有条件通过** | `logs/03-ops-chmod-caseoff.log`：命令全部成功。**差异**：macOS 会为 xattr/provenance 自动生成 AppleDouble 旁路文件 `._b`、`._c`、`._hello.txt` 等（见 §4.5），它们成为 VFS 中的真实普通文件。 |
| 5 | `truncate`、`chmod 600` 重挂载保持、`chown`/`touch -m` 失败 | **通过** | `logs/03-ops-chmod-caseoff.log`、`logs/19-item13-restore.log`：`truncate -s 0` 通过，`chmod 600` 重挂载与快照恢复后保持；`chown 0:0` -> `Operation not permitted`。最终轮 `logs/26-fix-verification-2.log`：`touch -m` -> `Operation not permitted`（exit 1），`chown`、`truncate`、`chmod` 均符合预期。 |
| 6 | 挂载点 `git init && git add . && git commit` 成功且 `git status` 正确 | **通过（带旁路文件差异）** | 最终轮 `logs/26-fix-verification-2.log`：`git init`、`git add`、`git commit` 全部 exit 0；`git rev-parse HEAD` 返回提交哈希，`git diff` 正常，`git status` 显示 `M a.txt`。**差异**：`git status` 额外把 macOS 生成的 `._.git`、`._a.txt` 列为 untracked（AppleDouble 真实文件）；已有仓库的 `git status`/`diff`/`rev-parse`/`log` 在 `logs/20-git-readonly-repo.log` 也通过。 |
| 7 | Python open/read、`grep -r`、`head -1` | **通过** | `logs/02-reads-find.log`；均正常返回。 |
| 8 | `find . -name '*.go'` 不触发全量物化 | **通过** | `logs/02-reads-find.log`；spool 前后均 `0 KiB`、无 spool 文件；服务端未报告额外取块（仅元数据遍历）。 |
| 9 | 大小写行为：case-fold on 找到 `README.md`，off 返回 ENOENT | **补丁后通过** | `logs/03-ops-chmod-caseoff.log`、`logs/26-fix-verification-2.log`：off 时 `cat readme.md` -> `No such file or directory`（ENOENT）。基线 CLI 无 `--case-fold` 开关（基线项失败）；补丁加开关并修复写路径后，`logs/17-casefold-patched.log` 证明 on 时 `readme.md`/`README.MD` 可读，创建/嵌套创建/rename/symlink 全部成功。 |
| 10 | `sync`/`fsync` 后 `kill -9`，确认 COMMIT 无屏障的诚实性 | **通过（诚实性）** | `logs/12-durability-kill9.log`、`logs/13-after-restart-data.log`：`fsync` 返回成功，字节存在于 spool 文件；`kill -9` 后 hard mount 访问阻塞（`timeout 5` 退出 124，需强制卸载）；用同一原快照重启后 `sync-test.txt` 与 `append.txt` 均消失，只有原快照内容。**结论：fsync 成功不等于持久化**，与文档一致；未落快照的 overlay 写入在进程被杀后丢失。 |
| 11 | 两进程并发 append，不结构性损坏且可 `cat` | **通过** | `logs/07-concurrent-append.log`：两进程各 300 行，共 600 行，600 行全部合法、无撕裂/损坏，`cat` 成功；本次未观察到丢写（丢写仍可能在其它时序发生）。 |
| 12 | `umount`（或 `diskutil unmount`）成功，无 busy | **通过** | `logs/08-unmount1.log`：普通 `umount` 非 root 报 `Operation not permitted`；管理员下普通 `/sbin/umount` 本机也报 `Operation not permitted`；`diskutil unmount` 成功（包括**非 root 直接执行**，`logs/24-final-unmount-unprivileged.log` 与最终卸载），无 `Resource busy`、无需杀进程。 |
| 13 | 卸载后 `snapshot`/`restore` 吸收 spool，无大小写冲突或 symlink 逃逸 | **补丁后通过** | 补丁新增 `--snapshot-on-exit`：`logs/server6-casefold-patched.log` 退出时保存 `93b8588...`；`logs/18-item13-pre.log` 记录卸载前状态；`logs/19-item13-restore.log` 恢复得到 18 files / 5 dirs / 2 symlinks，`new-moved.txt`（600、内容正确）、`trunc.txt`（size 0）、`CaseDir/inner.txt`、两个 symlink 目标 `hello.txt`、`big.bin` SHA-256 与本地一致；恢复目录无大小写冲突、无 symlink 逃逸。恢复也包含 `._*` AppleDouble 文件。 |
| 14 | 服务端重启后旧挂载 stale，客户端重挂后恢复可读 | **通过** | `logs/14-stale-handles.log`：同一端口重启服务端后旧挂载 `cat`/`ls` 均报 `Stale NFS file handle`；卸载并重新挂载后 `hello.txt` 与目录树可读。 |

**第 1 条 10 分钟空闲复核**：开始时间 `2026-12-21 10:26:46 +0800`，结束时间 `2026-12-21 10:36:50 +0800`（实际空闲 10 分 04 秒，期间未访问挂载点）；`logs/23-idle-10min.log` 记录 `mount` 仍在、`cat /Volumes/wsvfs/hello.txt` 返回 `hello world`、`ls` 正常（exit 0），未被自动断开。

**额外：只读挂载**（验收标准要求）：`--read-only` 服务端 + `ro` 挂载，`logs/15-readonly-erofs.log`：`touch`、`mkdir`、`chmod`、`truncate`、`rename`、`unlink`、`open(O_WRONLY|O_CREAT)` 全部返回 `EROFS`（errno 30），读取正常。

## 4. 失败、限制与根因

### 4.1 默认 `nolocks` 导致 `go build` / `go test` 失败（已修复为 `locallocks`）

- 现象：`go build ./...` 报 `go: RLock /Volumes/wsvfs/goproj/go.mod: operation not supported`；Python `flock` 返回 `errno 45 ENOTSUP`。
- 根因：macOS `nolocks` 关闭 NFS 锁后，本地 `flock(2)` 直接返回 ENOTSUP，而 Go 的文件锁与部分 git 操作依赖 `flock`/`fcntl`。之前 `billyfile.go` 注释把 `nolocks` 误解为「客户端本地锁」。
- 修复：`nfs/mountcmd.go` 改为 `locallocks`（macOS 客户端在本地 VFS 满足 flock/fcntl）。实测 `logs/09-locallocks.log`、最终轮 `logs/26-fix-verification-2.log`：`flock ok`、`go build ./...` exit 0、`go test -count=1 ./...` 通过。**取舍**：锁只在单客户端本地生效，多客户端/多挂载不协调（与 loopback 单用户设计一致）。

### 4.2 NFSv3 `CREATE EXCLUSIVE`、后续 `SETATTR` 与 `LINK/MKNOD` 畸形响应（已修复）

- 基线现象：`git init` 失败；Python `os.open(path, O_WRONLY|O_CREAT|O_EXCL)` 返回 `EIO` 但留下 0 字节文件；`ln` 报 `RPC struct is bad`；`touch -m` 报 `EIO`。服务端日志出现 `failing create to indicate lack of support for 'exclusive' mode.`。
- 根因：
  1. `go-nfs v0.1.0` 的 `onCreate` 对 `CREATE EXCLUSIVE` 固定返回 `NFS3ERR_NOTSUPP`，未进入文件系统。
  2. 重写为 `GUARDED` 后，真实 macOS 客户端会在成功 `CREATE` 后发送带 **mode + 初始时间戳** 的 `SETATTR`；快照时间不可变，`Change.Chtimes` 拒绝导致整个 `open(O_EXCL)` 返回 `EPERM`（文件已创建但调用失败）。
  3. `go-nfs` 的 `LINK` 参数布局与 `LINK3resfail` 响应体不符合 RFC 1813（缺 `file_attributes`），`MKNOD` 同样被客户端判为畸形响应。
- 修复（不修改 `go.mod`、不改 Linux FUSE 路径）：新增 `nfs/compat.go` 协议级兼容层（由 `server.go` 包裹 listener）：
  - `CREATE EXCLUSIVE` 在线协议上改写为 `GUARDED` + 全零 `sattr3`，保留 `O_EXCL` 语义（已存在名称仍返回 `EXIST`）。
  - 对同时带 mode/owner/size 与时间的 `SETATTR`，去掉时间字段（仅保留 mode/owner/size）；纯时间更新（`touch -m`）原样交给 `Change`，仍以 `PERM` 拒绝。
  - `LINK` 返回结构正确的 `NFS3ERR_ACCES`（含 `LINK3resfail` 的 `file_attributes`）；`MKNOD` 返回正确 `MKNOD3resfail` 形状的 `NFS3ERR_ACCES`。
- 实测：`logs/26-fix-verification-2.log` 中 `git init/add/commit/status/diff/rev-parse` 全通过；`touch -m`/`chown` 返回 `Operation not permitted`；hardlink 返回 `Permission denied`；`./logs/server9-fix-verify.log` 记录 40 次 `exclusive->guarded` 与 40 次 `stripped post-create times` 命中。协议单测 `TestExclusiveCreateCompatibility`、`TestRefusalReplyShape`、`TestCreateModes`、`TestSetattr` 通过（`logs/nfs-protocol-tests-final.log`）。
- 影响范围说明：兼容层位于 NFSv3 传输层，Linux NFS 客户端若使用同一传输也会受益/受所述 `PERM` 语义影响；**Linux FUSE 完全不经过该文件**。`GOOS=linux GOARCH=amd64` 与 `arm64` 交叉编译通过；Linux 运行时未实机复跑（见 §8）。

### 4.3 case-fold 写路径缺陷（已修复，涉及共享文件）

- 现象：基线 `ws-vfs-nfs` 无 `--case-fold` 开关；补丁初版开启后，读 `readme.md` 成功，但创建文件/目录报 `Permission denied`（`logs/16-casefold-on.log`）。
- 根因：`ops.Resolve` 在大小写折叠时要求路径**每一段（包括新文件名）**都已存在，创建/建目录/symlink/rename 目标因此被折叠成 ENOENT；NFS `billyfs` 的 open/mkdir/rename/symlink 也先做了全路径 Resolve。
- 修复（最小共享文件改动，已列入 §5）：`ops/ops.go` 增加 `ResolveParent` 与 `resolveWrite`，创建类操作只折叠已存在父目录、保留新文件名；`nfs/billyfs.go` 增加 `resolvePath` 在不存在时回退父目录折叠。`logs/17-casefold-patched.log` 实测创建、嵌套创建、大小写查找、rename、symlink 全部成功。同时新增单测 `TestCaseFoldLookupAndCreate`。

### 4.4 时间与 owner 修改：明确拒绝

- `chown` 返回 `EPERM`（`Operation not permitted`）。
- `touch -m` 现在也返回 `Operation not permitted`（exit 1）：`Change.Chtimes` 返回 `NFSStatusPerm` 而非 `NFSStatusNotSupp`，因为 macOS 将 `NFS3ERR_NOTSUPP` 映射为 `EIO`，看起来像传输故障。`SETATTR` 兼容层只对随 `CREATE EXCLUSIVE` 的 mode+times 组合剔除时间；纯时间修改仍被拒绝，不会静默成功。

### 4.5 AppleDouble `._*` 旁路文件（已知限制）

- macOS 客户端把 xattr/provenance 以 `._<name>` 普通文件写入服务端（`xattr -w user.test value` 成功，`xattr -l` 可见 `user.test` 与 `com.apple.provenance`；`mkdir`/创建文件也会产生 `._*`）。因此目录树、快照与 restore 均多出这些文件（`logs/19-item13-restore.log` 中 `files=18` 包含它们），也会出现在 `git status` 的 untracked 项中（`?? ._.git`、`?? ._a.txt`）。
- 尝试过在挂载选项中加入 `nouserxattr`，本机 `mount_nfs` 报 `option "nouserxattr" not known` 并忽略，故已从 `mountcmd.go` 移除；未找到可用的系统级关闭开关。
- 这是 macOS NFSv3 客户端在服务端不支持 NFSv4 named attrs 时的标准行为，不影响读写正确性；建议使用方在 git 中忽略 `._*`，或后续在设计里决定是否过滤/支持 native xattr。当前未做过滤。

### 4.6 hardlink / mknod 限制

- `ln` 现在返回清晰的 `Permission denied`（`NFS3ERR_ACCES`），不再是畸形的 `RPC struct is bad`；仍不支持 hardlink，属于快照格式/语义的显式限制。
- `mknod` 由兼容层返回结构正确的 `NFS3ERR_ACCES`；未实机创建设备节点（见 §8）。

### 4.7 `umount` 异常

- 本机 macOS 27 上 `/sbin/umount` 即使通过管理员授权也报 `Operation not permitted`，`diskutil unmount` 正常（非 root 也可）；未进一步定位系统原因。清单允许 `diskutil unmount`，因此第 12 条通过，自动化脚本应优先使用它。

### 4.8 服务端日志与稀疏性

- 服务端没有请求计数/字节数日志，清单第 8 条「bytes fetched if the server reports them」只能记录「未报告」；以 spool 0 KiB + find 快速完成作为元数据-only 证据。

## 5. 交付的补丁与改动范围

分支：`poc/workspace-vfs-macos-20261221`（基于 `2f22bd75ec38eec71d1e87474e7f3e1145a63a4d`），commits：

- `804511a6` `fix(workspacevfs): make macOS NFS mount usable for Go, git and case-fold`
- `6c7c2083` `docs(workspacevfs): record macOS NFS acceptance findings and evidence`
- `1f320e61` `fix(workspacevfs): add NFSv3 compat shim for macOS exclusive create`

允许范围内的改动：

- `poc/workspacevfs/fuseadapter/nfs/compat.go`（新增）：NFSv3 线协议兼容层（`CREATE EXCLUSIVE`→`GUARDED`、post-create 混合 `SETATTR` 去时间、`LINK/MKNOD` 正确拒绝体）。
- `poc/workspacevfs/fuseadapter/nfs/server.go`：用 `compatListener` 包裹 listener。
- `poc/workspacevfs/fuseadapter/nfs/change.go`：`Chtimes` 拒绝码改为 `NFSStatusPerm`（避免 macOS 映射为 EIO）。
- `poc/workspacevfs/fuseadapter/nfs/mountcmd.go`：`nolocks` → `locallocks`，并修正帮助说明。
- `poc/workspacevfs/fuseadapter/nfs/mountcmd_test.go`：断言同步，并检查 Linux 命令不误用 `locallocks`。
- `poc/workspacevfs/fuseadapter/nfs/billyfile.go`：修正锁相关注释。
- `poc/workspacevfs/fuseadapter/nfs/billyfs.go`：写路径通过 `resolvePath` 在新目标不存在时仅折叠父目录。
- `poc/workspacevfs/fuseadapter/nfs/nfs_test.go`：新增 `TestCaseFoldLookupAndCreate`、`TestExclusiveCreateCompatibility`、`TestRefusalReplyShape`，更新 `TestCreateModes`/`TestSetattr` 预期。
- `poc/workspacevfs/fuseadapter/cmd/ws-vfs-nfs/main.go`：新增 `--case-fold` 与 `--snapshot-on-exit`（退出时保存快照并打印新 ID/统计）。
- `poc/workspacevfs/fuseadapter/ops/ops.go`：新增 `ResolveParent` / `resolveWrite`，修复 case-fold 创建路径（**共享文件最小改动**）。
- `poc/workspacevfs/fuseadapter/helpers_test.go`、`ops/ops_test.go`：`ErrUnsupported` 期望改为 `syscall.EOPNOTSUPP`（Darwin 上 `ENOTSUP` 与 `EOPNOTSUPP` 不同；**共享测试改动**）。

测试结果：`cd poc/workspacevfs/fuseadapter && go build ./... && go test ./... -count=1` 在 macOS 上全绿（`logs/tests-final.log`）；`go test ./nfs -run 'TestExclusiveCreateCompatibility|TestRefusalReplyShape|TestCreateModes|TestSetattr|TestCaseFoldLookupAndCreate' -count=1` 全 PASS（`logs/nfs-protocol-tests-final.log`）；Linux 交叉编译 `GOOS=linux GOARCH=amd64/arm64 go build ./...` 通过。基线工作区自带测试在 macOS 上原有多个失败（FUSE `CaseFold` 创建缺陷 + errno 常量差异），上述修复后消除。

## 6. 工具矩阵（挂载点实测）

| 工具/操作 | 结果 | 说明 |
| --- | --- | --- |
| `ls` / `find` / 元数据遍历 | 通过 | 不物化 spool；完整虚拟树 |
| `cat` / `head` / `grep -r` / Python `open` | 通过 | 按需读正常 |
| `dd` 64 MiB 首 1 KiB | 通过 | `0.002s`，SHA 一致，spool 0 |
| `echo >>` / `cp` / `mv` / `rm` / `mkdir -p` | 有条件通过 | 产生 `._*` AppleDouble 旁路文件 |
| `truncate` / `chmod` | 通过 | 重挂载与快照恢复保持 |
| `chown` | 通过（按预期失败） | `Operation not permitted`（EPERM） |
| `touch -m` | 通过（按预期失败） | `Operation not permitted`（EPERM；不再 EIO） |
| symlink 创建/读取往返 | 通过 | 相对 target 正确，快照恢复一致 |
| hardlink | 通过（按预期失败） | `Permission denied`（不再 `RPC struct is bad`） |
| xattr | 有条件通过 | 通过 `._*` AppleDouble 文件持久化 |
| `git status` / `git diff` / `git rev-parse` / `git log` | 通过 | 现有仓库正常；untracked 列表含 `._*` |
| `git init` / `git add` / `git commit` | **通过** | 最终轮 `logs/26-fix-verification-2.log` 全 exit 0 |
| `go build` / `go test` | **通过（需 `locallocks`）** | 补丁挂载命令已默认 `locallocks` |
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
- `server1.log`…`server7-gitrepo.log`、`server8-fix-verify.log`、`server9-fix-verify.log`：各轮服务端日志（`server9` 含兼容层命中计数日志，调试输出已从最终二进制移除）。
- `01-mount-list.log`、`02-reads-find.log`、`03-ops-chmod-caseoff.log`：挂载选项、元数据/读取、基础操作、chmod/truncate、case-off。
- `04-git-go-dir.log`：基线 `git init`、`go build/test` 失败与目录内容。
- `05-diagnostics.log`、`06-locks-appledouble.log`、`07-concurrent-append.log`、`08-unmount1.log`：锁/errno/AppleDouble、并发 append、卸载。
- `09-locallocks.log`、`10-git-locallocks-template.log`、`11-symlink-hardlink-xattr-finder.log`：`locallocks` 修复验证、git 模板限制、symlink/hardlink/xattr/Finder/Spotlight。
- `12-durability-kill9.log`、`13-after-restart-data.log`、`14-stale-handles.log`、`15-readonly-erofs.log`：耐久性、重启丢写、stale handle、只读 EROFS。
- `16-casefold-on.log`、`17-casefold-patched.log`：case-fold 基线/补丁验证。
- `18-item13-pre.log`、`19-item13-restore.log`、`23-idle-10min.log`、`24-final-unmount-unprivileged.log`：快照前状态、restore 校验、10 分钟空闲复核、最终非 root 卸载。
- `20-git-readonly-repo.log`、`21-git-nolocks.log`、`22-exclusive-create.log`：已有 git 仓库、nolocks 对照、CREATE EXCLUSIVE 诊断。
- `verify-fix.sh`、`25-fix-verification.log`（修复初版验证，git 仍失败）、`26-fix-verification-2.log`（最终轮全部通过）、`server9-fix-verify.log`。
- `tests-patched.log`、`tests-final.log`、`nfs-protocol-tests.log`、`nfs-protocol-tests-final.log`：macOS 上单测与 NFS 协议测试输出。
- `big-first-1k.bin`：`dd` 读出的 1 KiB 校验样本。

## 8. 未验证项

- Linux 实机运行回归（本次仅做了 `GOOS=linux` amd64/arm64 编译；Linux FUSE 路径未改动，但 NFS 传输层兼容逻辑未在 Linux 上运行测试）。
- 大小写敏感 APFS 卷（仅验证了本机大小写不敏感 APFS 上 case-fold on/off）。
- 多客户端/多挂载并发锁协调（`locallocks` 只保证本地）。
- 超过 10 分钟的长稳、服务端 OOM/磁盘压力、soft mount 可用性取舍、`mknod`/设备文件实机创建。
- AppleDouble `._*` 是否应过滤、以及 NFSv4/named attrs 兼容方案（当前按已知限制记录）。
- 最终 commit `1f320e61` 的完整 14 条清单复跑中，第 13 条快照/恢复与第 10/11/14 条沿用 `804511a6`/`6c7c2083` 时期的实机证据；`1f320e61` 仅改动 `nfs` 兼容层/拒绝码，不涉及快照、并发写入与 handle 生命周期，且最终轮已复跑 git/go/基础属性/挂载/卸载/diff/rev-parse。macFUSE 未尝试（未安装，且当前 NFS 路径已可用，无需系统扩展）。
