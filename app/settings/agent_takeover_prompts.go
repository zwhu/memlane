package settings

import "strings"

const agentSetupPrompt = `请帮我在这台 Mac 上配好 Memlane，让我能用已有的记忆库，记录我选中的 Agent 的对话，并按我的选择开启记忆提炼。请在这次会话里直接操作，先检查现状，已完成的步骤直接复用。

先找到本机的 Memlane.app，运行它的 doctor --json。默认命令是 "/Applications/Memlane.app/Contents/MacOS/Memlane" doctor --json。

环境与服务。 先看本地服务是否健康。网关和记忆引擎都已就绪，就直接检查 Agent 连接。服务正在启动就等待，已停止就运行 Memlane 的 start --json，再检查网关和引擎。

若诊断提示缺依赖，检查默认 Python 环境、uv 和 Cognee 的实际版本。Cognee 1.6.7 支持 Python 3.10–3.14。把需要安装或变更的项目一次列给我，确认后用标准工具补齐。安装 Cognee 用 uv pip install "cognee==1.6.7"。沿用我已有的代理或镜像设置。安装后确认 Cognee 版本、能正常导入，并运行 uv pip check。只有在终端能导入 Cognee、而从 Finder 打开的 Memlane 仍报告缺少依赖时，才用该 Python 的 sys.executable 获取绝对路径，并运行 start --python <绝对路径> --json。只有默认环境因缺少 venv、系统限制或依赖冲突而无法安装时，再说明原因，问我是否改用独立环境。若 Memlane 报告随包源码归档或向量模型缺失，请报告具体缺项并检查 App 安装包是否完整。

连接 Agent 和配置提炼。 用 Memlane 发现本机支持的 Agent、现有连接和可用模型。用 generation --json 查看提炼模型。沿用我已选的配置。需要选择时，把「记录哪些 Agent 的对话」和「是否启用提炼、用哪个模型」放在一起问。说明各模型使用已有账号额度、按 API 计费，还是消耗本机算力。我可以稍后配置提炼。

只接入我选中的 Agent。已有正确的 Hook 或扩展就跳过写入。缺少时，通过 Memlane 的 connect 预览并应用改动，保留已有配置和第三方 Hook。遇到冲突或需要手工修改时，先告诉我具体会改哪一项，等我确认。新选的提炼模型先用无敏感内容的样例验证，通过后启用。验证失败时保留当前模型。

验收。 已有有效采集回执的宿主直接标为“已连接”。新接入的宿主如果支持独立新会话，就发一条无敏感测试消息并核对回执。如果需要我信任 Hook、重启宿主或新开会话，就标为“已配置，待验证”，告诉我去哪个应用里做什么。

最后简短列出环境检查结果、服务是否就绪、每个所选 Agent 的连接状态，以及当前启用的提炼模型。某一步卡住时，继续完成其他独立步骤，再报告具体错误和我需要做的下一步。全程保留已有记忆库。使用 Memlane 提供的诊断和认证能力，不读取或展示密钥、令牌和真实对话正文。`

func agentTakeoverBeta2RescuePrompt() string {
	return `帮我安全升级或恢复本机 Memlane（保留原记忆库与已下载组件，零手工删文件）：
【本次要更新/安装】：仅使用已替换的新版 /Applications/Memlane.app、刷新内嵌运行资源 runtime-<新hash> 与方案 C 宿主 Hook（零重新下载已有 Python/Cognee/向量模型）。
【本次要安全清理】：仅通过内置命令清理受管 Cognee 源码目录残留 .pyc/.pyo 与已停用旧版 runtime-*，以及旧版 Memlane 宿主条目。
【严禁清理或修改】：个人记忆库（library/、official-store/、memlane.sqlite3）、migration-backup-* 备份、已下载运行依赖、模型凭据与各宿主原有第三方插件/Hooks/MCP。
执行步骤：
1. 先只读运行：/Applications/Memlane.app/Contents/MacOS/Memlane doctor --json
2. 严格按 blockers 与 next_actions 顺序，先运行对应 repair（如 repair upgrade / repair stale-daemon / repair trae-hooks）与 connect 的 --dry-run --json 给我确认（保留原记忆库、已下载组件和未知回执，严禁手工 rm、不手工改文件、不读凭据）；经我确认后带对应 reviewed-sha / owner-fingerprint 执行 --apply。
3. 完成后运行 /Applications/Memlane.app/Contents/MacOS/Memlane verify --stage setup --expect-runtime-current --json 复验；若返回退出码 11 或 40（需人工核对）或重试 3 次失败，立刻停止并把 human_steps 交给我处理。`
}

func agentTakeoverConnectionTroubleshootPrompt(kind string) string {
	if takeoverAgentName(kind) == "" {
		kind = "<kind>"
	}
	return `帮我排查 Memlane 与本机 Coding Agent 的连接或自动采集问题：
1. 先只读运行：/Applications/Memlane.app/Contents/MacOS/Memlane doctor --include-logs --json
2. 仅通过 next_actions 中的 connect / repair 命令先预览、经我确认再 --apply，不手工编辑宿主配置文件或读取凭据。
3. 完成后运行 verify --stage connection --agent ` + kind + ` --json 核验，若返回退出码 11 请把重启宿主/开启全局 Hooks/新会话验证步骤交给我。`
}

func agentTakeoverInstallCLIPrompt(hostName string) string {
	hostName = strings.TrimSpace(hostName)
	if hostName == "" {
		hostName = "当前 Agent"
	}
	return "我正在使用 " + hostName + "。可以帮我检查本机是否已有 Codex CLI 或 TRAE CLI 吗？Memlane 需要一个可用的 CLI，把会话整理成记忆。如果需要安装，请先提供官方安装来源和预计改动，等我确认后再执行。请勿读取或输出密钥。安装后告诉我如何在 Memlane 中重新检测并完成提炼设置。"
}

func takeoverAgentName(kind string) string {
	switch kind {
	case "trae_ide":
		return "TRAE CN"
	case "codex", "pi", "antigravity", "traex", "claude_code", "cursor", "opencode":
		return connectionName(kind)
	default:
		return ""
	}
}
