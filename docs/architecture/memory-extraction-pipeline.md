# 记忆提炼拆分、切块与冲突审查设计

本文档记录 Memlane 接入网关与固定版本记忆引擎（Cognee `1.6.7`）在 **自动采集 → 记忆提炼 → 冲突审查** 链路中的实际拆分策略、参数口径、工程动机、调度条件与已知权衡，作为后续性能调优与记忆质量演进的基准说明。LLM 在各阶段的具体角色与执行顺序见 [LLM 在记忆引擎（Cognee）中的角色与执行顺序设计](cognee-llm-roles.md)，术语约定见 [CONTEXT.md](../../CONTEXT.md)，架构红线见 [架构边界契约](boundaries.md)。

> **一句话结论**：Memlane 与 Cognee **不会**把一场完整长对话一次性整段送给 LLM 提取记忆，而是在接入网关按会话合批、Cognee 抽图切块（`512 tokens`）、经验蒸馏截断分批三个环节逐层拆分；同时将高开销的 `review_conflicts`（Stage 8）从提炼热路径剥离，改为系统完全空闲时按项目低频增量批处理。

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

1. **逐轮零 LLM 入库**：宿主钩子在每轮问答结束后逐轮上报 `capture_qa`（以及工具调用 `capture_trace`）。网关在业务库归档原文及投递决定。关闭工具参与时，新工具归档后即完成。对于获准投递的材料，引擎薄壳 [engine_api.py](../../engines/cognee/engine_api.py) 在 `_no_llm_context()` 下调用 `cognee.remember(QAEntry / TraceEntry)`，写入 Cognee 会话缓存（`cache.db`），**不调用 LLM**。
2. **按会话选择提炼时机**。收到 `SessionEnd` 或手动同步请求时，有新增待处理材料即可排队。平时参照 Cognee 官方 Codex 插件的规则，累计 **150 条**后可自动排队，同一项目、数据集、会话距上次确认成功的提炼至少 **24 小时**。成功的手动同步和结束提炼也会开始下一次自动冷却。[官方插件](https://github.com/topoteretes/cognee-integrations/blob/main/integrations/codex/README.md#session-sync-and-watchers) · [调度实现](../../core/domain/capture_batches.go)
   - 一轮已保存问答计一条。工具调用需已获准投递、收到 Cognee 保存回执，且能随已有最终回答一起提炼，才计入门槛。仅在本地归档的工具不计数。
   - Memlane 为收不到结束事件的会话增加兜底。本批首条待提炼问答确认写入后满 **24 小时**即可自动排队，期间新增问答不延后这个期限。自动触发均遵守上述冷却。到期时间和成功回执保存在 SQLite，重启后继续使用。
   - 排队后仍须等待引擎就绪和数据集执行槽。一次回答结束的 `Stop` 负责保存问答。
   - 官方插件也会在提交超时或服务忙时退避。Memlane 保留本地队列的失败处理：已发出但结果未知的批次先核对覆盖回执，确认成功时开始会话冷却。升级前已排队的批次沿用已存的到期时间。
3. **按持久化水位切窗**：触发后，Cognee `1.6.7` 的 `cognee/tasks/memify/extract_user_sessions.py` 仅读取该会话**上次持久化水位（`SESSION_PERSIST_WATERMARK`）之后的新增 QA**，拼接为 `Session ID: ...\n\nQuestion: ...\n\nAnswer: ...` 文本，封装为 **1 份 `SessionPersistWindow` 文档**。因此持续时间较长或轮次较多的会话，会先被按时间/轮次拆成多份独立的窗口文档。

### 2.2 第二层：Cognee `cognify()` 按 `512 tokens` 切块逐块抽图

每份 `SessionPersistWindow` 文档由 `cognee/tasks/memify/cognify_session.py` 调用 `cognee.add()` 与 `cognee.cognify()`：

1. **按段落/句子/词元切块**：默认流水线使用 `TextChunker`（底层 `chunk_by_paragraph` → `chunk_by_sentence` → `chunk_by_word`），由 `cognee/infrastructure/llm/utils.py` 中的 `resolve_chunk_size()` 自动计算单块 token 上限：
   $$\text{max\_chunk\_tokens} = \min(\text{embedding\_engine.max\_completion\_tokens},\ \lfloor\text{llm\_token\_ceiling} / 2\rfloor)$$
2. **当前硬上限为 `512 tokens`**：Memlane 默认本地向量模型固定为 `fastembed` 的 `BAAI/bge-small-zh-v1.5`，在 [first_runtime.go](../../internal/bootstrap/first_runtime.go) 与 [first_install_store.py](../../engines/cognee/first_install_store.py) 中显式配置 `EMBEDDING_MAX_COMPLETION_TOKENS=512`，并由 [runner.py](../../engines/cognee/runner.py) 兼容旧环境键 `EMBEDDING_MAX_TOKENS`。切块时直接用该向量模型的分词器计数。
3. **逐块独立调 LLM 抽图**：`cognee/tasks/graph/extract_graph_from_data.py` 对每个 `DocumentChunk` 分别发起一次 `extract_content_graph(chunk.text, ...)` 并发 LLM 调用，彼此不拼接跨块上下文；摘要阶段默认 `summary_method="from_extraction"`，直接基于抽出的实体关系组装，不额外调用 LLM。

> **结果**：只要一轮问答或一个攒批窗口超过 **512 tokens**，就会被切分成多个 chunk 分别抽图；只有总长 `<= 512 tokens` 且单次触发完的极短会话，才会作为一整块喂给 LLM。

### 2.3 第三层：轨迹上下文提炼与经验蒸馏的截断与分批

在同一次 `improve()` 中，Memlane 通过 `IMPROVE_STAGES_DISABLED='persist_agent_traces'`（[runner.py](../../engines/cognee/runner.py)）关闭冗余原始轨迹图谱化，由以下两个阶段提炼结构化记忆条目（`session_learnings`）：

- **Stage 4 工具证据提炼** 使用固定版 Cognee 的编码模式。引擎从水位后选取已有最终回答的轨迹，按时间从旧到新读取，每窗最多 400 条。窗口按探索、修改、验证等工作阶段及约 120,000 字符的预算拆分。每块携带相关用户请求与最终回答，调用一次 LLM，可接受最多 10 条候选。工具输入摘要最多 200 字符，输出和错误各截取最多 600 字符。整窗成功后推进水位。字符预算与模型实际 token 窗口须分别评估。[编码模式实现](https://github.com/topoteretes/cognee/blob/ec6f40859e5f2df9e7862dde27d580ac3268ed43/cognee/infrastructure/session/coding_unit_extraction.py)
- **Stage 5：`distill_sessions`（蒸馏为正式记忆条目）**（Cognee `cognee/modules/session_distillation/distill.py`、`models.py`）
  - 仅加载通过门槛且未蒸馏的候选条目，以及自最早新候选条目时间点（向前多带 `1` 轮）起的 QA；
  - **字段截断**：单轮 `Question` 截断前 **`1,200` 字符**、`Answer` 截断前 **`1,200` 字符**、`feedback` 截断 **`200` 字符**、候选条目截断 **`280` 字符**；
  - **按块分批**：编码模式每批最多 6 条候选，每批同时附上候选对应的问答。多份提议还可能触发一次重复提议识别；
  - **逐条评审并原子落库**：提议的每条经验各自检索已有相似经验（Top 5）与实体词表（Top 20），逐条调用 Writer/Rejecter LLM（并发上限 `5`）；通过后**每条经验渲染为 1 份独立短文档**（约 100–250 tokens，不含运行日期）再走 `add + cognify`。

### 2.4 关键拆分参数速查表

| 层级 | 负责组件 | 核心参数 | 当前默认值 | 来源位置 |
| --- | --- | --- | --- | --- |
| 会话提炼 | `InboxWorker` | `SessionExtractBatchSize` | 150 条问答与可提炼工具记录 | [daemon.go](../../cmd/memlane/daemon.go) |
| 会话提炼 | `InboxWorker` | `SessionExtractFallback` | 首条待提炼问答确认后 24 小时 | [daemon.go](../../cmd/memlane/daemon.go) |
| 会话提炼 | 会话队列 | `SessionImproveCooldown` | 上次成功后 24 小时，仅约束自动触发 | [capture_batches.go](../../core/domain/capture_batches.go) |
| 抽图切块上限 | Cognee `cognify()` | `EMBEDDING_MAX_COMPLETION_TOKENS` | `512` tokens (`BAAI/bge-small-zh-v1.5`) | [internal/bootstrap/first_runtime.go](../../internal/bootstrap/first_runtime.go) |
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

- **热路径关闭**：常规会话提炼（`mode="sessions"`）调用 `cognee.improve()` 时固定传 `review_conflicts=False`（[engine_api.py](../../engines/cognee/engine_api.py)），直接跳过 Stage 8。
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
- **向量模型层（根治 512 上限）**：在满足离线体积与本机 CPU 性能预算前提下，评估将默认本地 Embedding 模型升级为支持更长输入窗口（如 `2048` / `8192 tokens`）的模型，可从源头同步抬高 `resolve_chunk_size` 并成倍减少切块抽图碎片与调用次数。
- **长远引擎层**：若后续引入或自研新的 `MemoryEngine` 实现，建议将「大窗口语义理解/抽图」与「小粒度向量切片索引」解耦，让抽图面向完整问答回合或语义段落，检索面向细粒度片段并回指同一出处。
