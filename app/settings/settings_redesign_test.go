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
	kitui "github.com/zwhu/memlane/kit/ui"
)

func settingsFixture() *testHost {
	a := projectUIFixture()
	a.config.ProjectControl = &ProjectControlConfig{}
	a.config.ServiceURL = "http://127.0.0.1:60000"
	a.config.Model = "当前配置的 Codex 模型"
	a.monitor.CompletionStatus = "端点已连接（登录状态以实际请求为准）"
	access := "read"
	p := AccessProject{ID: "p", Name: "memlane", Aliases: []string{"/synthetic/memlane"}, Dataset: "ds", Status: "verified", DesiredRevision: 4, Overrides: map[string]ProjectOverride{"agent": {Access: &access}}, Applied: map[string]AccessApplied{"agent": {Status: "verified", Revision: 4}}}
	a.ApplyAccessDirectory(AccessDirectory{CodexConnection: &CodexConnection{Status: "configured_pending_new_session", NewSessions: 2, Home: "/synthetic/codex"}, Revision: 4, Defaults: ProjectPolicy{Access: "maintain", Capture: true, AutoProcess: false}, Agents: []AccessAgent{{ID: "agent", Name: "本机 Codex", Installation: &AgentInstallation{Status: "configured"}}}, Projects: []AccessProject{p, {ID: "same", Name: "另一个项目", Dataset: "other"}}, Bindings: []ProjectBinding{{AgentID: "agent", ProjectID: "p", HostSessionKey: "synthetic-session-0001"}, {AgentID: "agent", ProjectID: "same", HostSessionKey: "do-not-show"}}})
	identity, _ := readingIdentity(Client{Config: a.client.Config})
	a.access.Queues = map[string]*ProjectQueueState{}
	for _, p := range a.access.Directory.Projects {
		a.access.Queues[identity+"/"+p.ID+"/"+p.Dataset] = &ProjectQueueState{Loaded: true, Next: time.Now().Add(time.Hour)}
	}
	return a
}

func TestProjectSettingsKeepsMessageStatusStableAtTop(t *testing.T) {
	a := settingsFixture()
	p := a.access.Directory.Projects[0]
	q := a.projectQueueStateFor(p)
	q.Loaded = true

	// Healthy project: 消息与采集状态 stays stably pinned above 项目信息.
	a.OpenProjectManagement("p")
	tt := ui.NewTester(a.View, 1200, 820)
	infoRect, okInfo := tt.Find("项目信息")
	msgRect, okMsg := tt.Find("消息与采集状态")
	if !okInfo || !okMsg {
		t.Fatalf("expected healthy project sections; info=%v msg=%v", okInfo, okMsg)
	}
	if msgRect.Y >= infoRect.Y {
		t.Fatalf("healthy project should render 消息与采集状态 (y=%.1f) above 项目信息 (y=%.1f)", msgRect.Y, infoRect.Y)
	}

	// Active alert: 消息与采集状态 remains at the exact top position without jumping.
	q.InboxFailed = 1
	tt.Frame()
	infoRect, okInfo = tt.Find("项目信息")
	msgTitleRect, okMsg := tt.Find("消息与采集状态")
	if !okInfo || !okMsg {
		t.Fatalf("expected alerted project sections; info=%v msg=%v", okInfo, okMsg)
	}
	if msgTitleRect.Y >= infoRect.Y {
		t.Fatalf("alerted project should render 消息与采集状态 (y=%.1f) above 项目信息 (y=%.1f)", msgTitleRect.Y, infoRect.Y)
	}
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
			if !tt.HasText(tc.wantDesc) {
				t.Fatalf("agent %s (default_access=%q): missing expected desc %q; texts=%v", tc.agent.ID, tc.agent.DefaultAccess, tc.wantDesc, tt.Texts())
			}
			if !tt.HasText(tc.wantVal) {
				t.Fatalf("agent %s (default_access=%q): missing expected label %q; texts=%v", tc.agent.ID, tc.agent.DefaultAccess, tc.wantVal, tt.Texts())
			}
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
					HandoffAvailable: true,
					Active:           &active,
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
			// Verify exact tab order: 记忆提炼 | Agent 连接 | 服务 | 通用
			var prevX float32 = -1
			for _, tab := range []string{"记忆提炼", "Agent 连接", "服务", "通用"} {
				rect, ok := tt.Find(tab)
				if !ok {
					t.Fatalf("[%s] missing settings tab %q", appearance, tab)
				}
				if rect.X <= prevX {
					t.Fatalf("[%s] tab %q out of order: x=%.1f prevX=%.1f", appearance, tab, rect.X, prevX)
				}
				prevX = rect.X
			}

			// Tab 1 (记忆提炼): no stale switched message, no 管理 Agent 与模型 jump row, no 外观/记忆语言.
			if tt.HasText("已切换到 Codex CLI") || tt.HasText("管理 Agent 与模型") || tt.HasText("记忆语言") || tt.HasText("外观模式") {
				t.Fatalf("[%s] 记忆提炼 tab still contains removed or moved items: %v", appearance, tt.Texts())
			}
			fixtureImage(t, tt, "settings-tab1-processing-cli-"+appearance)

			// Switch source to 直接调用模型 API -> merged Provider management right in 记忆提炼.
			clickProjectUI(t, tt, "直接调用模型 API")
			if _, visible := tt.Find("切换"); visible {
				t.Fatalf("[%s] a provider was selected before choosing a model", appearance)
			}
			clickProjectUI(t, tt, "选择模型：ollama-1")
			for _, want := range []string{"添加配置", "qwen3:4b-instruct", "qwen3:4b-thinking", "切换", "配置", "删除"} {
				if !tt.HasText(want) {
					t.Fatalf("[%s] 记忆提炼 API view missing %q; texts=%v", appearance, want, tt.Texts())
				}
			}
			fixtureImage(t, tt, "settings-tab1-processing-api-"+appearance)

			// Tab 2 (Agent 连接): isolated from generation messages and model configuration.
			clickProjectUI(t, tt, "Agent 连接")
			if tt.HasText("已切换到 Codex CLI") || tt.HasText("模型配置") || tt.HasText("qwen3:4b-instruct") {
				t.Fatalf("[%s] Agent 连接 leaked generation state or model config: %v", appearance, tt.Texts())
			}
			if !tt.HasText("Gemini App") || !tt.HasText("收起步骤") {
				t.Fatalf("[%s] Agent 连接 missing expected hosts or checklist toggle: %v", appearance, tt.Texts())
			}
			fixtureImage(t, tt, "settings-tab2-agents-"+appearance)

			// Tab 3 (服务): pure service & environment without general settings.
			clickProjectUI(t, tt, "服务")
			if !tt.HasText("组件状态") || !tt.HasText("诊断") || !tt.HasText("运行环境") {
				t.Fatalf("[%s] 服务 tab missing core sections: %v", appearance, tt.Texts())
			}
			if tt.HasText("桌面端运行方式") || tt.HasText("外观与语言") {
				t.Fatalf("[%s] 服务 tab still includes general settings: %v", appearance, tt.Texts())
			}
			fixtureImage(t, tt, "settings-tab3-service-"+appearance)

			// Tab 4 (通用): holds 外观与语言 + 桌面端运行方式.
			clickProjectUI(t, tt, "通用")
			for _, want := range []string{"外观与语言", "外观模式", "记忆语言", "桌面端运行方式", "退出时保持后台运行", "登录时静默启动"} {
				if !tt.HasText(want) {
					t.Fatalf("[%s] 通用 tab missing %q; texts=%v", appearance, want, tt.Texts())
				}
			}
			fixtureImage(t, tt, "settings-tab4-general-"+appearance)

			a.access.SettingsSection = "Agent 与模型"
			tt.Frame()
			if a.access.SettingsSection != "Agent 连接" {
				t.Fatalf("retired settings tab reopened as %q", a.access.SettingsSection)
			}
		})
	}
}

func syntheticAccessDirectory() AccessDirectory {
	return AccessDirectory{Revision: 1, Defaults: ProjectPolicy{Access: "maintain", Capture: true, AutoProcess: true}, Agents: []AccessAgent{{ID: "codex", Name: "Codex"}}, Projects: []AccessProject{{ID: "p", Name: "Project", Dataset: "dataset", Aliases: []string{"/synthetic/project"}, Status: "verified", DesiredRevision: 1, Applied: map[string]AccessApplied{"codex": {Status: "verified", Revision: 1}}}}}
}

func TestProjectDiscoveryKeepsReadingAndPolicyChangeInvalidates(t *testing.T) {
	a := newTestHost(Config{ServiceURL: "http://127.0.0.1:18999", Projects: []Project{{ID: "p", Name: "Project", Dataset: "dataset", CodeDataset: "code", CodeEnabled: true}}}, nil)
	first := syntheticAccessDirectory()
	first.Projects[0].CodeConfigured, first.Projects[0].CodeEnabled, first.Projects[0].CodeDataset = true, true, "code"
	a.ApplyAccessDirectory(first)
	initialAuth := a.authVersion
	discovered := syntheticAccessDirectory()
	discovered.Projects[0].CodeConfigured, discovered.Projects[0].CodeEnabled, discovered.Projects[0].CodeDataset = true, true, "code"
	discovered.Revision = 2
	discovered.Projects = append(discovered.Projects, AccessProject{ID: "new", Name: "New", Dataset: "new-dataset", Status: "verified", DesiredRevision: 2})
	a.ApplyAccessDirectory(discovered)
	if len(a.config.Projects) != 2 || !a.config.Projects[0].CodeEnabled || a.config.Projects[1].CodeEnabled {
		t.Fatal("code defaults or original association changed")
	}
	a.ApplyAccessDirectory(discovered)
	if a.authVersion != initialAuth {
		t.Fatal("unchanged permissions invalidated reading")
	}
	changed := syntheticAccessDirectory()
	changed.Revision = 3
	changed.Defaults.Access = "none"
	changed.Projects[0].DesiredRevision = 3
	a.ApplyAccessDirectory(changed)
	if a.authVersion != initialAuth+1 {
		t.Fatal("changed permissions did not invalidate reading")
	}

}

func TestProjectPolicyExplicitFalseAndUnconfirmedStatus(t *testing.T) {
	no := false
	none := "none"
	actual := (ProjectOverride{Access: &none, Capture: &no}).Effective(ProjectPolicy{Access: "maintain", Capture: true, AutoProcess: true})
	if actual.Capture || actual.Access != "none" || !actual.AutoProcess {
		t.Fatal("explicit false was treated as inheritance")
	}
	p := syntheticAccessDirectory().Projects[0]
	if p.SyncLabel() != "已生效" {
		t.Fatal(p.SyncLabel())
	}
	if p.SyncLabel(AccessAgent{ID: "new-agent"}) == "已生效" {
		t.Fatal("missing principal receipt was displayed as Effective")
	}
	p.Applied["codex"] = AccessApplied{Status: "verified", Revision: 0}
	if p.SyncLabel() == "已生效" {
		t.Fatal("accepted configuration mistaken for Effective ACL")
	}
}

func TestProjectDirectoryFailureKeepsCatalog(t *testing.T) {
	var recovered atomic.Bool
	server := newTestHTTP(func(w http.ResponseWriter, r *http.Request) {
		if !recovered.Load() {
			w.WriteHeader(503)
			return
		}
		_ = json.NewEncoder(w).Encode(syntheticAccessDirectory())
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
	if len(a.config.Projects) != 1 || !a.access.Loaded || a.access.DirectoryError == "" {
		t.Fatal("failed refresh cleared known project")
	}
	if time.Until(a.access.Next) > 16*time.Second || time.Until(a.access.Next) < 0 {
		t.Fatal("unbounded directory retry")
	}
	recovered.Store(true)
	a.RefreshProjectDirectory()
	drainReading(t, updates, func() bool { return !a.access.Loading })
	if a.access.DirectoryError != "" || a.access.Message != "原保存结果待核对" {
		t.Fatal("recovery kept an obsolete directory error or lost an unknown write result")
	}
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
				json.NewEncoder(w).Encode(map[string]string{"code": tc.code, "error": "untrusted raw text /" + token, "phase": tc.phase})
			})
			tokenFile := filepath.Join(t.TempDir(), "token")
			if err := os.WriteFile(tokenFile, []byte(token), 0600); err != nil {
				t.Fatal(err)
			}
			client := ProjectControlClient{HTTP: &http.Client{Transport: transport}, Config: ProjectControlConfig{URL: coldStartTestURL, ManagementTokenFile: tokenFile}}
			err := client.request(context.Background(), http.MethodPost, "/v1/projects", nil, nil)
			response, ok := err.(*ControlResponseError)
			want := tc.hint
			if tc.code != "" {
				want += "（" + tc.code + "）"
			}
			if !ok || response.Code != tc.code || response.Phase != tc.phase || response.Error() != want || ControlUserError(err) != want {
				t.Fatalf("unexpected control conflict %+v, want %q", err, want)
			}
		})
	}
	if code, phase := parseControlError([]byte(`{"error":"`+token+`","phase":"`+token+`"}`), token); code != "" || phase != "" {
		t.Fatal("identifier-shaped credential escaped sanitization")
	}
	if code, phase := parseControlError([]byte(`{"error":"server_conflict","phase":"post_mutation"}`), token); code != "server_conflict" || phase != "post_mutation" {
		t.Fatal("error field was not accepted as a fallback")
	}
	if code, phase := parseControlError([]byte(`{"error":{"code":"bridge_inactive","message":"bridge_inactive","type":"completion_error"}}`), token); code != "bridge_inactive" || phase != "" {
		t.Fatalf("nested completion error code = (%q, %q), want (bridge_inactive, \"\")", code, phase)
	}
	for _, empty := range [][]byte{nil, []byte(""), []byte(`{"error":null}`)} {
		if code, phase := parseControlError(empty, token); code != "" || phase != "" {
			t.Fatalf("parseControlError(%q) = (%q, %q), want empty", string(empty), code, phase)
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
	if got.Access != "maintain" || !got.Capture || !got.AutoProcess {
		t.Fatalf("maintain agent without override should inherit maintain defaults, got %+v", got)
	}

	// 2. defaults=maintain, agent default_access=none (e.g. TRAE CN / newly connected), no override -> none.
	got = (ProjectOverride{}).EffectiveForAgent(defaultsMaintain, "none")
	if got.Access != "none" || !got.Capture || !got.AutoProcess {
		t.Fatalf("none default_access agent without override must resolve to none, got %+v", got)
	}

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
			if actual.Access != tc.wantAccess || actual.Capture != tc.wantCapture {
				t.Fatalf("got %+v, want access=%q capture=%v", actual, tc.wantAccess, tc.wantCapture)
			}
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
			if r.URL.Path != "/v1/projects/p/overrides" || input.Agent != "agent" || input.Revision != directory.Revision || len(input.Fields) != 1 {
				t.Error("wrong target, stale revision or unrelated fields written")
			}
			value, ok := input.Fields["access"].(string)
			if !ok {
				t.Error("access update is missing")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			lastFields = input.Fields
			o := directory.Projects[0].Overrides["agent"]
			o.Access = &value
			directory.Projects[0].Overrides["agent"] = o
			directory.Revision++
			directory.Projects[0].DesiredRevision = directory.Revision
			directory.Projects[0].Applied["agent"] = AccessApplied{Status: "verified", Revision: directory.Revision}
			if fail.Load() {
				w.WriteHeader(500)
				return
			}
		}
		json.NewEncoder(w).Encode(directory)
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
	if !tt.HasText("只读") {
		t.Fatal("missing initial tri-access value")
	}
	for _, nextVal := range []string{"none", "read", "maintain"} {
		a.saveProjectCheckbox("p", "agent", "access", nextVal)
		drainReading(t, updates, func() bool { return !a.access.Busy })
		tt.Frame()
		if a.access.CheckboxPending["p/agent"] != nil {
			t.Fatal("confirmed change stayed locked")
		}
	}
	fixtureLock.Lock()
	policy := directory.Projects[0].Overrides["agent"].Effective(directory.Defaults)
	valid := writes.Load() == 3 && lastFields["access"] == "maintain" && policy.Access == "maintain" && !policy.Capture && policy.AutoProcess
	fixtureLock.Unlock()
	if !valid || !tt.HasText("读写") {
		t.Fatal("access update changed an independent capture or processing setting")
	}
	fail.Store(true)
	a.saveProjectCheckbox("p", "agent", "access", "read")
	drainReading(t, updates, func() bool { return !a.access.Busy })
	tt.Frame()
	if a.access.CheckboxPending["p/agent"] == nil {
		t.Fatal("unknown modification unlocked controls")
	}
	a.saveProjectCheckbox("p", "agent", "access", "none")
	if writes.Load() != 4 {
		t.Fatal("unknown operation resent")
	}
	clickProjectUI(t, tt, "重新核对")
	drainReading(t, updates, func() bool { return !a.access.Loading })
	if a.access.CheckboxPending["p/agent"] != nil || writes.Load() != 4 {
		t.Fatal("GET confirmation did not resolve original operation")
	}
}

func TestSameNameProjectsHaveDistinctChoicesAndNeverShareSearchScope(t *testing.T) {
	projects := []Project{{ID: "one", Name: "same", Path: "/work/one/same", Dataset: "data-one"}, {ID: "two", Name: "same", Path: "/work/two/same", Dataset: "data-two"}, {ID: "all", Name: "全部项目", Path: "/work/all", Dataset: "data-all"}}
	labels := ProjectLabels(projects)
	if labels[0] != "same · one" || labels[1] != "same · two" || labels[2] == "全部项目" {
		t.Fatalf("ambiguous choices: %v", labels)
	}
	rows := SearchProjects(projects, "two")
	if len(rows) != 1 || rows[0].Dataset != "data-two" {
		t.Fatalf("same names combined search scopes: %v", rows)
	}
	if len(SearchProjects(projects, "")) != 3 || len(SearchProjects(projects, "missing")) != 0 {
		t.Fatal("unknown identity fell back to another project")
	}
}

func TestToolGraphSettingsDoNotInvalidateReadingPermissions(t *testing.T) {
	a := AccessDirectory{Projects: []AccessProject{{ID: "p"}}}
	b := AccessDirectory{ToolGraph: ToolGraphSettings{GlobalEnabled: true}, Projects: []AccessProject{{ID: "p", ToolGraph: ToolGraphSettings{Effective: true}}}}
	if accessPolicyChanged(a, b) {
		t.Fatal("graph preference invalidated reading policy")
	}
}

func TestToolGraphGlobalProjectSettingsAndCostConfirmation(t *testing.T) {
	a := projectUIFixture()
	a.access.Loaded = true
	p := AccessProject{ID: "p", Name: "项目", ToolGraph: ToolGraphSettings{Source: "global"}}
	const projectDisabled = "当前关闭 · 工具记录仅本地归档，未提炼记录不再送入会话提炼；开启会消耗较多 LLM Token、成本较高。"
	const projectEnabled = "当前开启 · 提炼工具记忆会消耗较多 LLM Token、成本较高；关闭后仅本地归档，未提炼记录不再送入提炼。"
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Padding(24).Gap(20).Children(func() { a.globalToolGraphSettings(c); a.projectToolGraphSettings(c, p) })
	}, 1200, 820)
	for _, text := range []string{"工具消息参与会话提炼", "跟随全局", "开启", "关闭", "预览建图范围", projectDisabled} {
		if !tt.HasText(text) {
			t.Fatal("missing setting", text)
		}
	}
	const enabled = "当前开启，新收到的工具记录会参与会话提炼（消耗较多 LLM Token、成本较高）。项目可单独设置。"
	const disabled = "当前关闭，工具记录仅本地归档，未提炼的工具记录不会再送入会话提炼。项目可单独设置。"
	if !tt.HasText(disabled) {
		t.Fatal("global policy does not explain archive-only tools")
	}
	a.access.Directory.ToolGraph.GlobalEnabled = true
	p.ToolGraph.Effective = true
	tt.Frame()
	if !tt.HasText(enabled) || tt.HasText(disabled) {
		t.Fatal("global policy does not reflect enabled tool evidence")
	}
	if !tt.HasText(projectEnabled) || tt.HasText(projectDisabled) {
		t.Fatal("project policy does not reflect enabled tool evidence")
	}
	a.access.Message = "设置已保存；生效状态以官方核对结果为准"
	tt.Frame()
	if !tt.HasText("已保存；关闭后会立即停止未提炼工具记录参与提炼，开启仅适用于以后接收的新记录。") {
		t.Fatal("saved policy does not explain the effect on existing records")
	}
	a.access.Message = ""
	tt.Frame()
	projectOnly := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Padding(24).Children(func() { a.projectToolGraphSettings(c, p) })
	}, 1200, 820)
	title, titleOK := projectOnly.Find("工具记录与图谱")
	action, actionOK := projectOnly.Find("预览建图范围")
	if !titleOK || !actionOK || action.X <= title.X || action.Y > title.Y+title.H {
		t.Fatal("create action is not in the card header", title, action)
	}
	if tt.HasText("记忆提炼完成后，在后台构建当前项目的实体关系图谱。") || tt.HasText("更改仅影响后续任务，不会删除已有图谱或打断当前任务。") {
		t.Fatal("project card still repeats explanatory paragraphs")
	}
	fixtureImage(t, tt, "tool-graph-settings")
	a.toolGraph = toolGraphUIState{Open: true, Project: "p", Preview: &ToolGraphPreview{Sessions: 2, Steps: 7, Token: "reviewed"}}
	tt = ui.NewTester(func(c *ui.Context) { ui.Column(c).Fill(); a.toolGraphDialog(c) }, 1200, 820)
	for _, text := range []string{"工具记录建图", "采集到的工具记录会自动保存在「原始记录」中。需要在图谱中查看工具、文件等关系时，可以手动建图。", "可建图：2 个会话 · 7 条工具记录", "仅统计本地记忆引擎中仍可用且尚未建图的工具记录。", "开始建图", "开始建图会调用当前模型，消耗较多 LLM Token、成本较高。"} {
		if !tt.HasText(text) {
			t.Fatal("missing reviewed/cost boundary", text)
		}
	}
	if tt.HasText("重新核对范围") || tt.HasText("刷新数量") || !tt.HasText("取消") {
		t.Fatal("creation confirmation contains an unnecessary refresh action")
	}
	fixtureImage(t, tt, "tool-graph-confirmation")
}

func TestToolGraphStartPreservesOriginalOperationAndDoesNotRepeat(t *testing.T) {
	var posts atomic.Int32
	server := newTestHTTP(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/v1/projects/p/tool-graph" {
			t.Error("unexpected graph operation", r.Method, r.URL.Path)
		}
		posts.Add(1)
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		if body["review_token"] != "reviewed" {
			t.Error("reviewed scope was dropped")
		}
		json.NewEncoder(w).Encode(map[string]any{"operation_id": body["operation_id"], "status": "queued"})
	})

	token := filepath.Join(t.TempDir(), "manager-token")
	if err := os.WriteFile(token, []byte(strings.Repeat("synthetic", 5)), 0600); err != nil {
		t.Fatal(err)
	}
	a := projectUIFixture()
	a.config.ProjectControl = &ProjectControlConfig{URL: server.URL, ManagementTokenFile: token}
	a.client.HTTP = server.client
	updates := make(chan func(), 10)
	a.dispatch = func(fn func()) { updates <- fn }
	a.toolGraph = toolGraphUIState{Open: true, Project: "p", Preview: &ToolGraphPreview{Sessions: 1, Steps: 3, Token: "reviewed"}}
	a.toolGraphAction("start")
	a.toolGraphAction("start") // In-flight re-entry cannot allocate another job.
	drainReading(t, updates, func() bool { return !a.toolGraph.Busy })
	if posts.Load() != 1 || a.toolGraph.Job == nil || a.toolGraph.Job.Operation == "" || a.toolGraph.Job.Status != "queued" {
		t.Fatal("job identity/re-entry", posts.Load(), a.toolGraph.Job)
	}
}

func TestToolGraphCompletedScopeClosesOldConfirmation(t *testing.T) {
	var posts atomic.Int32
	server := newTestHTTP(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/v1/projects/p/tool-graph/old":
			json.NewEncoder(w).Encode(ToolGraphJob{
				Operation: "old", Status: "completed", ReviewToken: "reviewed", Sessions: 1, Steps: 3,
			})
		case r.Method == "GET" && r.URL.Path == "/v1/projects/p/tool-graph/preview":
			json.NewEncoder(w).Encode(ToolGraphPreview{
				Sessions: 1, Steps: 1, Token: "new-range",
				Job: &ToolGraphJob{Operation: "old", Status: "completed", ReviewToken: "reviewed", Sessions: 1, Steps: 3},
			})
		case r.Method == "POST" && r.URL.Path == "/v1/projects/p/tool-graph":
			posts.Add(1)
			var body map[string]any
			json.NewDecoder(r.Body).Decode(&body)
			if body["review_token"] != "new-range" {
				t.Errorf("stale range was submitted: %+v", body)
			}
			json.NewEncoder(w).Encode(map[string]any{"operation_id": body["operation_id"], "status": "queued"})
		default:
			t.Error("unexpected graph operation", r.Method, r.URL.Path)
			w.WriteHeader(404)
		}
	})
	tokenPath := filepath.Join(t.TempDir(), "manager-token")
	if err := os.WriteFile(tokenPath, []byte(strings.Repeat("synthetic", 5)), 0600); err != nil {
		t.Fatal(err)
	}
	a := projectUIFixture()
	a.config.ProjectControl = &ProjectControlConfig{URL: server.URL, ManagementTokenFile: tokenPath}
	a.client.HTTP = server.client
	updates := make(chan func(), 10)
	a.dispatch = func(fn func()) { updates <- fn }
	a.toolGraph = toolGraphUIState{Open: true, Project: "p", Job: &ToolGraphJob{Operation: "old", Status: "running"},
		Preview: &ToolGraphPreview{Sessions: 1, Steps: 3, Token: "reviewed"}}
	a.toolGraphAction("review")
	drainReading(t, updates, func() bool { return !a.toolGraph.Busy })
	tt := ui.NewTester(func(c *ui.Context) { ui.Column(c).Fill(); a.toolGraphDialog(c) }, 1200, 820)
	if !tt.HasText("本次已处理：1 个会话 · 3 条工具记录") ||
		tt.HasText("可建图：1 个会话 · 3 条工具记录") || tt.HasText("开始建图会调用当前模型，消耗较多 LLM Token、成本较高。") || tt.HasText("开始建图") || !tt.HasText("重新预览") {
		t.Fatal("completed scope is still displayed as actionable", tt.Texts())
	}
	if os.Getenv("MEMLANE_OVERVIEW_UI_EVIDENCE") != "" {
		a.host.Theme = nil
		tt.SetScale(2)
		tt.SetPreferences(ui.Preferences{ReduceMotion: true})
		for _, theme := range []struct {
			name string
			dark bool
		}{{"light", false}, {"dark", true}} {
			a.fallbackTokens = kitui.TokensFor(theme.dark)
			tt.SetDark(theme.dark)
			tt.Advance(time.Second)
			tt.Frame()
			fixtureImage(t, tt, "tool-graph-completed-"+theme.name)
		}
	}
	a.toolGraphAction("start")
	if a.toolGraph.Busy || posts.Load() != 0 {
		t.Fatal("completed scope generated another operation")
	}

	a.PreviewToolGraph("p")
	drainReading(t, updates, func() bool { return !a.toolGraph.Busy })
	tt.Frame()
	if !tt.HasText("可建图：1 个会话 · 1 条工具记录") || !tt.HasText("开始建图") {
		t.Fatal("new preview did not expose newly available tools", tt.Texts())
	}
	a.toolGraphAction("start")
	drainReading(t, updates, func() bool { return !a.toolGraph.Busy })
	if posts.Load() != 1 || a.toolGraph.Job.Operation == "old" {
		t.Fatal("new range was not submitted once with a new operation")
	}
}

func TestToolGraphScopeChangedDiscardsPreviewAndAllowsIndependentUnknownScope(t *testing.T) {
	var posts atomic.Int32
	server := newTestHTTP(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/tool-graph/preview"):
			json.NewEncoder(w).Encode(ToolGraphPreview{Sessions: 1, Steps: 2, Token: "independent",
				IndependentScope: true, Job: &ToolGraphJob{Operation: "prior", Status: "result_unknown"}})
		case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/tool-graph"):
			var body struct {
				Token     string `json:"review_token"`
				Operation string `json:"operation_id"`
			}
			json.NewDecoder(r.Body).Decode(&body)
			if posts.Add(1) == 1 {
				w.WriteHeader(http.StatusConflict)
				json.NewEncoder(w).Encode(map[string]string{"error": "tool_graph_scope_changed", "message": "请重新预览"})
				return
			}
			if body.Token != "independent" {
				t.Errorf("sent stale scope: %+v", body)
			}
			json.NewEncoder(w).Encode(ToolGraphJob{Operation: body.Operation, Status: "result_unknown"})
		default:
			t.Error("unexpected graph operation", r.Method, r.URL.Path)
		}
	})
	tokenPath := filepath.Join(t.TempDir(), "manager-token")
	if err := os.WriteFile(tokenPath, []byte(strings.Repeat("synthetic", 5)), 0600); err != nil {
		t.Fatal(err)
	}
	a := projectUIFixture()
	a.config.ProjectControl = &ProjectControlConfig{URL: server.URL, ManagementTokenFile: tokenPath}
	a.client.HTTP = server.client
	updates := make(chan func(), 10)
	a.dispatch = func(fn func()) { updates <- fn }
	a.toolGraph = toolGraphUIState{Open: true, Project: "p", Preview: &ToolGraphPreview{Sessions: 1, Steps: 1, Token: "stale"}}
	a.toolGraphAction("start")
	drainReading(t, updates, func() bool { return !a.toolGraph.Busy })
	tt := ui.NewTester(func(c *ui.Context) { ui.Column(c).Fill(); a.toolGraphDialog(c) }, 1200, 820)
	if a.toolGraph.Preview != nil || !tt.HasText("重新预览") || tt.HasText("开始建图") {
		t.Fatal("stale response left a stale submission action", tt.Texts())
	}
	a.toolGraphAction("start")
	if a.toolGraph.Busy || posts.Load() != 1 {
		t.Fatal("stale preview was submitted again")
	}

	a.PreviewToolGraph("p")
	drainReading(t, updates, func() bool { return !a.toolGraph.Busy })
	tt.Frame()
	if !tt.HasText("开始建图") || !tt.HasText("结果待核对") {
		t.Fatal("independent scope was hidden by the prior unknown job", tt.Texts())
	}
	a.toolGraphAction("start")
	drainReading(t, updates, func() bool { return !a.toolGraph.Busy })
	a.toolGraphAction("start")
	if a.toolGraph.Busy || posts.Load() != 2 {
		t.Fatal("newly unknown scope was submitted again")
	}
}
