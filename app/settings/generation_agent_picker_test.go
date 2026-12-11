package settings

import (
	"encoding/json"
	"image/png"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
)

func agentModelPickerFixture() GenerationDirectory {
	g := GenerationDirectory{
		Active:        &GenerationRef{ID: "agent-traex", Revision: 1},
		Revision:      2,
		AgentBridges:  map[string]GenerationProfile{},
		AgentDefaults: map[string]AgentModelDefaults{},
		Profiles:      map[string][]GenerationRow{},
	}
	for kind, model := range map[string]string{"codex": "gpt-6.2-sol", "traex": "DeepSeek-V4.1-Flash", "pi": "deepseek-flash", "antigravity": "gemini-4-carbon-high"} {
		g.AgentBridges[kind] = GenerationProfile{Mode: "agent_bridge", BridgeKind: kind, Model: model}
		g.AgentDefaults[kind] = AgentModelDefaults{Model: model, ReasoningEffort: "low"}
	}
	concurrency := 3
	active := g.AgentBridges["traex"]
	active.MaxConcurrentRequests = &concurrency
	g.Profiles[g.Active.ID] = []GenerationRow{{Revision: g.Active.Revision, Digest: "active-digest", Profile: active}}
	return g
}

func TestAgentModelPickerSavesAndValidatesBeforeStandardHandoff(t *testing.T) {
	root := t.TempDir()
	a := newTestHost(Config{GenerationFile: filepath.Join(root, "generation.json"), ProjectControl: beta3ControlConfig(t, root)}, nil)
	g := agentModelPickerFixture()
	service := agentModelPickerFixture()
	a.integrations = IntegrationState{Loaded: true, GenerationLoaded: true, Generation: g}
	a.chooseGenerationSource("agent_bridge")
	s := &a.integrations
	updates := make(chan func(), 32)
	a.dispatch = func(f func()) { updates <- f }
	calls := make(chan string, 10)
	ref := GenerationRef{ID: g.Active.ID, Revision: 2}
	a.client.HTTP = &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /api/generation/agent-models":
			if kind := r.URL.Query().Get("kind"); kind != "traex" {
				t.Errorf("catalog requested for %q", kind)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"models": []agentModelOption{
				{Model: "DeepSeek-V4.1-Flash", Efforts: []string{"low", "high"}, DefaultEffort: "high"},
				{Model: "V4 Pro", DisplayName: "DeepSeek V4 Pro", Efforts: []string{"high"}, DefaultEffort: "high"},
				{Model: "no-effort", DisplayName: "No effort"},
			}})
		case "PUT /api/generation/profiles/agent-traex":
			calls <- "save"
			var payload struct {
				Profile GenerationProfile `json:"profile"`
			}
			_ = json.NewDecoder(r.Body).Decode(&payload)
			checkf(t, !(payload.Profile.AgentModelMode != "custom" || payload.Profile.Model != "V4 Pro" || payload.Profile.ReasoningEffort != ""), "wrong saved profile: %#v", payload.Profile)
			checkf(t, !(payload.Profile.MaxConcurrentRequests == nil || *payload.Profile.MaxConcurrentRequests != 3), "new revision lost its existing concurrency: %#v", payload.Profile)
			service.Profiles[ref.ID] = append(service.Profiles[ref.ID], GenerationRow{Revision: ref.Revision, Digest: "candidate-digest", Profile: payload.Profile})
			_ = writeJSON(w, map[string]any{"result": ref})
		case "POST /api/generation/validate":
			calls <- "validate"
			var payload struct {
				Operation string        `json:"operation_id"`
				Profile   GenerationRef `json:"profile"`
			}
			_ = json.NewDecoder(r.Body).Decode(&payload)
			checkf(t, payload.Profile == ref, "validated wrong profile: %#v", payload.Profile)
			receipt := GenerationValidation{Status: "passed", Reference: &ref, Digest: "candidate-digest", Plain: true, Schema: true, Quality: true}
			service.Validations = map[string]GenerationValidation{payload.Operation: receipt}
			_ = writeJSON(w, receipt)
		case "GET /api/generation":
			_ = writeJSON(w, service)
		case "POST /api/generation/activate":
			calls <- "apply"
			var payload struct {
				Operation string        `json:"operation_id"`
				Profile   GenerationRef `json:"profile"`
			}
			_ = json.NewDecoder(r.Body).Decode(&payload)
			checkf(t, payload.Profile == ref, "activate used wrong profile: %#v", payload.Profile)
			service.Active = &ref
			_ = writeJSON(w, map[string]any{"ok": true, "applied": true, "active_committed": true, "operation_id": payload.Operation})
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})}
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Children(func() { a.generationConfiguration(c) })
	}, 1200, 820)
	clickProjectUI(t, tt, "配置模型：agent-traex")
	clickProjectUI(t, tt, "为提炼单独选择")
	require(t, s.AgentModelPicker.Loading, "test must select custom before the catalog arrives")
	drainAndFrame(t, tt, updates, func() bool { return !s.AgentModelPicker.Loading })
	requiref(t, !(!tt.HasText("低（low） · 推荐") || !tt.HasText("思考强度")), "current CLI effort was lost while loading: %v", tt.Texts())
	clickProjectUI(t, tt, "低（low） · 推荐")
	clickProjectUI(t, tt, "高（high）")
	require(t, s.AgentModelPicker.Draft.ReasoningEffort == "high", "explicit effort was not selected")
	clickProjectUI(t, tt, "DeepSeek-V4.1-Flash")
	clickProjectUI(t, tt, "No effort")
	tt.Frame()
	if _, shown := tt.Find("思考强度"); shown || s.AgentModelPicker.Draft.ReasoningEffort != "" {
		t.Fatalf("model without effort retained previous setting: %v", tt.Texts())
	}
	clickProjectUI(t, tt, "配置模型：agent-traex")
	require(t, !(s.AgentModelPicker.ID != "" || *s.Generation.Active != *g.Active || len(calls) != 0), "collapsing a draft changed persisted state")
	clickAndDrain(t, tt, updates, "配置模型：agent-traex", func() bool { return !s.AgentModelPicker.Loading })
	clickProjectUI(t, tt, "为提炼单独选择")
	clickProjectUI(t, tt, "DeepSeek-V4.1-Flash")
	clickProjectUI(t, tt, "DeepSeek V4 Pro")
	tt.Frame()
	requiref(t, !(!tt.HasText("模型默认（high）") || s.AgentModelPicker.Draft.ReasoningEffort != ""), "new model did not reset current CLI effort: %v", tt.Texts())
	clickAndDrain(t, tt, updates, "验证并启用", func() bool { return !s.Busy && s.Generation.Active != nil && *s.Generation.Active == ref })
	require(t, !(len(calls) != 3 || <-calls != "save" || <-calls != "validate" || <-calls != "apply"), "candidate was not saved, validated and activated")
	requiref(t, !(s.AgentModelPicker.ID != "" || *s.Generation.Active != ref), "activate did not activate validated candidate: state=%v", s.Generation.Active)
	clickAndDrain(t, tt, updates, "配置模型：agent-traex", func() bool { return !s.AgentModelPicker.Loading })
	requiref(t, !(s.AgentModelPicker.Draft.AgentModelMode != "custom" || s.AgentModelPicker.Draft.ReasoningEffort != "" || !tt.HasText("使用中") || !tt.HasText("V4 Pro · 模型默认")), "reopen did not show active custom model: %v", tt.Texts())
}

func TestMissingAgentModelRequiresManualSelection(t *testing.T) {
	a := newTestHost(Config{}, nil)
	p := &a.integrations.AgentModelPicker
	p.PrefillCLI = true
	p.Draft = GenerationProfile{BridgeKind: "codex", AgentModelMode: "custom", Model: "retired"}
	p.Models = []agentModelOption{{Model: "available"}}
	p.prefillCurrentCLI(AgentModelDefaults{Model: "retired"})
	t.Cleanup(func() { applyAppearance(false) })
	var tt *ui.Tester
	for _, appearance := range []string{"light", "dark"} {
		dark := appearance == "dark"
		applyAppearance(dark)
		tt = ui.NewTester(func(c *ui.Context) {
			ui.Themed(c, homeTheme).Fill().Background(a.tokens().Bg).Children(func() {
				ui.Column(c).FillWidth().Padding(16).Children(func() { a.agentModelPickerFields(c, false) })
			})
		}, 720, 240)
		tt.SetScale(2)
		tt.SetDark(dark)
		tt.SetPreferences(ui.Preferences{ReduceMotion: true})
		tt.Advance(time.Second)
		tt.Frame()
		fixtureImage(t, tt, "missing-model-picker-"+appearance)
	}
	requiref(t, !(p.Draft.Model != "retired" || !tt.HasText("可选列表中没有「retired」") || !tt.HasText("选择模型") || p.canApply(agentModelPickerFixture())), "missing model was not left for the user to choose: %+v, %v", p.Draft, tt.Texts())
	clickProjectUI(t, tt, "选择模型")
	clickProjectUI(t, tt, "available")
	requiref(t, !(p.Draft.Model != "available" || tt.HasText("可选列表中没有") || !p.canApply(agentModelPickerFixture())), "manual selection did not clear the notice: %+v, %v", p.Draft, tt.Texts())
}

func TestAgentModelPickerCatalogOnlyBridgeCanUseCustomModel(t *testing.T) {
	a := newTestHost(Config{}, nil)
	g := GenerationDirectory{
		AgentCatalogKinds: []string{"pi"},
	}
	a.integrations = IntegrationState{Loaded: true, GenerationLoaded: true, Generation: g}
	a.chooseGenerationSource("agent_bridge")
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Children(func() { a.generationConfiguration(c) })
	}, 1200, 820)
	clickProjectUI(t, tt, "配置模型：agent-pi")
	picker := &a.integrations.AgentModelPicker
	if _, visible := tt.Find("切换"); visible || !tt.HasText("请先配置") {
		t.Fatalf("catalog-only CLI did not require configuration: %v", tt.Texts())
	}
	requiref(t, !(picker.ID != "agent-pi" || picker.Draft.AgentModelMode != "custom" || len(a.integrations.Generation.AgentBridges) > 0), "catalog-only bridge was not offered separately from follow: %#v", picker)
	picker.Models = []agentModelOption{{Provider: "ollama", Model: "deepseek"}}
	picker.Error = ""
	picker.selectModel(0)
	require(t, picker.canApply(g), "custom model was disabled by the unavailable CLI default")
	picker.Draft.AgentModelMode = ""
	require(t, !(picker.canApply(g)), "catalog-only bridge could incorrectly use follow mode")
}

func TestAgentModelPickerPiPrefillsOnlyMatchingProviderAndLevel(t *testing.T) {
	actual := AgentModelDefaults{Model: "deepseek", Provider: "deepseek", ReasoningEffort: "high", ThinkingLevel: "low"}
	models := []agentModelOption{
		{Model: "deepseek", Provider: "ollama", Efforts: []string{"low", "high"}},
		{Model: "deepseek", Provider: "deepseek", Efforts: []string{"low", "high"}},
	}
	for _, provider := range []string{"deepseek", "ollama"} {
		p := agentModelPicker{PrefillCLI: true, Models: models,
			Draft: GenerationProfile{BridgeKind: "pi", BridgeProvider: provider, Model: "deepseek"}}
		p.prefillCurrentCLI(actual)
		want := ""
		if provider == actual.Provider {
			want = "low"
		}
		checkf(t, p.Draft.ReasoningEffort == want, "provider %q: effort %q, want %q", provider, p.Draft.ReasoningEffort, want)
	}
}

func TestAntigravityModelDefaultDeduplicatesEffortSuffix(t *testing.T) {
	cases := []struct {
		name   string
		actual AgentModelDefaults
		want   string
	}{
		{
			name:   "bracketed display avoids duplicate effort",
			actual: AgentModelDefaults{Model: "Gemini 4 Neon (XHigh)", Provider: "google", ReasoningEffort: "xhigh", ConfigurationSource: "agy_cli_settings"},
			want:   "Gemini 4 Neon (XHigh) · agy 默认配置",
		},
		{
			name:   "variant id avoids duplicate effort",
			actual: AgentModelDefaults{Model: "gemini-4-neon-xhigh", Provider: "google", ReasoningEffort: "xhigh", ConfigurationSource: "agy_cli_settings"},
			want:   "gemini-4-neon-xhigh · agy 默认配置",
		},
		{
			name:   "non-effort parenthesis preserved",
			actual: AgentModelDefaults{Model: "Orchestrator (Neon)", Provider: "google", ConfigurationSource: "agy_cli_settings"},
			want:   "Orchestrator (Neon) · agy 默认配置",
		},
		{
			name:   "base id keeps explicit effort",
			actual: AgentModelDefaults{Model: "gemini-4-neon", Provider: "google", ReasoningEffort: "low", ConfigurationSource: "agy_cli_settings"},
			want:   "gemini-4-neon · low · agy 默认配置",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := GenerationDirectory{AgentDefaults: map[string]AgentModelDefaults{"antigravity": tc.actual}}
			if got := generationDefaultModel(g, "antigravity"); got != tc.want {
				t.Fatalf("generationDefaultModel() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestAntigravityModelPickerPrefillsAndCustomizes(t *testing.T) {
	catalog := []agentModelOption{
		{Model: "gemini-4-neon", DisplayName: "Gemini 4 Neon", Efforts: []string{"low", "medium", "high", "xhigh"}, DefaultEffort: "high"},
		{Model: "gemini-4-carbon", DisplayName: "Gemini 4 Carbon", Efforts: []string{"low", "medium", "high"}, DefaultEffort: "medium"},
		{Model: "gemini-pro-orchestrator-neon", DisplayName: "Orchestrator (Neon)"},
		{Model: "claude-opus-5-5", DisplayName: "Claude Opus 5.5", Efforts: []string{"low", "medium", "high"}, DefaultEffort: "low"},
	}
	cases := []struct {
		name       string
		rawModel   string
		effort     string
		wantModel  string
		wantEffort string
	}{
		{"bracketed display name", "Gemini 4 Neon (XHigh)", "xhigh", "gemini-4-neon", "xhigh"},
		{"bracketed without backend effort field", "Gemini 4 Neon (XHigh)", "", "gemini-4-neon", "xhigh"},
		{"variant id", "gemini-4-neon-xhigh", "xhigh", "gemini-4-neon", "xhigh"},
		{"non-effort parenthesis display", "Orchestrator (Neon)", "", "gemini-pro-orchestrator-neon", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := agentModelPicker{
				PrefillCLI: true,
				Models:     catalog,
				Draft:      GenerationProfile{Mode: "agent_bridge", BridgeKind: "antigravity", Model: tc.rawModel},
			}
			p.prefillCurrentCLI(AgentModelDefaults{Model: tc.rawModel, Provider: "google", ReasoningEffort: tc.effort})
			if p.Draft.Model != tc.wantModel || p.Draft.ReasoningEffort != tc.wantEffort {
				t.Fatalf("prefill(%q, %q) = (%q, %q), want (%q, %q)", tc.rawModel, tc.effort, p.Draft.Model, p.Draft.ReasoningEffort, tc.wantModel, tc.wantEffort)
			}
		})
	}

	// 端到端交互：在常规设置页点开 Antigravity CLI「配置」→ 切到「为提炼单独选择」→ 确认预填与高思考提示 → 降档到 low。
	root := t.TempDir()
	a := newTestHost(Config{GenerationFile: filepath.Join(root, "generation.json"), ProjectControl: beta3ControlConfig(t, root)}, nil)
	g := agentModelPickerFixture()
	g.AgentBridges["antigravity"] = GenerationProfile{Mode: "agent_bridge", BridgeKind: "antigravity", Model: "Gemini 4 Neon (XHigh)"}
	g.AgentDefaults["antigravity"] = AgentModelDefaults{Model: "Gemini 4 Neon (XHigh)", Provider: "google", ReasoningEffort: "xhigh", ConfigurationSource: "agy_cli_settings"}
	g.AgentCatalogKinds = []string{"codex", "pi", "traex", "antigravity"}
	a.integrations = IntegrationState{Loaded: true, GenerationLoaded: true, Generation: g}
	a.chooseGenerationSource("agent_bridge")
	updates := make(chan func(), 16)
	a.dispatch = func(f func()) { updates <- f }
	a.client.HTTP = &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/api/generation/agent-models" && r.URL.Query().Get("kind") == "antigravity" {
			_ = json.NewEncoder(w).Encode(map[string]any{"models": catalog})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})}
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Children(func() { a.generationConfiguration(c) })
	}, 1200, 820)
	clickAndDrain(t, tt, updates, "配置模型：agent-antigravity", func() bool { return !a.integrations.AgentModelPicker.Loading })
	clickProjectUI(t, tt, "为提炼单独选择")
	tt.Frame()
	p := &a.integrations.AgentModelPicker
	requiref(t, p.Draft.Model == "gemini-4-neon" && p.Draft.ReasoningEffort == "xhigh", "expected prefilled gemini-4-neon/xhigh, got %+v", p.Draft)
	requiref(t, tt.HasText("Gemini 4 Neon") && tt.HasText("极高（xhigh）") && tt.HasText("当前为高思考（xhigh）"), "missing prefilled Antigravity UI or warning: %v", tt.Texts())

	clickProjectUI(t, tt, "极高（xhigh）")
	clickProjectUI(t, tt, "低（low） · 推荐")
	tt.Frame()
	requiref(t, p.Draft.ReasoningEffort == "low" && !tt.HasText("当前为高思考"), "expected low effort selected and warning cleared: %+v, %v", p.Draft, tt.Texts())

	// 首装向导 v2 提炼方式弹层同样为 Antigravity CLI 解锁「自定义模型」并保持一致的预填。
	aOb := newTestHost(Config{GenerationFile: filepath.Join(root, "generation.json"), ProjectControl: beta3ControlConfig(t, root)}, nil)
	aOb.initialSetup = true
	aOb.environment.RuntimeStarted = true
	aOb.onboarding.Stage = onboardingStageReview
	aOb.integrations = IntegrationState{Loaded: true, GenerationLoaded: true, Generation: g}
	aOb.selectGenerationProfile("agent-antigravity", GenerationRow{Profile: g.AgentBridges["antigravity"]})
	aOb.openOnboardingProcSheet(false)
	obUpdates := make(chan func(), 16)
	aOb.dispatch = func(f func()) { obUpdates <- f }
	aOb.client.HTTP = a.client.HTTP
	ttOb := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Children(func() {
			aOb.onboardingProcSheetCLIBody(c, aOb.tokens(), &aOb.onboarding.ProcDraft, aOb.onboardingAvailableCLIs())
		})
	}, 960, 720)
	ttOb.Frame()
	requiref(t, ttOb.HasText("Antigravity CLI") && ttOb.HasText("自定义模型"), "onboarding Antigravity CLI must unlock custom model button: %v", ttOb.Texts())
	clickAndDrain(t, ttOb, obUpdates, "自定义模型：Antigravity CLI", func() bool { return !aOb.integrations.AgentModelPicker.Loading })
	clickProjectUI(t, ttOb, "为提炼单独选择")
	ttOb.Frame()
	aOb.saveOnboardingProcSheet()
	requiref(t, aOb.integrations.Model == "gemini-4-neon" && aOb.integrations.ReasoningEffort == "xhigh",
		"onboarding sync did not prefill normalized Antigravity model/effort: model=%q effort=%q", aOb.integrations.Model, aOb.integrations.ReasoningEffort)
}

func TestCaptureAgentModelPickerScreenshots(t *testing.T) {
	outDir := os.Getenv("MEMLANE_CAPTURE_UI_DIR")
	if outDir == "" {
		t.Skip("set MEMLANE_CAPTURE_UI_DIR to capture native screenshots")
	}
	requireNoErr(t, os.MkdirAll(outDir, 0o755))
	t.Cleanup(func() { applyAppearance(false) })
	for _, name := range []string{"light", "dark"} {
		dark := name == "dark"
		applyAppearance(dark)
		a := newTestHost(Config{}, nil)
		a.SetSection("记忆提炼")
		a.access.Loaded = true
		a.access.Directory.ToolEvidence.GlobalEnabled = true
		g := agentModelPickerFixture()
		a.integrations = IntegrationState{
			Loaded: true, GenerationLoaded: true, Generation: g,
		}
		a.chooseGenerationSource("agent_bridge")
		a.integrations.AgentModelPicker.ID = g.Active.ID
		a.integrations.AgentModelPicker.Draft = GenerationProfile{Mode: "agent_bridge", BridgeKind: "traex", AgentModelMode: "custom", Model: "DeepSeek-V4.1-Flash"}
		a.integrations.AgentModelPicker.Models = []agentModelOption{
			{Model: "DeepSeek-V4.1-Flash", DisplayName: "DeepSeek-V4.1-Flash", Efforts: []string{"low", "medium", "high", "max"}, DefaultEffort: "max"},
		}
		tt := ui.NewTester(func(c *ui.Context) {
			ui.Column(c).Fill().Background(a.tokens().Bg).Children(func() { a.globalSettingsPage(c) })
		}, 1200, 820)
		tt.SetScale(2)
		tt.SetDark(dark)
		tt.SetPreferences(ui.Preferences{ReduceMotion: true})
		tt.Advance(time.Second)
		tt.Frame()
		requiref(t, !(!tt.HasText("模型默认（max）") || !tt.HasText("使用中") || !tt.HasText("DeepSeek-V4.1-Flash · low")), "screenshot is missing the inline editor or current CLI effort: %v", tt.Texts())
		saveScreenshot := func(kind string) {
			t.Helper()
			path := filepath.Join(outDir, kind+"-"+name+".png")
			f, err := os.Create(path)
			requireNoErr(t, err)
			err = png.Encode(f, tt.Image())
			if closeErr := f.Close(); err == nil {
				err = closeErr
			}
			requireNoErr(t, err)
		}
		saveScreenshot("agent-model-picker")
		a.closeAgentModelPicker()
		tt.Frame()
		if _, visible := tt.Find("切换"); visible {
			t.Fatalf("current active Agent showed a switch action: %v", tt.Texts())
		}
		saveScreenshot("agent-choice-active")
		clickProjectUI(t, tt, "选择 Codex CLI")
		tt.Frame()
		if _, visible := tt.Find("切换"); !visible || a.integrations.AgentChoiceID != "agent-codex" ||
			!tt.HasText("使用中") || !tt.HasText("DeepSeek-V4.1-Flash · low") {
			t.Fatalf("screenshot must show active TRAE and selected Codex: %v", tt.Texts())
		}
		saveScreenshot("agent-choice-selected")
		a.integrations = IntegrationState{Loaded: true, GenerationLoaded: true, Generation: providerChoiceFixture()}
		tt.Frame()
		if _, visible := tt.Find("切换"); visible {
			t.Fatalf("default API provider showed a switch: %v", tt.Texts())
		}
		saveScreenshot("provider-choice-active")
		clickProjectUI(t, tt, "选择模型：candidate-api")
		tt.Frame()
		if _, visible := tt.Find("切换"); !visible || a.integrations.ProviderChoiceID != "candidate-api" ||
			a.integrations.Generation.Active.ID != "current-api" {
			t.Fatalf("missing selected API candidate and its separate active profile: %v", tt.Texts())
		}
		saveScreenshot("provider-choice-selected")
	}
}
