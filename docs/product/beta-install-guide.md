# Memlane v0.1.0-beta.11 内测安装与卸载指南

## 1. 运行环境与要求

- **芯片与系统**为 Apple Silicon（`arm64`，M1/M2/M3/M4/M5 系列 Mac）和 **macOS 26 及以上**。本内测版不提供 Intel（`amd64`）包。
- **运行组件**随纯 Go 单二进制交付，首次启动初始化原生 SQLite 库。提炼可随后接入已登录的 Agent CLI、模型 API 或本机 Ollama。

## 2. 安装 Memlane

1. 在项目发布页找到 `v0.1.0-beta.11` 的 `.dmg`。下载后双击，把 **Memlane** 拖入「应用程序」，再从「应用程序」打开 Memlane。[GitHub 发布页](https://github.com/zwhu/memlane/releases)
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

## 4. 首次启动

打开 Memlane 后按向导启动本地服务。新装会初始化本地单库 `~/.memlane/library-native/memlane.sqlite3`，已有的健康原生库按运行配置直接复用（支持自动无损升级）。更早期的历史库（如旧版 `~/.memlane/library` 或带 Cognee 标记的目录）仅作只读保留，原生启动拒绝直接打开。网关与原生引擎就绪后，通过两步向导配置记忆提炼与接入 AI 工具，或先进入总览。

- **连接 Agent**。选择需要采集的宿主。已有正确 Hook 可直接复用。若宿主提示信任 Hook 或开启新会话，按提示操作，收到采集回执后即可确认连接。
- **配置记忆提炼**。本机 Agent 使用当前账号的额度；远程 API 可能计费；本机 Ollama 使用本机算力。验证所选模型成功后再启用，也可选择「稍后配置，先进入 Memlane」。
- **查看进度**。进入 Memlane 后，在已接入宿主的新会话中发一条消息，可在总览查看采集和提炼进展。

### 使用 Agent 排查已有安装

**模板 B · 原生服务启动排障**

```text
请用 /Applications/Memlane.app/Contents/MacOS/Memlane doctor --json 检查本机 Memlane。
请保留个人库、运行配置与宿主原有条目，并把启动阻塞项和诊断输出里的下一步告诉我。
需要改动宿主配置时，先执行对应命令的 --dry-run --json 并给我查看预览。
完成后运行 verify --stage setup --json，核对网关和原生引擎是否就绪。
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

`v0.1.0-beta.11` 的接入页支持以下 5 个 Coding Agent。

- **Codex**
- **Antigravity（Gemini App）**（提示：目前验证覆盖任务/CodeMode 新会话，普通闲聊尚待后续适配）
- **pi**
- **TraeX**
- **TRAE CN** 使用经过校验的 4 事件 `hooks.json` 配置（`SessionStart`、`UserPromptSubmit`、`PostToolUse`、`Stop`）。从 `beta.2` 升级时，可用**「一键修复 TRAE Hooks」**迁移旧版 6 事件配置。接入或迁移后，用 `⌘Q` 完全退出 TRAE CN 并重新打开，在 **「设置 → Hooks → 全局开关」**确认已开启。

接入前支持查看具体修改范围预览；原生记忆引擎、接入网关与 Agent 模型代理状态可在顶部菜单栏图标及**「设置 › 服务」**查看。在**「设置 › 通用 › 版本与更新」**点击**「检查更新」**，会按需向 GitHub Releases 查询新版本（含内测预发布版本）；支持应用内 Ed25519 验签下载、后台暂存与一键重启更新（后台服务自动热替换），若安装目录只读或环境受限则自动降级提供发布页安全下载链接。

## 6. 内测已知限制

1. **登录时静默启动限制**：因未做 Developer ID 签名与 Apple 公证，macOS `SMAppService` 的“登录时静默启动”开关可能被系统权限拒绝；拒绝时桌面端会自动回滚开关状态并提示原因，不影响手动启动与关闭窗口时后台保活。
2. **应用内更新与 macOS「App 管理」权限**：在 `/Applications` 中安装的 Memlane 支持应用内检查、Ed25519 验签下载并重启更新（含内测预发布版本）。若重启后提示自动替换失败，请前往 **系统设置 › 隐私与安全性 › App 管理** 允许 Memlane 后重试，或通过发布页下载 DMG 手动覆盖安装（手动覆盖前请先彻底退出旧版 Memlane）。

## 7. 安全卸载

如需卸载 Memlane，请**先完全退出 Memlane 桌面端与后台服务**（点击顶部菜单栏 Memlane 图标 →「退出 Memlane」），再按需执行以下清理步骤。

### 7.1 依赖与数据存放位置

原生首装把个人记忆库放在 `~/.memlane/library-native/`，运行配置和受管绑定放在 `~/Library/Application Support/Memlane/`。已有安装以运行配置中的库位置为准。

| 类别 | 包含内容 | 默认路径 | 卸载说明 |
| --- | --- | --- | --- |
| **桌面应用与登录项** | `Memlane.app`、macOS 登录项（`SMAppService`）与旧版 LaunchAgent | `/Applications/Memlane.app`、`~/Library/LaunchAgents/io.github.zwhu.memlane.plist`（及旧版 `com.memlane.desktop.plist`） | 退出后可单独移除桌面应用；在 macOS 设置核对登录项 |
| **网关与原生引擎** | 随 App 交付的同一二进制 | `/Applications/Memlane.app/Contents/MacOS/Memlane` | 退出后随 App 移除 |
| **宿主 Agent 接入项** | 受管 Hook、MCP 与 pi 扩展 | 以 `setup uninstall --dry-run --json` 所列宿主和 profile 为准 | 确认后清理受管条目并备份宿主修改 |
| **个人记忆库与运行配置** | `memlane.sqlite3` 与 `runtime.json` | 新库默认 `~/.memlane/library-native`，运行配置默认位于 `~/Library/Application Support/Memlane/` | 卸载保留实际库与运行配置 |

### 7.2 预览保留的库和宿主配置

用正在使用的 Memlane 程序查看卸载预览。命令输出会列出受影响的宿主配置和保留的个人记忆库。通过自定义配置启动时，在同一命令附加 `--config` 和原配置的绝对路径。

```sh
/Applications/Memlane.app/Contents/MacOS/Memlane setup uninstall --dry-run --json
```

确认预览后，使用 `setup uninstall --apply` 停止服务并移除属于 Memlane 的宿主接入项。运行配置、个人数据库和组件文件保留在各自的位置。

> 移除桌面应用可在退出 Memlane 后将 `/Applications/Memlane.app` 移入废纸篓。保留实际库目录及 `runtime.json` 可供重装时读回原库。
