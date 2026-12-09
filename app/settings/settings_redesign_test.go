package settings

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/api"
)

func settingsFixture() *testHost {
	a := projectUIFixture()
	a.config.ProjectControl = &ProjectControlConfig{}
	a.config.ServiceURL = "http://127.0.0.1:60000"
	a.config.Model = "当前配置的 Codex 模型"
	a.monitor.CompletionStatus = "端点已连接"
	access := "read"
	p := AccessProject{ID: "p", Name: "memlane", Aliases: []string{"/synthetic/memlane"}, Dataset: "ds", Status: "verified", DesiredRevision: 4, Overrides: map[string]ProjectOverride{"agent": {Access: &access}}, Applied: map[string]AccessApplied{"agent": {Status: "verified", Revision: 4}}}
	a.ApplyAccessDirectory(AccessDirectory{CodexConnection: &CodexConnection{Status: "configured_pending_new_session", NewSessions: 2, Home: "/synthetic/codex"}, Revision: 4, Defaults: ProjectPolicy{Access: "maintain", Capture: true, AutoProcess: false}, Agents: []AccessAgent{{ID: "agent", Name: "本机 Codex", Installation: &AgentInstallation{Status: "configured"}}}, Projects: []AccessProject{p, {ID: "same", Name: "另一个项目", Dataset: "other"}}, Bindings: []ProjectBinding{{AgentID: "agent", ProjectID: "p", HostSessionKey: "synthetic-session-0001"}, {AgentID: "agent", ProjectID: "same", HostSessionKey: "do-not-show"}}})
	identity, _, _ := readingIdentityPair(Client{Config: a.client.Config})
	a.access.Queues = map[string]*ProjectQueueState{}
	for _, p := range a.access.Directory.Projects {
		a.access.Queues[identity+"/"+p.ID+"/"+p.Dataset] = &ProjectQueueState{Loaded: true, Next: time.Now().Add(time.Hour)}
	}
	return a
}

func TestProjectSettingsKeepsMessageStatusStableAtTop(t *testing.T) {
	a := settingsFixture()
	p := a.access.Directory.Projects[0]
	q := a.ProjectQueue(p)
	q.Loaded = true

	// Healthy project: 消息与采集状态 stays stably pinned above 项目信息.
	a.OpenProjectManagement("p")
	tt := ui.NewTester(a.View, 1200, 820)
	infoRect, okInfo := tt.Find("项目信息")
	msgRect, okMsg := tt.Find("消息与采集状态")
	requiref(t, !(!okInfo || !okMsg), "expected healthy project sections; info=%v msg=%v", okInfo, okMsg)
	requiref(t, msgRect.Y < infoRect.Y, "healthy project should render 消息与采集状态 (y=%.1f) above 项目信息 (y=%.1f)", msgRect.Y, infoRect.Y)

	// Active alert: 消息与采集状态 remains at the exact top position without jumping.
	q.InboxFailed = 1
	tt.Frame()
	infoRect, okInfo = tt.Find("项目信息")
	msgTitleRect, okMsg := tt.Find("消息与采集状态")
	requiref(t, !(!okInfo || !okMsg), "expected alerted project sections; info=%v msg=%v", okInfo, okMsg)
	requiref(t, msgTitleRect.Y < infoRect.Y, "alerted project should render 消息与采集状态 (y=%.1f) above 项目信息 (y=%.1f)", msgTitleRect.Y, infoRect.Y)
}

func TestProjectPermissionsUIHonorsDefaultsAgentDefaultAccessAndOverrides(t *testing.T) {
	a := settingsFixture()
	read, none, maintain := "read", "none", "maintain"
	dir := AccessDirectory{
		Revision: 10,
		Defaults: ProjectPolicy{Access: "maintain", Capture: true, AutoProcess: true},
		Agents: []AccessAgent{
			{ID: "gemini", Name: "Gemini App", Kind: "gemini", DefaultAccess: "maintain"},
			{ID: "trae-cn", Name: "TRAE IDE", Kind: "trae_ide", DefaultAccess: "none"},
			{ID: "codex", Name: "本机 Codex", Kind: "codex", DefaultAccess: "none"},
			{ID: "pi", Name: "pi", Kind: "pi", DefaultAccess: "maintain"},
			{ID: "claude", Name: "Claude Code", Kind: "claude", DefaultAccess: "none"},
		},
		Projects: []AccessProject{{
			ID: "p", Name: "memlane", Aliases: []string{"/synthetic/memlane"}, Dataset: "ds",
			Status: "verified", DesiredRevision: 10,
			Overrides: map[string]ProjectOverride{
				"codex":  {Access: &read},
				"pi":     {Access: &none},
				"claude": {Access: &maintain},
			},
			Applied: map[string]AccessApplied{
				"gemini":  {Status: "verified", Revision: 10},
				"trae-cn": {Status: "verified", Revision: 10},
				"codex":   {Status: "verified", Revision: 10},
				"pi":      {Status: "verified", Revision: 10},
				"claude":  {Status: "verified", Revision: 10},
			},
		}},
	}
	a.ApplyAccessDirectory(dir)
	a.OpenProjectManagement("p")

	// Render each permission card directly so descriptions and tri-access selections can be verified per agent.
	cases := []struct {
		agent    AccessAgent
		wantDesc string
		wantVal  string
	}{
		// defaults=maintain, agent default_access=maintain, no override -> 读写 (maintain)
		{dir.Agents[0], "读取、写入并维护该项目记忆", "读写"},
		// defaults=maintain, agent default_access=none (TRAE CN), no override -> 不可访问 (none)
		{dir.Agents[1], "禁止访问此项目的记忆与原始记录", "不可访问"},
		// explicit read override beats default_access=none -> 只读
		{dir.Agents[2], "仅允许检索与读取已有记忆，不可写入", "只读"},
		// explicit none override beats default_access=maintain and defaults=maintain -> 不可访问
		{dir.Agents[3], "禁止访问此项目的记忆与原始记录", "不可访问"},
		// explicit maintain override beats default_access=none -> 读写
		{dir.Agents[4], "读取、写入并维护该项目记忆", "读写"},
	}
	p := a.access.Directory.Projects[0]
	for _, tc := range cases {
		t.Run(tc.agent.ID, func(t *testing.T) {
			tt := ui.NewTester(func(c *ui.Context) {
				ui.Column(c).Fill().Padding(16).Children(func() {
					a.projectPermissionCard(c, p, tc.agent)
				})
			}, 900, 180)
			requiref(t, tt.HasText(tc.wantDesc), "agent %s (default_access=%q): missing expected desc %q; texts=%v", tc.agent.ID, tc.agent.DefaultAccess, tc.wantDesc, tt.Texts())
			requiref(t, tt.HasText(tc.wantVal), "agent %s (default_access=%q): missing expected label %q; texts=%v", tc.agent.ID, tc.agent.DefaultAccess, tc.wantVal, tt.Texts())
		})
	}
}

func TestSettingsFourTabsPartitioningAndMessageIsolation(t *testing.T) {
	for _, appearance := range []string{"light", "dark"} {
		t.Run(appearance, func(t *testing.T) {
			a := settingsFixture()
			a.config.ConfigFile = t.TempDir() + "/runtime.json"
			a.setAppearancePreference(appearance)
			a.page = "设置"
			active := GenerationRef{ID: "agent-codex", Revision: 1}
			a.integrations = IntegrationState{
				Loaded:           true,
				GenerationLoaded: true,
				Message:          "已切换到 Codex CLI",
				MessageScope:     "generation",
				Generation: GenerationDirectory{
					Active: &active,
					AgentBridges: map[string]GenerationProfile{
						"codex": {Mode: "agent_bridge", BridgeKind: "codex", Model: "gpt-6.2-sol"},
						"pi":    {Mode: "agent_bridge", BridgeKind: "pi", Model: "deepseek-flash"},
					},
					AgentDefaults: map[string]AgentModelDefaults{
						"codex": {Model: "gpt-6.2-sol", ReasoningEffort: "medium", ServiceTier: "fast"},
						"pi":    {Model: "deepseek-flash", ThinkingLevel: "high"},
					},
					Profiles: map[string][]GenerationRow{
						"agent-codex": {{Revision: 1, Profile: GenerationProfile{Mode: "agent_bridge", BridgeKind: "codex", Model: "gpt-6.2-sol"}}},
						"agent-pi":    {{Revision: 1, Profile: GenerationProfile{Mode: "agent_bridge", BridgeKind: "pi", Model: "deepseek-flash"}}},
						"ollama-1":    {{Revision: 1, Digest: "d1", Profile: GenerationProfile{Mode: "provider", Provider: "ollama", Endpoint: "http://127.0.0.1:11434", Model: "qwen3:4b-instruct"}}},
						"ollama-2":    {{Revision: 1, Digest: "d2", Profile: GenerationProfile{Mode: "provider", Provider: "ollama", Endpoint: "http://127.0.0.1:11434", Model: "qwen3:4b-thinking"}}},
					},
					Validations: map[string]GenerationValidation{
						"v1": {Digest: "d1", Status: "passed", Plain: true, Schema: true, Quality: true},
					},
				},
				Connections: ConnectionsDirectory{Connections: []AgentConnection{
					{ID: "agy", Kind: "antigravity", Detected: true, Status: "configured_pending_new_session", HostVersion: "1.150.1", Profile: "/Users/demo/.gemini/config", Capture: &AgentCaptureState{State: "healthy", LastSavedAt: 1795700000}},
					{ID: "codex", Kind: "codex", Detected: true, Status: "configured_pending_new_session", HostVersion: "26.1120", Profile: "/Users/demo/.codex", Capture: &AgentCaptureState{State: "healthy", LastSavedAt: 1795650000}},
					{ID: "pi", Kind: "pi", Detected: true, Status: "configured_pending_new_session", HostVersion: "0.84.1", Profile: "/Users/demo/.pi/agent", Capture: &AgentCaptureState{State: "waiting_session"}},
				}},
			}

			tt := ui.NewTester(a.View, 1200, 820)
			// Verify exact tab order: Agent 连接 | 记忆提炼 | 服务 | 通用
			var prevX float32 = -1
			for _, tab := range []string{"Agent 连接", "记忆提炼", "服务", "通用"} {
				rect, ok := tt.Find(tab)
				requiref(t, ok, "[%s] missing settings tab %q", appearance, tab)
				requiref(t, rect.X > prevX, "[%s] tab %q out of order: x=%.1f prevX=%.1f", appearance, tab, rect.X, prevX)
				prevX = rect.X
			}

			// Tab 1 (Agent 连接): isolated from generation messages and model configuration, no duplicate heading or onboarding copy.
			requiref(t, !(tt.HasText("已切换到 Codex CLI") || tt.HasText("模型配置") || tt.HasText("qwen3:4b-instruct")), "[%s] Agent 连接 leaked generation state or model config: %v", appearance, tt.Texts())
			requiref(t, !(!tt.HasText("本机编码 Agent") || !tt.HasText("管理本机 Agent 接入，支持自动采集与记忆召回") || !tt.HasText("Gemini App") || !tt.HasText("连接正常") || !tt.HasText("收起步骤")), "[%s] Agent 连接 missing expected heading, subtitle, hosts, healthy badge, or checklist toggle: %v", appearance, tt.Texts())
			requiref(t, !tt.HasText("无需等待此处变绿即可继续后续步骤"), "[%s] Agent 连接 leaked onboarding wizard step copy: %v", appearance, tt.Texts())
			// H1: centered tab bar aligns its left edge with the 680px GroupWrap heading below.
			tabRect, okTab := tt.Find("Agent 连接")
			headRect, okHead := tt.Find("本机编码 Agent")
			requiref(t, okTab && okHead, "[%s] missing tab or group heading rects", appearance)
			if diff := tabRect.X - headRect.X; diff < -8 || diff > 8 {
				t.Fatalf("[%s] H1 axis drift: tab.X=%.1f heading.X=%.1f", appearance, tabRect.X, headRect.X)
			}
			fixtureImage(t, tt, "settings-tab1-agents-"+appearance)

			// Tab 2 (记忆提炼): no stale switched message, no 管理 Agent 与模型 jump row, no 外观/记忆语言.
			clickProjectUI(t, tt, "记忆提炼")
			requiref(t, !(tt.HasText("已切换到 Codex CLI") || tt.HasText("管理 Agent 与模型") || tt.HasText("记忆语言") || tt.HasText("外观模式")), "[%s] 记忆提炼 tab still contains removed or moved items: %v", appearance, tt.Texts())
			fixtureImage(t, tt, "settings-tab2-processing-cli-"+appearance)

			// Switch source to 直接调用模型 API -> merged Provider management right in 记忆提炼.
			clickProjectUI(t, tt, "直接调用模型 API")
			if _, visible := tt.Find("切换"); visible {
				t.Fatalf("[%s] a provider was selected before choosing a model", appearance)
			}
			clickProjectUI(t, tt, "选择模型：ollama-1")
			assertHasText(t, tt, "添加配置", "qwen3:4b-instruct", "qwen3:4b-thinking", "切换", "配置", "删除")
			fixtureImage(t, tt, "settings-tab2-processing-api-"+appearance)

			// Tab 3 (服务): pure service & diagnostics without general settings.
			clickProjectUI(t, tt, "服务")
			requiref(t, !(!tt.HasText("组件状态") || !tt.HasText("诊断")), "[%s] 服务 tab missing core sections: %v", appearance, tt.Texts())
			requiref(t, !(tt.HasText("桌面端运行方式") || tt.HasText("外观与语言")), "[%s] 服务 tab still includes general settings: %v", appearance, tt.Texts())
			fixtureImage(t, tt, "settings-tab3-service-"+appearance)

			// Tab 4 (通用): holds 外观与语言 + 桌面端运行方式, with H2 left-aligned group desc.
			clickProjectUI(t, tt, "通用")
			assertHasText(t, tt, "外观与语言", "外观模式", "记忆语言", "桌面端运行方式", "退出时保持后台运行", "登录时静默启动")
			rtTitle, okT := tt.Find("桌面端运行方式")
			rtDesc, okD := tt.Find("与顶部菜单栏状态面板实时同步")
			requiref(t, okT && okD && rtDesc.X > rtTitle.X && rtDesc.X < rtTitle.X+rtTitle.W+32, "[%s] H2 group desc not left-aligned next to title: title=%+v desc=%+v", appearance, rtTitle, rtDesc)
			fixtureImage(t, tt, "settings-tab4-general-"+appearance)

			a.access.SettingsSection = "Agent 与模型"
			tt.Frame()
			requiref(t, a.access.SettingsSection == "Agent 连接", "retired settings tab reopened as %q", a.access.SettingsSection)
		})
	}
}

func syntheticAccessDirectory() AccessDirectory {
	return AccessDirectory{Revision: 1, Defaults: ProjectPolicy{Access: "maintain", Capture: true, AutoProcess: true}, Agents: []AccessAgent{{ID: "codex", Name: "Codex"}}, Projects: []AccessProject{{ID: "p", Name: "Project", Dataset: "dataset", Aliases: []string{"/synthetic/project"}, Status: "verified", DesiredRevision: 1, Applied: map[string]AccessApplied{"codex": {Status: "verified", Revision: 1}}}}}
}

func TestProjectDiscoveryKeepsReadingAndPolicyChangeInvalidates(t *testing.T) {
	a := newTestHost(Config{ServiceURL: "http://127.0.0.1:18999", Projects: []Project{{ID: "p", Name: "Project", Dataset: "dataset"}}}, nil)
	first := syntheticAccessDirectory()
	a.ApplyAccessDirectory(first)
	initialAuth := a.authVersion
	discovered := syntheticAccessDirectory()
	discovered.Revision = 2
	discovered.Projects = append(discovered.Projects, AccessProject{ID: "new", Name: "New", Dataset: "new-dataset", Status: "verified", DesiredRevision: 2})
	a.ApplyAccessDirectory(discovered)
	require(t, len(a.config.Projects) == 2 && a.config.Projects[0].Dataset == "dataset" && a.config.Projects[1].Dataset == "new-dataset", "project discovery did not preserve associations")
	a.ApplyAccessDirectory(discovered)
	require(t, a.authVersion == initialAuth, "unchanged permissions invalidated reading")
	changed := syntheticAccessDirectory()
	changed.Revision = 3
	changed.Defaults.Access = "none"
	changed.Projects[0].DesiredRevision = 3
	a.ApplyAccessDirectory(changed)
	require(t, a.authVersion == initialAuth+1, "changed permissions did not invalidate reading")

}

func TestProjectPolicyExplicitFalseAndUnconfirmedStatus(t *testing.T) {
	no := false
	none := "none"
	actual := (ProjectOverride{Access: &none, Capture: &no}).Effective(ProjectPolicy{Access: "maintain", Capture: true, AutoProcess: true})
	require(t, !(actual.Capture || actual.Access != "none" || !actual.AutoProcess), "explicit false was treated as inheritance")
	p := syntheticAccessDirectory().Projects[0]
	require(t, p.SyncLabel() == "已生效", p.SyncLabel())
	if p.SyncLabel(AccessAgent{ID: "new-agent"}) == "已生效" {
		t.Fatal("missing principal receipt was displayed as Effective")
	}
	p.Applied["codex"] = AccessApplied{Status: "verified", Revision: 0}
	require(t, p.SyncLabel() != "已生效", "accepted configuration mistaken for Effective ACL")
}

func TestProjectDirectoryFailureKeepsCatalog(t *testing.T) {
	var recovered atomic.Bool
	server := newTestHTTP(func(w http.ResponseWriter, r *http.Request) {
		if !recovered.Load() {
			w.WriteHeader(503)
			return
		}
		_ = writeJSON(w, syntheticAccessDirectory())
	})

	token := filepath.Join(t.TempDir(), "control.token")
	_ = os.WriteFile(token, []byte(strings.Repeat("m", 40)), 0600)
	a := newTestHost(Config{ServiceURL: "http://127.0.0.1:18999", ProjectControl: &ProjectControlConfig{URL: server.URL, ManagementTokenFile: token}}, nil)
	a.client.HTTP = server.client
	a.ApplyAccessDirectory(syntheticAccessDirectory())
	updates := make(chan func(), 10)
	a.dispatch = func(fn func()) { updates <- fn }
	a.access.Message = "原保存结果待核对"
	a.RefreshProjectDirectory()
	drainReading(t, updates, func() bool { return !a.access.Loading })
	require(t, !(len(a.config.Projects) != 1 || !a.access.Loaded || a.access.DirectoryError == ""), "failed refresh cleared known project")
	require(t, !(time.Until(a.access.Next) > 16*time.Second || time.Until(a.access.Next) < 0), "unbounded directory retry")
	recovered.Store(true)
	a.RefreshProjectDirectory()
	drainReading(t, updates, func() bool { return !a.access.Loading })
	require(t, !(a.access.DirectoryError != "" || a.access.Message != "原保存结果待核对"), "recovery kept an obsolete directory error or lost an unknown write result")
}

func TestProjectControlConflictMessagesPreserveSafeCodesAndPhases(t *testing.T) {
	token := strings.Repeat("m", 40)
	for _, tc := range []struct {
		code, phase, hint string
	}{
		{"revision_conflict", "pre_mutation", "设置已被其他窗口或命令行更新，请刷新后再试"},
		{"reviewed_preview_required", "pre_mutation", "接入预览已过期，请重新预览确认后再继续"},
		{"host_configuration_changed", "pre_mutation", "宿主配置文件已变化，请刷新后核对"},
		{"host_configuration_changed", "post_mutation", "写入后检测到宿主配置文件变化，需人工核对"},
		{"codex_configuration_changed", "pre_mutation", "Codex 配置已变动，请刷新后核对"},
		{"trae_ide_hook_changed_requires_review", "", "TRAE CN Hooks 配置与记录不一致，请使用「一键修复 TRAE Hooks」或核对连接"},
		{"trae_ide_unsupported_hook_events", "", "TRAE CN Hooks 包含旧版不兼容事件，请点击「一键修复 TRAE Hooks」"},
		{"connection_operation_ambiguous_requires_review", "post_mutation", "该次历史连接操作存在写入风险，需人工核对后处理"},
		{"host_executable_changed", "", "Agent 应用版本已更新，请点击「核对连接」确认"},
		{"project_workspace_conflict", "", "该项目目录已关联到其他项目，请检查目录后重试"},
		{"project_binding_conflict", "", "该项目目录已关联到其他项目，请检查目录后重试"},
		{"project_already_exists", "", "同名项目已存在，请更换名称后重试"},
		{"dataset_already_linked", "", "该记忆库已关联到其他项目，请刷新后核对"},
		{"new_conflict", "pre_mutation", "操作在写入前已拦截，请刷新核对原操作"},
		{"new_conflict", "post_mutation", "写入后状态待核对，请人工核对原操作"},
		{"new_conflict", "", "操作存在冲突，请刷新核对原操作"},
		{"", "", "设置已变化或存在冲突，请刷新核对原操作"},
	} {
		t.Run(tc.code+"/"+tc.phase, func(t *testing.T) {
			transport := queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusConflict)
				writeJSON(w, map[string]string{"code": tc.code, "error": "untrusted raw text /" + token, "phase": tc.phase})
			})
			tokenFile := filepath.Join(t.TempDir(), "token")
			requireNoErr(t, os.WriteFile(tokenFile, []byte(token), 0600))
			client := ProjectControlClient{HTTP: &http.Client{Transport: transport}, Config: ProjectControlConfig{URL: coldStartTestURL, ManagementTokenFile: tokenFile}}
			err := client.RequestWithHeaders(context.Background(), http.MethodPost, "/api/projects", nil, nil, nil, 0)
			response, ok := err.(*ControlResponseError)
			want := tc.hint
			if tc.code != "" {
				want += "（" + tc.code + "）"
			}
			requiref(t, !(!ok || response.Code != tc.code || response.Phase != tc.phase || response.Error() != want || ControlUserError(err) != want), "unexpected control conflict %+v, want %q", err, want)
		})
	}
	if code, phase := api.ParseControlError([]byte(`{"error":"`+token+`","phase":"`+token+`"}`), token); code != "" || phase != "" {
		t.Fatal("identifier-shaped credential escaped sanitization")
	}
	if code, phase := api.ParseControlError([]byte(`{"error":"server_conflict","phase":"post_mutation"}`), token); code != "server_conflict" || phase != "post_mutation" {
		t.Fatal("error field was not accepted as a fallback")
	}
	if code, phase := api.ParseControlError([]byte(`{"error":{"code":"bridge_inactive","message":"bridge_inactive","type":"completion_error"}}`), token); code != "bridge_inactive" || phase != "" {
		t.Fatalf("nested completion error code = (%q, %q), want (bridge_inactive, \"\")", code, phase)
	}
	for _, empty := range [][]byte{nil, []byte(""), []byte(`{"error":null}`)} {
		if code, phase := api.ParseControlError(empty, token); code != "" || phase != "" {
			t.Fatalf("api.ParseControlError(%q) = (%q, %q), want empty", string(empty), code, phase)
		}
	}
}

func TestEffectiveForAgentMatchesDomainACLSemantics(t *testing.T) {
	defaultsMaintain := ProjectPolicy{Access: "maintain", Capture: true, AutoProcess: true}
	defaultsNone := ProjectPolicy{Access: "none", Capture: false, AutoProcess: false}
	none, read, maintain := "none", "read", "maintain"
	captureFalse := false

	// 1. defaults=maintain, agent default_access=maintain, no override -> maintain.
	got := (ProjectOverride{}).EffectiveForAgent(defaultsMaintain, "maintain")
	requiref(t, !(got.Access != "maintain" || !got.Capture || !got.AutoProcess), "maintain agent without override should inherit maintain defaults, got %+v", got)

	// 2. defaults=maintain, agent default_access=none (e.g. TRAE CN / newly connected), no override -> none.
	got = (ProjectOverride{}).EffectiveForAgent(defaultsMaintain, "none")
	requiref(t, !(got.Access != "none" || !got.Capture || !got.AutoProcess), "none default_access agent without override must resolve to none, got %+v", got)

	// 3. Explicit overrides (none / read / maintain) always win over both defaults and agent.DefaultAccess.
	for _, tc := range []struct {
		name         string
		defaults     ProjectPolicy
		agentDefault string
		override     ProjectOverride
		wantAccess   string
		wantCapture  bool
	}{
		{"override read over none agent", defaultsMaintain, "none", ProjectOverride{Access: &read}, "read", true},
		{"override maintain over none agent and none defaults", defaultsNone, "none", ProjectOverride{Access: &maintain}, "maintain", false},
		{"override none over maintain agent and maintain defaults", defaultsMaintain, "maintain", ProjectOverride{Access: &none, Capture: &captureFalse}, "none", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			actual := tc.override.EffectiveForAgent(tc.defaults, tc.agentDefault)
			requiref(t, !(actual.Access != tc.wantAccess || actual.Capture != tc.wantCapture), "got %+v, want access=%q capture=%v", actual, tc.wantAccess, tc.wantCapture)
		})
	}

	// 4. Protected project forces defaults to none unless explicitly overridden.
	protected := AccessProject{ID: "profiles", Name: "ml-user-profiles"}
	if eff := protected.EffectivePolicy(defaultsMaintain, AccessAgent{ID: "gemini", DefaultAccess: "maintain"}); eff.Access != "none" || eff.Capture || eff.AutoProcess {
		t.Fatalf("protected project leaked defaults: %+v", eff)
	}
	protected.Overrides = map[string]ProjectOverride{"gemini": {Access: &read}}
	if eff := protected.EffectivePolicy(defaultsMaintain, AccessAgent{ID: "gemini", DefaultAccess: "maintain"}); eff.Access != "read" {
		t.Fatalf("explicit override on protected project did not win: %+v", eff)
	}

	// 5. Common knowledge collapses any non-none effective access to read, honoring defaults and agent.DefaultAccess.
	common := AccessProject{
		ID: "common-1",
		Overrides: map[string]ProjectOverride{
			"override-none": {Access: &none},
			"override-read": {Access: &read},
		},
	}
	if got := CommonAgentAccessForAgent(common, defaultsMaintain, AccessAgent{ID: "gemini", DefaultAccess: "maintain"}); got != "read" {
		t.Fatalf("common maintain default + maintain agent = %q, want read", got)
	}
	if got := CommonAgentAccessForAgent(common, defaultsMaintain, AccessAgent{ID: "trae-cn", DefaultAccess: "none"}); got != "none" {
		t.Fatalf("common maintain default + none agent = %q, want none", got)
	}
	if got := CommonAgentAccessForAgent(common, defaultsNone, AccessAgent{ID: "gemini", DefaultAccess: "maintain"}); got != "none" {
		t.Fatalf("common none default + maintain agent = %q, want none", got)
	}
	if got := CommonAgentAccessForAgent(common, defaultsMaintain, AccessAgent{ID: "override-none", DefaultAccess: "maintain"}); got != "none" {
		t.Fatalf("common explicit none override = %q, want none", got)
	}
	if got := CommonAgentAccessForAgent(common, defaultsNone, AccessAgent{ID: "override-read", DefaultAccess: "none"}); got != "read" {
		t.Fatalf("common explicit read override = %q, want read", got)
	}
}

func TestProjectCheckboxPreservesCaptureAndConfirmsUnknownWithoutRetry(t *testing.T) {
	a := settingsFixture()
	var directory AccessDirectory
	// Decode into a zero value so slices and nested maps cannot alias UI state.
	encoded, _ := json.Marshal(a.access.Directory)
	json.Unmarshal(encoded, &directory)
	capture, process := false, true
	override := directory.Projects[0].Overrides["agent"]
	override.Capture, override.AutoProcess = &capture, &process
	directory.Projects[0].Overrides["agent"] = override
	var writes atomic.Int32
	var fail atomic.Bool
	var lastFields map[string]any
	var fixtureLock sync.Mutex
	transport := queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
		fixtureLock.Lock()
		defer fixtureLock.Unlock()
		if r.Method == "PUT" {
			writes.Add(1)
			var input struct {
				Revision int64          `json:"expected_revision"`
				Agent    string         `json:"agent_id"`
				Fields   map[string]any `json:"fields"`
			}
			json.NewDecoder(r.Body).Decode(&input)
			check(t, !(r.URL.Path != "/api/projects/p/overrides" || input.Agent != "agent" || input.Revision != directory.Revision || len(input.Fields) != 1), "wrong target, stale revision or unrelated fields written")
			value, ok := input.Fields["access"].(string)
			if !ok {
				t.Error("access update is missing")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if fail.Load() {
				w.WriteHeader(500)
				return
			}
			lastFields = input.Fields
			o := directory.Projects[0].Overrides["agent"]
			o.Access = &value
			directory.Projects[0].Overrides["agent"] = o
			directory.Revision++
			directory.Projects[0].DesiredRevision = directory.Revision
			directory.Projects[0].Applied["agent"] = AccessApplied{Status: "verified", Revision: directory.Revision}
		}
		writeJSON(w, directory)
	})
	token := filepath.Join(t.TempDir(), "control.token")
	os.WriteFile(token, []byte(strings.Repeat("m", 40)), 0600)
	a.config.ProjectControl = &ProjectControlConfig{URL: coldStartTestURL, ManagementTokenFile: token}
	a.client.HTTP = &http.Client{Transport: transport}
	updates := make(chan func(), 20)
	a.dispatch = func(fn func()) { updates <- fn }
	a.page = "设置"
	a.access.OpenProject = "p"
	tt := ui.NewTester(a.View, 1200, 820)
	require(t, tt.HasText("只读"), "missing initial tri-access value")
	for _, nextVal := range []string{"none", "read", "maintain"} {
		a.saveAccessOverride("p", "agent", nextVal)
		drainAndFrame(t, tt, updates, func() bool { return !a.access.Busy })
		require(t, a.access.AccessErrors["p/agent"] == "", "confirmed change left error")
	}
	fixtureLock.Lock()
	policy := directory.Projects[0].Overrides["agent"].Effective(directory.Defaults)
	valid := writes.Load() == 3 && lastFields["access"] == "maintain" && policy.Access == "maintain" && !policy.Capture && policy.AutoProcess
	fixtureLock.Unlock()
	require(t, !(!valid || !tt.HasText("读写")), "access update changed an independent capture or processing setting")
	fail.Store(true)
	a.saveAccessOverride("p", "agent", "read")
	drainAndFrame(t, tt, updates, func() bool { return !a.access.Busy })
	require(t, a.access.AccessErrors["p/agent"] != "", "failed write did not record inline error")
	fail.Store(false)
	a.saveAccessOverride("p", "agent", "read")
	drainAndFrame(t, tt, updates, func() bool { return !a.access.Busy })
	require(t, a.access.AccessErrors["p/agent"] == "" && writes.Load() == 5, "direct retry did not succeed and clear inline error")
}

func TestSameNameProjectsHaveDistinctChoicesAndNeverShareSearchScope(t *testing.T) {
	projects := []Project{{ID: "one", Name: "same", Path: "/work/one/same", Dataset: "data-one"}, {ID: "two", Name: "same", Path: "/work/two/same", Dataset: "data-two"}, {ID: "all", Name: "全部项目", Path: "/work/all", Dataset: "data-all"}}
	labels := ProjectLabels(projects)
	requiref(t, !(labels[0] != "same · one" || labels[1] != "same · two" || labels[2] == "全部项目"), "ambiguous choices: %v", labels)
}

func TestToolEvidenceSettingsDoNotInvalidateReadingPermissions(t *testing.T) {
	a := AccessDirectory{Projects: []AccessProject{{ID: "p"}}}
	b := AccessDirectory{ToolEvidence: ToolEvidenceSettings{GlobalEnabled: true}, Projects: []AccessProject{{ID: "p", ToolEvidence: ToolEvidenceSettings{Effective: true}}}}
	require(t, !(accessPolicyChanged(a, b)), "tool evidence preference invalidated reading policy")
}

func TestToolEvidenceGlobalProjectSettingsAndCostConfirmation(t *testing.T) {
	a := projectUIFixture()
	a.access.Loaded = true
	p := AccessProject{ID: "p", Name: "项目", ToolEvidence: ToolEvidenceSettings{Source: "global"}}
	const projectDisabled = "关闭后，新的自动工具轨迹不再保存。已归档轨迹仍可查看。"
	const projectEnabled = "开启后，仅保存可参与提炼的工具轨迹。提炼会消耗较多 LLM Token。"
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Padding(24).Gap(20).Children(func() { a.globalToolEvidenceSettings(c); a.projectToolEvidenceSettings(c, p) })
	}, 1200, 820)
	assertHasText(t, tt, "工具轨迹提炼", "工具轨迹参与会话提炼", "跟随全局", "开启", "关闭", projectDisabled)
	require(t, !tt.HasText("工具轨迹与图谱"), "retired tool graph heading should not be shown")
	const enabled = "开启后，仅保存可参与提炼的工具轨迹。提炼会消耗较多 LLM Token。项目可单独设置。"
	const disabled = "关闭后，新的自动工具轨迹不再保存。已归档轨迹仍可查看。"
	require(t, tt.HasText(disabled), "global policy does not explain automatic tool recording when disabled")
	a.access.Directory.ToolEvidence.GlobalEnabled = true
	p.ToolEvidence.Effective = true
	tt.Frame()
	require(t, !(!tt.HasText(enabled) || tt.HasText(disabled)), "global policy does not reflect enabled tool evidence")
	require(t, !(!tt.HasText(projectEnabled) || tt.HasText(projectDisabled)), "project policy does not reflect enabled tool evidence")
	a.access.Message = "设置已保存"
	tt.Frame()
	require(t, tt.HasText("已保存；关闭后会立即停止未提炼工具轨迹参与提炼，开启仅适用于以后接收的新轨迹。"), "saved policy does not explain the effect on existing records")
	a.access.Message = ""
	tt.Frame()
	fixtureImage(t, tt, "tool-evidence-settings")
}
