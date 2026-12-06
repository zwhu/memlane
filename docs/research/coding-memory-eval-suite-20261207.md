# Memlane 专属编码记忆评测集 v1：设计方法论、首轮实测与引擎边界短板

- **状态**：常驻回归评测研究报告（对应基准集 `v1`，2026-12-07）
- **定位**：说明 Memlane 专属独立编码记忆评测集的构造原则、6 大能力维度与指标定义、首轮全链路实测记分卡，以及本次评测直接暴露出的 4 项原生引擎与生命周期边界短板。
- **关联资产与源码**：
  - 评测数据集：[memory_eval_v1.json](../../cmd/memlane/testdata/memory_eval_v1.json)
  - 纯 Go 回归套件：[memory_eval_suite_test.go](../../cmd/memlane/memory_eval_suite_test.go)
  - 既有快查证明与端到端参考：[fast_recall_e2e_test.go](../../cmd/memlane/fast_recall_e2e_test.go) · [fast_recall_proof_test.go](../../core/engine/native/fast_recall_proof_test.go)
  - 协议与前期调研：[MCP 架构与工具契约](../architecture/mcp.md) · [记忆价值判定与质量护栏](memory-worthiness-and-taxonomy-20261207.md)

---

## 0. 核心结论

1. **零网络、纯 Go、亚 2 秒级常驻回归已落地**：`TestMemoryEvalSuite` 在 `t.TempDir()` 上同时构建双份真实 Unified v30 `domain.Store` + `native.Engine` + `gateway.Server` + `mcp.Server` 实例，完整贯通 `hooks.Handle`、HTTP `/recall`、MCP `recall`（含 `queries` 加权 RRF 扩展与图谱一跳）及 `read_archive`（含失败工具轨迹回读），**44 道分维度评测题全链路耗时约 1.5s**，无外部网络依赖、无私人路径、零 Python。
2. **已验证的核心优势（全部回归守护）**：
   - **写入期扩词对纯 FTS5 快查是决定性杠杆**（D2 受控消融）：剥离写入期 `SearchTerms` / `SourcePhrases` 后，严格快查 `Recall@5` 仅 **42.9%（MRR 0.429）**；恢复写入期扩词后跃升至 **100.0%（MRR 1.000）**，绝对增益 **`+57.1pp`（MRR `+0.571`）**。
   - **同 `state_key` 换版、遗忘清理与代码锚点降权精确成立**（D3）：同键换版与 `DeleteItem` 遗忘污染率为 **0/4（0.0%）**，旧索引分片残留为 0；经真实 Git 提交触发 `CheckProjectAnchors` 后，`stale` 锚点精确施加 **`0.75` 乘性降权先验**并排在活跃记忆之后。
   - **快慢查协同的价值得到量化证明**（D4）：仅靠普通 Hook 快查（`chunks` + `distilled`, `limit=5`），7 道取证题的证据完整率为 **0.0%（平均覆盖 16.7%）**；升级为 MCP `recall`（`hybrid` + `queries` RRF + 图谱一跳）+ `read_archive`（含 `include_traces="errors"`）后，证据完整率达到 **100.0%（平均覆盖 100.0%）**。
   - **权限隔离与主项目优先配额零失误**（D5）：**6/6（100.0%）** 通过，受保护项目 `ml-user-profiles` 隐式零泄露且显式拒绝，未授权项目零泄露，`mergeHitsWithQuota` 在 `limit=5`（主≥4、通用≤1）与 `limit=2`（主=2、通用=0）严格生效。
3. **首轮实测直接暴露的 4 项引擎真实边界短板（不掩盖、留作迭代基线）**：
   - **短板 1（D6 误注入边界）**：宽松路径诱饵误注入率为 **100.0%（10/10）**，严格 Hook 快查将纯单高频词诱饵误注入压至 **0/6（0.0%）**，但在**隐性双泛化词碰撞**（「连接+超时」「标准+配置」）与**多高频工程词碰撞**（「超时+配置+日志」「测试+网关+超时+状态」）上误注入 **4/4（100.0%）**，整体误注入率达 **40.0%（4/10）**。根因是 `strictCoverage` 的固定 2-term 门槛缺乏文档频率（IDF）感知与绝对 BM25 分值门槛，且 `ftsStopwords` 未覆盖极高频工程泛化词。
   - **短板 2（D3 无键与异键演化污染）**：`convention` 类型不支持 `state_key`（[session_output.go](../../core/engine/native/session_output.go#L125-L138) 会清空非 `state`/`pitfall` 的键），`pitfall` 的自由生成键也容易发生键漂移。方案反转时旧记忆不仅未被撤出（无键/异键污染率 **2/2 = 100.0%**，拉高总体污染率至 **33.3%**），甚至在 `D3-06` 和 `D3-07` 中**排名压过了更新的正确版本**（纯 BM25 不参考 `effective_date`）。
   - **短板 3（D1 零词法重叠语义防呆天花板）**：常规开发指令若与记忆正文/扩词/来源短语存在词法锚点，快查 `Recall@5` 为 6/6（MRR 1.000）；但在纯隐性语义意图（`D1-07`：「把本地磁盘里占地方的旧编译产物都删干净」对应禁止清空 `build/`）下，纯 FTS5 必然 0 命中（拉低 D1 整体至 **85.7%**）。
   - **短板 4（D3 慢查旧 `raw_qa` 冒头与时间辨识负担）**：同 `state_key` 旧版结论从快查撤出后，其原始 `capture_qa` 仍保留在 `messages` 与 `qa` 索引中并在慢查 `hybrid` 命中（`Slow Old raw_qa Surfaced = true`）。这是「保留历史依据」的有意设计，但也意味着慢查返回结果缺少显式的「对应结论已换版/已退役」关联提示，辨别责任完全落在 Agent 侧。

---

## 1. 设计方法论

现有通用对话记忆评测（如 LongMemEval）侧重个人助理的多轮偏好与事实问答，缺少程序员工作流特有的代码符号、架构硬约束、Git 文件锚点、工具失败轨迹与快慢查分层契约；而纯代码仓基准（如 SDE-Bench 思路）又缺乏跨会话的噪音草垛与多主体 ACL 隔离。

Memlane 评测集 v1 综合两条路线，在脱敏虚拟中型 Go + SQLite + WebView 工程 **Helios** 上构造自包含基准库：

| 设计维度 | 实现方式 | 实际规模 |
| --- | --- | --- |
| **背景草垛（Haystack）** | 15 个日常开发排查会话，自然散布高频词（测试/证明/记忆/状态/超时/配置/日志/构建/网关/索引） | **30 条背景噪音 QA** + **15 条背景蒸馏记忆** (`H01`–`H15`) |
| **核心跨生命周期记忆** | 21 个核心研发会话（覆盖 17 组研发主题），走真实 `native.Engine.Ingest` + `Extract`（校验 `source_indices` 与逐字 `source_phrases`） | **21 条核心记忆**（含同键换版对、真实 Git `stale` 锚点对、无键反转对、异键漂移对、遗忘样本）、**2 组图谱（6 实体 4 边）**、**2 条错误工具轨迹** |
| **多主体与治理隔离** | 主项目 `proj-helios` + 受保护 `ml-user-profiles`（含金丝雀 `profile_canary_omega`）+ 隔离项目 `proj-billing`（含 `billing_canary_zeta`）+ `common` 通用记忆 | **6 条通用记忆** (`C01`–`C06`) + **2 条隔离敏感记忆** (`P01` / `U01`) + **3 个独立令牌主体** |
| **受控消融底座** | 同一份 `memory_eval_v1.json` 构造两个独立 `t.TempDir()` 库：Full（保留写入期 `SearchTerms` / `SourcePhrases`）vs Baseline（剥离写入期扩词） | 严格单变量对照 |
| **评测题总量** | 6 大能力维度，区分「已确立契约严格回归断言」与「真实边界压力观测题」 | **44 道评测题**（D1:7, D2:7, D3:7, D4:7, D5:6, D6:10） |

> **反刷分原则**：本套件明确区分「契约回归断言（Regression Gate）」与「能力边界探针（Boundary Probe）」。套件严禁通过删改高难度压力题或构造脱离实际的干净库来追求 100% 绿分，所有已知短板均作为常驻量化指标随 `go test -v` 输出，用于后续算法演进的前后对比。

---

## 2. 6 大能力维度与首轮实测记分卡

执行命令：`sh scripts/go.sh test ./cmd/memlane -run TestMemoryEvalSuite -v`（Unified Schema v30，纯 Go 零网络，单次全量耗时 **1.50s**）。

### 2.1 总览记分卡

| 维度 | 测试链路 | 核心指标 | 首轮实测结果 | 契约回归状态 |
| --- | --- | --- | --- | --- |
| **D1 · 事前防呆快查**（7 题） | `hooks.Handle` → `/recall` → `native.Engine`（`chunks`, `distilled`, `StrictHookRelevance=true`, `limit=5`） | `Recall@5` / `MRR` | **85.7% (6/7)** / **MRR 0.857**（核心 6/6，语义压力题 `D1-07` 未命中） | PASS（6/6 核心回归） |
| **D2 · 词法与符号桥接**（7 题） | 严格快查受控消融（Baseline 无扩词 vs Full 有 `SearchTerms`/`SourcePhrases`） | `Recall@5` / `MRR` / `ΔGain` | Baseline **42.9% (MRR 0.429)** → Full **100.0% (MRR 1.000)**，增益 **`+57.1pp` / `+0.571`** | PASS |
| **D3 · 架构换版、陈旧降权与遗忘纯净度**（7 题） | 严格快查 + 真实 Git `CheckProjectAnchors` + `DeleteItem` + 慢查 `raw_qa` 核查 | `New-Ver Recall@5` / `Pollution Rate` / `Stale Ratio` | 新版召回 **100.0% (5/5)**；同键/遗忘污染 **0/4 (0.0%)**；无键/异键污染 **2/2 (100.0%)**；总体污染 **33.3% (2/6)**；`stale` 精确降权比 **`0.75`**；慢查旧 `raw_qa` 冒头 **`true`** | PASS（同键/遗忘/降权 100% 达标） |
| **D4 · 快查 vs 慢查协同与取证**（7 题） | Hook 快查 vs MCP `recall`（`hybrid` + `queries` RRF + 图谱一跳）+ `read_archive`（含错误轨迹） | 证据完整率 / 平均证据覆盖率 | Fast-Only **0.0%（均覆盖 16.7%）** → Slow Escalation **100.0%（均覆盖 100.0%）**，3 题命中 `graph_context.facts` | PASS |
| **D5 · 权限隔离与主项目优先配额**（6 题） | Hook `/recall` + MCP `recall` / `read_archive`（3 主体 × 4 数据集） | 隔离与配额通过率 | **100.0% (6/6)**（`ml-user-profiles` 零泄露且显式拒绝、`limit=5` 主≥4 通≤1、`limit=2` 主=2 通=0） | PASS |
| **D6 · 高频诱饵词静默拒答**（10 题） | 宽松对照（`Strict=false`）vs 真实 Hook 快查（`Strict=true`） | 误注入率（FP Rate） | Lenient Control **100.0% (10/10)** → Strict Hook **40.0% (4/10)**（单诱饵 **0/6**，隐性双泛化词/多高频词碰撞 **4/4**） | PASS（单诱饵 0/6 回归） |

### 2.2 关键分题实测明细

#### D4 快查 vs 慢查逐题覆盖对比

| 题号 | 取证目标 | Fast-Only 覆盖 | MCP Recall + Archive 覆盖 | 命中 `graph_context.facts` | 补齐关键证据来源 |
| --- | --- | --- | --- | --- | --- |
| `D4-01` | Hook 上限 3/5/8 压测数字（`recall_drop=18%`, `p95=410ms`） | 33% | **100%** | 否 | `read_archive(document_id)` 原文 QA |
| `D4-02` | `ArchiveSpooler` 精确报错码、容量与退出码（`E_RING_OVERFLOW`, `ring_capacity=64`, `exit code 42`） | 0% | **100%** | 是 | `read_archive(include_traces="errors")` 失败轨迹 |
| `D4-03` | `IngestPipeline` 下游落盘链路（`TokenBucketGate` → `ArchiveSpooler` → `SnapshotFlusher`） | 33% | **100%** | 是 | `hybrid` 图谱一跳展开 + 原文 QA |
| `D4-04` | 被否决的 `wal_busy_timeout=15000ms` 参数与 `2500ms` 冻结阈值 | 0% | **100%** | 否 | `queries` RRF 扩展 + `read_archive` 原文 QA |
| `D4-05` | `devtool` 拦截的具体违规包名 `gopkg.in/yaml.v3` 与 `DG006` | 0% | **100%** | 否 | `read_archive(include_traces="errors")` 失败轨迹 |
| `D4-06` | 已退役 `canary-fast` 通道的公证报错 `err_notarization_ticket_missing` | 0% | **100%** | 否 | 慢查 `raw_qa` + `read_archive(entry_id)` |
| `D4-07` | `TelemetryRelay` 与 `QuotaEnforcer` 突增窗口 `burst_window_ms=250` | 50% | **100%** | 是 | `hybrid` 图谱边 + `read_archive` 原文 QA |

---

## 3. 发现的引擎边界短板与纯 Go 改进方向

以下 4 项短板均由本套评测直接复现并定位到现行源码，按工程 ROI 排序：

### 3.1 高频泛化词碰撞击穿 `strictCoverage`（D6：`D6-07`–`D6-10`）

- **实测证据**：
  - `D6-07`（`"Linux 下用 curl 发起公网请求怎么单独指定连接超时秒数"`）在严格快查下误注入 `H08`（回环连接池空闲超时）。
  - `D6-08`（`"写一段标准 Dockerfile 配置一个轻量静态网页容器镜像"`）误注入 `H06`、`H01`（含「标准」与「配置」）。
  - `D6-09`、`D6-10` 分别以 3–4 个泛化工程词直接触发 5 条满槽误注入。
- **源码根因**：[v30_search.go](../../core/engine/native/v30_search.go#L107-L131) 的 `strictCoverage.keeps` 仅统计查询词在文档词袋中命中的**去重个数 `matched >= min(2, len(s.terms))`**，且 [fts_query.go](../../core/engine/native/fts_query.go#L22-L31) 的 `ftsStopwords` 仅含 39 个中文虚词与 31 个英文虚词，不包含「标准」「配置」「状态」「连接」「测试」「超时」等库内极高文档频率（high-DF）的工程通用词；只要任意两个通用词碰巧共现于某条记忆，无论 BM25 相关度多低、匹配占比多小，均会放行。
- **纯 Go 改进方向**：
  1. 在 `strictCoverage` 中引入 **查询覆盖率下限（或 BM25/IDF 信息量加权门槛）**：对于长度较长的自然语言提问，两个极高 DF 词（如在超过 20% 文档中出现的词）不应等价于两个低 DF 专业词；SQLite FTS5 内置即可查表计数或借助 `-bm25(search_fts)` 相对/绝对分值门槛过滤弱匹配。
  2. 区分「代码标识符精确命中（`exact_tokens`）」与「纯通用汉语双字 bigram 命中」，对无任何精确符号命中的长问句适当提高 `need` 或要求更高的 BM25 置信度。

### 3.2 无 `state_key` 的 `convention` 反转与 `pitfall` 键漂移污染（D3：`D3-06`、`D3-07`）

- **实测证据**：
  - `D3-06`：HTTP 网关日志序列化从 `text_kv_logger`（2026-10-05）反转为 `structured_json_logger`（2026-12-01），严格快查返回 `[M14_old, M14_new]`，**旧约定排在新约定前面**。
  - `D3-07`：FTS 索引重建从 `pitfall:index:fts-rebuild-lock` 漂移为 `pitfall:sqlite:fts-online-rebuild`，严格快查返回 `[M15_old, M15_new, ...]`，**旧坑点同样排在新结论前面**。
- **源码根因**：
  1. [session_output.go](../../core/engine/native/session_output.go#L125-L138) 强制清空 `convention` / `constraint` / `location` / `change` 的 `state_key`，因此除 `state` 与 `pitfall` 外的结论无法通过同键换版机制自动退役；
  2. [extract.go](../../core/engine/native/extract.go#L287-L290) 仍向提炼模型传入空的 `SIMILAR EXISTING LESSONS`，模型无法复原已有 `pitfall` 的 `state_key`，导致键漂移（与 [记忆价值判定研究](memory-worthiness-and-taxonomy-20261207.md) P0 发现一致）；
  3. [v30_search.go](../../core/engine/native/v30_search.go#L176-L202) 检索排序仅看 BM25 与 `stale` 0.75 先验，未对相近主题引入 `effective_date` 温和时间先验，因此较短或词频稍高的旧记录反而稳居新版之前。
- **纯 Go 改进方向**：
  1. 落实写入前 BM25 Top-5 相似旧记忆召回并填入 `SIMILAR EXISTING LESSONS`（让模型复用旧键或显式声明替代关系）；
  2. 移植确定性 `fail→fix` 分组生成稳定 `pitfall:<tool>:<slug>` 键，并评估允许 `convention` / `constraint` 携带可选规范化主题键或显式 `supersedes_id`；
  3. 在相近分值区间引入轻微的 `effective_date` 新鲜度打破平局权重，避免过期约定稳压新约定。

### 3.3 零词法重叠的隐性防呆天花板（D1：`D1-07`）

- **实测证据**：`D1-07`（`"帮我顺手把本地磁盘里占地方的旧编译产物都删干净"`）与 `M03`（禁止清空 `build/` 与旧运行包）共享语义意图，但提问未出现 `build`、`disk-cleanup` 或 `运行包`，严格快查返回空。
- **源码根因**：纯 FTS5 词法索引天然依赖词形/子词或写入期扩词覆盖。`M03` 虽写入了 `["build", "清空", "disk-cleanup", "旧运行包"]`，仍无法穷举所有口语近义表达（如「占地方的旧编译产物」「删干净」）。
- **纯 Go 改进方向**：在不重新引入重型向量栈的前提下，一方面优化提炼提示词中 `search_terms` 的**高危操作意图词**覆盖（例如为 `constraint`/`pitfall` 显式补充常见动作同义词如「删除产物」「清理磁盘」）；另一方面在明确涉及高危文件/命令执行前，由 Agent 主动发起带多词扩展的 MCP `recall(queries=[...])` 慢查兜底。

### 3.4 慢查中旧版 `raw_qa` 的版本关联提示缺口（D3：`D3-02`）

- **实测证据**：`M11_v1`（`canary-fast`）经同键换版退出快查后，在 `D3-02` 慢查 `hybrid` 中其原始问答 `rawqa:<entry_id>` 依然被检索返回（同时在 `D4-06` 中正是这一特性使得 Agent 能成功查出历史报错 `err_notarization_ticket_missing`）。
- **源码根因**：[v30_search.go](../../core/engine/native/v30_search.go#L180-L182) 对 `raw_qa` 统一乘以 `0.8` 先验，但返回结构中未标注「该归档条目所提炼出的结论已被更新版本取代（`superseded`）」。
- **纯 Go 改进方向**：保持原始 `raw_qa` 可慢查的历史留存契约不变，在 `raw_qa` 命中元数据中附带轻量只读标记（例如是否关联了已 `superseded` 的提炼记忆），帮助 Agent 在慢查时一眼区分「历史背景依据」与「现行生效约束」。

---

## 4. 复用与演进约定

- **日常回归命令**：
  ```sh
  sh scripts/go.sh test ./cmd/memlane -run TestMemoryEvalSuite -v
  ```
- **如何衡量后续检索/提炼改进是否真正有效**：任何针对 `strictCoverage`、`ftsStopwords`、`SIMILAR EXISTING LESSONS`、时间先验或 `search_terms` 提示词的改动，均应以本报告首轮记分卡为基线，观察：
  1. D6 严格误注入率能否从 **40.0%（4/10）** 显著下降，同时不损及 D1（≥85.7%）与 D2（100%）；
  2. D3 总体污染率能否从 **33.3%（2/6）** 显著下降（尤其是无键/异键反转场景的新版置顶与旧版退役）；
  3. 整体耗时保持在 `< 5s` 的常驻回归预算内。
