package settings

import (
	"encoding/json"
	"maps"
	"net/http"
	"path/filepath"
	"strings"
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
	tt := ui.NewTester(func(c *ui.Context) { a.generationProfileRows(c) }, 1200, 820)
	assertHasText(t, tt, "Codex CLI", "session-model · medium · fast")
	require(t, !(tt.HasText("obsolete-model") || tt.HasText("当前模型 · session-model · medium · fast")), "bridge rendered as a fixed model")
	require(t, !(tt.HasText("Ollama")), "inactive provider form rendered alongside bridge")
	activeBefore := a.integrations.Generation.Active
	a.integrations.DraftMode = "provider"
	tt.Frame()
	assertHasText(t, tt, "Ollama", "instruct", "thinking", "配置模型：one", "配置模型：two")
	require(t, a.integrations.Generation.Active == activeBefore, "viewing another mode changed active configuration")
	groups := generationWorkspaceGroups(a.integrations.Generation, "provider")
	require(t, !(len(groups) != 1 || len(groups[0].Items) != 2), "provider connection duplicated", groups)
	// Grouping preserves two independent model editors and delete actions.
	clickProjectUI(t, tt, "配置模型：two")
	require(t, !(a.integrations.ProfileID != "two" || a.integrations.Model != "thinking"), "group selected another config")
}

func TestGenerationProviderEndpointsRemainDistinct(t *testing.T) {
	g := GenerationDirectory{Profiles: map[string][]GenerationRow{
		"one": {{Profile: GenerationProfile{Mode: "provider", Provider: "ollama", Endpoint: "http://localhost:11434", Model: "one"}}},
		"two": {{Profile: GenerationProfile{Mode: "provider", Provider: "ollama", Endpoint: "http://localhost:11435", Model: "two"}}},
	}}
	groups := generationWorkspaceGroups(g, "provider")
	require(t, !(len(groups) != 2 || groups[0].Title == groups[1].Title), "different provider connections collapsed", groups)
}

func providerChoiceFixture() GenerationDirectory {
	return GenerationDirectory{
		Active: &GenerationRef{ID: "current-api", Revision: 1},
		Profiles: map[string][]GenerationRow{
			"current-api":   {{Revision: 1, Digest: "current", Profile: GenerationProfile{Mode: "provider", Provider: "ollama", Model: "current-model", Endpoint: "http://localhost:11434"}}},
			"candidate-api": {{Revision: 2, Digest: "ready", Profile: GenerationProfile{Mode: "provider", Provider: "ollama", Model: "candidate-model", Endpoint: "http://localhost:11434"}}},
			"unchecked-api": {{Revision: 3, Digest: "unchecked", Profile: GenerationProfile{Mode: "provider", Provider: "ollama", Model: "unchecked-model", Endpoint: "http://localhost:11434"}}},
		},
		Validations: map[string]GenerationValidation{
			"v": {Digest: "ready", Status: "passed", Plain: true, Schema: true, Quality: true},
		},
	}
}

func TestProviderRadioKeepsConfigurationAndDeletionIndependent(t *testing.T) {
	a := newTestHost(Config{}, nil)
	g := providerChoiceFixture()
	s := &a.integrations
	s.Loaded, s.GenerationLoaded, s.Generation = true, true, g
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Children(func() { a.generationConfiguration(c) })
	}, 1200, 820)
	if _, visible := tt.Find("切换"); visible || s.ProviderChoiceID != "" {
		t.Fatalf("active provider should be the default radio without a switch button: %v", tt.Texts())
	}
	clickProjectUI(t, tt, "选择模型：unchecked-api")
	if _, visible := tt.Find("切换"); visible {
		clickProjectUI(t, tt, "切换")
	}
	require(t, !(s.Busy || *s.Generation.Active != *g.Active), "unchecked provider could be used")
	clickProjectUI(t, tt, "选择模型：candidate-api")
	require(t, !(s.ProviderChoiceID != "candidate-api" || *s.Generation.Active != *g.Active), "radio selection changed the active provider")
	if _, visible := tt.Find("切换"); !visible {
		t.Fatalf("validated candidate did not show a bottom switch: %v", tt.Texts())
	}
	clickProjectUI(t, tt, "配置模型：current-api")
	require(t, !(!s.GenerationProviderDialog || s.ProviderChoiceID != "candidate-api" || *s.Generation.Active != *g.Active), "configuration changed the radio choice")
	s.Model = "unsaved-model"
	tt.Frame()
	clickProjectUI(t, tt, "取消修改")
	require(t, !(s.Model != "current-model" || s.ProviderChoiceID != "candidate-api"), "discarding edits changed the pending radio or retained the draft")
	clickProjectUI(t, tt, "关闭 Provider 配置")
	require(t, !(s.GenerationProviderDialog || s.ProviderChoiceID != "candidate-api"), "cancelling configuration lost the pending radio")
	clickProjectUI(t, tt, "删除模型：unchecked-api")
	require(t, !(!s.DeleteOpen || s.DeleteProfile == nil || s.DeleteProfile.ID != "unchecked-api" || s.ProviderChoiceID != "candidate-api"), "delete review changed the pending radio or targeted the wrong profile")
	clickProjectUI(t, tt, "取消")
	require(t, !(s.DeleteOpen || s.ProviderChoiceID != "candidate-api" || *s.Generation.Active != *g.Active || len(s.Generation.Profiles["unchecked-api"]) != 1), "cancelling delete changed a profile or radio selection")
	clickProjectUI(t, tt, "选择模型：current-api")
	if _, visible := tt.Find("切换"); visible || s.ProviderChoiceID != "" {
		t.Fatal("returning to active provider should remove the pending choice")
	}
}

func TestProviderFirstSetupUsesUnifiedDialogAndExplicitChoice(t *testing.T) {
	a := newTestHost(Config{}, nil)
	a.initialSetup = true
	g := providerChoiceFixture()
	g.Active = nil
	a.integrations = IntegrationState{Loaded: true, GenerationLoaded: true, Generation: g}
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Children(func() { a.generationConfiguration(c) })
	}, 1200, 820)
	clickProjectUI(t, tt, "选择模型：candidate-api")
	requiref(t, !(a.integrations.ProviderChoiceID != "candidate-api" || !tt.HasText("启用")), "first setup lost explicit candidate selection: %v", tt.Texts())
	clickProjectUI(t, tt, "配置模型：candidate-api")
	requiref(t, !(a.integrations.ProfileID != "candidate-api" || !a.integrations.GenerationProviderDialog || !tt.HasText("供应商协议")), "first setup did not open unified provider dialog: %v", tt.Texts())
}

func TestProcessingSourcesDoNotEnableWhileConfiguring(t *testing.T) {
	a := newTestHost(Config{}, nil)
	active := &GenerationRef{ID: "codex", Revision: 1}
	a.integrations.Loaded, a.integrations.GenerationLoaded = true, true
	a.integrations.Generation = GenerationDirectory{Active: active,
		Profiles: map[string][]GenerationRow{
			"codex":    {{Revision: 1, Profile: GenerationProfile{Mode: "agent_bridge", BridgeKind: "codex", Model: "native"}}},
			"provider": {{Revision: 1, Digest: "p", Profile: GenerationProfile{Mode: "provider", Provider: "ollama", Endpoint: "http://localhost:11434", Model: "target"}}},
		}, AgentBridges: map[string]GenerationProfile{"codex": {Mode: "agent_bridge", BridgeKind: "codex", Model: "native"}},
		Validations: map[string]GenerationValidation{"p": {Digest: "p", Status: "passed", Plain: true, Schema: true, Quality: true}},
	}
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Children(func() {
			a.generationConfiguration(c)
			a.globalToolEvidenceSettings(c)
		})
	}, 1200, 820)
	clickProjectUI(t, tt, "模型 API")
	require(t, a.integrations.Generation.Active == active && a.integrations.DraftMode == "provider", "source switch changed active runtime")
	clickProjectUI(t, tt, "配置模型：provider")
	require(t, tt.HasText("供应商协议"), "provider dialog did not open")
	a.integrations.Model, a.integrations.APIKey, a.integrations.Temperature = "private-draft-model", "unsaved-key", "0"
	require(t, !a.integrations.cleanSaved(), "unsaved candidate considered eligible to enable")
	tt.Frame()
	clickProjectUI(t, tt, "取消修改")
	require(t, !(a.integrations.Model != "target" || a.integrations.APIKey != "" || a.integrations.Generation.Active != active), "discard did not restore saved candidate")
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
	tt := ui.NewTester(func(c *ui.Context) { ui.Column(c).Fill().Children(func() { a.generationConfiguration(c) }) }, 1200, 820)
	requiref(t, tt.HasText("未检测到 CLI"), "unavailable Agent CLI missing status: %v", tt.Texts())
	requiref(t, !(tt.HasText("未验证") || tt.HasText("已验证") || tt.HasText("验证（会消耗额度）")), "regular Settings Agent CLI list should not clutter with validation badges: %v", tt.Texts())
	clickProjectUI(t, tt, "配置模型：agent-pi")
	requiref(t, !(a.integrations.BridgeKind != "pi" || !tt.HasText("验证并启用") || a.integrations.Generation.Active != nil), "locally detected Agent did not open its candidate editor: bridge=%q texts=%v", a.integrations.BridgeKind, tt.Texts())
	if _, hasTraexToggle := tt.Find("配置模型：agent-traex"); hasTraexToggle {
		t.Fatalf("unavailable CLI should not render expand toggle")
	}
	clickProjectUI(t, tt, "TRAE CLI")
	require(t, a.integrations.BridgeKind == "pi", "unavailable CLI could be selected")
	clickProjectUI(t, tt, "配置模型：agent-codex")
	require(t, !(a.integrations.BridgeKind != "codex" || !tt.HasText("验证并启用") || a.integrations.Generation.Active != nil), "available Codex CLI did not open its candidate editor")
}

func TestAgentPickerFollowSavesAndValidatesUpdatedDefaultBeforeHandoff(t *testing.T) {
	root := t.TempDir()
	a := newTestHost(Config{GenerationFile: filepath.Join(root, "generation.json"), ProjectControl: beta3ControlConfig(t, root)}, nil)
	active := GenerationRef{ID: "agent-traex", Revision: 1}
	candidate := GenerationRef{ID: "existing-codex", Revision: 3}
	defaults := AgentModelDefaults{Model: "gpt-6.2-sol", ReasoningEffort: "low"}
	directory := GenerationDirectory{
		Revision:      4,
		Active:        &active,
		AgentDefaults: map[string]AgentModelDefaults{"codex": defaults},
		AgentBridges: map[string]GenerationProfile{
			"codex": {Mode: "agent_bridge", BridgeKind: "codex", Model: defaults.Model},
			"traex": {Mode: "agent_bridge", BridgeKind: "traex", Model: "GPT-6.1-Sol"},
		},
		Profiles: map[string][]GenerationRow{
			"existing-codex": {{Revision: 2, Digest: "old-codex", Profile: GenerationProfile{Mode: "agent_bridge", BridgeKind: "codex", Model: "gpt-6.1-sol"}}},
			"agent-traex":    {{Revision: 1, Digest: "traex", Profile: GenerationProfile{Mode: "agent_bridge", BridgeKind: "traex", Model: "GPT-6.1-Sol"}}},
		},
	}
	var saved GenerationProfile
	var saves, validations, posts int
	var validated, activated GenerationRef
	a.client.HTTP = &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /api/generation/agent-models":
			// A failure to enumerate custom models must still allow follow mode.
			w.WriteHeader(http.StatusServiceUnavailable)
		case "PUT /api/generation/profiles/existing-codex":
			saves++
			var body struct {
				Profile GenerationProfile `json:"profile"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			saved = body.Profile
			directory.Profiles = maps.Clone(directory.Profiles)
			directory.Profiles[candidate.ID] = append(directory.Profiles[candidate.ID], GenerationRow{
				Revision: candidate.Revision, Digest: "new-codex", Profile: saved,
			})
			_ = writeJSON(w, map[string]any{"result": candidate})
		case "POST /api/generation/validate":
			validations++
			var body struct {
				Operation string        `json:"operation_id"`
				Profile   GenerationRef `json:"profile"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			validated = body.Profile
			receipt := GenerationValidation{
				Status: "passed", Reference: &validated, Digest: "new-codex", AgentDefaults: &defaults,
				Plain: true, Schema: true, Quality: true,
			}
			directory.Validations = map[string]GenerationValidation{body.Operation: receipt}
			_ = writeJSON(w, receipt)
		case "POST /api/generation/activate":
			posts++
			var body struct {
				Operation string        `json:"operation_id"`
				Profile   GenerationRef `json:"profile"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			activated = body.Profile
			directory.Active = &activated
			_ = writeJSON(w, map[string]any{"ok": true, "applied": true, "active_committed": true, "operation_id": body.Operation})
		case "GET /api/generation":
			_ = writeJSON(w, directory)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	})}
	updates := make(chan func(), 16)
	a.dispatch = func(fn func()) { updates <- fn }
	s := &a.integrations
	s.Loaded, s.GenerationLoaded = true, true
	s.Generation = directory
	a.chooseGenerationSource("agent_bridge")

	tt := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Children(func() { a.generationConfiguration(c) })
	}, 1200, 820)
	if _, visible := tt.Find("切换"); visible {
		t.Fatalf("unified accordion interaction should not show a bottom switch bar: %v", tt.Texts())
	}
	clickAndDrain(t, tt, updates, "配置模型：existing-codex", func() bool { return !s.AgentModelPicker.Loading })
	requiref(t, !(!tt.HasText("当前 CLI 设置为 gpt-6.2-sol · low") || !tt.HasText("验证并启用")), "updated CLI default was not offered as a follow candidate: %v", tt.Texts())
	clickProjectUI(t, tt, "配置模型：existing-codex")
	require(t, !(s.AgentModelPicker.ID != "" || s.Busy || *s.Generation.Active != active), "expanding and collapsing alone started a switch")
	clickAndDrain(t, tt, updates, "Codex CLI", func() bool { return !s.AgentModelPicker.Loading })
	requiref(t, s.AgentModelPicker.ID == candidate.ID && *s.Generation.Active == active && !s.Busy, "clicking row should expand without switching active: %v", tt.Texts())
	clickProjectUI(t, tt, "验证并启用")
	drainAndFrame(t, tt, updates, func() bool { return !s.Busy && s.Generation.Active != nil && *s.Generation.Active == candidate })
	requiref(t, !(saved.Model != defaults.Model || saved.AgentModelMode != "" || saved.ReasoningEffort != "" || validated != candidate), "expected latest CLI default saved and validated in follow mode: saved=%+v validated=%+v", saved, validated)
	requiref(t, !(tt.HasText("模型设置")), "activating candidate should collapse inline editor: %v", tt.Texts())
	requiref(t, !(saves != 1 || validations != 1 || posts != 1), "choice repeated requests: saves=%d validations=%d activations=%d", saves, validations, posts)
	requiref(t, !(activated != candidate || s.Generation.Active == nil || *s.Generation.Active != candidate), "expected activation to revision 3, got activated=%+v active=%+v", activated, s.Generation.Active)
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
			require(t, !(s.draftProfile() != profile || !s.cleanSaved()), "editing changed the selected Agent or invalidated its unchanged revision", s.draftProfile())
			raw, err := json.Marshal(s.draftProfile())
			requireNoErr(t, err)
			var decoded GenerationProfile
			require(t, !(json.Unmarshal(raw, &decoded) != nil || decoded != profile), "bridge identity lost in management request")
			s.BridgeKind = map[string]string{"codex": "traex", "pi": "codex", "traex": "pi"}[kind]
			require(t, !(s.cleanSaved()), "switching Agent reused validation from a different bridge")
		})
	}
}

func TestAgentBridgeFollowDraftTracksNativeDefaultSnapshot(t *testing.T) {
	for _, kind := range []string{"codex", "pi", "traex"} {
		t.Run(kind, func(t *testing.T) {
			a := newTestHost(Config{}, nil)
			a.integrations = IntegrationState{Editor: true, Loaded: true, DraftMode: "agent_bridge", BridgeKind: kind, Model: "obsolete-saved-model", ProfileID: "new", Generation: GenerationDirectory{AgentBridges: map[string]GenerationProfile{kind: {Mode: "agent_bridge", BridgeKind: kind, Model: "native-current", BridgeProvider: "deepseek"}}}}
			require(t, a.integrations.draftProfile().Model == "native-current", "save reused old model")
			profile := a.integrations.Generation.AgentBridges[kind]
			profile.Model = "native-next"
			a.integrations.Generation.AgentBridges[kind] = profile
			require(t, a.integrations.draftProfile().Model == "native-next", "Agent default change was not reflected")
		})
	}
}

func TestAgentValidationDoesNotClaimAnOldDefaultIsStillVerified(t *testing.T) {
	ref := &GenerationRef{ID: "agent", Revision: 1}
	actual := AgentModelDefaults{Model: "current", Provider: "trae", ReasoningEffort: "medium"}
	g := GenerationDirectory{Profiles: map[string][]GenerationRow{"agent": {{Revision: 1, Digest: "one", Profile: GenerationProfile{Mode: "agent_bridge", BridgeKind: "traex", Model: "historical"}}}}, AgentDefaults: map[string]AgentModelDefaults{"traex": actual}, Validations: map[string]GenerationValidation{"v": {Digest: "one", RegisteredRevision: 1, Status: "passed", Plain: true, Schema: true, Quality: true, AgentDefaults: &actual}}}
	require(t, g.validated(ref), "matching native default validation lost")
	next := actual
	next.Model = "next"
	g.AgentDefaults["traex"] = next
	require(t, !(g.validated(ref)), "changed native model inherited old validation")
	require(t, g.Validations["v"].AgentDefaults.Model == "current", "historical validation was rewritten")
}

func TestAntigravityProcessingChoiceKeepsOrderAndCurrentProcessor(t *testing.T) {
	g := GenerationDirectory{Active: &GenerationRef{ID: "existing-codex", Revision: 1},
		AgentBridges: map[string]GenerationProfile{}, AgentDefaults: map[string]AgentModelDefaults{},
		AgentCatalogKinds: []string{"codex", "pi", "traex", "antigravity"}}
	for _, kind := range []string{"codex", "pi", "traex", "antigravity"} {
		g.AgentBridges[kind] = GenerationProfile{Mode: "agent_bridge", BridgeKind: kind, Model: "current " + kind}
		g.AgentDefaults[kind] = AgentModelDefaults{Model: "current " + kind}
	}
	g.AgentDefaults["antigravity"] = AgentModelDefaults{Model: "Gemini 4 Neon (XHigh)", Provider: "google", ReasoningEffort: "xhigh", Source: "agent_config", ConfigurationSource: "agy_cli_settings"}
	items := generationWorkspaceGroups(g, "agent_bridge")[0].Items
	for i, kind := range []string{"codex", "pi", "traex", "antigravity"} {
		require(t, items[i].Icon == kind, "existing order changed", items)
	}
	require(t, items[3].Title == "Antigravity CLI" && items[3].Detail == "Gemini 4 Neon (XHigh) · agy 默认配置", "Antigravity identity, deduplicated effort or model source wrong", items[3])
	a := newTestHost(Config{}, nil)
	a.integrations = IntegrationState{Loaded: true, GenerationLoaded: true, Generation: g,
		Connections: ConnectionsDirectory{Connections: []AgentConnection{{Kind: "codex", Status: "configured_pending_new_session"}, {Kind: "antigravity", Status: "configured_pending_new_session"}}}}
	a.chooseGenerationSource("agent_bridge")
	tt := ui.NewTester(func(c *ui.Context) { ui.Column(c).Fill().Children(func() { a.generationConfiguration(c) }) }, 1200, 820)
	clickProjectUI(t, tt, "Antigravity CLI")
	_, hasBottomSwitch := tt.Find("切换")
	requiref(t, a.integrations.AgentModelPicker.ID == "agent-antigravity" && tt.HasText("验证并启用") && !hasBottomSwitch, "clicking Antigravity row should expand inline panel: %v", tt.Texts())
	require(t, *a.integrations.Generation.Active == *g.Active, "expanding Antigravity changed the current processor before confirmation")
	clickProjectUI(t, tt, "配置模型：agent-antigravity")
	requiref(t, a.integrations.AgentModelPicker.ID == "", "toggling Antigravity row again should collapse panel: %+v", a.integrations.AgentModelPicker)
	require(t, *a.integrations.Generation.Active == *g.Active, "toggling Antigravity picker changed the current processor")
	a.closeAgentModelPicker()
	a.integrations.Connections.Connections[1].Status = "not_connected"

	active := GenerationRef{ID: "agent-antigravity", Revision: 4}
	legacy := g.AgentBridges["antigravity"]
	a.integrations.Generation.Active = &active
	a.integrations.Generation.Profiles = map[string][]GenerationRow{
		active.ID: {{Revision: active.Revision, Profile: legacy}},
	}
	a.integrations.Generation.AgentBridges = nil
	a.integrations.Generation.AgentCatalogKinds = nil
	a.integrations.AgentChoiceID = ""
	tt.Frame()
	requiref(t, !(!tt.HasText("Antigravity CLI") || !tt.HasText("使用中") || tt.HasText("切换")), "historical active Antigravity was hidden or showed switch: %v", tt.Texts())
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
	require(t, tt.HasText("已保存配置的原验证：验证通过"), "changed parameters displayed an unqualified validation success")
}

func TestGenerationValidationShowsSpecificBridgeReasonAndDiagnosticLine(t *testing.T) {
	a := settingsFixture()
	a.page = "设置"
	a.access.SettingsSection = "记忆提炼"
	row := GenerationRow{Revision: 1, Digest: "d-traex", Profile: GenerationProfile{Mode: "agent_bridge", BridgeKind: "traex", Model: "DeepSeek-V4.1-Flash", AgentModelMode: "custom", ReasoningEffort: "low"}}
	val := GenerationValidation{
		Status:          "failed",
		Digest:          "d-traex",
		ErrorCode:       "traex_tools_not_isolated",
		BridgeErrorCode: "traex_tools_not_isolated",
		FailedPhase:     "plain",
		HTTPStatus:      409,
		ElapsedMs:       120,
	}
	a.integrations = IntegrationState{
		Loaded: true, GenerationLoaded: true, ProfileID: "agent-traex", DraftMode: "agent_bridge",
		BridgeKind: "traex", Model: "DeepSeek-V4.1-Flash", AgentModelMode: "custom", ReasoningEffort: "low",
		Saved: &GenerationRef{ID: "agent-traex", Revision: 1},
		Generation: GenerationDirectory{
			Profiles:          map[string][]GenerationRow{"agent-traex": {row}},
			AgentBridges:      map[string]GenerationProfile{"traex": row.Profile},
			AgentCatalogKinds: []string{"traex"},
			Validations:       map[string]GenerationValidation{"op-1": val},
		},
		AgentModelPicker:    agentModelPicker{ID: "agent-traex", Draft: row.Profile},
		ValidationOperation: "op-1",
		Validation:          val,
	}
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Children(func() { a.generationValidationStatusFor(c, false) })
	}, 800, 240)
	requiref(t, tt.HasText("当前 TRAE CLI 缺少必需的工具隔离参数，请更新 TRAE CLI 或改用其他提炼方式。"), "missing traex isolation message: %v", tt.Texts())
	diag := generationValidationDiagnosticLine(val)
	requiref(t, strings.Contains(diag, "失败阶段：基础对话校验") && strings.Contains(diag, "HTTP 409") && strings.Contains(diag, "错误码：traex_tools_not_isolated"), "unexpected diagnostic line: %q", diag)
	requiref(t, tt.HasText(diag), "diagnostic line not rendered: %v", tt.Texts())
}
