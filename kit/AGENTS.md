# Memlane 通用底座护栏（`kit/`）

本文件为改动 `kit/`（`agents/`、`aiinstaller/`、`daemon/`、`ui/`）时的常驻护栏。

## 1. 零业务污染红线

- `kit/*` 下任何包**严禁** `import` 根模块、`core/*`、`app/*`、`internal/*` 或 `tools/devtool`（`arch_guard_test.go` + `DG006` 强制拦截）。
- 为未来跨 App 复用保留干净切口，但保持克制——**不做过度泛化抽象**，也不提前拆仓。

## 2. 子包专属护栏

- **`kit/agents`（宿主发现、配置编辑与 CLI 代理 `bridge/`）**：
  - **仅改受管项**：JSON/JSONC/TOML 配置编辑须保留注释并原子写入，仅修改带 Memlane 受管标识的条目，严禁触碰无关插件、MCP、密钥与历史会话。
  - **三级 Cognee 冲突策略**（`conflicts.go`）：不触碰用户独立安装的 Cognee 软件包/Docker/云端账号；仅检测宿主内记忆插件/Hook/MCP——① 旧版 Memlane 派生插件经预览确认后原子迁移；② 用户自装第三方/官方 Cognee 插件默认拦截叠加并提示精确路径，严禁静默删除或覆盖；③ 无关插件零改动零提示。
  - **模型代理隔离**（`bridge/`）：仅提取目标必要认证状态到单次隔离临时目录，不加载日常插件、hooks/skills、历史或项目工具；遵守参数不补默认值契约（桥接不开放不受支持字段）。
- **`kit/ui`（原生组件、令牌与动效原语）**：
  - 统一承载双外观令牌、字体/字号/间距/圆角常量与通用组件，同步遵守 [app/AGENTS.md](../app/AGENTS.md) 的字重（禁 `.Bold()`）、4px 栅格、`HoverIntent`、`Dialog` 与 `ReduceMotion` 规范。
- **`kit/daemon`（单实例锁与进程组守护）**：
  - 维护 `.service-owner` flock 单实例锁、`Setsid` 进程组守护与日志截尾；停止与恢复前核对 owner 记录、PID、启动时间与配置路径，严禁终止未知进程或忽略 PID 复用风险。
- **`kit/aiinstaller`（本地资源与诊断）**：
  - 保持归档完整性校验、私有文件权限（`0600`/`0700`）、系统代理适配与脱敏结构化诊断输出。

## 3. 必跑验证

- `kit/agents` 改动：`sh scripts/go.sh test ./kit/agents/... ./core/...`
- `kit/ui` 改动：按 [app/AGENTS.md](../app/AGENTS.md) 执行浅/深 `@2x` 真实渲染读图验收
- 通用门禁：`sh scripts/devtool.sh check --changed`（并发/锁变更另对受影响包跑 `-race`）
