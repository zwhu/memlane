# Memlane 系统架构总览


Memlane 是面向程序员的 macOS 记忆客户端。`cmd/memlane` 将**记忆引擎（原生 Go 引擎）**、**接入网关**与**Agent 模型代理**收口为纯 Go 单二进制。产品运行时零 Python、Cognee、uv、venv，全仓含 `0` 个 `.py` 文件，业务沿用 `Capture → Memory` 两层模型。术语见 [CONTEXT.md](../../CONTEXT.md)，硬性约束见[架构边界契约](boundaries.md)。

## 分层与源码包映射

三段分层为通用底座、Go 领域与应用、最小非 Go 区。依赖与语言边界由 [arch_guard_test.go](../../arch_guard_test.go) 和 [diff_guard.go](../../tools/devtool/diff_guard.go) 的 `DG005`、`DG006` 守护。

| 分层 / 包 | 核心职责 | 关键源码入口 |
| --- | --- | --- |
| **宿主接入（方案 C）** | 支持 Shell Hook 的核心宿主（Codex、Antigravity、TraeX、TRAE CN 等）统一调用 `memlane hook` 无状态转发并配套 `memlane mcp` stdio 桥接主动工具；`pi` 保留极薄无状态 TypeScript 转发扩展（129 LOC）；长尾宿主接入网关原生 `/mcp`（详见 [mcp.md](mcp.md)）；三级 Cognee 插件冲突检测防止静默覆写 | [cmd/memlane/hook.go](../../cmd/memlane/hook.go)、[cmd/memlane/mcp.go](../../cmd/memlane/mcp.go)、[core/hooks/](../../core/hooks/)、[engine/agents/pi/](../../engine/agents/pi/)、[core/gateway/mcp/](../../core/gateway/mcp/)、[kit/agents/conflicts.go](../../kit/agents/conflicts.go) |
| **单一 Go 二进制入口** (`cmd/memlane`) | 收口 `app`（MyGo 桌面端）、`daemon`（本地网关 + 模型代理 + 进程守护）、`hook`（宿主事件转发）、`mcp`（stdio MCP 桥接）、`setup`（零 Skill Setup CLI：`doctor`/`start`/`generation`/`connect`/`verify`/`repair`/`stop`）、`dev`（开发启停 `start`/`status`/`open`/`stop`/`recover`） | [main.go](../../cmd/memlane/main.go)、[app.go](../../cmd/memlane/app.go)、[daemon.go](../../cmd/memlane/daemon.go)、[hook.go](../../cmd/memlane/hook.go)、[mcp.go](../../cmd/memlane/mcp.go)、[dev.go](../../cmd/memlane/dev.go)、[setup.go](../../cmd/memlane/setup.go)、[quit_policy.go](../../cmd/memlane/quit_policy.go) |
| **MyGo 原生桌面端** (`app/*`) | `1200×820` 客户端，主界面与托盘弹层为纯 MyGo 原生自绘，仅图谱画布经沙箱 `mygo.WebView` 加载内嵌静态资产；拆分为组合根 `app/` + 6 个无环 UI 子包（`shell`/`overview`/`reading`/`search`/`graph`/`settings`）与传输包 `api`，直连本地网关，不落盘缓存正文副本 | [app/app.go](../../app/app.go)、[app/tray_flyout.go](../../app/tray_flyout.go)、[app/graph_host.go](../../app/graph_host.go)、[app/shell/](../../app/shell/)、[app/overview/](../../app/overview/)、[app/reading/](../../app/reading/)、[app/search/](../../app/search/)、[app/graph/](../../app/graph/)、[app/settings/](../../app/settings/)、[app/api/](../../app/api/) |
| **零业务通用底座** (`kit/*`) | 零 Memlane 业务依赖的可复用基础设施：MyGo UI 组件/主题/动效原语、本机 Agent 发现/配置读写/CLI 模型代理、Agent-First 依赖安装与诊断、单实例 flock 锁/进程组守护/活 inode 日志截尾与退出策略 | [kit/ui/](../../kit/ui/)、[kit/agents/](../../kit/agents/)、[kit/agents/bridge/](../../kit/agents/bridge/)、[kit/aiinstaller/](../../kit/aiinstaller/)、[kit/daemon/](../../kit/daemon/) |
| **领域模型与单点存储** (`core/domain`) | 极简两层 `Capture → Memory` 状态模型、项目注册与独立主体 ACL、最早来源日期锁（`provenance`）、召回打点（`recall`）、收件箱、提炼配置账本、目录投影与旧库一次性迁移；单点独占读写 `0600` 私有 SQLite WAL（`memlane.sqlite3`，强制 `journal_size_limit`） | [store.go](../../core/domain/store.go)、[registry.go](../../core/domain/registry.go)、[capture.go](../../core/domain/capture.go)、[provenance.go](../../core/domain/provenance.go)、[recall.go](../../core/domain/recall.go)、[catalog.go](../../core/domain/catalog.go)、[generation.go](../../core/domain/generation.go)、[sqlite_open.go](../../core/domain/sqlite_open.go) |
| **接入网关与模型代理** (`core/gateway`、`core/profiles`、`core/setup`) | 本地唯一 Loopback HTTP 入口：管理与只读查询 `/api/*`（兼容 `/v1/*`）、宿主写入与召回 `/ingest` & `/recall`、标准 `/mcp`（含 `remember` 快路径与收件箱回退）、统一主体鉴权 `agentauth`、故障隔离配额召回 `recall`、独立用户画像 `/api/profiles/*`、OpenAI 兼容 Agent 模型代理 `/v1/chat/completions` 与异步收件箱提炼协程 `InboxWorker` | [server.go](../../core/gateway/server.go)、[hooks.go](../../core/gateway/hooks.go)、[mcp_remember.go](../../core/gateway/mcp_remember.go)、[inbox_worker.go](../../core/gateway/inbox_worker.go)、[overview.go](../../core/gateway/overview.go)、[generation.go](../../core/gateway/generation.go)、[agentauth/](../../core/gateway/agentauth/)、[recall/](../../core/gateway/recall/)、[completion/](../../core/gateway/completion/)、[mcp/](../../core/gateway/mcp/)、[core/profiles/](../../core/profiles/)、[core/setup/](../../core/setup/) |
| **引擎接口**（`core/engine`） | 提供 `MemoryEngine` 六组原语（`Health`、`Ingest`、`Extract`、`Search`、`List/Get/Delete`、`Graph`）与可选能力（`ModelController`、`CatalogProjector`）。空引擎配置默认 `native`，显式 `cognee` 返回退役错误 | [engine.go](../../core/engine/engine.go)、[capabilities.go](../../core/engine/capabilities.go)、[registry.go](../../core/engine/registry.go) |
| **内嵌原生引擎**（`core/engine/native`） | 守护进程内运行，负责原生持久化、提炼、目录投影、混合检索与图谱 | [engine.go](../../core/engine/native/engine.go)、[store.go](../../core/engine/native/store.go)、[extract.go](../../core/engine/native/extract.go)、[catalog.go](../../core/engine/native/catalog.go)、[search.go](../../core/engine/native/search.go)、[graph.go](../../core/engine/native/graph.go) |
| **独立工程工具**（`tools/devtool/`） | 仅依赖 Go 标准库，负责门禁、磁盘守卫、MyGo SDK 补丁、发版与官网物料准备，与产品包隔离 | [main.go](../../tools/devtool/main.go)、[devtool.sh](../../scripts/devtool.sh)、[bootstrap.sh](../../scripts/bootstrap.sh) |
| **最小非 Go 功能区** | 无状态 TypeScript 宿主扩展、无凭据和无直连网络的沙箱图谱、静态官网 | [pi](../../engine/agents/pi/)、[图谱](../../web/official-graph/)、[官网](../../web/website/) |

> **双 SQLite 存储**：`memlane.sqlite3` 由 `core/domain` 管理。schema v23 的四张物理表为 `registry`（项目、主体、ACL 与配置）、`catalog`（目录与来源）、`conversation`（采集会话与原文）、`operations`（操作与回执）。`memory.sqlite3` 由原生引擎管理，保存文档、分块、FTS5、vec0 向量（`modernc.org/sqlite/vec`）、实体、边与冲突。两库均为 `0600`，启用 WAL 与 `journal_size_limit`。新库默认 `~/.memlane/library-native`。旧 `~/.memlane/library`、`.local/daily/official-store` 及带 Cognee 标记的目录只读保护，原生启动拒绝打开。[治理库结构](../engineering/database-four-table-design.sql) · [原生库结构](../../core/engine/native/schema.sql)

## 五条核心数据流

1. **实时采集与两层提炼流（`Capture → Memory`）**：宿主 Agent 触发 Hook → `memlane hook`（或 `pi` 极薄扩展 / `/mcp`）携独立 Agent 令牌请求 Go 网关 `POST /ingest` → 网关在单一裁决点校验主体身份、项目 ACL 与 `auto_capture` 开关（关闭即拒、不落盘）后将受理的问答和工具原文及本次处理决定写入 `memlane.sqlite3`，桌面即可读回 → `InboxWorker` 按权限异步将问答与开启参与的工具证据投递到原生引擎，再按会话批次提炼。普通工具关闭参与时仅本地归档，单独补图通过项目管理页手动触发。
2. **授权召回与打点流**：宿主请求 `POST /recall`（或标准 `/mcp` 检索工具）→ Go 网关校验项目与通用记忆读权限，经 `MemoryEngine.Search` 在原生库跨授权范围检索并透明合并可读通用记忆（项目约定优先）→ 网关在 `memlane.sqlite3` 记录会话漂移与召回命中打点（人工桌面搜索不计入 Agent 召回），返回带出处与来源日期的结构化上下文。
3. **首页聚合、只读浏览与沙箱图谱流**：MyGo 桌面端经 `app/api` 访问 Go 网关 `/api/overview/bootstrap`（`ML012` 强制单次聚合冷启动，延迟宿主探测）、`/api/projects/{id}/knowledge`、`/api/raw-records`、`/api/search` 与 `/api/profiles/*`；目录条目与日期元数据由网关结合 `memlane.sqlite3` 游标返回，会话原文从业务归档读取，原生库中的知识正文与图谱经 `MemoryEngine.GetItem` / `Graph` 受权读取；图谱画布在无凭据、无直连网络的沙箱 `mygo.WebView` 中仅消费标准 `{nodes, edges}` 载荷（单调 `epoch` 注入），撤权或身份失效时即时清空界面内存正文、缓存与复制入口。
4. **双通道 LLM 提炼与热切换流**：原生引擎按唯一激活的配置提炼，经 [completer.go](../../core/engine/native/completer.go) 路由至 Agent 模型代理（`core/gateway/completion` → `kit/agents/bridge` → 隔离的本机 Agent CLI），或直连兼容 Provider / 本机 Ollama。保存、验证与激活分别执行，由[原生模型控制](../../core/engine/native/model.go)协调切换。嵌入单独经 [embedder.go](../../core/engine/native/embedder.go) 生成并写入 [vec0 索引](../../core/engine/native/vec.go)。
5. **Gateway-First 单二进制守护与首装自举流**：`cmd/memlane daemon` 与 `cmd/memlane dev` 依托 `kit/daemon`（及安装态 `internal/bootstrap` / `internal/setupcli` / `internal/supervisor` 统一导出的 `OwnerCodec`，保留日常 `.daemon-owner.json` 与首装 `.memlane-dev-owner.json` 双文件名兼容）同步获取 `.service-owner` flock 单实例独占锁并清扫过期 `cache/daemon-run` 残留目录，**先监听 Loopback HTTP 网关**（立即服务鉴权、目录只读、`/api/health` 双态探针 `gateway_ok` / `engine_ok`、非阻塞 `/v1/capabilities` 与收件入队），再在守护进程内异步初始化原生引擎。引擎初始化失败时网关保持可用并报告降级状态。桌面端 `cmd/memlane app` 实施生产态 `RequestSingleInstanceLock` / `OnSecondInstance` 唤回与开发态按 canonical `StoreRoot` 隔离的 `.app-instance.lock` 单实例保护，遵循 M1 保活/退出策略（非持有实例绝不误停后台）；`cmd/memlane setup`（含顶层 `doctor`/`start`/`generation`/`connect`/`verify`/`repair`/`stop` 快捷入口）提供零 Skill JSON-first 诊断与受控自举。

## 延伸阅读

- [现行架构边界契约（含方案 C 与三级冲突策略）](boundaries.md)
- [MCP 架构与工具契约（stdio 桥接、4 项工具与安全边界）](mcp.md)
- [本地开发与运维说明](development.md)
- [Agent 有效模型读取与调用契约](agent-effective-model-contract-20261118.md)
- [记忆提炼拆分、切块与冲突审查设计](memory-extraction-pipeline.md)
- [架构守护、全仓零 Python 与定时巡检](../engineering/architecture-governance-and-py-freeze.md)
