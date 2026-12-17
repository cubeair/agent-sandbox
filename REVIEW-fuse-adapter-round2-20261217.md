# Workspace VFS FUSE 适配层 独立评审（第二轮）

- 日期：2026-12-17
- 对象：`agent-sandbox` 分支 `poc/workspace-vfs-20261217`，HEAD `dac15e35`（tree `90571e737e2622add9af60c622e8e4c8f856f88f`）
- 本轮提交：`e84545a9`（3 个阻塞项 + 非阻塞项）、`dac15e35`（让回归测试在旧代码上失败）
- 基线：`92f7e358`；上一轮评审对象：`48f48ddd`
- 交付物：共享目录 `vfs-poc-20261217/` 下的 `REPORT-v5.md`、`0007`/`0008` 补丁、8 提交 bundle、`evidence-mount-round2-20261217.log`
- 评审方式：只读代码审查；在独立沙箱从 bundle 还原、跑门禁、跑真实内核挂载，并用一次性探针复验交付证据没有覆盖的路径。未修改交付代码，未 push。

## 0. 基线与可复现性

- bundle 与「`0001`…`0008` 顺序打补丁」都还原出 tree `90571e73`，与 HEAD 一致；工作树干净。`92f7e358` 从 `origin` 取回后补齐了 bundle 的前置提交。
- 复验的文件集合与 `stat.txt` 一致（80 文件），本轮两个提交只改了 `poc/workspacevfs/fuseadapter/`。
- `origin` 上同名分支 tip 仍是 `36858b8`，不包含本轮提交；交付方已按上一轮提示没有以它为基线，本轮复核也未使用它。
- 复现环境：Linux 6.18.5，5 核；无 gcc（不能 `-race`）；无 Kubernetes 集群；`/dev/fuse` 由 `mknod` 创建后在 `unshare -Urm` 内挂载；沙箱内无 `fusermount`/`fusermount3`。

## 1. 结论

**通过。第二轮无剩余阻塞项，建议接受进入下一阶段。**

三个阻塞项都按根因修复，并且我用独立测试复验了关键行为：

- B1：空 `SpoolDir` 下 `statfs` 返回 `ENOSYS`；真实挂载上 `statfs(2)` 立即返回 `ENOSYS`，没有递归、没有线程爆炸。
- B2：只读挂载的 `ro` 确实进入内核挂载选项（`/proc/mounts` 为 `ro,...`），真实挂载上写、建目录、chmod、chown、utimes、rename、unlink、truncate、symlink 全部 `EROFS`；适配层的变更入口也都返回 `EROFS`。
- B3：回退只匹配「helper 缺失」；我用「无 fusermount + `DirectMount:false`」的真实挂载证明回退分支确实执行并成功；又用「存在但拒绝的 helper」证明不会被绕过，且错误原文保留。

但交付报告与证据有 4 处事实性偏差，**必须在报告或下一提交更正**（不影响上述功能结论）：

1. 只读挂载的 `/proc/mounts` 断言是空断言（`group_id` 里就含 `ro` 子串）。
2. `fallocate` 只断言「有错误」，没有断言 `ENOTSUP`，与补丁信息和报告的说法不符。
3. `copy_file_range` 在本环境（6.18.5）实际成功（内核通用回退复制了正确字节），文档写的「内核返回 ENOTSUP」不成立。
4. 孤儿文件写后刷新 attr 缓存实际上写到了重新分配的 inode 上；`fstat` 不是「属性超时后更新」，而是永远停在旧值。报告给的原因（DIRECT_IO + 内核未发 getattr）不是实际原因。

## 2. 阻塞项复核

### B1. 空 `SpoolDir` 的 statfs：已修复

**修复位置与内容**

- `poc/workspacevfs/fuseadapter/statfs.go:41-48`：`SpoolDir == ""` 直接返回 `ENOSYS`；`spoolPath()` 回退已删除，全包 `grep spoolPath` 无匹配。
- `poc/workspacevfs/fuseadapter/provider.go:71-76`：注释改为「空值使 statfs 返回 ENOSYS」，与实现一致。
- `poc/workspacevfs/fuseadapter/statfs_empty_test.go:35-47`：父测试用 20s 超时拉起子进程执行子测试。

**独立验证**

- 单测：`TestStatfsWithoutSpoolDirFailsClosed` PASS。
- 反证：在临时工作树把回退改回 `spool = s.cfg.Mountpoint`，该测试立即失败，输出与交付日志一致：

  ```text
  statfs without a spool directory = errno 0, want ENOSYS
  ```

  说明测试确实锁住了「回退到挂载点」这一缺陷。
- 真实挂载探针（空 `SpoolDir` + `DirectMount:true`）：`unix.Statfs(mountpoint)` 返回 `function not implemented`（`ENOSYS`），进程正常，无递归、无残留挂载。

**子进程回归测试的可靠性（按问题逐条回答）**

- 超时：父测试有 20s `CommandContext`，子进程失败会在 0.01s 内返回，实测稳定。
- 「复发只会打死子进程」：**这一点没有被测试证明**。子测试根本不挂载，只调用 `ops.statfs`，因此它无法制造「statfs 测量自身挂载点」的递归；它锁住的是返回值必须是 `ENOSYS`。真正的递归安全来自真实挂载探针（我本轮做了）与代码路径。
- 另外，如果未来真的在子进程里进入不可中断的 `D` 状态，`CommandContext` 的 kill 与 `Wait` 能否及时回收无法在当前沙箱保证（上一轮见过不可回收的 `D` 进程）；这是理论风险，本轮未复现。

**残留（非阻塞）**

`Config.SpoolDir` 仍未做位置校验（`adapter.go:180-209`）。如果调用方把 `SpoolDir` 设为 `Mountpoint` 本身或它的子目录，`statfs` 仍会对本挂载做 `statfs` 并递归（`statfs.go:41-48`）。这属于误配置，且当前 CLI 还没有接入 fuseadapter（全仓只有测试使用），所以不阻塞；但下一阶段接入前建议在 `New`/`Mount` 拒绝「spool 位于 mountpoint 内」。

### B2. `ReadOnly`：双层都已落地，未发现漏网变更

**传输层**

- `poc/workspacevfs/fuseadapter/transport_linux.go:66-70`：`ReadOnly` 向 `MountOptions.Options` 追加 `ro`。
- 真实挂载探针读到：

  ```text
  rw options: "rw,nosuid,nodev,relatime,user_id=0,group_id=0,max_read=131072"
  ro options: "ro,nosuid,nodev,relatime,user_id=0,group_id=0,max_read=131072"
  ```

  内核挂载确实是只读。更直接的证据是：只读挂载上 `chmod`/`chown`/`utimes` 返回 `EROFS`，这是 VFS 层的 `MS_RDONLY` 检查；适配层对这三种操作返回的是 `ENOTSUP`，所以不可能是适配层伪造的 `EROFS`。

**适配层**

- `ops.mutable()`（`ops.go:48-53`）覆盖 `open` 的写打开（`ops.go:89-94`）、`create`（`ops.go:103-106`）、`mkdir`（`ops.go:132-135`）、`remove`（`ops.go:151-154`）、`rename`（`ops.go:168-171`）、`truncate`（`ops.go:191-194`）。
- `File.Write`（`file.go:69-72`）、`File.Setattr`（`file.go:135-138`）、`Node.Setattr` 的 size 分支（`node.go:200-204`）都返回 `EROFS`。
- 单测 `ops_test.go:271-309` 覆盖 6 种变更 + 写打开 + 正常读；`file_test.go:256-277` 覆盖写与 truncate。

**逐项检查用户点名的漏网操作**

| 操作 | 只读挂载实测 | 结论 |
| --- | --- | --- |
| chmod / chown / utimes | `EROFS`（VFS 层） | 无变更 |
| rename 跨目录 | `EROFS` | 无变更 |
| unlink / rmdir | `EROFS` | 无变更 |
| truncate | `EROFS` | 无变更 |
| symlink / mknod / link | `EROFS`（VFS）/ 适配层 `ENOTSUP` | 无变更 |
| fallocate | 写打开先被 `EROFS` 拒绝；适配层未实现 | 无变更 |
| copy_file_range | 目标写打开被 `EROFS` 拒绝；适配层未实现 | 无变更 |
| `O_RDONLY\|O_TRUNC` | 内核 `EROFS`；即便到达适配层，core 只在 `O_WRONLY/O_RDWR` 时 truncate（`vfs/handle.go:55-85`） | 无变更 |

我最初怀疑 `O_RDONLY|O_TRUNC` 能绕过适配层，探针在 mock 上确实复现了 truncate；核对 core 后确认 mock 与 core 语义不同（core 的 `writable` 只由 `O_ACCMODE` 决定），因此**不是缺陷**，不列为问题。

**测试强度问题（非阻塞，见 §3-N3）**

`mount_integration_test.go:376` 用 `strings.Contains(readRoOption(...), "ro")` 断言挂载选项。真实 rw 选项里 `group_id=0` 就包含子串 `ro`，所以这个断言在缺少 `ro` 时也会通过。本轮由我的探针补上了「真实 ro 选项 + VFS 层 EROFS」的证据；交付测试本身应改为按逗号切分后精确匹配 `ro`。

### B3. DirectMount 回退：条件已收窄，原错误保留，回退分支已真实执行

**代码**

- `transport_linux.go:71-88`：只有 `!cfg.DirectMount && helperMissing(err)` 才重试；重试失败返回 `mount %s: %w; the direct mount retry also failed: %v`，原始错误用 `%w` 保留。
- `transport_linux.go:96-108`：`helperMissing` 同时要求错误文本含 `fusermount`，且 `errors.Is(exec.ErrNotFound)` 或 `errors.Is(io/fs.ErrNotExist)`。permission denied、非零退出、无关 ENOENT 都不满足。

**验证**

- 单测：`transport_linux_test.go:35-84` 七组判定；`:99-116` 重试两次且 `DirectMount` 从 false 变 true；`:118-136` 重试失败后 `errors.Is(err, exec.ErrNotFound)` 为真且带两段信息；`:138-155` 拒绝型 helper 只调用一次、错误原文保留。
- 真实 go-fuse 错误形态：缺失 helper 时 `exec.LookPath` 返回 `*exec.Error`（`ErrNotFound`），文本含 `fusermount3`，`helperMissing` 为真；这与单测的合成错误一致。
- **交付证据没有执行回退**：`mount_integration_test.go:98-103` 与 `:362-368` 都固定 `DirectMount:true`，与 REPORT-v5 §6.1 的自述一致。
- **我补做了真实回退**：在临时工作树把两处改为 `DirectMount:false`，沙箱无 `fusermount`，真实挂载整轮 PASS（0.08s），说明适配层的回退分支确实执行并成功。
- **我补做了「拒绝型 helper」**：`PATH` 放一个存在但 `exit 1` 的 `fusermount3`，真实挂载返回 `mount ...: fusermount exited with code 256`，只尝试一次，没有绕过。该结果与单测语义一致。

结论：B3 修复正确，且不再只是单测覆盖。建议把「无 helper + `DirectMount:false`」的真实挂载纳入交付证据，避免下一轮再次被问到。

## 3. 非阻塞项复核

### N1. O_APPEND 改为挂载级锁：正确，测试能失败

- `adapter.go:136-138` 的 `appendMu` 从 `File` 移到 `state`；`file.go:73-83` 在锁内 `Stat()` 后 `WriteAt`。
- 单测 `TestAppendIsSerializedAcrossHandles`（`file_test.go:279-322`）用 `writeDelay` 放大窗口。我在临时工作树改回 per-handle 锁，连跑 3 次全部失败（`want 75 (lost writes)`），说明测试确实锁住了跨句柄丢失写。
- 语义边界：同一挂载的所有客户端都经同一个 FUSE daemon，跨进程 append 也串行；不同挂载不协调。README `:60-63` 已按此改写，准确。
- 未验证：真实挂载上两个进程各持 `O_APPEND` fd 并发写（交付测试与我的探针都只做了同进程两个句柄）。单挂载内的推理成立，但未做跨进程实测。

### N2. 孤儿 fstat：不再 ENOENT，但「写后刷新」是无效的

- `node.go:86-99` 在路径解析 `ENOENT` 时回退到 `state.recall(n.ino)`，因此 unlink 后的 `fstat` 不再失败；真实挂载已验证。
- **但刷新落点错了**：`ops.remove`（`ops.go:159-163`）会 `inodes.forget(path)`；随后 `File.Write`（`file.go:88-90`）调用 `inodes.ino(f.handle.Path())`，这会为已删除路径**重新分配**一个 inode 号，然后把新属性记到新号上。孤儿节点仍用旧号查缓存。
- 探针结果（mock）：

  ```text
  orphan inode 2 stayed at size 11; the refresh went to new inode 3 with size 12
  ```

  也就是说 `fstat` 的 size 会**一直**是旧值，不是 README `:105-110` 与 REPORT-v5 §6.3 说的「最多等到 1s 属性超时」。写和读通过句柄仍然正确，所以不是数据错误，但这是可观察的 `fstat` 契约偏差。
- 根因还有一层：`go-fuse` 的 `rawBridge.getattr` 优先调用 `Node.Getattr`（v2.12.1 `fs/bridge.go:642-651`），而 `Node.Getattr` 把传入的 `fs.FileHandle` 丢掉了（`node.go:86` 的 `_ fs.FileHandle`），所以 `File.Getattr`（`file.go:120-132`）仍是死代码。
- 建议（下一提交）：`Node.Getattr` 在 `f` 是 `*File` 时优先用 `f.handle.Stat()` 填充；缓存只作为没有句柄时的兜底。这同时修掉 truncate 后 `fstat` 仍旧值的问题。另：`attrs` map（`adapter.go:142-159`）不像 inode 表那样有回收说明，建议在 README 的 Known limits 里一并写明。

### N3. 集成断言：多数已加强，两处仍然弱

已确认有效：

- mmap 断言 `errors.Is(err, syscall.ENODEV)`（`mount_integration_test.go:195-201`）。
- statfs 同时比较 `Bavail` 与 `Bfree`（`:227-239`）。
- 窗口读与并发读断言 `n == len(buf)`（`:174-176`、`:308-311`）。
- 只读挂载断言写与 mkdir 为 `EROFS`（`:379-384`）。

仍弱/不实：

1. `fallocate` 只断言「有错误」（`:209-213`），任意错误都能通过；补丁信息与 REPORT-v5 §3 却写成「必须 ENOTSUP」。实测日志是 `operation not supported`，但断言没有锁定它。
2. `/proc/mounts` 的 `ro` 断言是空断言（`:376` + `:472-486`）：rw 的 `group_id=0` 已包含子串 `ro`。建议 `strings.Split(options, ",")` 后精确匹配。
3. `TestMountWithoutDeviceFails`（`adapter_test.go:43-54`）仍与环境相关；本沙箱恰好无权限所以通过，在有 `CAP_SYS_ADMIN` 的主机上会真的挂上并失败。属于既有问题，未在本轮引入。
4. 失败路径清理顺序未改：`defer volume.Close()`（`:96`）早于 `t.Cleanup` 的 unmount（`:111-116`），中途失败会先关 core 再卸载。属测试健壮性，非阻塞。

### N4. mock 的 Lstat 已能锁住符号链接回归：有效

- `mock_test.go:81-99`：`Stat` 解析符号链接，`Lstat` 不解析；`ops_test.go:253-268` 同时断言 lookup 得到 `KindSymlink` 且 `provider.Stat` 得到 `KindFile`。
- 反证：我把 `ops.stat` 强制改回 `provider.Stat`，`TestLookupKeepsSymlinksUnresolved` 立即失败（`lookup link = {Kind:file ...}`）。本轮 N4 通过。

### N5. 文档 ENOTSUP 一致性：fallocate 一致，copy_file_range 事实错误

- README `:86-88`、REPORT-v5 §3/§6.4 统一写成「`copy_file_range`/`fallocate` 未实现，内核返回 `ENOTSUP`」；`fallocate` 实测确实是 `operation not supported`。
- **`copy_file_range` 实测成功**：在真实可写挂载上用 `unix.CopyFileRange` 从 `a.txt` 复制 4 字节到同挂载的新文件，返回 `nil`，目标内容为 `"hell"`。原因应是内核在 FUSE 未实现 `copy_file_range` 时走了 `generic_copy_file_range` 的读写回退，而不是返回 `ENOTSUP`。
- 这不是功能缺陷（数据正确、写仍经过适配层），但文档与报告必须改：不要承诺 `copy_file_range` 会 `ENOTSUP`；可以写「未实现，内核可能用读写回退完成复制，也可能返回 `ENOTSUP`，取决于内核」。
- `fallocate` 的 ENOTSUP 结论只在本环境成立（同样受内核版本影响），文档可保留但应注明是实测行为。

### N6. 其他仍存在的旧问题（不阻塞）

- `errno.go:27-31` 仍写「Every branch here is covered by errno_test.go」，仓库没有该文件（用例在 `helpers_test.go`）。上一轮 N7 未改。
- `flags.go:41-44` 的 `KEEP_CACHE` 理由仍是「内容在挂载期内不会变」，但挂载可写；未观察到数据错误（上一轮实测覆盖写后读一致），但注释理由不成立。
- `ops.go:172-173` 把 core 的「rename 到自身/根」`ErrUnsupported` 映射为 `ENOTSUP`，POSIX 更期望 `EINVAL`；影响很小。
- `node.go:200-216`：同时带 size 与 mode 的 `Setattr` 只处理 size，mode 被静默忽略并返回成功（上一轮 N9）。
- `dev/tools/lint-go:25` 在仓库根运行 `golangci-lint run`，Go 的 `./...` 不进入嵌套 module，因此 CI 的 `make lint-go` 不会检查 `poc/workspacevfs/fuseadapter`。`dev/tools/test-unit` 会按 `**/go.mod` 发现并运行它，测试有覆盖。建议把该 module 加入 lint 脚本，或接受「仅手工 lint」。

## 4. 门禁与真实挂载（本轮实测）

| 检查 | 结果 |
| --- | --- |
| `gofmt -l .`（fuseadapter） | 无输出 |
| `go vet ./...` / `go vet -tags wsvfsfuse ./...` | 通过 / 通过 |
| `go test ./... -count=1`、`-count=5` | 通过（含子进程用例），0.059s / 0.247s |
| 关键用例 `-count=10` | 通过，无抖动 |
| linux/arm64 `go build` | 通过 |
| darwin arm64 / amd64 `go build` + `go vet` | 通过 |
| `CGO_ENABLED=0` | 全矩阵均使用 |
| 根模块 `go test ./poc/... ./cmd/sandbox-workspace-vfs/` | 6 个包全部 ok |
| 交付的 `testdata/mount-integration.sh` | PASS（0.06s），卸载后 `/proc/mounts` 无 fuse 残留 |
| bundle / 补丁链还原 tree | 均为 `90571e73` |
| `golangci-lint`（默认 / `--build-tags=wsvfsfuse`） | **未能独立复验**：`go tool` 下载依赖在 `goproxy.cn` 上停滞 20+ 分钟，已终止；交付声称 0 issues |

## 5. 本环境无法验证的项（不要把推断当结论）

1. macOS 实机挂载（只能用 darwin 交叉编译验证可构建）。
2. `-race`：沙箱无 gcc，全部测试均未在 race detector 下运行。
3. `fusermount` 路径：普通主机上的 `fusermount3` 挂载、`ro` 经 fusermount 的传递、`allow_other`、多用户访问、`/etc/fuse.conf` 策略，均未实测。
4. Kubernetes 集群 / Pod 内挂载（device、securityContext、user namespace 组合）。
5. `golangci-lint` 0 issues（见 §4）。
6. 「子进程测试在递归复发时只打死子进程」：测试不挂载，无法制造递归；`D` 状态下 kill/reap 也未验证。
7. `SpoolDir` 位于 `Mountpoint` 内导致的自递归：只做了代码路径判断，未复现（避免再次产生不可回收线程）。
8. 真实挂载上跨进程 `O_APPEND` 并发写、长时间运行的 inode/attr 增长与吞吐。
9. `copy_file_range` 在其它内核/文件系统上的行为（本环境 6.18.5 上成功回退复制）。

## 6. 是否接受进入下一阶段

**建议接受。** 三个阻塞项均已修复，关键路径有真实挂载证据，门禁全绿（除无法复验的 lint）。进入下一阶段前建议做四件小事：

1. 修正只读挂载的 `ro` 断言（按逗号 token 精确匹配），并把真实 `DirectMount:false` 回退写进交付证据。
2. 把 `fallocate` 断言改为 `errors.Is(err, syscall.ENOTSUP)`（或明确记录「只要求失败」）。
3. 更正 `copy_file_range` 的文档与报告；更正孤儿 fstat 的实际原因，并在下一提交用句柄 `Stat()` 修复 size 刷新。
4. 在 `New`/`Mount` 拒绝 `SpoolDir` 位于 `Mountpoint` 内，堵住 statfs 自递归的另一种入口。

## 附：本轮独立探针（仅临时工作树，未进入交付）

- 反证 B1：临时恢复 `spool = Mountpoint` → `TestStatfsWithoutSpoolDirFailsClosed` 失败（`errno 0, want ENOSYS`）。
- 反证 N1：临时改回 per-handle append 锁 → `TestAppendIsSerializedAcrossHandles` 连续 3 次失败。
- 反证 N4：临时把 `ops.stat` 改回 `provider.Stat` → `TestLookupKeepsSymlinksUnresolved` 失败。
- 真实回退：`DirectMount:false`、无 fusermount → `TestMountIntegration` PASS。
- 拒绝型 helper：假 `fusermount3` exit 1 → 挂载失败，错误 `fusermount exited with code 256`，未绕过。
- 只读元数据：chmod/chown/utimes/rename/remove/truncate/symlink 全 `EROFS`。
- 挂载选项：rw 与 ro 的 `/proc/mounts` options 原文见 §2-B2。
- 空 SpoolDir 真实挂载：`statfs` 返回 `function not implemented`，无挂起。
- 孤儿缓存：旧 inode 2 保持 size 11，刷新落到新 inode 3（size 12）。
- `copy_file_range`：同挂载内复制 4 字节成功，内容一致。
