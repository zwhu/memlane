# Memlane 通用底座护栏（`kit/`）

本文件为改动 `kit/`（`agents/`、`cjk/`、`llm/`、`daemon/`、`ui/`）时的常驻护栏。

## 1. 零业务污染红线

- `kit/*` 下任何包**严禁** `import` 根模块、`core/*`、`app/*`、`internal/*` 或 `tools/devtool`（`arch_guard_test.go` + `DG006` 强制拦截）。
- 为未来跨 App 复用保留干净切口，但保持克制——**不做过度泛化抽象**，也不提前拆仓。

## 2. 子包专属护栏

- **`kit/agents`（宿主发现、配置编辑与 2A CLI 模型代理 `bridge/`）**：
  - **仅改受管项**：JSON/JSONC/TOML 配置编辑须保留注释并原子写入，仅修改带 Memlane 受管标识（`_memlane_managed`）的条目，严禁触碰无关插件、MCP、密钥与历史会话。
  - **模型代理隔离（`bridge/`）**：按 `BridgeDriver` 注册表（`drivers.go`）与统一故障分类 `FaultClass`（`fault.go`）执行隔离调用，仅提取目标必要认证状态到单次隔离临时目录，不加载日常插件、hooks/skills、历史或项目工具；遵守参数不补默认值契约（桥接不开放不受支持字段）。
- **`kit/cjk`（macOS 原生中文分词底座）**：
  - 仅依赖 Go 标准库与 `github.com/ebitengine/purego`，经 `sync.Once` 惰性加载 CoreFoundation `CFStringTokenizer`（显式绑定 `"zh-Hans"`，有界通道池化句柄复用、UTF-16 `CFRange` 间隙字符补回与 `CFRelease` 零指针防护，非 `darwin` 提供纯 Go 回退）；严禁掺入业务停用词或检索策略。
- **`kit/llm`（直连 LLM HTTP 传输客户端）**：
  - 仅依赖 Go 标准库，承载 OpenAI-compatible `/chat/completions`、Anthropic `/v1/messages` 与 Ollama 本地端点传输、idle-read 超时、禁重定向凭据绑定、usage 提取与 JSON Schema 校验；严禁混入 Memlane 领域错误码或业务探针文案。
- **`kit/ui`（原生组件、令牌与动效原语）**：
  - 统一承载双外观令牌、字体/字号/间距/圆角常量与通用组件，同步遵守 [app/AGENTS.md](../app/AGENTS.md) 的字重（禁 `.Bold()`）、4px 栅格、`HoverIntent`、`Dialog` 与 `ReduceMotion` 规范。
- **`kit/daemon`（单进程守护与单实例锁）**：
  - 统一承载 `.service-owner` flock 单实例锁、`Setsid` 进程组守护、活 inode 日志截尾与退出策略（`quit_policy.go`）；停止与恢复前核对 owner 记录、PID、启动时间与配置路径，严禁终止未知进程或忽略 PID 复用风险。

## 3. 必跑验证

- `kit/agents` 改动：`sh scripts/go.sh test ./kit/agents/... ./core/...`
- `kit/ui` 改动：按 [app/AGENTS.md](../app/AGENTS.md) 执行浅/深 `@2x` 真实渲染读图验收
- 通用门禁：`sh scripts/devtool.sh check --changed`（并发/锁变更另对受影响包跑 `-race`）
