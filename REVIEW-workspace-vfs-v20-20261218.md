# Workspace VFS 最终确认（v20，tree `2fef19c7`）

日期：2026-12-18
对象：`788b8427`，tree `2fef19c78052ef8d8642cd06767a4d0b74099d64`（补丁 `0001`–`0026`，基线 `92f7e358`）。
方式：只读复核 + 独立复算；未改交付代码。

## 结论

**不可合并。** 第 1、3 项通过；第 2 项部分通过、但“最终 tree 上的带字段重跑产物”缺失，构成唯一阻塞项。

| 项 | 结论 |
| --- | --- |
| 1. 文档 | 通过 |
| 2. bench 元数据 | 不通过（代码与 v19 产物有字段，但当前 tree 无重跑产物；summary 无字段） |
| 3. toolcheck | 通过 |
| 4. 合并结论 | 不可合并，阻塞项见第 2 项 |

## 1. 文档：通过

逐行 grep 当前 tree，禁用表述均已消失：

```bash
cd /tmp/review/v20
grep -n "does not mount anything\|bazil.org/fuse\|Eager metadata\|none exists in this PoC\|No FUSE" docs/poc-workspace-vfs.md poc/workspacevfs/README.md
```

输出为空（`NONE`）。

冷启动层级已与代码一致：

- `poc/workspacevfs/README.md:140`：
  `two levels of subdirectories (`coldMaxDepth = 2`) from metadata with nine`
- `poc/workspacevfs/access/coldstart.go:49`：`coldMaxDepth = 2`
- `poc/workspacevfs/access/coldstart.go:474-475` 注释仍为 “two levels, not one”。

复现：

```bash
grep -n "one level\|two levels\|coldMaxDepth" poc/workspacevfs/README.md poc/workspacevfs/access/coldstart.go
```

## 2. bench 元数据：不通过

### 2.1 代码部分：通过

当前 tree 的 `Meta` 已包含字段：

- `poc/workspacevfs/bench/report.go:70-73`：`PocCommit string` / `PocTree string`
- `cmd/sandbox-workspace-vfs/bench.go:50-51`：`--poc-commit`（默认 build info）、`--poc-tree`
- `poc/workspacevfs/bench/report.go:251-252`：`report.md` 输出 `Source: commit ..., tree ...`
- `cmd/sandbox-workspace-vfs/bench.go:415-419`：`judgement.json` 顶层写入 `pocCommit`/`pocTree`

### 2.2 最终 tree 的重跑产物：缺失（阻塞）

当前交付目录只有 v19 的 bench 产物，来源是父提交 `09e3c004`，不是当前 `788b8427`：

- `evidence-bench-v19-report.md:5`：
  `Source: commit `09e3c004...`, tree `e41c4387...``
- `evidence-bench-v19-judgement.json:2-3`：
  `"pocCommit": "09e3c004..."` / `"pocTree": "e41c4387..."`
- 没有任何 `evidence-bench-v20-*` 文件：

```bash
cd /trae/shared/agv2_c8682b99c0e34eb84cad34afa36d375d34ea13ea/vfs-poc-20261217
ls evidence-bench-v20-* 2>/dev/null || echo MISSING
```

输出 `MISSING`。`REPORT-v20.md:4-6` 明确当前提交是 `788b8427` / `2fef19c7`，但 `REPORT-v20.md` 的“门禁”只列了测试，没有 bench 重跑；`PUSH-STATUS.md` 的交付物也只列 `evidence-bench-v19-*`。

### 2.3 summary 字段不完整

- v19 的 `evidence-bench-v19-sessions.csv:1` 表头只有
  `variant,workload,trace,session,rep,...`，没有 `pocCommit`/`pocTree`；
  它不能作为“summary 带字段”的证据。
- 带字段的 `wsvfs-profile-20261218/summary-agent.csv:1` 和
  `wsvfs-profile-20261218/judgement.json:3-4` 仍是
  `2350c619` / `e01bf0d1...`，不是当前 tree。

复现：

```bash
cd /trae/shared/agv2_c8682b99c0e34eb84cad34afa36d375d34ea13ea/vfs-poc-20261217
grep -n "Source: commit" evidence-bench-v19-report.md
head -3 evidence-bench-v19-judgement.json
head -1 evidence-bench-v19-sessions.csv
ls evidence-bench-v20-* 2>/dev/null || echo MISSING
grep -n '"pocCommit"\|"pocTree"' /trae/shared/agv2_6977cf4df093733066a5cdf75a84b33231042387/wsvfs-profile-20261218/judgement.json
```

## 3. toolcheck：通过

新五件套来自同一次 phase1：

- `baseline.txt` 13:13:46.315
- `mount.txt` 13:13:49.895
- `phase2-verify.txt` 13:13:50.027
- `phase3-readonly.txt` 13:13:50.139
- `verdict.json` 13:13:50.967

`verdict.json` 顶层元数据：

- `pocCommit: 788b8427`
- `pocTree: 2fef19c78052ef8d8642cd06767a4d0b74099d64`
- `runID: toolcheck-2fef19c7`
- `snapshotID` / `snapshotAfterWrite` 为同一次运行生成，phase2/3 使用该快照重挂载。

按 `mountexec.go:770` 判定式逐块重算：

- **16 / 18 equal**；
- `truncate`：两侧均 `8`、exit 0，`equal=true`，是自然通过；
- `hardlink`：exit 0/1，`ln: ... 不支持的操作`，`equal=false`；
- `mmap`：`mmap=OK:x` vs `mmap=ERRNO:19:ENODEV`，`equal=false`；
- `xattr`：两侧同样 `ENOTSUP` traceback，exit 1/1，`equal=true`；
- 所有块的 `baselineHash`/`mountHash` 与 `len(body):body`（按 UTF-8 字节）一致，无 stale 哈希。

复现：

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
ok=0; bad=[]
for x in v['blocks']:
    n=x['name']; be,bb=b[n]; me,mb=m[n]
    eq=(be==me and bb==mb); ok+=eq
    hb=f'{len(bb.encode())}:{bb}'; hm=f'{len(mb.encode())}:{mb}'
    if x['equal']!=eq or x['baselineHash']!=hb or x['mountHash']!=hm:
        bad.append(n)
print(ok,'/',len(v['blocks']),'bad',bad)
print(v['pocCommit'],v['pocTree'])
PY
```

## 4. 合并结论

**不可合并。** 第 1 项（文档）和第 3 项（toolcheck）通过；第 2 项仍缺“当前 `788b8427` / `2fef19c7` 上的 bench 重跑产物”。

唯一阻塞项：

- 在当前 tree 上重跑 bench（W1，显式传 `--poc-commit=788b8427... --poc-tree=2fef19c7...`），产出带 `pocCommit`/`pocTree` 的 `report.md`、`judgement.json`，并让 summary（`sessions.csv` 或等价汇总）也带字段；不能继续用 `09e3c004` 的 v19 产物代替，也不能用 `e01bf0d1` 的 profile 产物代替。

修复后，第 1–3 项即可全部通过，结论可改为“可合并”。
