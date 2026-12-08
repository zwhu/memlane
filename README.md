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

- **会话即资产，三层高效检索**：低占用、低 token 开销的跨 Agent 检索链路——L1 首轮 Hook 严格 FTS5 快查（普通编码轮次 0-token 静默，命中附 `[mem:<id> | session:<session_id> | date:<effective_date>]` 溯源）、L2 MCP `recall` 多同义词加权 RRF 召回（含活跃记忆 + 预留 `raw_qa` 兜底）、L3 MCP `read_archive` 项目隔离会话深读。
- **离线零图谱提炼与自动换版**：可借用本机已登录 Agent 的模型额度（或直连 LLM Provider / 本地 Ollama）离线单趟提炼高价值经验，通过 Rejecter-Gate 过滤低价值噪音，并基于全证据三路裁决自动淘汰过时记忆（历史正文保留在「遗忘盒子」）。
- **本地优先单库存储**：原始会话、提炼记忆与统一 7 列 FTS5 索引全部保存在本机单一 SQLite 库（Unified Schema v31，9 张窄业务表 + 1 张 `search_fts` FTS5 虚表，打开 v30 库自动原子无损升级）。
- **按项目授权与严格隔离**：Agent 接入本机不等于获得项目权限，每个项目单独授权，支持 linked git worktree 自动归属主仓；通用记忆与用户画像分开保存。
- **原生 macOS 客户端**：总览、项目四标签（记忆｜原始记录｜遗忘盒子｜管理）、通用记忆、用户画像和 `⌘K` 全局搜索，支持浅色与深色外观。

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

**系统要求**：Apple Silicon（M1 及以上）、macOS 26 或更高版本；安装版运行至少保留 2 GiB 可用磁盘空间。

1. 从 [GitHub Releases](https://github.com/zwhu/memlane/releases) 下载最新的 `.dmg`，把 Memlane 拖入「应用程序」。
2. 内测版使用 ad-hoc 签名、尚未经 Apple 公证，首次打开会被系统拦截：前往 **系统设置 → 隐私与安全性**，点击「仍要打开」。
3. 首次打开时按引导启动内嵌 Go 引擎，服务就绪后接入宿主并选择提炼模型。
4. **零 Skill Setup CLI**：`Memlane.app` 内置本机服务与宿主配置命令行（`/Applications/Memlane.app/Contents/MacOS/Memlane {doctor|start|connect|generation|verify|repair} --json`），可直接让本机 Coding Agent 按预览确认流程协助完成首装、升级自救或接入排障，无需安装 Skill。

完整步骤、Agent 协助模板、已知限制与卸载方法见 [内测安装指南](docs/product/beta-install-guide.md)。

## 工作原理

![Memlane 系统架构](docs/images/memlane-architecture-20261126.svg)

- **单一 Go 二进制（`cmd/memlane`）**：统一承载 `app`（基于 [MyGo](https://github.com/egoist/mygo) 的原生 macOS 桌面端，只通过本地回环接口读取数据、不缓存正文副本）、`daemon`（本地接入网关、Agent 模型代理与进程守护）、`hook`（宿主事件无状态转发）、`mcp`（stdio MCP 桥接）、`setup`（自举诊断 CLI）与 `dev`（本地开发运维），底层按零业务通用底座（`kit/*`）、领域与网关（`core/*`）、桌面根包与无环子包（`app/`）分层隔离。
- **方案 C 宿主接入**：核心宿主统一经 `memlane hook` 转发事件（`pi` 保留极薄无状态扩展 `core/hooks/assets/pi/`），长尾宿主接入网关原生标准 `/mcp`；项目 ACL、两层流转（`Capture → Memory`）与召回合并 100% 收归 Go 网关。
- **内嵌原生记忆引擎（`core/engine/native`）**：在守护进程内实现 `MemoryEngine` 五组原语，与领域层共享同一原生单库 `memlane.sqlite3`（Unified Schema v31：9 张窄业务表 + 统一 `search_fts` FTS5 虚表），持久化原始会话、零图谱提炼记忆与 7 列加权词法索引（含口语同义词列 `synonym_tokens` 与轨迹增强 `qa` 块）。

详细设计见 [架构总览](docs/architecture/overview.md) 与 [架构边界契约](docs/architecture/boundaries.md)。

## 隐私与数据

- 记忆正文与 FTS5 索引都保存在本机，不上传到 Memlane 的任何服务器（Memlane 本身没有云端服务）。
- 提炼记忆时，相关对话内容会发送给**你选择的**模型：本机 Agent 的模型代理、你配置的 LLM Provider，或本地 Ollama。
- 「检查更新」会访问 GitHub Releases。

## 从源码构建

Phase C Stage 2 已删除全部 16 个 Python 文件，全仓 **0 个 `.py` 文件**。工程命令由仅依赖 Go 标准库的 [`tools/devtool/`](tools/devtool/) 与薄 POSIX sh 包装器驱动。非 Go 功能代码仅位于 [pi TypeScript 扩展](core/hooks/assets/pi/) 与 [静态官网](web/website/)。

```sh
sh scripts/bootstrap.sh

# 启动后台服务与桌面窗口（runtime.json 为本机私有配置）
sh scripts/go.sh run ./cmd/memlane dev start --config /path/to/runtime.json

# 全量验证门禁
sh scripts/devtool.sh check --full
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

Memlane 基于 [Apache License 2.0](LICENSE) 开源，归属声明见 [NOTICE](NOTICE)。第三方组件与模型的许可信息见 [THIRD_PARTY_LICENSES.md](THIRD_PARTY_LICENSES.md)。
