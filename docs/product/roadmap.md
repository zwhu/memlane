# 后续 Roadmap

这里记录已提出的后续演进方向与待排期事项，不作为当前已发布版本的交付宣称。当前产品基线见 [产品定义](product.md)，视觉与交互规范见 [视觉规范 V4](../design/visual-standards-v4-20261120.md)。

---

## 业务数据库

- [x] 2026-11-30 日常库已从 36 张物理表收敛到 **四张**。库版本为 v23，旧数据、权限与模型回执已对账，真实 Pi 采集、提炼、召回及重启读回通过。[分批记录与读写成本](../engineering/database-consolidation-todo.md)

- [x] **日常库已迁入 `~/.memlane/library`。** 开发与桌面配置共用原库，旧路径仍可读。已验证旧正文、历史问答、项目权限、真实 Pi 新写入、重启读回及跨会话召回。[迁移与回滚](../engineering/database-location-todo.md)

## 原生记忆引擎

- [x] **纯 Go 原生引擎已完成去 Cognee 能力对齐。** 已实现 CodeSearch 与 ToolGraph，Schema v3 提供图向量索引和 `graph_fts`。召回支持多词扩召回和主查询加权 RRF 融合。[代码索引](../../core/engine/native/code_index.go) · [工具图谱](../../core/engine/native/tool_graph.go) · [图向量与全文索引](../../core/engine/native/graph_vec.go) · [搜索](../../core/engine/native/search.go) · [召回融合](../../core/gateway/recall/recall.go)

## P1 · 近期缺陷与体验

- [x] **让 Hook 诊断只统计 Memlane 的命令。** 安装、卸载、设置页、信任诊断和安装前扫描共用逐条命令分类。回归覆盖混合组、旧版修复提示和卸载后只剩用户命令的场景。[命令分类](../../kit/agents/hook_commands.go) · [设置页回归](../../core/gateway/agents_hook_trust_test.go) · [信任回归](../../kit/agents/hook_trust_test.go) · [冲突回归](../../kit/agents/conflicts_test.go) · [安装卸载回归](../../core/hooks/install_test.go)
- [x] **项目记忆页首次进入已修复。** 筛选栏保持固定，首批列表只入场一次，已选正文可先于召回统计显示；热返回后项目已空会撤下旧正文。已在 macOS 浅、深色原生窗口验收。[动效契约](../design/motion-implementation.md) · [入口回归](../../app/project_memory_entry_test.go)

### 待补验收

- [ ] **关闭自动采集后的真实长会话。** 开关修复已通过隔离 HTTP 验收（`39cac4c3`）。在 Codex、TRAE CN 长会话里关闭、重启、重开，按回执核对在途记录，确认关闭期间的问答与工具记录均未被补采。
- [ ] **首装向导实窗。** 向导已完成重设计和浅、深色渲染检查。在 macOS 原生 `1200×820` 窗口逐屏核对浅色、深色与「减少动态效果」。[设计与交互规范](../design/visual-standards-v4-20261120.md#77-首次启动向导2026-11-25-专注式向导重设计)
- **宿主与图谱样本。** 在有登录态的 Antigravity 原生提炼会话中核对压缩通知及实际发给模型的工具列表。图谱仍缺真实空图样本；聚合概念节点没有单篇来源，已按此行为覆盖回归。[桥接复盘](../engineering/defect-postmortems.md#2026-11-30-提炼队列把上下文压缩和命令请求报成同一种失败) · [图谱来源回归](../../app/graph/graph_test.go)
- **Beta 安装与升级**由[安装问题清单](../engineering/beta-install-issues.md#验收边界)跟踪。原旧库升级 I-05 已在第四轮失败后暂停，保留原库与回执，等待用户决定方向。

---

## P2 · 性能与体积优化

- [ ] **评审会话提炼的调度算法（2026-11-30）**。用同一项目的长、短会话对照触发时机、批次大小与领取顺序。以 Pi 两条问答排队 20 分 18 秒、实际执行约 41 秒的案例为基线，分别记录短会话等待时间、长批次占用时间及两批全部完成的时间，再决定调度规则。
- ~~评估 Agent 快速模型提炼的实际收益，包括整批耗时、短会话等待、失败重试和关键经验召回。~~ 暂缓，现阶段这项评估作用有限。[模型选择与启用契约](../architecture/agent-effective-model-contract-20261118.md)
- [ ] **首次安装依赖瘦身**：按 [安装依赖瘦身调研](../research/install-dependency-slimming-20261125.md) 推进零侵入分级瘦身，压缩首次安装下载量与运行库解压体积。
- [ ] **复测原生冷启动与大项目首屏。** 启动时阻塞显示和首屏前预热已调整。复测从启动到可见首帧、从选择大项目到首批内容可读的时间，按当前耗时决定后续优化。[首屏测量口径](../research/native-first-screen-performance-20261122.md) · [启动调度回归](../../app/cold_start_scheduling_test.go)
- [ ] **定时 Loop 架构巡检（2026-11-25）**：见 [架构守护、Python 扩张冻结与定时架构巡检规划](../engineering/architecture-governance-and-py-freeze.md)——`diff_guard.py`（`DG001–DG006`）、`arch_guard_test.go`、`ML023` 与原 `internal/simpledesktop/` 旧回退及 `ML019` 清理已在 Wave 0–4 全部落地，后续按需设计定时 Loop 巡检架构漂移与僵尸 lint 规则。

---

## P3 · `v1.0` 正式版增量

由早期公测发版规划沉淀的正式版必做增量：

- [ ] **Apple Developer ID 签名与公证装订**。在浏览器下载的正式包上验证 Gatekeeper 首次打开体验。[安装验收边界](../engineering/beta-install-issues.md#验收边界)
- [ ] **自维护只读国内静态下载源**。为纯 Go 单二进制正式版发行包和更新清单提供国内只读静态下载源，保留发行包原始字节和固定 SHA256。
- [ ] **用户确认后在应用内安装更新**。现有设置已支持手动检查和跳到下载页。正式版尚需在确认安装后协调签名校验、停服与运行包替换。[更新机制调研](../research/macos-updater-20261119.md)
- [ ] **图形化卸载与依赖资源清理**：在早期 CLI 安全卸载能力（原 `scripts/uninstall.py`）基础上补齐 GUI 卸载入口——执行前展示独占/共享/用户原有资源清单与预计释放空间，允许保留记忆库与配置，按所有权备份清理宿主接入项并严禁删除运行中或其他应用仍引用的资源（防复发规则见 [运行包误清理复盘](../engineering/runtime-package-cleanup-incident-20261111.md)）。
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
