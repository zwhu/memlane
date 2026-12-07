---
name: memlane-recall
description: Find Memlane memories, related entities and original evidence when an agent needs project history, prior decisions, conventions or archived conversations.
managed-by: memlane
version: 3
---

# Memlane 主动检索与出处核对

普通 Hook 自动带入少量当前有效的结论。用户问「当时怎么说」「依据是什么」，或现有上下文不足时，Agent 可以主动慢查，即使 Hook 没有命中。已知出处可以直接读原文。下文使用标准 MCP 工具名，Pi 对应使用 `cognee_recall` 和 `memlane_read_archive`。

## 三类资料

| 资料 | 能回答什么 | 存储与出处 |
| --- | --- | --- |
| 提炼记忆 | 当前已知的项目决定、约定、状态和经验。结论可更新或被遗忘。 | 有效正文和搜索索引在 `memory.sqlite3`。结果可带文档、会话和来源条目 ID。 |
| 知识图谱 | 哪些实体有关联、哪些来源支持这条关系。适合沿组件、配置或文件追查出处。 | 实体、关系及其来源也在 `memory.sqlite3`。一条边和一条记忆可能来自同一段原话。 |
| 原始记录 | 当时谁说了什么、用了哪条命令、工具返回了什么。记忆更新后仍可回读有权访问的历史。 | 会话和工具轨迹归档在 `memlane.sqlite3`。进入引擎文本索引的原始问答也能直接被 `recall` 命中。 |

## 怎样找到原文

- 只有主题或几个字时，用 `recall` 搜当前项目。**默认必须按项目隔离**：调用 `recall` 时必须显式传入当前工作区的 `project_path` 或 `project_id`（网关会限定在该项目内检索，并在有权读取通用记忆时自动纳入通用记忆）；仅当确实需要跨所有已授权项目检索时，才改传 `all_authorized=true`（与 `project_id`/`project_path` 互斥，两者都省略会返回 `-32602 Invalid params`）。默认 `hybrid` 可返回文本命中、相关实体和关系以及可用的来源 ID。用 `chunks` 搜原话、配置名或错误码，用 `graph` 优先找组件关系。图谱模式也使用文本候选。
- 命中少时，用 `queries` 补 1–4 种说法，例如用户的用词、代码标识符或文件名。只记得「平级」也可直接搜：若返回 `rawqa:` 命中，用其 `metadata.entry_id` 调 `read_archive(entry_id=...)` 读原话和前后文，无需预先知道会话 ID。
- 有提炼记忆的出处时，用 `read_archive(document_id=...)` 或传入一个来源 `entry_id`（建议同时传 `project_id`/`project_path` 以收窄到当前项目；唯一出处锚点 `archive_id`/`entry_id`/`document_id` 省略项目参数时仍可在已授权项目内按防探测规则定位）。已知会话按 `session_id` 回读时，**必须**提供 `project_id`/`project_path` 或显式 `all_authorized=true`（两者互斥），`contains` 只在该会话内过滤。这条路径也适用于仅归档的会话。

## 何时采用结果，何时继续查

Agent 按当前问题决定证据是否够用。回答项目约定时，范围吻合且仍有效的结论通常已足够。核对一次历史决定时，看原话、说话人、生效时间和适用范围。来自同一原话的记忆和图谱关系只算一份依据。问「现在修好了吗」时，历史中的“准备修”只能证明当时的计划，需要查对应版本的代码、测试或运行记录。

Agent 也可以在已有读取权限内自行写代码继续搜索，例如用只读脚本筛选已授权的查询结果，或用 `rg` 查当前工作区的实现和测试。使用本地 SQLite 做开发诊断时，按实际授权的数据范围读取；`-readonly` 只限制写入，本身不会执行 Memlane 的项目权限过滤。一次搜索零命中只说明这次没找到，尤其要区分已索引问答与仅归档记录。
