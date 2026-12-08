# Memlane 领域词汇

Memlane 积累项目记忆，并供获准的 Agent 使用。这里约定系统组件、架构分层、两层记忆链路与接入用语作为唯一词表，严格区分底层存储服务、接入治理、模型代理，以及「采集（Capture）→ 提炼（Memory）」链路与权限状态。

## Language

### 一、系统三组件与代码分层（唯一名称）

**记忆引擎（原生 Go 引擎）** 由 `core/engine/native` 在守护进程内实现 `MemoryEngine` 五组原语（`Health`/`Ingest`/`Extract`/`Search`/`GetItem+DeleteItem`），经 `SQLiteHandles` 与 `core/domain` 共享同一原生单库 `memlane.sqlite3`（Unified Schema v31：9 张窄业务表 + 1 张统一 `search_fts` FTS5 虚表，0 视图 / 0 触发器，无知识图谱、无向量 RAG），承担零图谱单趟提炼（Rejecter-Gate 拒收低价值噪音 + 全证据三路裁决换版）与统一 7 列加权 FTS5 词法检索。
_Avoid_: Cognee 引擎、Cognee 记忆服务、知识图谱引擎（状态列表与服务详情统一称为「记忆引擎（原生 Go 引擎）」）。

**接入网关**：由 Go 单二进制 `cmd/memlane daemon` 承载的本地控制面与宿主入口（`core/gateway`），暴露 `/api/*`、`/ingest`、`/recall`、`/session-end`、`/mcp`，并由单点独占写入的私有 SQLite（`memlane.sqlite3`，`core/domain`）维护项目注册表、主体 ACL、获准采集的会话原文、投递回执、溯源日期、召回打点与目录投影。
_Avoid_: 控制面、控制面服务、记忆网关、服务网关

**Agent 模型代理**：在选择使用已连接 Coding Agent（不填 API Key）时，将记忆提炼等模型请求转发给本机 Agent 执行的本地 OpenAI 兼容代理服务（`core/gateway/completion` + `kit/agents/bridge`）；直连 Provider / Ollama 时不经过该代理。
_Avoid_: Agent 整理通道、整理通道、模型通道、补全端点、补全桥

**单一 Go 二进制与三段分层**：`cmd/memlane` 收口 `app` | `daemon` | `hook` | `mcp` | `setup` | `dev`。三段分别为零业务底座 `kit/*`、领域与应用层 `core/*`（含隔离的原生引擎）和 `app/*`（桌面根包、无环子包 `shell`/`settings` 及 `app/api`，项目页四标签「记忆｜原始记录｜遗忘盒子｜管理」）、最小非 Go 区（`core/hooks/assets/pi/` 无状态 TypeScript 扩展与 `web/website/` 静态官网）。全仓 `0` 个 `.py` 文件，工程命令由仅用标准库的独立 Go 工具 `tools/devtool/` 与薄 POSIX sh 包装器驱动。产品运行时零 Python、Cognee、uv、venv。

**原生日常库**默认位于 `~/.memlane/library-native/memlane.sqlite3`（Unified Schema v31：9 张窄业务表 + 1 张统一 `search_fts` FTS5 虚表，0 视图 / 0 触发器；打开 v30 单库时自动原子无损升级至 v31）。单库使用 `0600` 与 WAL，历史 `~/.memlane/library`、`.local/daily/official-store`、带 Cognee 标记的库及 `<v30` 旧库只读保护，启动拒绝打开。

**三层会话检索（L1 / L2 / L3）**：Memlane 以「会话即资产」为核心定位，按「低占用、低 token 开销、跨 Agent 高效检索」分层协作：
- **L1 被动快查（Hook）**：首轮有效提问触发严格 FTS5 词法探针（`StrictHookRelevance`，7 列加权 BM25 `10.0/5.0/8.0/3.0/6.0/3.0/0.8` 与强项目锚点门控），命中附 `[mem:<id> | session:<session_id> | date:<effective_date>]` 溯源；0 命中历史追问仅在双门控下输出 `<25` token 的 L2 提示；普通编码轮次 0-token 静默。
- **L2 主动多同义词召回（MCP `recall` / Pi 工具）**：主 `query` + 可选 `0–4` 条口语/双语/符号扩展 `queries` 经加权 RRF 融合检索活跃记忆（含 `synonym_tokens` 辅列）与预留的 `raw_qa` FTS5 兜底槽位（附 `superseded_memory_exists` 防毒化标记），受按 `(agent_id, scope)` 计数的轻量突发令牌桶（`capacity=6, refill=1/10s`）保护。
- **L3 会话深读（MCP `read_archive` / Pi 工具）**：按 L1/L2 返回的 `session_id` / `entry_ids` 执行项目隔离的参数化会话/轮次原文查证。

### 二、两层记忆内容与「采集 → 提炼」链路

Memlane 采用极简两层内容模型：**原始采集记录（Capture） → 结构化记忆（Memory）**，通过单向实时流水线（项目开启自动采集 → 宿主经 `memlane hook` / `pi` / `/mcp` 实时上报 → Go 网关持久保存原文及投递决定 → 符合策略的材料进入记忆引擎异步提炼）流转。

**记忆**：Memlane 积累并供用户和 Agent 使用的整体内容（面向用户界面统一称为「记忆」「通用记忆」「搜索记忆」「记忆条目」，内部内容类型仍区分为可复用结论与原始记录）。
_Avoid_: 面向用户的「通用知识」「搜索知识」「整理知识」混用，或将记忆与知识作为两种并列条目类型

**自动采集**：从已授权 Coding Agent 会话与工作区实时接收新材料（对话、工具轨迹、文档）并按授权落盘并记录投递策略的动作与开关。统一词族：自动采集、消息与采集状态、采集状态、采集规则、待采集、等待采集、开始采集、恢复采集、采集受阻、采集异常；表单参数落盘仍使用「保存 / 已保存 / 保存草稿」。
_Avoid_: 自动保存、后台保存、等待保存、保存受阻（避免与「保存配置」混淆）

**记忆提炼**：大模型（经 Agent 模型代理或直连模型 API）通过单趟零图谱提示词（`coding_distill.txt` / `document_distill.txt`）与 Rejecter-Gate 规则从已采集原始记录中抽取高信噪比结构化记忆条目与口语检索词（`search_terms` → `synonym_tokens`）的动作，并经全证据三路裁决完成去重与换版。统一词族：记忆提炼、提炼方式、提炼来源、提炼与记忆策略、工具轨迹提炼（`tool_evidence`）、待提炼、等待提炼、提炼异常、提炼进度。
_Avoid_: 记忆处理、记忆整理、整理记忆、待整理、整理异常、处理方式、处理来源（「整理」语义保留给未来记忆去重与合并）

**已采集记录（Capture / 已保存记忆）**：Memlane 已取得持久化成功回执的原始记录或记忆条目，属于明确的项目或通用范围。采集完成不等于已完成索引，也不等于原始记录已经提炼为记忆条目。
_Avoid_: 将长期记忆当成第三种内容类型、触发 improve 即已完成提炼

**会话**：用户与 Agent 围绕任务进行的一段连续交互，可能包含问题、回答、工具操作和结果。一段会话可以提供多条原始记录，也可以提炼出多条记忆条目。
_Avoid_: 一次会话等于一条记忆

**会话缓存**：记忆引擎或 Agent 在一次会话范围内保留的短期上下文；取得持久化成功回执前，它既不是原始记录，也不是记忆条目。
_Avoid_: 将短期记忆当成项目内容类型、Agent 看过即已采集

**知识条目（Memory / 记忆条目）**：针对项目约定、事实、偏好或经验形成的可复用结论，具有所属范围与出处（`state`/`pitfall` 带 `state_key` 条目支持同键自动刷新并继承召回计数）。它可由用户或 Agent 通过明确的保存动作提交，也可从原始记录中提炼；待索引或索引失败不改变其内容类型。
_Avoid_: 聊天轮次、任务记录、已索引即知识、Agent 说出结论即已入库

**原始记录**：实际保留的会话片段、工具结果或文档片段等材料，可作为记忆出处。原始记录与从中提炼的记忆条目分别保留，采集原始记录本身不计作新增记忆条目。
_Avoid_: 已提炼记忆

**出处**：记忆条目所依据的原文或引用及其具体版本。同一原文的摘要和转述共享来源关系，不构成新的独立证据。
_Avoid_: AI 判断、排名依据

### 三、Agent 连接与权限（方案 C）

**方案 C 宿主接入**：支持 Shell Hook 的核心宿主（Codex、Antigravity、TraeX、TRAE CN 等）统一配置调用 Go 子命令 `memlane hook`（`core/hooks`）进行无状态哑转发；无 Shell Hook 的宿主（`pi`）保留极薄无状态转发扩展（`core/hooks/assets/pi/`）；长尾宿主统一接入 Go 网关标准 `/mcp`（`core/gateway/mcp`）。是否允许采集、项目 ACL 与入队由 Go 网关一处裁决。

**三级 Cognee 冲突策略**：仅针对宿主 Agent 内的记忆插件 / Hook / MCP 挂载点执行检测（不触碰用户独立安装的 Cognee 软件包/Docker/云端账号）：1）旧版 Memlane 派生插件经预览确认后原子迁移替换为 `memlane hook`；2）用户自装第三方/官方 Cognee 插件默认拦截叠加并提示精确路径，严禁静默删除或覆盖；3）其他无关第三方插件/MCP 零改动、零提示。

**Agent 安装**：本机存在的某个 Agent 程序，具有具体路径、产品版本和渠道。发现安装本身不授予记忆访问权限。
_Avoid_: 已连接的 Agent

**接入能力**：某个 Agent 版本和渠道具备的、已经核对过的记忆连接方式。具备接入能力仍需用户授权和实际验证。
_Avoid_: 安装成功即支持

**记忆连接**：用户允许某个 Agent 在指定工作区访问指定范围记忆的授权关系。同一个项目的记忆可以由多个获准连接共用。
_Avoid_: Agent 登录、模型登录

**电脑级连接身份**：将 Memlane 接入当前电脑的 Agent 所登记的稳定身份。可以没有项目、工作目录或记忆授权；配置安装及协议验证分别保留结果，不能据此授予任何项目或通用记忆访问权。
_Avoid_: 已经授权全部项目、已经通过模型提炼验证

**连接协议已验证**：当前身份和代次已由真实 Agent 取得本机协议回执。无授权 pi 的握手不生成验证记忆，也不使用模型；环境是否就绪、具体范围的读写、模型提炼能力及当前启用配置仍分别验证。项目级「已验证连接」保留其读写验收含义，不将协议证明冒充该结果。
_Avoid_: 模型可用、记忆可检索、记忆环境已经准备完成

**已验证连接**：当前连接授权已经取得真实读写验证回执。历史验证记录不能证明变更后的连接或当前记忆引擎仍然可用。
_Avoid_: 曾使用即在线

**日常接入**：用户在自己操作的 Agent 会话中采集和召回项目记忆的能力。
_Avoid_: 提炼执行者

**提炼执行者**：用户选定的、负责按授权材料生成记忆提炼结果的后台 Agent。日常接入可用并不自动代表它具备后台提炼能力。
_Avoid_: 默认连接的 Agent
