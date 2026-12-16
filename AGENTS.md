# Memlane 开发指南

Memlane 是面向程序员的 macOS 记忆客户端，采用 **纯 Go 单二进制**（MyGo 原生桌面端、本地接入网关与守护、内嵌原生记忆引擎）。

唯一术语表见 [CONTEXT.md](CONTEXT.md)，架构全景见 [overview.md](docs/architecture/overview.md)，硬边界契约见 [boundaries.md](docs/architecture/boundaries.md)。

## 1. 硬红线（不可违背）

- **单向分层与工具隔离**：`kit/*` 零业务、`core/*` 无 UI、`core/engine` 与 `core/domain` 解耦、`tools/devtool/` 仅用 Go 标准库并与产品代码双向隔离（`arch_guard_test.go` + `DG006` 机械拦截）。
- **单一日常库与历史库保护**：日常运行、UI 与真机验收共用运行配置中的同一原生单库（默认 `~/.memlane/library-native/memlane.sqlite3`，Unified Schema v31，9 张窄业务表 + 1 张统一 `search_fts` FTS5，0 视图 / 0 触发器；打开 v30 库时自动原子无损升级至 v31）。旧 `~/.memlane/library`、`.local/daily/official-store`、带 Cognee 标记的历史库及 `<v30` 旧库只读保护，原生启动拒绝打开（v30 前在线/离线迁移代码已退役）。
- **磁盘门禁与 `build/` 保护**：受管任务经 `sh scripts/devtool.sh task -- <cmd>` 至少保留 `50 GiB`（运行中低于 `55 GiB` 自动停止；独立 `.app` 阈值 `2 GiB` / 告警 `5 GiB`）。**禁止清空 `build/`**（`disk-space` 依赖 `build/disk-cleanup/`；清理旧运行包前须核对运行中 daemon/helper 依赖，未知则保留，见 [11-11 事故](docs/engineering/runtime-package-cleanup-incident-20261111.md)）。
- **隐私、发版与提交身份**：运行配置、凭据与真实库留在 `.local/`，严禁提交；除非用户明确要求，不构建 DMG 或执行签名、公证、更新与 helper 安装。提交身份固定为 `zwhu <331946763@qq.com>`（仅写仓库配置，不改全局 `~/.gitconfig`），新工作区首次提交前执行 `sh scripts/install-hooks.sh`。
- **过程产物与正式文档隔离**：临时草稿、截图、录屏与验收日志一律放 `docs/process/`（本地忽略），临时 `.app`/二进制走 `$TMPDIR` 并退出清理；正式 `docs/` 严禁引用 `docs/process/`（`ML018` 拦截）。正式文档坚持「无 `docs/archive/`、唯一事实源、淘汰即 `git rm`、变更必同步」。

## 2. 仓库地图与模块护栏

改动对应模块前，优先阅读其就近 `AGENTS.md`：

| 目录 | 语言 | 职责 | 模块护栏 |
| --- | --- | --- | --- |
| `app/` | Go | MyGo 原生桌面端（根包承载主窗口、托盘、总览/阅读/全局搜索页面，项目页五标签「记忆｜原始记录｜遗忘盒子｜文档读取｜管理」+ 无环子包 `shell/`、`settings/`（含两步首装向导 `settings/onboarding.go`）与传输包 `api/`，不落盘正文副本） | [app/AGENTS.md](app/AGENTS.md) |
| `core/` | Go | 业务核心：`domain/`（统一 `ValidateStorePath`）、`gateway/`（单一 `/api/*` 控制面，含 `eventbus/`、`tracepolicy/`、`recall/`、`mcp/`、`completion/`、`agentauth/`）、`engine/`（含 `native`）、`hooks/`（含 `assets/pi/` 与 `assets/skills/`）、`profiles/`（含 `prompts/`） | [core/AGENTS.md](core/AGENTS.md) |
| `kit/` | Go | 零业务通用底座：`agents/`（含 `bridge/`）、`cjk/`（macOS 原生中文分词）、`llm/`（直连 LLM HTTP 客户端）、`daemon/`（单进程守护）、`ui/` | [kit/AGENTS.md](kit/AGENTS.md) |
| `internal/` | Go | 运行编排：`bootstrap/`、`setupcli/`、`controlplane/`、`runtimeassets/`、`updates/` | — |
| `cmd/memlane/` | Go | 单一多模式二进制入口：`app` / `daemon` / `hook` / `mcp` / `setup` / `dev` | — |
| `assets/` | 静态 / Go | 品牌图标（`branding/`，就近 `//go:embed`） | — |
| `tools/devtool/` | Go（仅标准库） | 门禁、磁盘守卫、发版、官网物料准备与全仓架构/Lint 守卫测试（`arch_guard_test.go`、`lint_gate_test.go`） | — |
| `scripts/` | POSIX sh | 薄入口包装器：`bootstrap.sh`、`devtool.sh`、`go.sh`、`install-hooks.sh` | — |
| `web/` | 静态 | `website/` 静态官网 | — |

## 3. 高频命令

| 用途 | 命令 |
| --- | --- |
| 初始化 Go 工具链 | `sh scripts/bootstrap.sh` |
| 启动日常服务与 UI（默认 `.local/daily/runtime.json`） | `sh scripts/go.sh run ./cmd/memlane dev start --config /绝对路径/runtime.json` |
| 后台控制（仅后台 / 状态 / 开窗 / 停止 / 恢复） | `sh scripts/go.sh run ./cmd/memlane dev {start --no-ui \| status \| open \| stop \| recover} --config /绝对路径/runtime.json` |
| 本机 SQL 耗时报告与慢查询巡检门禁 | `sh scripts/go.sh run ./cmd/memlane dev sql-report [--check] [--all-sessions] --config /绝对路径/runtime.json` |
| 改动感知门禁（开发与审改） | `sh scripts/devtool.sh check --changed`（另支持 `--staged` / `--pre-push`） |
| 全量 / 发版门禁（冻结后单一节点） | `sh scripts/devtool.sh check --full` / `sh scripts/devtool.sh check --release` |
| 静态门禁（`ML*`）与增量架构门禁（`DG*`） | `sh scripts/devtool.sh lint`、`sh scripts/devtool.sh diff-guard` |
| Go 测试、静态检查与工程工具单测 | `sh scripts/go.sh test ./...`、`sh scripts/go.sh vet ./...`、`sh scripts/go.sh test ./tools/devtool/...` |
| 模型路径回归（改模型参数/探针/切换/代理必跑） | `sh scripts/go.sh test ./core/... ./kit/agents/...` |
| 磁盘守卫与空间清理 | `sh scripts/devtool.sh task -- <cmd>`、`sh scripts/devtool.sh disk-space` |
| 发版构建与官网物料（仅用户明确要求时） | `sh scripts/devtool.sh build-release`、`sh scripts/devtool.sh prepare-release-site` |

## 4. 研发节奏与协作原则

- **任务分级与编排**：按 [workflow.md](docs/engineering/workflow.md) 的 T0–T3 选最小层级，常规编排严格 `≤2` 层（反嵌套）。开发与审改跑 `check --changed`，冻结后由单一节点跑 `check --full`，避免多方重复全量测试。
- **双审与工程 Skill**：在 `agy` 发起 T2/T3 双审或 Swarm 审波前必读 [dual-code-review](.agent/skills/dual-code-review/SKILL.md)（审稿人禁跑全量测试，遵守 2+1 收敛）。跨模块规划与连续验收优先使用 [plan-change-impact](.agents/skills/plan-change-impact/SKILL.md) 与 [verify-continuous-scenarios](.agents/skills/verify-continuous-scenarios/SKILL.md)。
- **四次失败停止**：同一具体缺陷累计第 4 次验收未通过即停止尝试，保留证据汇报（与双审 2+1、环境前置失败 `exit 31` 正交）。
- **数据库状态粒度**：设计表时状态字段须足以直接查库区分实际运行态，前台可合并展示（细则见 [core/AGENTS.md](core/AGENTS.md) 与 [数据库状态字段准则](docs/architecture/boundaries.md#database-state-rules)）。
- **全局最优决策**：从全局思考当前最优解，不被过时文档束缚；若与旧文档冲突，先提出最优解并标明冲突原因，经用户确认后同步更新文档。
- **论证举证底线**：回应技术观点、直觉或质疑时先给结论再给依据——赞同必举正例、反对必举反例并标边界；可只读核验源码或本地库时，优先用真实数据做控制变量实测对照。
- **诚实沟通与改动保护**：区分已实现与待验证，不将未知调用或进程状态推断为零；保留无关修改；默认中文，动工前用一行说明即将执行的工作，结束时给可独立读懂的简短小结。

## 5. 文档路由

全仓索引见 [docs/README.md](docs/README.md)，按任务主题按需查阅：

- **产品与安装**：[产品定义](docs/product/product.md) · [Roadmap](docs/product/roadmap.md) · [内测安装指南](docs/product/beta-install-guide.md)
- **架构与协议**：[架构总览](docs/architecture/overview.md) · [架构边界契约](docs/architecture/boundaries.md) · [开发说明](docs/architecture/development.md) · [MCP 工具](docs/architecture/mcp.md) · [提炼流水线](docs/architecture/memory-extraction-pipeline.md) · [采集规则](docs/architecture/agent-capture-policy.md) · [历史会话导入](docs/architecture/historical-session-import.md) · [有效模型契约](docs/architecture/agent-effective-model-contract-20261118.md)
- **界面与动效**：[V4 视觉与交互规范](docs/design/visual-standards-v4-20261120.md) · [MyGo 动效契约](docs/design/motion-implementation.md) · [V4 原型](docs/design/visual-v4-prototype/) · [首装向导原型](docs/design/onboarding-prototype/)
- **工程与复盘**：[工程规范](docs/engineering/workflow.md) · [架构治理](docs/engineering/architecture-governance.md) · [缺陷复盘汇总](docs/engineering/defect-postmortems.md)
