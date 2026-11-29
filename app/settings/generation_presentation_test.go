package settings

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/egoist/mygo/ui"
)

func TestGenerationCardsSeparateBridgeAndGroupProviderModels(t *testing.T) {
	a := newTestHost(Config{}, nil)
	a.integrations.DraftMode = "agent_bridge"
	a.integrations.Generation = GenerationDirectory{
		Profiles: map[string][]GenerationRow{
			"codex": {{Revision: 1, Profile: GenerationProfile{Mode: "agent_bridge", BridgeKind: "codex", Model: "obsolete-model"}}},
			"one":   {{Revision: 1, Profile: GenerationProfile{Mode: "provider", Provider: "ollama", Endpoint: "http://localhost:11434", Model: "instruct"}}},
			"two":   {{Revision: 1, Profile: GenerationProfile{Mode: "provider", Provider: "ollama", Endpoint: "http://localhost:11434", Model: "thinking"}}},
		},
		AgentBridges:  map[string]GenerationProfile{"codex": {Mode: "agent_bridge", BridgeKind: "codex"}},
		AgentDefaults: map[string]AgentModelDefaults{"codex": {Model: "session-model", ReasoningEffort: "medium", ServiceTier: "fast"}},
	}
	tt := ui.NewTester(func(c *ui.Context) { a.generationProfileCards(c) }, 1200, 820)
	for _, text := range []string{"Codex CLI", "session-model / medium / fast"} {
		if !tt.HasText(text) {
			t.Fatalf("missing %s", text)
		}
	}
	if tt.HasText("obsolete-model") || tt.HasText("当前模型 · session-model / medium / fast") {
		t.Fatal("bridge rendered as a fixed model")
	}
	if tt.HasText("Ollama") {
		t.Fatal("inactive provider form rendered alongside bridge")
	}
	activeBefore := a.integrations.Generation.Active
	a.integrations.DraftMode = "provider"
	tt.Frame()
	for _, text := range []string{"Ollama", "instruct", "thinking", "配置模型：one", "配置模型：two"} {
		if !tt.HasText(text) {
			t.Fatalf("missing provider %s", text)
		}
	}
	if a.integrations.Generation.Active != activeBefore {
		t.Fatal("viewing another mode changed active configuration")
	}
	groups := generationProfileGroups(a.integrations.Generation)
	if len(groups) != 2 || len(groups[1].Items) != 2 {
		t.Fatal("provider connection duplicated", groups)
	}
	// Grouping preserves two independent model editors and delete actions.
	clickProjectUI(t, tt, "配置模型：two")
	if a.integrations.ProfileID != "two" || a.integrations.Model != "thinking" {
		t.Fatal("group selected another config")
	}
}

func TestGenerationProviderEndpointsRemainDistinct(t *testing.T) {
	g := GenerationDirectory{Profiles: map[string][]GenerationRow{
		"one": {{Profile: GenerationProfile{Mode: "provider", Provider: "ollama", Endpoint: "http://localhost:11434", Model: "one"}}},
		"two": {{Profile: GenerationProfile{Mode: "provider", Provider: "ollama", Endpoint: "http://localhost:11435", Model: "two"}}},
	}}
	groups := generationProfileGroups(g)
	if len(groups) != 2 || groups[0].Title == groups[1].Title {
		t.Fatal("different provider connections collapsed", groups)
	}
}

func TestProcessingSourcesKeepDraftsAndDoNotEnableWhileConfiguring(t *testing.T) {
	for _, toolGraph := range []bool{false, true} {
		a := newTestHost(Config{}, nil)
		active := &GenerationRef{ID: "codex", Revision: 1}
		a.integrations.Loaded, a.integrations.GenerationLoaded = true, true
		a.integrations.Generation = GenerationDirectory{HandoffAvailable: true, Active: active,
			Profiles: map[string][]GenerationRow{
				"codex":    {{Revision: 1, Profile: GenerationProfile{Mode: "agent_bridge", BridgeKind: "codex", Model: "native"}}},
				"provider": {{Revision: 1, Digest: "p", Profile: GenerationProfile{Mode: "provider", Provider: "ollama", Endpoint: "http://localhost:11434", Model: "target"}}},
			}, AgentBridges: map[string]GenerationProfile{"codex": {Mode: "agent_bridge", BridgeKind: "codex", Model: "native"}},
			Validations: map[string]GenerationValidation{"p": {Digest: "p", Status: "passed", Plain: true, Schema: true, Quality: true}},
		}
		tt := ui.NewTester(func(c *ui.Context) { ui.Column(c).Fill().Children(func() { a.generationConfiguration(c, toolGraph) }) }, 1200, 820)
		clickProjectUI(t, tt, "直接调用模型 API")
		if a.integrations.HandoffOpen || a.integrations.Generation.Active != active || !tt.HasText("供应商协议") {
			t.Fatal("configuration source switched runtime or hid fields")
		}
		a.integrations.Model = "private-draft-model"
		a.integrations.APIKey = "unsaved-key"
		a.integrations.Temperature = "0"
		clickProjectUI(t, tt, "用本机 Agent CLI 提炼")
		if a.integrations.DraftMode != "agent_bridge" || a.integrations.APIKey != "" || a.integrations.Generation.Active != active {
			t.Fatal("Provider draft leaked into Agent")
		}
		clickProjectUI(t, tt, "直接调用模型 API")
		if a.integrations.Model != "private-draft-model" || a.integrations.APIKey != "unsaved-key" || a.integrations.Temperature != "0" || a.integrations.Generation.Active != active {
			t.Fatal("source switch discarded draft or changed active")
		}
		if a.integrations.cleanSaved() {
			t.Fatal("unsaved candidate considered eligible to enable")
		}
		clickProjectUI(t, tt, "取消修改")
		if a.integrations.Model != "target" || a.integrations.APIKey != "" || a.integrations.Generation.Active != active {
			t.Fatal("discard did not restore saved candidate")
		}
		clickProjectUI(t, tt, "切换")
		if !a.integrations.HandoffOpen || !tt.HasText("确认启用") || a.integrations.Generation.Active != active {
			t.Fatal("explicit enable lacks inline review")
		}
		clickProjectUI(t, tt, "取消")
		if a.integrations.HandoffOpen || a.integrations.Generation.Active != active || !tt.HasText("供应商协议") {
			t.Fatal("cancel changed active or hid editor")
		}
	}
}

func TestSettingsSeparateProcessingSelectionFromConfigurationAndService(t *testing.T) {
	a := settingsFixture()
	a.page = "设置"
	a.integrations = IntegrationState{Loaded: true, GenerationLoaded: true, Generation: GenerationDirectory{
		Active: &GenerationRef{ID: "api", Revision: 1}, Profiles: map[string][]GenerationRow{
			"api": {{Revision: 1, Profile: GenerationProfile{Mode: "provider", Provider: "openai", Model: "fixture-model"}}},
		}}}
	tt := ui.NewTester(a.View, 1200, 820)
	if a.access.SettingsSection != "记忆提炼" || !tt.HasText("使用中") || !tt.HasText("添加配置") || tt.HasText("API Key") || tt.HasText("下次启动") || tt.HasText("管理 Agent 与模型") {
		t.Fatalf("first tab mixes inline editor or missing merged provider controls: %v", tt.Texts())
	}
	fixtureImage(t, tt, "settings-processing-selection")
	clickProjectUI(t, tt, "配置模型：api")
	if !a.integrations.GenerationProviderDialog {
		t.Fatal("model configuration did not open a dialog")
	}
	if !tt.HasText("保存配置") || !tt.HasText("API Key") || tt.HasText("切换") || tt.HasText("选择本机 Agent CLI") {
		t.Fatalf("provider dialog mixes activation or hides editable fields: %v", tt.Texts())
	}
	fixtureImage(t, tt, "settings-provider-dialog")
	clickProjectUI(t, tt, "关闭 Provider 配置")
	clickProjectUI(t, tt, "Agent 连接")
	if !tt.HasText("Agent 连接") || tt.HasText("模型配置") || tt.HasText("API Key") {
		t.Fatalf("agent connection tab should not embed model configuration: %v", tt.Texts())
	}
	fixtureImage(t, tt, "settings-agent-connections")
	clickProjectUI(t, tt, "服务")
	if !tt.HasText("运行环境") || !tt.HasText("组件状态") || tt.HasText("API Key") || tt.HasText("桌面端运行方式") {
		t.Fatalf("service tab includes unrelated controls: %v", tt.Texts())
	}
	fixtureImage(t, tt, "settings-service")
	clickProjectUI(t, tt, "通用")
	if !tt.HasText("外观与语言") || !tt.HasText("外观模式") || !tt.HasText("记忆语言") || !tt.HasText("桌面端运行方式") {
		t.Fatalf("general tab missing expected controls: %v", tt.Texts())
	}
	fixtureImage(t, tt, "settings-general")
	if a.integrations.Generation.Active.ID != "api" {
		t.Fatal("tab browsing changed active configuration")
	}
}

func TestProcessingAgentChoiceShowsAvailabilityAndValidationSeparately(t *testing.T) {
	a := newTestHost(Config{}, nil)
	a.integrations = IntegrationState{Loaded: true, GenerationLoaded: true, Connections: ConnectionsDirectory{Connections: []AgentConnection{
		{Kind: "codex", Status: "configured_pending_new_session"}, {Kind: "pi", Status: "not_connected"},
	}}, Generation: GenerationDirectory{
		AgentBridges: map[string]GenerationProfile{
			"codex": {Mode: "agent_bridge", BridgeKind: "codex", Model: "native"},
			"pi":    {Mode: "agent_bridge", BridgeKind: "pi", BridgeProvider: "deepseek", Model: "native"},
		},
		Profiles: map[string][]GenerationRow{
			"agent-codex": {{Revision: 1, Digest: "codex-digest", Profile: GenerationProfile{Mode: "agent_bridge", BridgeKind: "codex", Model: "native"}}},
			"agent-traex": {{Revision: 1, Profile: GenerationProfile{Mode: "agent_bridge", BridgeKind: "traex", Model: "native"}}},
		},
		Validations: map[string]GenerationValidation{
			"probe": {Digest: "codex-digest", Status: "passed", Plain: true, Schema: true, Quality: true},
		},
	}}
	a.chooseGenerationSource("agent_bridge")
	tt := ui.NewTester(func(c *ui.Context) { ui.Column(c).Fill().Children(func() { a.generationWorkspaceFor(c, false, true) }) }, 1200, 820)
	if !tt.HasText("未检测到 CLI") {
		t.Fatalf("unavailable Agent CLI missing status: %v", tt.Texts())
	}
	if tt.HasText("未验证") || tt.HasText("已验证") || tt.HasText("验证（会消耗额度）") {
		t.Fatalf("regular Settings Agent CLI list should not clutter with validation badges: %v", tt.Texts())
	}
	clickProjectUI(t, tt, "配置模型：agent-pi")
	if a.integrations.BridgeKind != "pi" || !tt.HasText("切换") || a.integrations.Generation.Active != nil {
		t.Fatalf("locally detected Agent could not switch directly without pre-validation: bridge=%q texts=%v", a.integrations.BridgeKind, tt.Texts())
	}
	clickProjectUI(t, tt, "配置模型：agent-traex")
	if a.integrations.BridgeKind != "pi" {
		t.Fatal("unavailable CLI could be selected")
	}
	clickProjectUI(t, tt, "配置模型：agent-codex")
	if a.integrations.BridgeKind != "codex" || !tt.HasText("切换") || a.integrations.Generation.Active != nil {
		t.Fatal("available Codex CLI lost its direct switch action")
	}
}

func TestSwitchAgentBridgeAutoSavesUpdatedDefaultModelAndActivatesDirectly(t *testing.T) {
	root := t.TempDir()
	a := newTestHost(Config{GenerationFile: filepath.Join(root, "generation.json"), ProjectControl: beta3ControlConfig(t, root)}, nil)
	var savedModel string
	var handoffRef GenerationRef
	active := GenerationRef{ID: "agent-traex", Revision: 1}
	directory := GenerationDirectory{
		Revision:         4,
		HandoffAvailable: true,
		Active:           &active,
		AgentBridges: map[string]GenerationProfile{
			"codex": {Mode: "agent_bridge", BridgeKind: "codex", Model: "gpt-6.2-sol"},
			"traex": {Mode: "agent_bridge", BridgeKind: "traex", Model: "GPT-6.1-Sol"},
		},
		Profiles: map[string][]GenerationRow{
			"existing-codex": {{Revision: 2, Digest: "old-codex", Profile: GenerationProfile{Mode: "agent_bridge", BridgeKind: "codex", Model: "gpt-6.1-sol"}}},
			"agent-traex":    {{Revision: 1, Digest: "traex", Profile: GenerationProfile{Mode: "agent_bridge", BridgeKind: "traex", Model: "GPT-6.1-Sol"}}},
		},
	}
	a.client.HTTP = &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPut && r.URL.Path == "/v1/generation/profiles/existing-codex":
			var body struct {
				Profile GenerationProfile `json:"profile"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			savedModel = body.Profile.Model
			directory.Profiles["existing-codex"] = append(directory.Profiles["existing-codex"], GenerationRow{
				Revision: 3, Digest: "new-codex", Profile: body.Profile,
			})
			_ = json.NewEncoder(w).Encode(map[string]any{"result": GenerationRef{ID: "existing-codex", Revision: 3}})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/generation/handoffs":
			var body struct {
				Profile GenerationRef `json:"profile"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			handoffRef = body.Profile
			directory.Active = &handoffRef
			_ = json.NewEncoder(w).Encode(GenerationHandoffDirectory{
				Handoff: &GenerationHandoffReceipt{Operation: "op-1", Reference: handoffRef, Status: "applied"},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/generation":
			_ = json.NewEncoder(w).Encode(directory)
		default:
			http.NotFound(w, r)
		}
	})}
	updates := make(chan func(), 16)
	a.dispatch = func(fn func()) { updates <- fn }
	a.integrations.Loaded, a.integrations.GenerationLoaded = true, true
	a.integrations.Generation = directory
	a.chooseGenerationSource("agent_bridge")

	tt := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Children(func() { a.generationSettings(c) })
	}, 1200, 820)
	clickProjectUI(t, tt, "配置模型：existing-codex")
	if !tt.HasText("切换") || tt.HasText("待核对操作") || tt.HasText("验证（会消耗额度）") {
		t.Fatalf("unexpected direct switch UI: %v", tt.Texts())
	}
	clickProjectUI(t, tt, "切换")
	drainReading(t, updates, func() bool { return !a.integrations.Busy })
	if savedModel != "gpt-6.2-sol" {
		t.Fatalf("expected updated codex default model saved before switch, got %q", savedModel)
	}
	if handoffRef != (GenerationRef{ID: "existing-codex", Revision: 3}) {
		t.Fatalf("expected handoff to new revision 3, got %+v", handoffRef)
	}
	if a.integrations.Generation.Active == nil || *a.integrations.Generation.Active != handoffRef {
		t.Fatalf("expected active updated to %+v, got %+v", handoffRef, a.integrations.Generation.Active)
	}
}

func TestAgentChoiceOrderIsStableAcrossSaveAndRefresh(t *testing.T) {
	g := GenerationDirectory{AgentBridges: map[string]GenerationProfile{
		"codex": {Mode: "agent_bridge", BridgeKind: "codex"}, "pi": {Mode: "agent_bridge", BridgeKind: "pi"}, "traex": {Mode: "agent_bridge", BridgeKind: "traex"}}}
	check := func() {
		t.Helper()
		items := generationWorkspaceGroups(g, "agent_bridge")[0].Items
		for i, kind := range []string{"codex", "pi", "traex"} {
			if items[i].Icon != kind {
				t.Fatal("Agent order changed", items)
			}
		}
	}
	check()
	g.Profiles = map[string][]GenerationRow{"agent-pi": {{Revision: 1, Profile: g.AgentBridges["pi"]}}}
	check()
	g.Active = &GenerationRef{ID: "agent-pi", Revision: 1}
	check()
	g.Profiles["existing-codex"] = []GenerationRow{{Revision: 1, Profile: g.AgentBridges["codex"]}}
	check()
}

func TestGenerationAgentBridgeRoundTripKeepsKindProviderAndValidationIdentity(t *testing.T) {
	for _, kind := range []string{"codex", "pi", "traex"} {
		t.Run(kind, func(t *testing.T) {
			profile := GenerationProfile{Mode: "agent_bridge", BridgeKind: kind, Model: "selected-model"}
			if kind == "pi" {
				profile.BridgeProvider = "deepseek"
			}
			s := IntegrationState{}
			s.editProfile("selected", GenerationRow{Revision: 1, Profile: profile})
			if s.draftProfile() != profile || !s.cleanSaved() {
				t.Fatal("editing changed the selected Agent or invalidated its unchanged revision", s.draftProfile())
			}
			raw, err := json.Marshal(s.draftProfile())
			if err != nil {
				t.Fatal(err)
			}
			var decoded GenerationProfile
			if json.Unmarshal(raw, &decoded) != nil || decoded != profile {
				t.Fatal("bridge identity lost in management request")
			}
			s.BridgeKind = map[string]string{"codex": "traex", "pi": "codex", "traex": "pi"}[kind]
			if s.cleanSaved() {
				t.Fatal("switching Agent reused validation from a different bridge")
			}
		})
	}
}

func TestAgentBridgeEditorUsesReadOnlyNativeDefaultAndRefreshesSnapshot(t *testing.T) {
	for _, kind := range []string{"codex", "pi", "traex"} {
		t.Run(kind, func(t *testing.T) {
			a := newTestHost(Config{}, nil)
			a.integrations = IntegrationState{Editor: true, Loaded: true, DraftMode: "agent_bridge", BridgeKind: kind, Model: "obsolete-saved-model", ProfileID: "new", Generation: GenerationDirectory{AgentBridges: map[string]GenerationProfile{kind: {Mode: "agent_bridge", BridgeKind: kind, Model: "native-current", BridgeProvider: "deepseek"}}}}
			tt := ui.NewTester(func(c *ui.Context) { a.generationEditorPanel(c) }, 1200, 820)
			if !tt.HasText("native-current") || !tt.HasText("Agent 当前模型") {
				t.Fatal("native default missing")
			}
			if _, ok := tt.Find("处理模型 ID"); ok {
				t.Fatal("Agent model can still be manually overridden")
			}
			if _, ok := tt.Find("pi已有供应商"); ok {
				t.Fatal("pi provider can still be overridden")
			}
			if a.integrations.draftProfile().Model != "native-current" {
				t.Fatal("save reused old model")
			}
			profile := a.integrations.Generation.AgentBridges[kind]
			profile.Model = "native-next"
			a.integrations.Generation.AgentBridges[kind] = profile
			tt.Frame()
			if !tt.HasText("native-next") || a.integrations.draftProfile().Model != "native-next" {
				t.Fatal("Agent default change was not reflected")
			}
		})
	}
}

func TestAgentValidationDoesNotClaimAnOldDefaultIsStillVerified(t *testing.T) {
	ref := &GenerationRef{ID: "agent", Revision: 1}
	actual := AgentModelDefaults{Model: "current", Provider: "trae", ReasoningEffort: "medium"}
	g := GenerationDirectory{Profiles: map[string][]GenerationRow{"agent": {{Revision: 1, Digest: "one", Profile: GenerationProfile{Mode: "agent_bridge", BridgeKind: "traex", Model: "historical"}}}}, AgentDefaults: map[string]AgentModelDefaults{"traex": actual}, Validations: map[string]GenerationValidation{"v": {Digest: "one", RegisteredRevision: 1, Status: "passed", Plain: true, Schema: true, Quality: true, AgentDefaults: &actual}}}
	if !g.validated(ref) {
		t.Fatal("matching native default validation lost")
	}
	next := actual
	next.Model = "next"
	g.AgentDefaults["traex"] = next
	if g.validated(ref) {
		t.Fatal("changed native model inherited old validation")
	}
	if g.Validations["v"].AgentDefaults.Model != "current" {
		t.Fatal("historical validation was rewritten")
	}
}

func TestSwitchAgentBridgeResultUnknownShowsConfirmingModel(t *testing.T) {
	root := t.TempDir()
	key := filepath.Join(root, "token")
	if err := os.WriteFile(key, []byte(strings.Repeat("m", 40)), 0o600); err != nil {
		t.Fatal(err)
	}
	activeRef := GenerationRef{ID: "agent-codex", Revision: 1}
	targetRef := GenerationRef{ID: "agent-traex", Revision: 1}
	directory := GenerationDirectory{
		Revision:         3,
		HandoffAvailable: true,
		Active:           &activeRef,
		AgentBridges: map[string]GenerationProfile{
			"codex": {Mode: "agent_bridge", BridgeKind: "codex", Model: "gpt-5.4"},
			"traex": {Mode: "agent_bridge", BridgeKind: "traex", Model: "gpt-6.2"},
		},
		Profiles: map[string][]GenerationRow{
			"agent-codex": {{Revision: 1, Digest: "d1", Profile: GenerationProfile{Mode: "agent_bridge", BridgeKind: "codex", Model: "gpt-5.4"}}},
			"agent-traex": {{Revision: 1, Digest: "d2", Profile: GenerationProfile{Mode: "agent_bridge", BridgeKind: "traex", Model: "gpt-6.2"}}},
		},
	}

	server := newTestHTTP(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/generation/handoffs":
			var body struct {
				OperationID string `json:"operation_id"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			_ = json.NewEncoder(w).Encode(GenerationHandoffDirectory{
				Handoff: &GenerationHandoffReceipt{
					Operation: body.OperationID,
					Reference: targetRef,
					Status:    "unknown",
					Reason:    "model_apply_unconfirmed",
				},
			})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/generation/handoffs/"):
			op := strings.TrimPrefix(r.URL.Path, "/v1/generation/handoffs/")
			_ = json.NewEncoder(w).Encode(GenerationHandoffDirectory{
				Handoff: &GenerationHandoffReceipt{
					Operation: op,
					Reference: targetRef,
					Status:    "unknown",
					Reason:    "model_apply_unconfirmed",
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/generation":
			out := directory
			out.ActiveHandoff = &GenerationHandoffReceipt{
				Operation: "op-active",
				Reference: targetRef,
				Status:    "unknown",
				Reason:    "model_apply_unconfirmed",
			}
			_ = json.NewEncoder(w).Encode(out)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	cfg := Config{
		GenerationFile: filepath.Join(root, "generation.json"),
		ProjectControl: &ProjectControlConfig{URL: server.URL, ManagementTokenFile: key},
	}
	a := newTestHost(cfg, nil)
	a.client.HTTP = server.client
	a.integrations = IntegrationState{
		Loaded:           true,
		GenerationLoaded: true,
		Generation:       directory,
		Editor:           true,
		DraftMode:        "agent_bridge",
		BridgeKind:       "traex",
		ProfileID:        "agent-traex",
		Model:            "gpt-6.2",
		Saved:            &targetRef,
	}
	updates := make(chan func(), 32)
	a.dispatch = func(f func()) { updates <- f }

	a.switchAgentBridge()
	drainReading(t, updates, func() bool { return !a.integrations.Busy })

	if strings.Contains(a.integrations.Error, "仍使用原模型") {
		t.Fatalf("result_unknown must not claim switch was not applied: error=%q", a.integrations.Error)
	}
	if a.integrations.HandoffOperation == "" || a.integrations.Handoff.Handoff == nil || a.integrations.Handoff.Handoff.Status != "unknown" {
		t.Fatalf("expected unknown handoff preserved for reconciliation: op=%q handoff=%+v", a.integrations.HandoffOperation, a.integrations.Handoff.Handoff)
	}

	tt := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Padding(24).Children(func() { a.generationWorkspaceFor(c, false, true) })
	}, 1200, 820)
	tt.Frame()
	if !tt.HasText("正在确认使用的模型") {
		t.Fatalf("expected Settings UI to show 正在确认使用的模型, texts=%v", tt.Texts())
	}
	if tt.HasText("切换未生效，仍使用原模型") {
		t.Fatalf("Settings UI falsely claimed old model is still active: texts=%v", tt.Texts())
	}
}

func TestActiveHandoffReceiptPrefersGatewayConfirmingOverStaleLocalTerminal(t *testing.T) {
	s := IntegrationState{
		Handoff: GenerationHandoffDirectory{
			Handoff: &GenerationHandoffReceipt{Operation: "op-old", Status: "applied"},
		},
		Generation: GenerationDirectory{
			ActiveHandoff: &GenerationHandoffReceipt{Operation: "op-new", Status: "unknown"},
		},
	}
	got := s.activeHandoffReceipt()
	if got == nil || got.Operation != "op-new" || got.Status != "unknown" {
		t.Fatalf("expected gateway confirming ActiveHandoff to override stale local receipt, got %+v", got)
	}
}

func TestSwitchAgentBridgeNeedsSaveRecordsOperationAndPollsUnknownToApplied(t *testing.T) {
	root := t.TempDir()
	key := filepath.Join(root, "token")
	if err := os.WriteFile(key, []byte(strings.Repeat("m", 40)), 0o600); err != nil {
		t.Fatal(err)
	}
	activeRef := GenerationRef{ID: "agent-codex", Revision: 1}
	targetRef := GenerationRef{ID: "agent-traex", Revision: 1}
	directory := GenerationDirectory{
		Revision:         3,
		HandoffAvailable: true,
		Active:           &activeRef,
		AgentBridges: map[string]GenerationProfile{
			"codex": {Mode: "agent_bridge", BridgeKind: "codex", Model: "gpt-5.4"},
			"traex": {Mode: "agent_bridge", BridgeKind: "traex", Model: "gpt-6.2"},
		},
		Profiles: map[string][]GenerationRow{
			"agent-codex": {{Revision: 1, Digest: "d1", Profile: GenerationProfile{Mode: "agent_bridge", BridgeKind: "codex", Model: "gpt-5.4"}}},
		},
	}

	var opRecordedBeforePost bool
	var polledOp string
	cfg := Config{
		GenerationFile: filepath.Join(root, "generation.json"),
		ProjectControl: &ProjectControlConfig{ManagementTokenFile: key},
	}
	a := newTestHost(cfg, nil)
	server := newTestHTTP(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/v1/generation/profiles/"):
			_ = json.NewEncoder(w).Encode(map[string]any{"result": targetRef})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/generation/handoffs":
			if pending, err := a.loadGenerationOperations(); err == nil && len(pending) == 1 && pending[0].Kind == "handoffs" {
				opRecordedBeforePost = true
			}
			var body struct {
				OperationID string `json:"operation_id"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			_ = json.NewEncoder(w).Encode(GenerationHandoffDirectory{
				Handoff: &GenerationHandoffReceipt{
					Operation: body.OperationID,
					Reference: targetRef,
					Status:    "unknown",
				},
			})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/generation/handoffs/"):
			polledOp = strings.TrimPrefix(r.URL.Path, "/v1/generation/handoffs/")
			_ = json.NewEncoder(w).Encode(GenerationHandoffDirectory{
				Handoff: &GenerationHandoffReceipt{
					Operation: polledOp,
					Reference: targetRef,
					Status:    "applied",
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/generation":
			out := directory
			if polledOp != "" {
				out.Active = &targetRef
			} else {
				out.ActiveHandoff = &GenerationHandoffReceipt{
					Operation: "op-pending",
					Reference: targetRef,
					Status:    "unknown",
				}
			}
			_ = json.NewEncoder(w).Encode(out)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	a.config.ProjectControl.URL = server.URL
	a.client.HTTP = server.client
	a.integrations = IntegrationState{
		Loaded:           true,
		GenerationLoaded: true,
		Generation:       directory,
		Editor:           true,
		DraftMode:        "agent_bridge",
		BridgeKind:       "traex",
		ProfileID:        "agent-traex",
		Model:            "gpt-6.2",
		Saved:            nil, // triggers needsSave == true
	}
	updates := make(chan func(), 32)
	a.dispatch = func(f func()) { updates <- f }

	a.switchAgentBridge()
	// Wait until poll finishes and clears HandoffOperation.
	drainReading(t, updates, func() bool { return !a.integrations.Busy && a.integrations.HandoffOperation == "" })

	if !opRecordedBeforePost {
		t.Fatal("needsSave path did not persist local handoff operation before POST /v1/generation/handoffs")
	}
	if polledOp == "" {
		t.Fatal("switchAgentBridge did not poll unknown handoff to terminal applied state")
	}
	if a.integrations.Generation.Active == nil || *a.integrations.Generation.Active != targetRef {
		t.Fatalf("expected active updated to targetRef after poll, got %+v", a.integrations.Generation.Active)
	}
}

func TestPollGenerationHandoffUnlocksWhenFreshDirectoryConfirmsActive(t *testing.T) {
	root := t.TempDir()
	key := filepath.Join(root, "token")
	if err := os.WriteFile(key, []byte(strings.Repeat("m", 40)), 0o600); err != nil {
		t.Fatal(err)
	}
	targetRef := GenerationRef{ID: "agent-traex", Revision: 1}
	server := newTestHTTP(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/generation/handoffs/"):
			op := strings.TrimPrefix(r.URL.Path, "/v1/generation/handoffs/")
			_ = json.NewEncoder(w).Encode(GenerationHandoffDirectory{
				Handoff: &GenerationHandoffReceipt{Operation: op, Reference: targetRef, Status: "unknown"},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/generation":
			_ = json.NewEncoder(w).Encode(GenerationDirectory{
				Revision:         4,
				HandoffAvailable: true,
				Active:           &targetRef,
				ActiveHandoff:    nil,
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	cfg := Config{
		GenerationFile: filepath.Join(root, "generation.json"),
		ProjectControl: &ProjectControlConfig{URL: server.URL, ManagementTokenFile: key},
	}
	a := newTestHost(cfg, nil)
	a.client.HTTP = server.client
	a.integrations.Loaded, a.integrations.GenerationLoaded = true, true
	updates := make(chan func(), 32)
	a.dispatch = func(f func()) { updates <- f }

	a.pollGenerationHandoff("op-confirmed-by-dir")
	drainReading(t, updates, func() bool { return !a.integrations.Busy })

	if a.integrations.HandoffOperation != "" || a.integrations.Handoff.Handoff != nil {
		t.Fatalf("expected settings unlocked when fresh directory confirms active without ActiveHandoff: op=%q handoff=%+v",
			a.integrations.HandoffOperation, a.integrations.Handoff.Handoff)
	}
}

func TestGeminiProcessingChoiceKeepsOrderAndCurrentProcessor(t *testing.T) {
	g := GenerationDirectory{Active: &GenerationRef{ID: "existing-codex", Revision: 1},
		AgentBridges: map[string]GenerationProfile{}, AgentDefaults: map[string]AgentModelDefaults{}}
	for _, kind := range []string{"codex", "pi", "traex", "antigravity"} {
		g.AgentBridges[kind] = GenerationProfile{Mode: "agent_bridge", BridgeKind: kind, Model: "current " + kind}
		g.AgentDefaults[kind] = AgentModelDefaults{Model: "current " + kind}
	}
	g.AgentDefaults["antigravity"] = AgentModelDefaults{Model: "native configured Gemini", Provider: "google", Source: "agent_config", ConfigurationSource: "agy_cli_settings"}
	items := generationWorkspaceGroups(g, "agent_bridge")[0].Items
	for i, kind := range []string{"codex", "pi", "traex", "antigravity"} {
		if items[i].Icon != kind {
			t.Fatal("existing order changed", items)
		}
	}
	if items[3].Title != "Gemini CLI" || !strings.Contains(items[3].Detail, "agy CLI 默认配置") {
		t.Fatal("Gemini identity or model source missing", items[3])
	}
	a := newTestHost(Config{}, nil)
	a.integrations = IntegrationState{Loaded: true, GenerationLoaded: true, Generation: g,
		Connections: ConnectionsDirectory{Connections: []AgentConnection{{Kind: "codex", Status: "configured_pending_new_session"}, {Kind: "antigravity", Status: "configured_pending_new_session"}}}}
	a.chooseGenerationSource("agent_bridge")
	tt := ui.NewTester(func(c *ui.Context) { ui.Column(c).Fill().Children(func() { a.generationWorkspaceFor(c, false, true) }) }, 1200, 820)
	clickProjectUI(t, tt, "配置模型：agent-antigravity")
	if a.integrations.BridgeKind != "antigravity" || a.integrations.draftProfile().Model != "current antigravity" {
		t.Fatal("Gemini selection lost the native bridge profile")
	}
	if *a.integrations.Generation.Active != *g.Active {
		t.Fatal("browsing Gemini changed the current processor")
	}
	a.integrations.Connections.Connections[1].Status = "not_connected"
	if a.integrations.connectedProcessingAgent("antigravity") {
		t.Fatal("disconnected Gemini can be applied")
	}
}

func TestGenerationHandoffConfirmsThenRecoversOriginalOperationWithoutResending(t *testing.T) {
	root := t.TempDir()
	key := filepath.Join(root, "token")
	if err := os.WriteFile(key, []byte(strings.Repeat("m", 40)), 0600); err != nil {
		t.Fatal(err)
	}
	ref := GenerationRef{ID: "fast", Revision: 1}
	directory := GenerationDirectory{Revision: 5, HandoffAvailable: true, Active: &GenerationRef{ID: "old", Revision: 1},
		Profiles:    map[string][]GenerationRow{"fast": {{Revision: 1, Digest: "d", Profile: GenerationProfile{Mode: "provider", Provider: "openai", Model: "fast-model"}}}},
		Validations: map[string]GenerationValidation{"v": {Digest: "d", Status: "passed", Plain: true, Schema: true, Quality: true}}}
	var posts atomic.Int32
	var confirmed atomic.Bool
	server := newTestHTTP(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			posts.Add(1)
			var body struct {
				Profile  GenerationRef `json:"profile"`
				Expected int64         `json:"expected_revision"`
			}
			json.NewDecoder(r.Body).Decode(&body)
			if body.Profile != ref || body.Expected != 5 {
				t.Error("handoff changed reviewed profile/revision")
			}
			w.WriteHeader(503)
			return
		}
		if r.URL.Path == "/v1/generation" {
			value := directory
			if confirmed.Load() {
				value.Active = &ref
			}
			json.NewEncoder(w).Encode(value)
			return
		}
		value := GenerationHandoffDirectory{Pending: 12, Unknown: 1}
		if strings.Contains(r.URL.Path, "/handoffs/") {
			status := "unknown"
			if confirmed.Load() {
				status = "applied"
			}
			value.Handoff = &GenerationHandoffReceipt{Operation: strings.TrimPrefix(r.URL.Path, "/v1/generation/handoffs/"), Reference: ref, Status: status}
		}
		json.NewEncoder(w).Encode(value)
	})

	cfg := Config{GenerationFile: filepath.Join(root, "generation.json"), ProjectControl: &ProjectControlConfig{URL: server.URL, ManagementTokenFile: key}}
	a := newTestHost(cfg, nil)
	a.client.HTTP = server.client
	a.integrations.Loaded, a.integrations.GenerationLoaded = true, true
	a.integrations.Generation = directory
	updates := make(chan func(), 32)
	a.dispatch = func(f func()) { updates <- f }
	tt := ui.NewTester(func(c *ui.Context) { ui.Column(c).Fill().Padding(24).Children(func() { a.generationSettings(c) }) }, 1200, 820)
	clickProjectUI(t, tt, "切换")
	drainReading(t, updates, func() bool { return !a.integrations.HandoffLoading })
	tt.Frame()
	if a.integrations.Handoff.Pending != 12 || !tt.HasText("另有 1 个会话结果待核对。") {
		t.Fatal("missing actual backlog preview")
	}
	fixtureImage(t, tt, "generation-handoff-modal")
	clickProjectUI(t, tt, "取消")
	if posts.Load() != 0 || a.integrations.HandoffOpen {
		t.Fatal("cancelling preview mutated model")
	}
	clickProjectUI(t, tt, "切换")
	drainReading(t, updates, func() bool { return !a.integrations.HandoffLoading })
	tt.Frame()
	clickProjectUI(t, tt, "确认启用")
	drainReading(t, updates, func() bool { return !a.integrations.Busy })
	if posts.Load() != 1 || a.integrations.HandoffOperation == "" {
		t.Fatal("lost reply discarded original handoff")
	}
	pending, err := a.loadGenerationOperations()
	if err != nil || len(pending) != 1 || pending[0].Kind != "handoffs" {
		t.Fatal("missing durable original operation", err)
	}
	confirmed.Store(true)
	reopened := newTestHost(cfg, nil)
	reopened.client.HTTP = server.client
	reopened.integrations.Generation = directory
	reopened.dispatch = a.dispatch
	reopened.reviewPendingGeneration(pending[0])
	drainReading(t, updates, func() bool { return !reopened.integrations.Busy })
	if posts.Load() != 1 || reopened.integrations.HandoffOperation != "" || reopened.integrations.Generation.Active == nil || *reopened.integrations.Generation.Active != ref {
		t.Fatal("reopen did not reconcile without another POST")
	}
	reopened.integrations.Handoff.Handoff = &GenerationHandoffReceipt{Operation: "op-reconciling", Reference: ref, Status: "reconciling"}
	reconcilingView := ui.NewTester(func(c *ui.Context) { ui.Column(c).Fill().Children(func() { reopened.generationHandoffStatus(c) }) }, 1200, 820)
	if !reconcilingView.HasText("正在恢复剩余会话提炼") {
		t.Fatalf("missing reconciling handoff label; texts=%v", reconcilingView.Texts())
	}
}

func TestGenerationParameterDraftLabelsSavedValidation(t *testing.T) {
	a := settingsFixture()
	a.page = "设置"
	a.access.SettingsSection = "记忆提炼"
	row := GenerationRow{Revision: 1, Digest: "original", Profile: GenerationProfile{Mode: "provider", Provider: "ollama", Model: "synthetic", Endpoint: "http://127.0.0.1:11434"}}
	a.integrations = IntegrationState{Loaded: true, GenerationLoaded: true, Editor: true, GenerationProviderDialog: true, Generation: GenerationDirectory{Profiles: map[string][]GenerationRow{"local": {row}}, Validations: map[string]GenerationValidation{"v": {Status: "passed", Digest: "original", Plain: true, Schema: true, Quality: true}}}}
	a.integrations.editProfile("local", row)
	a.integrations.MaxOutputTokens = "8192"
	tt := ui.NewTester(a.View, 1200, 820)
	if !tt.HasText("已保存配置的原验证：验证通过") {
		t.Fatal("changed parameters displayed an unqualified validation success")
	}
}
