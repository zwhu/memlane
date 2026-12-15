# 本机历史会话归档导入架构与契约

- **状态**：现行生效架构与 v1 实施契约（对齐 Unified Schema v31）
- **定位**：定义将本机各编码 Agent 的存量与增量历史会话归档至本地统一单库 `memlane.sqlite3` 的分层架构、多宿主流式解析、`ImportCursor` 增量断点水位机、跨通道双层幂等去重、副作用隔离及接入网关 `/api/*` / CLI / 桌面端交互契约。
- **关联文档**：
  - 系统架构全景与源码映射：[overview.md](overview.md)
  - 现行硬性架构边界与状态粒度准则：[boundaries.md](boundaries.md)（含[数据库状态字段准则](boundaries.md#database-state-rules)）
  - 实时会话采集、主子会话与汇总规则：[agent-capture-policy.md](agent-capture-policy.md)
  - 三层会话检索与 MCP 工具契约：[mcp.md](mcp.md)
  - 领域唯一术语表：[CONTEXT.md](../../CONTEXT.md)

---

## 1. 定位、目标与非目标边界

用户在接入 Memlane 之前，或在暂停项目自动采集、离线脱离后台守护期间，往往已在本机各编码 Agent 的本地目录中积累了大量历史技术对话与排障过程。**本机历史会话归档导入**将这些散落的本地会话转录按项目工作区归属安全纳管至统一单库 `memlane.sqlite3`，实现历史会话资产的集中浏览与跨 Agent 全文查证。

### 1.1 核心目标与架构不变量

1. **统一单库 v31 零 DDL 变更**：
   - 全程复用 Unified Schema v31（`PRAGMA user_version = 31`：[unified_schema.sql](../../core/domain/unified_schema.sql)）既有的 **9 张窄业务表 + 1 张统一 `search_fts` FTS5 虚表**（单表 `≤ 25` 列、0 视图、0 触发器、28 个显式索引），不修改任何表结构或 schema 版本号。
   - 增量断点水位与导入批次运行回执直接落入 `ops_records` 既有的 `kind = 'legacy_history'` 枚举域。
2. **仅归档与全文检索（零大模型记忆提炼）**：
   - **立即可读可搜**：导入完成后，主会话、`btw` 侧聊与 AI 子会话树立即可在桌面端「项目 › 原始记录」中按既有父子层级浏览，并同步打通三条检索与原文回读路径：
     - **桌面端全文与目录搜索**：`⌘K` 全局搜索与项目内搜索（`POST /api/search`）同时覆盖 7 列加权 `search_fts` 词法命中（返回 `rawqa:<entry_id>` 并关联会话身份以支持跳回具体轮次）与 `messages.payload_json.$.content` 目录子串匹配；
     - **MCP L2 主动多同义词召回**：`recall` 工具在加权 RRF 融合检索时，可通过预留的 `raw_qa` FTS5 兜底槽位召回历史导入的顶层主会话与 `btw` 问答（返回 `document_id: "rawqa:<entry_id>"`、`session_id` 与 `source_entry_ids`）；
     - **MCP L3 会话深读**：`read_archive` 工具支持按 `session_id`、`entry_id`（含 `rawqa:<entry_id>`）或 `archive_id` 对已导入会话及工具轨迹执行受项目 ACL 保护的参数化分页回读与锚点前后文展开。
   - **零模型调用与零收件积压**：所有历史导入记录均以 `delivery_purpose = 'archive_only'`、`capture_phase = 'saved'`、`extract_phase = 'not_required'`、`task_id = NULL` 落盘。后台 `InboxWorker` 绝不认领、不触发大模型记忆提炼（零 Token 消耗，收件箱 `Pending == 0`），从根源上杜绝存量历史会话引发非预期的模型账单风暴或冲刷既有结构化记忆条目。
   - **L1 首轮自动注入隔离与历史追问引导**：Hook 首轮被动快查（`POST /recall`）严格仅检索已提炼的结构化记忆（`kind IN ('memory','common','direct')`），导入的历史 `raw_qa` **绝不直接挤占首轮自动注入上下文**；当首轮快查 0 命中且提问满足「历史追问」双门控时，L1 未限 `kind` 的存在性探针可感知已导入的历史 `raw_qa`，从而输出 `< 25` token 的 L2 召回引导提示，指引 Agent 按需调用 MCP `recall` / `read_archive` 主动查证。
3. **零静默接管、读写权限分离与隐私红线**：
   - **零静默接管**：仅向已注册且处于活跃状态的非保护项目（`status = 'active' AND kind = 'project' AND is_protected = 0`，显式排除受保护的用户画像项目 `ml-user-profiles` 与通用记忆 `common`）导入。对未匹配任何活跃项目的本机工作区路径**绝不自动创建项目**：
     - 预览扫描（`scan`）严格零数据库写入，仅在响应中汇总 `unmatched_workspaces` 路径、宿主分布与会话计数；
     - 执行导入（`import`）仅在显式开启 `discover_workspaces = true` 且目录在磁盘真实存在时，调用 `RecordDiscoveredWorkspace(..., Source: "host_history")` 登记至 `ops_records`（`kind = 'discovered_workspace'`，`status = 'pending'`，上限 50 条），供用户在桌面端「创建项目 › 本机历史项目」分组中显式一键加入。
   - **用户显式写入与 Agent ACL 读取分离**：历史导入属于持管理令牌（`Bearer ManagementToken`）由用户主动触发的本机管理操作，不受目标项目当前 `auto_capture` 暂停开关或该历史宿主是否已建立实时记忆连接的限制；但导入落盘后的全部 MCP `recall` 与 `read_archive` 访问仍 100% 受调用方 Agent 的实时项目 ACL（`EvaluateProjectACL`：`read` / `maintain`）约束。
   - **隐私拦截与宿主密文脱敏**：所有候选问答与工具轨迹在落库前统一复用 `hooks.EvaluateCaptureFilter` 拦截密钥凭据与敏感路径，工具轨迹复用 `tracepolicy` 留存预算裁剪并跳过 Memlane 自录工具（`IsSelfCaptureTool`）；Codex 子会话 `agent_message` 中的宿主加密字段 `encrypted_content` 统一脱敏为明文占位符 `[Payload encrypted by Codex host]`，绝不落盘密文载荷。

### 1.2 明确非目标（v1 边界）

- 不在历史导入链路中自动或批量触发大模型记忆提炼；
- 不对任何宿主本地目录产生写操作（不改宿主转录文件、不在宿主 SQLite 目录旁生成 `-wal` / `-shm` 副文件）；
- 不在桌面客户端冷启动（`App.Start()` / `/api/overview/bootstrap`）或守护进程启动时隐式执行后台全盘历史扫描；
- 不在 v1 解析采用 Electron 私有内部 KV / SQLite 二进制块且缺乏稳定契约夹具的 IDE 内部会话库（如 `cursor`、`trae_ide`）。

---

## 2. 分层架构与端到端数据流

历史会话导入严格遵循仓库三段单向分层契约（由 [arch_guard_test.go](../../tools/devtool/arch_guard_test.go) 与 [diff_guard.go](../../tools/devtool/diff_guard.go) `DG006` 机械守护）：

```mermaid
flowchart TD
    subgraph HostFS["本机宿主目录 (O_NOFOLLOW 只读 / ReadHostSessionDB)"]
        Codex["Codex / TRAE CLI (sessions/*.jsonl + state_N.sqlite + thread_history_N.sqlite)"]
        Claude["Claude Code (projects/{slug}/*.jsonl)"]
        Pi["Pi (sessions/{slug}/*.jsonl)"]
        Agy["Antigravity (transcript.jsonl + transcript_full.jsonl + conversation_summaries.db)"]
    end

    subgraph KitLayer["零业务底座 (kit/agents/history)"]
        Scanner["ScanSources (O_NOFOLLOW + FileIdentitySet + 4KiB HeadFingerprint)"]
        Parser["ParseFileStream (16MiB 有界 bufio.Reader + ImportCursor 水位机)"]
    end

    subgraph EntrySurface["交互与编排入口 (app/settings + cmd/memlane)"]
        DesktopUI["MyGo 桌面端 · 项目「管理 › 历史对话导入」"]
        SetupCLI["cmd/memlane setup history (scan / import / status)"]
    end

    subgraph CoreGateway["接入网关 (core/gateway)"]
        HistAPI["/api/history-imports (scan 只读预览 / 单飞执行 / status 查询)"]
        RouteFilter["CanonicalWorkspacePath + ResolveGitWorktreeMainPath + EvaluateCaptureFilter"]
        EventBus["SSE 事件总线 (session_updated)"]
    end

    subgraph CoreDomainEngine["领域层与引擎词法底座 (core/domain + core/engine)"]
        BatchTx["ImportHistoricalSessionBatch (每会话批次单 WriteCoordinator 写事务)"]
        QAFTS["core/engine.InsertQASearchChunksTx (共享纯标准库分词与 7 列切块)"]
        Reducer["RecomputeSessionSummaryTx (纯 SQL 会话汇总与父子树归约)"]
        NativeSearch["记忆引擎 (原生 Go 引擎 · v30_search.go 统一检索)"]
    end

    DB[("Unified v31 · memlane.sqlite3 (messages / sessions / search_chunks / search_fts / ops_records)")]

    Codex --> Scanner
    Claude --> Scanner
    Pi --> Scanner
    Agy --> Scanner
    Scanner --> Parser

    DesktopUI --> HistAPI
    SetupCLI -->|"在线优先 (controlplane.Client)"| HistAPI
    SetupCLI -.->|"守护离线回退 (.service-owner 独占锁)"| BatchTx

    HistAPI --> Scanner
    HistAPI --> RouteFilter
    RouteFilter --> Parser
    Parser --> BatchTx
    BatchTx --> QAFTS
    BatchTx --> Reducer
    BatchTx --> DB
    QAFTS --> DB
    Reducer --> DB
    HistAPI --> EventBus
    NativeSearch --> DB
```

### 2.1 模块职责与单向依赖边界

| 分层 / 包 | 依赖红线（`arch_guard_test.go` + `DG006`） | 核心职责 |
| --- | --- | --- |
| `kit/agents/history` | **仅允许**导入 Go 标准库与 `kit/agents`；严禁导入 `core/*`、`app/*`、`internal/*` 或 `tools/devtool` | 发现本机已支持宿主的历史会话源（`ScanSources`），执行 `(Device, Inode)` 去重、头部 `<= 64 KiB` 元数据快速嗅探、`16 MiB` 有界逐行流式解析（`ParseFileStream`）以及 `ImportCursor` 断点续导与未闭合活跃轮次保护。 |
| `core/wire` | **仅允许**导入 Go 标准库 | 定义历史扫描预览、导入请求/回执与状态查询的跨层传输 DTO，供 `core/gateway`、`internal/controlplane`、`app/api` 与 `app/settings` 共享。 |
| `core/engine` | 仅依赖标准库（含 `database/sql`）与 `kit/agents/bridge`；**严禁**反向导入 `core/domain` | 沉淀纯标准库词法分词、QA 标题清洗与 7 列 FTS5 切块事务辅助函数（`CleanQATitle`、`FormatQABody`、`InsertQASearchChunksTx`、`DeleteQASearchChunksTx`），作为实时 `core/engine/native` 与离线/批量 `core/domain` 共享的唯一词法索引实现。 |
| `core/domain` | 允许导入 `core/engine`；**严禁**导入 `core/engine/native`、`app/*` 或 `kit/ui` | 维护 `ops_records`（`kind = 'legacy_history'`）源级水位与运行回执；实现 `ImportHistoricalSessionBatch`，在单次 `WriteCoordinator` 写事务内完成主体继承、双层去重、`messages` 落库、同步 FTS5 索引、`RecomputeSessionSummaryTx` 汇总及水位提交。 |
| `core/gateway` | 严禁导入 `app/*` 或 `kit/ui` | 暴露管理令牌保护的 `/api/history-imports/{scan,status}` 与 `POST /api/history-imports`（进程内单飞编排）；执行规范化工作区与派生 Git Worktree 项目归属、隐私过滤、Codex 辅助会话分类、`discovered_workspaces` 可选登记及 `session_updated` SSE 通知。 |
| `cmd/memlane` & `app/settings` | `app/api` 仅允许标准库 + `core/wire` + `internal/controlplane`；`app/settings` 严禁反向导入 `app` 根包 | `cmd/memlane setup history`（`scan` / `import` / `status`）提供在线优先、离线持锁回退的 CLI 入口；桌面端在项目页「管理」标签提供按需触发的「历史对话导入」分组。 |

> **为何不逐轮调用 `MemoryEngine.Ingest`？**
> 实时 `MemoryEngine.Ingest` 面向单条事件设计：每次调用独立开启写事务并落盘 `delivery_purpose = 'qa'`，若用于导入 5,000 轮历史问答会产生 5,000 次独立事务同步开销，无法将「消息写入 + 会话汇总 + FTS5 索引 + `ops_records` 水位」收敛在同一原子事务内，且离线 CLI 模式受 `DG006` 约束不得在 `core/domain` 或 `internal/setupcli` 中直接实例化 `core/engine/native`。通过将纯标准库 QA 分词切块下沉至 `core/engine.InsertQASearchChunksTx`，批量导入在单会话单写事务内即可生成与实时引擎 100% 一致的 7 列 FTS5 索引。

---

## 3. 多宿主本地历史源适配矩阵与流式解析契约

### 3.1 只读无副作用访问红线

- **防符号链接与物理身份去重**：所有宿主转录文件均通过 `agents.OpenVerifiedRegularFile`（`O_RDONLY | O_NOFOLLOW`）打开并核验常规文件属性，拒绝符号链接替换与特殊设备阻塞；扫描阶段使用 `agents.FileIdentitySet` 按 `(Device, Inode)` 去重，防止软硬链接或重复登记的自定义 Profile 重复导入同一物理文件。
- **宿主 SQLite 零副文件污染**：读取宿主自有的 SQLite 数据库（Codex / TRAE CLI 的 `state_<N>.sqlite` 与 `thread_history_<N>.sqlite`、Antigravity `conversation_summaries.db` 与 `conversations/<id>.db`）必须统一经由 `agents.ReadHostSessionDB` 以只读零拷贝方式访问（`mode=ro&query_only=ON`，关闭态 WAL 使用 `immutable=1`），**严禁**拷贝百 MiB 宿主库或在宿主目录创建/改写 `-wal` / `-shm` 文件。
- **内部探针会话剔除**：扫描器自动跳过 Memlane 自身运行 Agent 模型代理或用户画像探针产生的临时内部会话（如路径命中 `agents.WorkspacePathFilter` 排除的临时/系统/凭据目录，或携带 `memlane-profile-` / `memlane-bridge` 标识的会话）。

### 3.2 v1 原生支持宿主矩阵（5 类宿主：JSONL + 分页 SQLite 双轨）

`kit/agents/history.SupportedKinds()` 原生支持以下 5 类编码 Agent（同时覆盖默认配置根目录、环境变量覆盖及用户在 `hook-binding.json` / `agents` 表中登记的自定义 `--profile` 目录；`NormalizeAgentKind` 支持 `"trae-cli"` / `"traecli"` → `"traex"`、`"claude-code"` → `"claude_code"`、`"agy"` → `"antigravity"`）：

| `AgentKind` | 本地配置根与会话源路径 | 工作区与标题解析来源 | 实时 Hook 对齐与特殊解析规则 |
| --- | --- | --- | --- |
| **`codex`** | `~/.codex`（`$CODEX_HOME`）：`<profile>/sessions/YYYY/MM/DD/*.jsonl` + `<profile>/state_<N>.sqlite` + `<profile>/thread_history_<N>.sqlite` | JSONL `session_meta` / 事件 `cwd`；`state_<N>.sqlite` `threads(id, name/title, cwd, updated_at_ms)` 与可选 `thread_spawn_edges` | **JSONL + 分页 SQLite 双轨**：① `sessions/**/*.jsonl` 轨按原流式规则解析；② 当存在 `state_<N>.sqlite` 与 `thread_history_<N>.sqlite`（新版 `history_mode = 'paginated'` 迁移后删除旧 `.jsonl`）时，`ScanSources` 仅只读查询 `state_<N>.sqlite` 索引（**绝不打开 `thread_history_<N>.sqlite`**），生成确定性源 `<thread_history_N.sqlite>#thread=<thread_id>` 并用 `updated_at_ms` 派生 `FileSize`/`MtimeNS`/`HeadFingerprint` 以兼容 O(1) 快跳与项目路径预过滤；`ParseFileStream` 仅对命中目标项目的线程按 `thread_id` 定点查询 `thread_turns`（仅闭合 `status = 'completed'`）与 `thread_items`（`ORDER BY rollout_ordinal ASC, updated_at_ordinal ASC`），抽取 `userMessage`、`final_agent_item_id` 对应 `agentMessage` 及 `commandExecution`/`fileChange`/`mcpToolCall`/`dynamicToolCall`/`collabAgentToolCall` 工具轨迹；子代理 `encrypted_content` 脱敏为 `[Payload encrypted by Codex host]`，`MessageID` 对齐 `<turn_id>`，与 JSONL 及实时 Hook 100% 幂等去重合并。 |
| **`traex`** | `~/.trae`（`$TRAE_HOME` / `$TRAECLI_HOME`）及其子目录 `<profile>/cli`：`<dir>/sessions/**/*.jsonl` + `<dir>/state_<N>.sqlite` + `<dir>/thread_history_<N>.sqlite` | 与 `codex` 同构：同时覆盖 `<profile>` 与 `<profile>/cli` 的 JSONL 与 `state_<N>.sqlite` | 完整复用 `codex` 双轨（JSONL + 分页 SQLite）流式解析、辅助会话分类与 `MessageID = <turn_id>` 幂等对齐契约。 |
| **`claude_code`** | `~/.claude`（`$CLAUDE_CONFIG_DIR`）：`<profile>/projects/<slug>/*.jsonl` | **严格取自 JSONL 行内 `"cwd"` 字段**（绝不对有损编码的目录 `<slug>` 做反向路径猜测） | 会话 ID 用原始会话 UUID；跳过 `isMeta`、`isCompactSummary`、`isSidechain`、`forkedFrom` 及 `[Request interrupted by user` 中断轮次；将 `assistant` 的 `tool_use` 与后续 `user` 的 `tool_result` 配对还原工具调用摘要与独立轨迹，直至非工具完成态回复（如 `end_turn`）闭合本轮；确定性 `MessageID` 采用 `"turn:" + userUUID`（缺失时回退确定性哈希）。 |
| **`pi`** | `~/.pi/agent`（`$PI_CODING_AGENT_DIR`）：`<profile>/sessions/<slug>/*.jsonl` | 首行 `{"type":"session","id":...,"cwd":...}` 头记录 | 流式读取 `type: "message"` 条目，跳过扩展注入的 `role == "custom"`（如 `memlane-cognee-context`）；中间 `stopReason == "toolUse"` 步骤配对 `toolCall` 与 `toolResult` 并保持轮次开启，仅在 `assistant` 达到 `stopReason == "stop"`（或最终非工具回复）时闭合整轮问答；确定性 `MessageID` 采用 `"turn:" + entryID`（与实时随机轮次 UUID 的交叠由存储层 Tier 2 内容指纹去重兜底）。 |
| **`antigravity`** | 配置根 `~/.gemini/config`，数据根为同级 `<gemini>/antigravity`：`brain/<id>/.system_generated/logs/transcript.jsonl` + `transcript_full.jsonl` + `conversation_summaries.db` | 主取 `conversation_summaries.workspace_uris` 与 `title`（子会话缺失工作区时继承父会话；多根工作区无法唯一归属时 fail-closed 跳过） | **会话 ID 强制加前缀 `"antigravity-" + convUUID`**（父会话 ID 同加该前缀），与实时 `normalizeAntigravitySessionID` 严格对齐；扫描前 64 条头部 `SYSTEM_MESSAGE`（忽略 `[swarm] new board message` 通知）、`brain/<parent>/.system_generated/swarm/members.json` 及可选 `conversations/<id>.db`（`trajectory_type = 22` `/btw` 侧问）解析父会话与角色；剥离 `<USER_REQUEST>`、`<ADDITIONAL_METADATA>`、`<USER_SETTINGS_CHANGE>` 包装标签，跳过 `USER_CANCELED` 或非 `DONE` 步骤；确定性 `MessageID` 为 `turn:<convUUID>:<userStep>:<modelStep>`；当 `truncated_fields` 非空时，对同目录 `transcript_full.jsonl` 执行按需第二趟流式点查反截断（仅驻留目标 `step_index` 集合，内存开销 `O(被截断轮次数)`，不受实时 Hook `1 MiB` 尾部窗口限制）。 |

- **跨宿主通用纯媒体提问归一**：仅含图片或附件而无文本的提问统一按 `core/hooks` 规范生成 `[图片]`、`[图片 ×N]`、`[附件]`、`[附件 ×N]` 占位文本，保证会话标题提取与全文索引行为一致。
- **工具轨迹解析对齐**：当开启工具轨迹解析（`IncludeToolTraces`）时，工具轨迹统一映射为 `MessageID = "tool:" + CallID`，结果状态按宿主明确错误、结构化退出码与高信号规则归一为 `"success"` | `"error"` | `"unknown"`。
- **零业务 `RawReadCandidates` 提取（解耦 `IncludeToolTraces`）**：五类宿主流式解析器在单趟扫描中独立收集每轮及尾随/中断未闭合成功工具调用的 `RawReadCandidates` / `TrailingReadCandidates`（保留轮内报错前后 `AfterError` 时序与三级 `CWD` 回退；Antigravity 对双重引号参数解包并对 `truncated_fields` 含 `tool_calls` 的中间步按 `step_index` 窄解 `transcript_full.jsonl`），再由 `core/gateway/tracepolicy` 与 `core/domain.ProjectRelativeReadPath` 统一过滤为仓内相对路径。

### 3.3 暂缓宿主与后续准入条件

| `HostKind` | v1 决策 | 暂缓原因 | 后续准入条件 |
| --- | --- | --- | --- |
| **`trae_ide`** | 暂缓 | 会话保存在 Electron `globalStorage` / `workspaceStorage` 私有存储（实时采集通过受管 `.trae-cn/hooks.json` 上报），无稳定公开转录文件格式 | 待宿主提供稳定转录导出或公开本地 schema 契约后再评估 |
| **`cursor`** | 暂缓 | 会话保存在 Electron `state.vscdb` 内部 KV 二进制/JSON 块（`composerData` / `bubbleId`），跨版本 schema 易变且无仓内夹具 | 同上 |
| **`opencode`** | 暂缓 | 会话存储位于 `~/.config/opencode` 之外的 XDG Data 多文件/SQLite 目录，路径与版本格式待冻结 | 明确跨平台 XDG 数据根与稳定表/文件契约后纳入 |

### 3.4 有界 `16 MiB` 流式行解析接口契约（`kit/agents/history`）

标准库 `bufio.Scanner` 在遇到单行超限时会直接返回 `bufio.ErrTooLong` 并中止整文件读取，而真实编码会话 JSONL 常包含内联 Base64 截图或超长终端输出行。为此，`ParseFileStream` 采用基于 `bufio.Reader.ReadSlice('\n')` 的有界行读取器（默认单行预算 `MaxLineBytes = 16 MiB`）：

1. **单行超限安全排空**：当某一行累计字节超过 `16 MiB` 时，流式丢弃该行剩余字节直至下一个 `'\n'`，递增 `Diagnostics.OversizedLinesSkipped`，随后继续正常解析后续行，绝不因单条超大工具输出作废整个长会话。
2. **损坏行局部隔离**：单行 JSON 反序列化失败仅递增 `Diagnostics.MalformedLinesSkipped`，不影响同文件已闭合或后续有效轮次。
3. **字节偏移精确追踪**：逐行累加真实读取字节数（含行尾换行符），在每条闭合轮次 `ParsedTurn` 与工具轨迹 `ParsedToolTrace` 上记录紧随完成记录 `'\n'` 之后的精确字节位置 `EndByteOffset`。

核心导出签名收敛如下：

```go
package history

type AgentKind = string // "codex" | "traex" | "claude_code" | "pi" | "antigravity"

func SupportedKinds() []AgentKind
func ScanSources(ctx context.Context, opts ScanOptions) ([]SourceFile, error)
func CursorMatchesUnchanged(src SourceFile, cur ImportCursor) bool
func ParseFileStream(ctx context.Context, src SourceFile, opts ParseOptions, cb ParseCallbacks) (ParseResult, error)
```

- `ScanSources` 仅对每个候选文件做 `O_NOFOLLOW` 打开、读取首 `4 KiB` 计算 `HeadFingerprint` 并对头部 `<= 64 KiB` 做轻量元数据嗅探（填充 `SessionIDHint`、`ParentSessionIDHint`、`SubagentRoleHint`、`TitleHint`、`WorkspacePath`、`StartedAtHint`），避免在扫描预览阶段全量读取上千个多 MiB 历史文件。
- `ParseFileStream` 通过流式回调 `ParseCallbacks{OnMeta, OnTurn, OnTrace}` 边读边向上层交付已闭合轮次，内存占用与文件总大小解耦。

---

## 4. 增量断点续导水位机（`ImportCursor`）

活跃编码会话的本地 JSONL 文件会在用户日常开发过程中持续增长，也可能因宿主执行上下文压缩、分叉改写或原子替换（`temp + rename`）而发生文件重写。`ImportCursor` 通过「快照快跳 + 双指纹断点续读 + 失配归零重扫 + 半行与未闭合轮次留存」四段机制保证增量导入既高效又无损。

```mermaid
flowchart TD
    Start["发现历史源文件 SourceFile"] --> HasCur{"存在已提交水位 ImportCursor?"}
    HasCur -->|"否 (首次导入)"| StreamZero["从偏移 0 流式解析"]
    HasCur -->|"是"| FastSkip{"FileSize + MtimeNS + HeadFingerprint 完全一致?"}
    FastSkip -->|"是"| Skip["O(1) 免打开快跳 (0 行读取)"]
    FastSkip -->|"否"| SizeCheck{"src.FileSize >= cur.ResumeByteOffset?"}
    SizeCheck -->|"否 (文件被截断缩小)"| ResetZero["ResetFromZero = true · 从偏移 0 重扫 (存储层逐轮去重)"]
    SizeCheck -->|"是"| DualFP["读头部 64KiB 内元数据并校验 HeadFingerprint (首 4KiB) + BoundaryFingerprint (游标前 256B)"]
    DualFP --> FPMatch{"双指纹全部匹配?"}
    FPMatch -->|"否 (文件被原子改写/前缀变化)"| ResetZero
    FPMatch -->|"是"| SeekResume["Seek(cur.ResumeByteOffset) 仅解析新增尾部"]
    StreamZero --> TailGuard["逐行流式推进 · 丢弃 EOF 无换行符半行"]
    ResetZero --> TailGuard
    SeekResume --> TailGuard
    TailGuard --> OpenTurn{"EOF 处存在未闭合轮次 (HasOpenTurn)?"}
    OpenTurn -->|"是 (等待最终回答/工具未收尾)"| AnchorOpen["NextCursor.ResumeByteOffset 锚定至 openTurnStartOffset"]
    OpenTurn -->|"否 (所有已读完整轮次均已闭合)"| AnchorEnd["NextCursor.ResumeByteOffset 推进至最后完整行末尾"]
```

### 4.1 `ImportCursor` 数据结构

| 字段 | 类型 | 语义与校验职责 |
| --- | --- | --- |
| `agent_kind` / `source_path` | `string` | 宿主类型与规范化源文件绝对路径 |
| `device` / `inode` | `uint64` | 最近一次观测到的文件系统设备号与 inode（辅助诊断原子替换） |
| `file_size` / `mtime_ns` | `int64` | 最近一次扫描/导入完成时的文件字节大小与纳秒级修改时间 |
| `head_fingerprint` | `string` | 文件头部 `[0 : min(file_size, 4096)]` 首 `4 KiB` 字节的 SHA-256 十六进制摘要 |
| `resume_byte_offset` | `int64` | 下一次增量续导的安全起始 `Seek` 字节偏移（始终对齐完整行边界或未闭合轮次起点） |
| `boundary_fingerprint` | `string` | 游标前窗口 `[max(0, resume_byte_offset - 256) : resume_byte_offset]` 的 SHA-256 十六进制摘要 |
| `next_turn_index` | `int` | `< resume_byte_offset` 范围内已闭合发出的轮次序号计数 |
| `last_message_id` / `last_event_at` | `string` | 最近一条已闭合轮次的确定性消息 ID 与事件时间戳 |
| `has_open_turn` | `bool` | 标记上次到达 EOF 时是否存在已开始但尚未收到最终助手完成回复的在途轮次 |

### 4.2 四项安全不变量

1. **O(1) 免打开快跳（`CursorMatchesUnchanged`）与工具轨迹补录旁路**：
   - 只要 `FileSize`、`MtimeNS` 与首 `4 KiB` `HeadFingerprint` 三者与已提交水位一致，且请求未要求升级补录工具轨迹（即不存在 `req.IncludeToolTraces == true && !wm.IncludeToolTraces`），即判定文件自上次处理后无任何新刷盘字节（即便 `HasOpenTurn == true`，在途轮次也尚未落盘新行），直接跳过打开与解析。
   - 若此前仅执行过问答导入（水位记录 `include_tool_traces = false`），后续扫描或导入开启 `include_tool_traces = true` 时，自动旁路 O(1) 快跳并从偏移 `0` 流式重读该源：既有问答经双层去重原样跳过，缺失的工具轨迹则被无损补录，并在新提交水位上标记 `include_tool_traces = true`。
2. **追加增长双指纹核验与 `Seek(ResumeByteOffset)`**：
   - 当 `src.FileSize > cur.ResumeByteOffset`（或 `MtimeNS` 更新）时，解析器先在偏移 `0` 读取头部 `<= 64 KiB`（恢复 `session_meta`、`cwd`、`forkPoint` 等跨整文件生效的会话上下文，并核验 `HeadFingerprint`），再定点读取 `[max(0, ResumeByteOffset-256) : ResumeByteOffset]` 核验 `BoundaryFingerprint`。
   - 这种设计同时兼容 `O_APPEND` 原地追加写盘与「保持历史前缀不变、整文件重写到临时文件再 `rename` 覆盖（inode 改变但内容仅尾部增长）」两类宿主落盘模式，验证通过后直接 `Seek(cur.ResumeByteOffset, io.SeekStart)` 读取增量尾部。
3. **截断与前缀改写时的 `ResetFromZero` 归零保底**：
   - 一旦检测到 `src.FileSize < cur.ResumeByteOffset`，或 `HeadFingerprint` / `BoundaryFingerprint` 任一失配，解析器立即置 `Diagnostics.ResetFromZero = true` 并回退到偏移 `0` 全量重扫该文件。由于存储层实施逐轮双层非破坏性去重，前序已导入轮次会被无损跳过，改写后新增或补齐的轮次则被精确补录。
4. **EOF 半行留存与未闭合轮次锚定（`openTurnStartOffset`）**：
   - **半行留存**：若宿主正在并发写盘导致文件末尾残留一段未以 `'\n'` 结尾的不完整字节流，解析器忽略该尾部残行，且绝不将 `ResumeByteOffset` 推进越过该残行起点。
   - **未闭合轮次保护**：状态机在消费每轮起始的 `user` 提问（或子会话任务头 `SYSTEM_MESSAGE`）时记录其起始字节偏移 `openTurnStartOffset`。若直至 EOF 该轮仍停留在中间工具调用或生成中状态（例如 Pi `stopReason == "toolUse"`、Claude Code `tool_use` / `tool_result` 后尚未出现 `end_turn` 回复、Antigravity 步骤为 `IN_PROGRESS` 或携非回复型工具调用、Codex 已记录提问/工具但无最终助手回答），解析器**不发出半成品轮次**，并将 `NextCursor.ResumeByteOffset` 回退锚定在 `openTurnStartOffset`（置 `HasOpenTurn = true`）。待宿主后续刷入最终回答后，下次增量导入从 `openTurnStartOffset` 重新读取该轮全部步骤并完整配对 `Q + A`，确保绝不丢失在途提问、也绝不把工具调用前的过渡语误归档为最终回答。

---

## 5. Unified Schema v31 存储映射、双层去重与副作用隔离

### 5.1 `ops_records`（`kind = 'legacy_history'`）双子类型与细粒度状态机

遵循[数据库状态字段准则](boundaries.md#database-state-rules)，历史导入复用 `ops_records` 表（依托唯一索引 `idx_ops_records_identity` `UNIQUE(kind, scope_id, subject_id, ref_id) WHERE ref_id <> ''` 与范围查询索引 `idx_ops_records_scope_kind` `(scope_id, kind, status, updated_at DESC)`），通过 `subject_id` 与主键前缀无冲突地承载两类记录：

| 子类型 | `id` 主键格式 | `scope_id` | `subject_id` | `ref_id` | `payload_json` 核心载荷 |
| --- | --- | --- | --- | --- | --- |
| **源级增量水位**（Source Watermark） | `lh:wm:<dataset_id>:<ref_id>` | `<dataset_id>`（按不可变物理数据集隔离，项目解绑重建新 `dataset_id` 不误继承旧跳过水位） | `watermark:<agent_kind>`（如 `watermark:codex`） | `src:<sha256_hex(canonical_source_path)>`（预留可选 `\x00<sub_key>` 子会话扩展键，保障未打开解析 `session_id` 前即可 O(1) 定位水位） | `ImportCursor` 全字段 + `project_id`、`agent_id`、`session_id`、`include_tool_traces`、`imported_qa_count`、`imported_trace_count`、`dedup_skipped_count`、`filtered_count`、`malformed_count`、`last_run_id`、`last_phase` |
| **批次运行回执**（Import Run Receipt） | `lh:run:<run_id>` | `<dataset_id>`（单项目导入）或 `global`（全活跃项目或多项目导入） | `run` | `<run_id>` | `run_id`、`trigger`、`requested_project_id`、`requested_project_ids`、`requested_agent_kinds`、`include_tool_traces`、`discover_workspaces`、`phase`、`started_at`、`finished_at`、`files_scanned`、`files_unchanged`、`sessions_touched`、`imported_qa_count`、`imported_trace_count`、`dedup_skipped_count`、`filtered_count`、`malformed_count`、`unmatched_workspace_count`、`failed_source_count`、`touched_project_ids`、`touched_dataset_ids`、`projects`、`source_errors` |

> **只读扫描零落库红线**：`POST /api/history-imports/scan` 与 `memlane setup history scan` 仅只读查询既有 `ops_records` 水位进行增量比对，**绝不写入或更新**任何 `ops_records` 行。

两类记录的状态值（`status`）、错误码（`error_code`）与尝试次数（`attempt_count`）支持直接查库定位实际运行阶段与故障原因：

| `status` | 适用对象 | 写入时机与触发条件 | 典型 `error_code` | 排障语义与后续恢复动作 |
| --- | --- | --- | --- | --- |
| `running` | 批次（`lh:run:<run_id>`；`RecoverStaleHistoryImports` 同时覆盖水位与批次） | 批次导入启动时写入 `lh:run:<run_id>`（`attempt_count = 1`，`payload_json.phase` 记录当前阶段），源级水位则随各源结果单事务原子落盘 | `""` | 任务正在执行中；若守护进程异常退出导致重启后无对应内存活跃任务，`RecoverStaleHistoryImports` 自动将遗留的 `running` 批次与水位统一收口为 `interrupted`。 |
| `committed` / `succeeded` | 水位（`committed`）/ 批次（`succeeded`） | 源文件的有效轮次、`sessions` 汇总、FTS5 索引与累计新水位在同一 `WriteTx` 内全部原子提交成功（批次全部源文件无故障完成） | `""` | 正常完结态；下次扫描命中 `(FileSize, MtimeNS, HeadFingerprint)` 直接 O(1) 快跳。 |
| `partial_failed` | 水位 / 批次 | 已成功提交有效轮次并推进水位，但文件内存在被跳过的损坏行、超限行或批次内部分源文件失败 | `malformed_jsonl_line` / `oversize_turn_skipped` / `privacy_filtered` / `partial_source_errors` | 有效数据已安全入库；可据 `error_code` 与 `payload_json` 中的诊断计数区分源格式瑕疵与局部文件读取失败。 |
| `failed` | 水位 / 批次 | 在水位推进前发生不可恢复错误，事务回滚、原水位保持不前进 | `source_io_error` / `parse_header_invalid` / `sqlite_write_failed` | 本次未产生脏水位；修复文件权限或磁盘错误后重新执行导入即可从上一有效水位重试。 |
| `rejected_conflict` | 水位 | 检测到源文件发生截断缩小（`size < resume_byte_offset`）或首/边界指纹失配（文件被重写而非追加） | `source_truncated` / `fingerprint_mismatch` | 记录冲突证据后触发 `ResetFromZero` 从偏移 `0` 归零重扫；重扫提交成功后更新为新的 `committed`（或 `partial_failed`）水位。 |
| `interrupted` | 水位 / 批次 | 进程崩溃或重启启动时发现遗留的孤儿 `running` 记录 | `interrupted` | 证明前次执行在提交前中断；由于写事务具备原子性，下次导入直接按已落盘的旧水位安全续跑。 |
| `cancelled` | 水位 / 批次 | 用户取消请求或网关优雅停机导致 `context.Context` 取消 | `context_cancelled` | 已提交的前序会话批次保留，未提交的当前会话事务回滚，下次可无缝续导。 |
| `aborted_unbind` | 水位 / 批次 | 导入过程中目标项目被用户解绑移除、禁用或校验为非活跃项目 | `project_unbound` | `WriteTx` 内复核项目状态失败后立即中止写入，防止向已解绑数据集继续灌入历史记录。 |

### 5.2 主体身份继承与跨通道（实时 Hook `/ingest` ↔ 历史导入）双层幂等去重

在日常使用中，同一个长会话完全可能「前半段在未接入 Memlane 时产生于本地磁盘，后半段在接入 `memlane hook` 后经 `POST /ingest` 实时入库并已完成记忆提炼」，或「边实时对话边手动触发历史导入」。`ImportHistoricalSessionBatch` 在每个会话批次的单个 `WriteCoordinator` 写事务内按以下严格顺序处理交叠：

1. **用户删除墓碑尊重（防重导复活）**：
   - 在事务内按 `(dataset_id, session_id)` 检查既有 `messages`。若存在 `archive_state = 'deleted'` 墓碑（表明用户此前已在桌面端主动清除了该会话原文），直接跳过已删会话/轮次，**绝不复活用户已删除的内容**，同时允许源水位正常推进记录跳过状态。
2. **非空 `(agent_id, user_id)` 三级解析与同主键合并**：
   - Unified Schema v31 中 `sessions.agent_id` 与 `messages.agent_id` 均为无 `agents(id)` 外键约束的 `TEXT NOT NULL DEFAULT ''`，但会话详情读取（`/api/raw-records/session-message`）、单会话删除及 MCP `read_archive` 上下文锚点展开均要求同会话内一致且**非空**的 `(agent_id, user_id)`，且 `sessions` 主键为 `(dataset_id, session_id, agent_id, user_id)`。解析优先级固定为：
     1. **继承既有会话主体**：若 `(dataset_id, session_id)` 在 `sessions` 或 `messages` 中已有记录，严格继承其现有的非空 `(agent_id, user_id)`，使历史补录的前序轮次与实时 Hook 采集的轮次精确合并入同一条 `sessions` 汇总行，绝不分裂为两个重复会话；
     2. **绑定唯一活跃注册 Agent**：若库中尚无该会话，且 `agents` 表中恰好存在唯一活跃未归档（`archived = 0`）且 `kind == agent_kind` 的已登记主体，采用 `(agent.ID, coalesceNonEmpty(agent.PrincipalID, agent.ID))`；
     3. **未接入宿主确定性回退**：回退为 `(agent_kind, "local_history")`（例如 `("claude_code", "local_history")`），桌面端与 MCP 通过内置宿主品牌映射与 `hooks.CanonicalHost` 直接展示正确的品牌名称与图标。
3. **双层非破坏性去重（2-Tier Non-Destructive Deduplication）**：
   - 预加载当前 `(dataset_id, session_id)` 下的既有消息索引，对每条待导入候选轮次依次执行两层匹配：
     - **Tier 1（确定性键 / `MessageID` 匹配）**：在 `(dataset_id, session_id, kind)` 内比对 `capture_key`、`native_idem_key` 或 `meta_json.$.message_id`。Codex、Claude Code 与带 `"antigravity-"` 前缀的 Antigravity 会话在此层即可精确命中实时采集记录。
     - **Tier 2（规范化内容指纹匹配）**：在同一 `(dataset_id, session_id, kind)` 内比对问答规范化内容摘要 `sha256(norm(cleanQuestion) + "\x00" + norm(answer))`，或工具轨迹标识（`call_id` / `(origin_function, params_sha256, event_at)`）。该层专门解决实时扩展采用随机轮次标识（如 `pi` 实时扩展每次生成 `turn = randomUUID()`）导致的跨通道 ID 不一致问题。
   - **双向非破坏性去重与接入后会话合并**：
     - *历史导入 → 既有实时消息*：凡命中 Tier 1 或 Tier 2 的既有记录，**仅递增 `dedup_skipped_count` 并原样跳过，严禁覆盖既有数据库行**——完整保留实时消息已有的 `delivery_purpose = 'qa'`、`extract_phase`（`queued` / `succeeded` 等）、`entry_id` 以及已提炼出的结构化 `memories`。当在同 `(dataset_id, session_id, agent_id)` 且 `archive_state = 'available'` 下通过 **Tier 1 唯一 `row_id`** 命中既有行且存在新增 `read_paths` 时，执行 **H2 `Enrich-on-Dedup`**：经 `MergeMessageReadPathsTx` 仅原子保序并集更新 `meta_json.{read_paths, post_error_read_paths, subagent_read_paths, read_paths_truncated}` 与 `AppendQASearchPhrasesTx`，**绝不修改 `capture_phase` / `extract_phase` / `updated_at`、绝不触发重提炼**（Tier 2 模糊指纹与墓碑行一律禁补）。
     - *H1 库内旧成功读 Trace 自回填与 H3 水位版本（`read_paths_ver: 1`）*：网关启动后台单飞执行一次幂等 H1 迁移（`ops_records` `app:migration:read_paths_from_traces_v1`），按同会话四元组单调 `row_id` 序将既有成功直读 `capture_trace` 路径归并至对应可用 `capture_qa`（不删改原 `capture_trace`）；源水位记录 `read_paths_ver: 1`，常规 `scan` 保持 O(1) 快跳并汇报 `legacy_watermarks_without_read_paths`，当用户按需触发 `enrich_read_paths: true` 时仅对 `read_paths_ver < 1` 源从头流式重扫补齐并升级水位至 `1`，完成后刷新 `doc-reads` 缓存。
     - *实时 Hook `/ingest` → 既有历史消息*：`EnqueueGatewayCaptureWithSchedule` 在 `capture_key` 未直接命中时，反向核对同会话内 `capture_origin = 'history_import'` 的 `message_id` 与问答/工具内容指纹（含 `meta_json` 持久化的 `qa_hash` / `trace_hash`）：命中 `archive_state = 'deleted'` 墓碑时直接返回 `409` 拒绝复活；命中 `archive_state = 'available'` 时按幂等已归档去重返回 `200`（不重复插入消息、不排队触发提炼，并同步并集更新本轮 `read_paths`）；若同宿主未接入前导入的历史会话后续接入 Agent 并续聊，写事务内自动将该会话既有 `user_id = 'local_history'` 记录迁移合并至实时 `(agent_id, user_id)` 主体，避免同一会话分裂为两条 `sessions` 汇总行。

### 5.3 `messages` 精确落库态与同步 7 列 FTS5 索引策略

仅对未命中墓碑与双层去重的缺失轮次执行 `INSERT INTO messages`，各列与 JSON 信封严格固定如下：

| 字段 | 历史导入固定取值 | 设计依据与约束验证 |
| --- | --- | --- |
| `task_id` | `NULL` | 排除在 `idx_messages_task_id` 与 `NextGatewayWork`（要求 `task_id IS NOT NULL`）之外。 |
| `entry_id` | 顶层主会话与 `btw` 非辅助问答：`"lh_" + <32位十六进制确定性摘要>`；非 `btw` 子会话、辅助标题会话及全部 `capture_trace`：`""` | 仅顶层主会话与人类 `btw` 侧聊问答进入全文检索与 `rawqa:<entry_id>` 引用；非 `btw` AI 子会话与 `codex_title` 保持 `entry_id = ''`，维持与实时采集一致的检索信噪比隔离。 |
| `delivery_purpose` | `'archive_only'` | 明确标识该记录仅用于原文归档与检索，不承担记忆提炼投递职责。 |
| `archive_state` | `'available'` | 原文立即可供桌面端「原始记录」与 MCP L3 `read_archive` 读取。 |
| `auxiliary_kind` | `''`（命中 `tracepolicy.CodexAuxiliaryRule` 时标为 `'codex_title'` 或 `'codex_summary'`） | 列表与搜索在分页前自动隐藏 `codex_title` 独立起标题会话。 |
| `capture_phase` | `'saved'` | 采集落盘已在当前写事务内一步完成。 |
| `extract_phase` | `'not_required'` | 完全不命中 `idx_messages_extract_claim` 与 `idx_messages_project_work` 偏索引；`InboxWorker` 零认领，项目队列监控 `Pending = 0`。 |
| `session_end_phase` / `extract_result_unknown` | `''` / `0`（且 `extract_batch_id`、`extract_attempt_id`、`extract_ready_at` 均为空串） | 无挂起会话收尾或待核对异常提醒。 |
| `payload_json` | `{"content": <问答或工具对象>, "source_meta": <来源元数据对象>}` | **必须包裹顶层 `$.content` 信封**，以兼容目录关键词搜索 `json_extract(m.payload_json, '$.content')` 及统一归档正文解包逻辑。 |
| `meta_json` | 含 `"capture_origin": "history_import"`、`"message_id"`、`"payload_sha256"`、`"context_date"`、`"archive_title"`、`"archive_parent_id"`、`"archive_subagent_role"`；**严禁写入 `capture_created_at`** | 统一以 `"capture_origin": "history_import"` 标识历史导入来源，驱动下游所有副作用隔离守卫。 |

在同一 `WriteTx` 内完成消息插入后，依次同步执行三步原子收敛：

1. **同步写入 7 列 FTS5 索引**：对本次新插入且分配了 `entry_id = "lh_" + <32hex>` 的顶层主会话与 `btw` 非辅助问答，直接调用 `engine.InsertQASearchChunksTx` 写入 `search_chunks`（`source_kind = 'qa'`，`message_row_id = row_id`）及 `search_fts`。与此同时，原生记忆引擎 `core/engine/native/v30_search.go` 的 `qa` 检索分支执行两项精确适配：
   - 将 `q.delivery_purpose = 'qa'` 放宽为 `q.delivery_purpose IN ('qa', 'archive_only') AND q.auxiliary_kind = ''`（由于实时与历史的非 `btw` 子会话均无 `entry_id` 与 `search_chunks`，子会话噪音隔离 100% 保持）；
   - 将用户过滤条件放宽为 `(?3 = '' OR coalesce(nullif(json_extract(q.meta_json, '$.engine_user_id'), ''), q.user_id) = ?3 OR coalesce(json_extract(q.meta_json, '$.capture_origin'), '') = 'history_import')`，确保携 UUID `PrincipalID` 的获准项目 Agent 在调用 MCP `recall` 时也能正常召回该项目下 `user_id = 'local_history'` 的历史问答。
2. **重算 `sessions` 汇总与主子会话层级**：每个受影响会话调用一次纯 SQL 归约器 `RecomputeSessionSummaryTx(ctx, tx, datasetID, sessionID)`，从 `messages WHERE archive_state = 'available'` 精确重算 `qa_count`、`trace_count`、`title`、首末活动时间及递归父子关系（`nesting_depth`、`is_top_level`、`child_count`）。纯历史导入新建的会话置 `sessions.status = 'archived'`；若该会话此前已是活跃实时会话（`status = 'active'`），则保留 `'active'` 不降级。
3. **原子落盘源水位**：调用 `UpsertHistoryWatermark` 在同一事务提交 `ops_records`（`kind = 'legacy_history'`）最新水位，确保进程在任意时刻崩溃都不会出现「水位已前进但消息未落库」或「索引与原文失步」。

### 5.4 系统副作用隔离契约

为防止历史存量数据干扰实时连接治理、首装引导与删除一致性，系统围绕 `meta_json.$.capture_origin == 'history_import'` 实施四项硬隔离：

| 隔离维度 | 潜在串扰风险 | 隔离守卫契约 |
| --- | --- | --- |
| **1. 实时连接健康度防伪造**（`/api/connections` & `setup verify`） | 新接入 Agent（如 `agents.id == "codex"`）尚处 `waiting_session` 待首轮真实 Hook 验证态时，若统计全部 `capture_phase = 'saved'` 消息，导入旧历史会将其伪造翻转为 `healthy`。 | `loadCaptureActivity` 与 `projectLastSavedAt` 显式过滤 `coalesce(json_extract(meta_json, '$.capture_origin'), '') <> 'history_import'`，连接状态仅认真实实时采集回执。 |
| **2. 首装向导进度隔离**（`firstMemoryProgress`） | 首装完成后尚未产生真实对话前导入历史记录，可能误触发首条记忆采集进度并因 `extract_phase = 'not_required'` 永远停留在已采集未提炼态。 | 历史导入行省略 `capture_created_at`，且 `onboardingQA` 显式排除 `capture_origin = 'history_import'`。 |
| **3. 未授权历史主体按钮隔离**（`ReadArchivedSessionPage`） | 桌面端默认对 `delivery_purpose = 'archive_only'` 问答展示「提炼这条问答」按钮，而未在 `agents` 表注册 `maintain` ACL 的历史 `agent_id` 点击该按钮会触发 `403` 拒绝。 | `ReadArchivedSessionPage` 对 `capture_origin = 'history_import'` 的记录保持 `ManualState = ""`，不在界面渲染无效的手动单条提炼入口。 |
| **4. 原文清除与 FTS5 同步清理**（`EraseCaptureArchive`） | 用户在桌面端清除已导入会话时，若依赖异步任务清理索引，会导致删除后搜索仍残留命中或重导时复活。 | `EraseCaptureArchive` 在同一 `WriteTx` 内调用 `engine.DeleteQASearchChunksTx` 即时清理该会话全部 `row_id` 对应的 `search_chunks` 与 `search_fts` 行（无引擎提炼产物时直接置 `cache_cleanup_state = 'complete'`），并保留 `archive_state = 'deleted'` 墓碑阻断后续重导复活。 |

---

## 6. 接入网关 API、Setup CLI 与桌面交互契约

### 6.1 接入网关 `/api/history-imports*` 接口契约

所有历史导入管理接口均挂载于接入网关本地 Loopback HTTP 服务下，强制校验管理令牌（`Authorization: Bearer <ManagementToken>`），请求与响应 DTO 统一定义在纯标准库包 `core/wire` 中：

| 端点 | 方法与语义 | 核心请求参数 | 核心响应与行为契约 |
| --- | --- | --- | --- |
| `/api/history-imports/scan` | `POST` · 同步只读扫描预览（**零数据库写入**） | `project_id`（可选，单项目）、`project_ids`（可选 `[]string`，与 `project_id` 合并去重限定目标项目集合；传无效/受保护 ID 返回 `404`/`403`）、`agent_kinds`（可选，限定宿主列表）、`include_tool_traces`（可选） | 调用 `ScanSources` 发现本机源，经 `CanonicalWorkspacePath` + `ResolveGitWorktreeMainPath`（双向校验合法派生 Git Worktree 并映射回主仓路径，损坏或伪造 Worktree 一律 fail-closed）+ `MatchProjectByPath` 归属至活跃非保护项目，对比库内既有 `ops_records` 水位，返回 `matched_projects`（按项目与宿主拆分新增/增量会话数、预计新增问答与工具数、无变化快跳文件数）及 `unmatched_workspaces`（未关联路径、宿主列表与会话数）。 |
| `/api/history-imports` | `POST` · 单飞导入执行（支持同步 `200` 与守护进程异步 `202`） | `project_id` / `project_ids`（可选，均空表示全部活跃非保护项目）、`agent_kinds`（可选）、`include_tool_traces`（可选）、`discover_workspaces`（可选 `bool`）、`async`（可选 `bool`，默认 `false` 同步返回 `200 OK`；设为 `true` 时先同步校验参数与目标项目并尝试单飞锁，立即持久化 `running` 回执后交由守护进程后台 goroutine 执行并返回 `202 Accepted` + `accepted: true`）、`trigger`（可选） | 网关进程内单飞互斥保护（并发重入时返回 `409 history_import_running`）；后台任务绑定 `Server` 生命周期 `context` 与 `WaitGroup`（桌面端关窗不中断守护进程继续导入，`Server.Shutdown` 时优雅取消并等待当前单会话短事务退出收口为 `cancelled`）；每完成一个发生写入的项目即时发布 `PublishEvent("session_updated", projectID, datasetID)` 驱动桌面端 SSE 实时刷新。 |
| `/api/history-imports/status` | `GET` · 运行态与最近回执查询 | `?project_id=<id>`（可选查询参数） | 返回当前正在执行的导入任务实时进度（若有且覆盖目标 `project_id`，含多项目 `requested_project_ids` 命中判断），以及从 `ops_records`（`kind = 'legacy_history'`）读取的最近完成批次运行回执与按项目/宿主聚合的源水位统计。 |

### 6.2 Setup CLI 契约（`cmd/memlane setup history`）

为满足命令行自举、自动化回归验收与无 UI 后台守护场景，`cmd/memlane setup` 提供 `history` 子命令族：

```sh
memlane setup history scan   [--config /绝对路径/runtime.json] [--project <id>] [--agent <kind>] [--include-traces] [--json]
memlane setup history import [--config /绝对路径/runtime.json] [--project <id>] [--agent <kind>] [--include-traces] [--discover-workspaces] [--json]
memlane setup history status [--config /绝对路径/runtime.json] [--project <id>] [--json]
```

- **在线接入网关校验与优先路由**：当 `.service-owner` 被持有时，CLI 先经 `daemon.VerifyOwnerRecord` 校验守护进程归属凭据与配置路径，并通过无鉴权 Loopback `/api/health` 核对 `owner_pid` 一致后，才通过 `internal/controlplane.Client` 携带管理令牌调用在线接入网关的 `/api/history-imports/*` 接口（若锁持有者无匹配守护回执则直接返回锁冲突错误，绝不向未知进程外发管理令牌）。该策略避免了 CLI 子进程与在线守护进程争抢 `memlane.sqlite3` 写锁，同时对正式安装运行包与日常开发配置（`.local/daily/runtime.json`）保持一致行为。
- **离线零写入只读与持锁导入**：当后台守护未启动时，只读 `scan` 与 `status` 严格零落盘（不创建 `.service-owner`、不初始化或迁移不存在的 `memlane.sqlite3`、不生成 `-wal`/`-shm` 旁路文件）；`import` 则获取 `.service-owner` 独占锁并通过 `domain.ValidateStorePath` 校验单库版本后打开 `UnifiedStore` 执行 `ImportHistoricalSessionBatch`（当批次状态为 `failed`、`aborted_unbind`、`cancelled` 或 `interrupted` 时返回非零退出码 `1`）。

### 6.3 MyGo 桌面端交互与冷启动性能护栏

- **首装向导可选后台异步导入（默认关闭）**：在首装向导确认页「项目」分组底部提供「同时导入所选项目的本机历史对话」开关行（默认关闭，中性徽标 `默认关闭`；未选项目时置灰并点击提示先勾选项目；开启后展开温和 `Warning` 提示说明耗时约需几分钟、零模型调用且后台不阻塞）。应用阶段执行到历史导入项时以 `async: true` 与 `project_ids` 交由守护进程异步接管，该项置为 `后台运行中` 并立即完成向导应用，让用户直接进入「试一下」或关闭窗口，同时以 `1.5s` 间隔轮询进度并在完成后翻转为完成态与刷新数据集。
- **项目「管理」页两步显式异步交互与状态接力**：在桌面端项目页「管理」标签页（`app/settings`，位于「工具轨迹提炼」与「危险操作」分组之间）提供遵循 V4 视觉规范的「历史对话导入」分组：
  1. 行标题为「从本机 Agent 导入历史记录」，副标题明确提示「仅归档至本项目原始记录并支持全文搜索，不触发模型提炼」；
  2. 打开项目「管理」页时按需触发单次非阻塞 `GET /api/history-imports/status?project_id=<id>` 检查：若守护进程正在执行覆盖该项目的导入（如刚从首装启动），自动接力进入异步进度轮询；
  3. 用户点击「扫描本机记录」触发当前项目范围的 `POST /api/history-imports/scan`，行内即时展示可导入的新增/更新会话数与问答条数预览（无新增内容时提示已是最新）；
  4. 用户确认后点击「导入归档」以 `async: true` 启动守护进程后台异步导入，并以 `>= 1.5s` 间隔轮询实时展示已处理会话与问答计数（关窗仍继续执行），完成后自动展示回执并刷新数据集。
- **冷启动零开销硬门禁（`ML008–ML012`）**：严格遵守桌面端渲染与冷启动规范，禁止在 `Draw` / `View` 渲染回调内执行任何文件或网络 I/O（`ML010` / `ML011`），禁止低于 `500ms` 的高频轮询（`ML009`，历史导入轮询固定 `>= 1500ms`），且**严禁**在 `App.Start()` 或首页 `/api/overview/bootstrap`（`ML012`）阶段自动发起历史会话扫描或状态请求，确保客户端首屏冷启动帧预算零回退。
