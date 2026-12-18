# Workspace VFS 最终确认（v21，tree `e66b2f2f`）

日期：2026-12-18
对象：`07deee8b`，tree `e66b2f2ffcafeea3c6a7487a0ec05e61f78e302d`（父提交 `788b8427`，补丁 `0001`–`0027`）。
方式：只读复核 + 独立复算；未改交付代码。

## 结论

**可合并。** 三项检查均通过；另有 2 处非阻塞文字问题，建议合并前顺手修正，不影响代码与证据：

1. `REPORT-v21.md:49` 仍写 “toolcheck ... 实测于 `e01bf0d1`；最终 tree 的复跑在性能侧进行中”，但实际五件套已是 `788b8427`/`2fef19c7`。
2. bench 报告的数字偏差说明只写在 `REPORT-v21.md:35-38`，`evidence-bench-v20-report.md` 本身没有这句；如果该文件会单独流转，建议补一行“单次 3 rep、不覆盖 v18、不判回退”。

## 1. bench 元数据：通过

`evidence-bench-v20-*` 确实是当前 tree 的重跑，不是 v19/profile 复用：

- `evidence-bench-v20-report.md:5`：
  `Source: commit `07deee8b`, tree `e66b2f2ffcafeea3c6a7487a0ec05e61f78e302d`.`
- `evidence-bench-v20-judgement.json:2-3`：
  `"pocCommit": "07deee8b"` / `"pocTree": "e66b2f2ffcafeea3c6a7487a0ec05e61f78e302d"`
- `evidence-bench-v20-sessions.csv:1` 表头前两列为
  `pocCommit,pocTree`；21 行数据逐行重复同一对值（已用 `csv.DictReader` 校验，集合只有 `07deee8b` / `e66b2f2f...`）。
- `evidence-bench-v20-summary.txt:47` 有同样的 Source 行；`:92` 的命令行显式带
  `--poc-commit=07deee8b --poc-tree=e66b2f2ffcafeea3c6a7487a0ec05e61f78e302d`。

重跑属性：

- 运行开始 `2026-12-18T05:18:09Z`（13:18 +08），提交时间 13:17:50，顺序正确。
- 新快照 `7bf6eac8e057...`，与 v19 的 `2a02159a02ce...` 不同；数值也不同（例如 C s4 session 266 ms vs v19 304 ms）。
- 产物 mtime 13:18:29，命令行与 `--poc-*` 参数均在 `summary.txt` 中，可排除旧证据复制。

说明：`report.md` 的 Source 行位于第 5 行（标题、Started 之后），不是字面第 1 行；内容齐全。如果验收脚本要求字面首行，需要把 Source 移到第 1 行，但这不影响可追溯性。

复现：

```bash
cd /trae/shared/agv2_c8682b99c0e34eb84cad34afa36d375d34ea13ea/vfs-poc-20261217
head -6 evidence-bench-v20-report.md
sed -n '1,4p' evidence-bench-v20-judgement.json
head -2 evidence-bench-v20-sessions.csv
grep -n "Source:\|--poc-commit\|--poc-tree" evidence-bench-v20-summary.txt
python3 - <<'PY'
import csv
rows=list(csv.DictReader(open('evidence-bench-v20-sessions.csv')))
print(len(rows), set((r['pocCommit'],r['pocTree']) for r in rows))
PY
```

## 2. toolcheck 的 tree 差异：通过，不需要重跑

`git diff 788b8427..07deee8b` 只改了两个文件：

```text
M poc/workspacevfs/bench/bench_test.go
M poc/workspacevfs/bench/report.go
```

没有触碰 `vfs`、`access`、`fuseadapter`、`nfs`、`cmd/sandbox-workspace-vfs` 等被测代码。改动内容是：

- `sessions.csv` 增加 `pocCommit,pocTree` 两列并逐行写出；
- `TestSessionsCSVCarriesSource` 回归测试。

因此，toolcheck 在 `788b8427`/`2fef19c7` 上的五件套可以代表 `07deee8b`/`e66b2f2f`：toolcheck 走的是 `fuseadapter` + `vfs` + NFS 断言，不经过 `bench/report.go` 的 CSV 渲染。无需让性能侧重跑。

toolcheck 证据本身也确认：

- `verdict.json:189-190`：`pocCommit: 788b8427`、`pocTree: 2fef19c78052...`；`:200` `runID: toolcheck-2fef19c7`。
- 五件套 mtime 13:13:46–13:13:50，同一次 phase1；`mount.txt` 的 truncate 为 `8`、exit 0，`verdict` 中 truncate `equal=true`；hardlink/mmap 为仅有的两项 false。

复现：

```bash
cd /tmp/review/v21
git diff --name-status 788b8427..07deee8b
git diff --stat 788b8427..07deee8b
grep -n '"pocCommit"\|"pocTree"\|"runID"' \
  /trae/shared/agv2_6977cf4df093733066a5cdf75a84b33231042387/wsvfs-profile-20261218/toolcheck/client_golang/verdict.json
```

## 3. 数字偏差表述：可接受

`REPORT-v21.md:35-38` 已明确写：

- C Start 21.5 ms，比 v18 三轮中位 18.0 ms 慢 3.5 ms（约 +19%）；
- 这是单次 3 rep，宿主机负载不可控，不能据此判定回退；
- v18 的三轮中位仍是基准，两类数字不互相覆盖。

这段表述与实测一致，口径正确：没有把单次波动写成回退，也没有拿 v20 单次数字覆盖 v18 的基准结论。可接受。

唯一建议：如果 `evidence-bench-v20-report.md` 会脱离 `REPORT-v21.md` 单独流转，把同样的“单次、不覆盖 v18、不判回退”加进该文件，避免读者只看报告时误读。

## 4. 合并结论

**可合并。** 第 1–3 项均通过；两处非阻塞文字修正建议在合并前完成：

- `REPORT-v21.md:49`：把 “实测于 `e01bf0d1`；最终 tree 复跑进行中” 改为 “实测于 `788b8427`/`2fef19c7`，16/18”。
- `evidence-bench-v20-report.md`：补一句数字偏差口径（可选，若该文件单独流转）。

没有需要性能侧补跑的阻塞项。
