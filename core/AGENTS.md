# Memlane 业务核心护栏（`core/`）

本文件为改动 `core/`（`domain/`、`gateway/`、`engine/`、`hooks/`、`profiles/`）时的常驻护栏；完整契约以 [架构边界契约](../docs/architecture/boundaries.md) 为唯一事实源。

## 1. 分层与依赖边界

- **无 UI 依赖**：`core/*` 严禁 `import` `app/*`、`kit/ui` 或 `tools/devtool`（`arch_guard_test.go` + `DG006` 强制拦截）。
- **引擎隔离**：领域层与网关仅通过 `core/engine.MemoryEngine` 5 组原语（`Health`/`Ingest`/`Extract`/`Search`/`GetItem+DeleteItem`）交互；`core/engine/*` 严禁反向 `import` `core/domain`，全仓禁止 `import` `core/engine/cognee`。
- **原生引擎边界**：`core/engine/native` 仅允许原生引擎自身、`core/engine` 工厂与 `cmd/` 导入；全仓零知识图谱、零向量 RAG、零 `modernc.org/sqlite/vec` 依赖。

## 2. 存储、迁移与数据库状态

- **统一单库 v31（`memlane.sqlite3`）**：`core/domain/unified_schema.sql` 定义 9 张窄业务表 + 1 张统一 `search_fts` FTS5 虚表（0 视图 / 0 触发器），权限 `0600` + WAL；打开 v30 单库时自动原子无损升级至 v31（移除 `graph_entities`/`graph_edges`，迁移 `tool_graph` → `tool_evidence`）。由 `core/domain` 的 `WriteCoordinator` 协调写事务，并通过 `core/engine.SQLiteHandles` 向 `core/engine/native` 共享读写连接池与事务入口。
- **SQLite WAL 限额**：凡开启 SQLite WAL 的生产代码必须显式配置 `PRAGMA journal_size_limit`（或经共享 opener，`TestGoSQLiteWALJournalSizeLimit` 强制检查）。
- **历史库只读保护**：由统一入口 `core/domain.ValidateStorePath`（`core/domain/store_path.go`）只读校验库路径与版本，拒绝打开旧 `~/.memlane/library`、`.local/daily/official-store`、带 Cognee 标记的历史库及 `<v30` 旧库（v30 前迁移代码已退役）；`Engine == ""` 默认 `native`，显式 `cognee` 返回退役错误。
- **状态字段粒度**（详见[数据库状态字段准则](../docs/architecture/boundaries.md#database-state-rules)）：
  - 定字段前先列场景：凡等待原因、执行方、失败位置或恢复动作不同的运行态，必须能用结构化字段直接查库区分（前台可合并展示）。
  - 独立成败分别记账：采集与提炼各自记录状态与错误；单库 v31 中每组记忆、词法索引（含 `synonym_tokens` 与轨迹增强 `qa` 块）与回执在同一事务原子提交，失败重试复用已提交小组回执、零重调已通过小组的 LLM。
  - 每阶段留证据：领取、发出、引擎确认开始、超时未知分别可查；请求超时且结果未知时保留最后确认阶段并标明待核对。
- **日期口径与换版边界**：目录展示日期优先取 `core/domain` 锁定日期（GET 纯只读无写副作用）；`state`/`pitfall` 带 `state_key` 同键自动刷新时更新来源日期并原子迁移召回计数；单趟零图谱提炼（`coding_distill.txt` / `document_distill.txt` + Rejecter-Gate 拒收 `code_derivable`/`not_durable` 噪音 → `reviewed_empty`）后的全证据三路裁决（`LessonAdjudication`：`keep` / `drop_duplicate` / `supersede`，候选集合为 `FTS5 Top-8 UNION state_key UNION shared code_anchors`）可在同 `MemoryPublisher` 事务内对候选白名单内同数据集 `kind='memory'` 旧条目显式标为 `superseded`、删除旧 `search_chunks`/`search_fts` 并保留 `memories` 历史正文（`direct` 与 `common` 除外）；除此之外的删除/合并/跨项目移动须用户明确确认。

## 3. 宿主接入、ACL 与双态健康

- **网关唯一裁决与单一控制面（方案 C）**：控制面统一使用单一 `/api/*` 路由（含两步宿主接入 `/api/connections/{id}/{preview,apply}`；外部契约 `/v1/chat/completions`、`/mcp`、`/ingest`、`/recall`、`/session-end` 保持兼容）；采集准入、项目 ACL（`none`/`read`/`maintain`）、去重与入队 100% 在 `core/gateway` 裁决，`core/hooks` 保持无状态哑转发。
- **Pure-Pull 提炼与声明式结算**：后台提炼按 `BridgeDriver` + `FaultClass` + `CompletionProvider` + 声明式 `DecideSettlement`（`inbox_worker.go`）+ `MemoryPublisher`（`core/engine/native/extract.go`）组织，每组在单库事务内原子落盘。
- **零默认项目授权**：电脑级连接仅建立身份与凭据，不授予已有项目或通用记忆权限；`ml-user-profiles` 始终拒绝 Agent 访问；权威拒绝（403）与传输/策略未知必须严格区分。
- **网关与引擎解耦**：`/api/health` 区分 `ready`/`starting`/`degraded`/`exited`；引擎启动失败或退出不静默自启，网关保持存活提供只读浏览与采集入队。
- **投影一致性**：同一接口的 SQLite 投影与回退路径必须共用文档分类与排除规则，禁止将用户画像或低信号记录误计入项目待提炼候选。

## 4. 模型参数、代理与可观测性

- **参数原样传递**：未配置的采样/输出参数保持未配置，严禁补显式 `0`/`1` 等默认值；桥接模式不开放不受支持字段；直连用户显式填写的 `0` 必须保留。
- **保存 / 验证 / 激活分离**：保存草稿与同步可取消验证（`POST /api/generation/validate`）均不改变运行期唯一 `active`；激活通过同步原子 `POST /api/generation/activate` 完成。2A Agent CLI Bridge（`kit/agents/bridge/` + `core/gateway/completion/`）与直连 Provider 共用原生提炼配置契约（`core/engine/native/model.go`、`completer.go`、`completion_provider.go`），隔离旧配置与凭据。
- **脱敏错误链与诚实状态**：跨层关联操作 ID / 任务 ID / 阶段，仅记录安全原因码，严禁泄露 raw error、正文、认证或用户路径；不得把未知推断为零，也不得把 SDK 参数拒绝或重试误报为模型慢。

## 5. 必跑验证与深入契约

- 改动模型配置编译、请求构造、探针、切换或代理时必跑：`sh scripts/go.sh test ./core/... ./kit/agents/...`
- 常规改动跑 `sh scripts/devtool.sh check --changed`；涉及并发所有权或锁变更时对受影响包加跑 `-race`。
- 深入契约：[MCP 工具](../docs/architecture/mcp.md) · [提炼流水线](../docs/architecture/memory-extraction-pipeline.md) · [采集规则](../docs/architecture/agent-capture-policy.md) · [有效模型契约](../docs/architecture/agent-effective-model-contract-20261118.md) · [单库 v31 DDL](../core/domain/unified_schema.sql)
