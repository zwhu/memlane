<div align="center">

<img src="web/website/icon.png" width="96" alt="Memlane icon">

# Memlane

**Switch agents. Keep going.**

A local-first memory client for macOS that lets your coding agents share project memory — with every memory traceable back to the original conversation.

[![Release](https://img.shields.io/github/v/release/zwhu/memlane?include_prereleases&label=release)](https://github.com/zwhu/memlane/releases)
[![Platform](https://img.shields.io/badge/platform-macOS%2026%2B%20%C2%B7%20Apple%20Silicon-lightgrey)](#installation)
[![License](https://img.shields.io/badge/license-Apache--2.0-blue)](LICENSE)

[简体中文](README.md) · English

</div>

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="web/website/demo-overview-dark.png">
  <img src="web/website/demo-overview.png" alt="Memlane overview (demo data)">
</picture>

> [!NOTE]
> The Memlane UI is currently available in Simplified Chinese only.

## Why Memlane

You debug an issue with Codex today and continue the change with Antigravity tomorrow. Each agent keeps its own context, so every switch means re-explaining project conventions, past pitfalls, and why things were done a certain way.

Memlane keeps that project knowledge on your own Mac, lets every connected agent recall it when needed, and gives you a native app to browse, search, and manage it.

## Features

- **Conversations as assets — 3-layer session retrieval** — minimal footprint, low token overhead, and high cross-agent recall: first-turn strict full-text hook lookup (0-token silence on ordinary turns, with source provenance on hits), active MCP `recall` with multi-synonym matching (distilled memories first, raw Q&A fallback), and project-isolated MCP `read_archive` for reading original sessions.
- **Offline distillation & automatic updates** — reuse the model of a locally signed-in agent (or direct LLM provider / local Ollama) to distill high-value lessons offline, filtering noise and superseding outdated memories automatically (preserving history in the Forgotten Box).
- **Local-first single SQLite store** — archived sessions, distilled memories, and full-text search indexes all live in a single local SQLite database: lightweight, easy to back up, with zero cloud dependency.
- **Per-project authorization & isolation** — connecting an agent to your Mac does not grant project access; each project is authorized separately with automatic linked git worktree mapping, while general memory and user profiles are stored independently.
- **Native macOS app** — overview, project tabs (Memory | Raw Records | Forgotten Box | Manage), general memory, user profiles, and global `⌘K` search, in both light and dark appearance.

## Supported agents

| Agent | Status |
| --- | --- |
| Codex | ✅ Supported |
| Antigravity (Gemini App) | ✅ Supported (task / CodeMode sessions) |
| pi | ✅ Supported |
| TraeX (TRAE CLI) | ✅ Supported |
| TRAE CN (IDE) | ✅ Supported (4-event hooks for capture & recall; distillation uses a local CLI or LLM API) |
| Claude Code, Cursor, OpenCode & other MCP hosts | ✅ Standard `/mcp` endpoint supported (dedicated one-click onboarding in progress) |

## Installation

**Requirements:** Apple Silicon (M1 or later), macOS 26 or later, and at least 2 GiB of free disk space for the installed app.

1. Download the latest `.dmg` from [GitHub Releases](https://github.com/zwhu/memlane/releases) and drag Memlane into Applications.
2. Beta builds are ad-hoc signed and not yet notarized, so macOS blocks the first launch. Open **System Settings → Privacy & Security** and click **Open Anyway**.
3. Follow the first-run setup to start the built-in Go engine, then connect your agents and choose a distillation model.
4. **Zero-skill Setup CLI:** `Memlane.app` bundles a JSON-first CLI (`/Applications/Memlane.app/Contents/MacOS/Memlane {doctor|start|connect|generation|verify|repair} --json`) so any local coding agent can run read-only diagnostics, preview changes, and assist with first-time setup, upgrade recovery, or troubleshooting without installing a skill.

See the [beta installation guide](docs/product/beta-install-guide.md) (Chinese) for full steps, agent prompt templates, known limitations, and uninstallation.

## How it works

![Memlane architecture](docs/images/memlane-architecture-20261209.svg)

- **Single Go binary (`cmd/memlane`)** — unifies `app` (native macOS client built with [MyGo](https://github.com/egoist/mygo), reading exclusively over loopback APIs with no local body cache), `daemon` (loopback access gateway, agent model bridge, and process supervisor), `hook` (stateless host event forwarder), `mcp` (stdio MCP bridge), `setup` (zero-skill Setup CLI), and `dev` (local dev lifecycle), structured cleanly into business-free `kit/*`, domain/gateway `core/*`, and desktop UI `app/`.
- **Unified host integration** — core hosts forward events via `memlane hook` (`pi` keeps a thin stateless extension under `core/hooks/assets/pi/`), and other hosts connect via the gateway's native `/mcp` endpoint; project ACLs, the 2-layer `Capture → Memory` pipeline, and recall merging all live in the Go gateway.
- **Embedded native memory engine (`core/engine/native`)** — runs inside the daemon and implements the five `MemoryEngine` primitives, sharing a single local SQLite store (`memlane.sqlite3`) with the domain layer for archived sessions, distilled memories, and weighted FTS5 full-text search.

See the [architecture overview](docs/architecture/overview.md) and [architecture boundaries](docs/architecture/boundaries.md) (Chinese) for details.

## Privacy

- Memory content and FTS5 indexes are stored locally. Memlane has no cloud service and uploads nothing to its own servers.
- When distilling memories, relevant conversation content is sent to **the model you choose**: a local agent's model bridge, an LLM provider you configure, or local Ollama.
- **Check for Updates** contacts GitHub Releases.

## Building from source

Memlane is built in pure Go with **zero `.py` files**. Engineering commands use the Go standard library in [`tools/devtool/`](tools/devtool/) and thin POSIX shell wrappers. Non-Go feature code lives only in the [pi TypeScript extension](core/hooks/assets/pi/) and [static website](web/website/).

```sh
sh scripts/bootstrap.sh

# Start background services and the desktop window (runtime.json is your private local config)
sh scripts/go.sh run ./cmd/memlane dev start --config /path/to/runtime.json

# Full verification gate
sh scripts/devtool.sh check --full
```

See the [development guide](docs/architecture/development.md) (Chinese) for setup, runtime configuration, operations, and testing. Run `sh scripts/install-hooks.sh` before your first commit to enable the repository hooks; collaboration rules are in the [engineering workflow](docs/engineering/workflow.md).

## Project status

Memlane is in **public beta** (`v0.1.0-beta`); features and data formats may still change. See the [roadmap](docs/product/roadmap.md) for what's next, and report problems via [Issues](https://github.com/zwhu/memlane/issues).

## Documentation

Most documentation is currently written in Chinese. Start from the [documentation index](docs/README.md); domain terms are defined in [CONTEXT.md](CONTEXT.md).

## License

Memlane is licensed under the [Apache License 2.0](LICENSE); see [NOTICE](NOTICE) for attribution. Licenses for third-party components and models are listed in [THIRD_PARTY_LICENSES.md](THIRD_PARTY_LICENSES.md).
