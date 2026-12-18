# Workspace VFS v3 auto 评审

日期：2026-12-18
对象：`245b2077`，tree `cf4f8b9983a3224aa67108b64a039d82689f8083`（v23 `5bce5ba2` 之上新增 `e79e857c`、`245b2077`）。
方式：只读评审 + 定向测试/复算；未改交付代码、未推送。

## 结论

**不可合并（阻塞）。** 短路、密度门槛、`variantPolicy` 的代码逻辑基本正确，定向测试通过；但 v3 的**证据链和结论表述**有 3 个必须先修正的阻塞项：

1. v24 三档原始数据来自 `e79e857c...-dirty`，`pocTree` 为空，不是 `cf4f8b99`；报告却把它当作最终 tree 的证据。
2. 「五档复跑显示 auto 全部退化为 B」与提供的 `wsvfs-tier-client_golang` 报告矛盾：该档 auto 在 T2/T3s1 选择 **A（warm）**，不是 B；v3 又改掉了 tiny→A，因此 v23 的 auto 结论不能直接搬到 `cf4f8b99`。
3. 「A 仅在 (4,64] MiB、读占比 >0.6 或小树时可达」的表述不准确：代价模型同样可以选 A，`auto_test.go:65` 的 48 MiB / 20000 files / ratio 0.5 就是反例。

## 1. shortCircuit 是否漏状态

**结论：未发现功能性漏状态；但有两点需要说明。**

`shortCircuit`（`poc/workspacevfs/bench/auto.go:411-439`）只有三个分支：

- `stats.Bytes > autoRestoreCeiling`（64 MiB）→ B；
- `chooser == nil || !chooser.HasHistory()` → B；
- `stats.Bytes <= autoSmallSnapshot`（4 MiB）→ B；
- 其余返回 `false`，交给 `Choose`。

边界顺序是 ceiling → no-history → tiny。三个分支都只读 `ManifestStats` 和 `chooser.Ratio()/HasHistory()`，不读 trace，不建 plan，不写 state；`runAuto`（`run.go:527-568`）在 `shortCircuit` 为 true 时直接走 `runVFS`，auto/W 的 `variantPolicy` 又把 access 策略设为 `ModeOff`，因此不会加载 access 模型或写状态目录。

状态更新没有漏：

- 短路的决定本身不修改 `AutoChooser`；`runAuto` 在会话结束后统一调用 `chooser.ObserveCache` 和 `chooser.Observe`（`run.go:566-567`），所以下一次会话的 `HasHistory`、ratio、cache share 都会更新。
- 第一次会话短路后 `c.mode` 仍为空；下一次中等 manifest 进入 `Choose` 时会因 `c.mode==""` 走 forced 分支，不会沿用空决定。
- `shortCircuit` 不更新 `c.stats/snapshotID/cacheID`，在设计上是有意的；当前 chooser 按 variant × rep 创建，单个 workload 的 snapshot 不变，因此不会造成错误复用。若将来跨 snapshot 复用 chooser，`Choose` 仍会用 `snapshotID/cacheID` 检测变化，建议补一个「短路后下一次中等会话」的回归测试（当前没有）。

**需要说明的隐藏成本**：`runAuto` 在短路之前仍然执行 `LoadSnapshot`（`run.go:532`），随后 `runVFS` 又执行一次 `LoadSnapshot`（`run.go:576`）。这不是模型/计划/状态目录，但 auto 比 B 多一次 manifest 读取，而且这次读取发生在 `runVFS` 的计时开始之前，所以 `StartMs`、`FirstReadUs`、`SessionMs` 都不包含它。`startMs=0` 只能证明 access 策略启动为零，不能证明 auto 的总启动成本与 B 完全相同。

## 2. AutoRestore 与 W

**AutoRestore：走完整 restore，但没有结束清理。**

- `runAuto` 的 `AutoRestore` 分支调用 `runFull`（`run.go:553-555`）；`runFull` 用 `vfs.Restore` 把快照恢复到 `opts.WorkDir/restore`，再让 trace 对恢复目录执行读写（`run.go:224-301`），`result.Metrics.Mode="full"`，`RestoreBytes>0`。`TestAutoRestorePathRestoresTheSnapshot` 断言了 restore 字节、读操作、`CacheBytes=0`，通过。
- 但 `runFull` 只在**开始**时 `os.RemoveAll(target)`（`run.go:229`），函数结束没有 `defer os.RemoveAll(target)`。每个 A 会话的 `WorkDir` 是独立目录，因此恢复目录会留到进程/外部清理；若 A 被连续选择，磁盘会累积。`IsolationNote="full restore: no cache or spool is read"` 也只对 trace 成立，`runFull` 自己仍打开了 cache 并读取源数据。
- 这是测量卫生问题，不是 VFS 功能错误；建议加 `defer os.RemoveAll(target)` 或把 `restore/` 放到 `t.TempDir()` 级别的生命周期里。

**W：不会进入默认集合，也不影响 A/B 行。**

- `cmd/sandbox-workspace-vfs/bench.go` 的默认 `--variants` 仍是 `A,B,C`；W 只有显式传入才运行。
- `variantPolicy`（`bench.go:163-183`）只把 `VariantAuto`/`VariantPrewarm` 并入原来的 B 分支（`ModeOff`、`PrefetchOff`、`ColdstartOff`、`Retention=false`）；B 原本就在这个分支，A/C/H 的分支未改。
- 每个 variant 有独立 `CacheDir` 和 chooser，W 不会改写 A/B 的缓存或决策。

## 3. 密度门槛

**结论：没有 off-by-one。**

`AllowPrewarm` 用 `float64(stats.Files) >= limit` 拒绝（`auto.go:441-451`），其中 `limit = 101*S(MiB) - 119`。因此允许条件是 `files < limit`，与设计式 `N < 101·S−119` 一致：

- 2.36 MiB：`limit=119.36`，119 通过、120 拒绝；
- 8 MiB：`limit=689.0`，688 通过、689 拒绝；
- 1 MiB：`limit=-18`，任何非负文件数都拒绝。

`TestPrewarmDensityGate` 覆盖了 119/120、1 MiB；8 MiB 的 688/689 需要确认是否有断言（当前测试只看到 2.36 MiB 和 1 MiB，建议补 688/689 的显式断言）。门槛只在 W 路径使用，auto 不经过它。

## 4. variantPolicy 与旧 tree 等价性

**结论：B/A/C/H 的逻辑分支未变。**

`git diff 5bce5ba2..cf4f8b99 -- cmd/sandbox-workspace-vfs/bench.go` 显示唯一的行为改动是把 `VariantAuto`、`VariantPrewarm` 加进 B 的 `ModeOff` 分支；B 原本已是 `ModeOff`，A 仍落到 default（继承 `base` 的 `ModeAuto`，和旧 tree 一样），C/H 分支原样。`runFull` 不读取 `opts.Policy`，所以 A 继承的 `ModeAuto` 不影响 A 的 restore 行为。W 是新 variant，不参与旧 A/B/C/H。

因此：B/A/C/H 可以按逻辑判定等价；不需要为“是否逐字节等价”做完整重跑，但若要严格证明，仍可在同一 workload 上对比 5bce5ba2 与 cf4f8b99 的 A/B/C/H 的 `sessions.csv`。

## 5. 证据：T2、T3、A 可达性

### 5.1 T2 auto 492 vs B 434

**这组数据不足以判定“噪声”或“隐藏成本”。**

- v24 原始值：B 434 / 510 / 391 ms，auto 496 / 417 / 492 ms；区间 [391,510] 与 [417,496] 重叠，中位差 58 ms，样本只有 3 rep。
- 代码上 auto 的 B 路径与 B 共用 `runVFS`，但 `runAuto` 在进入 `runVFS` 前多一次 `LoadSnapshot`（`run.go:532` vs `:576`），这次读取不在 `SessionMs/FirstReadUs/StartMs` 内。所以：
  - 58 ms 不能从现有 3 rep 归因于噪声；
  - 也不能说“auto 没有成本”，因为确实存在一个未被指标覆盖的额外 manifest 读取。
- 报告 `REPORT-v24.md:147` 的 “no measurable cost over B” 应改成 “measured session/first read 没有显著差异；额外的 manifest load 未计入”，或增加 wall time/加载耗时指标和更多 rep。

### 5.2 T3 稳态 162–200

v24 client T3 s2–s5 的 auto 中位为 193/189/162/200 ms，B 为 218/179/204/179 ms；区间重叠，auto 没有稳定的优势或劣势。v23 的 client 稳态 auto 为 192/169/173/167 ms（`REPORT-client_golang.md:13`），与 v24 的范围接近但不相同。结论“auto 约等于 B”可以接受；“162–200 是稳定可复现值”证据不足，需要同一 tree 上多轮重复。

### 5.3 “A 不可达”的表述

**不准确。** `REPORT-v24.md:161` 写：

> A remains reachable only for a manifest in `(4, 64] MiB` with a read share above 0.6 or a small tree after history exists.

代价模型（`auto.go:370-374`）也会选 A；`auto_test.go:65` 的用例就是 48 MiB / 20000 files / ratio 0.5 → `AutoRestore`，测试通过。正确表述应是：

- 在这三个 workload 的实测 session 中 A 未被选中；
- 全局上 A 还可在 `(4,64] MiB` 内由代价模型选中，例如 48 MiB / 20000 files / ratio 0.5。

## 6. 五档结论在 cf4f8b99 上是否仍成立

**部分成立，不能整体照搬。**

`git diff 5bce5ba2..cf4f8b99` 只改：

```text
cmd/sandbox-workspace-vfs/bench.go
poc/workspacevfs/bench/auto.go
poc/workspacevfs/bench/auto_test.go
poc/workspacevfs/bench/report.go
poc/workspacevfs/bench/run.go
```

没有触碰 `vfs`、`access`、`fuseadapter`、`nfs`、DSH。因此：

- **A/B 和 DSH 的底层行为**：五档的 A/B 数字仍可作为 cf4f8b99 的参考（同一 vfs/access/fuseadapter）。
- **auto 结论**：不能整体照搬。提供的五档 `client_golang` 报告（`pocTree=5bce5ba2`）显示 auto 在 T2/T3s1 选择 **A（warm）**，不是 B；`auto-decisions.csv:3-4` 的 mode 是 A。v3 把 tiny 改为 B、A 改为 restore，因此 v23 的 client auto 结果已被 v3 改变。
- **“固定多付 4.6–16% 启动开销”**：这是 v23 的 policy leak，v3 的 `245b2077` 正是修它；它是旧结论，不是 cf4f8b99 的现状。
- 用户前提“五档复跑显示 auto 全部退化为 B”与提供的 client 报告矛盾；如果另有新版五档数据，请给出路径，否则当前证据只能支持“agent-sandbox/cilium/synth-64/synth-512 四档 auto=B”，不能支持“全部”。

## 阻塞项

### B1. v24 数据不是 cf4f8b99 的干净 tree

- `v24/client_golang/report.md:5`、`v24/agent-sandbox/report.md:5`、`v24/synth-512/report.md:5`：
  `Source: commit e79e857c...-dirty, tree ""`（tree 为空）
- `v24/*/sessions.csv:1` 的 `pocCommit` 为 `e79e857c...-dirty`，`pocTree` 为空。
- `REPORT-v24.md:5` 却写 Head `245b2077`、tree `cf4f8b99`。

复现：

```bash
cd /trae/shared/agv2_c8682b99c0e34eb84cad34afa36d375d34ea13ea/vfs-poc-20261217
for d in v24/client_golang v24/agent-sandbox v24/synth-512; do
  grep -n "Source:" "$d/report.md"
  head -2 "$d/sessions.csv" | tail -1 | cut -d, -f1-2
done
grep -n "Head:\|tree" REPORT-v24.md | head
```

必须先在一个干净 tree 上重跑（或至少记录完整的 tree hash），否则 `startMs=0`、T2 492、T3 162–200 都不能归因于 `cf4f8b99`。

### B2. 五档 client 档与“auto 全部 B”前提矛盾

- `wsvfs-tier-client_golang-20261218/REPORT-client_golang.md:11-13`：auto T2/T3s1 选择 A（warm）。
- `wsvfs-tier-client_golang-20261218/auto-decisions.csv:3-4`：`mode=A`，reason `manifest ... <= 4194304`。
- 该报告的 `pocTree=5bce5ba2`，不是 cf4f8b99。

复现：

```bash
grep -n "warm\|T2\|T3" /trae/shared/agv2_6977cf4df093733066a5cdf75a84b33231042387/wsvfs-tier-client_golang-20261218/REPORT-client_golang.md | head
nl -ba /trae/shared/agv2_6977cf4df093733066a5cdf75a84b33231042387/wsvfs-tier-client_golang-20261218/auto-decisions.csv | sed -n '1,5p'
```

要么在 cf4f8b99 上重跑五档，要么把结论改为“四档 auto=B；client 档 v23 曾选 A，v3 已改为 B，需重跑确认”。

### B3. “A 不可达”表述与代价模型反例

- `REPORT-v24.md:161` 的 “only ... read share above 0.6 or a small tree” 与 `auto.go:370-374` 的代价模型矛盾。
- `auto_test.go:65` 的 `cost model chooses restore`（48 MiB / 20000 files / 0.5）通过。

复现：

```bash
cd /tmp/base
go test ./poc/workspacevfs/bench -run 'TestAutoHardRules' -count=1 -v
grep -n "cost model chooses restore" poc/workspacevfs/bench/auto_test.go
sed -n '360,378p' poc/workspacevfs/bench/auto.go
```

## 非阻塞项

1. `runFull` 没有在结束时清理 `restore/`（`run.go:224-301`，只有 `:229` 的开始清理）；建议加 defer，避免连续 A 会话累积磁盘。
2. `runFull` 的 `IsolationNote="full restore: no cache or spool is read"` 与它实际打开 cache/读取源数据不一致，建议改成“trace 不读 cache/spool”。
3. `shortCircuit` 未填充 `decision.CacheShare/CacheKnown`，CSV 中短路行的 cache 字段会显示 0/false；不影响决策，但影响解释。
4. 缺少“短路 B 后下一次中等 manifest 进入 Choose”的回归测试；当前逻辑看起来安全，但值得锁住。
5. 密度测试只显式覆盖 119/120 与 1 MiB；建议补 8 MiB 的 688/689 断言，虽然代码本身正确。
6. `runAuto` 多一次 `LoadSnapshot` 未被 `SessionMs/StartMs` 覆盖；建议增加 wall 或 manifest-load 计时，否则“无成本”无法被证据支持。
7. bundle 是 `92f7e358..245b2077` 的增量 bundle，`git clone` 需要先有基线 `92f7e358`；本次评审不得不从 GitHub 取基线。交付说明应写清 prerequisite，或生成自包含 bundle。

## 结论汇总

- 代码逻辑：shortCircuit/密度/`variantPolicy` 基本正确，定向测试通过。
- 证据：v24 数据 dirty（B1），五档 client 前提矛盾（B2），A 可达性表述错误（B3）。
- **不可合并，直到 B1–B3 修正并补一次干净 tree 的 v24/五档复跑。**
