# 业界公开长程记忆基准实测与 Memlane Unified v30 短板诊断

核查与实测时间：2026-12-07（Asia/Shanghai）。评测对象为 Memlane 当前生产态 **Unified Schema v30** 原生引擎（`domain.OpenStore` + `native.Engine` + `gateway/recall.Execute`，纯 Go 单二进制、SQLite FTS5 + 1-hop 知识图谱、零外部 Embedding / 零 Reranker / 零 LLM 查询改写）。评测驱动器位于 [industry_benchmark_eval_test.go](../../cmd/memlane/industry_benchmark_eval_test.go)。

证据分两级：**本机实测（已核实）** 指在临时隔离 v30 SQLite 单库上真实写入并调用 `recall.Execute` 跑出的确定性指标，全部数字由纯 Go 测试代码实时算出；**文献背景（外部对照）** 指公开论文报告的端到端 QA 分数（通常含 Dense Embedding 与 GPT-4o Reader），仅作任务难度参照，不与纯词法证据检索率直接划等号。

---

## 0. 核心结论摘要

1. **单跳与事实高度对齐场景检索扎实，但跨会话多跳与改写场景存在显著词法天花板（已核实）。**
   - **正例**：在 LongMemEval 百会话干扰池（`Haystack-100`，约 550 对 QA）上，`single-session-assistant` 会话级 `Frac-R@1 / Frac-R@10` 达 **`94.6% / 100.0%`**，`single-session-user` 达 **`75.0% / 98.4%`**；在 LoCoMo 上，引入已核验会话观察提炼记忆（写入 `memories` 正文与来源轮次映射，未附加 `source_phrases`）相比仅检索原始 `capture_qa`（组 C0），轮次级 `Frac-R@5` 从 **`41.8%` 提升至 `51.2%`（`+9.4pp`）**，单次无竞争 `p50` 延迟仅由纯原始 QA 的 `7.83 ms` 微增至 `8.29 ms`（联合扫描 `memories + messages` 开销约 `+0.46 ms`）。
   - **反例与边界**：当证据分散在多个会话或提问不含原文实词时，召回断崖下跌——LoCoMo `Multi-hop (Cat 1)` 轮次级 `All-R@10` 仅为 **`8.2%`**（单跳为 `67.7%`），`Open-domain (Cat 3)` `Frac-R@1` 仅为 **`12.0%`**；LongMemEval `multi-session` 会话级 `All-R@10` 仅为 **`52.9%`**（占全部 `All@10` 失败样本的 `57.9%`）。
2. **普通 Hook 快查门禁（`StrictHookRelevance=true`）在对抗/虚假前提题上几乎完全失守，静默拒答率仅 `0.0%–0.2%`（已核实，P0 短板）。**
   - **依据**：[fts_query.go](../../core/engine/native/fts_query.go#L22-L31) 的英文停用词表漏掉了 `a / an / i / in / on / to / of / did / do / does / my / her / his` 等基础高频功能词，且 [v30_search.go](../../core/engine/native/v30_search.go#L94-L131) 的 `strictCoverage.keeps` 采用固定下限 `need := min(2, len(s.terms))` 并对任意单个驼峰/字母数字 `exact` 词元（`mlid*`，如 `PostgreSQL`、`iPhone`、`5K`）直接放行。
   - **实测后果**：面对 LoCoMo 第 5 类实体张冠李戴对抗题（`N=446`）与 LongMemEval `_abs` 虚假前提拒答题（`N=30`），生产态 `StrictHookRelevance=true` 的静默拒答率分别为 **`0.2%`（误注入率 `99.8%`，其中 `51.3%` 直接把张冠李戴的陷阱轮次塞进 Top-5）** 与 **`0.0%`（误注入率 `100.0%`）**。即便剥离英文功能词，静默率也仅升至 `4.7%` 与 `6.7%`——证明在主题词重合的虚假前提下，固定 `2` 词命中门限无法替代 IDF 加权覆盖度与主体锚点校验。
3. **`Mode=hybrid` 的 1-hop 图谱分支存在 `20.0×` 延迟劣化，且固定 `0.5` 分导致图谱命中被 Top-10 截断（已核实，P0 短板）。**
   - **依据**：[v30_search.go](../../core/engine/native/v30_search.go#L172-L202) 中 `matches` 物化视图无索引，`graph_edges` 分支嵌套双层 `EXISTS + json_each(sources_json)` 相关子查询且 SQL 末尾无 `LIMIT`；同时 1-hop 图扩展行硬编码 `score = 0.5`（第 184 行），恒低于任意直接命中的记忆块（`1.0 + bm25 > 1.0`）与原始 QA 块（`0.8 * (1 + bm25) > 0.8`）。
   - **实测后果**：在全量 LoCoMo（每段长对话仅保留约 4 条非说话人概念边、总计 37 条边）上，`Mode=hybrid` 相比 `Mode=chunks` 将单次无竞争查询 `p50` 从 **`8.29 ms` 拉高至 `166.07 ms`（慢 `20.0×`）**，而 `Hits[:10]` 的轮次级与会话级 `Recall@1/5/10` 增益均为 **`+0.0pp`**（`58.5%` vs `58.5%`）。若不抑制高频人物中心节点（单人可达 150+ 条边），延迟会进一步劣化至数百毫秒以上。
4. **`knowledge-update` 揭示了无键记忆的旧版本污染（`85.5%`）与 `state_key` 覆写抹除历史证据的两难边界（已核实，P1 短板）。**
   - **正例**：在 LongMemEval `knowledge-update` 的 **62 道查当前最新状态题** 上，共享 `state_key`（`lesson_type="state"`，触发 [extract.go](../../core/engine/native/extract.go#L738-L751) `forgetMemoryIndexes` 撤下旧块索引）将 `Latest@1` 从原始 QA 的 **`40.3%`**（无键 `convention` 为 `45.2%`）大幅拉升至 **`88.7%`（`+48.4pp`）**，并将 Top-5 旧事实污染率从 **`85.5%` 降至 `0.0%`**。
   - **反例与边界**：LongMemEval `knowledge-update` 另有 **10 道明确追问历史初始状态的题目**（如 `07741c44`：“Where do I **initially** keep my old sneakers?”）。`state_key` 硬撤索引使纯提炼层（`Kind="distilled"`，即普通 Hook 默认口径）的历史召回率从 **`90.0%` 跌至 `0.0%`**；虽可通过主动慢查（`Kind=""` 联合检索原始 `capture_qa`）恢复至 **`90.0%`**，但原始 QA 未携带“该状态已被后续会话更新”标记，且对当前态查询反而重新引入旧问答干扰。
5. **跨会话检索缺乏同会话多样性限流（Session Diversity Cap），长会话挤占 Top-10 槽位（已核实，P1 短板）。**
   - **依据**：[v30_search.go](../../core/engine/native/v30_search.go#L229-L244) 仅按 `(DatasetID, DocumentID)` 去重，无单会话命中上限。实测在 LoCoMo `721` 道未集齐证据的题目中，有 **`227` 道（`31.5%`）** 的 Top-10 被单一非目标会话塞入 `≥3` 个块；LongMemEval 从单题局部池扩至 `Haystack-100` 百会话池时，轮次级 `All-R@10` 从 `91.5%` 衰减至 `60.2%`（`-31.3pp`）。
6. **时序字段未入 FTS 索引 + 零英文词形还原 + 纯名次 RRF 扩词折损首位精度（已核实，P1/P2 短板）。**
   - `capture_qa` 的 `context_date` 与 `memories.effective_date`（[engine.go](../../core/engine/native/engine.go#L459-L470) 及 [L530-L548](../../core/engine/native/engine.go#L530-L548)）均未写入 `search_fts`，导致按日期检索与相对时间推理失配（LongMemEval `temporal-reasoning` `Frac-R@1 = 32.7%`）；
   - [recall.go](../../core/gateway/recall/recall.go#L490-L534) 多查询词 `Queries` 采用纯名次 RRF（`k=60`），丢弃了原始 BM25 分差，在 LongMemEval `Haystack-100` 上虽将会话级 `Frac-R@5` 提升 `+1.9pp`（`77.2% → 79.1%`），却把 `Frac-R@1` 从 **`46.0%` 拉低至 `40.3%`（`-5.7pp`）**。

---

## 1. 评测范围、数据集特征与方法学护栏

### 1.1 公开基准与本地缓存隔离

评测严格遵守零仓库污染与零 Python 原则：公开数据集通过 `curl` 缓存于系统临时目录 `$TMPDIR/memlane-industry-bench/`，仓库内仅保留纯 Go 评测驱动器；当未设置 `MEMLANE_BENCH_DATA_DIR` 时，外部基准测试自动 `t.Skip`，日常 CI 仅运行内置确定性自检 `TestIndustryBenchmarkHarnessSelfCheck`（耗时 `<0.3s`）。

| 基准集 | 来源与规模（已核实） | 任务分类与真值锚点 | 灌入 Unified v30 原生库方式 |
| --- | --- | --- | --- |
| **LoCoMo** (`locomo10.json`) | Snap Research (ACL 2024)；`10` 组数月跨度长对话、`272` 个会话、`5,882` 轮对话、`2,541` 条人工核验会话观察（`observation`）、`1,986` 道 QA | 官方评估脚本编码：`Cat 4` 单跳（`841`）、`Cat 1` 多跳（`282`）、`Cat 2` 时序（`321`）、`Cat 3` 开放域（`96`，其中 `4` 题 `evidence=[]` 无锚点）、`Cat 5` 对抗拒答题（`446`，仅含 `adversarial_answer`） | 每组对话独立创建真实 v30 单库：原始轮次经 `IngestKindCaptureQA` 写入 `messages` 并建 `qa` FTS 块；数据集自带的已核验 `observation` 经真实 `memories` + `search_chunks` + `search_fts`（写入观察正文与 `source_message_ids_json` 轮次映射，不带 `source_phrases`）写入，避免评测期在线调 LLM 带来的非确定性；另抽取非说话人双概念共现图谱边写入 `graph_entities` / `graph_edges` |
| **LongMemEval** (`longmemeval_oracle.json`) | Wu et al. (ICLR 2025)；`500` 道问题（`470` 道正样本 + `30` 道 `_abs` 虚假前提拒答题），去重后共 `940` 个独立会话、`10,866` 条消息（配对为 `5,437` 组 `(user, assistant)` 问答） | 6 类能力：`single-session-user` (`64`)、`single-session-assistant` (`56`)、`single-session-preference` (`30`)、`multi-session` (`121`)、`temporal-reasoning` (`127`)、`knowledge-update` (`72`，含 `62` 道查当前态 + `10` 道查历史初始态）及 `*_abs` (`30`) | 按 `(user, assistant)` 轮次配对调用 `native.Engine.Ingest(IngestKindCaptureQA)` 灌入 v30 库，保留 `SessionID` 与 `ContextDate`；同时构建三档干扰池（`Oracle-Local` 单题约 2 会话、`Haystack-50` 50 会话约 275 组 QA、`Haystack-100` 100 会话约 550 组 QA）测真实抗噪衰减，并针对 `72` 道 `knowledge-update` 单独搭建三组 `memories` 生命周期消融库 |

### 1.2 防止指标虚高与假绿的五项方法学护栏

1. **官方类别映射核实与脏锚点清洗**：核对 Snap Research 官方 `evaluation.py` / `evaluation_stats.py`（`keys = [4, 1, 2, 3, 5]`）确认 `Cat 1=Multi-hop, Cat 2=Temporal, Cat 3=Open-domain, Cat 4=Single-hop, Cat 5=Adversarial`；针对 `locomo10.json` 中真实存在的非规范证据串（如 `"D8:6; D9:17"`、`"D21:18 D21:22..."`、冒号错位 `"D:11:26"`、残缺 `"D"`、嵌套 JSON 字符串 `"[\"D15:3\"]"` 及数值型 `"answer": 2022`）实现无损清洗并在单测中锁定。
2. **正负样本分母严格隔离**：LoCoMo `Cat 5`（`446` 题）与 LongMemEval `*_abs`（`30` 题）均为“记忆库中不存在答案或主体张冠李戴”的拒答题，**严禁计入正向检索 `Recall@K` 分母**，单独在组 B 统计 `Abstention Rate`（静默拒答率）、`False-Positive Injection Rate`（误注入率）与 `Trap-Turn Hit Rate`（陷阱轮次命中率）；LoCoMo `Cat 3` 中 `4` 道 `evidence: []` 题亦从正向分母剔除（正向有效题 `N=1,536`）。
3. **先截断 Top-K 预算、再去重统计证据覆盖**：严格按 `Hits[:K]` 截断返回预算后统计唯一命中证据（防止同一会话返回多个块时把第 12 名的会话挪进 Top-10 虚增召回率），同时汇报分数召回 `Frac-R@K = |Hit_K ∩ Gold| / |Gold|`（即命中真值占比）、全集命中率 `All-R@10 = I(Gold ⊆ Hit_10)` 与首命中倒数排名 `MRR@10`。（注：`v30_search.go:202` 在完全同分的 BM25 平局下按随机写入的 `DocumentID` 二级排序，不同批次灌库在边界平局题上有 `≤0.3pp` 微幅波动。）
4. **并发评测与全行单线程延迟标定严格解耦**：多库构建与批量指标聚合利用多核并行加速，而表格中 **全部变体行**（含 LoCoMo `Extract` 前的组 `C0`、提炼后的 `A1 / A2 / C1`，以及 LongMemEval 的 `Oracle-Local / Haystack-50 / Haystack-100 / C1`）均在各自阶段用同一批正样本在 **零并发竞争的单线程顺序查询校准环** 中采集 `p50 / p95` 耗时，杜绝多核 SQLite 锁竞争污染延迟对照。
5. **公开文献对照口径声明（文献背景）**：
   - LoCoMo 原论文（Maharana et al., ACL 2024）与社区系统（Mem0、Zep、Hindsight 等）报告的多为基于 Dense Embedding 检索 + LLM 生成器的端到端 QA F1 / LLM-Judge 分数（常见区间约 `35%–75%` 视模型与 Token 预算而定）；
   - LongMemEval 原论文（Wu et al., ICLR 2025）指出从短上下文扩展到百会话 Haystack 时，主流检索器与长上下文模型普遍出现 `20%–35%+` 的显著性能衰减；
   - 本文以下实测表聚焦 **零向量、零 LLM 改写条件下 Unified v30 搜索引擎自身的证据召回率与门禁静默率上限**，直接定位检索底座短板。

---

## 2. 组 A · 主动慢查检索基线实测（`Mode=chunks` vs `Mode=hybrid`）

配置：`recall.Execute` 走主动慢查路径（`StrictHookRelevance=false`，`Limit=10`，联合检索提炼记忆与原始 `capture_qa`）。

### 2.1 全量 LoCoMo 检索基线（`MEMLANE_BENCH_FULL=1`，10 组长对话，正向有效题 `N=1,536`）

| 实验组 / 检索变体 | 评估粒度 | Frac-R@1 | Frac-R@5 | Frac-R@10 | All-R@10 | MRR@10 | p50 (ms) | p95 (ms) |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 组 C0 · 仅原始 QA 归档（`capture_qa`, `chunks`） | 轮次级 (`D s:t`) | 23.6% | 41.8% | 48.5% | 43.9% | 0.352 | **7.83** | **9.22** |
| **组 A1 · 完整 v30（`Mode=chunks`）** | **轮次级 (`D s:t`)** | **30.5%** | **51.2%** | **58.5%** | **53.1%** | **0.440** | **8.29** | **10.70** |
| **组 A2 · 完整 v30（`Mode=hybrid`）** | **轮次级 (`D s:t`)** | **30.5%** | **51.2%** | **58.5%** | **53.1%** | **0.440** | **166.07** | **187.91** |
| 组 C1 · 确定性多词扩展 RRF（`Mode=chunks`） | 轮次级 (`D s:t`) | 32.5% | 53.3% | 58.8% | 53.3% | 0.461 | **11.05** | **14.91** |
| **组 A1 · 完整 v30（`Mode=chunks`）** | **会话级 (`D s`)** | **54.6%** | **76.2%** | **83.6%** | **77.5%** | **0.699** | **8.29** | **10.70** |
| **组 A2 · 完整 v30（`Mode=hybrid`）** | **会话级 (`D s`)** | **54.6%** | **76.2%** | **83.6%** | **77.5%** | **0.699** | **166.07** | **187.91** |

按 LoCoMo 四类正向问题拆解（`Mode=hybrid`，轮次级 `D s:t`）：

| LoCoMo 问题类别 | 有效题数 `N` | Frac-R@1 | Frac-R@5 | Frac-R@10 | All-R@10 | MRR@10 |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| `Single-hop`（Cat 4，单跳事实） | 841 | 37.1% | 60.6% | 69.4% | 67.7% | 0.486 |
| `Temporal`（Cat 2，时序问答） | 321 | 39.0% | 62.6% | 68.4% | 65.1% | 0.517 |
| `Multi-hop`（Cat 1，跨轮/跨会话多跳） | 282 | **7.4%** | **19.9%** | **26.3%** | **8.2%** | 0.286 |
| `Open-domain`（Cat 3，常识/偏好推断） | 92 | **12.0%** | **21.4%** | **23.9%** | **15.2%** | 0.219 |

### 2.2 全量 LongMemEval 多尺度抗噪与检索基线（`MEMLANE_BENCH_FULL=1`，正向题 `N=470`，940 独立会话 / 5,437 组 QA）

> 说明：`longmemeval_oracle.json` 每题自带的 `haystack_sessions` 仅含答案所在的 `1–6` 个会话（均值 `1.90`），若仅在单题局部会话上评测会话召回会造成严重虚高。因此下方按 **单题局部池（Scale 0，基于 `Haystack-50` 按单题局部会话过滤）→ 50 会话混合池（Scale 1）→ 100 会话混合池（Scale 2）** 三级对照实测真实噪声衰减。

| 干扰池规模 / 检索变体 | 评估粒度 | Frac-R@1 | Frac-R@5 | Frac-R@10 | All-R@10 | MRR@10 | p50 (ms) | p95 (ms) |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| Scale 0 · Oracle-Local（约 2 会话/题，H50 局部过滤） | 轮次级 (`has_answer`) | 39.8% | 86.1% | 96.0% | 91.5% | 0.744 | **12.97** | **25.77** |
| Scale 1 · `Haystack-50`（`Mode=chunks`） | 轮次级 (`has_answer`) | 32.4% | 67.0% | 77.7% | 67.7% | 0.621 | **12.64** | **13.97** |
| Scale 1 · `Haystack-50`（`Mode=chunks`） | 会话级 (`session_id`) | 49.9% | 83.3% | 89.0% | 80.2% | 0.837 | **12.64** | **13.97** |
| Scale 1 · `Haystack-50`（`Mode=hybrid`） | 会话级 (`session_id`) | 49.9% | 83.3% | 89.0% | 80.2% | 0.837 | **12.72** | **13.94** |
| **Scale 2 · `Haystack-100`（`Mode=chunks`）** | **会话级 (`session_id`)** | **46.0%** | **77.2%** | **85.5%** | **76.0%** | **0.783** | **22.98** | **25.41** |
| **Scale 2 · `Haystack-100`（`Mode=hybrid`）** | **会话级 (`session_id`)** | **46.0%** | **77.2%** | **85.5%** | **76.0%** | **0.783** | **22.87** | **24.75** |
| **Scale 2 · `Haystack-100`（`Mode=hybrid`）** | **轮次级 (`has_answer`)** | **30.7%** | **62.7%** | **71.2%** | **60.2%** | **0.582** | **22.87** | **24.75** |
| 组 C1 · 扩展词 RRF（`Haystack-100`, `chunks`） | 会话级 (`session_id`) | **40.3%** | **79.1%** | **85.9%** | 76.2% | 0.753 | **30.34** | **32.48** |
| 组 C1 · 扩展词 RRF（`Haystack-100`, `chunks`） | 轮次级 (`has_answer`) | **23.6%** | **63.8%** | **72.2%** | 61.1% | 0.536 | **30.34** | **32.48** |

按 LongMemEval 6 类题型拆解（`Haystack-100` 百会话干扰池，会话级）：

| LongMemEval 题型 | 题数 `N` | Frac-R@1 | Frac-R@5 | Frac-R@10 | All-R@10 | MRR@10 |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| `single-session-assistant` | 56 | 94.6% | 98.2% | 100.0% | 100.0% | 0.963 |
| `single-session-user` | 64 | 75.0% | 93.8% | 98.4% | 98.4% | 0.840 |
| `knowledge-update`（会话命中，不含新旧排序惩罚） | 72 | 45.8% | 90.3% | 94.4% | 88.9% | 0.941 |
| `temporal-reasoning` | 127 | **32.7%** | 70.0% | 79.9% | 68.5% | 0.721 |
| `single-session-preference` | 30 | **33.3%** | 63.3% | 76.7% | 76.7% | 0.465 |
| `multi-session` | 121 | **25.5%** | **61.7%** | **74.7%** | **52.9%** | 0.720 |

---

## 3. 组 B · 普通 Hook 快查路径实测（命中率 vs 拒答静默率权衡）

复现 [hooks.go](../../core/gateway/hooks.go#L739) 生产态普通 Hook 契约：`Limit=5`、LoCoMo 限定 `Kind="distilled"`、开启 `StrictHookRelevance=true`。同时增设一组 **受控实验（Function-Word-Pruned + `StrictHookRelevance=true`）**，验证单纯补齐英文停用词表能否防住对抗误注入。

### 3.1 LoCoMo 正向题（`N=1,536`）vs 第 5 类实体张冠李戴对抗题（`N=446`）

| Hook 门禁策略 | 正向触发率 | 正向有效命中 `Any-R@5` | 对抗题静默拒答率 (`Abstain`) | 对抗题误注入率 (`False-Inject`) | **直接命中张冠李戴陷阱轮次率** | 总体有效注入精度 (`Precision`) |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| 宽松无门禁（`StrictHookRelevance=false`） | 100.0% | 54.6% | 0.0% | 100.0% | 54.5% | 42.3% |
| **生产态 Hook（`StrictHookRelevance=true`）** | **98.9%** | **54.4%** | **0.2%** (1/446) | **99.8%** | **51.3%** | **42.6%** |
| 受控实验：补齐英文功能词停用表 + `Strict=true` | 96.5% | 54.0% | **4.7%** (21/446) | **95.3%** | **47.1%** | **43.5%** |

### 3.2 LongMemEval 正向题（`N=470`）vs `_abs` 虚假前提拒答题（`N=30`）

| Hook 门禁策略与干扰规模 | 正向触发率 | 正向有效命中 `Any-R@5` | `_abs` 静默拒答率 (`Abstain`) | `_abs` 误注入率 (`False-Inject`) | 总体有效注入精度 (`Precision`) |
| --- | ---: | ---: | ---: | ---: | ---: |
| `Haystack-50` · 宽松无门禁（`Strict=false`） | 100.0% | 93.8% | 0.0% | 100.0% | 88.2% |
| **`Haystack-50` · 生产态 Hook（`Strict=true`）** | **100.0%** | **93.6%** | **0.0%** (0/30) | **100.0%** | **88.0%** |
| `Haystack-50` · 补齐英文功能词停用表 + `Strict=true` | 97.4% | 89.8% | **6.7%** (2/30) | **93.3%** | 86.8% |
| **`Haystack-100` · 生产态 Hook（`Strict=true`）** | **100.0%** | **88.9%** | **0.0%** (0/30) | **100.0%** | **83.6%** |

**控制变量结论**：
- **正例（`SelfCheck` 已验证）**：对于仅共享 1 个普通小写实词的完全无关闲聊（如 `"pooling weather forecast tomorrow"` 命中仅含 `"pooling"` 的记忆），`StrictHookRelevance=true` 能正确拦截，静默生效。
- **反例 1（驼峰/数字词元单点绕过）**：在 [v30_search.go](../../core/engine/native/v30_search.go#L111-L115) 中，只要命中 **任意 1 个** `exact` 词元（`lexical.Tokenize` 对含大小写切换或字母数字混合词如 `PostgreSQL`、`MyGo`、`5K`、`iPhone` 均生成 `mlid*`），`keeps()` 立即返回 `true`。因此询问 `"PostgreSQL weather forecast tomorrow"` 会直接击穿 `StrictHookRelevance` 注入无关数据库记忆。
- **反例 2（双词平顶与主体错位盲区）**：在真实对话中，对抗题（如把 Melanie 做的事问成 `"When did Caroline..."`）或虚假前提题（如曾聊过 Airbnb 订房，用户问 `"Which Airbnb host left me a book?"`）天然共享 `≥2` 个主题词，`need := min(2, len(s.terms))` 恒成立，导致静默拒答几乎归零（`0.0%–0.2%`）。

---

## 4. 组 C · 受控消融实验与失败样本定量归因拆解

### 4.1 组 C2 · `knowledge-update` 状态更替三路消融（`N=72`：当前态 `62` 题 + 历史初始态 `10` 题）

针对 LongMemEval 全部 `72` 道双会话状态演化题（旧会话 `v1` → 新会话 `v2`），在独立 v30 库上严格控制 `lesson_type` 与 `state_key`：

| 记忆建模策略 | 当前态 `Latest@1`（新事实排第 1，`N=62`） | Top-5 旧事实污染率（`Stale in Top-5`，`N=62`） | 纯提炼层历史追问 `R@5`（`Kind=distilled`，`N=10`） | 混合慢查历史追问 `R@5`（`Hybrid+Raw`，`N=10`） |
| --- | ---: | ---: | ---: | ---: |
| 仅原始 QA 归档（`capture_qa` only，无时序衰减） | 40.3% | **85.5%** | 90.0% | 90.0% |
| 无键提炼记忆（`lesson_type="convention"`，`state_key=""`） | 45.2% | **85.5%** | — | — |
| **共享 `state_key` 状态覆写（`lesson_type="state"`）** | **88.7%** (`+48.4pp`) | **0.0%** (`-85.5pp`) | **0.0%** (`-90.0pp`) | **90.0%** |

**机理解析**：
1. 当记忆被归类为 `convention / location / change / constraint / other`（[session_output.go](../../core/engine/native/session_output.go#L132-L133) 强制清空 `state_key=""`），或 LLM 两次产出的 `state_key` 字符串漂移时，`v30_search.go` 完全按静态 BM25 排序且无 `effective_date` 新鲜度先验，导致措辞更啰嗦或词频更高的旧会话在 **`59.7%`（`37/62`）** 的当前态查询中压过新状态，Top-5 旧版本并存率高达 **`85.5%`**。
2. 当共享 `state_key` 命中时，[extract.go](../../core/engine/native/extract.go#L743-L750) 调用 `forgetMemoryIndexes` 直接从 `search_chunks` / `search_fts` 物理删除旧记忆索引，彻底消除旧状态污染（`0.0%`），但也使仅查 `Kind="distilled"` 的 Hook 彻底丢失 `initially / previously / used to` 类历史演化轨迹。

### 4.2 失败样本五维定量归因（未能在 Top-10 集齐全部证据的样本：`All-R@10 = false`）

对全量实测中未能集齐证据的样本（LoCoMo `721 / 1,536` 题，LongMemEval `Haystack-100` `145 / 470` 题，其中含旧事实排在新事实之前的有效失配）按确定性特征做互斥主因归类，并单独统计伴随的同会话霸榜现象：

| 失败主因桶 | LoCoMo 失败数（占比，`Total=721`） | LongMemEval 失败数（占比，`Total=145`） | 典型真实失败题号与原文样本（已核实） |
| --- | ---: | ---: | --- |
| **① 跨会话/跨轮证据分散（`multi-session / multi-hop`）** | `191` (`26.5%`) | **`84` (`57.9%`)** | LoCoMo `conv-26#12`：`"What activities does Melanie partake in?"`（需跨 4 个不同日期轮次拼齐陶艺、露营、跑步、绘画）；LME `gpt4_2487a7cb`：`"Which event did I attend first, the 'Effective Time Management' workshop or the 'Data Analysis using Python' webinar?"` |
| **② 分词停用词稀释与宽泛词噪声霸榜** | **`421` (`58.4%`)** | `1` (`0.7%`) | LoCoMo `conv-26#2`：`"What fields would Caroline be likely to pursue in her educaton?"`（拼写异体 `educaton` 未命中，查询中的 `would / in / her / be / to` 全作为有效 `OR` 词扫出大量日常闲聊轮次挤满 Top-10） |
| **③ `knowledge-update` 旧状态压过新状态** | — | **`35` (`24.1%`)** | LME `6aeb4375`：`"How many Korean restaurants have I tried in my city?"`（旧会话详细罗列餐厅名 BM25 更高，排在简短更新计数的新会话前面） |
| **④ 时序相对表达 / `ContextDate` 未入 FTS** | `95` (`13.2%`) | `6` (`4.1%`) | LoCoMo `conv-26#1`：`"When did Melanie paint a sunrise?"`（原文仅说 `"last year"`，会话日期在元数据中未入 FTS）；LME `gpt4_2f56ae70`：`"Which streaming service did I start using most recently?"` |
| **⑤ 纯语义改写与英文词形异体（`Lexical + Morph`）** | `14` (`1.9%`，改写 `12` + 词形 `2`) | `19` (`13.1%`，改写 `18` + 词形 `1`) | LoCoMo `conv-26#106`：`"What are the new shoes that Melanie got used for?"`；LME `6d550036`：`"How many projects have I led or am currently leading?"`；词形异体 `conv-48#179` / `gpt4_f2262a51`（`"How many different doctors did I visit?"`） |
| *伴随特征：单一非目标长会话在 Top-10 霸占 `≥3` 槽位* | *`227 / 721` (`31.5%`)* | *`20 / 145` (`13.8%`)* | 长会话多轮围绕同一高频词反复讨论，直接吃掉 Top-10 中原本留给第二跳证据会话的名额 |

---

## 5. Memlane Top 6 架构短板诊断与纯 Go 零 Python 改进路线图

按 **投入产出比（ROI = 线上体验增益 / 实现复杂度）** 从高到低排序，全部方案严守 `kit/*` 零业务、`core/engine` 纯 Go 单二进制、不引入外部 Python/向量服务：

### P0-1 · 重构 `ftsStopwords` 与 `StrictHookRelevance` 覆盖度门禁（消除 `99.8%` 对抗误注入）
- **根因定位**：[fts_query.go](../../core/engine/native/fts_query.go#L22-L31) 英文停用词残缺；[v30_search.go](../../core/engine/native/v30_search.go#L107-L131) `strictCoverage.keeps` 对单个 `mlid*` 精确词元无条件放行，且 `need := min(2, len(s.terms))` 在长句提问下门槛过低。
- **纯 Go 改进方案**：
  1. 补齐英文高频功能词/代词/助动词停用表（`a, an, i, me, my, we, our, he, his, she, her, they, their, in, on, at, to, of, by, as, if, or, do, does, did, been, being` 等），避免 FTS5 `OR` 查询扫描全表；
  2. 将 `strictCoverage` 升级为 **比例 + 稀有度双门限**：`len(terms) >= 4` 时要求 `matched >= max(2, ceil(0.5 * len(terms)))`；单个 `mlid*` 词元仅当其为路径/代码符号（含 `_ . / -`）时独立放行，普通驼峰专有名词（如 `PostgreSQL`、`iPhone`）仍须至少匹配 1 个额外实词，并校验 SQLite `bm25` 相对分差。

### P0-2 · 消除 `Mode=hybrid` 图谱分支的双层相关子查询与无 `LIMIT` 全扫描，修复 `0.5` 分截断
- **根因定位**：[v30_search.go](../../core/engine/native/v30_search.go#L172-L202) 中 `matches` CTE 无索引却被 `graph_edges` 分支反复执行双层 `EXISTS + json_each(sources_json)`，导致 `20.0×` 延迟放大；同时 `score = 0.5` 使图扩展块永远排在 `score > 0.8` 的直接块之后被 `Hits[:10]` 丢弃。
- **纯 Go 改进方案**：
  1. 将单条巨型 `UNION ALL` 拆为同一只读事务内的两步轻量查询：先对直接块查询加 `ORDER BY score DESC LIMIT ?`（如 `max(limit*4, 40)`），再仅从 Top-M 种子记忆的 `id` / `entity_id` 出发做单跳索引查找（并在入库时维护窄关联列或内存归并，避免全表 `json_each`）；
  2. 将 1-hop 图扩展得分改为继承种子块衰减分 `0.85 * seed_score`（或为其预留至多 2 个独立融合槽位），并对高频中心实体（度 `> 32`）做 Hub 降权。

### P1-3 · 引入会话多样性限流（Per-Session Cap / 词元 Jaccard MMR）提升跨会话多跳召回
- **根因定位**：[v30_search.go](../../core/engine/native/v30_search.go#L229-L244) 与 [recall.go](../../core/gateway/recall/recall.go#L501-L522) 仅按 `DocumentID` 去重，单一长会话可占满 Top-10。
- **纯 Go 改进方案**：在 `recall.Execute` 组装最终 Top-K 时（未指定单 `SessionID` 过滤的前提下），默认施加软上限 `maxPerSession = 2`（前 `K` 个槽位优先分配给不同 `SessionID`，若总候选不足再用同会话次优块回填），零额外 SQL 开销即可释放跨会话多跳槽位。

### P1-4 · 时间元数据入索引 + 写入期相对时间锚定 + 检索新鲜度微弱先验
- **根因定位**：[engine.go](../../core/engine/native/engine.go#L459-L470) 的 `effective_date` 与 [L530-L548](../../core/engine/native/engine.go#L530-L548) 的 `context_date` 未写入 `search_fts`；且静态查询无时间衰减，无键更新记忆 `85.5%` 发生新旧混杂。
- **纯 Go 改进方案**：
  1. 在 `indexMemory` / `indexText` 构建 `fts_tokens` 时拼入标准日期词元（如 `2026-12-07 2026-12 2026`），并在写入/提炼侧基于 `ContextDate` 用纯 Go 正则将 `"yesterday / last week / last month / N days ago"` 解析为确定性绝对日期附入 `synonym_tokens`；
  2. 对非历史追问（不含 `initially / previously / before / first / used to / 最初 / 以前`）施加轻量级时间先验（如 `score *= 1 + 0.05 * recency_rank`），在不破坏高置信词法匹配的前提下打破新旧平局；
  3. 当查询命中上述历史追问词且 `superseded` 记忆存在时，允许带 `[superseded by <effective_date>]` 显式警示标签召回旧状态，兼顾当前态零污染与历史可追溯。

### P2-5 · 在 `fts_tokens` 双写轻量级纯 Go 英文词干（保留 `exact_tokens` 代码符号精确性）
- **根因定位**：[unified_schema.sql](../../core/domain/unified_schema.sql#L331-L342) 为保护代码标识符正确禁用了 SQLite 全局 `porter` 分词器，导致自然语言词形变化（`painted/paint`、`hobbies/hobby`、`visited/visit`）失配。
- **纯 Go 改进方案**：保持 `unified_schema.sql` 与 `exact_tokens` 不变，仅在 [tokenizer.go](../../core/engine/native/internal/lexical/tokenizer.go#L41-L44) 对纯小写英文字母词（不含数字与符号、长度 `≥4`）额外追加一个零依赖 Porter2 词干 token 到 `words`，既零误伤代码符号，又打通英文词形召回。

### P2-6 · 将 `recall.Execute` 的纯名次 RRF 升级为保留原始分差的加权混合融合
- **根因定位**：[recall.go](../../core/gateway/recall/recall.go#L490-L534) `rrfRankConstant=60` 将第 1 名与第 2 名权重压缩为 `1/61` vs `1/62`，使扩展查询命中的宽泛块轻易反超原查询高 BM25 精确命中（LongMemEval `Frac-R@1` 下降 `5.7pp`）。
- **纯 Go 改进方案**：融合时保留每个查询内部的归一化得分比 `normScore = hit.Score / topHitScore`，采用 `0.7 * normRRF + 0.3 * maxWeightedNormScore`，兼收扩展查询的 `R@5` 增益与原查询的 `R@1` 首位精度。

---

## 6. 可复现命令与 `<10s` 定向分层核验表

### 6.1 数据集准备（仅写入 `$TMPDIR`，零仓库改动）

```sh
BENCH_DIR="${TMPDIR%/}/memlane-industry-bench"
mkdir -p "$BENCH_DIR"
curl -fsSL "https://raw.githubusercontent.com/snap-research/locomo/main/data/locomo10.json" -o "$BENCH_DIR/locomo10.json"
curl -fsSL "https://huggingface.co/datasets/xiaowu0162/longmemeval-cleaned/resolve/main/longmemeval_oracle.json" -o "$BENCH_DIR/longmemeval_oracle.json"
```

### 6.2 三档复现命令

| 验证档位 | 执行命令 | 实测耗时 |
| --- | --- | --- |
| **1. 100% 离线确定性自检**（CI 默认执行，防假绿） | `sh scripts/go.sh test ./cmd/memlane -run '^TestIndustryBenchmarkHarnessSelfCheck$' -v -count=1` | `~1.2s` |
| **2. LoCoMo 快速分层核验**（默认单命令 `<10s`，覆盖全部 5 类题与完整 `conv-26` 419 轮会话） | `MEMLANE_BENCH_DATA_DIR="${TMPDIR%/}/memlane-industry-bench" sh scripts/go.sh test ./cmd/memlane -run '^TestIndustryBenchmarkLoCoMo$' -v -count=1` | `~7.8s`（测试体 `4.7s`） |
| **3. LongMemEval 快速分层核验**（默认单命令 `<10s`，覆盖全部 6 类题 + `_abs` + 百会话池 + `state_key` 消融） | `MEMLANE_BENCH_DATA_DIR="${TMPDIR%/}/memlane-industry-bench" sh scripts/go.sh test ./cmd/memlane -run '^TestIndustryBenchmarkLongMemEval$' -v -count=1` | `~8.2s`（测试体 `6.5s`） |
| **4. 全量完整基准重跑**（复现本文第 2–4 节全部全量表格） | `MEMLANE_BENCH_FULL=1 MEMLANE_BENCH_DATA_DIR="${TMPDIR%/}/memlane-industry-bench" sh scripts/go.sh test ./cmd/memlane -run '^TestIndustryBenchmark(LoCoMo\|LongMemEval)$' -v -count=1 -timeout 10m` | LoCoMo `138.4s` + LongMemEval `63.3s` |

### 6.3 默认快速分层核验基准值（`MEMLANE_BENCH_FULL` 未设置，供 `<10s` 快速对账）

- **LoCoMo 快速分层切片**（`conv-26` 全量 19 会话 / 419 轮 / 184 提炼记忆 / 5 概念边；正向 `N=12` 每类各 3 题，对抗 `Cat 5 N=10`）：
  - 轮次级 `Frac-R@1 / R@5 / R@10 / All-R@10 / MRR@10`：组 C0 原始 QA 为 `16.7% / 41.7% / 41.7% / 41.7% / 0.257`（单线程 `p50 ~6.6 ms`）；组 A1 (`chunks`) 与组 A2 (`hybrid`) 均为 **`29.2% / 50.0% / 50.0% / 50.0% / 0.396`**（`chunks` `p50 ~7.7 ms` vs `hybrid` `p50 ~156.4 ms`）；组 C1 扩展词 RRF 为 `37.5% / 50.0% / 50.0% / 50.0% / 0.438`（`p50 ~10.2 ms`）；会话级 `A1/A2` 为 `62.5% / 66.7% / 66.7% / 66.7% / 0.667`。
  - 组 B 生产态 `StrictHookRelevance=true`：正向触发 `100.0%`、对抗题静默率 **`0.0%`**（误注入 `100.0%`，陷阱轮次命中 `40.0%`）。
- **LongMemEval 快速分层切片**（`Total=20`：正向 `N=14` 覆盖全部 6 类且含 2 道当前态 + 2 道历史态 `knowledge-update`，拒答题 `_abs N=6`；填充至 `100` 独立会话 / `595` 组 QA）：
  - `Oracle-Local` 轮次级 `Frac-R@1 / R@5 / R@10 / All-R@10` 为 `36.3% / 76.2% / 96.4% / 92.9%`（单线程 `p50 ~12.5 ms`）；`Haystack-50` 会话级为 `42.9% / 82.1% / 82.1% / 78.6%`（`p50 ~12.6 ms`）；`Haystack-100` 会话级为 `50.0% / 82.1% / 82.1% / 78.6%`（轮次级 `28.6% / 60.7% / 67.9% / 64.3%`，`p50 ~22.9 ms`）；组 C1 扩展词 RRF 会话级为 `54.8% / 82.1% / 83.9% / 78.6%`（`p50 ~29.5 ms`）。
  - 组 B 生产态 `StrictHookRelevance=true`：`_abs` 静默率 **`0.0%`**（误注入 `100.0%`）。
  - 组 C2 `knowledge-update` 消融：原始 QA 与无键 `convention` 的 Top-5 旧事实污染率均为 **`100.0%`**；共享 `state_key` 将污染率降至 **`0.0%`**、`Latest@1 = 100.0%`，同时纯提炼历史追问 `R@5 = 0.0%`、`Hybrid+Raw` 历史追问恢复至 `100.0%`。
