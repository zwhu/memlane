# Memlane 真实缺陷复盘合集

按日期倒序收录已证根因并完成修复的真实缺陷复盘，保留完整复现条件、提交号、验证证据与未覆盖边界，供工程防复发与回归核对。新缺陷按[问题复盘模板](templates/incident-template.md)记录并按日期倒序追加至本文顶部；运行包误清理专项事故仍保留在 [运行包误清理复盘](runtime-package-cleanup-incident-20261111.md)。

---

## 2026-11-30 项目管理页核对提炼结果时超时

核对提炼回执和重新投递共用一个入口，只读核对也等待长提炼的数据集锁。10 秒后引擎超时，网关将其包装成存储错误，管理页在两个区块重复显示。此前用单条 API 恢复原问答，漏验了项目管理页的按钮。修复拆分两种操作，按原尝试记录核对结果。日常窗口在同项目提炼已运行 130.6 秒时完成核对，22 条原文、保存回执和原尝试均保留。[根因、证据边界与实窗验收](project-extraction-reconcile-timeout-20261130.md)

---

## 2026-11-30 Codex 压缩上下文前报告 Memlane hook 输出无效

使用 Codex CLI 0.172.0 的 app-server 发起压缩，同一个已信任的 Memlane `PreCompact` hook 在召回有内容时被宿主标为 `failed`，提示 `hook returned invalid PreCompact hook JSON output`。召回为空时返回 `{}`，宿主将 hook 标为 `completed`。两次命令均以状态码 0 退出且没有标准错误。

**当时为什么会引入。** 11 月 26 日的提交 `4fc4ae7a` 希望在压缩对话时保住当前会话的工作状态。此前 `recall()` 给 Codex 返回上下文时，事件名写死为 `UserPromptSubmit`。这次改动把事件名改为参数，又把 `PreCompact` 接到同一个函数上，给召回文本加上 `Memlane Memory Anchor` 标题。这个实现隐含了一个假设：换掉事件名，同一份上下文输出就能在压缩前使用。Codex 按事件校验字段，`UserPromptSubmit` 支持的 `additionalContext` 在 `PreCompact` 上会被拒收。

**当时为什么没发现。** 同一提交新增的 `TestPreCompactAnchor` 用模拟网关返回一段记忆，随后用 Memlane 自己定义的 Go 结构解析标准输出，并要求事件名、记忆标题和正文匹配。错误的协议格式恰好满足了这些断言。空结果用例返回 `{}`，也暴露不了问题。这组测试缺少有记忆时由 Codex 自己解析输出的那一步。

**修复。** Codex 的 `PreCompact` 现在直接返回 `{}` 并跳过召回。压缩后从 `SessionStart(source=compact)` 恢复上下文，TRAE X 仍可在 `PreCompact` 返回记忆锚点。

命令输出的回归断言覆盖网关可返回记忆和返回空结果两种情况，均要求 `{}` 且零网关请求。在本机 Codex 0.172.0 上使用测试召回端点和模型端点走完对话、手动压缩和继续对话，两种情况下宿主均将 `PreCompact` 标为 `completed`，每次只在压缩后发出一次 `compact_restore` 请求。有记忆时，下一次模型请求携带了测试文本。[Codex Hooks](https://developers.openai.com/codex/hooks/#precompact) · [Hook 适配](../../core/hooks/adapter.go) · [回归用例](../../core/hooks/adapter_test.go)

---

## 2026-11-30 切换提炼模型成功后，设置页仍显示正在确认

日常库记录了从 Codex CLI 切到 TRAE CLI 的同一笔操作。02:56:15 发起，03:01:40 网关提交成功，当前模型为 TRAE CLI。03:12 的设置页截图仍显示「正在确认使用的模型」，服务恢复后顶部暂停横幅已消失。

桌面第一次读到结果未知时就结束本轮轮询。前台定时刷新会更新服务状态，却不再查询原切换操作。重新打开设置会读取当前模型，旧的待核对操作仍可能留在桌面。因此同一页能同时显示已勾选的新模型和过期的确认标签。

修复后，窗口在前台时会用原操作 ID 定期查询回执，并重新读取当前模型。只有两项读取都成功且结果已确定才清理待核对记录。回归用例让网关先返回未知，再让同一操作成功，分别覆盖保持窗口打开和重开后恢复两种情况，并检查整个过程只发起一次切换。异步操作的验收需要跨过首次未知响应，观察原窗口自行进入终态。[交接状态处理](../../app/settings/generation_handoff.go) · [回归用例](../../app/settings/generation_presentation_test.go)

---

## 2026-11-24 登录时静默启动仍弹出主窗口

### 复现

2026-11-24 在 macOS 26.6.2 arm64 UTM 客体上验证公开发布包 `v0.1.0-beta.1`。客体沿用已完成首装的测试库。打开「登录时静默启动」后，macOS 成功登记正式版登录项。重启前关闭 Memlane 主窗口并保持系统的「登录时重新打开窗口」关闭。

两次冷登录后，正式版均自动显示主窗口。首轮登录后约 1 分钟，Cognee、Agent 模型代理及接入网关项目目录均返回 HTTP 200。

### 已确认根因

MyGo v0.7.4 在 `applicationWillFinishLaunching` 内读取并缓存登录启动标记。UTM 中，同版本的独立诊断应用在该回调里读到的 `currentAppleEvent` 为空。到应用就绪时，系统已经送达 `kAEOpenApplication`，其中 `prdt` 的值为 `lgit`，但 `WasOpenedAtLogin()` 仍返回缓存的 `false`。探针记录到窗口由就绪回调显示，未收到重新打开窗口回调。[Apple 登录标记说明](https://developer.apple.com/documentation/coreservices/1556410-launch_apple_event_constants/keyaelaunchedasloginitem)

Memlane 的启动回调（原 `cmd/memlane-app/main.go`，现位于 [cmd/memlane/app.go](../../cmd/memlane/app.go)）原先仅依据该返回值决定是否显示主窗口，因此把本次登录启动当作普通打开。

### 修复与验收

- **修复实现**：新增 [login_launch_darwin.go](../../cmd/memlane/login_launch_darwin.go)，在 `OnReady` 阶段经 `NSAppleEventManager.sharedAppleEventManager.currentAppleEvent` 读取 `kAEOpenApplication` 的 `prdt`/`lgit` 登录项标记；在 [app.go](../../cmd/memlane/app.go) 结合 `mygo.App.WasOpenedAtLogin()` 判定登录静默启动，保持主窗口隐藏并同步启动隐藏态托盘按需/低频状态刷新与托盘弹层自适应高度（提交 `a85fce2`、`fe53407`）。
- **UTM 实机复验（通过）**：2026-11-24 在 macOS 26.6.2 arm64 UTM 客体安装 `v0.1.0-beta.2` 候选包（提交 `01202d2`），确认「登录时静默启动」开启且系统「登录时重新打开窗口」关闭后执行人工冷重启并重新登录。复验确认冷登录后主窗口保持隐藏，后台服务正常启动，菜单栏托盘与点击 Dock / 手动打开均可正常唤起主窗口。

---

## 2026-11-22 用户画像误计为项目待提炼

### 现象与根因

2026-11-22，日常库托盘把 `ml-user-profiles` 显示为「5 项进行中」。项目消息接口返回 5 项待提炼文档，类型均为 `user_profile`。Cognee 记录了 5 次成功保存，没有对应的提炼活动，5 份原文均可读取。

项目消息汇总将未完成 `cognify_pipeline` 的文档作为待提炼候选。画像的完成条件是保存原文并核对文档身份。SQLite 投影和官方 HTTP 回退都漏掉了这一文档类型，托盘把接口返回的文档逐项计为进行中。

### 修复与验证

修复在项目消息汇总共用画像文档的排除规则。两条接口回归测试在修复前均因误计画像而失败，修复后通过，同时仍返回普通待提炼文档。日常库只读集成验证覆盖两条路径，画像待提炼计数从 5 降为 0，5 份原文仍可读取。画像保存、读取权限和存量数据无需变更。

受控重启后，日常网关实测画像待提炼为 0，原文仍可读取 5/5，主项目返回 660 条知识。Native 主窗显示服务已连接，能打开 Codex 用户画像。macOS 菜单栏弹层未能通过辅助功能访问，托盘实窗待复核。

首次重启使用了系统默认 Python 3.9，在模型代理启动预检中缺少 `tomllib`。改用日常配置指定的 Python 3.12 后启动成功，模型与库配置未改动。首次启动失败属于环境问题，未进入本缺陷的验收步骤。

---

## 2026-11-22 Codex 代理提前结束可重试的断流

### 现象与证据

2026-11-22 的一次项目提炼中，模型代理累计记录 49 次 `codex_stream_disconnected`，Cognee 收到 HTTP 502。历史日志记录了请求和安全错误码，未采集 Codex 的 `willRetry` 标记。具体哪些历史调用被提前结束，以及断流的网络原因，仍无法确认。

Codex CLI 0.171.0 生成的 App Server 协议定义 `ErrorNotification.willRetry`。修复前，本地代理收到回合内的任意 `error` 通知就结束进程。仿真 App Server 先发出带 `willRetry=true` 的断流通知，随后在同一回合返回有效结果，现有 HTTP 入口仍返回 502，稳定复现了缺陷。

### 修复与回归

代理核对可重试通知的线程和回合身份。Codex 明确宣布将重试时，代理丢弃中断尝试留下的最终结果，继续等待同一次回合的结束事件。空闲超时、取消和进程回收使用原有路径。通知日志记录本地请求 ID、固定错误码及布尔值 `will_retry`。

回归从本地 HTTP 入口验证两种事件顺序，覆盖已收到回合应答和先收到 `turn/started`。旧版两种都返回 502，修复后均在同一次请求中返回一份通过校验的 200 结果。独立用例验证最终失败、不可重试通知、错配的回合 ID 和重试后空闲超时。测试回收仿真子进程，并检查诊断不包含供应方错误正文。Codex 代理、模型参数、探针、热切换、启动和提醒相关共 84 项回归通过，仓库静态门禁通过。

日常服务仍需加载新版本。此次重放使用仿真 App Server，生产自然断流的恢复效果待实测。
