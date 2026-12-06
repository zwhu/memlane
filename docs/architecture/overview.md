# Memlane 系统架构总览


Memlane 是面向程序员的 macOS 记忆客户端。`cmd/memlane` 将**记忆引擎（原生 Go 引擎）**、**接入网关**与**Agent 模型代理**收口为纯 Go 单二进制。产品运行时零 Python、Cognee、uv、venv，全仓含 `0` 个 `.py` 文件，业务沿用 `Capture → Memory` 两层模型。术语见 [CONTEXT.md](../../CONTEXT.md)，硬性约束见[架构边界契约](boundaries.md)。

```mermaid
flowchart LR
    Host["编码 Agent"] --> Entry["稳定 Hook 入口 / MCP / pi 扩展"]
    Binding["宿主绑定与独立密钥"] --> Entry
    Entry --> Gateway["本机 Go 网关 · 鉴权与项目 ACL"]
    App["MyGo 桌面端"] --> Gateway
    Gateway --> Domain["Domain · 归档、ACL 与 WriteCoordinator"]
    Domain --> Worker["后台领取 · 整轮限量与防饿死"]
    Worker --> Native["原生引擎 · 提炼、图谱与召回"]
    Gateway --> Native
    Domain --> DB[("Unified v30 · memlane.sqlite3\n11 窄业务表 + search_fts")]
    Native --> DB
```

## 分层与源码包映射

三段分层为通用底座、Go 领域与应用、最小非 Go 区。依赖与语言边界由 [arch_guard_test.go](../../tools/devtool/arch_guard_test.go) 和 [diff_guard.go](../../tools/devtool/diff_guard.go) 的 `DG005`、`DG006` 守护。

| 分层 / 包 | 核心职责 | 关键源码入口 |
| --- | --- | --- |
| **宿主接入（方案 C）** | 支持 Shell Hook 的核心宿主（Codex、Antigravity、TraeX、TRAE CN 等）统一调用 `memlane hook` 无状态转发并配套 `memlane mcp` stdio 桥接主动工具；`pi` 保留极薄无状态 TypeScript 转发扩展；长尾宿主接入网关原生 `/mcp`（详见 [mcp.md](mcp.md)）；受管配置仅修改带 `_memlane_managed` 标记的条目，接入走两步 `/api/connections/{id}/{preview,apply}` | [cmd/memlane/hook.go](../../cmd/memlane/hook.go)、[cmd/memlane/mcp.go](../../cmd/memlane/mcp.go)、[core/hooks/](../../core/hooks/)、[core/hooks/assets/pi/](../../core/hooks/assets/pi/)、[core/gateway/mcp/](../../core/gateway/mcp/) |
| **单一 Go 二进制入口** (`cmd/memlane`) | 收口 `app`（MyGo 桌面端）、`daemon`（本地网关 + 模型代理 + 单进程守护）、`hook`（宿主事件转发）、`mcp`（stdio MCP 桥接）、`setup`（零 Skill Setup CLI：`doctor`/`start`/`generation`/`connect`/`verify`/`repair`/`stop`）、`dev`（开发启停 `start`/`status`/`open`/`stop`/`recover`） | [main.go](../../cmd/memlane/main.go)、[app.go](../../cmd/memlane/app.go)、[daemon.go](../../cmd/memlane/daemon.go)、[hook.go](../../cmd/memlane/hook.go)、[mcp.go](../../cmd/memlane/mcp.go)、[dev.go](../../cmd/memlane/dev.go)、[setup.go](../../cmd/memlane/setup.go) |
| **MyGo 原生桌面端** (`app/*`) | `1200×820` 客户端，主界面与托盘弹层为纯 MyGo 原生自绘，仅图谱画布经沙箱 `mygo.WebView` 加载内嵌静态资产；拆分为组合根 `app/` + 6 个无环 UI 子包（`shell`/`overview`/`reading`/`search`/`graph`/`settings`，含两步首装向导 `settings/onboarding.go`）与传输包 `api`（复用 `internal/controlplane` 传输原语），直连本地网关单一 `/api/*` 控制面，不落盘缓存正文副本 | [app/app.go](../../app/app.go)、[app/tray_flyout.go](../../app/tray_flyout.go)、[app/graph_host.go](../../app/graph_host.go)、[app/shell/](../../app/shell/)、[app/overview/](../../app/overview/)、[app/reading/](../../app/reading/)、[app/search/](../../app/search/)、[app/graph/](../../app/graph/)、[app/settings/](../../app/settings/)、[app/api/](../../app/api/) |
| **零业务通用底座** (`kit/*`) | 零 Memlane 业务依赖的可复用基础设施：MyGo UI 组件/主题/动效原语、本机 Agent 发现/配置读写/2A CLI 模型代理（`BridgeDriver` 注册表与 `FaultClass` 故障分类）、单进程 `kit/daemon`（单实例 flock 锁/进程组守护/活 inode 日志截尾与退出策略） | [kit/ui/](../../kit/ui/)、[kit/agents/](../../kit/agents/)、[kit/agents/bridge/](../../kit/agents/bridge/)、[kit/daemon/](../../kit/daemon/) |
| **领域模型与统一单库** (`core/domain`) | 极简两层 `Capture → Memory` 状态模型、项目注册与独立主体 ACL、最早来源日期锁、召回打点、收件箱、提炼配置账本与遗忘恢复；托管统一单库 `memlane.sqlite3`（Unified Schema v30，`0600` + WAL + `journal_size_limit`），由统一 `ValidateStorePath` 保护历史库、`WriteCoordinator` 协调写事务并向原生引擎借出读写句柄 | [unified_schema.sql](../../core/domain/unified_schema.sql)、[unified_store.go](../../core/domain/unified_store.go)、[store_path.go](../../core/domain/store_path.go)、[store.go](../../core/domain/store.go)、[unified_registry.go](../../core/domain/unified_registry.go)、[unified_capture.go](../../core/domain/unified_capture.go)、[unified_catalog.go](../../core/domain/unified_catalog.go)、[recall.go](../../core/domain/recall.go)、[generation.go](../../core/domain/generation.go) |
| **接入网关与模型代理** (`core/gateway`、`core/profiles`) | 本地唯一 Loopback HTTP 入口：单一控制面 `/api/*`（含 `/api/connections/{id}/{preview,apply}`、同步可取消 `POST /api/generation/validate`、同步原子 `POST /api/generation/activate`、独立用户画像 `/api/profiles/*`）、外部宿主契约 `/ingest` & `/recall` & `/session-end` & 标准 `/mcp`（含 `remember` 快路径与收件箱回退）及 OpenAI 兼容 Agent 模型代理 `/v1/chat/completions`；统一主体鉴权 `agentauth`、事件总线 `eventbus`、轨迹准入与保留 `tracepolicy`、故障隔离配额召回与上下文格式化 `recall` 及基于声明式 `DecideSettlement` 的异步收件箱提炼协程 `InboxWorker` | [server.go](../../core/gateway/server.go)、[hooks.go](../../core/gateway/hooks.go)、[connections.go](../../core/gateway/connections.go)、[mcp_remember.go](../../core/gateway/mcp_remember.go)、[inbox_worker.go](../../core/gateway/inbox_worker.go)、[overview.go](../../core/gateway/overview.go)、[generation_profiles.go](../../core/gateway/generation_profiles.go)、[generation_validate.go](../../core/gateway/generation_validate.go)、[generation_handoff.go](../../core/gateway/generation_handoff.go)、[agentauth/](../../core/gateway/agentauth/)、[eventbus/](../../core/gateway/eventbus/)、[tracepolicy/](../../core/gateway/tracepolicy/)、[recall/](../../core/gateway/recall/)、[completion/](../../core/gateway/completion/)、[mcp/](../../core/gateway/mcp/)、[core/profiles/](../../core/profiles/) |
| **引擎接口**（`core/engine`） | 提供 `MemoryEngine` 六组原语（`Health`、`Ingest`、`Extract`、`Search`、`GetItem/DeleteItem`、`Graph`）、共享事务句柄 `SQLiteHandles` 及可选能力 `ModelController` 与 `ToolGraphPreviewer`（`ExtractMode` 为 `documents` / `sessions` / `tool_graph`）。空引擎配置默认 `native`，显式 `cognee` 返回退役错误 | [engine.go](../../core/engine/engine.go)、[capabilities.go](../../core/engine/capabilities.go)、[tx_handles.go](../../core/engine/tx_handles.go) |
| **内嵌原生引擎**（`core/engine/native`） | 经 `SQLiteHandles` 复用同一 `memlane.sqlite3` 执行记忆持久化、Pure-Pull 提炼（`CompletionProvider` + `MemoryPublisher` 事务落盘）、统一 `search_fts` FTS5 与知识图谱检索、ToolGraph 补图（零向量 RAG，零 `modernc.org/sqlite/vec`） | [写入](../../core/engine/native/engine.go) · [提炼](../../core/engine/native/extract.go) · [补全提供方](../../core/engine/native/completion_provider.go) · [检索](../../core/engine/native/v30_search.go) · [工具图谱](../../core/engine/native/tool_graph.go) |
| **独立工程工具**（`tools/devtool/`） | 仅依赖 Go 标准库，负责门禁、磁盘守卫、MyGo SDK 补丁、发版、官网物料准备及全仓架构/Lint 守卫测试，与产品包隔离 | [main.go](../../tools/devtool/main.go)、[arch_guard_test.go](../../tools/devtool/arch_guard_test.go)、[lint_gate_test.go](../../tools/devtool/lint_gate_test.go)、[devtool.sh](../../scripts/devtool.sh)、[bootstrap.sh](../../scripts/bootstrap.sh) |
| **最小非 Go 功能区** | 无状态 TypeScript 宿主扩展、无凭据和无直连网络的沙箱图谱、静态官网 | [pi](../../core/hooks/assets/pi/)、[图谱](../../web/official-graph/)、[官网](../../web/website/) |

> **统一单库存储（Unified Schema v30）。** 运行期仅打开单一 `memlane.sqlite3`（不再维护独立 `memory.sqlite3` 或旧四表 STI），包含 **11 张窄业务表**（`projects`、`agents`、`acl_overrides`、`model_profiles`、`sessions`、`messages`、`memories`、`search_chunks`、`graph_entities`、`graph_edges`、`ops_records`）+ **1 张统一 `search_fts` FTS5 虚表**，**0 视图、0 触发器**，由 `WriteCoordinator` 与 `core/engine.SQLiteHandles` 共享事务与读写池。单库启用 `0600`、WAL 与 `journal_size_limit`，默认位于 `~/.memlane/library-native/memlane.sqlite3`。v30 前迁移代码已退役；历史 `~/.memlane/library`、`.local/daily/official-store`、带 Cognee 标记的历史库及非 v30 旧库只读保护，启动拒绝打开。[单库 v30 DDL](../../core/domain/unified_schema.sql) · [共享事务句柄](../../core/engine/tx_handles.go)

## 五条核心数据流

1. **实时采集与两层提炼流（`Capture → Memory`）**：宿主 Agent 触发 Hook → `memlane hook`（或 `pi` 极薄扩展）携独立 Agent 令牌请求 Go 网关 `POST /ingest` → 网关在单一裁决点校验主体身份、项目 ACL 与 `auto_capture` 开关（关闭即拒、不落盘）后将受理的问答和工具原文及本次处理决定写入 `memlane.sqlite3`，桌面即可读回 → `InboxWorker` 按权限异步将问答与开启参与的工具证据投递到原生引擎，再按会话批次提炼。自动 Trace 在入库前按工具设置与自动处理权限（L1）、信号强度（L2）依次判断。通过两道判断的自动 Trace 才进入隐私过滤与审计。显式 MCP 保存经 `remember` 走自己的授权和归档路径。
   - 受管 Hook 经稳定二进制入口读取用户级绑定，再按宿主和 profile 解析网关与当前库密钥。会话领取按完整轮次切片，跨会话按批次大小和等待时间调度。同会话的未处置失败继续挡住后续批次。[Hook 绑定](../../core/hooks/binding.go) · [调度](../../core/domain/unified_extraction.go)
   - 手动补图由网关经 `ToolGraphPreviewer` 预览并核对范围，再经 `Extract(mode="tool_graph")` 在单库执行；网关将批次意图和回执记在 `ops_records`，原生引擎在 `messages` 中维护独立于会话提炼的 `tool_graph_*` 水位。
2. **授权召回与打点流**：宿主请求 `POST /recall`（或标准 `/mcp` 检索工具）→ Go 网关校验项目与通用记忆读权限，经 `MemoryEngine.Search` 在统一单库跨授权范围检索并透明合并可读通用记忆（项目约定优先）→ 网关在 `memlane.sqlite3` 记录会话漂移与召回命中打点（人工桌面搜索不计入 Agent 召回），返回带出处与来源日期的结构化上下文。
   - 统一 `search_fts`（外部内容指向 `search_chunks`）同时索引记忆分块、来源短语与图谱词法，纯 FTS5 模式也能直接命中实体与关系文本。`SearchModeHybrid` 还会从 FTS5 命中记忆沿 `graph_edges` 取得当前版本支持的活跃关系，做一跳跨记忆展开，并把支持分块追加到直接词法命中之后。[检索编排](../../core/engine/native/v30_search.go)
3. **首页聚合、只读浏览与沙箱图谱流**：MyGo 桌面端经 `app/api` 访问 Go 网关 `/api/overview/bootstrap`（`ML012` 强制单次聚合冷启动，延迟宿主探测）、`/api/projects/{id}/knowledge`、`/api/raw-records`、`/api/search` 与 `/api/profiles/*`；目录条目、会话原文、知识正文与图谱均来自统一单库 `memlane.sqlite3`（知识正文与图谱经 `MemoryEngine.GetItem` / `Graph` 受权读取）；图谱画布在无凭据、无直连网络的沙箱 `mygo.WebView` 中仅消费标准 `{nodes, edges}` 载荷（单调 `epoch` 注入），撤权或身份失效时即时清空界面内存正文、缓存与复制入口。
   - 统一单库 v30 不再保留 `file_read` 派生索引，原始读取 Trace 仍可从 `messages` 归档回读。MCP `read_archive` 按权限读取消息及前后文，普通 Hook 每次最多注入 5 条提炼记忆。[单库 v30 DDL](../../core/domain/unified_schema.sql) · [MCP](mcp.md)
4. **Pure-Pull 双通道 LLM 提炼与同步切换流**：原生引擎按唯一激活的配置经 [completion_provider.go](../../core/engine/native/completion_provider.go) 与 [completer.go](../../core/engine/native/completer.go) 路由至 2A Agent 模型代理（`core/gateway/completion` → `kit/agents/bridge` 的 `BridgeDriver` 注册表与 `FaultClass` 故障分类 → 隔离的本机 Agent CLI），或直连兼容 Provider / 本机 Ollama；提炼结果经 `MemoryPublisher` 原子落盘并由 `InboxWorker` 的声明式 `DecideSettlement` 结算收件状态。配置草稿保存、同步可取消验证（`POST /api/generation/validate`）与同步原子激活（`POST /api/generation/activate`）分离执行，由[原生模型控制](../../core/engine/native/model.go)协调生效。
5. **Gateway-First 单进程守护与两步首装自举流**：`cmd/memlane daemon` 与 `cmd/memlane dev` 统一依托单进程 `kit/daemon`（由 `internal/bootstrap` / `internal/setupcli` 复用统一 `OwnerCodec`，保留日常 `.daemon-owner.json` 与首装 `.memlane-dev-owner.json` 双文件名兼容）同步获取 `.service-owner` flock 单实例独占锁并清扫过期 `cache/daemon-run` 残留目录，**先监听 Loopback HTTP 网关**（立即服务鉴权、目录只读、`/api/health` 双态探针 `gateway_ok` / `engine_ok`、非阻塞 `/api/capabilities` 与收件入队），再在守护进程内异步初始化原生引擎。引擎初始化失败时网关保持可用并报告降级状态。桌面端 `cmd/memlane app` 实施生产态 `RequestSingleInstanceLock` / `OnSecondInstance` 唤回与开发态按 canonical `StoreRoot` 隔离的 `.app-instance.lock` 单实例保护，遵循 M1 保活/退出策略（非持有实例绝不误停后台），首装向导收敛为两步（`app/settings/onboarding.go`：记忆加工引擎 → 接入 AI 工具）；`cmd/memlane setup`（含顶层 `doctor`/`start`/`generation`/`connect`/`verify`/`repair`/`stop` 快捷入口）提供零 Skill JSON-first 诊断与受控自举。

## 延伸阅读

- [现行架构边界契约（含方案 C 与受管配置边界）](boundaries.md)
- [MCP 架构与工具契约（stdio 桥接、6 项工具与安全边界）](mcp.md)
- [本地开发与运维说明](development.md)
- [Agent 有效模型读取与调用契约](agent-effective-model-contract-20261118.md)
- [记忆提炼拆分、切块与冲突审查设计](memory-extraction-pipeline.md)
- [架构守护、全仓零 Python 与定时巡检](../engineering/architecture-governance-and-py-freeze.md)
