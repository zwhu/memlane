# Memlane 用户库位置与迁移

**迁移记录。** 2026-12-01 完成旧路径迁入 `~/.memlane/library`。纯 Go 原生新库默认 `~/.memlane/library-native`，历史 `~/.memlane/library` 与带 Cognee 标记的库只读保护。下文记录当时的路径和操作。

默认用户库曾为 `~/.memlane/library`，历史四表 STI 设计（原 `database-consolidation-todo.md`）与 `scripts/store-move` 工具均已随 Unified Schema v30/v31 单库收口退役；现行统一单库见 [单库 v31 DDL](../../core/domain/unified_schema.sql) 与 `core/domain.ValidateStorePath`（打开 v30 单库时自动原子无损升级至 v31）。

## 迁移前的数据库位置

2026-11-30 本机只读核对，仓库的 `.local/daily/runtime.json` 与 `~/Library/Application Support/Memlane/runtime.json` 都通过 `official_data` 指向仓库的 `.local/daily/official-store/`。当时 `~/.memlane/` 尚不存在。下表把该日常库根目录简写为 `<库根>`。[配置路径解析](../../cmd/memlane/runtime.go) · [业务库打开位置](../../cmd/memlane/daemon.go)

| 归属 | 当前位置及迁移时要核对的内容 |
| --- | --- |
| Memlane 业务库 | `<库根>/memlane.sqlite3`，本机另有 `-wal`、`-shm`。迁移要取包含已提交 WAL 数据的一致快照。 |
| Cognee 引擎数据库 | `<库根>/system/databases/` 内有关系库 `cognee_db`、向量库 `cognee.lancedb`、图数据库 `cognee_graph_ladybug`、数据集子目录、缓存库和伴随文件。需逐项确认当前引擎打开的位置，以及与原文路径的依赖。 |
| 旧版独立账本 | `.local/daily/` 仍有 `capture-receipts.sqlite3`、`catalog-index.sqlite3`、`knowledge-recall.sqlite3` 等历史文件。逐项核对是否仍有读写方、是否已导入现库，避免再次导入。 |

## 数据库以外，当前磁盘上还有什么

下表按 2026-11-30 本机观察列出目录和代表性文件。安装包、宿主配置及系统缓存分别标明归属；历史文件的存在只说明它们仍在磁盘上。

| 用途与归属 | 本机位置与文件 | 搬库时要核对什么 |
| --- | --- | --- |
| Cognee 保存的原始材料 | `<库根>/data/<数据集>/text_*.txt` 和导入子目录 | 这是可读回的正文。核对库中已有文档的文件引用，搬迁后抽样读回旧原文。 |
| Memlane 启动配置和凭据 | 两处 `runtime.json`；日常配置引用的 `.local/daily/{service-environment.json,generation.json,official.token,completion.token}`；`<库根>/agent-keys/*.token` | 记录引用方与权限，验证原 Agent 身份和授权仍可用。文件清单只记录路径与用途。 |
| 后台进程、锁和启动文件 | `<库根>/{.daemon-owner.json,.service-owner,.app-instance.lock}`、`cache/daemon-run/` 下的 `runner.json`、内部 token 与引擎运行资源；`system/pipeline_run_locks/` | 区分活跃进程、可重建的锁和仍被进程使用的运行包，确定新位置首次启动的处理方式。 |
| 日志与异常留证 | `<库根>/logs/` 的 `app.log`、`daemon.log`、`cognee-engine.log`、轮转日志和 `ladybug-wal-quarantine/`；应用支持目录内的 `runtime-logs/` | 单列日志保留策略。隔离目录含故障现场材料，单独判断是否保留。 |
| 程序、组件、模型和缓存 | `/Applications/Memlane.app`、`<库根>/cache/dev-bin/Memlane.app`；应用支持目录的 `components/installation/` 有运行包、安装回执与选择记录；日常目录的 `components/` 有模型文件；`<库根>/home/` 有 uv 缓存、图相关文件和 Ladybug 扩展 | 区分需要保留的安装状态、仍在执行的组件与可重新获取的缓存。开发环境还使用仓库内的 `.local/cognee-python/`、`.local/toolchains/` 和 `.cache/`。 |
| 桌面偏好与 macOS 生成文件 | `~/Library/Application Support/Memlane/` 下的 `appearance-preference.json`、`agent-paths.json` 等；`~/Library/{Preferences,Caches,WebKit,HTTPStorages}/` 中可见 Memlane 应用标识及开发、验收标识对应的文件 | 偏好和宿主路径关系到当前使用体验。系统管理的目录按应用标识盘点，区分日常、开发与历史验收实例。 |
| 写入宿主的集成内容 | Codex 的 `~/.codex/hooks.json`、`config.toml`；TRAE 的 `~/.trae/cli/hooks.json`、`~/.trae-cn/hooks.json` 及 TRAE CN 的 `User/mcp.json`；Pi 的 `~/.pi/agent/extensions/memlane-cognee/` 中有 `index.ts` 和 `host-binding.json` | 区分 Memlane 管理的文件和宿主共享配置里的条目。核对可执行文件、密钥的旧绝对路径，并以原有宿主验证连接。[宿主安装逻辑](../../core/hooks/install.go) |
| 历史备份、迁移与诊断产物 | `.local/daily/backups/`、`migration-backup-*/`、`store-recovery-*/`、`*.migrated.bak`，以及旧插件目录、诊断 JSON 和验收日志 | 记录来源、最后使用方和恢复用途；待确认的历史文件单列。 |

## 首装和已有安装

正常首装由桌面、安装 worker 与 CLI 共用默认库解析规则。新目录的父目录权限为 `0700`。自定义配置保留独立的库位置。原有运行配置继续决定库位置；缺少配置且旧版同级 `library/` 尚在时沿用原库。如果新旧位置均存在，只有两者指向同一份库才可自动继续。

## 开发日常库迁移

1. 确认两份外部运行配置均绑定同一库，项目权限及已知旧正文能读回。在提炼、补图与采集写入空闲时退出桌面并正常停止实际持锁的 daemon。
2. 在 macOS 本机同一 APFS 卷上，由迁移工具获取服务和桌面锁，检查其他存储文件占用，克隆整棵库目录和两份配置，验证备份中的 SQLite 可以读回。备份和迁移身份保存在 `~/.memlane/.library-migration/`。
3. 运行下面的 `move`。工具交换目录项，原库保持相同 inode，旧绝对路径通过兼容链接到达同一数据。配置按字段更新，保留两份配置各自的网络地址、模型、凭据和其他设置。老宿主、Cognee 已落盘的文档链接以及历史回执可继续引用旧路径。
4. 用原运行配置启动，核对新旧路径指向同一库、SQLite 完整性、项目及权限、已知旧正文和历史问答。用已有 Agent 写入一条真实问答，核对原文、召回回执及重启后的读回结果。
5. 需要撤回时先停止写入，用相同参数将 `move` 换成 `rollback`。回滚移动现用库并保留切换以后的新写入；两端已产生的文档绝对路径都需要继续可读。异常中断后使用相同参数恢复。

```sh
# 历史命令留档（scripts/store-move 已随 v30 单库退役）
sh scripts/go.sh run ./scripts/store-move move \
  "$PWD/.local/daily/official-store" "$HOME/.memlane/library" \
  "$PWD/.local/daily/runtime.json" "$HOME/Library/Application Support/Memlane/runtime.json"
```

库内的 `data/`、`system/`、Agent 密钥、锁、运行缓存和日志随库整体迁移。库外的运行配置、组件、旧账本、历史备份与宿主自有配置保留在原位置。开发库迁移工具面向两份显式外部配置的同卷场景；带首装身份回执的既有安装继续使用自己的配置绑定。

## 2026-12-01 日常库验收

两份运行配置现已指向 `~/.memlane/library`。旧路径 `.local/daily/official-store` 与新路径解析到相同目录和同一 v23 业务库文件，迁移前后 inode 一致。切换时有 1,474 条可见文档记录仍引用旧路径。迁移前备份中的业务库、Cognee 关系库及缓存库均通过 SQLite 完整性快检。

网关重启后，旧文档正文、历史问答、项目配置与权限摘要和切换前逐项一致。使用现有 Pi 接入产生的新问答与工具记录均已保存，问答提炼成功。重启后可读回新问答及先前召回的全部 8 条命中。随后从全新会话关闭会话上下文进行混合检索，返回的正文片段中包含本次 Pi 问答的唯一验收编号。
