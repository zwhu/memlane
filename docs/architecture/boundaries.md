# Memlane 架构边界契约

- **状态**：Phase B Post-B1 现行架构边界契约
- **定位**：定义 Memlane 现行系统与后续演进的**硬性架构边界、语言边界、模块依赖方向与代码规模预算**。
- **关联文档**：
  - 现行系统架构全景与源码映射：[overview.md](overview.md)
  - 机械守护与巡检规划：[架构治理](../engineering/architecture-governance-and-py-freeze.md)（`DG002–DG007`、`arch_guard_test.go` 与现行 ML 规则）
  - 领域唯一术语表：[CONTEXT.md](../../CONTEXT.md)

> **执行口径**：分层依赖和代码规模由 `arch_guard_test.go`、`tools/devtool/diff_guard.go`（`DG005` / `DG006`）与 `tools/devtool/lint.go` 检查。数据库状态的粒度在设计审查和场景验收时核对。所有新功能与缺陷修复必须遵守本契约。

---

## 1. 五项核心边界决策

1. **进程与语言边界（纯 Go 单二进制，全仓零 `.py`）**
   - `cmd/memlane` 统一提供 `app`、`daemon`、`hook`、`mcp`、`setup`、`dev`。桌面端具备生产态 `RequestSingleInstanceLock` 与开发态按库隔离的 `.app-instance.lock`。后台取得 `.service-owner` 锁并清理过期 `cache/daemon-run`，先监听网关，再在进程内初始化原生引擎。统一 `OwnerCodec` 兼容 `.daemon-owner.json` 与 `.memlane-dev-owner.json`。
   - **双态运行模型**：网关（`gateway_ok`）与记忆引擎（`engine_ok`）解耦；`/api/health` 区分 `ready` / `starting` / `degraded` / `exited`，`/v1/capabilities` 非阻塞返回缓存快照并随引擎就绪递增 `capabilities_epoch`，`/v1/runtime/monitor` 透出 `engine_phase`、`startup_error` 与完整收件箱积压/暂停状态；引擎启动失败或退出不静默自启，网关保持存活继续提供只读浏览与采集入队。
   - **全仓语言边界**：Phase C Stage 2 删除全部 16 个 Python 文件，仓库含 `0` 个 `.py` 文件。产品运行时零 Python、Cognee、uv、venv。非 Go 功能代码限于 `engine/agents/pi/` TypeScript 扩展、`web/official-graph/` 沙箱图谱与 `web/website/` 静态官网。
   - **工程工具隔离**：`tools/devtool/` 仅依赖 Go 标准库，与产品包双向隔离。以薄 POSIX sh 包装器 `scripts/devtool.sh` 与 `scripts/bootstrap.sh` 提供工程与自举入口。
2. **宿主接入负边界（方案 C：统一 Go `memlane hook` + 极简扩展 + 标准 MCP）**
   - 宿主侧彻底与 Cognee 官方插件及跨代旧插件兼容脱钩，不再向宿主分发 Python Hook 脚本、本地补采队列或运行时补丁。
   - 支持 Shell Hook 的核心宿主（TRAE CN、TraeX、Codex、Antigravity 等）统一配置调用本机 Go 子命令 `memlane hook`（`core/hooks`）；无 Shell Hook 的宿主（`pi`）仅保留极薄无状态事件转发扩展（`engine/agents/pi/`）；其余长尾宿主统一走 Go 网关原生暴露的标准 `/mcp`（`core/gateway/mcp`）。
   - 升级 Memlane 二进制即自动升级全部 Hook 逻辑，彻底消灭多代旧插件降级兼容分支与历史插件清单快照。
3. **产品与状态模型边界（极简两层模型，砍掉重型消息/补采状态机）**
   - 内容流收敛为极简两层：**原始采集记录（Capture） → 结构化记忆（Memory）**。
   - 宿主上报后，Go 网关校验项目与权限，在同一事务中将获准的问答、工具原文及当时的投递决定写入 `conversation` 的消息行。schema v10 起，桌面可立即阅读已接收的会话。待投递材料由 worker 按消息领取，同一数据集的重提炼串行，不同项目可并行。多 worker 配置给快写入保留至少一个执行槽。自动 Trace 在写入前先检查项目生效设置和自动处理权限（L1），再跳过低信号调用（L2）。只有通过判断的候选进入隐私检查，命中才产生过滤审计。获准保存的自动工具记录作为会话证据投递到原生引擎。手动采集和显式保存沿用各自规则。手动工具建图限于缓存中仍可处理的已预览范围。桌面知识目录的发布阶段与最近可见快照记在 `catalog` 的同一条数据集记录。
   - 异常仅表达“最近失败原因 + 一键重试”，不再维护重型消息运营后台；当 `Ingest` + `Extract` 已全部成功、仅最后的目录发布失败时，独立记录至 `catalog.publish_phase` 和 `catalog.publish_error`（重试仅重跑目录发布，零重调 LLM）。
4. **记忆引擎边界（引擎无关 6 组原语）**
   - Go 领域层与接入网关经由 `core/engine` 的 `MemoryEngine` 接口交互，引擎内部实现保持隔离。
   - 唯一运行实现为内嵌的 `core/engine/native`。配置 `Engine == ""` 时默认 `native`，显式配置 `cognee` 返回退役错误。
5. **跨 App 通用能力隔离（`kit/*` 零业务依赖，暂不提前拆仓）**
   - 将 UI 框架、Agent 检测与接入、AI 辅助安装与进程守护沉淀在独立的 `kit/*` 分层中，为未来复用至新 App 保留干净切口。
   - 现阶段不另建独立仓库、不做过度泛化抽象，只严格执行单向依赖红线。

---

## 2. 现行分层与单向依赖图

系统自底向上划分为三段，依赖方向**严格单向**（上层依赖下层，同层禁止循环依赖，下层严禁反向 `import` 上层）：

```text
======================== 通用底座层 (kit/* · 零 Memlane 业务依赖) ========================
  kit/ui            MyGo 组件库、主题令牌、动效原语、虚拟列表、弹窗与托盘外壳
  kit/agents        本机 Agent 发现、安装检测、配置安全读写、冲突检测与 CLI 模型代理 (bridge/)
  kit/aiinstaller   本机归档完整性校验、私有文件、系统代理及诊断输出 (cli/)
  kit/daemon        .service-owner flock 单实例锁、Setsid 进程组守护、日志截尾与退出策略

=========================== Memlane 领域与应用层 (Go 单二进制) ===========================
  core/engine       引擎无关抽象接口 MemoryEngine（6 原语）+ 进程内原生实现 core/engine/native
  core/domain       极简两层模型、项目注册与独立主体 ACL、单点私有 SQLite WAL (memlane.sqlite3)
  core/gateway      本地唯一入口：/api/* (/v1/*)、/ingest、/recall、/mcp、/v1/chat/completions
  core/profiles     各 AI 来源独立用户画像导出与存储
  core/hooks        方案 C 宿主 Hook 事件解析与无状态转发
  core/setup        安装路径与品牌常量
  app/              桌面 UI 组合根 + 6 个无环子包 (shell/overview/reading/search/graph/settings) + api/
  cmd/memlane       单一 Go 二进制入口（app | daemon | hook | mcp | setup | dev）

=========================== 宿主扩展与沙箱画布 (非 Go 最小区) ===========================
  engine/agents/pi  pi 宿主极薄无状态 TypeScript 事件转发扩展（~130 LOC）
  web/official-graph 沙箱图谱 WebView（仅消费标准 {nodes, edges}，无凭据、无直连网络）
```

### 机械强制依赖红线

以下全部规则已在 [arch_guard_test.go](../../arch_guard_test.go)、[diff_guard.go](../../tools/devtool/diff_guard.go) 与 [lint.go](../../tools/devtool/lint.go) 落地，通过 Go 全量测试、改动门禁与提交钩子拦截。全仓零 Python 守卫细节见[开发说明](development.md#全仓零-python-守卫)：

| 规则 | 硬约束 | 机械执行点 |
| --- | --- | --- |
| **通用层零业务污染** | `kit/*` 下任何包**严禁** `import` 根模块、`core/*`、`app/*` 或 `internal/*` | `arch_guard_test.go` + `DG006` |
| **领域层无 UI 依赖** | `core/*` **严禁** `import` `app/*` 或 `kit/ui` | `arch_guard_test.go` + `DG006` |
| **UI 层无环隔离** | `app/shell` 禁止导入 `app` 控制器；`overview`/`reading`/`search`/`graph`/`settings` 禁止互相导入或反向导入 `app` 根包；`app/settings` 仅允许白名单依赖 | `arch_guard_test.go` |
| **引擎隔离** | `core/engine/native` 的现有导入方限于原生引擎自身与 `cmd/`。原生包的仓内依赖限于 `core/engine` 接口及原生引擎自身，全仓禁止导入 `core/engine/cognee`，`core/engine/*` 禁止反向导入 `core/domain` | `TestArchitectureImportBoundaries` + `DG006` |
| **全仓零 `.py`** | Phase C Stage 2 契约覆盖整个仓库 | `TestZeroPythonInRepo` + `DG005` |
| **工程工具隔离** | `tools/devtool/` 仅用 Go 标准库，禁止与产品包互相导入 | `TestArchitectureImportBoundaries` + `DG006` |
| **SQLite WAL 限额** | Tier-A Go 生产代码凡开启 SQLite WAL 必须显式配置 `PRAGMA journal_size_limit`（或经共享 opener） | `TestGoSQLiteWALJournalSizeLimit` |

---

## 3. 宿主接入与 Cognee 冲突处理边界

### 3.1 宿主接入原则
- **唯一决策点**：是否允许采集、项目权限校验（`none` / `read` / `maintain`，坚持电脑级连接零默认项目授权红线）、去重与入队，100% 在 Go 接入网关（`core/gateway`）一处裁决；宿主侧保持无状态哑转发。
- **项目初始授权（方案 A）**：电脑级连接仅建立 Agent 身份与凭据，对已有项目、通用记忆及受保护项目 `ml-user-profiles` 的权限均为 `none`。创建或一键加入新的非保护项目时，项目与初始 ACL 在同一事务写入，活跃 Agent 默认获得 `maintain`（读写），用户可在「创建项目」中逐个关闭授权。通过 `dataset_id` 或 `code_dataset_id` 关联已有数据组时，省略 `agent_access` 会保留既有默认权限及仍存的项目 ACL，默认权限为 `none` 的已接入 Agent 不会获得方案 A 的 `maintain`。移除项目会清理该项目原有的 ACL 覆盖。显式提供 `agent_access` 时按该字段设置初始授权。`ml-user-profiles` 始终拒绝 Agent 访问，创建时只接受 `none` 初始授权。
- Hook 自动采集与 MCP `remember` 分别校验各自的授权条件，随后由 `core/domain` 在同一事务中核对采集回执、检查新增积压的条数与字节数并登记任务。相同请求重放可取回已有任务；MCP 可在原请求内执行新任务并返回保存结果。
- **Agent 模型代理归 Go**：`agent_bridge` 作为本地 OpenAI 兼容 HTTP 接口转发至本机 Agent CLI 子进程，已由 `kit/agents/bridge` 与 `core/gateway/completion` 实现，不再依赖 Python 补全端点。
- **仅改受管项**：安装与配置写入只修改明确带有 Memlane 受管标识的条目，严禁触碰用户无关第三方插件、MCP、密钥与历史会话。

### 3.2 用户已安装 Cognee 时的分级冲突策略

先区分物理边界：**用户本机独立安装的 Cognee 软件包、Docker 容器或云端账号与 Memlane 物理隔离，完全不冲突，不得提示用户删除**。仅针对**宿主 Agent 内的记忆插件 / Hook / MCP 挂载点**执行冲突检测与分级处理（实现见 `kit/agents/conflicts.go`）：

| 冲突类别 | 识别口径 | 处理边界 |
| --- | --- | --- |
| **1. 旧版 Memlane 派生 Cognee 插件** | 含 Memlane 受管标识（如 `memlane-cognee`、`memlane_cognee`、`memlane-memory` 等受管标记） | 在连接变更预览中明示「将旧版 Memlane 插件迁移替换为 `memlane hook`」，用户确认后由 Memlane 原子替换并清理旧插件 |
| **2. 用户自装第三方 / 官方 Cognee 插件或 Hook** | 宿主配置中存在非 Memlane 受管的 `cognee` 插件、Hook 或 MCP | **默认拦截叠加，严禁静默删除或覆盖**：界面明确展示冲突插件名与精确配置文件路径，说明并存会导致重复采集与双份注入；引导用户停用/移除后重新检测（若提供辅助停用，须经二次预览确认且仅移入备份目录而非不可逆删除） |
| **3. 其他无关第三方插件 / MCP** | 非记忆冲突条目 | 零改动、零提示 |

---

## 4. 可替换记忆引擎接口边界（`MemoryEngine`）

[引擎接口](../../core/engine/engine.go) 向领域层暴露 **6 组引擎无关原语**，由[原生引擎](../../core/engine/native/engine.go)在 Go 守护进程内实现：

1. `Health()`：引擎就绪状态、版本、运行模式、模型摘要、存储路径与能力标记。
2. `Ingest(scope, kind, idempotency_key, content, source_meta)`：写入原始采集材料（`capture_qa` / `capture_trace` / `document`），返回引擎侧稳定标识与去重结果。
3. `Extract` 按当前激活的模型配置提炼。 `documents` 接收 `doc_ids`，`sessions` 与 `tool_graph` 接收 `session_ids`，`conflict_review` 以数据集为目标。
4. `Search(scopes, query, filters, limit)`：FTS5 词法或图谱联合召回，返回标准化命中列表与出处引用。
5. `ListItems / GetItem / DeleteItem(scope, item_id)`：原始记录与结构化记忆条目的受授权读取与删除。
6. `Graph(scope, filter)`：返回引擎无关的标准 `{nodes, edges}` 图谱载荷供 `web/official-graph` 沙箱渲染。

**原生引擎能力**：

- **检索范围**涵盖 FTS5 记忆和授权知识图谱。原生 v4 退役静态代码结构索引。 [迁移](../../core/engine/native/migration_v4.go) · [检索](../../core/engine/native/search.go)
- **`tool_graph=true`**：原生实现 `ToolGraphPreviewer`、`ToolGraphBatchEngine` 与 `Extract(tool_graph)`。`raw_entries` 以 `tool_graph_state`、`tool_graph_doc_id`、`tool_graph_op_id` 维护独立于 `distill_state` 的水位。补图保留源 `node_set` 标签并与 `tool_graph` 合并，空图标记为 `skipped`。重启时将未提交的 `staged` 释放回 `pending`。图谱清理按文档溯源回收失去有效来源的边和无边实体。[工具图谱](../../core/engine/native/tool_graph.go) · [引擎恢复](../../core/engine/native/model.go) · [图谱溯源](../../core/engine/native/graph.go)

**存储真相与记忆日期边界**：

- **原生记忆存储。** `memory.sqlite3` 使用 Native Schema v7、`0600`、WAL 与 `journal_size_limit`，包含记忆文档、来源条目、分块、实体、关系和提炼回执，词法索引为 `chunks_fts` 与 `graph_fts`。v5 加入来源短语，v6 卸载历史 vec0 虚表并把图谱索引改为 `graph_lexical`。v7 增加引擎私有的会话提炼暂存。 [原生 DDL](../../core/engine/native/schema.sql) · [会话工作暂存](../../core/engine/native/session_work.sql)
- **Memlane 自有治理状态**：Go 网关单点独占读写 `memlane.sqlite3`（`0600`、WAL 与 `journal_size_limit`）。新建原生库默认 `~/.memlane/library-native`。旧 `~/.memlane/library`、`.local/daily/official-store` 及带 `cognee_db`、`cache.db`、`cognee.lancedb`、`cognee_graph_kuzu` 等标记的历史库只读保护，原生启动拒绝打开。
- **词法图谱索引。** `graph_fts` 索引 `graph_lexical` 的实体及关系文本。混合检索还可从 FTS5 命中文档经 `edge_sources` 做一跳跨文档扩展，支持分块排在直接词法命中之后。 [检索编排](../../core/engine/native/search.go)
  - 受来源约束的事实、冲突及通过边溯源得到的支持分块，均须有符合当前检索过滤条件的有效非代码文档来源。查询带有 `node_sets`、`kind`、`session_id` 等文档过滤条件时，无边独立实体也必须有符合条件的当前有效非代码支撑文档，通过文档的 `graph_entity_ids` 校验。
  - `PureLegacy` 兼容例外适用于没有代码文档历史的非代码数据集，且查询未附加文档过滤条件。早期未写入 `graph_entity_ids` 的无边历史实体可以作为独立实体出现在实体列表中。事实、冲突和支持分块仍须满足来源要求。[检索编排](../../core/engine/native/search.go)
- **物理表与版本**。`memlane.sqlite3` Schema v29 共四张物理表。`registry` 保存项目、Agent、授权、模型配置和全局设置。`catalog` 保存数据集快照与发布、文档、来源证据和召回计数。`conversation` 保存会话归属、归档消息、每个数据集／Agent／用户／会话的一条归档汇总、过滤记录。`operations` 保存操作、回执、命中明细及未关联工作区发现记录。`discovered_workspace` 记录强制满足 `op_status IS NOT NULL AND op_status IN ('pending','linked','dismissed')`，启动时修补缺少此约束的旧 v25 库，将历史 `NULL` 状态回填为 `'pending'`。SQLite 的 `PRAGMA user_version` 与 `schema_meta` 视图共同记录库版本，`registry` 全局行保存建库与升级时间。旧名称作为只读视图提供现有字段，模型操作回执按各自的编号和命名空间索引。[可执行表结构](../engineering/database-four-table-design.sql) · [工作区发现迁移](../../core/domain/discovered_workspaces.go) · [迁移与读写成本](../engineering/database-consolidation-todo.md)
- **v28 归档回填。** 启动事务在归档触发器就绪后，依据 MCP 的稳定任务 ID 和完整主体定位历史显式保存。正文可用的 QA、Trace 补登记归档，正文缺失的标为 `legacy_missing`。同主体已有墓碑时，将已证实的历史 MCP 行转为保留任务身份的墓碑并清空正文。缺失正文且无法证明引擎用户为空时，清除进入 `needs_review`。来源无法证明的行保持原状态。回填与版本在同一事务提交，之后才启动 worker。四张物理表、索引、触发器和 Native Schema 沿用原结构。 [数据迁移](../../core/domain/remember_archive.go)
- **记忆日期口径与同键刷新契约**：目录展示日期优先取 `core/domain`（`memlane.sqlite3`）锁定日期（`system_metadata` 优先于用户可编辑 `external_metadata`，GET 目录纯只读无写副作用），其次取原生 `session_date`，缺失时回退 `createdAt` 对应本地日历日（`createdAt` 单独保留）。对同 `doc_id` 重扫/回填锁定该文档自身最早来源日期；对 `state` / `pitfall` 且带 `state_key` 的同键自动替换，新 `doc_id` 采用本次来源证据日期并同步更新 `catalog` 中的同键来源证据，同时原子迁移旧文档的召回计数，避免「新内容、新出处、旧日期」倒挂。旧读接口分别通过 `keyed_provenance` 和 `recall_doc_counts` 视图取数。其他类型（`convention` / `constraint` / `location` / `change`）可并存。
- **v29 文件读取索引退役。** 启动事务删除 `file_read` 派生行、查询视图和四个专用索引。保留原始 Trace、归档汇总、entry 索引以及两列和相关 CHECK。升级提交后回退需恢复一致的升级前备份。 [迁移](../../core/domain/migration_v29.go)
- **后台自动遗忘（已确认，待实现）。** 空闲审查发现图谱冲突后，核对同一项目中新旧提炼记忆的正文及原始证据。若两者适用范围一致，且新结论已完整取代旧结论，即使 `state_key` 不同也自动将旧条目标为 `superseded`，记录接替它的新条目，保留旧正文供遗忘盒子读取。仅替代一条图谱关系、仅部分结论过期或证据不足时，保留旧记忆。除同键自动刷新及本项自动遗忘外，AI 提出的合并、覆盖、删除或跨项目移动仍须用户明确确认。[遗忘盒子](../product/product.md#遗忘盒子)

---

<a id="database-state-rules"></a>

### 4.1 数据库设计准则：状态字段的粒度

**设计数据库时，状态字段要尽可能详细，足以区分实际运行中会遇到的各种情况，让后续排查问题的人能直接从数据库判断发生了什么、卡在哪一步。** 这条准则适用于所有业务表。前台可以把多个状态显示为同一个标签。

- **定字段前先列场景。** 对每个状态写清楚记录的对象、谁在什么条件下写入、接下来要等谁。两种情况只要等待原因、执行方、失败位置或恢复动作不同，就必须能用持久化的结构化字段分别查出来。自由文本日志可补充细节。
- **各自可能成功或失败的工作，分别记录状态。** 例如同一条消息可以同时是“原文采集成功”和“提炼失败”。提炼失败时保留采集回执，并记录提炼失败的阶段、原因及时间，以便只重试提炼。
- **每个阶段都要有对应的证据。** 例如 worker 领取、请求发出、引擎确认开始，可以都显示为“提炼中”，但库中要能分别查出。跨进程时用同一次尝试的标识关联确认与时间。请求超时且结果未知时，保留最后确认的阶段，标明结果待核对。

设计审查时，选两条前台显示相同、实际需要不同处理的记录。例如一条被 worker 领取后尚未发出，另一条已由引擎确认开始。只查数据库就应能区分两者，指出各自应从哪一步排查。如果两条都只能查到 `processing`，状态字段还需要细化。

### 4.2 采集消息的存储与调度

| 要查的问题 | 查哪里 |
| --- | --- |
| 原文有没有保存，属于谁 | `conversation` 的消息行按 `capture_key` 查消息，按 `id` 查已发给宿主的任务。核对项目、数据集、Agent、原始消息 ID、采集阶段和引擎条目 ID。 |
| 这条问答是否已经提炼 | 同一行的 `extract_phase` 记录消息本身的提炼阶段。会话可以一次处理多条问答。只有本次认领且有对应引擎证据的成员才能确认成功。 |
| 为什么还在等待 | 查本次作业的到期时间、批次和尝试标识、最后确认阶段与错误。同一会话中新到的消息可以进入后一批。 |
| 本批何时开始排队、为何入队 | v26 的 `extract_queued_at` 是实际就绪入队时刻，`extract_trigger_reason` 区分等待、自动阈值、兜底、冷却、会话结束、手工、重试或旧库回填。 |
| 一次领取属于哪片、上次推进在何时 | v26 的 `extract_slice_index` 标识批内领取片序号（0 为尚未分配），`extract_last_progress_at` 记录前片成功后续片等待的起点。 |
| 已归档工具读取了什么 | 在授权会话内使用 `read_archive` 读取原始 Trace，可用 `contains` 筛选已保存的正文。 |
| 提炼结果未知的提醒是否已忽略 | 查该尝试的 `extract_reminder_ignored_at`。忽略会解除同一会话后续批次的等待条件，原文、提炼结果和核对时间各自保留。新尝试再次出现未知时重新提醒。 |
| 为什么已保存的内容还没有出现在列表 | 按 `dataset_id` 查 `catalog` 的 `dataset` 行，读取 `catalog_version`、`publish_phase` 与 `publish_error`。发布失败后只刷新目录。 |
| 旧记录能证明什么 | v8 的回执、收件项与会话作业升级时归并。只有保存回执的旧记录仍可去重；缺少逐条提炼证据的历史材料保留未知。 |

项目详情的 `inbox.extraction_reminder` 提供当前可见提醒及其快照指纹。忽略时只核对并隐藏当时的尝试，后来到达的提醒继续显示。如果原尝试已被替换，则刷新提醒。相同指纹可重复提交。核对接口仍可独立检查提炼回执。

查一条消息时，采集键能定位同一份保存回执。下面的只读查询同时给出消息结果、批次尝试及最后一次引擎确认。

```sql
SELECT message_id, capture_phase, entry_id, extract_phase,
       extract_work_phase, extract_batch_id, extract_attempt_id,
       extract_ready_at, extract_queued_at, extract_trigger_reason,
       extract_slice_index, extract_last_progress_at, extract_dispatched_at, extract_engine_waiting_at,
       extract_engine_started_at, extract_result_unknown, extract_error,
       extract_checked_at, extract_reminder_ignored_at
FROM conversation
WHERE record_kind = 'message' AND capture_key = ? AND capture_key <> '';
```

`dispatched` 表示 Go 已发出请求。`engine_waiting` 表示引擎已收到该次请求，正在等待数据集执行锁。`engine_started` 表示引擎确认已取得锁并进入该次执行。Go 按尝试标识采样进度，极短的阶段可能在两次读取之间结束。请求中断时，`extract_result_unknown` 与最后确认的阶段一起解释结果。会话收尾可以借用已有消息关联批次，`extract_phase` 仍单独表示这条消息的提炼事实。

### 会话提炼暂存与重试

v29 会话提炼按项目、逻辑批次、作用域和已领取成员标识同一份工作。引擎在开始前保存分组顺序、本次参考词表和相似经验，按原文版本、模型、输出语言和提示词核对复用条件。每组通过校验即可保存，包括没有新经验的结果。只有所有组齐备，记忆、图谱、逐条回执和暂存清理才在同一事务提交；目录发布继续使用已有的发布回执。

**EX-09（v30 单库）**：每个小组独立提交。记忆、图谱、词法索引、组回执和该组原文处理状态在同一事务写入，提交后即可召回和浏览。无新经验的小组也提交回执。后续组失败时保留已提交结果，重试依据原文版本、组输入摘要和已提交回执复用结果。提交事务重新核对项目与 Agent 授权、领取批次及原文版本。撤权生效后，未提交的小组不得发布。迟到结果仅在领取仍有效时可以提交，匹配的已提交回执用于幂等确认，旧领取不得覆盖新领取的状态。

每组限定可引用的真实原文编号。工具记录中的可摘录值与字段标签分开。引文明确只匹配本组另一条原文时，该组需要纠正。留空、无法匹配和多处匹配在安全诊断中区分。明确的生成结果错误允许自动纠正一次，开始纠正时即保存此次领取；耗尽后由新的手动重试授权。单次答复格式错误只影响该组，确认模型拒绝合并输出格式后才记住拆分策略。

核对提炼结果会读取正式回执。v29 引擎能证明原尝试在重启前终止且整批尚未发布时，核对将该尝试标为可重试的已知失败。手动重试继续使用仍有效的小组暂存。旧失败批次首次重试需要计算原有小组。

项目页的“核对并重试失败项”会核对问答的官方处理进度，并重试该项目已明确失败的任务。引擎能够给问答提供逐条进度证据。直接文档和显式工具图谱请求发生超时后，若缺少足以确认该次完成的证据，记录保持待核对。

字段及索引以 [四表字段与索引](../engineering/database-four-table-design.sql)和[消息迁移](../../core/domain/conversation_messages_migration.go) 为准，认领与结项见 [会话批次调度](../../core/domain/capture_batches.go)。

---

## 5. 代码体量预算与阶段对照

以重构前 `b1a82e0` 基线（生产 + 脚手架 **122,482 行**，其中 Python 生产代码 41,945 行、脚手架 14,967 行）为参照，Wave 0–4 已完成语言与模块边界收口，各分层长期受以下预算约束（后续演进触及上限前须先清理存量债务）：

| 分层 | 重构前基线 (`b1a82e0`) | Wave 4 后实测 (非测) | 长期目标上限 | 现状与持续收敛重点 |
| --- | ---: | ---: | ---: | --- |
| **全仓 Python** | 41,945 *(原 Python 生产)* | 3,229 *(历史薄壳)* | **0** | Phase C Stage 2 删除全部 16 个剩余脚本，由 `DG005` 与 `TestZeroPythonInRepo` 守护 |
| **Go 底座 + 领域 + 入口** (`kit/*` + `core/*` + `cmd/` + 存量 `internal/`) | 16,635 *(原底座)* | 42,425 *(含 `internal/` 11,040)* | **≤ 18,000** *(远期瘦身)* | 已接管原 4 万行 Python 全部控制面/网关/存储/代理，并收敛统一 `OwnerCodec` 与 Gateway-First 守护；后续继续收拢 `internal/*` 残留并精简冗余代码 |
| **Go 原生桌面 UI** (`app/`) | 41,404 *(`simpledesktop`)* | 41,399 | **≤ 22,000** *(远期瘦身)* | 已完成 6 个无环子包拆分与 `arch_guard_test.go` 隔离；后续持续收敛大文件与旧 UI 样板 |
| **图谱画布 + 极薄宿主扩展** (`web/official-graph/src` + `engine/agents/pi`) | 7,469 *(含 vendor 5,487)* | **239** *(自研源码)* | **≤ 4,000** *(自研)* | 已达标；已淘汰 OpenCode 厚插件与历史补丁 |
| **工程脚手架** (`scripts/`) | 14,967 | **2,339** | **≤ 2,500** | 已达标；日常运维收归 Go，工程入口由 POSIX sh 包装 |

---

## 6. 跨 App 可复用模块（`kit/*`）

以下通用能力已落入零业务依赖的 `kit/*` 分层，**现阶段保持接口干净与 `arch_guard_test.go` 零业务依赖红线，不提前拆仓**：

- **`kit/ui`**：MyGo 桌面自绘基础组件、双外观令牌、动效原语、虚拟列表、托盘与窗口框架。
- **`kit/agents`**：各家 Coding Agent 自动检测、版本识别、受管配置预览与原子读写、三级第三方冲突识别、CLI 模型代理封装（`kit/agents/bridge`）。
- **`kit/aiinstaller`**：负责本地归档校验、私有文件操作、系统代理及脱敏诊断输出（含 `kit/aiinstaller/cli`）。发行包内嵌原生引擎，首次启动直接打开或创建双 SQLite 库。
- **`kit/daemon`**：macOS 单实例独占锁、进程组生命周期管理、日志截尾与防抖健康检查。
