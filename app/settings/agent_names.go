package settings

import "strings"

// Agent 展示名唯一事实源：全仓（项目 → 管理、设置、用户画像、原始记录）都应经此处把
// Agent 注册名 / kind / 历史展示名 / 别名收敛为同一个用户可见名称，禁止向用户展示
// `antigravity`、`trae_ide`、`traex` 这类裸标识。
//
// 命名约定：
//   - antigravity（宿主）统一叫「Gemini App」，与「设置 → Agent 连接」一致；
//   - 作为后台提炼引擎时由 AgentCLIName 返回「Antigravity CLI」（同一个 agy CLI）；
//   - trae_ide 叫「TRAE CN」，traex 叫「TRAE CLI」。
type agentNameSpec struct {
	kind    string
	display string
	cli     string
	aliases []string // 已 compact 的小写别名（去除空格、-、_）
}

var agentNameSpecs = []agentNameSpec{
	{kind: "antigravity", display: "Gemini App", cli: "Antigravity CLI", aliases: []string{"antigravity", "agy", "agycli", "antigravitycli", "geminiapp"}},
	{kind: "codex", display: "Codex", cli: "Codex CLI", aliases: []string{"codex", "codexcli"}},
	{kind: "pi", display: "pi", cli: "pi CLI", aliases: []string{"pi", "picli"}},
	{kind: "traex", display: "TRAE CLI", cli: "TRAE CLI", aliases: []string{"traex", "traecli", "trae"}},
	{kind: "trae_ide", display: "TRAE CN", aliases: []string{"traeide", "traecn"}},
	{kind: "claude_code", display: "Claude Code", aliases: []string{"claudecode"}},
	{kind: "cursor", display: "Cursor", aliases: []string{"cursor"}},
	{kind: "opencode", display: "OpenCode", aliases: []string{"opencode"}},
	{kind: "gemini", display: "Gemini", aliases: []string{"gemini"}},
	{kind: "claude", display: "Claude", aliases: []string{"claude"}},
	{kind: "chatgpt", display: "ChatGPT", aliases: []string{"chatgpt"}},
	{kind: "openai", display: "OpenAI", aliases: []string{"openai"}},
	{kind: "grok", display: "Grok", aliases: []string{"grok"}},
	{kind: "deepseek", display: "DeepSeek", aliases: []string{"deepseek"}},
}

var agentNameCompactor = strings.NewReplacer(" ", "", "-", "", "_", "")

func trimAgentNamePrefix(raw string) string {
	raw = strings.TrimSpace(raw)
	raw = strings.TrimPrefix(raw, "本机 ")
	raw = strings.TrimPrefix(raw, "本地 ")
	return strings.TrimSpace(raw)
}

func lookupAgentNameSpec(raw string) (agentNameSpec, bool) {
	compact := agentNameCompactor.Replace(strings.ToLower(trimAgentNamePrefix(raw)))
	if compact == "" {
		return agentNameSpec{}, false
	}
	for _, spec := range agentNameSpecs {
		if compact == agentNameCompactor.Replace(spec.kind) || compact == agentNameCompactor.Replace(strings.ToLower(spec.display)) {
			return spec, true
		}
		for _, alias := range spec.aliases {
			if compact == alias {
				return spec, true
			}
		}
	}
	return agentNameSpec{}, false
}

// AgentKindFromName 把 kind、注册名、历史展示名或别名收敛为规范 kind（如 "TRAE IDE" → "trae_ide"）。
func AgentKindFromName(raw string) (string, bool) {
	spec, ok := lookupAgentNameSpec(raw)
	return spec.kind, ok
}

// AgentLabel 返回全仓统一的 Agent 展示名。已知 Agent 收敛为规范名称；
// 未知名称仅去掉「本机 / 本地」前缀后原样返回，空值返回空串。
func AgentLabel(raw string) string {
	if spec, ok := lookupAgentNameSpec(raw); ok {
		return spec.display
	}
	return trimAgentNamePrefix(raw)
}

// AgentCLIName 返回 Agent 作为后台提炼引擎（CLI）时的名称；无 CLI 引擎的 Agent 返回其展示名。
func AgentCLIName(raw string) string {
	if spec, ok := lookupAgentNameSpec(raw); ok {
		if spec.cli != "" {
			return spec.cli
		}
		return spec.display
	}
	return trimAgentNamePrefix(raw)
}

// AccessAgentLabel 为权限/连接列表里的 Agent 取展示名：依次尝试宿主 kind、Kind、注册名（ID 是不透明标识，可能与别名碰撞，不参与匹配），
// 都不是已知 Agent 时才回落到注册名原文。
func AccessAgentLabel(agent AccessAgent) string {
	candidates := []string{agent.Kind, agent.Name}
	if agent.Installation != nil {
		candidates = append([]string{agent.Installation.HostKind}, candidates...)
	}
	for _, candidate := range candidates {
		if spec, ok := lookupAgentNameSpec(candidate); ok {
			return spec.display
		}
	}
	return firstNonEmptyText(trimAgentNamePrefix(agent.Name), trimAgentNamePrefix(agent.ID), trimAgentNamePrefix(agent.Kind))
}
