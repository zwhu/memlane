# LLM 在记忆引擎（Cognee）中的角色与执行顺序设计

本文档梳理 Memlane 接入的固定版本记忆引擎（Cognee `1.6.7`）中 **LLM 的全部作用、调用矩阵、精确执行顺序、严格零 LLM 路径**，以及 Memlane 在外置边界对 LLM 调用的治理机制。拆分与切块参数细则见 [记忆提炼拆分、切块与冲突审查设计](memory-extraction-pipeline.md)，模型参数与代理通道见 [有效模型契约](agent-effective-model-contract-20261118.md)，术语定义见 [CONTEXT.md](../../CONTEXT.md)。

> **核心结论**：
> 1. 在 Memlane 现行链路中，LLM **只参与后台异步提炼与空闲冲突审查**，承担 **4 类职责**（图谱抽实体关系、轨迹提炼候选经验、记忆正文筛选与撰写、跨时期冲突裁决）；**自动采集入库、全部召回检索、代码图谱索引与图谱读取均为 0 次 LLM**。
> 2. 会话自动沉淀出的「记忆条目（`session_learnings`）」**确实由 LLM 生成**（由 Writer LLM 撰写正文再经固定模板封装）；而用户或 Agent 明确提交的文档（`kind="document"`）则保留原文，仅用 LLM 抽图。
> 3. 执行顺序**不是先生成记忆**，而是严格按 **「原始对话先切块抽图 → 工具轨迹抽候选 → 两轮 LLM 筛选并撰写记忆文本 → 新记忆文本再抽图入库 → 空闲期做冲突裁决」** 推进；该顺序存在硬性数据依赖。

---

## 1. 全链路 LLM 使用矩阵

| 业务环节 | 入口 / 阶段 | 是否调用 LLM | LLM 承担的职责 / 不调用的原因 |
| --- | --- | --- | --- |
| **自动采集入库** | `POST /ingest` → `remember(QAEntry / TraceEntry)` | **否（0 次）** | 薄壳 [engine_api.py](../../engines/cognee/engine_api.py) 以 `_no_llm_context()` 显式屏蔽 LLM，将获准投递的材料写入会话缓存 `cache.db`。编码模式在之后的 `improve` 阶段处理错误轨迹 |
| **会话提炼 Stage 1** | `feedback_weights` | **否（0 次）** | 纯数值更新已评分图谱节点的反馈权重 |
| **会话提炼 Stage 2** | `persist_session_qa` → `cognify()` | **是** | 对原始对话窗口按 `512 tokens` 切块，**逐块调用 LLM 抽取实体与关系**（默认 `summary_method="from_extraction"`，摘要不额外调 LLM） |
| **会话提炼 Stage 3** | `persist_agent_traces` | **已禁用** | Memlane 在 [runner.py](../../engines/cognee/runner.py) 设为 `IMPROVE_STAGES_DISABLED='persist_agent_traces'`；仅用户主动触发「工具图谱（`mode="tool_graph"`）」时单独走 `cognify()` 抽图 |
| **会话提炼 Stage 4** | `extract_agent_context` | **是** | 编码模式每窗最多 400 条已配对轨迹，每块调用一次 LLM，最多接受 10 条候选 |
| **会话提炼 Stage 5** | `distill_sessions`（Curator → Writer → `cognify()`） | **是（三步）** | ① **Curator LLM** 按批从 QA + 候选提议结论；② **Writer LLM** 逐条查重、裁决并**撰写独立记忆正文**；③ 将新记忆短文档再走 `add + cognify()` **抽图入库** |
| **会话提炼 Stage 6 / 7** | `update_user_preferences` / `build_truth_subspace` | **未开启** | 上游默认 `PERSONALIZATION_ENABLED=false`、`build_truth_subspace=False` |
| **会话提炼 Stage 9** | `global_context_index` | **否（0 次）** | 默认 `method="from_entities"`，按实体确定性统计分桶与摘要 |
| **空闲冲突审查 Stage 8** | `Extract(mode="conflict_review")` → `review_conflicts` | **是** | 系统完全空闲且满足周期条件后，按实体增量打包带日期的事实边，**调用 LLM 判别新旧事实冲突并标记 `superseded`** |
| **显式文档写入** | `POST /ingest(kind="document")` / MCP `remember` → `cognify()` | **仅抽图** | **不改写正文**（原文直接保存），仅用 LLM 对文档切块抽取实体与关系 |
| **代码图谱索引** | `POST /internal/v1/code-index` | **否（0 次）** | 传 `content_type="code", index_vectors=False`，纯本地 AST 静态解析构建代码图谱 |
| **全部记忆召回** | `POST /recall` / `/mcp`（`hybrid`/`graph`/`chunks`/`code`） | **否（0 次）** | `hybrid`/`graph` 固定传 `only_context=True`（跳过生成回答，仅返图谱事实与证据片段）；`chunks` 走本地向量检索；`code` 走图遍历 |
| **只读列表与图谱画布** | `GET /items`、`GET /graph` | **否（0 次）** | 直接读取 SQLite、LanceDB、Ladybug 与目录投影 |

---

## 2. LLM 在 Cognee 中的 4 类核心职责

所有调用均经 Cognee 内部的 `LLMGateway.acreate_structured_output()` 请求结构化 JSON 输出（Memlane 强制 `STRUCTURED_OUTPUT_FRAMEWORK="litellm_native"`，见 [llm_config.py](../../engines/cognee/llm_config.py)）。

### 2.1 职责一：图谱实体与关系抽取（Graph Extraction）

- **触发位置**：Stage 2（原始对话窗口入图）、Stage 5 末尾（新记忆短文档入图）、显式文档入库、按需工具图谱。
- **源码入口**：Cognee `cognee/tasks/graph/extract_graph_from_data.py` → `cognee/infrastructure/llm/extraction/knowledge_graph/extract_content_graph.py`。
- **工作方式**：
  - 输入为单个 `DocumentChunk` 文本（上限 `512 tokens`）及滚动计算的时间归一化提示（`temporal_hints`）；
  - 输出 `KnowledgeGraph` 结构（节点列表 `nodes` + 有向关系边列表 `edges`）；
  - 同一份文档的多个 chunk 并发发起抽图调用，随后由确定性代码合并去重并挂载到 `DocumentChunk` 节点上，写入 Ladybug 与 LanceDB。

### 2.2 职责二：工具轨迹候选经验提炼（Agent Context Extraction）

- **触发位置**：Stage 4（`extract_agent_context`）。
- 固定版编码模式以 `TRACE_EXTRACTION_WATERMARK` 追踪进度。每窗最多 400 条已完成轮次的工具记录，再按工作阶段和约 120,000 字符预算拆块。输入含工具摘要、已有经验及对应轮次的用户请求和最终答复。
- 每块调用一次生成模型，最多接受 10 条候选。成功处理整个窗口后更新水位。短会话可能只调用一次，重复读取或大段日志可能使同一轮被拆成多个请求。[固定版编码提炼实现](https://github.com/topoteretes/cognee/blob/ec6f40859e5f2df9e7862dde27d580ac3268ed43/cognee/infrastructure/session/coding_unit_extraction.py)

### 2.3 职责三：记忆筛选、查重与正文撰写（Session Distillation）

这是**真正生成「记忆文本」的环节**，拆成两轮不同职责的 LLM 调用（源码：`cognee/modules/session_distillation/distill.py`）：

1. **Curator LLM（策展 / 合并提议）**（Prompt：`session_distillation_curator_system.txt`）
   - **输入**：编码模式每批最多 6 条候选，附上各候选对应的问答。产生多份提议时，还可能调用模型识别重复提议；
   - **职责**：筛掉一次性闲聊、临时路径、仅限本轮的琐事；将表达同一规律的多轮对话和候选**合并为 1 条**持久化结论；要求必须有用户表述或候选支撑，不得仅凭助手单方面断言编造；
   - **输出**：`CuratorBatchOutput`，包含 0 到多条 `ProposedLesson(working_statement, member_entry_ids)`。

2. **Writer / Rejecter LLM（评审 / 锚定实体 / 撰写正文）**（Prompt：`session_distillation_writer_system.txt`）
   - **输入（单条提议独立评估）**：
     - `PROPOSED LESSON`：Curator 提议的结论；
     - `MEMBER ENTRIES`：对应的候选支撑条目；
     - `SIMILAR EXISTING LESSONS`：向量检索已有 `session_learnings` 得到的 Top 5 相似旧记忆；
     - `ENTITY GLOSSARY`：向量检索 `Entity_name` 得到的 Top 20 已有图谱实体名。
   - **职责**：
     - 先做准入裁决：若与旧记忆重复（`already_known`）、非持久（`not_durable`）或缺乏证据支撑（`unsupported`），直接拒绝（`accept=false`）；
     - 若通过（`accept=true`），**撰写脱离原会话上下文也能独立读懂的记忆正文** `statement`（要求优先原字使用 `ENTITY GLOSSARY` 中的已有实体名，避免代词与模糊指代）及一句来源场景说明 `why_learned`。
   - **模板落盘**：Cognee 用确定性函数 `render_lesson_document()` 把 LLM 产出拼为独立短 Markdown 文档：
     ```markdown
     # Session learning (session <session_id>)

     <statement> (<why_learned>.)
     ```

### 2.4 职责四：跨时期事实冲突裁决（Conflict Review）

- **触发位置**：空闲批处理 Stage 8（`Extract(mode="conflict_review")`）。
- **源码入口**：Cognee `cognee/tasks/memify/review_conflicts/review_entities.py`（Prompt：`review_conflicts.txt`）。
- **工作方式**：
  - 按持久化水印筛出上次审查后有变更的实体（及上次失败的 `retry_entity_ids`），把每个主体的带日期事实边打包成批次（单次上限 `25` 个主体、`8,000 tokens`）；
  - LLM 逐批判断哪些旧事实与新事实互斥并已被覆盖，返回 `ReviewResponse`，由引擎为过时事实边写入 `superseded` 冲突标记，供后续召回呈现冲突与时效状态。

---

## 3. 精确执行顺序：为什么不是「先生成记忆」？

Cognee `1.6.7` 在 `cognee/modules/improve/registry.py` 中用 `DEFAULT_STAGES` 锁死了 `improve()` 的执行次序（单测 `test_registry_order` 显式保护该顺序）。在 Memlane 的实际配置下，一次完整生命周期的执行顺序如下：

```mermaid
flowchart TD
    S0["① 自动采集入库 (0 LLM)<br/>获准投递的 QA 与工具轨迹写入 cache.db"] --> S1["② Stage 1: feedback_weights (0 LLM)<br/>更新反馈权重"]
    S1 --> S2["③ Stage 2: persist_session_qa (LLM 抽图 · Fatal)<br/>未持久化 QA 拼窗 → 按 512 tokens 切块<br/>→ 逐块 LLM 抽实体与关系入 Ladybug & LanceDB"]
    S2 --> S4["④ Stage 4: extract_agent_context (LLM)<br/>每窗最多 400 条已配对轨迹 → 每块调用一次 LLM"]
    S4 --> S5A["⑤ Stage 5a: distill_sessions · Curator (LLM)<br/>按批读候选 + QA → 合并提议 ProposedLesson"]
    S5A --> S5B["⑥ Stage 5b: distill_sessions · Writer (LLM)<br/>查相似旧记忆 + 查 ③ 入图的实体词表<br/>→ 裁决去重并【生成记忆正文】"]
    S5B --> S5C["⑦ Stage 5c: publish_distilled_lessons (LLM 抽图)<br/>每条新记忆渲染为独立短文档<br/>→ 再跑 add + cognify 抽图入库 (session_learnings)"]
    S5C --> S9["⑧ Stage 9: global_context_index (0 LLM)<br/>按实体刷新全局索引"]
    S9 -. "系统完全空闲<br/>(静默 >=2m 且间隔 >=1h)" .-> S8["⑨ Stage 8: review_conflicts (LLM)<br/>按实体增量审理新旧事实冲突并标 superseded"]
```

### 为什么必须按这个顺序，而不能先生成记忆？

`registry.py` 将上述顺序标注为 **load-bearing（承重依赖）**，核心有三条硬原因：

1. **原文必须先于记忆正文抽图（Stage 2 → Stage 5）**\
   Stage 5 的 Writer LLM 在撰写记忆正文前，会去向量库检索 `Entity_name` 构造 `ENTITY GLOSSARY`，并要求在正文中**原字复用图谱里已存在的实体名称**（verbatim anchoring），这样新生成的记忆才能无缝连接到已有知识图谱，而不裂成同义异名的孤岛。同时，Stage 2 是整条流水线唯一的 `fatal`（数据防丢）阶段：哪怕后面记忆蒸馏失败，原始对话也已经安全持久化并可被召回。
2. **轨迹候选提炼必须先于记忆蒸馏（Stage 4 → Stage 5）**\
   Stage 5（`distill_sessions`）的准入闸门是 `load_distillable_context_entries()`——先检查 `cache_session_context` 里是否存在满足 `净有用度 >= 0` 且 `confidence >= MIN_GATE_CONFIDENCE` 的未蒸馏候选条目；若没有候选，直接返回 `no_gated_entries`（0 次 LLM）。由于 Memlane 采集 QA 时关闭了即时 LLM（`_no_llm_context()`），QA 写入本身不会产生候选条目，Stage 5 可使用 Stage 4 生成的候选，包括按已解决错误归组生成的候选。
   > **实践推论**：在当前机制下，如果一场会话是**纯文字聊天且 0 次工具调用**，它的原始对话会在 Stage 2 正常切块抽图并可被召回，但 Stage 5 会因 `no_gated_entries` 直接退出，**不会生成 `session_learnings` 记忆条目**。
3. **LLM 生成的记忆文本本身只是自然语言，必须再抽一次图（Stage 5b → Stage 5c）**\
   Writer LLM 产出的只是一段简洁的 Markdown 文本，还没有实体节点、关系边与向量索引；必须再走一遍 `add()` + `cognify()`（因为单篇仅 ~115–237 tokens，不会再切块，每条记忆对应 1 次抽图 LLM 调用），它才会成为可被混合召回与图谱遍历命中的一等记忆节点。

---

## 4. 为什么召回与代码图谱可以严格 0 次 LLM？

- **记忆召回（`only_context=True`）**：正在和用户交互的 Coding Agent（Codex、Antigravity、TraeX、pi 等）本身就是强推理大模型。Memlane 在 [engine_api.py](../../engines/cognee/engine_api.py) 中调用 `HYBRID_COMPLETION` / `GRAPH_COMPLETION` 时固定传 `only_context=True`，Cognee 的 `get_retriever_output.py` 在拿到 LanceDB 向量近邻与 Ladybug 图谱多跳子图后直接组装上下文并返回，彻底跳过答案生成 LLM——既把召回延迟压在本地查库级别，又避免重复烧模型额度。
- **自动采集与摘要**：采集路径靠 `_no_llm_context()` 保证毫秒级入队不阻塞宿主；`cognify()` 默认 `summary_method="from_extraction"` 与 `global_context_index` 默认 `method="from_entities"` 均直接复用已抽出的实体关系做确定性汇总，省去冗余摘要 LLM 调用。
- **代码图谱**：基于静态语法树解析（Tree-sitter）构建符号与引用图，检索时沿图邻域扩展，全程无需 LLM。

---

## 5. Memlane 在外置边界对 Cognee LLM 的治理

在不修改任何 Cognee 上游源码（零侵入红线）的前提下，Memlane 薄壳 `engines/cognee/` 在传输与配置边界施加了四项约束：

1. **配置与参数透明透传**：[llm_config.py](../../engines/cognee/llm_config.py) 将运行期唯一生效的生成配置（Agent 模型代理或直连 Provider / Ollama）转换为原生 `LLMConfig`，严守 `ML001–ML003` 不私补默认参数；[handoff.py](../../engines/cognee/handoff.py) 通过 `ContextVar` 实现排空旧任务后的原子热切换。
2. **并发与出口限流**：[capacity.py](../../engines/cognee/capacity.py) 与 [http_policy.py](../../engines/cognee/http_policy.py) 按目标端点的 `max_concurrent_requests` 控制出站 LLM 并发，防止多 chunk 并发抽图打垮本地 Agent 代理或触发上游限流。
3. **无侵入语言注入**：[language_egress.py](../../engines/cognee/language_egress.py) 在出站 HTTP 边界识别蒸馏 Prompt 签名，自动追加输出语言指令（默认简体中文），同时要求保留 JSON 键名、文件路径、命令与代码标识符原文，且禁止仅因翻译已有英文经验而重复写入记忆。
4. **采集零 LLM 物理隔离**：[engine_api.py](../../engines/cognee/engine_api.py) 的 `_no_llm_context()` 在 `ingest` 阶段临时覆盖为空 `LLMConfig`，确保上游即使存在隐式自动分析钩子也绝不在采集热路径触发模型请求。
