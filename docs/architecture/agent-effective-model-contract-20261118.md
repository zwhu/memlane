# Agent 有效模型读取与调用契约

用户于2026-11-18要求：产品使用各 Agent 自己的模型设置；不通过修改本机配置、固定模型名或复制 API key 实现。后续 Agent 接入沿用本方案。本文区分实现规则与验收状态，不把配置读取成功等同于真实推理成功。

## 选择规则

常规「设置 › 记忆提炼」提供「跟随 CLI 设置」和「为提炼单独选择」。已有配置依旧跟随 CLI。画像导入独立读取宿主的原生设置。

**跟随 CLI 设置。** 桥接请求在进入执行槽时读取宿主有效模型并冻结本次调用。Memlane 存储的型号用于引擎路由和历史记录。

**为提炼单独选择。** Codex、TRAE、Antigravity CLI（agy）与 pi 的行内编辑器读取宿主账号可用的模型和各模型的思考强度。Codex/TRAE 使用 app-server 的 `model/list` 并遍历分页；Antigravity CLI 在保留真实 `HOME`（由 `~/.gemini/config` 推导）并隔离仓库外临时 `cwd` 与精简环境变量（含 `MEMLANE_PROCESSING_SESSION=1`）的前提下执行 `agy --output-format json models`（`--output-format json` 须置于 `models` 之前），将同族 `-<effort>` / ` (<Effort>)` 变体聚合为单个基础模型与排序后的思考强度档位（无档位项原样保留）；pi 在临时 RPC 会话中调用 `get_available_models`，逐个切到桥接支持的 DeepSeek/Ollama 模型后读取 `get_available_thinking_levels`。目录查询均不发送推理请求。

用户选择的型号、pi 的供应商与显式强度随提炼配置修订保存。选择「模型默认」时省略强度。验证先核对当前目录，再用目标配置进行结构化输出探测。只有经过验证的专用修订可以启用，切换沿用现有交接与结果核对流程。后台通过任务私有的 CLI 环境传入参数，用户在宿主中继续编程时沿用其原配置。模型或强度的单独修改都会改变配置摘要。

常规设置以单选列表展示本机 Agent。初始选中正在使用的 Agent，点击可用行或行尾圆圈只改变待选项。选中另一个可用 Agent 后，点击列表底部「切换」按该行配置完成必要验证，确认框列出目标 Agent 和模型，点击「确认启用」后提交。「配置」独立打开该行的模型与思考强度设置，打开或取消编辑都保留列表的选择。

「直接调用模型 API」同样使用单选列表。点行选定配置，列表底部的「切换」按该配置的当前修订执行；通过验证后可以切换。「配置」和「删除」分别打开对应操作。

用户确认切换后，常规设置在目标 Agent 行展示该次确认的模型、思考强度及进度。桌面自动查询原操作，离开页面后仍可恢复。成功后同一行标记「使用中」。若引擎明确拒绝，保留当前模型并提供重试；若服务确认未登记，则重试须沿用原操作 ID。其他模型版本的草稿不覆盖切换目标。

跟随模式的读取优先级：

1. 有明确会话身份且属于所选 Agent home 时，读取官方会话元数据中的模型、供应商及显式思考设置。
2. 对会话元数据未提供的字段，继承所选 Agent 配置文件中的显式配置；命名 profile 按官方配置层覆盖。
3. 没有可确认的会话身份时，使用该 Agent 的默认配置，标记来源为 `agent_config`；不能声称获得了前台窗口或内存中的设置。

不按最近修改时间挑选会话。多窗口没有唯一“当前会话”；后台服务继承的调用会话身份也不等于后来用户切换到的窗口。若产品需要追随另一会话，须由官方协议或明确绑定提供身份，再走同一解析入口，不能扫描聊天内容猜测。

已知会话存在却无法读取模型、配置损坏或来源不支持时，返回明确错误，不回退旧 Memlane 模型、其他 Agent 或客户端硬编码模型。提供模型名的原生接口缺口应记录为能力缺口。

## 当前适配

| Agent | 配置地址相对于选定 home | 会话来源 | 显式参数 |
| --- | --- | --- | --- |
| Codex | `config.toml`，支持选中 profile | 精确 `CODEX_THREAD_ID` / `CODEX_SESSION_ID` 对应官方 `state_*.sqlite` 的 threads 行 | model、provider、reasoning effort、service tier |
| Antigravity（Gemini App） | 选定 profile 为 `~/.gemini/config`，CLI 模型配置读自同级 `../antigravity-cli/settings.json`（即 `~/.gemini/antigravity-cli/settings.json`） | 当前实现读取 CLI 默认配置（`source: agent_config`、`configuration_source: agy_cli_settings`），不扫描或猜测前台对话窗口 | `model`（`provider: google`；跟随模式保留原模型名并从末尾 `(<Effort>)` / `-<effort>` 解析只读 `reasoning_effort` 用于高思考提醒，绝不向 `agy` 附加 `--effort`；显式 custom 模式传基础模型 ID 与可选 `--effort <tier>`） |
| TraeX | `traecli.toml`，支持选中 profile | 精确 TRAE 会话身份；兼容身份仅在该 Trae home 官方数据库中确实存在时生效 | model、provider、reasoning effort、service tier |
| pi | `settings.json` | 当前实现使用默认配置，尚未接入会话临时覆盖 | defaultProvider、defaultModel、defaultThinkingLevel |

读取入口：`kit/agents` 的 `ReadModelDefaults`（按宿主读取 `codex` / `traex` / `pi` / `antigravity` 默认与会话配置，其中 `antigravity` 读自同级 `../antigravity-cli/settings.json`）与 `CheckBridgeRuntime` / `BridgeRuntimeFingerprint`。会话数据库只读连接、参数化精确查找，只取模型字段，不读取会话正文。返回来源及会话标识供诊断；服务 tier 未出现在会话元数据时，只继承配置中显式值，例如 `fast`。不能把界面显示的 Fast 凭空补成默认。

## 调用隔离

认证继续引用原 Agent 的登录，不读取、展示或复制密钥到 Provider。Agent 模型代理（`agent_bridge`）由 Go 网关内嵌的 OpenAI 兼容端点（`core/gateway/completion/server.go` + `kit/agents/bridge`）承载，只建立任务私有配置，继承已解析的模型标量，禁用工具、hooks、插件和采集，防止提炼结果回采与循环。并发请求上限在 `core/domain/generation.go` 与 `core/gateway/completion/server.go` 统一收敛为 `MaxBridgeConcurrencyLimit = 32`；LLM 出站改写与并发闸门在无状态引擎薄壳 `engines/cognee/` 生效。

**运行期跟随本机 CLI 默认模型（`FollowAgentDefaults: true`）**：
- `cmd/memlane/daemon.go` 的 `activeProfileGate` 对处于 `active` 状态且跟随 CLI 的 `agent_bridge` 配置设置 `FollowAgentDefaults: true` 并保留 `RouteModel = p.Model`。
- 当用户在本机更改 Codex / TRAE CLI / Antigravity CLI / pi 的默认模型时，`core/gateway/completion/server.go` 接收来自引擎的 `RouteModel` 路由占位并在进入执行槽时实时冻结该 Agent 当前的默认模型快照执行推理，不因本机默认模型升级而返回 `409 bridge_profile_mismatch` 卡死后台提炼；无关联的未知模型名仍返回 `400` 拒绝。
- 验证探测（`POST /v1/generation/validations`）使用独立临时 completion 端点且 `FollowAgentDefaults: false`，严格按待验证配置精确核对。

Codex 提炼通过官方 app-server，每次请求新建临时线程。TRAE 的模型目录仍由 app-server 查询；提炼使用已验证版本的单次 `traex exec`，在任务私有配置中使用 minimal 模式、关闭 `exec` 和 `wait`，沿用所选模型、思考强度与只读权限。真实 0.217.0 的原生请求在启用输出格式时会声明一个结构化输出工具，仅用于返回答案。可执行工具数量为零。未经验证的 TRAE 版本在发送材料前返回工具隔离兼容性错误。Codex/TRAE 的 app-server 压缩进度属于当前线程与轮次，最终内容必须通过单独的终态与格式校验。Antigravity（Gemini App）代理通过原生 `agy --input-format stream-json --output-format stream-json --model <model> [--effort <effort>] --agent memlane-processing --json-schema <schema> --disable-slash-commands` 在仓库外临时工作区与私有 `.gemini/config`（清空 `plugins`/`hooks`/`mcpServers` 与 `tools: []`）中运行，复用操作系统用户 keyring 登录而不复制凭据、历史或自定义配置：仅在显式 custom 模式且指定非空 `reasoning_effort` 时附加 `--effort`，跟随模式严禁附加 `--effort`；`init` 握手校验允许 `init.model` 与请求精确一致，或在请求基础模型 ID 时匹配同族已解析变体 `<base>-<effort>`（显式指定强度时须精确命中该档位，未指定时须为合法档位，严禁静默切族或切档）。画像导入通过 `core/profiles` 调度各宿主只读 CLI 链路执行，与后台提炼链路分别验收、不能互相替代：画像只读导出原生已有记忆，不启动原生记忆生成任务；内部记忆模型若必须传入，统一使用同一模型快照。此约束仅覆盖 Memlane 发起的调用，不修改独立运行的外部 Agent 行为。

Codex 画像使用官方 `exec --ignore-user-config` 后显式传入所需模型参数（并按命名 profile 合并 `features`/`memories`），保持原 home 与原生记忆可读；Antigravity 画像与 pi 画像均统一经 `kit/agents` `ReadModelDefaults` 读取有效模型，前者在临时隔离 git 工作区中通过 `agy --output-format json --mode plan --model <model> --disable-slash-commands --sandbox --print=...` 配合 `PreToolUse` 工具拒绝钩子执行，后者沿用原配置与结构化适配不固定替代模型；TraeX home 与 CLI home 分别指向选定目录及其 `cli` 子目录。画像运行器（`core/profiles`）启动子进程前剥离 `LLM_*`、`OPENAI_*`、`ANTHROPIC_*`、`GEMINI_*`、`OLLAMA_*`、`FALLBACK_*`、`COGNEE_*` 与 `MEMLANE_PROJECT_*` 环境变量，杜绝跨通道环境污染。

直连 Provider 仍由用户明确选择模型，与 Agent 继承规则分开。采样/输出参数共用 `engines/cognee/llm_config.py` 的 `native_llm_configuration` / `native_llm_kwargs`；未配置保持未配置，显式 0 保留，不继承前一配置环境。

## 状态与错误

设置及初始化共用解析结果展示宿主模型、显式思考级别与服务 tier。常规设置另行展示已启用的提炼专用修订与编辑中的候选。

提炼时收到 Codex 明确的模型缺失回执，项目管理会提示「Codex 找不到当前提炼模型」，并提供「打开提炼设置」入口。打开设置只导航到记忆提炼页。为提炼单独选择模型时，如果原型号已从 Agent 的可选列表移除，编辑器显示原型号，由用户选择替代型号并确认启用。之后可回到项目管理点「一键重试」，使用已保存的原文重新提炼。

**统一启动、防脑裂门控与热切换状态机契约（2026-11-27 同步）**：
- **Store 单一真相与 `expectedDigest` 防脑裂门控**：`core/gateway/inbox_worker.go` 的 `expectedDigest()` 严禁向引擎调用 `ModelStatus`/`Health` 取回引擎自身 digest 反向背书；必须仅基于 `core/domain`（`memlane.sqlite3`）已提交的 `active` 配置按与 `engines/cognee/llm_config.py:compute_model_digest` 一致的规范计算预期 digest，并核查 `startup_error == ""` 且 `generation_handoffs` 中无在途 `applying`/`result_unknown` 交接。若无有效 `active`、启动应用失败或存在未核实交接，后台必须暂停 `Extract`（保留收件箱任务为 `pending` 待核实后自动恢复，不丢失数据、不使用未确认模型）。在 `agent_bridge` 启用 `FollowAgentDefaults: true` 时，预期 digest 按 Store 中已提交的 `active` 路由配置计算，不因本机 CLI 默认模型切换而误判卡死。
- **启动应用唯一 `operation_id` 与失败可见性**：`cmd/memlane/daemon.go` 调用 `Server.ApplyActiveGeneration` 时不再静默吞错放行；每次启动应用生成唯一 `operation_id`（`startup-<random>`），避免引擎存活期重放不同配置撞 `engines/cognee/handoff.py` 的 `409 operation_id_conflict`。启动应用失败时持久化并内存记录 `startup_error`，同步暂停提炼并在 `GET /api/generation` 如实暴露。
- **热切换传输错误与引擎明确拒绝分离及自动核对**：`core/gateway/generation_handoff.go` 区分引擎明确拒绝（4xx 或结构化 `ok=false`/`applied=false`，落 `failed` / `not_applied`）与通信超时/断连/5xx 传输错误（落 `result_unknown` / `unknown`，原因 `model_apply_unconfirmed`，保留原已提交 `active` 不擅自篡改）。网关对 `result_unknown`/`applying` 交接提供自动与按需核对（reconcile，带退避防抖）：向引擎查询 `ModelStatus` 并与目标/原配置的 Store 预期 digest 比对，确认命中目标则原子提交 `active`、清理 `startup_error`、置 `applied` 并唤醒收件箱；确认仍为原配置则置 `failed`/`not_applied` 并恢复提炼；否则继续暂停并保留 `result_unknown`。
- **桌面端统一 handoff 语义**：`app/settings/generation_activation.go` 的 `switchAgentBridge()` 统一接入标准 handoff 状态机，严禁对 `unknown`/`applying` 误报「切换未生效，仍使用原模型」；当存在 `applying` 或 `unknown` 交接（包括 `GET /v1/generation` 返回的 `active_handoff`）时，设置页明确呈现 **「正在确认使用的模型」** 并锁定重复切换，直至核对收敛。
- **运行期热切换资源隔离**：`engines/cognee/handoff.py` 同步清理/恢复 `litellm.model_cost` 注册、Ollama `register_verified_schema` 的 `restore()` 回调及 Cognee `CHUNKS_PER_BATCH` 缓存；桌面端（`integrations.go`、`generation_workspace.go`）在任意保存错误或表单切换时清零 `GenerationAgentApply`，杜绝残留误触发切换。

画像主界面只保留自动导入、手动导入及已有文档。失败显示脱敏原生错误与退出码；不以泛化提示代替实际错误，不保存原始 stderr。重试保留原操作元数据；保存结果未知先核对，不能重复生成。

## 后续 Agent 接入要求

1. 先确认官方配置路径、profile 合并顺序、会话身份与可用元数据；明确默认配置和临时会话覆盖的差异。
2. 将适配加入共享解析入口，返回模型、供应商、可支持的显式选项与来源。缺少官方信息时暴露缺口，不创建猜测性回退。
3. 验证原生请求实际使用该快照；登录、全局文件及原始记忆保持不变。检查取消后所属进程回收。
4. 覆盖全局与会话模型不同、多会话精确匹配、无会话时默认来源、显式 Fast/思考级别、配置变化、在途冻结、缺失拒绝和旧环境隔离。
5. 启动、验证、切换、处理与画像分别跑通连续流程；源码测试、真实协议与 Native 展示分别记录，不能互相冒充。

提交必须通过参数 AST lint，以及 `test_generation_parameters`、`test_generation_probe`、`test_generation_handoff`、`test_generation_startup` 和相关 Agent 的协议回归。具体失败累计遵循仓库停止规则，不因换模型、路径或 Agent 重置。

## 本次证据与剩余边界

`test_agent_defaults` 当前4项通过：三桥请求动态读取/在途冻结、缺失拒绝、命名 profile，以及 Codex/TraeX 精确会话优先与显式 Fast 继承。之前三桥真实推理已通过，但其中 Codex 当时只读取全局6.2，不能作为当前会话6.1已通过的证据；最新真实调用与画像入库结果继续记入执行记录。

pi 临时会话覆盖、独立运行的 TraeX 原生后台记忆默认模型问题，不在当前已实现范围内。后续适配必须补相应官方来源与证据后再标记支持。

## 方式互斥及展示防回归

Agent 模型代理（`agent_bridge`）和直连 Provider 允许同时配置，但实际记忆提炼只能二选一：唯一 `active` 引用决定执行，`next` 仅表示待切换候选，不是第二执行者。切换遵循现有排空、验证、提交及失败保留协议；不创建按方式分别的 active。初始化与设置共用 `generationConfiguration`，浏览、编辑或保存草稿不能启用、切换或重发请求。

统一 `generationProfileGroups` 投影：Agent 模型代理以 Agent 身份为主标题、实时模型及显式参数为详情；Provider 以供应商+地址分组、下列各模型。分组不合并配置、认证或修订。UI 方式互斥、默认参数、模型独立编辑及不同地址不混组由 Go 行为回归测试（`generation_presentation_test.go`、`integrations_test.go` 等）保障。现行静态门禁 `sh scripts/devtool.sh lint`（`tools/devtool/lint.go`）包含 `ML008–ML012` 和 `ML018`，覆盖 UI 性能及正式文档路径约束。历史 Python 规则 `ML001–ML003`、`ML006`、`ML007` 随纯 Go 迁移退役。模型参数与超时契约继续由 Go 回归测试守护（`sh scripts/go.sh test ./core/... ./kit/agents/...`）。

最新真实 Codex 调用使用会话6.1/medium/fast并通过；真实画像自动导入完成，官方库重新读取19058字节并匹配文档引用。Native实窗核对两个导入操作与保存文档，以及查看Provider页签时当前执行仍为Agent模型代理。相关执行记录保留失败轮次和历史6.2结果。

2026-11-18 22:29 用户再纠正：Provider与Agent配置在同一个记忆提炼页签，用绑定实际运行方式的单选项/分段控件，禁止以两个浏览配置页签冒充实际选择。切换确认取消时原active及选中状态保持；初始化未启用时只有配置草稿。上述交互不变量由 Go 行为与连续交互回归防回归，覆盖上文及此前报告的“配置视图页签”表述；画像导出任务取消固定 180 秒总截止（由 Go 回归测试守卫），区分输出活动、等待、进程退出和用户停止。
