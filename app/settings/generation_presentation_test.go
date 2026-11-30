package settings

import (
	"encoding/json"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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

func providerChoiceFixture() GenerationDirectory {
	return GenerationDirectory{
		Active: &GenerationRef{ID: "current-api", Revision: 1}, HandoffAvailable: true,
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
		ui.Column(c).Fill().Children(func() { a.generationConfigurationFor(c, false, true) })
	}, 1200, 820)
	if _, visible := tt.Find("切换"); visible || s.ProviderChoiceID != "" {
		t.Fatalf("active provider should be the default radio without a switch button: %v", tt.Texts())
	}
	clickProjectUI(t, tt, "选择模型：unchecked-api")
	if _, visible := tt.Find("切换"); visible {
		clickProjectUI(t, tt, "切换")
	}
	if s.HandoffOpen || s.Busy || *s.Generation.Active != *g.Active {
		t.Fatal("unchecked provider could be used")
	}
	clickProjectUI(t, tt, "选择模型：candidate-api")
	if s.ProviderChoiceID != "candidate-api" || s.HandoffOpen || *s.Generation.Active != *g.Active {
		t.Fatal("radio selection changed the active provider")
	}
	if _, visible := tt.Find("切换"); !visible {
		t.Fatalf("validated candidate did not show a bottom switch: %v", tt.Texts())
	}
	clickProjectUI(t, tt, "配置模型：current-api")
	if !s.GenerationProviderDialog || s.ProviderChoiceID != "candidate-api" || *s.Generation.Active != *g.Active {
		t.Fatal("configuration changed the radio choice")
	}
	s.Model = "unsaved-model"
	tt.Frame()
	clickProjectUI(t, tt, "取消修改")
	if s.Model != "current-model" || s.ProviderChoiceID != "candidate-api" {
		t.Fatal("discarding edits changed the pending radio or retained the draft")
	}
	clickProjectUI(t, tt, "关闭 Provider 配置")
	if s.GenerationProviderDialog || s.ProviderChoiceID != "candidate-api" {
		t.Fatal("cancelling configuration lost the pending radio")
	}
	clickProjectUI(t, tt, "删除模型：unchecked-api")
	if !s.DeleteOpen || s.DeleteProfile == nil || s.DeleteProfile.ID != "unchecked-api" || s.ProviderChoiceID != "candidate-api" {
		t.Fatal("delete review changed the pending radio or targeted the wrong profile")
	}
	clickProjectUI(t, tt, "取消")
	if s.DeleteOpen || s.ProviderChoiceID != "candidate-api" || *s.Generation.Active != *g.Active || len(s.Generation.Profiles["unchecked-api"]) != 1 {
		t.Fatal("cancelling delete changed a profile or radio selection")
	}
	clickProjectUI(t, tt, "选择模型：current-api")
	if _, visible := tt.Find("切换"); visible || s.ProviderChoiceID != "" {
		t.Fatal("returning to active provider should remove the pending choice")
	}
}

func TestProviderFirstSetupKeepsExplicitCandidateSelection(t *testing.T) {
	a := newTestHost(Config{}, nil)
	a.initialSetup = true
	g := providerChoiceFixture()
	g.Active = nil
	a.integrations = IntegrationState{Loaded: true, GenerationLoaded: true, Generation: g}
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Children(func() { a.generationConfigurationFor(c, true, true) })
	}, 1200, 820)
	clickProjectUI(t, tt, "配置模型：candidate-api")
	if a.integrations.ProfileID != "candidate-api" || !tt.HasText("设为待启用") || !tt.HasText("供应商协议") {
		t.Fatalf("first setup lost explicit candidate selection and setup controls: %v", tt.Texts())
	}
	if _, visible := tt.Find("选择模型：candidate-api"); visible || a.integrations.ProviderChoiceID != "" || a.integrations.Generation.Active != nil {
		t.Fatal("regular provider radio leaked into first setup")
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
	if a.integrations.BridgeKind != "pi" || !tt.HasText("验证并启用") || a.integrations.Generation.Active != nil {
		t.Fatalf("locally detected Agent did not open its candidate editor: bridge=%q texts=%v", a.integrations.BridgeKind, tt.Texts())
	}
	clickProjectUI(t, tt, "配置模型：agent-traex")
	if a.integrations.BridgeKind != "pi" {
		t.Fatal("unavailable CLI could be selected")
	}
	clickProjectUI(t, tt, "配置模型：agent-codex")
	if a.integrations.BridgeKind != "codex" || !tt.HasText("验证并启用") || a.integrations.Generation.Active != nil {
		t.Fatal("available Codex CLI did not open its candidate editor")
	}
}

func TestAgentPickerFollowSavesAndValidatesUpdatedDefaultBeforeHandoff(t *testing.T) {
	root := t.TempDir()
	a := newTestHost(Config{GenerationFile: filepath.Join(root, "generation.json"), ProjectControl: beta3ControlConfig(t, root)}, nil)
	active := GenerationRef{ID: "agent-traex", Revision: 1}
	candidate := GenerationRef{ID: "existing-codex", Revision: 3}
	defaults := AgentModelDefaults{Model: "gpt-6.2-sol", ReasoningEffort: "low"}
	directory := GenerationDirectory{
		Revision:         4,
		HandoffAvailable: true,
		Active:           &active,
		AgentDefaults:    map[string]AgentModelDefaults{"codex": defaults},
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
	var validated GenerationRef
	var handoff GenerationHandoffReceipt
	a.client.HTTP = &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /v1/generation/agent-models":
			// A failure to enumerate custom models must still allow follow mode.
			w.WriteHeader(http.StatusServiceUnavailable)
		case "PUT /v1/generation/profiles/existing-codex":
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
			_ = json.NewEncoder(w).Encode(map[string]any{"result": candidate})
		case "POST /v1/generation/validations":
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
			_ = json.NewEncoder(w).Encode(receipt)
		case "GET /v1/generation/handoffs":
			_ = json.NewEncoder(w).Encode(GenerationHandoffDirectory{})
		case "POST /v1/generation/handoffs":
			posts++
			var body struct {
				Operation string        `json:"operation_id"`
				Profile   GenerationRef `json:"profile"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			handoff = GenerationHandoffReceipt{Operation: body.Operation, Reference: body.Profile, Status: "applied"}
			directory.Active = &handoff.Reference
			_ = json.NewEncoder(w).Encode(GenerationHandoffDirectory{Handoff: &handoff})
		case "GET /v1/generation/handoffs/" + handoff.Operation:
			_ = json.NewEncoder(w).Encode(GenerationHandoffDirectory{Handoff: &handoff})
		case "GET /v1/generation":
			_ = json.NewEncoder(w).Encode(directory)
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
		ui.Column(c).Fill().Children(func() { a.generationConfigurationFor(c, false, true) })
	}, 1200, 820)
	if _, visible := tt.Find("切换"); visible || s.AgentChoiceID != "" {
		t.Fatalf("active row should be the initial selection: %v", tt.Texts())
	}
	clickProjectUI(t, tt, "配置模型：existing-codex")
	drainReading(t, updates, func() bool { return !s.AgentModelPicker.Loading })
	tt.Frame()
	if !tt.HasText("当前 CLI 设置为 gpt-6.2-sol / low") || !tt.HasText("验证并启用") {
		t.Fatalf("updated CLI default was not offered as a follow candidate: %v", tt.Texts())
	}
	clickProjectUI(t, tt, "取消")
	if s.AgentModelPicker.ID != "" || s.AgentChoiceID != "" || s.Busy || *s.Generation.Active != active {
		t.Fatal("configuration alone started a switch")
	}
	clickProjectUI(t, tt, "选择 Codex CLI")
	tt.Frame()
	if s.AgentChoiceID != candidate.ID || *s.Generation.Active != active || s.Busy || s.AgentModelPicker.ID != "" {
		t.Fatalf("radio selection should only update the pending choice: %v", tt.Texts())
	}
	if _, visible := tt.Find("切换"); !visible {
		t.Fatalf("missing bottom switch for selected Codex: %v", tt.Texts())
	}
	clickProjectUI(t, tt, "配置模型：agent-traex")
	drainReading(t, updates, func() bool { return !s.AgentModelPicker.Loading })
	tt.Frame()
	if s.AgentModelPicker.ID != active.ID || s.AgentChoiceID != candidate.ID {
		t.Fatalf("opening the active model configuration changed the pending radio: %v", tt.Texts())
	}
	clickProjectUI(t, tt, "取消")
	if s.AgentModelPicker.ID != "" || s.AgentChoiceID != candidate.ID {
		t.Fatal("cancelling configuration lost the pending radio")
	}
	clickProjectUI(t, tt, "选择 TRAE CLI")
	tt.Frame()
	if _, visible := tt.Find("切换"); visible || *s.Generation.Active != active {
		t.Fatalf("returning to the active radio should remove the switch: %v", tt.Texts())
	}
	clickProjectUI(t, tt, "选择 Codex CLI")
	clickProjectUI(t, tt, "切换")
	if _, visible := tt.Find("切换"); visible {
		clickProjectUI(t, tt, "切换")
	}
	drainReading(t, updates, func() bool { return !s.Busy && s.HandoffReady })
	tt.Frame()
	if saved.Model != defaults.Model || saved.AgentModelMode != "" || saved.ReasoningEffort != "" || validated != candidate {
		t.Fatalf("expected latest CLI default saved and validated in follow mode: saved=%+v validated=%+v", saved, validated)
	}
	if s.Generation.Active == nil || *s.Generation.Active != active || handoff.Operation != "" {
		t.Fatalf("review prematurely changed the active generation: %v", s.Generation.Active)
	}
	if tt.HasText("模型设置") {
		t.Fatalf("switching the selected row opened its configuration editor: %v", tt.Texts())
	}
	clickProjectUI(t, tt, "取消")
	if s.HandoffOpen || *s.Generation.Active != active {
		t.Fatal("cancelling confirmation changed the current revision")
	}
	clickProjectUI(t, tt, "选择 Codex CLI")
	clickProjectUI(t, tt, "切换")
	drainReading(t, updates, func() bool { return !s.Busy && s.HandoffReady })
	tt.Frame()
	clickProjectUI(t, tt, "确认启用")
	drainReading(t, updates, func() bool { return !s.Busy && s.HandoffOperation == "" })
	if saves != 1 || validations != 1 || posts != 1 {
		t.Fatalf("choice repeated requests: saves=%d validations=%d handoffs=%d", saves, validations, posts)
	}
	if handoff.Reference != candidate || s.Generation.Active == nil || *s.Generation.Active != candidate {
		t.Fatalf("expected confirmed handoff to revision 3, got handoff=%+v active=%+v", handoff.Reference, s.Generation.Active)
	}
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

	var applied atomic.Bool
	var posts atomic.Int32
	var operation atomic.Value
	server := newTestHTTP(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/generation/handoffs":
			posts.Add(1)
			var body struct {
				OperationID string `json:"operation_id"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			operation.Store(body.OperationID)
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
			if applied.Load() {
				_ = json.NewEncoder(w).Encode(GenerationHandoffDirectory{Handoff: &GenerationHandoffReceipt{Operation: op, Reference: targetRef, Status: "applied"}})
				return
			}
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
			if applied.Load() {
				out.Active = &targetRef
				out.Revision++
				_ = json.NewEncoder(w).Encode(out)
				return
			}
			out.ActiveHandoff = &GenerationHandoffReceipt{
				Operation: operation.Load().(string),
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
	for _, want := range []string{"正在切换到 gpt-6.2，可离开此页", "上次使用 · gpt-5.4"} {
		if !tt.HasText(want) {
			t.Fatalf("missing handoff text %q: %v", want, tt.Texts())
		}
	}
	if tt.HasText("切换未生效，仍使用原模型") || tt.HasText("核对原操作") || tt.HasText("查询切换结果") || tt.HasText("切换目标") {
		t.Fatalf("Settings UI falsely claimed old model is still active: texts=%v", tt.Texts())
	}
	// The gateway commits later, while the original settings window stays open.
	applied.Store(true)
	a.RefreshVisibleStatus(time.Now().Add(time.Minute))
	drainReading(t, updates, func() bool { return !a.integrations.Busy })
	tt.Frame()
	if !tt.HasText("使用中 · gpt-6.2") || tt.HasText("切换目标") || a.integrations.HandoffOperation != "" ||
		a.integrations.Generation.Active == nil || *a.integrations.Generation.Active != targetRef ||
		a.integrations.Message != "" || len(a.integrations.PendingOperations) != 0 || posts.Load() != 1 {
		t.Fatalf("foreground refresh did not finish original switch: active=%v op=%q text=%v posts=%d", a.integrations.Generation.Active, a.integrations.HandoffOperation, tt.Texts(), posts.Load())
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
	clickProjectUI(t, tt, "Gemini CLI")
	if _, visible := tt.Find("配置模型：agent-antigravity"); visible {
		clickProjectUI(t, tt, "配置模型：agent-antigravity")
	}
	if a.integrations.AgentChoiceID != "" || a.integrations.AgentModelPicker.ID != "" || tt.HasText("切换") {
		t.Fatalf("Gemini row became selectable: %v", tt.Texts())
	}
	if *a.integrations.Generation.Active != *g.Active {
		t.Fatal("browsing Gemini changed the current processor")
	}
	a.integrations.Connections.Connections[1].Status = "not_connected"
	if a.integrations.connectedProcessingAgent("antigravity") {
		t.Fatal("disconnected Gemini can be applied")
	}

	active := GenerationRef{ID: "agent-antigravity", Revision: 4}
	legacy := g.AgentBridges["antigravity"]
	a.integrations.Generation.Active = &active
	a.integrations.Generation.Profiles = map[string][]GenerationRow{
		active.ID: {{Revision: active.Revision, Profile: legacy}},
	}
	a.integrations.Generation.AgentBridges = nil
	tt.Frame()
	if !tt.HasText("Gemini CLI") || !tt.HasText("使用中") || tt.HasText("切换") {
		t.Fatalf("historical active Gemini was hidden or could be selected: %v", tt.Texts())
	}

	a.initialSetup = true
	a.integrations.Generation.AgentBridges = map[string]GenerationProfile{"antigravity": legacy}
	setup := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Children(func() { a.generationWorkspaceFor(c, true, true) })
	}, 1200, 820)
	clickProjectUI(t, setup, "配置模型：agent-antigravity")
	if a.integrations.BridgeKind != "antigravity" {
		t.Fatal("first setup lost its existing Gemini option")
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
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Padding(24).Children(func() { a.generationConfigurationFor(c, false, true) })
	}, 1200, 820)
	clickProjectUI(t, tt, "选择模型：fast")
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
	clickProjectUI(t, tt, "选择模型：fast")
	clickProjectUI(t, tt, "切换")
	drainReading(t, updates, func() bool { return !a.integrations.HandoffLoading })
	tt.Frame()
	clickProjectUI(t, tt, "确认启用")
	drainReading(t, updates, func() bool { return !a.integrations.Busy })
	if posts.Load() != 1 || a.integrations.HandoffOperation == "" {
		t.Fatal("lost reply discarded original handoff")
	}
	if a.integrations.HandoffOpen {
		t.Fatal("confirmation dialog stayed open after submission")
	}
	a.startGenerationHandoff()
	if a.integrations.Busy {
		t.Fatal("accepted duplicate confirmation during reconciliation")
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
	reopened.integrations.PendingOperations = pending
	reopened.RefreshVisibleStatus(time.Now())
	drainReading(t, updates, func() bool { return !reopened.integrations.Busy })
	if posts.Load() != 1 || reopened.integrations.HandoffOperation != "" || reopened.integrations.Generation.Active == nil || *reopened.integrations.Generation.Active != ref || len(reopened.integrations.PendingOperations) != 0 {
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

func TestGenerationHandoffMissingAtGatewayRetriesOnlyOnClickWithOriginalID(t *testing.T) {
	root := t.TempDir()
	token := filepath.Join(root, "token")
	if err := os.WriteFile(token, []byte(strings.Repeat("m", 40)), 0600); err != nil {
		t.Fatal(err)
	}
	op := generationUIOperation{Operation: "ui-original", Kind: "handoffs", Profile: "next", Revision: 2}
	ref := GenerationRef{ID: op.Profile, Revision: op.Revision}
	var posts atomic.Int32
	server := newTestHTTP(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v1/generation":
			directory := GenerationDirectory{Revision: 5, HandoffAvailable: true}
			if posts.Load() > 0 {
				directory.Active = &ref
			}
			json.NewEncoder(w).Encode(directory)
			return
		case r.Method == "POST" && r.URL.Path == "/v1/generation/handoffs":
			var body struct {
				Profile   GenerationRef `json:"profile"`
				Operation string        `json:"operation_id"`
			}
			json.NewDecoder(r.Body).Decode(&body)
			if body.Profile != ref || body.Operation != op.Operation {
				t.Error("retried a different operation")
			}
			posts.Add(1)
		case r.Method == "GET" && r.URL.Path == "/v1/generation/handoffs/"+op.Operation:
			if posts.Load() == 0 {
				w.WriteHeader(http.StatusNotFound)
				json.NewEncoder(w).Encode(map[string]string{"error": "not_found"})
				return
			}
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		json.NewEncoder(w).Encode(GenerationHandoffDirectory{Handoff: &GenerationHandoffReceipt{Operation: op.Operation, Reference: ref, Status: "applied"}})
	})
	a := newTestHost(Config{GenerationFile: filepath.Join(root, "generation.json"), ProjectControl: &ProjectControlConfig{URL: server.URL, ManagementTokenFile: token}}, nil)
	a.client.HTTP = server.client
	updates := make(chan func(), 16)
	a.dispatch = func(f func()) { updates <- f }
	if err := a.recordGenerationOperation(op); err != nil {
		t.Fatal(err)
	}
	a.refreshGenerationHandoffIfDue(time.Now())
	drainReading(t, updates, func() bool { return !a.integrations.Busy })
	tt := ui.NewTester(func(c *ui.Context) { ui.Column(c).Fill().Children(func() { a.generationPendingOperations(c) }) }, 1200, 820)
	if posts.Load() != 0 || !tt.HasText("重试原切换") {
		t.Fatal("gateway has no operation, but no explicit retry offered", tt.Texts())
	}
	clickProjectUI(t, tt, "重试原切换")
	drainReading(t, updates, func() bool { return !a.integrations.Busy })
	if posts.Load() != 1 || len(a.integrations.PendingOperations) != 0 || a.integrations.Generation.Active == nil || *a.integrations.Generation.Active != ref {
		t.Fatal("original switch was not recovered")
	}
}
