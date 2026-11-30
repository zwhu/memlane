# TODO · 将 Memlane 数据库整体迁入 `~/.memlane/`

状态为待排期。目标是让现有数据库随用户目录保存，桌面端和已连接的 Agent 继续共用同一份数据。业务库按整库迁移，保留全部表、索引及记录。具体子目录和非数据库文件的去向在实施前确定。[表结构收敛待办](database-consolidation-todo.md)另行跟踪。

## 现有数据库位置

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

## 待办与完成条件

- [ ] 定稿文件清单。按日常开发和独立安装两种入口补查首装、升级、重启及各已连接宿主，记录每一类文件的产生方、实际路径、引用方，以及迁移、原地保留或重建的决定。
- [ ] 将数据库整体迁入 `~/.memlane/`。实施前确定 Memlane 和 Cognee 各库及原始材料的落点，核对文件内和库内的旧路径，准备一致性备份、切换与回滚步骤。
- [ ] 验证原有项目、会话、权限、各表记录和数据库完整性。由桌面端读回旧原文，再用已连接的 Agent 写入一条新记录并召回；重启后复核两端仍指向同一库，旧位置不再产生数据库写入。
