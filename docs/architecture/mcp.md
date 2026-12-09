# Memlane MCP 架构与工具契约

- **状态**：现行生效架构文档（对齐 Unified Schema v31 与三层会话检索实现）
- **定位**：说明 MCP（Model Context Protocol）在 Memlane 方案 C 架构中的职责边界、两段式传输形态、标准工具契约、执行链路与安全约束。
- **关联文档**：
  - 系统架构全景与源码映射：[overview.md](overview.md)
  - 现行硬性架构边界契约：[boundaries.md](boundaries.md)
  - 产品定义与权限边界：[product.md](../product/product.md)
  - 领域唯一术语表：[CONTEXT.md](../../CONTEXT.md)

---

## 1. 在整体架构中的定位

在 Memlane 的**方案 C 宿主接入架构**（见 [boundaries.md](boundaries.md#1-五项核心边界决策)）中，宿主侧接入按触发方式拆分为两条互补通道，**MCP 承担「主动记忆工具通道」与「长尾宿主标准接入层」的双重角色**：

| 通道 | 触发方式 | 核心职责 | 入口与链路 |
| --- | --- | --- | --- |
| **Hook / 扩展生命周期通道** | 被动、自动（随每轮对话、工具执行与会话结束触发） | 首轮有效提问自动召回并注入上下文、每轮自动采集问答与工具轨迹、会话结束结算 | `memlane hook`（或 `pi` 扩展 [index.ts](../../core/hooks/assets/pi/index.ts)）→ 接入网关 `POST /recall`、`/ingest`、`/session-end` |
| **MCP 标准工具通道** | 主动、显式（由 Agent 或用户显式发起工具调用） | 显式写入记忆（`remember`）、查询异步保存状态（`remember_status`）、显式检索（`recall`）、探测健康与授权范围（`health`） | `memlane mcp` stdio 桥接（或 `pi` 扩展 [tools.ts](../../core/hooks/assets/pi/tools.ts) / 长尾宿主直连）→ 接入网关 `GET/POST /mcp` |

- **对核心宿主（Codex、Antigravity、TraeX、TRAE CN IDE、`pi`）**：MCP 与 Hook 互补共存——Hook 负责无感的自动采集与上下文注入，MCP 负责按需显式保存、状态查询、定向检索与连接诊断。
- **对长尾宿主（标准 MCP 客户端）**：无需开发或分发宿主专属插件，直接对接接入网关原生暴露的标准 MCP 接口（协议版本 `2025-03-26`，兼容 `2024-11-05`）即可获得受同一套主体鉴权与 ACL 约束的记忆能力。

### 三层会话检索与上下文注入（L1 / L2 / L3）

Memlane 采用「低占用、低 token 开销、跨 Agent 高效检索」的三层检索架构（统一基于 7 列加权 `search_fts` FTS5，无知识图谱扩展）：

- **L1 被动快查（Hook）**：以 Codex 为例，普通新会话在首条消息提交前跳过召回。同一会话中，第一条有实质内容的普通消息触发一次严格 FTS5 词法探针（`StrictHookRelevance`，采用 7 列加权 BM25 `10.0/5.0/8.0/3.0/6.0/3.0/0.8` 与强项目锚点门控），最多注入 **5 条**相关且有权读取的活跃提炼记忆：在 `## Project Memories` 标题下附一行双条件按需深搜注脚（声明当前仅为首轮快查摘要，仅当确需核查项目历史约定或会话原话且下文不足时才调 `recall` 或以 `mem:<id>` 为 `document_id` 调 `read_archive`），每条命中统一附 `[mem:<id> | session:<session_id> | date:<effective_date>]` 溯源头。「你好」「继续」这类不含技术词的短问候不占用这次快查机会。0 命中时，仅在双门控确认属于历史追问场景时输出 `<25` token 的 L2 召回提示；普通编码轮次 0-token 彻底静默。同会话后续普通消息不再自动召回，但网关仍记录每轮提问，保证 `Stop` 问答归档完整。压缩恢复通过 `compact_restore` 独立读取近期问答，按归档与引擎条目身份去重，并使用独立的条数和大小预算（不附交互式深搜注脚）。[宿主事件](../../core/hooks/adapter.go) · [网关组装](../../core/gateway/hooks.go) · [连续回归](../../core/gateway/recall_1b_2b_test.go)
- **L2 主动多同义词召回（MCP `recall` / Pi 工具）**：由 Agent 显式发起，支持主 `query` + 可选 `0–4` 条口语/双语/符号扩展 `queries`，经加权 RRF 融合检索活跃提炼记忆（命中 `synonym_tokens` 辅列）与预留的 `raw_qa` FTS5 兜底槽位（附 `superseded_memory_exists` 防毒化标记，避免将已被换版淘汰的旧结论从原始问答重新注入）。L2 召回受按 `(agent_id, scope)` 计数的轻量突发令牌桶（`capacity=6, refill=1/10s`）保护。
- **L3 会话深读（MCP `read_archive` / Pi 工具）**：当需要核对「当时怎么说、为什么这样定」时，Agent 依据 L1/L2 返回的 `session_id` / `entry_ids` 发起项目隔离的参数化会话与轮次原文查证，按需读取前后文与工具轨迹。

提炼记忆可以随新证据自动换版或被遗忘。换版后，旧记忆从 `search_fts` 中移除、仅保留在 `memories` 表与「遗忘盒子」中，L1/L2 快查只返回当前有效结论。已归档的原始会话、工具轨迹和文档是历史依据，不会因记忆换版而被改写或删除，之后仍可按权限经 L3 慢查。

受管 `memlane-recall` Skill 指导 Agent 在 L2 多同义词 `recall` 与 L3 `read_archive` 之间按需查证，结合适用范围、生效时间、证据来源与 `superseded_memory_exists` 标记做出判断，需要时可在已有权限内写代码进一步核验。[memlane-recall Skill](../../core/hooks/assets/skills/memlane-recall/SKILL.md)

桌面与 CLI 宿主接入收敛为两步流程：先经 `GET /api/connections/{id}/preview` 预览目标宿主配置与绑定差异，再经 `POST /api/connections/{id}/apply` 原子写入受管条目并更新共享绑定。切换库时，预览列出将断开的宿主，写入前备份共享绑定。

Hook 模板版本记录在用户级 `hook-binding.json`。守护进程就绪后检查当前库的绑定，包括已登记的自定义 Pi profile。退役 Agent 跳过同步，旧插件迁移等待用户确认。没有宿主文件差异时可单独更新绑定版本。

Skill 的归属和版本取自 `SKILL.md` 的 YAML frontmatter。自动升级和卸载校验官方发布内容，保留用户编辑过的版本。

### 各宿主当前 MCP 接入形态

以 [core/hooks/install.go](../../core/hooks/install.go) 与 [core/hooks/assets/pi/tools.ts](../../core/hooks/assets/pi/tools.ts) 现行实现为准：

| 宿主 | 配置文件 / 载体 | 接入形态 |
| --- | --- | --- |
| **Codex** | `<profile>/config.toml`（`[mcp_servers.memlane]`） | 受管 stdio MCP，启动 `memlane mcp（受管入口按宿主绑定解析）`（带 `_memlane_managed` 标记） |
| **TraeX** | `<profile>/traecli.toml`（`[mcp_servers.memlane]`） | 同上 |
| **Antigravity** | `<profile>/mcp_config.json`（`mcpServers.memlane`） | 同上 |
| **TRAE CN IDE** | `~/Library/Application Support/Trae CN/User/mcp.json`（`mcpServers.memlane`） | 同上（由 `DefaultHostMCPConfigPath` 解析外部配置路径） |
| **pi** | 极薄扩展 [core/hooks/assets/pi/tools.ts](../../core/hooks/assets/pi/tools.ts) | 注册 `cognee_health` / `cognee_remember` / `cognee_recall` 及 `memlane_read_archive`，直接转发 JSON-RPC 请求至网关 `POST /mcp`（并在客户端按 `[cwd, data]` 生成确定性幂等键） |
| **长尾标准 MCP 宿主** | 宿主自有 MCP 配置 | 通过 `memlane mcp` stdio 桥接或直接请求 Loopback `GET/POST /mcp`（携 `Authorization: Bearer` 或 `X-Api-Key`） |

---

## 2. 两段式运行架构

MCP 链路分为「宿主侧轻量 stdio 桥接」与「接入网关内嵌 MCP Server」两段，所有治理状态与业务裁决全部收口在 Go 接入网关一处：

```text
[宿主 Coding Agent]
   │  stdio JSON-RPC 2.0（或直连 HTTP）
   ▼
[cmd/memlane mcp]（轻量无状态 stdio 桥接）
   ├─ 若 MEMLANE_PROCESSING_SESSION=1 → 本地熔断短路（返回空工具表 / 拒绝调用，防提炼递归）
   └─ 正常会话 → 读取 0600 独立私钥文件，附加 X-Api-Key 转发 Loopback POST /mcp
   ▼
[接入网关 core/gateway/server.go · /mcp]
   │
   ├─ 统一主体鉴权：core/gateway/agentauth（与 /ingest /recall 共用 Authenticator）
   ├─ 协议分发层：core/gateway/mcp（JSON-RPC 2.0 单条/批量，GET 能力探针）
   │    ├─ remember / remember_status ──▶ core/gateway/mcp_remember.go（3s 快路径 + 采集消息异步回退）
   │    ├─ recall / health            ──▶ core/gateway/recall（多范围并发故障隔离 + 配额合并 + 授权过滤）
   │    └─ 单点状态与 ACL             ──▶ core/domain（memlane.sqlite3）
   ▼
[引擎无关接口 core/engine.MemoryEngine（5 原语）]
   ▼
[Go 原生记忆引擎 core/engine/native → 经 SQLiteHandles 共享 memlane.sqlite3]
```

### 2.1 客户端侧：`memlane mcp` stdio 桥接（[cmd/memlane/mcp.go](../../cmd/memlane/mcp.go)）

- **为何统一采用 stdio 桥接**：各家宿主对 HTTP MCP 的鉴权配置字段不统一，且普遍不支持直接读取本地密钥文件（如 `bearer_token_file`）。受管命令使用 `memlane mcp --host <host>`，非默认 profile 另传 `--profile`。桥接器从用户级绑定读取 Loopback 地址和 `0600` Agent 密钥文件；显式地址与密钥文件参数保留给手动配置。
- **透传无状态边界（不注入进程 `cwd`）**：`memlane mcp` 保持透明 JSON-RPC 转发，**不会**将进程启动目录 `os.Getwd()` 隐式注入为 `project_path`。GUI IDE（如 TRAE CN IDE、Antigravity）或长驻多工作区宿主往往在非当前项目目录启动并复用同一个 stdio MCP 子进程，隐式注入不可信 `cwd` 反而会导致静默路由到错误项目。项目范围裁决统一收口在网关 `/mcp` 服务端（要求显式传 `project_id`/`project_path` 或显式 `all_authorized=true`）；仅在宿主扩展可拿到当前会话可信工作区路径的场景（如 `pi` 扩展 [tools.ts](../../core/hooks/assets/pi/tools.ts) 的 `ctx.cwd`）由宿主扩展显式附带 `project_path`。
- **传输与资源边界**：强制校验 Loopback 网关地址、禁用 HTTP 重定向、默认单请求超时 30s（可通过 `--timeout` 覆盖）、单帧输入上限 `1 MiB + 4 KiB`、单响应上限 `8 MiB`、最大 8 路并发；`validMCPID` 与网关侧 JSON-RPC ID 校验规则保持一致。
- **防递归熔断**：当环境变量 `MEMLANE_PROCESSING_SESSION=1`（表示当前进程是 Memlane 通过 Agent 模型代理拉起的后台记忆提炼会话）时，桥接器不连接接入网关，在本地直接响应 `initialize` / `ping` / `notifications/initialized`，对 `tools/list` 返回空工具列表，对 `tools/call` 返回工具已禁用提示，从协议入口阻断提炼任务递归回调 Memlane。

### 2.2 服务端侧：接入网关 `/mcp` 端点（[core/gateway/mcp/](../../core/gateway/mcp/)）

- **装配与挂载**：由 [cmd/memlane/daemon.go](../../cmd/memlane/daemon.go) 的 `MountGatewayStack` 创建并挂载至 [core/gateway/server.go](../../core/gateway/server.go) 的 `/mcp` 路由，运行期注入网关共享的 `agentauth.Authenticator`、`MCPRememberService` 与 `RegistryLocker`。
- **HTTP 与 JSON-RPC 语义**：
  - `GET /mcp`：鉴权后调用 `MemoryEngine.Health`，返回 `protocolVersion`、`serverInfo`、`capabilities`、`engine`、`agent_id`、`ok`。
  - `POST /mcp`：单请求体上限 `1 MiB`，支持 JSON-RPC 2.0 单条及数组批量请求（支持 `initialize`、`ping`、`notifications/initialized`、`tools/list`、`tools/call`）；无 `id` 的通知消息返回 `202 Accepted`。

---

## 3. 标准工具契约与执行链路

接入网关 `/mcp` 当前向宿主暴露 **5 个工具**（定义见 [core/gateway/mcp/tools.go](../../core/gateway/mcp/tools.go) 与 [core/gateway/mcp/recall.go](../../core/gateway/mcp/recall.go)）。

> **删除权限收口边界**：宿主侧**不提供任何删除工具**（`maintain` 权限仅含 `read/write`，不授 `delete` 与 `share`）。项目记忆与通用记忆的主动删除统一收口在 Memlane 桌面客户端经用户二次确认执行（见 [product.md](../product/product.md#4-自动采集记忆提炼与权限原则)）。

| 工具 | 定位 | 必填参数 | 所需权限 | 关键输出 |
| --- | --- | --- | --- | --- |
| `remember` | 显式保存内容到指定授权项目 | `content` +（`project_id` 或 `project_path`） | 项目 `maintain`（仅当 `auto_capture=true` 时额外校验自动采集开关） | `status`（`saved` / `queued` / `unconfirmed`）、`saved`、`task_id`、`entry_id`、`document_id`、`idempotency_key`、`deduplicated` |
| `remember_status` | 查询之前提交的 `remember` 任务进度 | `task_id` | 任务所属 Agent 本人 + 项目 `read`/`maintain` | `status`（`pending`/`processing`/`succeeded`/`failed`/`unconfirmed`/`cancelled_project_removed`/`deleted`）、`saved`、`entry_id`、`document_id`、`last_error`（脱敏） |
| `recall` | L2 主动多同义词检索授权记忆与原始问答兜底 | `query` +（`project_id`/`project_path` 或 `all_authorized=true`，两者互斥；可选 `0–4` 条 `queries`、`kind`、`limit`） | 项目与/或通用记忆 `read`/`maintain` | `hits`（每条含 `document_id`、`score`、`session_id`、`source_entry_ids`、`native_kind`、`source_type`、`superseded_memory_exists`）、`partial`、`scope_errors` |
| `health` | 查看记忆引擎状态与当前主体授权范围 | 无（`{}`） | 已注册且未退役的 Agent 身份 | `engine`（不含本机 `StorePath`）、`scopes`（项目与通用记忆列表） |
| `read_archive` | 主动核验原始问答、工具与前后文 | `archive_id`、`entry_id`、`document_id` 或 `session_id`（按 `session_id` 时须同时提供 `project_id`/`project_path` 或 `all_authorized=true`，两者互斥） | 授权项目读取 | 分页归档记录，每次最多 10 条、载荷 32 KiB |

`read_archive` 默认鼓励显式传入 `project_id` 或 `project_path` 以保持单项目隔离，且 `project_id`/`project_path` 与 `all_authorized=true` 互斥（同传返回 `-32602`）。按 `session_id` 回读必须提供项目选择器或显式 `all_authorized=true`（防止跨项目隐式扫描；若 `all_authorized=true` 下同一 `session_id` 同时命中多个已授权项目仍 fail-closed 拒绝）。唯一出处锚点（`archive_id`、`entry_id`、`document_id`）可省略项目选择器以承接 `recall` 引用的原文溯源，在严格 ACL 过滤、防探测等价 `ErrNotFound` 与单会话上下文展开约束下定位唯一来源，并排除无权读取及已删除来源。原文查询还支持前后游标、上下文轮数和工具内容级别。 [工具参数与鉴权](../../core/gateway/mcp/archive_tools.go)

`read_archive` 的全文、错误筛选及 `contains` 查询以已保存记录为准。新 Trace 的返回内容由网关限量保留，正文内的省略标记会随记录返回。RPC 单次响应沿用 32 KiB 上限，工具结果预览沿用 2,000 rune 限制。历史记录按原有正文读取。

已退役的 `query_file_reads` 在鉴权后返回 JSON-RPC `-32602`（`Invalid params`）。

### 3.1 `remember`：确定性幂等 + 3 秒快路径 + 收件箱异步回退

完整实现位于 [core/gateway/mcp/tools.go](../../core/gateway/mcp/tools.go) 与 [core/gateway/mcp_remember.go](../../core/gateway/mcp_remember.go)：

1. **输入与确定性幂等键**：支持 `kind` 为 `document`（默认）、`capture_qa` 或 `capture_trace`，以及可选 `session_id`、`message_id`、`idempotency_key`、`context_date`、`metadata`。若调用方未显式传入 `idempotency_key`，当 `session_id` 与 `message_id` 齐全时按 `(receiptUser, datasetID, sessionID, messageID, kind)` 计算 `mcp:<sha256>`；否则对完整规范化内容与元数据计算确定性 `mcp:<sha256>`，确保客户端重试不产生重复入库。`kind=document` 未显式传 `session_id` 时，网关仅用幂等键作原始归档分组键，不将其写为记忆来源会话（`memories.session_id` 留空，避免伪造「查看来源会话」）；未传 `context_date` 时 `effective_date` 回退为入库当天本地日期。
2. **单事务入账与去重**：持有 `RegistryLocker` 二次复核项目与 `maintain` 权限后，在 `memlane.sqlite3` 单事务内按采集键核对 `messages` 的消息归属、引擎回执与任务状态（生成确定性 `task_id`）：
   - 同幂等键但载荷或归属不一致 → 返回冲突错误（`ErrConflict`）。
   - 同幂等键且任务已经确认完成 → 直接返回 `status: "saved", saved: true, deduplicated: true`。
   - 排队中或处理中的重复请求返回原任务的 `task_id` 和 `queued` 状态。之前失败或因项目移除而取消的任务，成功重排后会唤醒 `InboxWorker`。
   - 新写的 QA、Trace 要求 `content` 字符串可解出消息对象，已知字段须符合类型。消息、回执和归档汇总一起提交，排队时即可慢查。显式保存的入口记在 inbox 包装层；工具调用由用户主动保存，沿用默认提炼模式。
   - 网关用裁剪前的规范内容校验回执。新 Trace 与 Native 共用同一份裁剪后投影。旧任务重放沿用已有结果，历史仅有回执的操作仍可查询保存状态。
   - 同主体会话已清除时，`remember` 返回冲突。原任务查询显示 `deleted`、`saved: false`，不返回可用条目 ID。快路径占用相应数据集的写入与提炼槽，缓存清理等在途操作结束。清除结果以 `complete`、`pending` 或 `needs_review` 返回；`needs_review` 时 Native 缓存可能仍存在。
   - 新建任务、补建待处理任务或恢复已取消任务时，与 Hook 共用收件箱容量。超过条数或字节数上限时，MCP 返回工具错误 `Capture inbox capacity limit reached`，事务回滚。已计入积压的失败任务原位重排，已保存的旧回执仍可补建用于查询的完成记录。
3. **3 秒快路径（Fast-Path）**：当当前无在途模型热切换且存在有效 `active` 模型摘要时，尝试在 3 秒预算内（且为上游 context 预留 500ms 余量）连续完成：
   - `MemoryEngine.Ingest` 写入原始记录 → 在 `messages` 记下引擎条目 ID 和采集成功；
   - `MemoryEngine.Extract` 触发记忆提炼（`capture_trace` 除外），在同一 `WriteCoordinator` 事务内原子落盘记忆（`memories`）、统一词法索引（`search_chunks`/`search_fts`）与回执；
   - 在该消息行标记任务为 `succeeded`，向调用方返回 `status: "saved", saved: true`。
4. **分层回退（零丢单、零重复调模型）**：
   - **明确 4xx 客户端拒绝**（参数非法、非 UTF-8、内容超限、权限拒绝等，不含 408/409/429）：移除该次被拒绝且仍待保存的消息并返回错误，不入重试队列。
   - **无有效模型摘要、正处模型切换、快路径超时或引擎暂时不可用**：将可安全续跑的任务置回 `pending` 并唤醒 `InboxWorker` 后台异步续跑，向调用方返回 `status: "queued", saved: false, task_id, message: "已接收，等待保存"`，宿主可按 `task_id` 轮询 `remember_status`。
   - **原文已保存，提炼结果待核对**。已提交的请求中断，或者引擎返回的覆盖集合未包含本条时，返回 `status: "unconfirmed"`、`saved: false` 和原任务 ID。调用方可用 `entry_id` 核对原文回执；同键重放仍指向原任务。

### 3.2 `recall`：L2 多同义词 RRF 融合、突发限流与项目优先配额

完整实现位于 [core/gateway/mcp/recall.go](../../core/gateway/mcp/recall.go) 与 [core/gateway/recall/recall.go](../../core/gateway/recall/recall.go)：

1. **严格单项目范围与限流**：`limit` 范围 `1..50`（默认 `10`），底层统一走 7 列加权 `search_fts` FTS5（兼容旧 `mode` 参数但不再执行图谱扩展）。为防止多项目授权 Agent 误混不同项目记忆，MCP `recall` 默认**严格按项目隔离（fail-closed）**：调用方必须显式传入 `project_id` / `project_path`（仅检索该授权项目，且若 Agent 具备通用记忆读权限则透明纳入通用记忆），或显式传入 `all_authorized: true` 以有意发起跨全部已授权项目的检索；两者都省略或同时传入均在 ACL 与引擎检索前返回 `-32602`（`Invalid params`）。经 `recall.ResolveScopes` 校验项目 ACL 并始终排除无权项目及受保护项目（如 `ml-user-profiles`）。同时，网关对 L2 `recall` 施加按 `(agent_id, scope)` 隔离的轻量突发令牌桶（`capacity=6, refill=1/10s`），防止异常循环刷爆检索。
2. **多同义词加权 RRF 与 `raw_qa` 预留兜底**：可选 `queries` 接受最多 4 条口语/双语/符号扩展词（`maxItems: 4`），每条最多 512 个 Unicode 字符（`maxLength: 512`），长度在去除首尾空白前校验。超限时 MCP 返回 `-32602`，HTTP `/recall` 返回 `400`。解析时去除首尾空白、忽略空串，并按小写形式在主查询和扩展词间去重。省略 `queries` 或归一化后为空时，保持单查询的检索语义、分值和审计哈希。扩展词非空时，主查询以 `1.0`、各扩展词以 `0.6` 做加权 RRF 融合（融合分按总权重归一化到 `(0,1]`），整次请求只写一条审计事件。`score` 统一为相关度（越大越相关），引擎与网关均按降序排列；结果同时覆盖活跃提炼记忆（命中 `synonym_tokens` 辅列）与预留的 `raw_qa` FTS5 兜底槽位（原生打分对原始问答块施加 `0.8` 证据先验，同 `stale` 的 `0.75` 先验，使同等匹配时提炼记忆优先；命中 `raw_qa` 时附带 `superseded_memory_exists` 防毒化标记）。命中以 `source_type` 区分提炼记忆（`memory`：`native_kind` 为 `memory`/`direct`/`common`）与原始记录（`raw_qa`：`document_id` 为 `rawqa:<entry_id>`；`file`），`session_id` 与 `source_entry_ids`（来源归档条目，原始问答为自身条目）始终输出，未知时为空串与空数组。
3. **多范围并发与故障隔离**：`recall.Execute` 以最多 4 路并发按单个查询与 `scope` 独立调用 `MemoryEngine.Search`：
   - 新建项目尚未在底层引擎初始化数据集（`ErrDatasetNotProvisioned`）时，视为健康的 0 命中，不视为故障。
   - 若所有主项目范围全部失败（或仅请求通用记忆且失败），**fail-closed 直接报错**，绝不静默降级成只返回通用记忆。
   - 若部分范围失败而其余范围成功，返回可用结果并显式标记 `partial: true` 与脱敏 `scope_errors`。
4. **项目优先配额合并（`mergeHitsWithQuota`）**：`limit < 3` 时优先填满主项目命中；`limit >= 3` 时为通用记忆预留 `max(1, limit/5)` 配额，其余归主项目并允许空位回补，防止通用记忆挤占当前项目约定。
5. **显式打点**：每次召回请求在 `memlane.sqlite3` 中记入 `channel: "explicit"` 统计与命中事件（与 Hook 自动召回和桌面端人工搜索区分；打点写入异常仅脱敏记日志，不阻塞召回响应）。

---

## 4. 安全与架构边界守卫

1. **统一主体鉴权（[core/gateway/agentauth/auth.go](../../core/gateway/agentauth/auth.go)）**：`/mcp` 与 Hook 路由（`/ingest`、`/recall`、`/session-end`）共享同一 `agentauth.Authenticator`，仅接受单一无歧义的 `Authorization: Bearer` 或 `X-Api-Key`，经 `O_NOFOLLOW` + `0600` 私钥读取与常量时间 SHA-256 比对识别主体；未注册返回 `401`，已归档/退役或歧义凭据返回 `403` 及对应错误码。
2. **零默认项目授权与保护数据集隔离**：电脑级连接身份不自动获得任何项目或通用记忆权限；MCP 所有读写请求均经 `core/domain` ACL 裁决，且严格拒绝读写受保护项目（如用户画像数据集）。
3. **引擎无关边界**：`core/gateway/mcp` 仅依赖 `core/domain`、`core/engine`、`core/gateway/agentauth`、`core/gateway/recall` 与 `RememberService` 接口，通过通用引擎接口调用原生引擎。
4. **受管配置隔离**：宿主安装逻辑（[core/hooks/install.go](../../core/hooks/install.go) 与 [kit/agents/config_edit.go](../../kit/agents/config_edit.go)）仅修改带 Memlane 受管标识（`_memlane_managed`）的条目，通过两步 `/api/connections/{id}/{preview,apply}` 预览确认后原子写入，严禁静默覆盖或删除用户原有配置。

---

## 5. 关键源码索引

| 模块 | 路径 | 职责 |
| --- | --- | --- |
| CLI stdio 桥接 | [cmd/memlane/mcp.go](../../cmd/memlane/mcp.go) | `memlane mcp` 子命令、私钥读取、Loopback 转发、并发限流与 `MEMLANE_PROCESSING_SESSION=1` 本地熔断 |
| 网关装配与路由 | [cmd/memlane/daemon.go](../../cmd/memlane/daemon.go)、[core/gateway/server.go](../../core/gateway/server.go) | 创建 `mcp.Server`、注入统一 `Authenticator` / `MCPRememberService` / `RegistryLocker` 并挂载 `/mcp` |
| MCP 协议与工具 | [core/gateway/mcp/server.go](../../core/gateway/mcp/server.go)、[tools.go](../../core/gateway/mcp/tools.go)、[recall.go](../../core/gateway/mcp/recall.go)、[archive_tools.go](../../core/gateway/mcp/archive_tools.go) | JSON-RPC 2.0 协议分发、`remember`/`remember_status`/`recall`/`health`/`read_archive` 工具封装 |
| 显式保存编排 | [core/gateway/mcp_remember.go](../../core/gateway/mcp_remember.go) | 3 秒快路径（`Ingest` → `Extract` 单库原子落盘）与 `messages` 零丢单异步回退 |
| 统一鉴权与召回引擎 | [core/gateway/agentauth/auth.go](../../core/gateway/agentauth/auth.go)、[core/gateway/recall/recall.go](../../core/gateway/recall/recall.go) | 跨 Hook 与 MCP 共享的主体鉴权、授权范围解析、并发故障隔离检索与项目优先配额合并 |
| 宿主配置与扩展 | [core/hooks/install.go](../../core/hooks/install.go)、[core/hooks/assets/pi/tools.ts](../../core/hooks/assets/pi/tools.ts) | 受管 MCP 配置预览与原子写入及 `pi` 宿主工具转发 |
