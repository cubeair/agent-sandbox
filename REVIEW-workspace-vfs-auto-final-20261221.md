# Workspace VFS auto-only 五档终审

日期：2026-12-21
对象：`2f22bd75`，tree `0b54861fb67c46a7fdc7617a4789f8aa9dfe4c75`（v23 `5bce5ba2` 之上新增 `e79e857c`、`245b2077`、`2f22bd75`）。
方式：只读复核 + 数据复算 + 最终 tree 测试；未改代码、未推送。

## 结论

**可合并。** 上轮 3 个阻塞项已清除；五档 auto-only 的 provenance、21 条 auto 行、mode=B、无 warm/restore、S>64 的 reason 均成立。另有一组**非阻塞**的表述/证据精度问题，主要是「auto 没有跑模型」和「没有额外元数据」不能说得过满。

## 1. 五档 provenance 与行数

**通过。**

五档报告/CSV 均带 `2f22bd75...` / `0b54861f...`，没有 `-dirty`：

- `wsvfs-auto-client-20261221/`：21 行 `auto-sessions.csv`，全部 `variant=auto`，`pocCommit/pocTree` 均为最终值。
- `wsvfs-auto-agent-sandbox-20261221/`：`sessions-auto-only.csv` 21 行；报告明确原始 sessions 含 B 行（14 行/rep），导出时只保留 auto。
- `wsvfs-auto-synth-64m-20261221/`：21 行；`provenance.json` 的 `cleanTreeAtBuild=true`。
- `wsvfs-auto-cilium-20261221/`：`aggregate/auto-sessions.csv` 21 行；`provenance.txt` 的 `CLEAN=0`。
- `wsvfs-auto-synth-512m-20261221/`：`sessions-synth-512m-auto.csv` 21 行；报告明确 `--variants B --auto` 运行后只导出 auto，B/auto 各有独立 `CacheDir`。

源树与尺寸谱一致（按升序）：

| 档 | 源/快照规模 |
| --- | --- |
| client_golang | 219 files / 2,922,712 B |
| agent-sandbox | 2,110 files / 594 dirs / 20,724,593 B，snapshot 4,705 objects |
| synth-64m | 7,998 files / 67,388,048 B |
| cilium | 21,456 files / 4,706 dirs / 212,684,737 B |
| synth-512m | 49,998 files / 539,403,307 B（snapshot 556,525,389 B） |

注意：agent/cilium/synth-512 的原始进程确实同时跑了 B 臂，只是导出时过滤为 auto；**导出的 21 行只有 auto**。如果“auto-only”要求进程级只跑 auto，则这三档不满足；如果是“证据只含 auto 行”，则满足。

复现：

```bash
for d in /trae/shared/agv2_6977cf4df093733066a5cdf75a84b33231042387/wsvfs-auto-*-20261221; do
  echo "## $d"
  grep -rhoE "2f22bd75[0-9a-f]*|0b54861f[0-9a-f]*|dirty" "$d" | sort -u | head
done
```

## 2. auto ≡ B 的数据支撑

**决策层面成立；但“没有跑模型/没有额外元数据”不能说得绝对。**

五档合计 105 条 auto 行（5 × 21）：

- 全部 `mode=B`、`target=B`；
- `warmAttempted=false`；
- `restoreMs=0`（agent/client/synth-512 有该列；cilium/synth-64 的导出没有该列，但报告明确无 restore）；
- `startMs=0`；
- `modelSessions=0`（agent/client/synth-512 有该列；其余档报告明确无 access model）。

**但有两处需要说清楚：**

1. **agent-sandbox 实际进入了 `Choose`。** 它的大小是 19.92 MiB，处于 `(4,64]` 灰区；T1 无历史走 `shortCircuit`，T2/T3 的 18 个会话有历史，进入 `AutoChooser.Choose`，由 `ruleTarget` 的 `ratio <= 0.35` 选 B。这里的“模型”是 bench 的内存 chooser，不是 access 的 model；`startMs=0` 只测 `access.Start`，`modelSessions` 只数 access model，所以不能据此说“完全没有模型调用”。`REPORT-auto-agent-sandbox.md:12,95` 已经注明 chooser 开销不计入 `startMs`。
2. **所有档都多一次 manifest `LoadSnapshot`。** `runAuto` 在 `shortCircuit` 之前 `LoadSnapshot`（`run.go:532`），随后 `runVFS` 再 `LoadSnapshot`（`:576`）；这次读取不在 `SessionMs/FirstReadUs/StartMs` 里，也不在 `dirLoads` 里。synth-64 报告说“没有额外元数据开销”只对 VFS `dirLoads` 成立，对 manifest 读取不成立。

如果结论写成“auto 的决策结果等于 B、无 warm/restore、无 access model/plan/state”，成立；写成“auto 完全没有模型调用/完全零额外元数据”，不成立。

## 3. 短路/密度/tiny 与 reason 一致性

**通过。**

- client：T1 3 条 `no session history`，T2/T3 18 条 `manifest 2922712 bytes <= 4194304`；与 tiny 短路一致。
- agent：T1 3 条 `no history`；T2/T3 18 条 `read ratio ... <= 0.35`，来自 `Choose`，不是短路；与灰区规则一致。
- cilium：21 条 `manifest 212684737 bytes > 67108864: never restore`。
- synth-64m：21 条 `manifest 67388048 bytes > 67108864: never restore`。
- synth-512m：21 条 `manifest 539403307 bytes > 67108864: never restore`。

`S>64 MiB` 三档的 reason 全部是 manifest 超限，逐条一致，没有混入 tiny/ratio/no-history。

密度门槛（`N < 101·S−119`）只用于 W，不在这五档 auto 路径上触发；代码 `files >= limit` 拒绝，119/120 与 1 MiB 的测试通过。synth-64 报告里的“大档不 warm”是 auto 的 ceiling，不是密度门槛。

## 4. 上轮 3 个阻塞项

**均已清除。**

1. **provenance**：`v24/client_golang`、`v24/agent-sandbox`、`v24/synth-512` 的 `report.md:5` 与 `sessions.csv` 现在都是
   `2f22bd75...` / `0b54861f...`，没有 `-dirty`；五档 auto-only 也都干净。`REPORT-v24.md:310` 的 artifact 说明与文件一致。
2. **跨 tree 结论**：`REPORT-v24.md:274` 明确不再复述 v23 决策，并指出 v23 client 的 T2/T3 opener 曾选 A、v3 已改为 tiny→B；五档矩阵是 `2f22bd75` 的替代结果。`REPORT-v24.md` 的 §6 也把跨版本差异写成“两次实测的差，不是受控因果”。
3. **A 不可达措辞**：`REPORT-v24.md:226,233` 已改为“A 在本次 21 个会话中未被选中，不等于 A 不可达；代价模型仍可选 A”，并给出 48 MiB/20000 files/ratio 0.5 的反例。措辞已准确。

## 5. 跨版本差值与 synth-512 −23.9%

**表述可接受，且没有把 −23.9% 说成单一因果。**

- `REPORT-v24.md` §6 开头明确：同参数、3 reps，但不同日期/沙箱，不是同轮 A/B，也没有清 page cache；表是“两次实测的差”。
- synth-512 的 −23.9% 被放在“实测差”表里；文字说“差异形状与两个改动一致”（policy 不再泄漏 + 提前短路），并未声称 −23.9% 全部由某一个改动造成。
- 可证事实被分开写：`startMs 21–49 → 0` 对应 auto 不再继承自适应策略；`T3 dirLoads 896.5 → 580.5` 对应提前短路；其余 T1/T2 差值明确写“not attributed to this change”。
- `REPORT-auto-synth-512m.md:108-109` 也写了“跨版本、不同日期、各自 3 reps、未做同轮 A/B、未清 page cache，是两次实测的差，不是受控因果”。

因此，“synth-512 −23.9% 只归因于 auto 不再继承自适应策略”这个说法本身不准确；交付报告没有这样写，反而把它限定为实测差，并把可证的 `startMs` 与 `dirLoads` 分开。**这一点通过。**

## 非阻塞项

1. **agent 的 `Choose`**：18 个 T2/T3 会话确实调用内存 chooser；`startMs=0`/`modelSessions=0` 不能覆盖这部分开销。建议在结论中写“无 access model/plan/state”，不要写“完全没有模型调用”。
2. **额外 manifest 读取**：所有 auto 会话都有 `runAuto` + `runVFS` 两次 `LoadSnapshot`；synth-64 报告的“没有额外元数据开销”建议限定为“VFS `dirLoads` 与 B 相同”。若要证明总成本，需加 wall/load 计时。
3. **fd=8 的证据只覆盖两档**：cilium 的 `maxfd=8`、synth-512 的 `fd=8` 有日志；client/agent/synth-64 未见 fd 采样记录。若“五档最大 fd 8”是正式结论，建议补 `/proc/self/fd` 采样或明确“未测”。
4. **agent/cilium/synth-512 原始进程跑了 B 臂**：导出 21 行只有 auto，B/auto 的 `CacheDir` 独立，不污染；但“auto-only 运行”在进程层面不成立，建议措辞为“auto-only 导出”。
5. **密度门槛未在五档 auto 中触发**：这是 W 的规则；119/120 与 1 MiB 有测试，8 MiB 的 688/689 建议补显式断言。
6. **`runFull` 仍无结束清理**：`run.go:229` 只在开始时 `RemoveAll(target)`；本次五档都是 B，没有触发 A restore，故不影响本轮数据，但后续 M2/A 测试会留下 restore 目录。
7. **bundle 仍是增量包**：`92f7e358..2f22bd75`，干净 clone 需要先有基线；`REPORT-v24.md:310` 已注明 prerequisite，属于已披露限制。

## 最终结论

**可合并。** 五档 auto-only 的 provenance、21 条 auto 行、mode=B、无 warm/restore、S>64 reason、上轮 3 个阻塞项均已核实；跨版本差值也按“实测差、非因果”处理。唯一需要合并前顺手改的是非阻塞的措辞精度：不要把 agent 的 chooser 调用和额外的 manifest 读取写成“完全不存在”。
