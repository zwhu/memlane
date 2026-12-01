<div align="center">

<img src="web/website/icon.png" width="96" alt="Memlane 图标">

# Memlane

**换个 Agent，接着做。**

面向程序员的 macOS 本地记忆客户端：让多个编码 Agent 共享项目记忆，每条记忆都能追溯到当时的原始对话。

[![Release](https://img.shields.io/github/v/release/zwhu/memlane?include_prereleases&label=release)](https://github.com/zwhu/memlane/releases)
[![Platform](https://img.shields.io/badge/platform-macOS%2026%2B%20%C2%B7%20Apple%20Silicon-lightgrey)](#安装)
[![License](https://img.shields.io/badge/license-Apache--2.0-blue)](LICENSE)

简体中文 · [English](README.en.md)

</div>

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="web/website/demo-overview-dark.png">
  <img src="web/website/demo-overview.png" alt="Memlane 总览界面（演示数据）">
</picture>

## 为什么需要 Memlane

同一个项目，今天用 Codex 排查问题，明天换 Antigravity 改代码。每个 Agent 各记各的，换一个就得从头讲一遍：项目约定、踩过的坑、上次为什么这么改。

Memlane 把这些项目知识沉淀在你自己的 Mac 上，供所有接入的 Agent 按需召回；同时给你一个独立的原生界面，查看、搜索和管理这些记忆。

## 核心特性

- **跨 Agent 共享项目记忆**：在一个 Agent 里确认的约定，换一个 Agent 也能在需要时找到。
- **可追溯的出处**：每条记忆都保留记忆点和来源日期，可以回到当时的问答与工具操作，看懂约定为什么存在。
- **用已有的 Agent 额度提炼**：可直接借用本机已登录 Agent 的模型（Coding Plan 或订阅额度）整理记忆，无需另购 API；也支持直连 LLM Provider 或本地 Ollama。
- **本地优先**：记忆库、向量与图谱都存放在本机，向量模型（`bge-small-zh-v1.5`）完全离线运行。
- **按项目授权**：Agent 接入本机不等于获得项目权限，每个项目单独授权，通用记忆与用户画像分开保存。
- **原生 macOS 客户端**：总览、项目记忆、通用记忆、用户画像、原始记录、知识图谱和 `⌘K` 全局搜索，支持浅色与深色外观。

## 支持的 Agent

| Agent | 状态 |
| --- | --- |
| Codex | ✅ 已支持 |
| Antigravity（Gemini App） | ✅ 已支持（目前覆盖任务 / CodeMode 新会话） |
| pi | ✅ 已支持 |
| TraeX（TRAE CLI） | ✅ 已支持 |
| TRAE CN（IDE） | ✅ 已支持（4 事件 Hook 自动采集与召回；记忆提炼配合本机 CLI 或模型 API） |
| Claude Code、Cursor、OpenCode 等其他 MCP 宿主 | ✅ 支持标准 `/mcp` 接入（专用一键接入引导持续完善中） |

## 安装

**系统要求**：Apple Silicon（M1 及以上）、macOS 26 或更高版本；首次准备约需 4–6 GiB 磁盘空间。

1. 从 [GitHub Releases](https://github.com/zwhu/memlane/releases) 下载最新的 `.dmg`，把 Memlane 拖入「应用程序」。
2. 内测版使用 ad-hoc 签名、尚未经 Apple 公证，首次打开会被系统拦截：前往 **系统设置 → 隐私与安全性**，点击「仍要打开」。
3. 当前开发版首启可复制 `uv pip install "cognee==1.6.7"` 在默认 Python 环境执行，也可将页面展示的提示词复制给本机 Agent。服务就绪后可接入宿主并选择提炼模型。
4. **零 Skill Setup CLI**：`Memlane.app` 内置本机服务与宿主配置命令行（`/Applications/Memlane.app/Contents/MacOS/Memlane {doctor|start|connect|generation|verify|repair} --json`），可直接让本机 Coding Agent 按预览确认流程协助完成首装、升级自救或接入排障，无需安装 Skill。

完整步骤、Agent 协助模板、已知限制与卸载方法见 [内测安装指南](docs/product/beta-install-guide.md)。

## 工作原理

![Memlane 系统架构](docs/images/memlane-architecture-20261126.svg)

- **单一 Go 二进制（`cmd/memlane`）**：统一承载 `app`（基于 [MyGo](https://github.com/egoist/mygo) 的原生 macOS 桌面端，只通过本地回环接口读取数据、不缓存正文副本）、`daemon`（本地接入网关、Agent 模型代理与进程守护）、`hook`（宿主事件无状态转发）、`setup`（自举诊断 CLI）与 `dev`（本地开发运维），底层按零业务通用底座（`kit/*`）、领域与网关（`core/*`）、无环页面包（`app/*`）分层隔离。
- **方案 C 宿主接入**：核心宿主统一经 `memlane hook` 转发事件（`pi` 保留极薄无状态扩展 `engine/agents/pi/`），长尾宿主接入网关原生标准 `/mcp`；项目 ACL、两层流转（`Capture → Memory`）与召回合并 100% 收归 Go 网关与单点私有 `memlane.sqlite3`。
- **无状态记忆引擎薄壳（`engines/cognee`）**：固定版本的官方 [Cognee](https://github.com/topoteretes/cognee)（`1.6.7`）作为 `MemoryEngine` 6 原语接口的 1 号实现。Memlane 不修改上游源码、启动前逐文件校验 SHA-256，引擎薄壳仅保留 ~2.6k 行零业务状态胶水，便于原样升级或未来替换引擎。

详细设计见 [架构总览](docs/architecture/overview.md) 与 [架构边界契约](docs/architecture/boundaries.md)。

## 隐私与数据

- 记忆正文、向量与图谱都保存在本机，不上传到 Memlane 的任何服务器（Memlane 本身没有云端服务）。
- 提炼记忆时，相关对话内容会发送给**你选择的**模型：本机 Agent 的模型代理、你配置的 LLM Provider，或本地 Ollama。
- 首次安装 Cognee 时，uv 使用当前配置的 Python 包源。固定源码和向量模型随 App 提供。「检查更新」会访问 GitHub Releases。

## 从源码构建

开发环境需要仓库自带的 Go 工具链脚本，以及 `runtime.json` 指定的受管 Python 3.12（供无状态 Cognee 引擎薄壳运行）：

```sh
# 启动后台服务与桌面窗口（runtime.json 为本机私有配置）
sh scripts/go.sh run ./cmd/memlane dev start --config /path/to/runtime.json

# 统一全量测试与静态门禁（含 lint.py、diff_guard.py、go vet/test 与 engines/cognee 单测）
python3 scripts/task.py -- python3 scripts/check.py --full
```

首次准备、运行配置、运维命令与测试说明见 [开发说明](docs/architecture/development.md)；提交前请先执行 `sh scripts/install-hooks.sh` 启用仓库钩子，协作约定见 [工程规范](docs/engineering/workflow.md)。

## 项目状态

Memlane 目前处于**公开内测**阶段（`v0.1.0-beta`），功能与数据格式仍可能调整。后续计划见 [Roadmap](docs/product/roadmap.md)，问题反馈请提交 [Issue](https://github.com/zwhu/memlane/issues)。

## 文档

| 面向 | 文档 |
| --- | --- |
| 用户 | [内测安装指南](docs/product/beta-install-guide.md) · [产品定义与内容分层](docs/product/product.md) · [Roadmap](docs/product/roadmap.md) |
| 开发者 | [架构总览](docs/architecture/overview.md) · [架构边界契约](docs/architecture/boundaries.md) · [开发说明](docs/architecture/development.md) · [工程规范](docs/engineering/workflow.md) |
| 设计 | [视觉与交互规范 V4](docs/design/visual-standards-v4-20261120.md) · [MyGo 动效契约](docs/design/motion-implementation.md) |

全部文档索引见 [docs/README.md](docs/README.md)，领域术语见 [CONTEXT.md](CONTEXT.md)。

## License

Memlane 基于 [Apache License 2.0](LICENSE) 开源，归属声明见 [NOTICE](NOTICE)。第三方组件与模型（包括 Apache-2.0 授权的 Cognee）的许可信息见 [THIRD_PARTY_LICENSES.md](THIRD_PARTY_LICENSES.md)。
