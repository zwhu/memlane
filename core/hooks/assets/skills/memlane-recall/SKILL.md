---
name: memlane-recall
description: Find Memlane memories and original session evidence when an agent needs project history, prior decisions, conventions or archived conversations.
managed-by: memlane
version: 4
---

# Memlane 三层检索与出处核对

Memlane 采用三层渐进式检索：L1 自动 Hook 在会话首轮按严格词法相关性带入少量当前有效结论（若疑似历史问题且精确未命中，仅给出一行引导提示）；需要核查历史决策、排查经过、约定或「当时怎么说」时，Agent 主动调用 L2 `recall` 与 L3 `read_archive`。下文使用标准 MCP 工具名，Pi 对应使用 `cognee_recall` 和 `memlane_read_archive`。

## 两类资料

| 资料 | 能回答什么 | 存储与出处 |
| --- | --- | --- |
| 提炼记忆 | 当前已知的项目决定、约定、状态和经验。结论可更新、被新结论取代或被遗忘。 | 有效正文与词法索引存于统一单库 `memlane.sqlite3`。结果带 `document_id`、`session_id`、`source_entry_ids` 与 `metadata`（`effective_date`、`code_anchors`、`source_phrases`）。 |
| 原始记录 | 当时谁说了什么、用了哪条命令、工具返回了什么。记忆更新后仍可回读有权访问的历史。 | 会话和工具轨迹归档在 `memlane.sqlite3`。进入 FTS5 索引的原始问答（`rawqa:`）也能直接被 `recall` 命中；若旧记忆已被取代，命中会附带 `superseded_memory_exists: true`。 |

## 三层工作流

1. **L1 自动召回**：每条命中都带 `[mem:<id> | session:<session_id> | date:<effective_date>]` 出处标签；已有明确 `session_id` 或 `document_id` 时可直接进入 L3 `read_archive`。
2. **L2 主动 `recall`**：**默认必须按项目隔离**，显式传入当前工作区的 `project_path` 或 `project_id`（网关限定在该项目内检索，并在有权读取通用记忆时自动纳入通用记忆）；仅当确实需要跨所有已授权项目检索时，才改传 `all_authorized=true`（与 `project_id`/`project_path` 互斥，两者都省略会返回 `-32602 Invalid params`）。
   - 主题/症状/中英文说法可能不一致时，传可选 `queries`（`0–4` 个口语化同义词或双语改写）。
   - 搜精确符号名、文件路径或错误码时，省略 `queries`，避免冗余扩展稀释排序。
   - 若连续 2 次检索未获得新线索，应停止继续查询并基于已有证据回答（网关同时设有轻量突发预算保护）。
3. **L3 原文回读 `read_archive`**：
   - 有提炼记忆出处时，用 `read_archive(document_id=...)` 或传入来源 `entry_id`；命中 `rawqa:<id>` 时用 `entry_id` 读原话和前后文（建议同时传 `project_id`/`project_path` 收窄范围；唯一出处锚点省略项目参数时仍按防探测规则定位）。
   - 已知会话按 `session_id` 回读时，**必须**提供 `project_id`/`project_path` 或显式 `all_authorized=true`（两者互斥），`contains` 只在该会话内过滤。

## 何时采用结果，何时继续查

Agent 按当前问题决定证据是否够用。回答项目约定时，范围吻合且仍有效的结论通常已足够。核对一次历史决定时，看原话、说话人、生效时间和适用范围；若 `rawqa:` 命中带 `superseded_memory_exists: true`，应核对更新后的提炼记忆或最新会话。问「现在修好了吗」时，历史中的“准备修”只能证明当时的计划，需要查对应版本的代码、测试或运行记录。
