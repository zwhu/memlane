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
   - `cmd/memlane` 统一提供 `app`、`daemon`、`hook`、`mcp`、`setup`、`dev`。桌面端具备生产态 `RequestSingleInstanceLock` 与开发态按库隔离的 `.app-instance.lock`。后台单进程 `kit/daemon` 取得 `.service-owner` 锁并清理过期 `cache/daemon-run`，先监听网关，再在进程内初始化原生引擎。统一 `OwnerCodec` 兼容 `.daemon-owner.json` 与 `.memlane-dev-owner.json`。
   - **双态运行模型**：网关（`gateway_ok`）与记忆引擎（`engine_ok`）解耦；`/api/health` 区分 `ready` / `starting` / `degraded` / `exited`，`/api/capabilities` 非阻塞返回缓存快照并随引擎就绪递增 `capabilities_epoch`，`/api/runtime/monitor` 透出 `engine_phase`、`startup_error` 与完整收件箱积压/暂停状态；引擎启动失败或退出不静默自启，网关保持存活继续提供只读浏览与采集入队。
   - **全仓语言边界**：Phase C Stage 2 删除全部 16 个 Python 文件，仓库含 `0` 个 `.py` 文件。产品运行时零 Python、Cognee、uv、venv。非 Go 功能代码仅限于 `core/hooks/assets/pi/` TypeScript 扩展与 `web/website/` 静态官网。
   - **工程工具隔离**：`tools/devtool/` 仅依赖 Go 标准库，与产品包双向隔离。以薄 POSIX sh 包装器 `scripts/devtool.sh` 与 `scripts/bootstrap.sh` 提供工程与自举入口。
2. **宿主接入负边界（方案 C：统一 Go `memlane hook` + 极简扩展 + 标准 MCP）**
   - 宿主侧彻底与 Cognee 官方插件及跨代旧插件兼容脱钩，不再向宿主分发 Python Hook 脚本、本地补采队列或运行时补丁。
   - 支持 Shell Hook 的核心宿主（TRAE CN、TraeX、Codex、Antigravity 等）统一配置调用本机 Go 子命令 `memlane hook`（`core/hooks`）；无 Shell Hook 的宿主（`pi`）仅保留极薄无状态事件转发扩展（`core/hooks/assets/pi/`）；其余长尾宿主统一走 Go 网关原生暴露的标准 `/mcp`（`core/gateway/mcp`）。
   - 升级 Memlane 二进制即自动升级全部 Hook 逻辑，彻底消灭多代旧插件降级兼容分支与历史插件清单快照。
3. **产品与状态模型边界（极简两层模型，砍掉重型消息/补采状态机）**
   - 内容流收敛为极简两层：**原始采集记录（Capture） → 结构化记忆（Memory）**。
   - 宿主上报后，Go 网关校验项目与权限，在同一事务中将获准的问答、工具原文及当时的投递决定写入 `messages` 表并同步维护 `sessions` 汇总，桌面可立即阅读已接收的会话。待投递材料由 worker 按消息领取，同一数据集的重提炼串行，不同项目可并行。多 worker 配置给快写入保留至少一个执行槽。自动 Trace 在写入前先检查项目生效设置（`tool_evidence`）和自动处理权限（L1），再跳过低信号调用（L2）。只有通过判断的候选进入隐私检查，命中才产生过滤审计。获准保存的自动工具轨迹作为会话证据投递到原生引擎。非 `btw` 的 AI 子会话（Antigravity `invoke_subagent`/`swarm`、Codex `multi_agent` v2 `SubagentStop`；Pi 维持主会话与 `subagent` 工具轨迹）自动采集默认落为 `delivery_purpose='archive_only'`（`extract_phase='not_required'`），完整保留原文归档与主子会话浏览但不自动触发 LLM 提炼；人类 `/btw`（`subagent_role='btw'`）继续自动提炼，手动单条问答提炼与显式 MCP `remember` 均照常支持。手动采集和显式保存沿用各自规则。
   - 异常仅表达“最近失败原因 + 一键重试”，不再维护重型消息运营后台。统一单库 v31 中，记忆、词法索引（含 `synonym_tokens` 与轨迹增强 `qa` 块）、组回执与原文处理状态在同一次 `WriteCoordinator` 事务内原子提交，提交后即可召回与浏览，不再需要独立的跨库目录发布阶段；单组失败重试依据已提交组回执复用前序小组结果，零重调已通过小组的 LLM。
4. **记忆引擎边界（引擎无关 5 组原语）**
   - Go 领域层与接入网关经由 `core/engine` 的 `MemoryEngine` 接口交互，引擎内部实现保持隔离。
   - 唯一运行实现为内嵌的 `core/engine/native`。配置 `Engine == ""` 时默认 `native`，显式配置 `cognee` 返回退役错误。
5. **跨 App 通用能力隔离（`kit/*` 零业务依赖，暂不提前拆仓）**
   - 将 UI 框架、Agent 检测与接入（含 2A CLI 模型代理）与单进程守护沉淀在独立的 `kit/*` 分层中，为未来复用至新 App 保留干净切口。
   - 现阶段不另建独立仓库、不做过度泛化抽象，只严格执行单向依赖红线。

---

## 2. 现行分层与单向依赖图

系统自底向上划分为三段，依赖方向**严格单向**（上层依赖下层，同层禁止循环依赖，下层严禁反向 `import` 上层）：

```text
======================== 通用底座层 (kit/* · 零 Memlane 业务依赖) ========================
  kit/ui            MyGo 组件库、主题令牌、动效原语、虚拟列表、弹窗与托盘外壳
  kit/agents        本机 Agent 发现、安装检测、受管配置安全读写与 2A CLI 模型代理 (bridge/)
  kit/daemon        .service-owner flock 单实例锁、Setsid 进程组守护、日志截尾与退出策略

=========================== Memlane 领域与应用层 (Go 单二进制) ===========================
  core/engine       引擎无关抽象接口 MemoryEngine（5 原语）+ 共享句柄 SQLiteHandles + 原生实现 core/engine/native
  core/domain       极简两层模型、项目注册与独立主体 ACL、统一 ValidateStorePath、单库 v31 (memlane.sqlite3) 与 WriteCoordinator
  core/gateway      本地唯一入口：单一控制面 /api/* + 外部契约 /ingest、/recall、/session-end、/mcp、/v1/chat/completions
  core/profiles     各 AI 来源独立用户画像导出与存储（含就近嵌入提示词 prompts/）
  core/hooks        方案 C 宿主 Hook 事件解析、无状态转发与嵌入资产（assets/pi、assets/skills）
  internal/         启动编排（bootstrap）、CLI（setupcli）、控制面传输（controlplane）、运行资产组合（runtimeassets）与更新检查（updates）
  app/              桌面 UI 根包（总览/阅读/搜索/托盘，项目四标签：记忆/原始记录/遗忘盒子/管理）+ 无环子包 (shell/settings) + api/
  cmd/memlane       单一 Go 二进制入口（app | daemon | hook | mcp | setup | dev）

=========================== 宿主扩展与静态官网 (非 Go 最小区) ===========================
  core/hooks/assets/pi  pi 宿主极薄无状态 TypeScript 事件转发扩展（~130 LOC）
  web/website           静态官网
```

### 机械强制依赖红线

以下全部规则已在 [arch_guard_test.go](../../tools/devtool/arch_guard_test.go)、[diff_guard.go](../../tools/devtool/diff_guard.go) 与 [lint.go](../../tools/devtool/lint.go) 落地，通过 Go 全量测试、改动门禁与提交钩子拦截。全仓零 Python 守卫细节见[开发说明](development.md#全仓零-python-守卫)：

| 规则 | 硬约束 | 机械执行点 |
| --- | --- | --- |
| **通用层零业务污染** | `kit/*` 下任何包**严禁** `import` 根模块、`core/*`、`app/*` 或 `internal/*` | `tools/devtool/arch_guard_test.go` + `DG006` |
| **领域层无 UI 依赖** | `core/*` **严禁** `import` `app/*` 或 `kit/ui` | `tools/devtool/arch_guard_test.go` + `DG006` |
| **UI 与传输层无环隔离** | `app/shell` 禁止导入 `app` 控制器；`app/api` 禁止导入业务核心（纯标准库契约包 `core/wire` 除外）、`kit/ui` 或 UI 子包；`app/settings` 禁止反向导入 `app` 根包且仅允许白名单依赖 | `tools/devtool/arch_guard_test.go` + `DG006` |
| **引擎隔离** | `core/engine/native` 的现有导入方限于原生引擎自身与 `cmd/`。原生包的仓内依赖限于 `core/engine` 接口及原生引擎自身，全仓禁止导入 `core/engine/cognee`，`core/engine/*` 禁止反向导入 `core/domain` | `TestArchitectureImportBoundaries` + `DG006` |
| **全仓零 `.py`** | Phase C Stage 2 契约覆盖整个仓库 | `TestZeroPythonInRepo` + `DG005` |
| **工程工具隔离** | `tools/devtool/` 仅用 Go 标准库，禁止与产品包互相导入 | `TestArchitectureImportBoundaries` + `DG006` |
| **SQLite WAL 限额** | Tier-A Go 生产代码凡开启 SQLite WAL 必须显式配置 `PRAGMA journal_size_limit`（或经共享 opener） | `TestGoSQLiteWALJournalSizeLimit` |

---

## 3. 宿主接入与受管配置边界

### 3.1 宿主接入原则
- **唯一决策点**：是否允许采集、项目权限校验（`none` / `read` / `maintain`，坚持电脑级连接零默认项目授权红线）、去重与入队，100% 在 Go 接入网关（`core/gateway`）一处裁决；宿主侧保持无状态哑转发。
- **项目路径路由与工作区隔离**：项目 `aliases` 写入、冲突校验及网关/MCP 路径匹配统一通过 `domain.CanonicalWorkspacePath` 解析最深现存祖先的符号链接（消除 macOS `/var` 与 `/private/var` 及符号链接目录错配，同时兼容测试用未落盘路径）。不同活跃项目（`status<>'unbound'`、`kind='project'`）禁止绑定相同的规范路径，创建、更新与新增别名在网关层与存储层同时以 `domain.ErrConflict` 拒绝；允许显式嵌套的父子目录（如 monorepo 根目录与子包），路径解析按最深祖先命中优先。若路径位于经纯 Go 双向 `gitdir` 及主仓 `.git/worktrees/<name>` 锚定校验确认为合法的派生 Git Worktree 内（`domain.ResolveGitWorktreeMainPath`），优先仅在 Worktree 根内匹配显式独立登记的项目（不越过 Worktree 根向外层父目录爬升），未命中时保留相对子目录自动映射回主仓库对应路径并再次按最深祖先匹配。`ResolveGatewayProject` 仅在 `project_id` 与 `workspace` 均为空时才回退 `session_binding`，非空但未匹配任何活跃项目的 `workspace` 直接返回 `domain.ErrNotFound`（不回落到旧项目）。多根 IDE 工作区（TRAE IDE `workspace_roots`、Antigravity 多项 `workspacePaths`）在缺少或无法唯一归属当前 `cwd` 时在宿主 Hook 侧 fail-closed 返回中性 `{}`，严禁盲取首个根目录或被外部 `project_id` 接管。
- **项目初始授权（方案 A）**：电脑级连接仅建立 Agent 身份与凭据，对已有项目、通用记忆及受保护项目 `ml-user-profiles` 的权限均为 `none`。创建或一键加入新的非保护项目时，项目与初始 ACL 在同一事务写入，活跃 Agent 默认获得 `maintain`（读写），用户可在「创建项目」中逐个关闭授权。通过 `dataset_id` 或 `code_dataset_id` 关联已有数据组时，省略 `agent_access` 会保留既有默认权限及仍存的项目 ACL，默认权限为 `none` 的已接入 Agent 不会获得方案 A 的 `maintain`。移除项目会清理该项目原有的 ACL 覆盖。显式提供 `agent_access` 时按该字段设置初始授权。`ml-user-profiles` 始终拒绝 Agent 访问，创建时只接受 `none` 初始授权。原生单库网关启动时若无已绑定通用记忆，自动绑定原生保留数据组 `common`（逻辑 id `memlane-common`，名称「通用记忆」），只建立数据组、不授予任何 Agent 权限；设置页「准备／核对通用记忆」（`POST /api/common` 仅带 `expected_revision`，或 `POST /api/common/reconcile`）幂等执行同一绑定并返回项目目录。
- Hook 自动采集与 MCP `remember` 分别校验各自的授权条件，随后由 `core/domain` 在同一事务中核对采集回执、检查新增积压的条数与字节数并登记任务。相同请求重放可取回已有任务；MCP 可在原请求内执行新任务并返回保存结果。
- **Agent 模型代理归 Go（2A）**：`agent_bridge` 作为本地 OpenAI 兼容 HTTP 接口（`/v1/chat/completions`）转发至本机 Agent CLI 子进程，由 `kit/agents/bridge`（`BridgeDriver` 注册表 + `FaultClass`）与 `core/gateway/completion` 实现，不再依赖 Python 补全端点。
- **仅改受管项与两步接入**：宿主配置变更统一走两步控制面接口（`GET /api/connections/{id}/preview` 预览差异 → `POST /api/connections/{id}/apply` 应用写入）；JSON/JSONC/TOML 配置读写保留注释并原子写入，只修改明确带有 Memlane 受管标识（`_memlane_managed`）的条目，严禁静默覆盖或删除用户无关第三方插件、MCP、密钥与历史会话。

---

## 4. 可替换记忆引擎接口边界（`MemoryEngine`）

[引擎接口](../../core/engine/engine.go) 向领域层暴露 **5 组引擎无关原语**，由[原生引擎](../../core/engine/native/engine.go)在 Go 守护进程内实现：

1. `Health()`：引擎就绪状态、版本、运行模式、模型摘要、存储路径与能力标记。
2. `Ingest(scope, kind, idempotency_key, content, source_meta)`：写入原始采集材料（`capture_qa` / `capture_trace` / `document`），返回引擎侧稳定标识与去重结果。
3. `Extract` 按当前激活的模型配置执行单趟零图谱提炼（Pure-Pull：`CompletionProvider` + `MemoryPublisher`）。`documents` 接收 `doc_ids`，`sessions` 接收 `session_ids`。
4. `Search(scopes, query, filters, limit)`：统一 7 列加权 `search_fts`（FTS5）检索，覆盖活跃记忆、来源短语、`synonym_tokens` 同义词辅列与轨迹增强 `raw_qa` 块，返回标准化命中列表与出处引用。
5. `GetItem / DeleteItem(scope, item_id)`：原始记录与结构化记忆条目的受授权读取与删除。

**原生引擎能力**：

- **检索范围**涵盖统一 `search_fts`（7 列加权 BM25 FTS5：`exact_tokens` 10.0 / `fts_tokens` 5.0 / `title` 8.0 / `heading_path` 3.0 / `phrase_exact_tokens` 6.0 / `phrase_fts_tokens` 3.0 / `synonym_tokens` 0.8）；全仓零知识图谱、零静态代码图谱、零向量 RAG、零 `modernc.org/sqlite/vec` 依赖。[检索](../../core/engine/native/v30_search.go)
- **工具轨迹提炼（`tool_evidence`）**：项目级 `projects.tool_evidence_json`（设置文案「工具轨迹提炼」/「工具轨迹参与会话提炼」）控制自动工具轨迹是否参与会话提炼及轨迹增强 `qa` FTS 块构造；独立 `tool_graph` 作业与手动补图已退役。

**存储真相与记忆日期边界**：

- **统一单库 v31（`memlane.sqlite3`）**：运行期仅打开单一 SQLite 库，使用 Unified Schema v31（`PRAGMA user_version = 31`）、`0600` 权限、WAL 与 `journal_size_limit`。打开既有 v30 单库时在单事务内原子无损升级至 v31（移除 `graph_entities`/`graph_edges`，重建 `search_chunks`/`search_fts`，将 `projects.tool_graph_json` 迁移为 `tool_evidence_json` 与 `app_config` 默认键 `$.tool_evidence`）。`core/domain` 由统一入口 `ValidateStorePath` 只读校验库路径与版本，托管 `WriteCoordinator` 并通过 `core/engine.SQLiteHandles` 向 `core/engine/native` 借出共享读写连接池与事务入口。新库默认 `~/.memlane/library-native/memlane.sqlite3`。v30 前在线/离线迁移代码已退役；旧 `~/.memlane/library`、`.local/daily/official-store`、带 `cognee_db`、`cache.db`、`cognee.lancedb`、`cognee_graph_kuzu` 等标记的历史库以及 `<v30` 旧库只读保护，启动拒绝打开。[单库 v31 DDL](../../core/domain/unified_schema.sql) · [单库路径校验](../../core/domain/store_path.go) · [单库打开守卫](../../core/domain/unified_store.go) · [共享事务句柄](../../core/engine/tx_handles.go)
- **物理表结构（9 张窄业务表 + 1 张统一 FTS5，0 视图 / 0 触发器）**：
  - 治理与配置：`projects`（以不可变 `dataset_id` 为主键，活跃逻辑 `id` 偏唯一索引，含 `tool_evidence_json`）、`agents`、`acl_overrides`（独立三维可空权限表）、`model_profiles`（单例 `active`/`next` 约束与可空参数契约）。
  - 会话与原文：`sessions`（归档会话汇总与顶层/父子关系）、`messages`（归档问答/工具/文档与采集/提炼状态字段）。
  - 记忆与检索：`memories`（结构化记忆、来源日期、召回计数、`state_key`、`search_terms_json`、`code_anchors_json` 与遗忘状态）、`search_chunks` + `search_fts`（统一 7 列 FTS5 外部内容虚表，覆盖记忆分块、来源短语、口语同义词 `synonym_tokens` 与轨迹增强 `qa` 块）。
  - 运维与回执：`ops_records`（操作回执、小组提炼回执、绑定墓碑、未关联工作区发现记录等，其中工作区发现强制 `status IN ('pending','linked','dismissed')`）。[工作区发现](../../core/domain/discovered_workspaces.go)
- **记忆日期口径与同键刷新契约**：目录展示日期优先取 `memories` 中锁定的 `source_date`（系统元数据优先于用户可编辑元数据，GET 目录纯只读无写副作用），缺失时回退 `created_at` 对应本地日历日（`created_at` 单独保留）。对同 `id` 重扫/回填锁定该记忆自身最早来源日期；对 `state` / `pitfall` 且带 `state_key` 的同键自动替换，新记忆采用本次来源证据日期并在同一事务原子迁移旧记忆的 `recall_count`，避免「新内容、新出处、旧日期」倒挂。其他类型（`convention` / `constraint` / `location` / `change`）可并存。
- **文件读取索引退役**：v31 单库不建立 `file_read` 派生索引，原始读取 Trace 保留在 `messages` 中，仍可按权限经 MCP `read_archive` 回读。
- **全证据三路裁决与自动换版（遗忘盒子与恢复已在单库落地）**：窗口草稿经 Rejecter-Gate（拒收 `code_derivable` 与 `not_durable` 噪音 → `reviewed_empty`）与 `source_phrases` 逐字核验后，原生引擎对同数据集 `kind='memory'` 活跃/陈旧记忆构造全证据候选集（`FTS5 Top-8 UNION state_key UNION shared code_anchors`）并执行三路结构化裁决（`LessonAdjudication`：`keep` / `drop_duplicate` / `supersede`）。若新结论完整取代候选白名单内的同数据集 `kind='memory'` 旧条目（且候选生效日期不晚于本窗口日期），即使跨 `lesson_type` 或无 `state_key`，也在同一 `MemoryPublisher` 事务内显式将旧条目标为 `superseded`、删除旧 `search_chunks`/`search_fts`（不进入快/慢检索），同时保留 `memories` 中的 `superseded_by_id` 替代链与旧正文供遗忘盒子读取与 `RestoreForgottenMemory` 恢复；用户直写记忆（`direct`）与通用记忆（`common`）不参与自动下架。仅部分结论过期或证据不足时保留旧记忆；裁决校验失败时安全回退保留已核验草稿。除同键自动刷新及本项裁决显式换版外，AI 提出的合并、覆盖、删除或跨项目移动仍须用户明确确认。[提炼与换版](memory-extraction-pipeline.md) · [裁决实现](../../core/engine/native/adjudicate.go) · [遗忘盒子](../product/product.md#遗忘盒子) · [遗忘与恢复](../../core/domain/unified_forgotten.go)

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
| 原文有没有保存，属于谁 | `messages` 按 `capture_key` 查消息，按 `task_id` 查已发给宿主的任务。核对 `project_id`、`dataset_id`、`agent_id`、`capture_phase` 和 `entry_id`。 |
| 这条问答是否已经提炼 | 同一行的 `extract_phase` 记录消息本身的提炼阶段（`session_end_phase` 独立记录会话收尾阶段）。只有本次认领且有对应已提交组回执的成员才能确认成功。 |
| 为什么还在等待 | 查 `extract_ready_at`、`extract_batch_id`、`extract_attempt_id`、`extract_result_unknown` 与 `meta_json` 中的最后确认阶段与错误。同一会话中新到的消息可以进入后一批。 |
| 本批何时开始排队、为何入队 | `messages.meta_json` 的 `queued_at` 记录实际就绪入队时刻，`trigger_reason` 区分等待、自动阈值、兜底、冷却、会话结束、手工或重试。 |
| 一次领取属于哪片、上次推进在何时 | `messages.meta_json` 的 `slice_index` 标识批内领取片序号（0 为尚未分配），`last_progress_at` 记录前片成功后续片等待的起点。 |
| 已归档工具读取了什么 | 在授权会话内使用 `read_archive` 读取 `messages` 中的原始 Trace，可用 `contains` 筛选已保存的正文。 |
| 提炼结果未知的提醒是否已忽略 | 查 `messages.meta_json` 中该尝试的 `reminder_ignored_at`。忽略会解除同一会话后续批次的等待条件，原文、提炼结果和核对时间各自保留。新尝试再次出现未知时重新提醒。 |
| 记忆是否已可浏览与召回 | 统一单库 v31 中，小组提交在同一事务写入 `memories`、`search_chunks`/`search_fts`、`ops_records` 组回执与 `messages` 状态，提交后即刻可见、无需单独发布目录。 |

项目详情的 `inbox.extraction_reminder` 提供当前可见提醒及其快照指纹。忽略时只核对并隐藏当时的尝试，后来到达的提醒继续显示。如果原尝试已被替换，则刷新提醒。相同指纹可重复提交。核对接口仍可独立检查提炼回执。

查一条消息时，采集键能定位同一份保存回执。下面的只读查询同时给出消息结果、批次尝试及 `meta_json` 中的阶段诊断。

```sql
SELECT row_id, task_id, entry_id, capture_phase, extract_phase,
       session_end_phase, extract_batch_id, extract_attempt_id,
       extract_ready_at, extract_result_unknown, meta_json
FROM messages
WHERE capture_key = ? AND capture_key <> '';
```

`dispatched` 表示 Go 已发出请求。`engine_waiting` 表示引擎已收到该次请求，正在等待数据集执行锁。`engine_started` 表示引擎确认已取得锁并进入该次执行。Go 按尝试标识采样进度，极短的阶段可能在两次读取之间结束。请求中断时，`extract_result_unknown` 与最后确认的阶段一起解释结果。会话收尾由独立列 `session_end_phase` 表达，`extract_phase` 仍单独表示这条消息的提炼事实。

### 会话提炼分提交与重试（EX-09 · v31 单库）

在 Unified v31 单库中，每个提炼小组独立提交：记忆（`memories`）、统一词法索引（`search_chunks`/`search_fts`，含 `synonym_tokens` 与轨迹增强 `qa` 块）、组回执（`ops_records`）和该组原文处理状态（`messages`）在同一 `WriteCoordinator` 事务内原子写入，提交后即可召回和浏览。无新经验（含 Rejecter-Gate 拒收低价值噪音后落 `reviewed_empty`）的小组也提交回执。后续组失败时保留已提交结果，重试依据原文版本、组输入摘要和已提交回执复用结果。提交事务重新核对项目与 Agent 授权、领取批次及原文版本。撤权生效后，未提交的小组不得发布。迟到结果仅在领取仍有效时可以提交，匹配的已提交回执用于幂等确认，旧领取不得覆盖新领取的状态。

每组限定可引用的真实原文编号。工具轨迹中的可摘录值与字段标签分开。引文明确只匹配本组另一条原文时，该组需要纠正。留空、无法匹配和多处匹配在安全诊断中区分。明确的生成结果错误允许自动纠正一次，开始纠正时即保存此次领取；耗尽后由新的手动重试授权。

项目页的“核对并重试失败项”会核对问答的处理进度，并重试该项目已明确失败的任务。直接文档请求发生超时后，若缺少足以确认该次完成的证据，记录保持待核对。

字段及索引以 [单库 v31 DDL](../../core/domain/unified_schema.sql) 为准，认领与结项见 [会话批次调度](../../core/domain/unified_extraction.go)。

---

## 5. 代码体量预算与阶段对照

以重构前 `b1a82e0` 基线（生产 + 脚手架 **122,482 行**，其中 Python 生产代码 41,945 行、脚手架 14,967 行）为参照，Wave 0–4 已完成语言与模块边界收口，各分层长期受以下预算约束（后续演进触及上限前须先清理存量债务）：

| 分层 | 重构前基线 (`b1a82e0`) | Wave 4 后实测 (非测) | 长期目标上限 | 现状与持续收敛重点 |
| --- | ---: | ---: | ---: | --- |
| **全仓 Python** | 41,945 *(原 Python 生产)* | 3,229 *(历史薄壳)* | **0** | Phase C Stage 2 删除全部 16 个剩余脚本，由 `DG005` 与 `TestZeroPythonInRepo` 守护 |
| **Go 底座 + 领域 + 入口** (`kit/*` + `core/*` + `cmd/` + 存量 `internal/`) | 16,635 *(原底座)* | 42,425 *(含 `internal/` 11,040)* | **≤ 18,000** *(远期瘦身)* | 已接管原 4 万行 Python 全部控制面/网关/存储/代理，并收敛统一 `OwnerCodec` 与 Gateway-First 守护；后续继续收拢 `internal/*` 残留并精简冗余代码 |
| **Go 原生桌面 UI** (`app/`) | 41,404 *(`simpledesktop`)* | 41,399 | **≤ 22,000** *(远期瘦身)* | 已收敛为桌面 UI 根包（总览/阅读/搜索/托盘，无图谱页与 WebView）+ 无环子包（`shell`/`settings`）+ `api/` 并由 `arch_guard_test.go` 隔离；后续持续收敛大文件与旧 UI 样板 |
| **极薄宿主扩展** (`core/hooks/assets/pi`) | 7,469 *(含旧图谱 vendor 5,487)* | **~130** *(自研源码)* | **≤ 1,000** *(自研)* | 已达标；已彻底移除嵌入式图谱前端、OpenCode 厚插件与历史补丁 |
| **工程脚手架** (`scripts/`) | 14,967 | **2,339** | **≤ 2,500** | 已达标；日常运维收归 Go，工程入口由 POSIX sh 包装 |

---

## 6. 跨 App 可复用模块（`kit/*`）

以下通用能力已落入零业务依赖的 `kit/*` 分层，**现阶段保持接口干净与 `arch_guard_test.go` 零业务依赖红线，不提前拆仓**：

- **`kit/ui`**：MyGo 桌面自绘基础组件、双外观令牌、动效原语、虚拟列表、托盘与窗口框架。
- **`kit/cjk`**：基于 `purego` 惰性直调 macOS CoreFoundation `CFStringTokenizer`（`zh-Hans`）的零业务中文分词底座与非 `darwin` 纯 Go 回退。
- **`kit/llm`**：仅依赖 Go 标准库的直连 LLM HTTP 传输客户端（OpenAI-compatible / Anthropic / Ollama）。
- **`kit/agents`**：各家 Coding Agent 自动检测、版本识别、受管配置预览与原子读写、2A CLI 模型代理封装（`kit/agents/bridge`：`BridgeDriver` 注册表与 `FaultClass`）。
- **`kit/daemon`**：macOS 单实例独占锁、单进程守护与进程组生命周期管理、日志截尾与退出策略。
