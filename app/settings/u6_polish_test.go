package settings

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
)

func TestAgentLabelUnifiesDisplayNames(t *testing.T) {
	cases := map[string]string{
		"antigravity": "Gemini App", "Antigravity": "Gemini App", "agy": "Gemini App", "Agy": "Gemini App",
		"Gemini App": "Gemini App", "本机 antigravity": "Gemini App",
		"trae_ide": "TRAE CN", "trae-ide": "TRAE CN", "TRAE IDE": "TRAE CN", "本机 TRAE IDE": "TRAE CN", "TRAE CN": "TRAE CN",
		"traex": "TRAE CLI", "TraeX": "TRAE CLI", "TRAE CLI": "TRAE CLI",
		"codex": "Codex", "本地 Codex": "Codex", "pi": "pi", "claude_code": "Claude Code", "cursor": "Cursor", "opencode": "OpenCode",
		"Some Custom Agent": "Some Custom Agent", "": "",
	}
	for raw, want := range cases {
		if got := AgentLabel(raw); got != want {
			t.Errorf("AgentLabel(%q) = %q, want %q", raw, got, want)
		}
	}
	for _, raw := range []string{"antigravity", "trae_ide", "traex"} {
		if got := AgentLabel(raw); got == raw {
			t.Errorf("raw agent id %q leaked as display name", raw)
		}
	}
	cli := map[string]string{"antigravity": "Antigravity CLI", "codex": "Codex CLI", "pi": "pi CLI", "traex": "TRAE CLI", "trae_ide": "TRAE CN"}
	for raw, want := range cli {
		if got := AgentCLIName(raw); got != want {
			t.Errorf("AgentCLIName(%q) = %q, want %q", raw, got, want)
		}
	}
	if kind, ok := AgentKindFromName("TRAE IDE"); !ok || kind != "trae_ide" {
		t.Errorf("AgentKindFromName(TRAE IDE) = %q,%v", kind, ok)
	}
	require(t, AgentDisplayName("TraeX") == "TRAE CLI", "legacy AgentDisplayName entry must use the shared names")
	require(t, connectionName("antigravity") == "Gemini App" && connectionName("trae_ide") == "TRAE CN", "connection names diverged from the shared names")
	require(t, generationBridgeLabel("antigravity") == "Antigravity CLI" && generationBridgeLabel("traex") == "TRAE CLI" && generationBridgeLabel("") == "Codex CLI", "engine labels diverged")
	require(t, agentCLIIcon("antigravity") != nil && agentCLIIcon("antigravity") != agentBrandIcon("antigravity"), "Antigravity CLI must use its dedicated CLI icon")
	require(t, agentCLIIcon("agy") == agentCLIIcon("antigravity"), "agy alias must resolve to dedicated Antigravity CLI icon")
	require(t, agentBrandIcon("antigravity") == agentBrandIcon("geminiapp") && AgentBrandIconFor("antigravity", "Gemini App") == agentBrandIcon("antigravity"), "Gemini App host icon must remain brand icon")
	require(t, agentCLIIcon("codex") == agentBrandIcon("codex"), "other CLI icons must fall back to brand icon")
}

func TestAccessAgentLabelPrefersKnownIdentityOverRawName(t *testing.T) {
	cases := []struct {
		agent AccessAgent
		want  string
	}{
		{AccessAgent{ID: "a1", Name: "antigravity"}, "Gemini App"},
		{AccessAgent{ID: "a2", Name: "trae_ide"}, "TRAE CN"},
		{AccessAgent{ID: "a3", Name: "traex"}, "TRAE CLI"},
		{AccessAgent{ID: "a4", Name: "custom-name", Installation: &AgentInstallation{HostKind: "traex"}}, "TRAE CLI"},
		{AccessAgent{ID: "a5", Name: "本机 Codex"}, "Codex"},
		{AccessAgent{ID: "a6", Name: "My Bridge"}, "My Bridge"},
	}
	for _, tc := range cases {
		if got := AccessAgentLabel(tc.agent); got != tc.want {
			t.Errorf("AccessAgentLabel(%+v) = %q, want %q", tc.agent, got, tc.want)
		}
	}
}

func TestProjectQueueProgressSeparatesWaitingFromActive(t *testing.T) {
	waiting := ProjectQueueProgress{Count: 12, Waiting: 12}
	require(t, waiting.BadgeText() == "12 项等待提炼" && waiting.DotState() == "" && waiting.BadgeTone() == "", "waiting-only must not read as in progress:", waiting.BadgeText())
	active := ProjectQueueProgress{Count: 1, Active: 1}
	require(t, active.BadgeText() == "1 项处理中" && active.DotState() == "run" && active.BadgeTone() == "accent", active.BadgeText())
	mixed := ProjectQueueProgress{Count: 3, Active: 1, Waiting: 2}
	require(t, mixed.BadgeText() == "1 项处理中 · 2 项等待", mixed.BadgeText())
	require(t, !strings.Contains(waiting.BadgeText(), "进行中"), "legacy 进行中 copy for queued items")
}

func TestTrayQueueSummarySplitsWaitingAndActive(t *testing.T) {
	a := newTestHost(Config{}, nil)
	p := AccessProject{ID: "p-tray", Name: "TrayProj", Dataset: "ds-tray", Status: "verified"}
	a.ApplyAccessDirectory(AccessDirectory{Revision: 1, Projects: []AccessProject{p}})
	q := a.ProjectQueue(p)
	q.Loaded, q.Next = true, time.Now().Add(time.Hour)
	q.InboxPending, q.InboxProcessing, q.CatalogPublishPending, q.PendingDocumentsCount = 12, 0, 0, 0
	prog := a.TrayQueueSummary().Progress
	require(t, len(prog) == 1 && prog[0].Count == 12 && prog[0].Waiting == 12 && prog[0].Active == 0, "12 queued items must be waiting, not active:", prog)
	q.InboxProcessing, q.CatalogPublishPending, q.PendingDocumentsCount = 1, 1, 2
	prog = a.TrayQueueSummary().Progress
	require(t, len(prog) == 1 && prog[0].Active == 2 && prog[0].Waiting == 14 && prog[0].Count == 16, "unexpected split:", prog)
}

func TestProjectQueueSectionExplainsWaitingVersusActive(t *testing.T) {
	a := newTestHost(Config{}, nil)
	p := AccessProject{ID: "p-note", Name: "NoteProj", Dataset: "ds-note", Status: "verified"}
	a.ApplyAccessDirectory(AccessDirectory{Revision: 1, Projects: []AccessProject{p}})
	q := a.ProjectQueue(p)
	q.Loaded, q.inboxLoaded, q.Next = true, true, time.Now().Add(time.Hour)
	q.InboxPending = 12
	tt := ui.NewTester(func(c *ui.Context) { a.projectQueueSection(c, p) }, 1200, 820)
	tt.Frame()
	assertHasText(t, tt, "有 12 条原始记录等待处理")
	require(t, tt.HasText(queueWaitingVsActiveNote), "waiting-vs-active explanation missing:", tt.Texts())
}

func TestDangerZoneHasNoStaleReattachCopy(t *testing.T) {
	for _, stale := range []string{"重新接回", "选择已有数据组"} {
		for _, src := range []string{"project_access.go", "project_queue.go"} {
			require(t, !fileContains(t, src, stale), src, "still contains stale copy", stale)
		}
	}
}

func TestAgentRowDisabledReason(t *testing.T) {
	require(t, agentRowDisabledReason(true, true, true) == "", "usable row must have no reason")
	require(t, agentRowDisabledReason(true, false, true) == "待登录配置", "detected but not ready")
	require(t, agentRowDisabledReason(true, false, false) == "未检测到 CLI", "not installed")
	require(t, strings.Contains(agentRowDisabledReason(false, true, true), "暂不支持单独配置"), "follow-host reason")
}

func TestAntigravityCLIRowIsSelectableAndConfigurable(t *testing.T) {
	g := GenerationDirectory{Active: &GenerationRef{ID: "existing-codex", Revision: 1},
		AgentBridges: map[string]GenerationProfile{}, AgentDefaults: map[string]AgentModelDefaults{},
		AgentCatalogKinds: []string{"codex", "pi", "traex", "antigravity"}}
	for _, kind := range []string{"codex", "traex", "antigravity"} {
		g.AgentBridges[kind] = GenerationProfile{Mode: "agent_bridge", BridgeKind: kind, Model: "current " + kind}
		g.AgentDefaults[kind] = AgentModelDefaults{Model: "current " + kind}
	}
	// 留一条不可用的 pi（已检测到但未就绪），确保不可用行仍展示原因并保持独立配置/单选 AX 标签。
	g.Profiles = map[string][]GenerationRow{
		"agent-pi": {{Revision: 1, Profile: GenerationProfile{Mode: "agent_bridge", BridgeKind: "pi", Model: "deepseek-flash"}}},
	}
	a := newTestHost(Config{}, nil)
	a.integrations = IntegrationState{Loaded: true, GenerationLoaded: true, Generation: g,
		Connections: ConnectionsDirectory{Connections: []AgentConnection{
			{Kind: "codex", Status: "configured_pending_new_session"},
			{Kind: "pi", Detected: true, Status: "not_connected"},
			{Kind: "antigravity", Detected: true, Status: "configured_pending_new_session"},
		}}}
	a.chooseGenerationSource("agent_bridge")
	tt := ui.NewTester(func(c *ui.Context) { ui.Column(c).Fill().Children(func() { a.generationConfiguration(c) }) }, 1200, 820)
	tt.Frame()
	require(t, tt.HasText("Antigravity CLI"), tt.Texts())
	require(t, !tt.HasText("暂不支持单独配置，跟随宿主设置"), "Antigravity CLI must no longer show unsupported reason:", tt.Texts())
	_, hasAgyConfigure := tt.Find("配置模型：agent-antigravity")
	require(t, hasAgyConfigure, "Antigravity CLI expand toggle missing")
	_, hasCodexConfigure := tt.Find("配置模型：agent-codex")
	require(t, hasCodexConfigure, "Codex row expand toggle missing")
	// 统一单套手风琴交互：行内不重复放「配置」「收起」按钮、单选圆圈或底部「切换」栏。
	_, hasConfigBtn := tt.Find("配置")
	_, hasSwitchBtn := tt.Find("切换")
	_, hasRadio := tt.Find("选择 Antigravity CLI")
	requiref(t, !hasConfigBtn && !hasSwitchBtn && !hasRadio, "redundant row/footer buttons should not appear: %v", tt.Texts())
	// 点击 Antigravity CLI 行直接展开内联配置面板，且不立即切换当前生效模型。
	clickProjectUI(t, tt, "Antigravity CLI")
	tt.Frame()
	_, hasCancelBtn := tt.Find("取消")
	requiref(t, a.integrations.AgentModelPicker.ID == "agent-antigravity" && tt.HasText("验证并启用") && !hasCancelBtn,
		"clicking Antigravity CLI row should open single-CTA inline panel: %v", tt.Texts())
	// 再次点击该行收起面板。
	clickProjectUI(t, tt, "Antigravity CLI")
	tt.Frame()
	requiref(t, a.integrations.AgentModelPicker.ID == "", "clicking open row again should collapse panel")
}

func fileContains(t *testing.T, name, sub string) bool {
	t.Helper()
	raw, err := os.ReadFile(name)
	requireNoErr(t, err)
	return strings.Contains(string(raw), sub)
}
