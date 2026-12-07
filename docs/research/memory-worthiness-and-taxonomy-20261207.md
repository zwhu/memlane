# 什么值得记、记成什么类型，以及 LLM 之外的质量护栏

核查时间：2026-12-07（Asia/Shanghai）。对象是 Cognee、Mem0 和 Supermemory 的“记忆价值判定”（Memory Worthiness / Admission Control）与记忆类型体系，并简要对照 Letta、Zep/Graphiti 和 Hindsight。随后按生命周期梳理 LLM 之外的确定性手段，给出 Memlane 在纯 Go 单二进制、零 Python 约束下的落地优先级。

证据分三级：**已核实**指读过固定提交的源码或官方文档原文；**推断**指由源码结构推出、未实际运行；**未验证**指只有厂商文档描述，无法看到实现。

## 0. 结论

1. **三家都把“值不值得记”交给 LLM 提示词，差别在提示词外面包了多少确定性逻辑。**
   - Cognee 的编码模式最重：先用置信度和反馈门筛选会话条目，再从失败与修复轨迹确定性地生成 pitfall 候选。随后由 Curator 提议、Writer 逐条接受或拒绝，最后按证据规则纠正类型。
   - Mem0 V3 偏向召回：只做 ADD，提示词明写“When in doubt, extract”。去重靠 MD5 精确匹配，外加 Top-10 向量检索作为提示词里的参考。
   - Supermemory 的记忆引擎闭源。可控的只有 `organizationalContext` 和 `supportingContext` 两段提示词；官方 Claude Code 插件默认丢弃全部工具轨迹，另有一个默认关闭的关键词信号门。
2. **Memlane 的 7 类 `lesson_type` 并非自创，而是逐字沿用了 Cognee 编码模式的类型集合。** 这套类型与 Mem0 的领域类别、Supermemory 的生命周期类型属于不同设计轴。Memlane 和 Cognee 用类型驱动生命周期：`state` 和 `pitfall` 带 `state_key`，同键记录互相替换；Mem0 的类别只用于过滤。
3. **Memlane 已领先的确定性护栏**：
   - 写入时逐字核验来源短语，三家都没有这一步；
   - 用 Git blob 判断代码锚点是否失效；
   - `tracepolicy` 按精确 argv 判定只读命令；
   - 全部写入在单个事务内原子提交。
4. **Memlane 移植 Cognee 时丢掉了三道确定性护栏**：
   - 提示词保留了 `ENTITY GLOSSARY` 和 `SIMILAR EXISTING LESSONS` 两个标题，但内容传空，模型无从判断“已知”，去重只剩内容哈希精确匹配和 `state_key`；
   - 没有移植 fail→fix 重复错误分组；
   - 没有移植“无失败轨迹的 pitfall 降级为 change”的规则。

   日常库只读实测：37 条有效 pitfall 中只有 6 条引用过任何工具轨迹。
5. **非 LLM 手段的边界**：能判断“有没有证据”“是不是新内容”“是否仍然有效”，不能判断“下次任务是否用得上”。它们适合作为门槛、权重和反馈，不能取代 LLM 的价值判断。
6. **建议优先补三项**（详见第 5 节）：
   - P0-1（已定案）：弃用写前整窗 FTS 主路与词元 Jaccard 硬删门，改为「写后草稿 `Title + SearchTerms` Top-5 检索 + 轻量 LLM 裁决（`keep` / `drop_duplicate` / `supersede`）+ 候选白名单跨分类显式换版」；
   - P0-2：用 Go 移植 fail→fix 状态机，生成确定性的 pitfall 键；
   - P1（已实现）：记录锚点采纳反馈并核对 L2 宿主工具名。

## 1. 证据范围

| 对象 | 固定版本 | 读到的内容 |
| --- | --- | --- |
| Memlane | 本仓 `26551fd9` | [提炼提示词](../../core/engine/native/prompts/coding_distill_and_graph.txt) · [提炼与提交](../../core/engine/native/extract.go) · [结论过滤](../../core/engine/native/session_output.go) · [来源核验](../../core/engine/native/source_phrases.go) · [切窗](../../core/engine/native/turns.go) · [L1/L2 入库门](../../core/gateway/tracepolicy/admission.go) · [锚点核验](../../core/gateway/anchor_checker.go) · [召回计数](../../core/domain/recall.go) |
| Cognee | `ec6f4085`（Memlane 原生引擎的上游基线，见 [NOTICE](../../core/engine/native/prompts/NOTICE)） | 编码模式的 Curator / Writer 提示词、`session_distillation`、`coding_unit_extraction`、会话上下文模型、默认 `KnowledgeGraph` 与本体解析模块 |
| Mem0 | `cae3d8cd`（核查时的 `main` HEAD） | `mem0/configs/prompts.py`、`mem0/memory/main.py`、`mem0/utils/entity_extraction.py`、Codex 插件 `memory_core.py` |
| Supermemory | 文档 v5 · `claude-supermemory@90b536a4` | 官方概念文档（工作原理、图记忆、定制、推断复核、画像分桶）与官方 Claude Code 插件源码。引擎本体闭源 |
| Graphiti | `736cc2a1` | `graphiti_core/edges.py`、`utils/maintenance/dedup_helpers.py` |
| Hindsight / Letta | 官方文档 | Hindsight `llms.txt` 与本仓[早期审计](hindsight-vs-memlane-20261117.md)；Letta 仅到文档级 |

日常库实测为只读聚合查询，对象是 `~/.memlane/library-native/memlane.sqlite3`（Unified v30）。库在 2026-12-06 09:32Z–17:11Z 之间写入，共 8 个会话、125 条记忆，以 Antigravity 多 Agent 协作会话为主。**样本小且不具代表性**，这里只用来证明“存在”或“不存在”，不作比例外推。

## 2. 第一问（a）：各家如何决定“该不该记”

### 2.1 Cognee（编码模式）：多道门加两段 LLM

**已核实流水线：**

1. **会话上下文门**。会话条目按 section 存放：问答类为 `goals / rules / preferences / lessons_learned`，Agent 类为 `tool_rules / workflow_state / success_patterns / failure_lessons / environment_facts`。只有置信度不低于 `GATE_CONFIDENCE = 0.75`、且净有用度（helpful 减 harmful）不为负的条目可以进入蒸馏。[会话上下文模型](https://github.com/topoteretes/cognee/blob/ec6f40859e5f2df9e7862dde27d580ac3268ed43/cognee/infrastructure/session/session_context_models.py#L17-L52) · [蒸馏门](https://github.com/topoteretes/cognee/blob/ec6f40859e5f2df9e7862dde27d580ac3268ed43/cognee/modules/session_distillation/distill.py#L236-L243)
2. **确定性 fail→fix 候选**。`group_repeated_errors` 把失败轨迹按“工具名 + 规范化后的首行报错”分组。只有失败两次以上，或失败一次后有成功调用改了同一文件、或重跑了同一程序与目标，这一组才算数。每个已修复的组直接生成一条置信度 0.9 的 `failure_lessons` 候选，并带上确定性键 `pitfall:<tool>:<slug>[:<qualifier>]`。这一步不调用 LLM。[分组](https://github.com/topoteretes/cognee/blob/ec6f40859e5f2df9e7862dde27d580ac3268ed43/cognee/infrastructure/session/coding_unit_extraction.py#L345-L378) · [候选生成](https://github.com/topoteretes/cognee/blob/ec6f40859e5f2df9e7862dde27d580ac3268ed43/cognee/infrastructure/session/coding_unit_extraction.py#L401-L438)
3. **Curator 提议**。每片最多 5 条，按优先级排序：先是花了力气才找到的代码位置，其次是导致报错的 pitfall，最后是项目约定；另允许每个键至多一条 `footprint:<feature>` 或 `test-baseline` 状态。规则包括只保留最终状态、同主题合并、可复用、只写事实不写步骤、必须有依据（只出现在助手答复里的说法不能升格）。[Curator 提示词](https://github.com/topoteretes/cognee/blob/ec6f40859e5f2df9e7862dde27d580ac3268ed43/cognee/infrastructure/llm/prompts/coding/session_distillation_curator_system.txt)
4. **Writer 逐条接受或拒绝**。每条提议先向量检索 Top-5 相似旧经验和 Top-20 实体词表，再由 Writer 决定是否接受；拒绝时只能给三个理由之一：`already_known`、`not_durable`、`unsupported`。`not_durable` 明确覆盖以下情况：不点名文件或符号、只是一次运行结果、只陈述失败而没有原因和修复。[Writer 提示词](https://github.com/topoteretes/cognee/blob/ec6f40859e5f2df9e7862dde27d580ac3268ed43/cognee/infrastructure/llm/prompts/coding/session_distillation_writer_system.txt) · [检索上限](https://github.com/topoteretes/cognee/blob/ec6f40859e5f2df9e7862dde27d580ac3268ed43/cognee/modules/session_distillation/models.py#L42-L44)
5. **证据规则（确定性）**：
   - 成员中含重复错误候选时，强制改为 `pitfall` 并采用该候选的键；
   - 标为 `pitfall` 但背后没有失败轨迹的，降级为 `change`；
   - 带键的状态更新即使被 Writer 判为 `already_known`，仍按状态替换写入。

   [证据规则](https://github.com/topoteretes/cognee/blob/ec6f40859e5f2df9e7862dde27d580ac3268ed43/cognee/modules/session_distillation/distill.py#L826-L893)

**正例**：Agent 连续两次 `go test ./core/...` 都报 `undefined: foo`，随后编辑 `core/x.go` 后测试通过。第 2 步不调用模型就能产出 `pitfall:run_command:undefined-foo:go`，且同键的后续复发会替换旧记录。

**反例与边界**：如果失败源于网络抖动或测试不稳定，同一首行报错重复两次也会成组，产生伪 pitfall。Cognee 用“修复必须改了同一文件或重跑同一程序”来收窄，但重跑后碰巧通过的不稳定测试仍会被当成修复。

### 2.2 Mem0：只做 ADD，偏向召回

**已核实（OSS `Memory.add`，`infer=True`）：**

- **单次 LLM 调用，只允许 ADD。** 系统提示词为 `ADDITIVE_EXTRACTION_PROMPT`，写明“Your sole operation is ADD”，从用户和助手两侧抽取。输入里的 `Existing Memories` 只用于去重和关联。本提交的 `main.py` 只导入 `ADDITIVE_EXTRACTION_PROMPT`、`AGENT_CONTEXT_SUFFIX` 和 `PROCEDURAL_MEMORY_SYSTEM_PROMPT`；旧的 ADD/UPDATE/DELETE/NONE 更新提示词和 7 类 `FACT_RETRIEVAL_PROMPT` 虽然仍留在 `prompts.py`，`add` 路径已不再引用。[提示词](https://github.com/mem0ai/mem0/blob/cae3d8cda89437863e047a311688d7f44cceef60/mem0/configs/prompts.py#L468-L560) · [导入](https://github.com/mem0ai/mem0/blob/cae3d8cda89437863e047a311688d7f44cceef60/mem0/memory/main.py#L19-L24)
- **价值取向。** 提示词写明“When in doubt, extract. A slightly redundant memory is far less costly than a missing one”，只跳过纯寒暄。可选输入有 `includes`、`excludes`、`custom_instructions`，均为提示词层面的控制。[L543-L578](https://github.com/mem0ai/mem0/blob/cae3d8cda89437863e047a311688d7f44cceef60/mem0/configs/prompts.py#L543-L578)
- **确定性外壳。** 依次执行：
  - Top-10 向量检索已有记忆，把 UUID 映射成整数序号后放进提示词，防止模型编造 ID；
  - 对抽取结果计算 MD5，与库内及本批已有哈希完全相同则跳过；
  - 用 spaCy 抽取实体（类型为 PROPER / QUOTED / TOPIC / IDENTIFIER）建立实体关联，这一步不调用 LLM；
  - 支持按记录设置 `expiration_date`，到期后默认不出现在检索结果里。

  [管线](https://github.com/mem0ai/mem0/blob/cae3d8cda89437863e047a311688d7f44cceef60/mem0/memory/main.py#L881-L1040) · [哈希去重](https://github.com/mem0ai/mem0/blob/cae3d8cda89437863e047a311688d7f44cceef60/mem0/memory/main.py#L1007-L1026) · [实体抽取](https://github.com/mem0ai/mem0/blob/cae3d8cda89437863e047a311688d7f44cceef60/mem0/utils/entity_extraction.py#L1-L16)
- **编码插件的入口过滤。**
  - `PROJECT_MEMORY_INSTRUCTIONS` 要求只记仓库事实，排除测试结果、文档更新和临时状态；
  - 记录分入 5 个 `custom_categories`，见第 3 节；
  - `build_semantic_evidence` 只附带改动过的路径；只有批内存在失败命令时才附命令证据；测试和构建命令用正则 `TEST_COMMAND_RE` / `BUILD_COMMAND_RE` 识别。

  [指令与类别](https://github.com/mem0ai/mem0/blob/cae3d8cda89437863e047a311688d7f44cceef60/integrations/codex-plugin/core/memory_core.py#L74-L138) · [证据组装](https://github.com/mem0ai/mem0/blob/cae3d8cda89437863e047a311688d7f44cceef60/integrations/codex-plugin/core/memory_core.py#L1657-L1690)

**反例**：Mem0 通用提示词以个人助理场景调优，宠物名、口味都被视为高价值。直接用于代码仓库，会和 Memlane“宁缺毋滥”的取向冲突，例如可能把“用户让助手把段落改短”这类请求本身记下来。为此 Mem0 编码插件单独写了排除规则。

### 2.3 Supermemory：引擎闭源，可控面在提示词和客户端

- **未验证（厂商文档）。** “Learning model decides what and how to learn, what is important, when to forget”。文档还声称有噪声过滤（“casual, non-meaningful chatter is less likely to become durable memory”）、按时间遗忘和按矛盾更新。实现不可见。[工作原理](https://supermemory.ai/docs/concepts/how-it-works) · [图记忆](https://supermemory.ai/docs/concepts/graph-memory)
- **已核实（文档中的接口）。**
  - `organizationalContext`（v3/v4 叫 `filterPrompt`）是组织级的“Index / Skip”提示词；
  - `supportingContext`（原 `entityContext`）是命名空间级提示词；
  - v5 的组织资源已不含旧的 `shouldLLMFilter`、`categories`、`includeItems`、`excludeItems`；
  - `taskType: "superrag"` 只切块嵌入、不抽取记忆。

  [定制](https://supermemory.ai/docs/concepts/customization)
- **已核实（官方 Claude Code 插件）。**
  - Stop hook 上传本轮增量；`includeTools` 默认为空，`shouldIncludeTool` 在列表为空时一律返回 `false`，所以 `tool_use` 和 `tool_result` 全部丢弃；即使显式加入，工具结果也只截取 500 字符。
  - 关键词信号门 `signalExtraction` 默认关闭。打开后，只有用户文本包含 `remember / fix / decision / architecture / bug…` 等 17 个词时，才上传该轮及之前 3 轮。
  - 开场提示词去重：长度不少于 200 字符时取 sha256，24 小时内重复则跳过。
  - `AGENT_SUPPORTING_CONTEXT` 写明 EXTRACT 和 SKIP 两份清单，SKIP 包括“git 已跟踪的临时仓库状态”和“用户未接受的建议”。

  [默认设置](https://github.com/supermemoryai/claude-supermemory/blob/90b536a41029b3b66ee7a18e3706d155ac8cd0e5/plugin/hooks/lib/settings.js#L11-L43) · [工具过滤](https://github.com/supermemoryai/claude-supermemory/blob/90b536a41029b3b66ee7a18e3706d155ac8cd0e5/plugin/hooks/lib/settings.js#L193-L196) · [信号轮](https://github.com/supermemoryai/claude-supermemory/blob/90b536a41029b3b66ee7a18e3706d155ac8cd0e5/plugin/hooks/lib/transcript.js#L472-L505) · [提取规则](https://github.com/supermemoryai/claude-supermemory/blob/90b536a41029b3b66ee7a18e3706d155ac8cd0e5/plugin/hooks/lib/api.js#L3-L23) · [开场去重](https://github.com/supermemoryai/claude-supermemory/blob/90b536a41029b3b66ee7a18e3706d155ac8cd0e5/plugin/hooks/lib/dedupe.js#L10-L14)
- **人工复核闭环（已核实，文档）。** 引擎推断出的记忆带 `isInference: true` 并进入复核队列：approve 去掉推断标记，decline 设为 `isForgotten`，undo 退回队列。[推断复核](https://supermemory.ai/docs/recall/memory-review)

### 2.4 其他系统对照

- **Letta / MemGPT（文档级）。** 由正在执行任务的 Agent 自己调用 `memory_replace`、`archival_memory_insert` 等工具决定写什么，没有独立的入库门；另有休眠期 Agent 做整理。价值判断与任务执行耦合，写入质量取决于主模型当时的注意力。
- **Zep / Graphiti（已核实）。**
  - 边带 `valid_at`、`invalid_at`、`expired_at`，矛盾时关闭有效期而不是删除；[edges.py](https://github.com/getzep/graphiti/blob/736cc2a1bf96a375242c94d2642b5ecb1b1fe1e2/graphiti_core/edges.py#L266-L283)
  - 实体去重先跑确定性预筛：3-gram MinHash（32 个排列、每带 4 个）加 LSH，Jaccard 不低于 0.9 才判为重复；名称过短或字符熵低于 1.5 时交给 LLM 判断。[dedup_helpers](https://github.com/getzep/graphiti/blob/736cc2a1bf96a375242c94d2642b5ecb1b1fe1e2/graphiti_core/utils/maintenance/dedup_helpers.py#L31-L86)

  这是“信息论特征决定是否需要模型”的正面例子。
- **Hindsight（文档与早期审计）。** `retain` 抽取 World / Experience / Opinion 三类事实，其中 Opinion 带置信度，另有归纳得出的 observation。编码插件的转录解析器丢弃工具返回正文。[llms.txt](https://hindsight.vectorize.io/llms.txt) · [本仓审计](hindsight-vs-memlane-20261117.md) · [工具输出对照](tool-output-memory-defaults-20261203.md)

### 2.5 Memlane 现状（已核实）

```mermaid
flowchart LR
  A["L1 有效设置与自动处理权限"] --> B["L2 跳过成功的只读调用"]
  B --> C["以 QA 为锚切窗\n无 QA 的轨迹零 LLM 结算"]
  C --> D["每轮至多 8 条支撑轨迹\n报错 > 验证/修改 > 其他"]
  D --> E["单次 LLM 调用\n宁缺毋滥，允许零条"]
  E --> F["filterSessionLessons\n字段/类型/来源序号/逐字短语"]
  F --> G["MemoryPublisher 单事务\ncontent_hash 去重 + state_key 换版"]
  G --> H["anchor_checker 每 5 分钟\nblob 变化标 stale ×0.75"]
```

- L2 只跳过“状态成功、argv 字面可解析、且命中只读规则”的调用，失败调用一律保留。[admission.go](../../core/gateway/tracepolicy/admission.go#L52-L91)
- 支撑轨迹按优先级截断，报错轨迹排第一；没有 claimed QA 的轨迹不进模型，直接结算为 `reviewed_empty`。[turns.go](../../core/engine/native/turns.go#L358-L418) · [L460-L512](../../core/engine/native/turns.go#L460-L512)
- **提示词标题保留、内容为空**：输入固定以 `"ENTITY GLOSSARY\n\nSIMILAR EXISTING LESSONS\n\n<background_context>"` 开头。提示词要求“已有记忆中的相同结论应省略”，但模型实际看不到任何旧记忆。[extract.go](../../core/engine/native/extract.go#L287-L290)
- 写入时的去重只有一步：在同数据集、同类型、同 `state_key` 范围内，按 `content_hash` 精确匹配。没有相似度检索。[extract.go](../../core/engine/native/extract.go#L709-L752)

## 3. 第一问（b）：类型体系对照

| 系统 | 类型集合 | 设计轴 | 类型是否驱动生命周期 |
| --- | --- | --- | --- |
| **Memlane** | `pitfall / state / convention / location / change / constraint / other` | 认知用途（编码） | 是：`state` 必须有 `state_key`，`pitfall` 可选；同键按生效日期换版，旧记录标 `superseded`。其余类型的键被清空。[session_output.go](../../core/engine/native/session_output.go#L125-L138) |
| **Cognee 编码模式** | 与 Memlane 完全相同的 7 类 `LessonType` | 同上 | 是；且 `pitfall:` 键由失败分组确定性生成。[models.py](https://github.com/topoteretes/cognee/blob/ec6f40859e5f2df9e7862dde27d580ac3268ed43/cognee/modules/session_distillation/models.py#L73-L77) |
| Cognee 会话层 | QA：`goals/rules/preferences/lessons_learned`；Agent：`tool_rules/workflow_state/success_patterns/failure_lessons/environment_facts` | 短期指导 | 只经置信度与反馈门筛选，再被蒸馏为上一行的类型 |
| Cognee 默认 `cognify` | 自由 `Node.type` 与 `Edge.relationship_name`，可选 OWL 本体解析 | 通用知识图 | 否 |
| **Mem0 OSS** | 无内建类型；`memory_type` 只显式处理 `procedural_memory` | — | 只有 `expiration_date` 影响可见性 |
| Mem0 编码插件 | `project_knowledge / decisions_and_constraints / workflows / problems_and_fixes / results` | 领域类别 | 否（用于过滤） |
| **Supermemory** | Facts（直到被更新）/ Preferences（重复时加强）/ Episodes（不重要则衰减）；关系 `updates / extends / derives`；画像分 `static / dynamic`，另有自定义 buckets | 生命周期 + 关系 | 是（据文档，未验证实现） |
| Hindsight | World / Experience / Opinion（带置信度）+ observation | 认识论（谁的知识、多可信） | Opinion 随证据更新 |
| Graphiti | 可自定义 Pydantic 实体与边类型 + 双时态 | 本体 | 由时态字段决定 |

**判断**：

- **Memlane 的类型轴适合代码仓库**，可以用正例说明：`state: test-baseline` 被下一次测试结果替换，`convention` 附一个遵循它的文件，都能直接指导下次任务。
- **短板是缺少“衰减”类语义。** Supermemory 的 Episodes 默认衰减。Memlane 的 `change`（“某次会话改了什么”）最接近情景记忆，却与 `convention` 一样永久有效，只在锚点文件变化后降权。
- **日常库分布**（有效记录）：
  - `pitfall` 37、`convention` 26、`state` 25、`constraint` 15、`change` 8、`location` 8、`other` 1；
  - `state` 全部带键，`pitfall` 有 34 条带键；
  - 只发生过 4 次换版：`pitfall` 1 次，`state` 3 次。

## 4. 第二问：LLM 之外还能用什么保证质量

**原则：用确定性外壳包住概率性的抽取器。** 非 LLM 手段能回答三个问题：有没有证据、是不是新的、现在还成立吗。它回答不了“下次任务是否用得上”。所以它应该是**门槛、权重和反馈**，不应该去替代 LLM 的价值判断。下面按生命周期分三段，每项注明 Memlane 现状、正例和反例。

### 4.1 入模前：入库与信号门

| 手段 | 正例（系统 / 场景） | 反例与边界 | Memlane 现状 |
| --- | --- | --- | --- |
| **A1 工具与轨迹门** | Memlane 的 L2 按精确 argv 判定只读命令，`cat/sed -n/rg/git log` 等成功调用直接跳过；Supermemory 插件默认丢弃全部工具轨迹 | 白名单依赖宿主工具名。**实测**：本库 595 条 Antigravity `read_file` 成功轨迹以 `tool_evidence` 入库，而 L2 的 Antigravity 直读白名单只有 `view_file / view_code_item / grep_search / find_by_name / list_dir`。另有 `read_board`、`swarm_wait` 等协作类调用约 335 条。**推断**：L2 对当前 Antigravity 的读文件调用未生效，需核对宿主实际工具名后再改 | 已有，可能存在名称漂移 |
| **A2 状态迁移触发**（fail→edit→pass、同命令重复失败、revert） | Cognee 的 `group_repeated_errors` 不调用模型就生成 pitfall 候选和稳定键；Mem0 插件只在有失败命令时附命令证据 | 不稳定测试、网络和环境错误会成组。应要求“修复调用改了同一文件，或重跑同一程序与目标”；只失败、未修复的组只能作为提示，不能当候选 | **缺**：只在支撑轨迹排序中优先报错（`isErrorTrace`），没有成组与配对。本库 1,750 条轨迹中只有 13 条报错，规则成本低、收益集中 |
| **A3 用户话语触发**（“记住 / 以后 / 不要 / always / never”、纠正句式） | Supermemory 的 `signalExtraction` 关键词门 | `fix`、`design` 在编程对话里几乎每轮都出现，作为硬门槛召回率和精确率都差，所以 Supermemory 默认关闭。只适合给窗口内的条目加优先级或给模型加提示 | 无 |
| **A3′ 零写入会话跳过** | 直觉上，只读会话不应产生 `footprint` | **实测反例**：8 个产出记忆的会话中，6 个没有任何 `edit_file / write_file` 轨迹，却产出了 52 条记忆，其中有审查和诊断得出的 `pitfall` 6 条、`constraint` 5 条。Memlane 提示词也明确允许“审查中已复现但尚未修复”的缺陷。所以零写入**不能作为门槛**。可以作为局部规则：零写入窗口不允许产出 `footprint:` 状态（本库此类 6 条，需人工复核后确认） | 无 |
| **A4 词法新颖度与近重复** | Graphiti 的 MinHash/LSH 加字符熵预筛；Mem0 的 MD5 加 Top-10 向量参考；Cognee 的 Writer 拿 Top-5 相似旧经验 | 近重复不等于同一事实：“X 使用 A”和“X 使用 B”的 Jaccard 很高，却是状态变化。命中近重复时应当**送给模型作为 SIMILAR 参考，或作为换版候选**，不能直接丢弃。中文分词和代码标识符会影响 shingle 质量 | **缺**：只有 `content_hash` 精确匹配。FTS5 已在库内，BM25 检索零新增依赖 |

### 4.2 出模后：确定性核验壳

| 手段 | Memlane 现状与正例 | 反例与边界 |
| --- | --- | --- |
| **B1 逐字来源短语** | 三家都没有。短语按角色在已认领条目里做子串匹配（大小写与空白规范化）；全部短语都失败的结论被拒，并记 `lesson_rejected_falsified_evidence`；还会修复角色错位，并按长度（中文 ≥4 字、其他 ≥8 字）放宽到未列出的来源。本库 120 条有效记忆中 100 条带核验短语。[source_phrases.go](../../core/engine/native/source_phrases.go#L54-L113) | ① **可选**：模型不给短语时结论照样写入（`source_phrase_omitted`），本库有 20 条这样的记录。② 只证明摘录存在，不证明结论可由摘录推出。③ 下限 `minSourcePhraseRunes = 2`，“测试”这类两字摘录几乎处处能匹配，证明力很弱 |
| **B2 代码锚点存在性与 blob** | 从标题和正文中按路径正则匹配 `HEAD` 树里的文件，绑定 blob SHA；之后 blob 变化或文件删除即标记 `stale`，检索分 ×0.75。[anchor_checker.go](../../core/gateway/anchor_checker.go#L155-L225) | ① 只比对已提交的 `HEAD`，未提交的修改不触发。② 锚点**在首次检查时才绑定**（最长 5 分钟后）；若文件在提炼和首次检查之间变了，会绑定到新 blob，导致错过一次失效。③ 文件变化不等于结论失效：同文件无关行的改动也会降权，粒度偏粗 |
| **B3 `state_key` 换版** | 同类型同键按生效日期选当前版本，旧版撤出检索 | 键由模型自由生成，提示词只给了 `footprint:` 和 `test-baseline` 两个示例。同一 pitfall 换个键就无法换版，不同问题撞键会被误替换。Cognee 的 `pitfall:` 键由报错首行确定性生成，避免了这个问题。本库 35 个 pitfall 键里 34 个互不相同 |
| **B4 Schema 严格度** | 自写的 `schemaShape` 校验必填项和多余字段 | `lesson_type` 在 Schema 里只是 `string`，没有 enum，靠事后 `normalizeType` 丢弃非法值；Cognee 用 `Literal` 约束，Mem0 只要求 `json_object`。在模型侧加 enum 能少一次纠错重试 |
| **B5 类型与证据一致性** | **缺**。Cognee 把没有失败轨迹支撑的 `pitfall` 降级为 `change` | **实测**：37 条有效 `pitfall` 中只有 6 条引用任何工具轨迹，其余只引用 QA。但 Memlane 提示词有意允许“审查与诊断得出的未修复缺陷”，所以直接照搬 Cognee 的降级规则会误伤。建议只记录证据形态（`failed_trace / qa_only`），供界面展示和检索加权 |
| B6 敏感与不透明值过滤 | 检索词过滤密钥类键名和不透明值 | 规则覆盖有限；Mem0 插件用 `SECRET_PATTERNS`，Supermemory 插件用 `redact.js`，三者都是正则级别 |

### 4.3 入库后：存活与效用反馈

| 手段 | 正例 | 反例与边界 | Memlane 现状 |
| --- | --- | --- | --- |
| **C1 锚点采纳率**：召回了带 `code_anchors` 的记忆后，同会话随后 N 轮的轨迹是否读写了这些路径 | 三家都没有代码锚点概念，这是 Memlane 独有的信号源。召回事件和工具轨迹都已存在同一库中，纯 SQL 即可计算 | 相关不等于因果：Agent 本来也可能去读那个文件。应与同项目未召回时的基线比较提升幅度，只作为排序先验，不用于自动删除 | 无（`recall_total` 只统计被召回次数） |
| **C2 Git 变化触发的衰减** | blob 变化标 `stale` 并降权 ×0.75 | 见 B2 的粒度问题。可以细化为：`git diff` 的改动区段涉及记忆里点名的符号时才降权；`stale` 状态且 N 天未被召回的记录进入归档候选 | 部分已有 |
| **C3 显式反馈**（pin / forget / 复核） | Supermemory 的推断复核（approve / decline / undo）；Cognee 的 helpful / harmful 计数直接进入蒸馏门 | 用户反馈稀疏，不能依赖它覆盖全部记录 | 有遗忘与恢复（替代链），但**没有 pin**，遗忘信号也不回流到提炼（例如作为负例或去重参照） |
| C4 召回计数 | 目录支持按 `recall_total` 排序 | 本库 120 条有效记忆中 77 条从未被召回，但库龄不足 1 天，**不能据此判断无效** | 已有（区分自动与显式召回） |

## 5. 对 Memlane 的建议（按 ROI 排序）

**已经领先、保持不动**：B1 逐字短语核验、B2 blob 锚点、A1 精确 argv 只读判定、单事务原子提交，以及以 QA 为锚、轨迹不单独送模型的成本控制。

| 优先级 | 护栏 | 做法（纯 Go，零新依赖） | 依据 | 风险与边界 |
| --- | --- | --- | --- | --- |
| **P0-1（已定案）** | **写后 S3t Top-5 候选 + 轻量 LLM 裁决与跨类换版** | ① 草稿通过 `source_phrases` 逐字核验后，以每条草稿的 `Title + SearchTerms`（零命中时回退补 `Statement`）查同 `dataset_id` `active/stale` `kind='memory'` 的 `search_fts` Top-5 候选（S3t）；全部草稿均无候选时零额外模型调用直接提交。② 存在候选时发起一次不含原会话窗口的轻量结构化裁决（`LessonAdjudication`：`keep` / `drop_duplicate` / `supersede`），允许在同一 `MemoryPublisher` 事务内对候选白名单且生效日期不晚于本窗口的同库 `kind='memory'` 旧条目显式标为 `superseded`（覆盖跨 `lesson_type` 与无 `state_key` 的状态演化，如 `pitfall` 未修复 → `state`/`change` 已修复）；`direct` 与 `common` 不参与自动下架；裁决结构化校验失败时记诊断并安全回退保留草稿。③ 明确弃用写前整窗 FTS 主路与纯词元 Jaccard / MinHash 硬删门 | 同库控制变量消融实证（40 对真实孪生/演化）：写前整窗 FTS 因 `sampleFTSTerms` 12 词抽样上限 `Recall@5` 仅 `40.0%`，而写后草稿 `Title + SearchTerms` 达 `97.5%`（新旧演化子集 `100.0%`，单次 `~2.4 ms`）；纯词元 Jaccard 在中文代码记忆中同义转述（`0.09~0.44`）与「未修复→已修复」状态更新（`0.20~0.40`）区间完全重叠，高阈值零召回、低阈值误杀真实修复更新；65% 真实演化跨 `lesson_type` 或无 `state_key`，需裁决显式换版 | 措辞零词面重合的极少数孪生（实测 1/40）仍属纯词法检索边界；裁决必须严格限制候选 ID 白名单、候选日期不晚于本窗口，且排除 `direct`/`common`，避免越权下架；裁决不重生成 `source_phrases`，直接复用已核验原文摘录 |
| **P0** | **fail→fix 状态机与确定性 pitfall 键** | 用 Go 移植 `group_repeated_errors`：按工具名 + 规范化首行分组，修复调用须改了同一文件或重跑同一程序与目标。① 在窗口中渲染“重复错误与修复”段；② 结论引用到组内轨迹时，用 `pitfall:<tool>:<slug>[:<qualifier>]` 覆盖模型给的键；③ 证据形态写入 `meta_json` | Cognee 上游已有、且同为 Apache-2.0，可在 NOTICE 注明后移植；解决 B3 的键漂移；报错轨迹稀少，成本低 | 不稳定测试和环境错误（见 A2）；规范化首行要先脱敏 |
| **P1（已实现）** | **锚点采纳反馈** | 保持 Unified Schema v30 零 DDL / 零 `ops_records.kind` `CHECK` 改动，直接在 `memories.meta_json` 中与 `recall_auto`/`recall_explicit`/`recall_rev` 并列记录 `recall_adopted_sessions`、`recall_adopted_reads`、`recall_adopted_edits` 与 `last_adopted_at`（按[数据库状态字段准则](../architecture/boundaries.md#database-state-rules)拆分）；Hook `/recall` 建立有界会话追踪窗口，Native 检索对 active 记忆施加有界小幅乘性先验（`×(1 + min(0.15, 0.05·min(sessions,2) + 0.05·(edits>0)))`，stale 维持 `0.75`），与现有先验同一风格 | Memlane 独有的信号源；把“被召回”升级为“被用上” | 相关不等于因果（见 C1）；仅挂接带 `session_id` 的 Hook `/recall`，只调整排序、不自动遗忘 |
| **P1（已实现）** | **核对 L2 宿主工具名** | 已核实 Antigravity 当前只读工具与被动看板轮询工具，在 `directTraceToolsByHost[HostAntigravity]` 中按参数分组补齐 `read_file`、`list_resources`/`read_resource`（`resource` 组）及 `read_board`/`swarm_wait`（`board` 组）并校验只读标量参数；写操作/歧义/失败轨迹与其它宿主保持不变 | 本库实测（见 A1） | 严格限定在 `HostAntigravity` 与参数白名单内，且在入站采纳追踪之后才执行低信号跳过，不影响锚点采纳计数 |
| P2 | 小改动 | ① 用户话语信号只作为窗口内的优先级提示；② 零写入窗口禁止产出 `footprint:` 状态；③ 提高非放宽场景的短语最小长度；④ 在提交时就绑定锚点；⑤ 给 `lesson_type` 的 Schema 加 enum | 见 A3、A3′、B1、B2、B4 | 各自见上表 |

**不建议做的**：

- **把零写入会话设为硬门槛**：有实测反例，见 A3′。
- **用纯词元 Jaccard / MinHash 做硬删门**：控制变量消融实测显示，中文代码记忆中同义转述（`0.09~0.44`）与「未修复→已修复」状态更新（`0.20~0.40`）区间完全重叠，高阈值零召回、低阈值误杀真实修复更新，故明确弃用词法硬删门。
- **重新引入向量做去重**：Native v6 已经退役向量检索，与安装瘦身方向冲突；写后草稿 `Title + SearchTerms` 的 FTS5 BM25 检索已达 `97.5%` `Recall@5`（新旧演化子集 `100.0%`），配合轻量 LLM 裁决足以覆盖绝大多数重复与换版。
- **只靠熵或长度过滤 QA**：短句也可能是关键约定，例如“禁止清空 `build/`”。

## 6. 未验证项与附带发现

- Supermemory 的“噪声过滤”“偏好随重复加强”“情景衰减”都只有文档描述；Letta 只看到文档级介绍。
- 日常库样本不足 1 天，以多 Agent 协作会话为主，第 3–4 节的计数只能证明“存在”。上述建议上线前，应在真实项目上回放同一批窗口做对照，比较新增条数、近重复率和人工纠正次数。
- 附带发现：[NOTICE](../../core/engine/native/prompts/NOTICE) 仍提到 `core/engine/native/conflicts.go` 与 `prompts/conflict_review.txt`，但当前树里已没有这两个文件（冲突审查已退役，见[提炼流水线](../architecture/memory-extraction-pipeline.md)）。建议另行同步。
