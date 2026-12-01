# Memlane v0.1.0-beta.3 内测安装与卸载指南

## 1. 运行环境与要求

- **芯片与系统**为 Apple Silicon（`arm64`，M1/M2/M3/M4/M5 系列 Mac）和 **macOS 26 及以上**。本内测版不提供 Intel（`amd64`）包。
- 当前开发版的终端入口使用 uv 和用户默认的 Python 环境。Cognee 1.6.7 声明支持 Python 3.10–3.14。已有健康服务直接复用。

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

## 4. 当前开发版首次启动

打开 Memlane，在「安装本地记忆服务」页选择一种方式。

1. **复制命令，在终端安装**。在已配置的默认 Python 环境中运行 `uv pip install "cognee==1.6.7"`。uv 会安装 Ladybug、LanceDB 等依赖。固定版源码归档和中文向量模型随 App 交付。
2. **让你的 Agent 帮忙安装**。展开后复制完整提示词给能操作这台 Mac 的 Agent。它会检查现有服务和依赖，需要变更时先列出项目，再按你的选择连接宿主、验证提炼模型。

完成后回到 Memlane。网关和记忆引擎都健康时，首页显示「本地记忆服务已就绪」。已停止的服务也可以从这里启动。已有安装会沿用原库。

- **连接 Agent**。选择需要采集的宿主。已有正确 Hook 可直接复用。若宿主提示信任 Hook 或开启新会话，按提示操作，收到采集回执后即可确认连接。
- **配置记忆提炼**。本机 Agent 使用当前账号的额度；远程 API 可能计费；本机 Ollama 使用本机算力。验证所选模型成功后再启用，也可选择「稍后配置，先进入 Memlane」。
- **查看进度**。进入 Memlane 后，在已接入宿主的新会话中发一条消息，可在总览查看采集和提炼进展。

### 使用 Agent 排查已有安装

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
3. 完成后运行 /Applications/Memlane.app/Contents/MacOS/Memlane verify --stage setup --expect-runtime-current --json 复验；若返回退出码 11 或 40（需人工核对）或重试 3 次失败，立刻停止并把 human_steps 交给我处理。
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
2. **不提供自动应用内更新**：内测版仅提供手动检查与跳转 GitHub Releases 下载新安装包，更新前请先彻底退出旧版 Memlane。

## 7. 安全卸载

如需卸载 Memlane，请**先完全退出 Memlane 桌面端与后台服务**（点击顶部菜单栏 Memlane 图标 →「退出 Memlane」），再按需执行以下清理步骤。

### 7.1 依赖与数据存放位置

当前开发版首装把个人记忆库放在 `~/.memlane/library/`，运行配置和受管依赖放在 `~/Library/Application Support/Memlane/`。已有安装以运行配置中的库位置为准。

| 类别 | 包含内容 | 默认路径 | 卸载说明 |
| --- | --- | --- | --- |
| **桌面应用与登录项** | `Memlane.app`、macOS 登录项（`SMAppService`）与旧版 LaunchAgent | `/Applications/Memlane.app`、`~/Library/LaunchAgents/io.github.zwhu.memlane.plist`（及旧版 `com.memlane.desktop.plist`） | 退出后可单独移除桌面应用；在 macOS 设置核对登录项 |
| **记忆引擎与运行依赖** | Cognee 1.6.7 与上游 Python 依赖、随包源码和中文向量模型 | Python 包位于安装时使用的默认环境；首启资源使用 `~/Library/Application Support/Memlane/components/`。旧安装按原配置定位 | 卸载宿主接入时保留运行依赖 |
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
