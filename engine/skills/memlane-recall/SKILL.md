---
name: memlane-recall
description: Proactively search Memlane project and common memories (fast query) and verify exact original conversations or file-read history (slow query) when answering questions about prior decisions, conventions, pitfalls, or component relationships.
managed-by: memlane
version: 1
---

# Memlane 主动检索与出处核对指南

## 1. 宿主工具名映射

- **标准 MCP 宿主（Codex / Antigravity / TRAE CLI / TRAE CN）**：
  - 快查：`recall`
  - 原文与上下文慢查：`read_archive`
  - 文件读取双向追查：`query_file_reads`
- **Pi 扩展宿主（保留既有前缀兼容）**：
  - 快查：`cognee_recall`
  - 原文与上下文慢查：`memlane_read_archive`
  - 文件读取双向追查：`memlane_query_file_reads`

## 2. 快查 vs 慢查分工

- **快查（`recall` / `cognee_recall`）**：查 `memory.sqlite3` 中已提炼的项目记忆、通用约定与词法知识图谱，返回简洁结论以及 `document_id`、`session_id`、`source_entry_ids` 等轻量出处锚点。
- **慢查（`read_archive` + `query_file_reads`）**：直接查 `memlane.sqlite3` 原始会话归档（含未进入长期记忆的 `archive_only` 会话）与文件路径读取索引，用于核对精确原话、完整命令/报错堆栈、前后轮次上下文或文件阅读轨迹。

## 3. 何时主动检索 & 模式选择

仅当问题涉及历史决策、项目约定、已知踩坑、跨模块依赖或过往阅读轨迹，且自动召回结果不足时主动调用，避免重复盲目检索：

| 场景 | 推荐 `mode` | 说明 |
| --- | --- | --- |
| 历史决定、约定、踩坑根因、通用问答 | `"hybrid"`（默认） | 结合 FTS5 结论/原话短语与 1-hop 词法图谱 |
| 模块/组件依赖、调用链、表结构影响范围 | `"graph"` | 优先展开实体关系边并拉回关联来源文档 |
| 精确命令、配置键、错误码、标识符直查 | `"chunks"` | 纯词法 FTS5 直查，避免图扩展噪音 |

## 4. 改词与多查询策略（`queries`）

首查零命中、命中偏少或用户措辞与代码术语不一致时，**务必传入 1–4 个 `queries`** 补充同义词、中英文双语变体、代码符号、文件名或错误码。

示例：
- 用户问「之前的归档策略是怎么定的？」
- 调用 `recall(query="归档策略", queries=["archive_only", "capture_messages", "raw_archive", "自动提炼"], mode="hybrid")`

## 5. 出处核对与慢查升级

1. **绝不把记忆结论当唯一真相直接下结论**：需要精确原话、参数细节或上下文时，使用快查返回的 `document_id` 或 `source_entry_ids` 调用 `read_archive(document_id=...)` / `read_archive(entry_id=..., context_turns=2)` 核对原始对话。
2. **图谱依赖必须交叉核验**：用 `mode="graph"` 查到组件依赖边后，先核对来源记忆或原话，再与当前工作区代码现状交叉验证。
3. **追查文件阅读记录**：想知道「某文件在哪些会话被分析过」或「某会话读过哪些文件」时，调用 `query_file_reads(path=...)` 或 `query_file_reads(session_id=...)`；对 `archive_only` 会话，直接用返回的 `archive_ids` 调用 `read_archive(archive_id=...)` 读回原文。
