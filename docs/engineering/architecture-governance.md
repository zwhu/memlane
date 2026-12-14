# 架构守护与定时架构巡检规划

- **状态**：全仓纯 Go 架构守护已生效。门禁入口见[开发说明](../architecture/development.md#统一门禁与静态检查)。
- **适用范围**：Memlane 全仓日常开发、Swarm 多 Agent 协同、代码审查与长期架构治理

---

## 1. 背景：为什么要立这套机制

在高频使用多 Agent（Swarm 主控协调 + 并行编码）推进迭代后，工程上暴露出三类长期会让代码库腐化的问题：

1. **为了“能跑通”堆出大量防御代码、临时补丁与架构漂移**：执行型 Agent 天然优先让当前任务和测试变绿，遇到接口不对齐、边界异常或审核挑刺时，倾向于原地吞错、加 `fallback`/`legacy` 分支或写临时特判，而不是回上游修契约；靠口头规范无法根治，必须下沉到自动化门禁。
2. **运行时边界收口**：Wave 0–4 与后续重构将业务控制面、接入网关、SQLite、模型代理、开发启停与内嵌原生记忆引擎（`core/engine/native`）统一收口到 `cmd/memlane` 单二进制；工程与发版由仅依赖 Go 标准库的独立工具 [`tools/devtool/`](../../tools/devtool/) 与薄 POSIX sh 包装器驱动。
3. **过渡期兼容回退与迁移 lint 规则容易沦为“僵尸”**：早期 `ML019` 及桌面端旧全量拉表回退曾滞留仓内，Wave 0–4 已同步清零；未来演进仍需配套机制定期清理过期白名单与过渡规则。

---

## 2. 已落地的机械硬门禁（不靠 Prompt 靠机器）

### 2.1 增量 diff 防过度防御与分层护栏（`tools/devtool/diff_guard.go`）

[tools/devtool/diff_guard.go](../../tools/devtool/diff_guard.go)（单测 [tools/devtool/diff_guard_test.go](../../tools/devtool/diff_guard_test.go)）已接入 [tools/devtool/check.go](../../tools/devtool/check.go)（`--changed` / `--staged` / `--full`）与 [.githooks/pre-commit](../../.githooks/pre-commit)：

| 规则 | 拦截/审计内容 | 执行方式 |
| --- | --- | --- |
| **`DG002`** | Go A 类生产代码新增空的 `if err != nil {}` 静默吞错 | 硬阻断（支持 `// memlane:allow-guard(理由)`） |
| **`DG003`** | A 类生产代码新增注释包含 `TODO` / `FIXME` / `HACK` / `WORKAROUND` / `临时补丁` 等临时标记，或空白豁免理由 | 硬阻断 |
| **`DG004`** | 修改 `--lock` 锁定的骨架/契约文件，或越界改动 `--allow` 白名单外的目录/文件 | 硬阻断（Swarm 切片按需启用，迫使写不下去时停机找主控改设计） |
| **`DG006`** | 使用 Go AST 检查导入边界，禁止导入 `core/engine/cognee`，守卫原生引擎隔离、`kit/*` 零业务、`core/*` 零 UI、引擎禁止反向依赖 `core/domain`，以及工程工具与产品包双向隔离 | 增量硬阻断，全仓由 `arch_guard_test.go` 兜底 |
| **`DG007`** | 保护契约测试与 golden 样本，拦截删除受保护文件、以跳过调用、提前退出或构建标签绕过断言，以及移除契约测试。退役的 `core/engine/cognee/contract_test.go` 删除仅记审计 | 硬阻断，指定退役删除例外仅审计 |
| **`DG008`** | 修改托管宿主资产后须将旧版 SHA-256 登记到对应 Go 校验表，避免老用户升级连接失败 | 硬阻断 |
| **审计清单** | 自动从 diff 拎出 `fallback`/`compat`/`legacy`/`sleep`、豁免声明及新增 `import` | 自动打印到门禁输出，带入双审逐条核查并删掉多余防御 |

### 2.2 全仓架构与静态守卫

- **[arch_guard_test.go](../../tools/devtool/arch_guard_test.go)**（随 `sh scripts/go.sh test ./...` 自动运行）：
  - `TestArchitectureImportBoundaries` 守卫 `kit/*` 零业务、`core/*` 零 UI、`app/*` 子包无环和设置白名单，并核对工程工具仅用标准库、与产品包双向隔离，以及原生引擎隔离、禁导 Cognee 和禁止引擎反向依赖 `core/domain`。
  - `TestGoSQLiteWALJournalSizeLimit` 校验 Tier-A Go 生产代码启用 WAL 时配置 `journal_size_limit` 或经共享 opener。

- **[lint.go](../../tools/devtool/lint.go)** 执行 `ML008–ML012`（动效、性能与首页冷启动）和 `ML018`（正式文档隔离）。由 [lint_gate_test.go](../../tools/devtool/lint_gate_test.go) 直接执行仓级静态门禁，也可用 `sh scripts/go.sh test ./tools/devtool/...` 定向验证工程工具。
- Go SQLite WAL 限额由 `TestGoSQLiteWALJournalSizeLimit` 检查，模型参数契约由 `sh scripts/go.sh test ./core/... ./kit/agents/...` 验证。


## 3. 已完成清理 · 桌面端旧全量拉表回退与 `ML019`（2026-11-26 收口）

Wave 0–4 重构已彻底完成原 `ML019` 清零与桌面端架构收口：

- [x] 旧 `internal/simpledesktop/` 已重构收敛为 `app/` 根包 + 无环子包（`shell`/`settings`）与 `app/api/`，并移除全部 `overviewDocuments` / `overviewSessions` / `loadOverviewLegacy` 旧全量拉表回退。
- [x] `tools/devtool/lint.go` 中原过渡期规则 `ML019`–`ML022` 已清理退场，不再保留僵尸规则与白名单；首页冷启动继续由 `ML012` 守卫走单次聚合 `overviewBootstrap`。

---

## 4. 中长期 TODO · 用定时 Loop 扫描项目架构与僵尸规则（待细化设计）

### 为什么考虑定时 Loop，而不是全塞进提交门禁？

- 提交门禁（`devtool.sh lint` / `devtool.sh diff-guard` / `arch_guard_test.go` / `devtool.sh check`）必须**快、低误报、只卡确定性红线**；如果把复杂的架构审计全塞进每次提交，既拖慢日常迭代，又容易因为模糊判断引发误报疲劳。
- **核心思路**：保留轻量提交门禁负责“实时止血”，另设一个**定时 Loop（周期性项目巡检任务）**，按固定周期对全仓做一次只读深度扫描，输出精简的“架构健康与待清理清单”，由人或专门的清理切片按优先级消化。

### 定时架构巡检需要定型的规则维度（TODO）

以下维度在正式写 Loop 前需要先逐项敲定判定标准与退场口径，避免扫出一堆没用的噪音：

- [ ] **1. 僵尸规则与过期白名单识别**
  - 区分长期红线（原生引擎隔离、历史库只读保护、模型参数保 `0`）与迁移期规则。
  - 检查 `tools/devtool/lint.go` 与 `arch_guard_test.go` 中所有白名单：若登记的文件/函数已不存在，或实际命中数降为 0，自动列出「建议缩减白名单或整条删除的规则」。
- [ ] **2. 僵尸回退与超期豁免清点**
  - 扫描全仓长期滞留的 `legacy` / `compat` / `fallback` 分支（含 `internal/*` 存量兼容包）与 `memlane:allow-guard(...)` 豁免标记，结合 Git 历史定位早已无真实调用方的“防弹衣代码”。
- [ ] **3. 代码体量预算与模块边界趋势巡检**
  - 追踪 `scripts/`（≤2,500）、`app/`、`kit/*`、`core/*`（含原生引擎）、`internal/*` 的文件数、行数与单文件 >500 行趋势。
- [ ] **4. 模块分层与跨层依赖健康度**
  - 定期检查 Go 模块依赖图：是否出现新功能绕开 `MemoryEngine` / `core/domain`、重复造轮子、或桌面端/网关/存储之间出现反向依赖与双份真相。
- [ ] **5. 巡检输出契约与防噪音机制**
  - 明确 Loop 的执行边界：**纯只读扫描 + 结构化短报告（Top N 高价值可删/可改项）**，严禁无人值守静默大改代码。
  - 约定“已确认有意保留项”的静默机制，避免同一条已知取舍每周反复告警。
