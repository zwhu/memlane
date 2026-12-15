# 后续 Roadmap

这里记录已提出的后续演进方向与待排期事项，不作为当前已发布版本的交付宣称。当前产品基线见 [产品定义](product.md)，视觉与交互规范见 [视觉规范 V4](../design/visual-standards-v4-20261120.md)。

---

## 统一单库与原生记忆引擎

- [x] **Unified Schema v31 单库收口与知识图谱彻底移除（`memlane.sqlite3`）**：精简为 9 张窄业务表 + 1 张统一 7 列 `search_fts` FTS5 虚表（0 视图 / 0 触发器），打开既有 v30 单库自动原子无损升级至 v31；彻底移除 `graph_entities`、`graph_edges`、嵌入式图谱前端、`tool_graph` 与桌面「图谱」标签，全仓零知识图谱、零向量 RAG、零 `modernc.org/sqlite/vec` 依赖、零静态代码图谱。[单库 v31 DDL](../../core/domain/unified_schema.sql) · [单库打开守卫](../../core/domain/unified_store.go) · [共享事务句柄](../../core/engine/tx_handles.go)
- [x] **三层会话检索与 Rejecter-Gate 零图谱提炼**：落地 L1 首轮 Hook 严格 FTS5 探针（7 列加权 BM25 + 强项目锚点门控 + 0-token 普通编码静默）、L2 MCP `recall` 多同义词加权 RRF + 预留 `raw_qa` 兜底（含 `superseded_memory_exists` 防毒化与突发令牌桶）、L3 `read_archive` 项目隔离深读；离线提炼升级为单趟零图谱（Rejecter-Gate 过滤 `code_derivable`/`not_durable` → `reviewed_empty` + 口语 `search_terms` 写入 `synonym_tokens` + 轨迹增强 `qa` 块 + 全证据三路裁决 `keep`/`drop_duplicate`/`supersede`）。
- [x] 原生新库默认 `~/.memlane/library-native/memlane.sqlite3`，开发与桌面按运行配置共用同一库。历史 `~/.memlane/library`、`.local/daily/official-store`、带 Cognee 标记的历史库及 `<v30` 旧库只读保护，启动拒绝打开。[迁移与回滚](../engineering/database-location-todo.md)

### 本期检索精简待办（2026-12-03）

- [x] 提炼时核验来源原话，按条目 ID 与角色匹配后写入统一 `search_fts`，口语检索词 `search_terms` 专门路由至 `synonym_tokens`，召回展示记忆结论。[来源短语](../../core/engine/native/source_phrases.go)
- [x] 普通 Hook 自动召回最多 5 条有权读取的相关提炼记忆，普通编码轮次 0-token 静默。[普通 Hook 回归](../../core/gateway/recall_1b_2b_test.go)
  - [x] 压缩恢复独立组装近期问答并去重，随后普通召回零命中时留空。[连续回归](../../core/gateway/recall_1b_2b_test.go)
- [x] 移除向量相似度查询与知识图谱检索，由统一 7 列加权 `search_fts`（FTS5）与 L2 多同义词 RRF 融合提供活跃记忆与 `raw_qa` 兜底检索。[原生检索](../../core/engine/native/v30_search.go) · [单库引擎回归](../../core/engine/native/v30_engine_test.go)
- [x] 移除向量生成、回填、持久化、运行配置及 `modernc.org/sqlite/vec` 依赖。[单库 v31 DDL](../../core/domain/unified_schema.sql)
- [x] 退役静态代码图谱与全部知识图谱入口、设置、表及嵌入式图谱前端。[MCP 工具定义](../../core/gateway/mcp/tools.go)
- [x] 退役历史静态代码图谱派生数据与 v30 前迁移路径，保留普通知识与会话。
- [x] 退役 `query_file_reads` 与文件读取派生索引，保留原始 Trace 和 `read_archive`。自动 Trace 入库前检查工具设置（`tool_evidence`）、自动处理权限及信号强度。[单库 v31 DDL](../../core/domain/unified_schema.sql) · [MCP 回归](../../core/gateway/mcp/archive_tools_test.go)
- [x] 受管 `memlane-recall` Skill 指导 Agent 改词多路检索及通过 `read_archive` 核对原话。[Skill](../../core/hooks/assets/skills/memlane-recall/SKILL.md)

### 写入时去重

- [ ] 同一次提炼拆成多个窗口时，后续窗口在原有模型调用中参考前面窗口已经提炼出的相关结论，发现相同事实就跳过。只有旧记忆的正文被截断且可能整条被取代时，才按旧记忆 ID 取回全文和来源，把本轮这类候选合批复核。验收覆盖跨窗口重复，以及旧正文尾部含有仍然有效的限定条件两种情况。[当前分窗与相似记忆输入](../../core/engine/native/extract.go#L622)

### 自动遗忘与遗忘盒子

- [ ] 后台空闲整理的扩展暂缓，待评估模型调用成本。产品规则已定：同一项目和适用范围内，原始证据证明新结论已完整取代旧结论时可自动标记。验收覆盖跨键替代、分支实验和仅部分内容过期三种情况。
- [ ] 用同一条已遗忘记忆贯通验证：普通 Hook 与 MCP 快查排除旧结论，桌面遗忘盒子可读旧正文，归档慢查仍能按权限读到原始依据。[产品设计](product.md#遗忘盒子)

## P1 · 近期缺陷与体验

- [x] **受管 Hook 入口与库路径解耦。** 正式安装使用稳定可执行文件，开发态使用用户状态目录下的稳定入口。命令只携带宿主、事件和必要的 profile。执行时由用户级 `hook-binding.json` 解析 Loopback 网关与当前库内的 Agent 密钥。 [命令生成](../../core/hooks/install_hooks.go) · [稳定可执行文件](../../core/hooks/synced_binary.go) · [绑定回归](../../core/hooks/binding_test.go)
- [x] **让 Hook 诊断只统计 Memlane 的命令。** 安装、卸载、设置页、信任诊断和安装前扫描共用逐条命令分类。回归覆盖混合组、旧版修复提示和卸载后只剩用户命令的场景。[命令分类](../../kit/agents/hook_commands.go) · [设置页回归](../../core/gateway/agents_hook_trust_test.go) · [信任回归](../../kit/agents/hook_trust_test.go) · [安装卸载回归](../../core/hooks/install_test.go)
- [x] **项目记忆页首次进入已修复。** 筛选栏保持固定，首批列表只入场一次，已选正文可先于召回统计显示；热返回后项目已空会撤下旧正文。已在 macOS 浅、深色原生窗口验收。[动效契约](../design/motion-implementation.md) · [入口回归](../../app/project_memory_entry_test.go)

### 待补验收

- [ ] **关闭自动采集后的真实长会话。** 开关修复已通过隔离 HTTP 验收（`39cac4c3`）。在 Codex、TRAE CN 长会话里关闭、重启、重开，按回执核对在途记录，确认关闭期间的问答与工具记录均未被补采。
- [ ] **首装向导实窗。** 向导已完成重设计和浅、深色渲染检查。在 macOS 原生 `1200×820` 窗口逐屏核对浅色、深色与「减少动态效果」。[设计与交互规范](../design/visual-standards-v4-20261120.md#77-首次启动向导2026-11-25-专注式向导重设计)
- **宿主样本。** 在有登录态的 Antigravity 原生提炼会话中核对压缩通知及实际发给模型的工具列表。[桥接复盘](../engineering/defect-postmortems.md#2026-11-30-提炼队列把上下文压缩和命令请求报成同一种失败)
- **Beta 安装与升级**由[安装问题清单](../engineering/beta-install-issues.md#验收边界)跟踪。旧库 I-05 的四轮失败作为历史记录保留，原库与回执继续保护。

---

## P2 · 性能与体积优化

- [x] **会话提炼防饿死调度。** 同会话批次按 FIFO 处理，单次领取按完整轮次限量，同数据集其他会话可在切片之间运行。调度按大小分档，并对等候过久的首片和续片提权。隔离基准使用真实 Go 调度和 SQLite 领取与结项，以每窗 41 秒继承历史案例的模型用时。候选 A/B 各连续运行 3 次，结果一致。同步就绪场景的模型基线 → 候选为 `S_wait` 343 → 0 秒、`L_max_hold` 328 → 82 秒、`both_done` 384 → 369 秒。中途到达场景为 825 → 72 秒、820 → 82 秒、876 → 861 秒。这些数字是调度模拟口径，实际模型和磁盘耗时另计。[调度实现](../../core/gateway/inbox_worker.go) · [调度规则](../architecture/memory-extraction-pipeline.md)
- ~~评估 Agent 快速模型提炼的实际收益，包括整批耗时、短会话等待、失败重试和关键经验召回。~~ 暂缓，现阶段这项评估作用有限。[模型选择与启用契约](../architecture/agent-effective-model-contract-20261118.md)

- [ ] **复测原生冷启动与大项目首屏。** 启动时阻塞显示和首屏前预热已调整。复测从启动到可见首帧、从选择大项目到首批内容可读的时间，按当前耗时决定后续优化。[首屏测量口径](../research/native-first-screen-performance-20261122.md) · [启动调度回归](../../app/cold_start_scheduling_test.go)
- [ ] **定时架构巡检。** 现有守卫包括 [diff_guard.go](../../tools/devtool/diff_guard.go)（DG002–DG007）、[lint.go](../../tools/devtool/lint.go) 与 [arch_guard_test.go](../../tools/devtool/arch_guard_test.go)。后续按需设计定时巡检。

---

## P3 · `v1.0` 正式版增量

由早期公测发版规划沉淀的正式版必做增量：

- [ ] **Apple Developer ID 签名与公证装订**。在浏览器下载的正式包上验证 Gatekeeper 首次打开体验。[安装验收边界](../engineering/beta-install-issues.md#验收边界)
- [ ] **自维护只读国内静态下载源**。为纯 Go 单二进制正式版发行包和更新清单提供国内只读静态下载源，保留发行包原始字节和固定 SHA256。
- [ ] **用户确认后在应用内安装更新**。现有设置已支持手动检查和跳到下载页。正式版尚需在确认安装后协调签名校验、停服与运行包替换。[更新机制调研](../research/macos-updater-20261119.md)
- [ ] **图形化卸载与依赖资源清理**：在CLI 安全卸载能力（`cmd/memlane setup uninstall`）基础上补齐 GUI 卸载入口——执行前展示独占/共享/用户原有资源清单与预计释放空间，允许保留记忆库与配置，按所有权备份清理宿主接入项并严禁删除运行中或其他应用仍引用的资源（防复发规则见 [运行包误清理复盘](../engineering/runtime-package-cleanup-incident-20261111.md)）。
- [ ] **逐步开放其余编码宿主**：按真机闭环验收进度恢复开放 Claude Code、Cursor 与 OpenCode。

---

## P4 · 中远期方向

### 本机容器化、远程原生引擎与跨主机记忆管理

- **来源**：2026-11-07、2026-11-17 提出，2026-11-25 完成架构调研。
- [ ] 评估纯 Go 原生引擎的本机容器化与远程部署，以及桌面端管理其他主机记忆的能力。
- **边界**：坚持单人定位、不做多租户；远程管理不自动包含主机间数据同步、合并或本地/远程库自动合并；当前不提前引入多主机数据模型或远程端口。

### 大量 Agent 统一驱动适配与多客户端能力识别

- **来源**：2026-11-12（多客户端形态识别）、2026-11-18（大量 Agent 统一驱动）。
- [ ] 核对各家官方 SDK / RPC / ACP / 结构化 CLI 接口，建立覆盖 Agent 家族、CLI 与桌面形态、执行位置、实际配置目录及逐项能力证据的连接能力账本（参考 [多 Agent 驱动协议](../research/agent-driving-protocols-20261118.md) 与 [架构边界契约](../architecture/boundaries.md)）。任务驱动、官方采集/召回与画像导出分别验证，不由品牌外观推定覆盖。

### 基础配置集中记录（2026-11-11）

- [ ] 将 Agent 可执行文件路径、配置目录及相关环境变量解析结果集中记录至 Memlane 自有用户级配置文件（如 Application Support 下的 `config.json`），便于查看与排查；严格与采集授权、运行回执及原文数据分离，不写入仓库或真实聊天记录。

### ChatGPT 普通对话采集（2026-11-12）

- [ ] 先做入口可行性验证，再评估接入 ChatGPT 普通聊天的原文采集（与本机已通过真实 hook 适配的 Codex Desktop 编程任务分开）。复用原文队列、去重、离线重试与提炼链路，明确同名项目不自动等同本机仓库。
- **初步讨论估算（非排期）**：手动导入 1–2 人日；网页自动记录 4–7 人日；桌面 App 可行性验证 0.5–1 人日后暂估另需 5–10 人日。

### 词云与 Top-K 记忆（2026-11-08）

- [ ] 增加记忆词云（关键词与主题分布）与 Top-K 记忆展示；实施前再定权重规则、排序依据、时间窗口与范围，不预设检索命中等同实际采用。

### 桌面搜索接入用户 Agent（2026-12-08）

- **背景与时机**：当前桌面 `⌘K` 全局搜索仅走 `POST /api/search` + 本地 `search_fts`（7 列加权 FTS5），缺乏 MCP 侧由调用方提供的查询侧语义扩词能力，且界面将非整串命中的分词/正文结果统称为「语义相关」易造成误解。待后续涉及文档检索/处理能力演进时统一排期落地。
- [ ] 评估并落地桌面 `⌘K` 接入用户当前活跃 Agent（复用 `completion.Executor` 与 `recall` 多路扩词融合）的增量语义检索，保持毫秒级本地 FTS5 首屏不阻塞、离线与无模型自动降级：
  - 优先考虑**两阶段渐进扩词**（首屏先出 FTS5，后台异步由用户 Agent 生成 2–4 个同义词/双语/符号查询并经 `Publication` 流式补齐结果）；
  - 较重的 **Top-K 语义重排/去噪** 或 **多跳 Agentic 深度查找**（挂只读 `recall` + `read_archive`）仅作显式触发，不替代瞬时检索，亦不将全库原始记录直接灌入模型上下文；
  - 同步理顺搜索结果命中标签，区分「关键词命中」「分词/正文命中」与「Agent 语义扩展」。[搜索控制流](../../app/search_controller.go) · [搜索面板](../../app/search_palette.go) · [网关搜索](../../core/gateway/search_reading_graph.go) · [多路扩词融合](../../core/gateway/recall/recall.go) · [模型桥接执行器](../../core/gateway/completion/executor.go)

### 项目文档与路由写作反哺（2026-12-15）

- **背景与暂缓边界**：仓库内的项目文档（`AGENTS.md`、`docs/**/*.md`、`SKILL.md`）由宿主按入口路由描述与文件读取工具按需打开，与 Memlane 会话记忆的 FTS5 词法召回属于两条不同物理链路。如何基于真实会话证据回答「怎么改写文档或入口路由能让 Agent 召回率与采纳率更高」，交互形态与判定口径尚未定型，待召回采纳可见性与会话文件读取路径记录落地、积累真实分布后再行设计。
- [ ] 探索基于真实会话时序（如首轮主动前置读取 vs 报错或追问后滞后补读、先读后错、同模块长期零读）反哺 `AGENTS.md` 路由表、`SKILL.md` 触发描述与文档精简的轻量反馈方式；不预设静态 Markdown 打分器，也不在后台隐式调用模型点评用户文档。[锚点采纳反馈](../../core/gateway/anchor_adoption.go) · [网关采集准入](../../core/gateway/hooks.go) · [历史会话导入](../../core/gateway/history_imports.go)
