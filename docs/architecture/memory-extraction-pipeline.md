# 记忆提炼拆分、切块与冲突审查设计

## 原生引擎的零图谱单趟会话提炼（Unified v31）

当前 Memlane 由 Go 原生引擎执行**单趟零图谱** Pure-Pull 提炼：后台 `InboxWorker` 按批次领取待提炼会话，经 `CompletionProvider`（直连 Provider 或 2A `BridgeDriver` 注册表 + 统一 `FaultClass` 故障分类）调用 `coding_distill.txt`（会话）或 `document_distill.txt`（文档）执行单趟提炼，并内建 **Rejecter-Gate 拒收规则**（直接过滤可从代码现查的 `code_derivable` 与非持久过程噪音 `not_durable`；整窗无合格结论时落 `reviewed_empty` 而不强行产噪）。通过 `source_phrases` 原文逐字核验的草稿会产出非逐字口语检索词 `search_terms`（专门路由至 `search_chunks.synonym_tokens` 辅列，不污染精确词列）；随后引擎构造全证据候选集（`FTS5 Top-8 UNION state_key UNION shared code_anchors`）检索同 `dataset_id` 下 `kind='memory'` 的活跃/陈旧相似候选，全部无候选时零额外模型调用直接提交，存在候选时发起一次全证据三路结构化裁决（`LessonAdjudication`：`keep` / `drop_duplicate` / `supersede`）；最后经 `MemoryPublisher` 在单库事务内原子写入 `memories`（含同键换版与裁决显式换版）、`search_chunks`/`search_fts`（含轨迹增强 `qa` FTS 块，并从 `search_fts` 删除被取代旧记忆的分块）、`ops_records` 组回执与 `messages` 状态，由 `InboxWorker` 的声明式 `DecideSettlement` 决定收件状态结算。以 Agent 读取 `docs/release.md` 后确认「发版前要跑集成测试」为例：

| 要回答的问题 | 哪份数据提供依据 | 当前如何读取或索引 |
| --- | --- | --- |
| 这次工具调用读了什么？ | 已获准归档的工具轨迹包含工具名、参数、宿主返回的内容和状态。读取文件和命令报错都属于 `capture_trace`。自动采集先检查有效设置（`tool_evidence`）与自动处理权限（L1），再跳过低信号调用（L2）。过滤审计只反映已通过入库判断的候选。 | 网关可按会话分页或按归档 ID 经 L3 `read_archive` 读消息；同时入库的 `qa` FTS 块会自动拼入同轮关键工具轨迹摘要（轨迹增强 `qa` 块），支持 L2 兜底检索。 |
| 这个项目发版前要求什么？ | 后台从会话中通过 Rejecter-Gate 提炼出高信噪比可复用结论，无合格经验时落 `reviewed_empty`。 | 提炼时工具轨迹以包含路径、命令或报错等可用字段的摘要进入窗口；生成的记忆文档按标题、正文、核验后 `source_phrases` 与口语 `search_terms`（写入 `synonym_tokens`）建立统一 7 列加权 `search_fts` FTS5 索引。 |
| 旧约定被推翻后如何不毒化召回？ | 全证据三路裁决（`keep` / `drop_duplicate` / `supersede`）对比新草稿与 `FTS5 Top-8 UNION state_key UNION shared code_anchors` 候选。 | 被 `supersede` 的旧记忆在同一 `MemoryPublisher` 事务内删除其 `search_chunks`/`search_fts` 索引、仅保留 `memories` 历史正文供「遗忘盒子」只读查阅；L2 兜底命中对应 `raw_qa` 时附 `superseded_memory_exists` 防毒化标记。 |

[归档读取](../../core/gateway/raw_archive.go) · [原生写入](../../core/engine/native/engine.go) · [补全提供方](../../core/engine/native/completion_provider.go) · [桥接驱动](../../kit/agents/bridge/drivers.go) · [故障分类](../../kit/agents/bridge/fault.go) · [工具摘要](../../core/engine/native/turns.go) · [会话提炼提示词](../../core/engine/native/prompts/coding_distill.txt) · [文档提炼提示词](../../core/engine/native/prompts/document_distill.txt) · [裁决提示词](../../core/engine/native/prompts/lesson_adjudicate.txt) · [提炼校验与提交](../../core/engine/native/extract.go) · [全证据裁决](../../core/engine/native/adjudicate.go) · [声明式结算](../../core/gateway/inbox_worker.go)

**何时进入提炼队列。** 宿主报告 `SessionEnd`、触发手动单条「提炼这条问答」或显式 MCP `remember` 时立即排队提炼。未收到 `SessionEnd` 的会话采用「空闲防抖 + 长会话双兜底」：同会话连续静默 **30 分钟**无新问答与工具轨迹时整批提炼（持续对话或运行工具期间自动顺延）；若持续活跃，同会话未提炼自动问答累计满 **12 轮**（不计工具轨迹条数）或距首条待提炼问答满 **2 小时**即先切批提炼。失败退避（`retry_backoff`）与已手动触发条目不受防抖或启动收口影响；后台启动时对超过当前策略的存量等待问答幂等收紧到期时间。全流程单趟零图谱执行，不再构造知识图谱。[默认参数](../../cmd/memlane/daemon.go) · [批次调度](../../core/domain/unified_gateway.go) · [提炼执行](../../core/engine/native/extract.go)

**如何有界领取。** 同一数据集同一时间运行一个会话切片，4 个收件 Worker 中保留 1 个快采集槽。同一项目、数据集、会话内，较早批次只要仍有等待、在途或尚未核对的成员，便继续阻断后继。本批仍有未决成员且部分成员已知失败时，先处理本批失败。全批已进入失败终态后，后续批次可以领取，原失败仍可手动重试。候选按大小分三档，小档至多 4 轮、20 条、24 KiB，中档在单片预算内，其余进大档。首片从就绪入队起等满 15 分钟优先，续片从上一片推进起等满 5 分钟优先，老化候选按等待起点排序。

**如何恢复未完成的小组。** 同一领取批次内，原生引擎逐组校验并经 `MemoryPublisher` 在单库事务内原子提交，提交后即可浏览与召回。明确的模型输出错误可以自动纠正一次；达到上限后，由手动重试复用已提交小组回执并仅恢复未完成小组。进程重启后，先凭确切的原尝试和成员核对是否已经提交，再决定是否进入手动重试。[分提交与重试契约](boundaries.md#42-采集消息的存储与调度)

每片默认 16 轮、48 条、48 KiB UTF-8 载荷。把一轮问答及其新绑定和恢复后仍有归属的工具轨迹一起计入，首个超大轮次可以独占一片。新问答进入新批，旧批续片可继续排空，单片失败后此前已经提交的切片仍可用。 [领取与恢复](../../core/domain/unified_extraction.go) · [收件 Worker](../../core/gateway/inbox_worker.go)

**来源短语与口语同义词如何进入 FTS5。** 模型为结论提交的 `source_phrases` 写入前须核对属于本窗口与本条结论并按角色逐字匹配原文，核验通过后写入 `phrase_exact_tokens` / `phrase_fts_tokens`；非逐字口语/双语检索词 `search_terms` 专门路由至 `search_chunks.synonym_tokens`（BM25 权重 `0.8`，不污染精确词与正文列），既提升 L2 口语改写召回率，又保持 L1 严格快查精确度。[来源核验](../../core/engine/native/source_phrases.go) · [索引写入](../../core/engine/native/v30_search_index.go)

**记忆如何换版。** 窗口草稿通过 Rejecter-Gate 与 `source_phrases` 原文逐字核验后，若本窗存在有效草稿，引擎对每条草稿在同 `dataset_id` 内构造全证据候选集（`FTS5 Top-8 UNION state_key UNION shared code_anchors`）检索 `kind='memory'` 的活跃（`active`）或陈旧（`stale`）相似旧条目；若全部草稿均无候选则零额外模型调用直接提交，否则发起一次三路结构化裁决（`LessonAdjudication`：`keep` / `drop_duplicate` / `supersede`）。换版覆盖两条路径：① 同一数据集、同一 `lesson_type` 且相同 `state_key` 的记录按 `effective_date` 自动选择当前版本（同日新写入胜出）；② 全证据裁决对候选白名单内的同数据集 `kind='memory'` 旧条目（且候选生效日期不晚于本窗口日期），可在同一 `MemoryPublisher` 事务内显式标为 `superseded`，覆盖跨 `lesson_type` 或无 `state_key` 的状态演化（如 `pitfall` 未修复 → `state`/`change` 已修复）。上述换版均在同一事务内从 `search_chunks`/`search_fts` 删除被取代的旧索引块，并保留 `memories` 中的 `superseded_by_id` 替代链与旧正文供遗忘盒子查阅及 `RestoreForgottenMemory` 恢复；用户直写记忆（`direct`）与通用记忆（`common`）不参与自动下架。裁决若发生结构化输出校验失败，则记录诊断并安全回退保留已核验草稿。`ExtractModeConflictReview` 已退役。[记忆换版](../../core/engine/native/extract.go) · [全证据裁决](../../core/engine/native/adjudicate.go) · [遗忘与恢复](../../core/domain/unified_forgotten.go)

**三层检索如何衔接（L1 / L2 / L3）。** 原生检索统一基于 7 列加权 `search_fts`（BM25 `10.0/5.0/8.0/3.0/6.0/3.0/0.8`）：L1 首轮 Hook 走严格词法探针（`StrictHookRelevance` + 强项目锚点门控，普通编码轮次 0-token 静默）；L2 主动 MCP `recall` 通过主 `query` + `0–4` 条口语/双语/符号 `queries` 加权 RRF 融合检索活跃记忆与预留的 `raw_qa` 兜底槽位；L3 `read_archive` 按 L1/L2 返回的 `session_id` / `entry_ids` 深读原始会话与工具轨迹。[查询编译](../../core/engine/native/fts_query.go) · [检索编排](../../core/engine/native/v30_search.go) · [引擎边界](boundaries.md#4-可替换记忆引擎接口边界memoryengine) · [单库引擎回归](../../core/engine/native/v30_engine_test.go)

宿主触发及返回内容见 [Hook 与 MCP](mcp.md#三层会话检索与上下文注入l1--l2--l3)。当前索引范围与提炼标准见 [Roadmap](../product/roadmap.md#本期检索精简待办2026-12-03)。

## 历史对照 · Cognee 1.6.7

以下编号章节记录 Memlane 曾接入 Cognee 1.6.7 时的实现、测量与权衡（历史 Cognee 引擎与独立模型角色说明文档均已退役）。512 token 抽图块、分阶段蒸馏和旧库统计均按该版本阅读。旧适配器源码可按 Git 提交 `44eb7c03` 中的路径查阅。

---

## 1. 全景流转

```mermaid
flowchart TD
    A["宿主 Agent 每轮问答 / 工具调用<br/>(memlane hook / pi / mcp)"] --> B["接入网关 POST /ingest<br/>本地归档问答、工具与投递策略"]
    B --> R["桌面可立即回看原文"]
    B -->|获准投递的材料| C["快速入库通道 (Fast Lane)<br/>_no_llm_context() 零 LLM 写入 Cognee 会话缓存"]
    C --> D{"按会话排队<br/>结束或手动 / 满 150 条 / 首条 QA 等待 24h<br/>自动提炼距上次成功至少 24h"}
    D --> E["触发 Extract(mode=sessions, session_ids)<br/>调用 cognee.improve(review_conflicts=False)"]

    E --> F["Stage 2: persist_session_qa<br/>拉取水位后新增 QA → 1 份 SessionPersistWindow"]
    F --> G["cognify() + TextChunker<br/>按 512 tokens 切分为多个 DocumentChunk"]
    G --> H["逐块并发调用 LLM 抽图<br/>extract_content_graph(chunk.text) → Ladybug + LanceDB"]

    E --> I["Stage 4: extract_agent_context<br/>按已完成轮次配对，每窗最多 400 条轨迹 → 按阶段和字符预算分块"]
    I --> J["Stage 5: distill_sessions<br/>每 6 条候选携带所属问答进入一批 Curator → 逐条 Writer → 独立短文档入图"]

    H --> K["打项目内存脏标 markConflictReviewDirty"]
    J --> K
    K --> L{"系统完全空闲?<br/>无常规队列 + 静默 >=2m + 间隔 >=1h"}
    L -- 是 --> M["触发 Extract(mode=conflict_review)<br/>仅跑 Cognee Stage 8 实体增量冲突审查"]
```

---

## 2. 三层拆分机制详解

### 2.1 第一层：接入网关按会话合批（会话 → 多份窗口文档）

1. **逐轮零 LLM 入库**：宿主钩子在每轮问答结束后逐轮上报 `capture_qa`（以及工具调用 `capture_trace`）。网关在业务库归档原文及投递决定。关闭工具参与时，新工具归档后即完成。对于获准投递的材料，引擎薄壳 `engines/cognee/engine_api.py` 在 `_no_llm_context()` 下调用 `cognee.remember(QAEntry / TraceEntry)`，写入 Cognee 会话缓存（`cache.db`），**不调用 LLM**。
2. **按会话选择提炼时机**。收到 `SessionEnd` 或手动同步请求时，有新增待处理材料即可排队。平时参照 Cognee 官方 Codex 插件的规则，累计 **150 条**后可自动排队，同一项目、数据集、会话距上次确认成功的提炼至少 **24 小时**。成功的手动同步和结束提炼也会开始下一次自动冷却。[官方插件](https://github.com/topoteretes/cognee-integrations/blob/main/integrations/codex/README.md#session-sync-and-watchers) · [调度实现](../../core/domain/unified_extraction.go)
   - 一轮已保存问答计一条。工具调用需已获准投递、收到 Cognee 保存回执，且能随已有最终回答一起提炼，才计入门槛。仅在本地归档的工具不计数。
   - Memlane 为收不到结束事件的会话增加兜底。本批首条待提炼问答确认写入后满 **24 小时**即可自动排队，期间新增问答不延后这个期限。自动触发均遵守上述冷却。到期时间和成功回执保存在 SQLite，重启后继续使用。
   - 排队后仍须等待引擎就绪和数据集执行槽。一次回答结束的 `Stop` 负责保存问答。
   - 官方插件也会在提交超时或服务忙时退避。Memlane 保留本地队列的失败处理：已发出但结果未知的批次先核对覆盖回执，确认成功时开始会话冷却。升级前已排队的批次沿用已存的到期时间。
3. **按持久化水位切窗**：触发后，Cognee `1.6.7` 的 `cognee/tasks/memify/extract_user_sessions.py` 仅读取该会话**上次持久化水位（`SESSION_PERSIST_WATERMARK`）之后的新增 QA**，拼接为 `Session ID: ...\n\nQuestion: ...\n\nAnswer: ...` 文本，封装为 **1 份 `SessionPersistWindow` 文档**。因此持续时间较长或轮次较多的会话，会先被按时间/轮次拆成多份独立的窗口文档。

### 2.2 第二层：Cognee `cognify()` 按 `512 tokens` 切块逐块抽图

每份 `SessionPersistWindow` 文档由 `cognee/tasks/memify/cognify_session.py` 调用 `cognee.add()` 与 `cognee.cognify()`：

1. **按段落/句子/词元切块**：默认流水线使用 `TextChunker`（底层 `chunk_by_paragraph` → `chunk_by_sentence` → `chunk_by_word`），由 `cognee/infrastructure/llm/utils.py` 中的 `resolve_chunk_size()` 自动计算单块 token 上限：
   $$\text{max\_chunk\_tokens} = \min(\text{embedding\_engine.max\_completion\_tokens},\ \lfloor\text{llm\_token\_ceiling} / 2\rfloor)$$
2. **历史抽图块上限为 512 tokens。** 当时使用 `bge-small-zh-v1.5` 的分词器计数。
3. **逐块独立调 LLM 抽图**：`cognee/tasks/graph/extract_graph_from_data.py` 对每个 `DocumentChunk` 分别发起一次 `extract_content_graph(chunk.text, ...)` 并发 LLM 调用，彼此不拼接跨块上下文；摘要阶段默认 `summary_method="from_extraction"`，直接基于抽出的实体关系组装，不额外调用 LLM。

> **结果**：只要一轮问答或一个攒批窗口超过 **512 tokens**，就会被切分成多个 chunk 分别抽图；只有总长 `<= 512 tokens` 且单次触发完的极短会话，才会作为一整块喂给 LLM。

### 2.3 第三层：轨迹上下文提炼与经验蒸馏的截断与分批

在同一次 `improve()` 中，Memlane 通过 `IMPROVE_STAGES_DISABLED='persist_agent_traces'`（`engines/cognee/runner.py`）关闭冗余原始轨迹图谱化，由以下两个阶段提炼结构化记忆条目（`session_learnings`）：

- **Stage 4 工具证据提炼** 使用固定版 Cognee 的编码模式。引擎从水位后选取已有最终回答的轨迹，按时间从旧到新读取，每窗最多 400 条。窗口按探索、修改、验证等工作阶段及约 120,000 字符的预算拆分。每块携带相关用户请求与最终回答，调用一次 LLM，可接受最多 10 条候选。工具输入摘要最多 200 字符，输出和错误各截取最多 600 字符。整窗成功后推进水位。字符预算与模型实际 token 窗口须分别评估。[编码模式实现](https://github.com/topoteretes/cognee/blob/ec6f40859e5f2df9e7862dde27d580ac3268ed43/cognee/infrastructure/session/coding_unit_extraction.py)
- **Stage 5：`distill_sessions`（蒸馏为正式记忆条目）**（Cognee `cognee/modules/session_distillation/distill.py`、`models.py`）
  - 仅加载通过门槛且未蒸馏的候选条目，以及自最早新候选条目时间点（向前多带 `1` 轮）起的 QA；
  - **字段截断**：单轮 `Question` 截断前 **`1,200` 字符**、`Answer` 截断前 **`1,200` 字符**、`feedback` 截断 **`200` 字符**、候选条目截断 **`280` 字符**；
  - **按块分批**：编码模式每批最多 6 条候选，每批同时附上候选对应的问答。多份提议还可能触发一次重复提议识别；
  - **逐条评审并原子落库**：提议的每条经验各自检索已有相似经验（Top 5）与实体词表（Top 20），逐条调用 Writer/Rejecter LLM（并发上限 `5`）；通过后**每条经验渲染为 1 份独立短文档**（约 100–250 tokens，不含运行日期）再走 `add + cognify`。

### 2.4 关键拆分参数速查表

| 层级 | 负责组件 | 核心参数 | 当前默认值 | 来源位置 |
| --- | --- | --- | --- | --- |
| 会话提炼 | `InboxWorker` | `SessionExtractBatchSize` | 150 条问答与可提炼工具轨迹 | [daemon.go](../../cmd/memlane/daemon.go) |
| 会话提炼 | `InboxWorker` | `SessionExtractFallback` | 首条待提炼问答确认后 24 小时 | [daemon.go](../../cmd/memlane/daemon.go) |
| 会话提炼 | 会话队列 | `SessionImproveCooldown` | 上次成功后 24 小时，仅约束自动触发 | [unified_extraction.go](../../core/domain/unified_extraction.go) |
| 抽图切块上限 | Cognee `cognify()` | 历史固定值 | 512 tokens | 固定版 Cognee |
| 轨迹候选提炼 | Cognee Stage 4 | `TRACE_WINDOW_SIZE` / `MAX_INPUT_CHARS` / 输出与错误截取 | 400 条 / 120,000 字符 / 各 600 字符 | Cognee `coding_unit_extraction.py` |
| 经验蒸馏分批 | Cognee Stage 5 | `CURATOR_BLOCKS_PER_BATCH` / QA 截断 / 候选截断 | `6` 块 / `1,200` 字符 / `280` 字符 | Cognee `session_distillation/models.py` |
| 空闲冲突审查 | `InboxWorker` | `ConflictReviewIdleDelay` / `ConflictReviewInterval` | `2m` / `1h` | [core/gateway/inbox_worker.go](../../core/gateway/inbox_worker.go) |

---

## 3. 设计动机：为什么这样拆分？

三层拆分并非单一顶层偏好，而是由各自环节的工程硬约束共同决定：

### 3.1 为什么网关不“逐轮提炼”，也不“等整场会话结束”？

2026-12-01 11:25 回看日常库最近 24 小时，20 个会话共 95 轮问答，成功提炼 57 批，其中 43 批只含一轮问答（75%，可同时含工具记录）。当时静默 60 秒即可触发，用户阅读回答期间便可能启动一次提炼。12 月 1 日调整了触发时机，原始问答仍逐轮写入。以上为调整前的观测。

- **避免逐轮提炼压垮图库**：每次 `improve()` 都会触发 Ladybug 图库事务与 `CHECKPOINT` 刷盘。此前逐轮触发导致高频 CHECKPOINT 风暴，甚至引发 Ladybug WAL 损坏（对应 `00d163e` 修复与 [inbox_worker.go](../../core/gateway/inbox_worker.go) 中的短冷却保护）。将连续多轮合并为单次窗口提炼，可显著降低写锁竞争与刷盘开销。
- **避免死等会话结束造成召回空窗**：程序员的 Coding Agent 会话经常持续数小时不关闭，或因进程异常退出而根本不发 `SessionEnd`。若只等会话结束才提炼，当天已敲定的设计决策和踩坑无法及时进入记忆，且几十轮积压在末尾一次性提炼时，任意一次断流或模型切换都会放大重试代价。
- **让同一段讨论一起提炼**。短暂停顿时先保存原文。长会话靠材料累计触发。持续打开、材料较少的会话靠固定期限触发。跨 Agent 交接时可以手动同步。

### 3.2 为什么 LLM 上下文很大，抽图仍按 `512 tokens` 切块？

1. **上游引擎将「向量块 = 抽图块 = 溯源块」三合一**：Cognee `cognify()` 只切一次 `DocumentChunk`，同一块同时承担 LanceDB 向量化、LLM 抽图和图谱边出处引用，未将检索粒度与 LLM 理解窗口解耦。
2. **防止向量化静默截断**：Memlane 选用 `BAAI/bge-small-zh-v1.5` 是为兼顾纯离线体积（约 `91 MiB`）、本机 CPU 速度与中文效果，但其模型上限为 `512 tokens`。若 `DocumentChunk` 大于 `512 tokens`，超出部分在向量编码时会被静默丢弃导致检索盲区（Cognee `input_limit.py` 与提交 `d080fa9` 专门收口了该约束）。
3. **保证结构化输出稳定、并发与增量更新**：大文档整篇输入容易导致实体遗漏或 JSON 输出触顶截断；分块后可在 `extract_graph_from_data` 内并发抽图，并复用 Cognee 的 `diff_region_policy` 支持按 chunk 哈希做增量更新。

### 3.3 为什么经验蒸馏还要截断与分批？

1. **可控的 Prompt 预算**：编程对话常夹杂整屏 diff 与终端日志。单轮问答各截 `1,200` 字符、每 `6` 块一批（总计约 `<= 16,000` 字符），确保云端模型与本地小模型（如 Ollama）均不易超时或输出畸形结构化数据。
2. **按批容错续传**：`distill_sessions` 仅封存成功完成 Curator 调用的批次对应条目；失败批次留在水位之外等待下次重试，避免单次断流作废整场会话提炼。
3. **原子化的记忆条目**：每条通过审核的经验渲染为独立短文档（均 `< 512 tokens`，不再二次切块）且不含运行日期，既成为图谱与界面里独立可寻址、可删除的单元，又能在重跑时靠内容哈希自动去重。

---

## 4. `review_conflicts`（冲突审查）的解耦与调度设计

### 4.1 为什么剥离出热路径？

`review_conflicts`（Cognee Stage 8）需要对受影响实体的跨时期事实做串行/高耗时 LLM 判别，放在每次会话提炼热路径里会显著拖慢入库吞吐并造成队列积压。因此在提交 `d080fa9` 后，热路径与空闲冲突审查彻底分离：

- **热路径关闭**：常规会话提炼（`mode="sessions"`）调用 `cognee.improve()` 时固定传 `review_conflicts=False`（`engines/cognee/engine_api.py`），直接跳过 Stage 8。
- **写入打脏标**：每当某项目（dataset）完成一次 QA 会话提取后，[inbox_worker.go](../../core/gateway/inbox_worker.go) 调用 `markConflictReviewDirty(datasetID)`，在内存中为该项目置 `dirty=true` 并更新 `dirtyGen`、`lastDirtyAt`。

### 4.2 触发条件（全部满足才执行）

守护进程默认开启空闲冲突审查（[daemon.go](../../cmd/memlane/daemon.go)）：`ConflictReviewIdleDelay = 2m`、`ConflictReviewInterval = 1h`。调度循环在 [inbox_worker.go](../../core/gateway/inbox_worker.go) 中按 `dirtySince` 先后选取项目，须同时满足：

1. **全队列彻底空闲**：`hasClaimableRegularWork` 为 `false`，即消息表 `capture_messages` 没有待写入消息和到期的会话提炼批次、无待发布 `catalog_publish_state`；
2. **资源与模型就绪**：存在空闲重任务槽、不在全局提取退避期、守护进程未在停止、且当前提炼模型校验通过；
3. **目标项目静默满 `2 分钟`**：距该项目最后一次 `lastDirtyAt` 已满 `2m`，且该项目当前无在途 ingest/extract，也不在短冷却期内；
4. **周期节流满 `1 小时`**：该项目首次审查，或距上次 `lastConflictReviewAt` 已满 `1h`。

### 4.3 执行范围、失败退避与重启边界

- **仅跑 Stage 8**：触发时网关发送 `mode="conflict_review"`，引擎薄壳调用 `improve(dataset=..., session_ids=None, review_conflicts=True, build_global_context_index=False)`，跳过全部 7 个会话阶段与全局上下文索引，仅开放 `review_conflicts`。
- **按实体增量扫描**：Cognee `cognee/modules/improve/review_conflicts.py` 读取该 dataset 的持久化水印，仅审查「上次审查开始时间之后有写入变更的实体（`get_touched_entity_ids`）」与「上次审查失败记下的 `retry_entity_ids`」（单次最多携带 500 个重试实体；仅在首次无水印时全量扫一次）。
- **失败仅局部退避**：
  - 遇到模型未就绪或切换中等可重试暂停时，仅对该项目做 `1s → 15s` 局部指数退避；
  - 遇到执行报错或部分实体失败（`entities_failed > 0` 触发 `503 official_extract_failed`）时，**保留脏标**并将 `lastConflictReviewAt` 推迟至下个周期（`1h` 后重试），不触发全局提取退避、不拖累正常会话提炼。
- **守护进程重启边界**：网关的 `conflictReviews` 脏标仅驻留内存。若进程在两次审查间隔内重启，重启后不会立即自动补跑；待该项目下一次有新会话提炼重新打脏并进入空闲窗口时，Cognee 会借助持久化水印将重启前遗留的变更实体一并纳入审查。

---

## 5. 实测现象、已知代价与后续演进方向

### 5.1 本机日常库实测特征（2026-11-29 只读快照）

对本机日常库 `.local/daily/official-store` 做只读统计，直观反映了上述三层拆分的真实落库形态：

- **第一层分段**：`173` 个已持久化会话共落盘 `453` 份 `user_sessions_from_cache` 窗口文档，其中 `47` 个会话被拆成 `>= 2` 份窗口文档（单会话最高 `110` 轮 QA 被拆成 `24` 份）。
- **第二层切块**：`453` 份窗口文档中，`349` 份超过 `512 tokens`（占比 **77%**，最大单份达 `62,370 tokens`），进入 `cognify()` 后均被二次切分为多个 chunk 逐块抽图；仅 `101` 份 `<= 512 tokens` 保持单块。
- **第三层蒸馏**：`session_learnings` 单篇记忆文档稳定落在 `115–237 tokens`（`0` 篇超 `512`），全部以单块原子入图。

### 5.2 已知代价

1. **512 token 切块导致抽图语境割裂**：中英代码混合场景下 `512 tokens` 仅约数百字，极易出现「问题在前一块、结论在后一块」，抽图 LLM 缺乏跨块前文主语与条件，产生碎片化或指代不明的实体边。
2. **超长窗口文档放大 LLM 调用次数**：单份数万 token 的窗口文档按 `512 tokens` 切分会产生上百次独立抽图调用，显著拉长单次 `improve()` 耗时并消耗模型额度。
3. **跨窗方案反转延迟消解**：若上一批讨论的结论在下一批被推翻，两段分属不同窗口文档，需等待后续空闲期 `review_conflicts` 异步纠偏，难以在提取当下一次性消解。
4. **重启后脏标丢失**：在高频重启开发场景下，冲突审查可能被顺延到下一次有新会话写入且空闲的窗口才补齐。

### 5.3 后续演进杠杆（备选方向）

- **低侵入参数层（不改上游）**：调大网关 `SessionExtractBatchSize` 或延长 `SessionExtractFallback` 可减少第一层窗口切分，但无法消除 `512 tokens` 第二层切块；若需确保重启后不漏审冲突，可将 `conflictReviews` 脏标持久化到 `memlane.sqlite3`。

- **长远引擎层**：当时曾规划引入新的 `MemoryEngine` 实现，建议将「大窗口语义理解/抽图」与「小粒度向量切片索引」解耦，让抽图面向完整问答回合或语义段落，检索面向细粒度片段并回指同一出处。
