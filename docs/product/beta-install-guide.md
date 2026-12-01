# Memlane v0.1.0-beta.3 内测安装与卸载指南

## 1. 运行环境与要求

- **芯片与系统**为 Apple Silicon（`arm64`，M1/M2/M3/M4/M5 系列 Mac）和 **macOS 26 及以上**。本内测版不提供 Intel（`amd64`）包。
- **磁盘空间**方面，首次准备需要约 **4–6 GiB**，用于隔离安装 Python 3.12、记忆引擎运行库（含 Cognee、LanceDB、Ladybug、`fastembed` / `onnxruntime` 等）及本地向量模型 `BAAI/bge-small-zh-v1.5`。

## 2. 安装 Memlane

1. 在项目发布页找到 `v0.1.0-beta.3` 的 `.dmg`。下载后双击，把 **Memlane** 拖入「应用程序」，再从「应用程序」打开 Memlane。[GitHub 发布页](https://github.com/zwhu/memlane/releases)
2. 如果弹出「未打开‘Memlane’」，点 **「完成」**，确认安装包来自项目发布页。
3. 打开 **系统设置 → 隐私与安全性**，向下滚动到 **「安全性」**。找到「已阻止‘Memlane’以保护 Mac」右侧的 **「仍要打开」**，点击它。
4. 在确认框里再次点 **「仍要打开」**，按 macOS 提示用管理员触控 ID 或密码完成验证。Memlane 打开后就可以继续使用。

![macOS 隐私与安全性页面显示 Memlane 被阻止，提示右侧是「仍要打开」按钮](../images/memlane-gatekeeper-open-anyway-20261123.jpg)

## 3. 为什么会出现系统提示

内测版使用 ad-hoc 签名，尚未经过 Apple 公证。macOS 可能在首次打开时拦截。「仍要打开」会为这个 App 单独添加例外。[Apple 操作说明](https://support.apple.com/zh-cn/102445)

确认安装包来自项目发布页后，也可使用以下终端命令。

```sh
xattr -dr com.apple.quarantine /Applications/Memlane.app
```

## 4. 首次启动与下载来源说明

以下步骤对应当前开发版的四步向导。

1. 首次运行引导支持在**「国内镜像源」**（默认，优先走清华 PyPI / 阿里云 npmmirror / 中科大 / ModelScope / GitHub 加速节点）与**「国外官方源」**之间切换，并自动读取 macOS 系统代理配置（`scutil --proxy`）与标准代理环境变量；**无论选用哪个下载源，均强制校验固定 SHA256 摘要，不降低任何安全基线**。
2. 在欢迎页点击**「开始设置」**，选择要从哪些 Agent 采集对话。若选择**「跳过接入，继续准备环境」**，服务就绪后将直接进入记忆提炼，仍可返回选择。你也可以点**「让 Agent 代我安装」**，把指令复制给已检测到的 Agent。
3. 在**「准备环境」**查看可复用的组件和待下载量。点**「下载并安装」**确认安装清单中的组件，组件齐全时点**「启动服务并继续」**。记忆库和语义搜索模型保存在这台 Mac 上。
4. 镜像暂时不可用时可改用官方源重试。你也可以展开**「技术清单」**复制安装命令，执行后回到 Memlane 重新检测。应用会复用通过校验的组件。安装失败时，展开**「安装日志」**查看进度和脱敏错误。
5. 在**「接入」**核对将要修改的宿主配置文件，点**「全部接入」**确认，或点**「稍后接入」**继续配置提炼。状态为「待新会话」时，重新启动对应 Agent，在项目里新建会话并发一条消息。收到回执后，界面显示「已收到新会话」。
6. 在**「用哪个模型提炼记忆？」**选择模型。选择本机 Agent 时，优先推荐刚才勾选且有可用模型的 CLI，你可以手动改选，并在按钮旁核对这次使用的账号来源和模型。提炼时，会话和工具记录会交给该 Agent 配置的模型服务，使用当前账号的额度。选择远程 API 时，用于提炼的对话和工具记录会发送到你配置的服务，该服务可能计费。本机 Ollama 直接接收提炼请求，无需 API Key。也可以点**「稍后配置，先进入 Memlane」**，之后在设置中启用提炼。
7. 点**「验证并启用」**向所选模型发送测试请求。成功后显示**「记忆提炼已启用」**。点**「进入 Memlane」**后，可以在总览继续查看首条记忆的进展。尚未接入时可接入第一个 Agent；接入后，在项目的新会话里发一条消息。总览会显示这条会话正在等待提炼、正在提炼或已生成记忆。完成提炼后，点**「查看记忆」**或**「查看来源会话」**读回结果。

### 4.4 让本机 Coding Agent 帮你自动安装或排障（零 Skill）

`Memlane.app` 内置 Setup CLI（`/Applications/Memlane.app/Contents/MacOS/Memlane <subcmd> --json`），可以先只读检查，再预览并确认改动。把应用拖入「应用程序」并按 §2–§3 完成 macOS 放行后，选择下方对应的模板，粘贴给能在本机执行终端命令的 Coding Agent，例如 TRAE CN、Codex、Claude Code、Antigravity、Cursor 或 pi。无需安装 Skill。

**模板 A · 全新安装与首次配置**

```text
帮我完成本机 Memlane 的首次安装与配置（无需安装 Skill）：
1. 先只读运行：/Applications/Memlane.app/Contents/MacOS/Memlane doctor --json
2. 按 next_actions 顺序推进：所有 requires=explicit_confirmation 的 --apply 操作，先给我看 --plan / --dry-run 预览并等我确认；若返回退出码 20，按 retry_after_ms 用 doctor --operation-id <id> --json 轮询进度直到完成。
3. 严禁读取或输出任何 token/密钥/.local/聊天内容，严禁执行 xattr 或手动修改 hooks.json/Cognee 源码。若返回退出码 11 或同一问题重试 3 次仍失败，立刻停止并把 human_steps 交给我。
```

**模板 B · 旧版升级、残留清理与卡死自救**

> 覆盖替换 `/Applications/Memlane.app` 并完成 macOS 放行后，粘贴给本机 Coding Agent 执行。所有写入与清理均由 `Memlane` 内置 CLI 按路径白名单执行（`O_NOFOLLOW` + `.service-owner` 锁 + `--dry-run` 预览确认），严禁 Agent 手工执行 `rm` 或直接改配置文件。

```text
帮我安全升级或恢复本机 Memlane（保留原记忆库与已下载组件，零手工删文件）：
【本次要更新/安装】：仅使用已替换的新版 /Applications/Memlane.app、刷新内嵌运行资源 runtime-<新hash> 与方案 C 宿主 Hook（零重新下载已有 Python/Cognee/向量模型）。
【本次要安全清理】：仅通过内置命令清理受管 Cognee 源码目录残留 .pyc/.pyo 与已停用旧版 runtime-*，以及旧版 Memlane 宿主条目。
【严禁清理或修改】：个人记忆库（library/、official-store/、memlane.sqlite3）、migration-backup-* 备份、已下载运行依赖、模型凭据与各宿主原有第三方插件/Hooks/MCP。
执行步骤：
1. 先只读运行：/Applications/Memlane.app/Contents/MacOS/Memlane doctor --json
2. 严格按 blockers 与 next_actions 顺序，先运行对应 repair（如 repair upgrade / repair stale-daemon / repair trae-hooks）与 connect 的 --dry-run --json 给我确认（保留原记忆库、已下载组件和未知回执，严禁手工 rm、不手工改文件、不读凭据）；经我确认后带对应 reviewed-sha / owner-fingerprint 执行 --apply。
3. 完成后运行 /Applications/Memlane.app/Contents/MacOS/Memlane verify --stage setup --expect-zero-downloads --expect-runtime-current --json 复验；若返回退出码 11 或 40（需人工核对）或重试 3 次失败，立刻停止并把 human_steps 交给我处理。
```

**模板 C · Agent 连接 / 自动采集排障**

```text
帮我排查 Memlane 与本机 Coding Agent 的连接或自动采集问题：
1. 先只读运行：/Applications/Memlane.app/Contents/MacOS/Memlane doctor --include-logs --json
2. 仅通过 next_actions 中的 connect / repair 命令先预览、经我确认再 --apply，不手工编辑宿主配置文件或读取凭据。
3. 完成后运行 verify --stage connection --agent <kind> --json 核验，若返回退出码 11 请把重启宿主/开启全局 Hooks/新会话验证步骤交给我。
```

**只使用桌面端 Agent 时**，TRAE CN 接入后支持自动采集对话。要将对话自动整理成**记忆**，还需在本机安装并登录可用于后台提炼的 CLI（如 `codex-cli`、`trae-cli` / `traex`、`pi` 或 `agy`），或在 **「设置 › 记忆提炼」**中配置直连模型 API 或 Ollama。

你也可以选择**「稍后配置，先进入 Memlane」**直接进入总览。安装并登录 CLI 或配好模型 API 后，可在**「设置 › 记忆提炼」**保存、验证并启用配置。

- **Codex CLI**可用 `npm i -g @openai/codex` 安装，然后在终端运行 `codex` 完成登录。[Codex CLI 官方文档](https://developers.openai.com/codex/cli)
- **TRAE CLI / TraeX**按官方方式安装，安装后在终端完成登录。[TRAE CLI 官方快速开始](https://docs.trae.cn/cli_get-started-with-trae-cli-2?lang=zh)

## 5. 本次内测支持的 Agent

`v0.1.0-beta.3` 的接入页支持以下 5 个 Coding Agent。

- **Codex**
- **Antigravity（Gemini App）**（提示：目前验证覆盖任务/CodeMode 新会话，普通闲聊尚待后续适配）
- **pi**
- **TraeX**
- **TRAE CN** 使用经过校验的 4 事件 `hooks.json` 配置（`SessionStart`、`UserPromptSubmit`、`PostToolUse`、`Stop`）。从 `beta.2` 升级时，可用**「一键修复 TRAE Hooks」**迁移旧版 6 事件配置。接入或迁移后，用 `⌘Q` 完全退出 TRAE CN 并重新打开，在 **「设置 → Hooks → 全局开关」**确认已开启。

接入前支持查看具体修改范围预览；记忆引擎（Cognee）、接入网关与 Agent 模型代理状态可在顶部菜单栏图标及**「设置 › 服务」**查看。若在**「设置 › 服务 › 版本与更新」**点击**「检查更新」**，会按需向 GitHub Releases 查询新版本（含内测预发布版本）并提供安全跳转链接。

## 6. 内测已知限制

1. **登录时静默启动限制**：因未做 Developer ID 签名与 Apple 公证，macOS `SMAppService` 的“登录时静默启动”开关可能被系统权限拒绝；拒绝时桌面端会自动回滚开关状态并提示原因，不影响手动启动与关闭窗口时后台保活。
2. **第三方反代波动**：`cognee` 与 `cognee-integrations` 源码在国内源默认经第三方公益反代拉取；如遇波动，可切换为「国外官方源」或在界面复制对应 `curl` 命令手动下载至目标路径后点击「重新检测」。
3. **不提供自动应用内更新**：内测版仅提供手动检查与跳转 GitHub Releases 下载新安装包，更新前请先彻底退出旧版 Memlane。

## 7. 安全卸载

如需卸载 Memlane，请**先完全退出 Memlane 桌面端与后台服务**（点击顶部菜单栏 Memlane 图标 →「退出 Memlane」），再按需执行以下清理步骤。

### 7.1 依赖与数据存放位置

当前开发版首装把个人记忆库放在 `~/.memlane/library/`，运行配置和受管依赖放在 `~/Library/Application Support/Memlane/`。已有安装以运行配置中的库位置为准。

| 类别 | 包含内容 | 默认路径 | 卸载说明 |
| --- | --- | --- | --- |
| **桌面应用与登录项** | `Memlane.app`、macOS 登录项（`SMAppService`）与旧版 LaunchAgent | `/Applications/Memlane.app`、`~/Library/LaunchAgents/io.github.zwhu.memlane.plist`（及旧版 `com.memlane.desktop.plist`） | 退出后可单独移除桌面应用；在 macOS 设置核对登录项 |
| **记忆引擎与运行依赖** | 官方 **Cognee**（`1.6.7`）源码与运行包、**LanceDB**（`0.39.0`）、**Ladybug**（`0.19.0`，含 `kuzu` 兼容层）、`fastembed` / `onnxruntime`、本地向量模型 `BAAI/bge-small-zh-v1.5`、独立 OpenSSL（`3.5.9`）、隔离安装的 Python 3.12 / `uv` 与 Agent 插件 | `~/Library/Application Support/Memlane/components/`（`cognee-*`、`runtime-*`、`embedding-*`、`python-*`、`uv-*`、`plugin-integrations-*`、`installation/`） | 卸载宿主接入时保留这些组件 |
| **宿主 Agent 接入项** | Codex、Antigravity、pi、TraeX、TRAE IDE 中的 Memlane 插件/Hook 配置及插件运行态缓冲 | `~/.codex/`、`~/.gemini/config/`、`~/.pi/agent/extensions/memlane-cognee`、`~/.traecli/`、`~/.trae/`、`~/.trae-cn/hooks.json`、`~/.cognee-plugin/` 中 Memlane 条目 | 运行 `--apply` **仅移除 Memlane 条目并生成时间戳备份**，不删除其他插件或 MCP 配置 |
| **个人记忆库与运行配置** | **Cognee** 关系库（`cognee_db` / `cache.db`）、**LanceDB** 向量库（`cognee.lancedb`）、**Ladybug** 图数据库（`cognee_graph_kuzu`）及其隔离的 JSON 扩展（`home/.lbdb/`）、外置状态库与 `runtime.json` | 新装库位于 `~/.memlane/library/`，旧安装保留原库位置。默认运行配置为 `~/Library/Application Support/Memlane/runtime.json` | 当前程序的 `setup uninstall --dry-run --json` 显示保留的库路径。重装恢复须同时保留库和运行配置 |

### 7.2 预览保留的库和宿主配置

用正在使用的 Memlane 程序查看卸载预览。当前开发版输出会列出受影响的宿主配置和保留的个人记忆库。通过自定义配置启动时，在同一命令附加 `--config` 和原配置的绝对路径。

```sh
/Applications/Memlane.app/Contents/MacOS/Memlane setup uninstall --dry-run --json
```

确认预览后，使用 `setup uninstall --apply` 停止服务并移除属于 Memlane 的宿主接入项。运行配置、个人数据库和组件文件保留在各自的位置。

### 7.3 可选：手动清理外部共享依赖与缓存

出于安全考虑，卸载命令保留系统级和用户级共享组件。如果你仅因试用 Memlane 手动安装了以下组件并确认不再需要，可按需手动卸载：

- **手动安装的 `uv`**：若通过 Homebrew 安装可执行 `brew uninstall uv`；若通过官网脚本安装可移除 `~/.local/bin/uv`（及 `~/.local/bin/uvx`）。
- **手动安装的 Python 3.12**：若通过 `uv` 安装可执行 `uv python uninstall 3.12.12`；若通过 Homebrew 安装可执行 `brew uninstall python@3.12`。
- **用户目录残留的 Ladybug / Cognee 缓存**：Memlane 独立 `.app` 默认将 Ladybug JSON 扩展隔离在个人库中的 `home/.lbdb/`；若本机曾单独运行过 Ladybug、Cognee 或早期开发版本，确认没有其他项目依赖后，可检查并清理 `~/.lbdb` 以及已为空或不再需要的 `~/.cognee-plugin` 目录。

> 移除桌面应用可在退出 Memlane 后将 `/Applications/Memlane.app` 移入废纸篓。保留实际库目录及 `runtime.json` 可供重装时读回原库。
