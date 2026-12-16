# 本地开发与运维说明

面向 Memlane 源码开发与本地日常运维，系统三组件与链路术语统一以 [CONTEXT.md](../../CONTEXT.md) 为准：**记忆引擎（原生 Go 引擎）**、**接入网关**、**Agent 模型代理（`agent_bridge`）**，业务动作区分**自动采集（Capture）**与**记忆提炼（Memory）**。

## 启动与运维

Phase B Post-B1 后，日常开发运维统一由 Go 单二进制入口 `cmd/memlane dev` 承接，默认读取 `.local/daily/runtime.json`（亦可用 `MEMLANE_DEV_RUNTIME_CONFIG` 或 `--config` 指定绝对路径）：

```sh
# 启动后台网关/引擎与桌面窗口
sh scripts/go.sh run ./cmd/memlane dev start --config /绝对路径/runtime.json

# 仅启动后台服务（不拉起桌面窗口）
sh scripts/go.sh run ./cmd/memlane dev start --no-ui --config /绝对路径/runtime.json

# 状态 / 重开窗口 / 停止 / 异常恢复（均支持 --json 输出）
sh scripts/go.sh run ./cmd/memlane dev {status|open|stop|recover} --config /绝对路径/runtime.json

# 零 Skill Setup CLI（诊断 / 启动 / 连接 / 提炼 / 核验 / 修复）
sh scripts/go.sh run ./cmd/memlane setup doctor --json
```

| 动作 | 行为与边界 |
| --- | --- |
| `dev start` | 校验 `store_root` 与 loopback 网关地址，通过 `Setsid` 启动独立 `memlane daemon` 进程组。后台打开治理库，监听网关，随后在进程内初始化原生引擎与模型路径。轮询 `/api/health` 后启动窗口（`--no-ui` 跳过）。残留 owner 回执需先经 `dev recover` 核对。 |
| `dev status` | 只读检查 `.service-owner` 锁与网关 `/api/health`，输出 `ready` / `unavailable` / `stale` / `stopped`（或 `--json` 详情），不触碰运行中进程或锁文件。 |
| `dev open` | 拉起独立 `memlane app` 桌面窗口连接现有后台，不启动第二套服务；关闭桌面窗口不会停止后台服务。 |
| `dev stop` | 核对 `.service-owner` 记录、PID、启动时间与配置路径，按统一超时预算停止所属进程组及子进程并释放日常库锁。 |
| `dev recover` | 异常退出后安全核验原进程组已消失、目标端口空闲后归档遗留 owner 记录；不终止未知进程，PID 复用或未知监听一律拒绝。 |
| `setup` | 内置 CLI 提供 `doctor`、`start`、`connect`、`generation`、`verify`、`repair`、`stop`。宿主修改先预览再确认，模型验证通过后启用。 |

### 开发态运维约束

- **单一日常库与重启边界**：日常运行、桌面与真机验证使用同一配置库。新库默认 `~/.memlane/library-native/memlane.sqlite3`（Unified Schema v31 统一单库，打开 v30 库时自动原子无损升级至 v31）。v30 前迁移代码已退役；旧 `~/.memlane/library`、`.local/daily/official-store`、带 Cognee 标记的历史库及 `<v30` 旧库只读保护，原生启动拒绝打开。修改服务源码、模型或配置时先用原配置 `dev stop`，再修改并 `dev start`。电脑重启后手动启动，开发态不注册 helper。
- **磁盘门禁与仓库钩子**：受管开发任务经 `sh scripts/devtool.sh task -- <cmd>` 执行，至少保留 `50 GiB` 可用磁盘空间（运行中低于 `55 GiB` 自动停止；独立 `.app` 安装态监控阈值为最低 `2 GiB` / 告警线 `5 GiB`）。首次提交前执行 `sh scripts/install-hooks.sh` 启用局部 `.githooks` 与仓库级提交身份守卫（不改全局 `~/.gitconfig`）。除非用户明确要求，开发阶段不执行 DMG 打包、签名、公证、更新或 helper 安装。
- **检索调试。** L1 Hook 严格快查、L2 MCP `recall` 多同义词召回与 L3 `read_archive` 归档深读共用网关权限。通过 MCP `read_archive` 核对出处并查看授权会话中保存的工具轨迹。 [MCP 工具](mcp.md)
- **开发态数据库操作日志与慢查询常态巡检（`sql.log` + `dev sql-report`）。** 开发环境启动的 `daemon`（经 `memlane dev start`、暂存 `dev/Memlane.app`、`go run` 或 `.local/daily/` 配置）默认开启 SQLite 驱动层耗时与操作日志，独立写入 `<store_root>/logs/sql.log`（`0600` 权限，共享 `20 MiB` 活 inode 自动截尾轮转，报错 SQL 同步在 `daemon.log` 留脱敏摘要）。日志仅记录连接池（`writer`/`reader`）、事务耗时拆分（`gate_wait_ms`/`begin_ms`/`exec_ms`/`end_ms`/`hold_ms`/`stmts`）、影响或返回行数、参数个数与业务调用点，不输出绑定参数值；默认 `folded` 模式通过 `event=sql_def` 字典按 `qid` 去重长 SQL 文本（轮转截尾后自动重发定义）、按分钟折叠快速后台定时轮询（`inbox_next_work`、`gateway_health`、`gateway_monitor`）并合并同事务内快速 `prep=true` 批处理循环（`event=sql_batch_tx`），而一旦触发慢查询（`slow=true`）或报错则立即展开完整内联 SQL。可通过 `MEMLANE_SQL_LOG=all` 开启 100% 原始流、`MEMLANE_SQL_LOG=off` 关闭、`MEMLANE_SQL_SLOW_MS=<毫秒>`（默认 `50`）调整慢阈值。日常使用 `sh scripts/go.sh run ./cmd/memlane dev sql-report [--check]` 巡检当前会话的单次最慢、累计耗时占比与长事务（`dev status --json` 同步透出 `sql_log` 慢查询计数），同时由 `core/domain/sql_perf_gate_test.go` 在 `check --changed` / `check --full` 中机械校验高频队列查询零全表扫描与万行级耗时预算。 [SQL 日志连接器](../../core/domain/internal/privatesqlite/sql_log.go) · [守护挂载](../../cmd/memlane/sql_log.go) · [慢查询报告](../../cmd/memlane/sql_report.go) · [执行计划与规模预算守卫](../../core/domain/sql_perf_gate_test.go)
- **调度默认值。** `InboxWorkers=4`（保留 1 个快采集槽），`CompletionMaxConcurrency=4`，`SessionExtractIdle=30m`（同会话自动问答与工具轨迹到来时滑动续期），`SessionExtractFallback=2h`（自批次首条延迟问答起最长等待），`SessionExtractBatchSize=12`（仅计自动 `capture_qa` 轮次，不计 `capture_trace`），`DatasetExtractCooldown=0`；启动时自动收口超限的历史延迟队列。默认量子为 16 轮、48 条、48 KiB，首片和续片老化阈值分别为 15 分钟、5 分钟。 [守护默认值](../../cmd/memlane/daemon.go) · [切片与调度](../../core/domain/unified_extraction.go)

## 统一门禁与静态检查

[独立工程工具](../../tools/devtool/) 仅依赖 Go 标准库，由 [bootstrap.sh](../../scripts/bootstrap.sh) 和 [devtool.sh](../../scripts/devtool.sh) 提供薄 POSIX sh 入口。

```sh
sh scripts/bootstrap.sh
sh scripts/devtool.sh check --changed
sh scripts/devtool.sh lint
sh scripts/devtool.sh diff-guard
sh scripts/go.sh test ./...
sh scripts/go.sh vet ./...
sh scripts/go.sh test ./tools/devtool/...
```

- [check.go](../../tools/devtool/check.go) 支持 `--changed`、`--staged`、`--pre-push`、`--full`、`--release`。审改使用 `--changed`，冻结后由单一节点执行 `--full`，候选发版使用 `--release`。全量检查含静态门禁、Go vet/test（自动包含工程工具单测）和 pi 扩展检查，发版另跑 `TestReleaseContractSmoke`。
- [lint.go](../../tools/devtool/lint.go) 执行 `ML008–ML012`（动效、性能与首页冷启动）和 `ML018`（正式文档隔离）。[lint_gate_test.go](../../tools/devtool/lint_gate_test.go) 直接调用 `lintRepo` 随 `go test ./...` 执行。
- [diff_guard.go](../../tools/devtool/diff_guard.go) 执行 `DG002–DG004`、`DG006–DG008`。`DG006` 使用 Go AST 检查分层与工具隔离并禁用旧引擎导入，`DG007` 保护契约测试与 golden 样本。
- [arch_guard_test.go](../../tools/devtool/arch_guard_test.go) 运行 `TestArchitectureImportBoundaries`（含工程工具标准库约束与产品隔离）和 `TestGoSQLiteWALJournalSizeLimit`。
- [go.sh](../../scripts/go.sh) 通过 `go-exec` 应用磁盘守卫。任意受管任务使用 `sh scripts/devtool.sh task -- <cmd>`，磁盘清理使用 `sh scripts/devtool.sh disk-space`。

完整任务分级、双审收敛与发版验收门禁见 [工程规范](../engineering/workflow.md)。

## `runtime.json` 与凭据隔离

字段以 [runtime.go](../../cmd/memlane/runtime.go) 为准。真实运行配置、凭据与日常库均在 Git 跟踪之外（凭据文件 `0600`、私有目录 `0700`）。凭据禁止写入模板、命令行参数、日志或文档。

| 关键字段 | 配置含义 |
| --- | --- |
| `store_root` | 持久绝对路径，持有 `.service-owner` 锁与统一单库 `memlane.sqlite3`（Unified Schema v31），新库默认 `~/.memlane/library-native`。严禁将日常库指向临时目录。 |
| `engine` | 省略或为空时使用 `native`，显式配置 `cognee` 返回退役错误。 |
| `gateway_url` / `project_control.url` | Go 接入网关唯一 loopback origin（默认 `http://127.0.0.1:18790`），承接单一控制面 `/api/*` 及外部契约 `/ingest`、`/recall`、`/session-end`、`/mcp` 与 `/v1/chat/completions`。 |
| `management_token_file` / `completion_token_file` | 分别用于网关管理面与 Agent 模型代理，使用独立的 `0600` 凭据文件。 |
| `agent_key_files` | 各接入宿主（`codex`、`antigravity`、`pi`、`traex`、`trae_cn` 等）独立主体令牌文件（`0600`），仅用于 `memlane hook` / `pi` / `/mcp` 鉴权，不共享管理面令牌。 |

## 多 Agent 与模型调试

### 1. Agent 模型代理与直连 Provider / Ollama

- **Agent 模型代理（`agent_bridge` / 2A）**：由 Go `core/gateway/completion` + `kit/agents/bridge`（`BridgeDriver` 注册表与 `FaultClass` 故障分类）原生承接，支持 `codex`、`antigravity`（Gemini App `agy`，额外检查 `Gemini.app/Contents/Helpers/agy`）、`pi`（需指定已有 `bridge_provider` 为 `deepseek` 或 `ollama`，不复制密钥到 Provider）与 `traex`（TRAE CLI）。执行时仅从目标登录目录提取必要认证状态到单次隔离临时目录，不加载日常插件、skills/hooks、历史或项目工具；依赖漂移须重新验证（详见 [有效模型契约](agent-effective-model-contract-20261118.md)）。
- **直连 LLM Provider**：原生引擎通过 [HTTPCompleter](../../core/engine/native/completer.go)（与 [CompletionProvider](../../core/engine/native/completion_provider.go)）使用 OpenAI 兼容协议。显式配置 endpoint、模型及所需凭据，拒绝 HTTP 重定向，凭据不回填界面。
- **本机 Ollama**：填 loopback 根地址（如 `http://127.0.0.1:11434`）与实际模型 ID，无需 API Key。验证核对原生结构化输出，实际补全走 `/v1/chat/completions`。模型和服务由用户准备。
- **保存 / 验证 / 激活分离**：保存草稿与同步可取消验证（`POST /api/generation/validate`，消耗对应额度）均不改变运行期唯一 `active`；激活通过同步原子 `POST /api/generation/activate`（[原生模型控制](../../core/engine/native/model.go)）生效。

### 2. 宿主连接调试说明（方案 C）

- **5 个主线支持宿主**：Codex、Antigravity（Gemini App）、pi、TraeX（TRAE CLI）、TRAE CN（IDE）；方案 C 接入原则与受管配置边界见 [架构边界契约 §3](boundaries.md#3-宿主接入与受管配置边界)。
- **Hook 调试**：核心宿主统一调用 `memlane hook <host> <event> --gateway-url ... --key-file ...`（支持 `--verbose` 输出脱敏诊断）；`pi` 扩展位于 `core/hooks/assets/pi/`，可通过 `node scripts/test_pi_extension.mjs` 验证加载与事件转发；长尾 MCP 宿主直连网关 `/mcp` 端点。
- **受管配置编辑与两步接入**：宿主配置变更统一走 `GET /api/connections/{id}/preview` 与 `POST /api/connections/{id}/apply`，经 `kit/agents`（支持 JSON/JSONC/TOML 注释保留与原子写入）仅修改带 Memlane 受管标识的条目，不静默修改第三方插件。

## 纯 Go 首启与发版验证

安装后的 App 与 CLI 复用同一启动路径，通过 `core/domain.ValidateStorePath` 只读校验库路径与版本（历史旧库与带 Cognee 标记的目录只读保护，拒绝打开）。通过两步首装向导（`app/settings/onboarding.go`）或 `start --json` 创建或打开原生统一单库 `memlane.sqlite3`（Unified Schema v31，打开 v30 库自动原子无损升级），以 `doctor --json` 和 `/api/health` 核对网关与引擎状态。

发版入口为 `sh scripts/devtool.sh build-release`（正式发版加 `--require-update-signing`），官网物料入口为 `sh scripts/devtool.sh prepare-release-site`。[发版构建](../../tools/devtool/build_release.go)校验 `LICENSE`、`NOTICE`、`THIRD_PARTY_LICENSES.md`、Info.plist 与 codesign，运行随包 CLI 的 `verify_packaged_cli_doctor`（`doctor --json`）及 Level 0 `TestReleaseContractSmoke`，复核 DMG 与严格两字段仅含 arm64 DMG 的 `SHA256SUMS.txt`；启用应用内更新签名时（优先读 `MYGO_UPDATER_PRIVATE_KEY`，回退读 `.local/update-keys/mygo-update.key`，私钥严禁入库或输出），额外以 `crypto/ed25519` 校验 `update-darwin-arm64.json`、`.tar.gz` 与可选 `.delta`，清理冗余 `install.sh` 与改名前 `<outDir>/SHA256SUMS`，并在 JSON receipt 中输出 `release_upload_assets`。上传 GitHub Release 须严格遵循 **Draft → 按 `release_upload_assets` 上传全部资产（最后上传 `update-darwin-arm64.json`）→ Publish** 顺序，避免客户端拉取新版本 manifest 时出现 404 竞争。发行包为纯 Go 单二进制，不含历史 Cognee 运行时、图谱 Web 资源及首装归档。官网物料实现见 [prepare_release_site.go](../../tools/devtool/prepare_release_site.go)。完整发版要求见[首装发版门禁](../engineering/workflow.md#首装发版门禁)。

## v31 单库与记忆生命周期

统一单库 `memlane.sqlite3` 采用 Unified Schema v31（`PRAGMA user_version = 31`；9 张窄业务表 + 1 张统一 `search_fts` FTS5 虚表，打开既有 v30 单库时自动原子无损升级至 v31）。v30 前的在线与离线迁移代码已退役；历史 Cognee 库（`~/.memlane/library`、`.local/daily/official-store` 及带 Cognee 标记的目录）与 `<v30` 旧库保持只读保护，启动时拒绝打开。

v31 网关启动后每五分钟检查一次项目所绑定 Git 工作树的 `HEAD`。项目别名需要解析到同一工作树。锚点的相对文件在提交中修改或删除后，记忆仍可检索，分数乘以 `0.75`。

桌面管理令牌可调用 `GET /api/projects/{id}/forgotten` 获取遗忘盒子分页列表，并通过 `GET /api/projects/{id}/forgotten/{memory_id}` 只读获取单条已遗忘记忆的完整正文、生效日期与替代关系（`superseded_by_id` / `superseded_by_title`，单条正文超过 1 MiB 返回 `413 content_too_large`，非 `superseded` 或跨项目记忆返回 `404 not_found`）。桌面端当前仅开放遗忘盒子的只读查阅入口；后端 `POST /api/projects/{id}/forgotten/{memory_id}/restore` 保持休眠保留（调用时会压平项目内替代链，将冲突中的 `active` 和 `stale` 继任者一并放回遗忘盒子，并在同一次提交内同步召回计数与统一 `search_fts` 索引）。
