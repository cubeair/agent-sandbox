# Workspace VFS 复审（v18，tree `55dfff1d`）

复审日期：2026-12-18
复审对象：`61bca5c0`，tree `55dfff1d6cb54aa75f37e1ea505da4e0d9d48daa`（补丁 `0001`–`0024`，基线 `92f7e358`）。
方式：只读复核 + 独立复跑；未改交付代码。

## 结论

**不通过，不可合并。** 5 项中第 1、4 项通过，第 2、3 项未通过：

- 第 2 项（过期文档）仍残留 2 处禁用表述，README 冷启动层级仍写错。
- 第 3 项（证据可追溯）：门禁日志已匹配当前 tree，但 bench 报告/ judgement / summary 没有 `pocCommit`/`pocTree`；现有带这两个字段的产物仍是 `2350c619`/`e01bf0d1`，不是当前 tree。

## 1. toolcheck 证据一致性：通过（有一处 tree 归属提示）

结论：新证据 `wsvfs-profile-20261218/toolcheck/client_golang/` 的 `verdict.json` 与 `mount.txt` 来自同一次运行，逐项 `equal`、`mountExit`、块哈希均可由 `mountexec.go:770` 的判定式重算出来，没有手工合并。最终为 **16/18**，truncate 是自然通过（不是被标成 equal）。

证据：

- `mount.txt` mtime `11:49:21.996`，`verdict.json` mtime `11:49:23.104`，同一批输出；`verdict.json:189` 记录 `pocCommit: 2350c619`，`:236` 记录 `tree: e01bf0d1...`，`runID: toolcheck-e01bf0d1`。
- `mount.txt:54-56`：truncate 输出 `8`，`=== exit 0`；`baseline.txt:54-56` 同样是 `8`、exit 0。
- `verdict.json:157` 起的 truncate 块：`equal: true`、`baselineExit: 0`、`mountExit: 0`、两侧哈希均为 `1:8`。这是自然相等，不是旧版把失败块改标。
- 按 `mountexec.go:770`（`Equal = lok && rok && lb.exit == rb.exit && lb.body == rb.body`）对 18 个块逐块重算：
  - 16 个 `equal=true`；
  - 仅 `hardlink`（baseline 0/`ok`，mount 1/`ln: ... 不支持的操作`）和 `mmap`（`mmap=OK:x` vs `mmap=ERRNO:19:ENODEV`）为 false；
  - `xattr` 两侧均为 exit 1、同样的 `ENOTSUP` traceback，因此 `equal=true` 是正确结果；
  - 所有块的 `baselineHash`/`mountHash` 与原文的 `len(body):body`（按字节长度）一致，无 stale 哈希。
- `verdict.mountExit=0` 与脚本最后一个块 exit 0 一致；`xattr` 块内部 exit 1 不改变整体运行退出码，属于脚本设计。

复现命令：

```bash
cd /trae/shared/agv2_6977cf4df093733066a5cdf75a84b33231042387/wsvfs-profile-20261218/toolcheck/client_golang
python3 - <<'PY'
import json,re
def parse(p):
    blocks={}; cur=None; body=[]
    for line in open(p):
        line=line.rstrip('\n')
        m=re.match(r'^=== exit (\d+)$',line)
        if m and cur:
            blocks[cur]=(int(m.group(1)),'\n'.join(body)); cur=None; body=[]
        elif line.startswith('=== ') and not line.startswith('=== exit'):
            cur=line[4:]; body=[]
        elif cur is not None: body.append(line)
    return blocks
b=parse('baseline.txt'); m=parse('mount.txt'); v=json.load(open('verdict.json'))
ok=0
for x in v['blocks']:
    n=x['name']; be,bb=b[n]; me,mb=m[n]
    eq=(be==me and bb==mb); ok+=eq
    hb=f'{len(bb.encode())}:{bb}'; hm=f'{len(mb.encode())}:{mb}'
    assert x['equal']==eq and x['baselineHash']==hb and x['mountHash']==hm, n
print(ok, '/', len(v['blocks']))
PY
```

输出：`16 / 18`。

**提示**：这份 toolcheck 是 `e01bf0d1`（`2350c619`）的产物，不是当前 `55dfff1d`（`61bca5c0`）。第 22–24 个提交没有改变 toolcheck 的 18 个语义块（hardlink/mmap 限制、truncate 路径未变），所以 16/18 的结论应可沿用；但严格按“当前 tree 证据”要求，应在 `55dfff1d` 上重跑一次。此项归入第 3 项的可追溯性问题。

## 2. 过期文档：不通过

禁用的两句已删除：

- `does not mount anything`：已无。
- `bazil.org/fuse`：已无。
- `No FUSE`：已无。

但仍残留两处禁用表述：

1. `docs/poc-workspace-vfs.md:927`
   ```text
   4. **Eager metadata.** Tree objects are loaded at open rather than lazily.
   ```
   当前实现是懒加载（`poc/workspacevfs/access/coldstart.go:49`、`vfs` 的 lazy tree 测试），与文档矛盾。

2. `docs/poc-workspace-vfs.md:1000`
   ```text
   - FUSE or kernel mount behaviour; none exists in this PoC.
   ```
   当前 tree 已包含 Linux FUSE 与 NFSv3 传输（`fuseadapter/adapter.go`、`fuseadapter/nfs/handler.go`），且真实挂载测试在 `fuseadapter/testdata/mount-integration.sh`。

冷启动层级仍不一致：

- `poc/workspacevfs/README.md:140` 仍写 “scores the root and **one level** of subdirectories”。
- 代码是 root + 两层：`poc/workspacevfs/access/coldstart.go:49` `coldMaxDepth = 2`，`:474-475` 注释明确 “two levels, not one”。

复现命令：

```bash
cd /tmp/review/v18
grep -n "does not mount anything\|bazil.org/fuse\|Eager metadata\|none exists in this PoC\|No FUSE" docs/poc-workspace-vfs.md poc/workspacevfs/README.md
grep -n "one level\|two levels\|coldMaxDepth" poc/workspacevfs/README.md poc/workspacevfs/access/coldstart.go
```

输出会命中 `docs/poc-workspace-vfs.md:927`、`:1000` 和 `poc/workspacevfs/README.md:140`。`REPORT-v18.md:77` 声称“过期文档已同步”，与实际不符。

## 3. 证据可追溯：不通过（门禁通过，bench 元数据失败）

### 3.1 门禁日志：通过

`evidence-gates-v18.log:1`：

```text
# gates for 61bca5c0 (tree 55dfff1d6cb54aa75f37e1ea505da4e0d9d48daa)
```

与当前 HEAD/tree 一致。日志内含 `gofmt`、`go vet`、`go test`、darwin 构建、`verify-toc`、嵌套模块测试；我独立复跑了 root/nested 测试与 staticcheck，均通过。

### 3.2 bench 报告 / judgement / summary：不通过

当前 tree 的 bench 证据 `evidence-bench-v18-final-run1.md` 没有 `pocCommit`/`pocTree`：

```bash
grep -n "pocCommit\|pocTree" evidence-bench-v18-final-run1.md
# 无输出（MISSING）
```

代码也没有输出这两个字段：

- `poc/workspacevfs/bench/report.go:58-73` 的 `Meta` 只有 `startedAt/scale/repeats/workload/build/snapshotID/traces/environment/commands/notes/l1Bytes`，没有 commit/tree。

现有带字段的产物不是当前 tree：

- `wsvfs-profile-20261218/judgement.json:2-4`：`pocCommit: "2350c619"`、`pocTree: "e01bf0d1..."`。
- `wsvfs-profile-20261218/summary-agent.csv:1`：表头有 `pocCommit,pocTree`，值同样是 `2350c619` / `e01bf0d1...`。
- 当前 tree 没有对应的 `judgement.json`/`summary-agent.csv`；`evidence-bench-v18-*` 只有 markdown，且无元数据。

复现命令：

```bash
cd /trae/shared/agv2_c8682b99c0e34eb84cad34afa36d375d34ea13ea/vfs-poc-20261217
grep -n "pocCommit\|pocTree" evidence-bench-v18-final-run1.md || echo MISSING
cd /tmp/review/v18
sed -n '58,73p' poc/workspacevfs/bench/report.go
grep -n "pocCommit\|pocTree" /trae/shared/agv2_6977cf4df093733066a5cdf75a84b33231042387/wsvfs-profile-20261218/judgement.json
head -1 /trae/shared/agv2_6977cf4df093733066a5cdf75a84b33231042387/wsvfs-profile-20261218/summary-agent.csv
```

结论：门禁日志这一半通过；bench 这一半不通过。需要在 bench `Meta`（或 CLI 包装）写入 `pocCommit`/`pocTree`，并在当前 tree 上重跑，生成带字段的 report/judgement/summary。

## 4. 非阻塞修复：通过

逐项核对当前 tree：

| 项 | 状态 | 证据 |
| --- | --- | --- |
| 删除 `Adapter.Root` / `nfs.Server.Wait` | 通过 | `grep -n "func (a \*Adapter) Root\|func (s \*Server) Wait\|done chan"` 无命中；`deadcode -test ./...`（嵌套模块）无输出 |
| `Node.Link` 走 ops，只读 EROFS | 通过 | `fuseadapter/node.go:281` 调用 `n.operations().link(...)`；`ops/ops.go:152-156` 调 `semantics.Link`；`ops/ops.go:273-280` 只读返回 `ErrReadOnly`。`TestChmodReadOnlyAtOpsLayer` 断言 `o.link` 只读为 `EROFS`，通过 |
| `fchmod` 按 inode | 通过 | `fuseadapter/file.go:175` 改调 `f.handle.Chmod`；`vfs/handle.go:365-377` 作用在 `h.node`；`TestHandleChmodFollowsRename` 通过（rename 后 mode 落在新路径） |
| `Unlink`/`Rmdir` 类型检查 | 通过 | `node.go:180,185` 分别调 `ops.unlink`/`ops.rmdir`；`ops/ops.go:315-355` 用 `requireKind`（Lstat）区分；`TestUnlinkAndRmdirCheckTheKind` 断言 `unlink(dir)=EISDIR`、`rmdir(file)=ENOTDIR`，通过 |
| `ClassInvalidName` FUSE/NFS 一致 | 通过 | FUSE `ops/errors.go:128-129` → `EINVAL`；NFS `nfs/status.go:69-73` → `NFSStatusInval`。注释解释 “not necessarily too long” |
| 静态检查/测试 | 通过 | `staticcheck ./poc/... ./cmd/sandbox-workspace-vfs/` 与 nested 模块均 0 findings；`go test ./poc/... ./cmd/sandbox-workspace-vfs/` 全部 ok；nested `go test ./...` 全部 ok |

复现命令：

```bash
cd /tmp/review/v18
grep -n "func (a \*Adapter) Root\|func (s \*Server) Wait" poc/workspacevfs/fuseadapter/adapter.go poc/workspacevfs/fuseadapter/nfs/server.go || echo NONE
grep -n "func (n \*Node) Link\|func (n \*Node) Unlink\|func (n \*Node) Rmdir" poc/workspacevfs/fuseadapter/node.go
grep -n "func (h \*Handle) Chmod" -A14 poc/workspacevfs/vfs/handle.go
go test ./poc/workspacevfs/vfs -run TestHandleChmodFollowsRename -count=1
(cd poc/workspacevfs/fuseadapter && go test ./ -run 'TestSymlinkChmodAndHardLink|TestChmodReadOnlyAtOpsLayer|TestUnlinkAndRmdirCheckTheKind' -count=1 && go test ./nfs -count=1)
(cd poc/workspacevfs/fuseadapter && $(go env GOPATH)/bin/deadcode -test ./...)
```

## 5. 合并结论

**不可合并。** 第 1、4 项通过；第 2、3 项未通过。两个阻塞项的修复都只需改文档/元数据，不动功能代码：

1. **文档**：删除或改写 `docs/poc-workspace-vfs.md:927`、`:1000`；把 `poc/workspacevfs/README.md:140` 改为 root + 两层（与 `coldMaxDepth=2` 一致）。
2. **bench 元数据**：在 `poc/workspacevfs/bench/report.go` 的 `Meta` 中写入 `pocCommit`/`pocTree`（或由 CLI 包装生成），并在 `61bca5c0`/`55dfff1d` 上重跑，产出带字段的 report/judgement/summary；若继续沿用 `e01bf0d1` 的 profile 产物，必须显式标注“非当前 tree”，不能作为当前 tree 的验收证据。

另建议：在 `55dfff1d` 上重跑一次 toolcheck，使 verdict 的 `pocCommit/tree` 与当前交付一致；当前 `e01bf0d1` 的 16/18 判定式虽然自洽，但不是当前 tree 的直接证据。
