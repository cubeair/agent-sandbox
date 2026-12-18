# Workspace VFS 尺寸谱与基线报告（A/B，`07deee8b`）

生成时间：2026-12-18（Asia/Shanghai）。本报告只覆盖**尺寸谱、生成脚本、基线**；`--auto` 尚未实现，因此没有 C/H 数据。

## 0. 结论摘要

- 五档尺寸谱已就绪，覆盖 **2.36 MiB / 19.92 MiB / 64.27 MiB / 202.83 MiB / 514.42 MiB**，文件数 **207 / 2110 / 7998 / 21456 / 49998**，目录数 **52 / 594 / 2493 / 4706 / 12555**。
- 合成档是**可编译、可测试的真实 Go 模块**（标准库、每包 6 个源文件 + 1 个测试、目录深度 4–6、真实 git 仓库），`rg`、`git status`、`go build`、`go test` 均可运行。
- 基线（`runId=sizes-07deee8b`，A 全量恢复 / B 纯按需，3 次重复）显示：**B 只在访问字节占比低时赢**。cilium（取数 36.7 MiB / 18%）会话中位 **21.5 s vs A 44.3 s（-51%）**，首读 **6.7 s vs 31.9 s（-79%）**；其余四档 B 持平或更慢（+3% 到 +39%）。
- 原因是本任务的 explore/search 阶段包含**全树 `find` 与 `rg`**：合成 512 MiB 档 B 取数 530.7 MiB（≈100%），search 阶段 97.3 s，而 A 只需一次性恢复 76.2 s。
- 两个稳定的本机成本常数：**快照构建/全量恢复 ≈ 7 MB/s**；**每个目录首次加载 ≈ 0.73–1.0 ms**（B 的 12555 个目录 ≈ 9.2 s）。这是后续 `--auto` 最该优化的两个点。
- DSH 真模型 5 档全部完成（`deepseek-flash`，exit 0，测试均通过），token 7.3k–14.8k input / 0.44k–2.0k output；mock 固定脚本 6 次工具调用，5 档全部 exit 0。

## 1. 环境与 provenance

| 项 | 值 |
|---|---|
| 主机 | Linux 6.18.5，5 vCPU，9 GiB 内存，1.4 TiB 可用磁盘（`/workspace`） |
| Go | go1.27.4 linux/amd64；`GOMODCACHE=/workspace/go-mod`，`GOCACHE=/workspace/go-build` |
| PoC 源码 | `pocCommit=07deee8baec0494d7ea4bc340adb94e2d04a1376`，`pocTree=e66b2f2ffcafeea3c6a7487a0ec05e61f78e302d`（bundle `vfs-poc-20261217`，分支 `base-07deee8b`） |
| 基准 harness | 交付仓 `poc/workspacevfs-rwbench`（团队仓 `c09af9a` 的工作副本），构建产物 `/workspace/rwbench` |
| harness 改动 | `repos.go` 增加 `WSVFS_EXTRA_REPOS`（JSON 数组）以挂入合成档；**测量路径未改** |
| DSH | npm `@deepseek-ai/dsh@0.3.0-rc.3`（`lib/bin.js`），Node **v26.15.1**（包要求 `^24.22.3 || >=26.13.1`） |
| 模型 | `provider=deepseek-official`，`model=deepseek-flash`，endpoint `https://api.deepseek.com/anthropic` |
| FUSE | 本沙箱初始没有 `/dev/fuse`；用 `sudo mknod /dev/fuse c 10 229 && sudo chmod 666 /dev/fuse` 创建后 B 臂可用 |

> 说明：DSH 仓库 `deepseek-harness` 的 `0.3.0-rc.4` 只存在于 git，npm registry 当前最高为 `0.3.0-rc.3`，本轮实际执行的是 rc.3。仓库文档/事件格式核对仍以 `9e7a0955`（rc.4）为准。

## 2. 尺寸谱

清单文件：[size-spectrum.csv](computer:///workspace/agent-sandbox-gu48wxr8/poc/workspacevfs-rwbench/results-sizes/size-spectrum.csv)。

| 档位 | 类型 | MiB | 文件数 | 目录数 | 深度 | commit | tree |
|---|---|---|---|---|---|---|---|
| client_golang | 真实 | 2.36 | 207 | 52 | n/a | `8179a560` | `c9a2ca65` |
| agent-sandbox | 真实 | 19.92 | 2110 | 594 | n/a | `92f7e358` | `d9957451` |
| synth-64m | 合成 | 64.27 | 7998 | 2493 | 4–6 | `45e52018` | `20f6330b` |
| cilium | 真实 | 202.83 | 21456 | 4706 | n/a | `274205f0` | `c199e93f` |
| synth-512m | 合成 | 514.42 | 49998 | 12555 | 4–6 | `574e9061` | `ca3760e9` |

- 真实仓库：client_golang `v1.23.2`、agent-sandbox `main@92f7e358`、cilium `v1.18.0`（带 vendor）。
- 合成仓库生成命令（脚本：[gen_synth.py](computer:///workspace/agent-sandbox-gu48wxr8/poc/workspacevfs-rwbench/bench-synth/gen_synth.py)）：

```bash
python3 gen_synth.py --out /workspace/synth/synth-64m  --mib 64  --files 8000
python3 gen_synth.py --out /workspace/synth/synth-512m --mib 512 --files 50000
```

- 生成器行为：每个包 6 个 `.go` + 1 个 `_test.go`，只用标准库；每包定义 `SynthHandler`，因此 `rg` 有稳定命中；文件内填充确定性注释以命中目标字节数；`git init` + 固定 author/committer 时间，commit/tree 可复现。
- 生成后立即验证：`go build` 两个包、`go test` 其中一个包均通过；`git status` 干净。
- 实际大小与目标偏差：64.27/64 = **+0.4%**，514.42/512 = **+0.47%**（单个 `NOTES.md` 配平）。
- 清单：[synth-64m.manifest.json](computer:///workspace/agent-sandbox-gu48wxr8/poc/workspacevfs-rwbench/bench-synth/synth-64m.manifest.json)、[synth-512m.manifest.json](computer:///workspace/agent-sandbox-gu48wxr8/poc/workspacevfs-rwbench/bench-synth/synth-512m.manifest.json)、[extra-repos.json](computer:///workspace/agent-sandbox-gu48wxr8/poc/workspacevfs-rwbench/bench-synth/extra-repos.json)。

**这些名字只作尺寸样本标签。** harness 与策略不使用仓库名/文件名做分支；`--auto` 只能看到尺寸、访问轨迹与缓存统计。

## 3. 基线方法

### 3.1 任务

所有档位使用同一套脚本化 agent 会话（每个仓库在 prepare 时生成一次，之后逐字节回放）：

1. `explore`：`find -maxdepth 2` 看目录形状、`head README`、`find . -name '*.go' | wc -l`；
2. `search`：`rg -n -F <symbol>` + `rg -c` 排序；
3. `read`：命中数最高的 8 个文件，各读首命中附近 4 KiB；
4. `edit`：在 `FixDir` 下向 2 个文件追加注释并读回（写时 overlay）；
5. `verify`：`rg` 确认修改可见，再 `go build` + `go test`。

### 3.2 两臂

- **A**：全量恢复快照到会话私有目录，再在本地目录跑同一脚本（`runAgentProc`）。
- **B**：FUSE 挂载快照，按需读取（`runFuseAgent`），无预取、无策略（`policyMode=off`）。
- 每臂每次重复使用**独立的 cache/state/spool 目录**（每次运行前删除）；快照 store 只读共享。
- 重复 3 次；偶数 rep 反转 A/B 顺序以抵消顺序偏差。
- `--cache-bytes 512MiB --memory-bytes 256MiB --concurrency 2`；未使用 `--drop-caches`。

### 3.3 复现命令

```bash
export GOMODCACHE=/workspace/go-mod GOCACHE=/workspace/go-build \
       WSVFS_EXTRA_REPOS=/workspace/synth/extra-repos.json

# 1) 还原 PoC 并构建 harness（harness 副本放在 PoC 的 poc/workspacevfs-rwbench）
git clone --no-checkout <bundle> /workspace/poc
git -C /workspace/poc checkout -B base-07deee8b 07deee8b
cd /workspace/poc/poc/workspacevfs-rwbench && go build -o /workspace/rwbench .

# 2) 准备五档 workspace + 快照 + 会话脚本
/workspace/rwbench agent-prepare --repo-root /workspace/poc \
  --data /workspace/wsvfs-size-data --results <results> \
  --repos agent-sandbox,client_golang,cilium,synth-64m,synth-512m

# 3) 基线 A/B
/workspace/rwbench agent-run --repo-root /workspace/poc \
  --data /workspace/wsvfs-size-data --results <results> \
  --repos client_golang,agent-sandbox,synth-64m,cilium,synth-512m \
  --variants A,B --reps 3 --run-id sizes-07deee8b

# 4) 汇总
/workspace/rwbench agent-report --repo-root /workspace/poc \
  --data /workspace/wsvfs-size-data --results <results> \
  --run-id sizes-07deee8b --summary <results>/summary-agent.csv \
  --out <results>/REPORT-agent-sizes-auto.md
```

- runId：`sizes-07deee8b`（A/B）、`dsh-mock-sizes-07deee8b`、`dsh-real-sizes-07deee8b`。
- 原始数据：[raw-agent.csv](computer:///workspace/agent-sandbox-gu48wxr8/poc/workspacevfs-rwbench/results-sizes/raw-agent.csv)（30 行）、[summary-agent.csv](computer:///workspace/agent-sandbox-gu48wxr8/poc/workspacevfs-rwbench/results-sizes/summary-agent.csv)、[agent-run.log](computer:///workspace/agent-sandbox-gu48wxr8/poc/workspacevfs-rwbench/results-sizes/agent-run.log)。

## 4. 基线结果（中位数 [最小–最大]，3 次）

| 档位 | 臂 | 会话 ms | 首读 ms | 取数 MiB | 落盘峰值 MiB | 目录加载 | 读命中率 |
|---|---|---|---|---|---|---|---|
| client_golang (2.36 MiB) | A | 2560 [2517–2594] | 363 [351–375] | 2.4 | 2.4 | 0 | 0.00 |
| | B | 2492 [2412–2561] | 407 [388–418] | 1.0 | 1.1 | 52 | 0.85 |
| agent-sandbox (19.92 MiB) | A | 4935 [4634–5322] | 3140 [2950–3256] | 19.9 | 19.9 | 0 | 0.00 |
| | B | 5547 [5002–5721] | 3643 [3234–3763] | 19.4 | 19.4 | 594 | 0.33 |
| synth-64m (64.27 MiB) | A | 13030 [12861–13390] | 12202 [12006–12519] | 64.3 | 64.3 | 0 | 0.00 |
| | B | 13518 [13120–14268] | 12620 [12270–13395] | 66.9 | 67.0 | 2493 | 0.04 |
| cilium (202.83 MiB) | A | 44328 [44106–44620] | 31875 [31546–32051] | 202.8 | 202.8 | 0 | 0.00 |
| | B | **21506** [21468–21858] | **6721** [6626–6942] | **36.7** | **36.9** | 4706 | 0.66 |
| synth-512m (514.42 MiB) | A | 77055 [74699–79357] | 76163 [73845–78449] | 514.4 | 514.4 | 0 | 0.00 |
| | B | 107344 [105987–109169] | 106428 [105113–108268] | 530.7 | 512.0 | 12555 | 0.01 |

相对 A 的变化（会话 / 首读）：client_golang **-2.7% / +12%**；agent-sandbox **+12% / +16%**；synth-64m **+3.7% / +3.4%**；cilium **-51% / -79%**；synth-512m **+39% / +40%**。

> 基线 A/B 是脚本回放，**没有调用模型，token 为 0**；表中的“工具调用数”就是脚本动作数（client_golang 22，cilium 23，其余 22）。token 与真实工具调用数见第 5 节 DSH。

分阶段中位耗时（ms，explore / search / read / edit / verify）：

| 档位 | A | B |
|---|---|---|
| client_golang | 64 / 61 / 3 / 0 / 2193 | 113 / 284 / 2 / 2 / 2070 |
| agent-sandbox | 146 / 165 / 2 / 1 / 1791 | 593 / 3043 / 2 / 2 / 1899 |
| synth-64m | 441 / 426 / 2 / 1 / 851 | 1855 / 10798 / 3 / 2 / 867 |
| cilium | 825 / 171 / 2 / 1 / 12556 | 3523 / 3189 / 2 / 2 / 14741 |
| synth-512m | 2078 / 2332 / 3 / 1 / 887 | 9159 / 97263 / 3 / 2 / 895 |

快照构建（每档一次，后续会话复用）：

| 档位 | 对象数 | 快照字节 MiB | 构建 ms |
|---|---|---|---|
| client_golang | 466 | 2.4 | 285 |
| agent-sandbox | 4705 | 19.8 | 2752 |
| synth-64m | 18489 | 66.9 | 8980 |
| cilium | 45957 | 207.6 | 28553 |
| synth-512m | 112551 | 530.7 | 73393 |

## 5. DSH 任务：mock 与真模型

任务模板（每档只替换符号、根目录、包名）：

> Find the Go file that defines the symbol `<SYM>` under `<ROOT>`. Read that file, then build `<BUILD>` and run `go test <TEST>` in the workspace. Report whether the tests passed, and do not modify any files.

- 任务表：[dsh-tasks.json](computer:///workspace/agent-sandbox-gu48wxr8/poc/workspacevfs-rwbench/results-sizes/dsh-tasks.json)。
- mock 固定脚本：6 次 `bash` 工具调用（`pwd/ls` → `rg -l` → 读首命中文件 → `go build` → `go test` → `git status`）+ 最终文本，见 [dsh-mock/](computer:///workspace/agent-sandbox-gu48wxr8/poc/workspacevfs-rwbench/results-sizes/dsh-mock)。
- 每档独立 `DSH_HOME`、独立 mount/cache/spool；都走 B（挂载快照）。

### 5.1 mock（`runId=dsh-mock-sizes-07deee8b`）

| 档位 | 会话 s | 挂载 ms | 取数 MiB | 落盘 MiB | 目录加载 | 工具调用 | exit |
|---|---|---|---|---|---|---|---|
| client_golang | 10.0 | 3.5 | 0.90 | 0.90 | 32 | 6 | 0 |
| agent-sandbox | 16.8 | 3.7 | 0.60 | 0.60 | 53 | 6 | 0 |
| synth-64m | 9.2 | 3.9 | 0.35 | 0.35 | 28 | 6 | 0 |
| cilium | 13.0 | 3.9 | 11.56 | 11.56 | 290 | 6 | 0 |
| synth-512m | 7.2 | 7.4 | 0.48 | 0.48 | 27 | 6 | 0 |

mock 的 token 是脚本端点固定值（84 input / 154 output），不具语义，仅证明协议通。所有档 `go test` 均 ok。

### 5.2 真模型（`runId=dsh-real-sizes-07deee8b`，每档 1 次）

| 档位 | 会话 s | 挂载 ms | 取数 MiB | 目录加载 | 工具调用 | input tok | output tok | 结果 |
|---|---|---|---|---|---|---|---|---|
| client_golang | 13.0 | 4.6 | 1.03 | 14 | 4 | 7,299 | 444 | 测试通过 |
| agent-sandbox | 21.0 | 3.4 | 6.40 | 585 | 4 | 10,781 | 436 | 测试通过 |
| synth-64m | 28.0 | 4.3 | 66.94 | 2493 | 6 | 13,703 | 949 | 测试通过 |
| cilium | 44.8 | 3.6 | 31.40 | 816 | 11 | 13,279 | 1,765 | 测试通过 |
| synth-512m | 55.5 | 4.6 | 180.27 | 12555 | 12 | 14,842 | 1,994 | 测试通过 |

观察：

- 真模型在 synth 档主动执行了 `find modules -type f -name '*.go' | wc -l` 或全目录 `grep`，把按需读变成近似全扫（取数 180 MiB），说明**任务措辞会显著改变访问稀疏度**；只按仓库尺寸评估会误判。
- cilium 取数 31.4 MiB（15%），与脚本基线 B 的 36.7 MiB 同量级；说明“大仓库 + 局部包”是 B 的真实优势场景。
- DSH 的会话时长包含模型网络往返（单次 13–55 s），不能与脚本矩阵的会话时间直接相减；跨档比较应看取数、目录加载与挂载开销。

## 6. 分析（实测，不是推断）

1. **本机 IO 上限 ≈ 7 MB/s**。快照构建：19.8/2.75≈7.2、207.6/28.6≈7.3、530.7/73.4≈7.2 MB/s；A 全量恢复：19.9/2.99≈6.7、202.8/31.7≈6.4、514.4/76.1≈6.8 MB/s。两者同量级，说明瓶颈在写入/落盘路径，而不是快照编码。
2. **目录加载 ≈ 0.73–1.0 ms/个**。B 的 explore 阶段：594 目录/593 ms、2493/1855、4706/3523、12555/9159，几乎严格线性。B 在任何任务开始前，只要 `find` 触达全树，就固定付出“目录数 × 0.75 ms”的成本。
3. **B 的胜负由“取数字节占比”决定**。cilium 取数 18% → 会话 -51%；synth-512 取数 103% → +39%。临界点大致在“B 的取数 + 目录成本 < A 的全量恢复”，本机约在 40%–50% 区间（agent-sandbox 33% 仍略慢，因为 594 个目录固定成本）。
4. **缓存对合成档无效**。synth-64/512 命中率 0.04/0.01（每文件唯一内容，无重复访问）；client_golang 0.85、cilium 0.66 来自 L2 对重复目录/小文件的复用。`--auto` 若想提升合成档，应优化“批量列目录/批量取数”，而不是加缓存配额。
5. **search 是 B 的最坏阶段**。全树 `rg` 在 synth-512 上 97.3 s（占会话 91%），因为每个文件都要经 FUSE 读；A 的 search 只有 2.3 s（已本地化）。这是后续 plan/batch 接口最值得量化的收益点。
6. **快照去重未带来跨档共享**。五档内容互不相同，`NewBytes` 与工作树同量级（含目录/元数据略高）；本轮没有可报告的增量共享。64 MiB 与 512 MiB 合成档因每文件填充长度不同，不具备前缀复用条件。

## 7. `--auto` 落地后的复跑清单

同一套资产可以直接复用，只需把 PoC checkout 换到新 commit、重新 prepare（快照格式/ID 可能变化），并增加 C/H：

```bash
git -C /workspace/poc checkout <auto-commit>
git -C /workspace/poc rev-parse HEAD HEAD^{tree}   # 写入报告
cd /workspace/poc/poc/workspacevfs-rwbench && go build -o /workspace/rwbench .

export GOMODCACHE=/workspace/go-mod GOCACHE=/workspace/go-build \
       WSVFS_EXTRA_REPOS=/workspace/synth/extra-repos.json

/workspace/rwbench agent-prepare --repo-root /workspace/poc --data /workspace/wsvfs-size-data \
  --results <new-results> --repos agent-sandbox,client_golang,cilium,synth-64m,synth-512m
/workspace/rwbench agent-run --repo-root /workspace/poc --data /workspace/wsvfs-size-data \
  --results <new-results> --repos client_golang,agent-sandbox,synth-64m,cilium,synth-512m \
  --variants A,B,C,H --reps 3 --policy <policy.json> --run-id sizes-auto-<commit>
```

对比口径保持不变：

- 同五档、同任务脚本（`results-sizes/agent/*/session.json` 可复用，但建议在 prepare 时重新生成并比对 hash）；
- 同 `--cache-bytes 512MiB --memory-bytes 256MiB --concurrency 2`；
- 每臂独立 cache/spool、3 次重复、报中位数与范围；
- 重点看 C/H 是否把 synth-512 的 search 阶段（97.3 s）和目录加载（9159 ms）压下来，以及 cilium 的 21.5 s 是否进一步下降；
- DSH 继续用同一 `dsh-tasks.json` 与 mock 脚本，真模型每档 1 次，记录 token 与工具调用数。

复跑需要保留/重建的输入：

| 资产 | 路径 | 说明 |
|---|---|---|
| 合成生成器 | `poc/workspacevfs-rwbench/bench-synth/gen_synth.py` | 确定性输出 |
| 合成清单 | `bench-synth/synth-{64m,512m}.manifest.json` | 含 commit/tree/命令/包路径 |
| 仓库挂载表 | `bench-synth/extra-repos.json` | `WSVFS_EXTRA_REPOS` 输入 |
| 任务与 mock | `results-sizes/dsh-tasks.json`、`results-sizes/dsh-mock/*.json` | 每档仅符号/包名不同 |
| DSH 运行器 | `bench-synth/run_dsh.py` | `--mode mock/real` |
| DSH 汇总器 | `bench-synth/summarize_dsh.py` | 从 session.jsonl + run.json 取 token/工具数 |
| 基线与报告 | `results-sizes/` | raw/summary/日志/本报告 |

## 8. 局限与未验证

- **单机、无隔离**：5 vCPU / 9 GiB 共享沙箱；矩阵运行期间没有并发基准，但宿主其他进程仍可能影响绝对值。相对比较有效，绝对数字不可外推。
- **页面缓存未清理**：未使用 `--drop-caches`，A/B 共享热页缓存，A 的恢复速度可能偏乐观；两臂受影响方向一致。
- **Go 构建缓存预热**：prepare 阶段会在源工作区跑一次 build/test 预热 `GOCACHE`（否则 verify 阶段会测到编译器冷启动）。这是两臂相同的工具链预热，不是快照缓存预热；但严格说并非“全冷”。
- **合成仓库的局限**：内容是机械生成、文件大小均匀、语义复杂度低；不能代表真实代码的解析/编译成本。它只保证“真实工具可运行 + 尺寸/文件数/深度可控”。
- **真实仓库的局限**：agent-sandbox 从 PoC checkout 的 `92f7e358` 提取，不含 `.git`；cilium 依赖 vendor；client_golang 很小，B 的 FUSE 固定开销占比高。
- **DSH**：真模型每档只有 1 次，模型有随机性；会话时长含网络；mock 的 token 是固定值。DSH 只跑了挂载臂（B），没有 A 对照，A/B 结论来自脚本矩阵。
- **DSH 未记录首读**：`dsh-run` 只记录挂载耗时（3.4–7.4 ms）与总时长，没有单独的“首文件可读”字段；首读数字仅来自脚本矩阵。
- **挂载视图不含 `.git`**：prepare 用 `git archive` 提取工作树，快照/挂载里没有 `.git`，因此 mock 第 6 步 `git status` 在所有档都返回“不是 git 仓库”。这是受控的一致失败，不代表源仓库不支持 git；合成仓库本身 `git status` 是干净的。
- **未测项**：增量/跨快照共享、C/H 策略、`/dev/fuse` 缺失环境的降级路径、cgroup 级内存峰值、并发多会话。
- **凭证**：`DEEPSEEK_API_KEY` 只经环境变量传入；运行后 `rg -F` 扫描 workspace、data、DSH home、shared 均未命中；`mount-exec.json` 中记录为 `DEEPSEEK_API_KEY=@inherit`。

## 9. 交付文件

证据指纹（sha256）：

```text
dc397639330c75e17a37f8b2a9bccf036724ddd0f4ccaf65df195ab632c83b49  size-spectrum.csv
03ff5ffd70f04b9ea326419a5e1a50f031ff6639ec1203a66f49e5365cb37b12  raw-agent.csv
1233b521386ab89ee7b51c70ff31534dca956d88abad86d10a2295c550005b61  summary-agent.csv
```

- 本报告：[REPORT-sizes.md](computer:///workspace/agent-sandbox-gu48wxr8/poc/workspacevfs-rwbench/results-sizes/REPORT-sizes.md)
- 尺寸谱：[size-spectrum.csv](computer:///workspace/agent-sandbox-gu48wxr8/poc/workspacevfs-rwbench/results-sizes/size-spectrum.csv)
- 基线原始数据：[raw-agent.csv](computer:///workspace/agent-sandbox-gu48wxr8/poc/workspacevfs-rwbench/results-sizes/raw-agent.csv)、[summary-agent.csv](computer:///workspace/agent-sandbox-gu48wxr8/poc/workspacevfs-rwbench/results-sizes/summary-agent.csv)
- 运行日志：[agent-run.log](computer:///workspace/agent-sandbox-gu48wxr8/poc/workspacevfs-rwbench/results-sizes/agent-run.log)、[dsh-logs/](computer:///workspace/agent-sandbox-gu48wxr8/poc/workspacevfs-rwbench/results-sizes/dsh-logs)
- DSH 汇总：[mock CSV](computer:///workspace/agent-sandbox-gu48wxr8/poc/workspacevfs-rwbench/results-sizes/dsh-summary-dsh-mock-sizes-07deee8b.csv)、[real CSV](computer:///workspace/agent-sandbox-gu48wxr8/poc/workspacevfs-rwbench/results-sizes/dsh-summary-dsh-real-sizes-07deee8b.csv)
- 生成与运行脚本：[bench-synth/](computer:///workspace/agent-sandbox-gu48wxr8/poc/workspacevfs-rwbench/bench-synth)
- harness 自动报告（无 pocCommit 字段，仅作参考）：[REPORT-agent-sizes-auto.md](computer:///workspace/agent-sandbox-gu48wxr8/poc/workspacevfs-rwbench/results-sizes/REPORT-agent-sizes-auto.md)
