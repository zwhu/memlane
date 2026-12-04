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
		Active:           &GenerationRef{ID: "agent-traex", Revision: 1},
		Revision:         2,
		HandoffAvailable: true,
		AgentBridges:     map[string]GenerationProfile{},
		AgentDefaults:    map[string]AgentModelDefaults{},
		Profiles:         map[string][]GenerationRow{},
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
	var handoff GenerationHandoffReceipt
	var validationOperation string
	a.client.HTTP = &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /v1/generation/agent-models":
			if kind := r.URL.Query().Get("kind"); kind != "traex" {
				t.Errorf("catalog requested for %q", kind)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"models": []agentModelOption{
				{Model: "DeepSeek-V4.1-Flash", Efforts: []string{"low", "high"}, DefaultEffort: "high"},
				{Model: "V4 Pro", DisplayName: "DeepSeek V4 Pro", Efforts: []string{"high"}, DefaultEffort: "high"},
				{Model: "no-effort", DisplayName: "No effort"},
			}})
		case "PUT /v1/generation/profiles/agent-traex":
			calls <- "save"
			var payload struct {
				Profile GenerationProfile `json:"profile"`
			}
			_ = json.NewDecoder(r.Body).Decode(&payload)
			if payload.Profile.AgentModelMode != "custom" || payload.Profile.Model != "V4 Pro" || payload.Profile.ReasoningEffort != "" {
				t.Errorf("wrong saved profile: %#v", payload.Profile)
			}
			if payload.Profile.MaxConcurrentRequests == nil || *payload.Profile.MaxConcurrentRequests != 3 {
				t.Errorf("new revision lost its existing concurrency: %#v", payload.Profile)
			}
			service.Profiles[ref.ID] = append(service.Profiles[ref.ID], GenerationRow{Revision: ref.Revision, Digest: "candidate-digest", Profile: payload.Profile})
			_ = json.NewEncoder(w).Encode(map[string]any{"result": ref})
		case "POST /v1/generation/validations":
			calls <- "validate"
			var payload struct {
				Operation string        `json:"operation_id"`
				Profile   GenerationRef `json:"profile"`
			}
			_ = json.NewDecoder(r.Body).Decode(&payload)
			if payload.Profile != ref {
				t.Errorf("validated wrong profile: %#v", payload.Profile)
			}
			receipt := GenerationValidation{Status: "passed", Reference: &ref, Digest: "candidate-digest", Plain: true, Schema: true, Quality: true}
			validationOperation = payload.Operation
			service.Validations = map[string]GenerationValidation{payload.Operation: receipt}
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(GenerationValidation{Status: "queued", Reference: &ref})
		case "GET /v1/generation/validations/" + validationOperation:
			calls <- "receipt"
			_ = json.NewEncoder(w).Encode(service.Validations[validationOperation])
		case "GET /v1/generation":
			_ = json.NewEncoder(w).Encode(service)
		case "GET /v1/generation/handoffs":
			calls <- "review"
			_ = json.NewEncoder(w).Encode(GenerationHandoffDirectory{Running: 1})
		case "POST /v1/generation/handoffs":
			calls <- "apply"
			var payload struct {
				Operation string        `json:"operation_id"`
				Profile   GenerationRef `json:"profile"`
			}
			_ = json.NewDecoder(r.Body).Decode(&payload)
			if payload.Profile != ref {
				t.Errorf("handoff used wrong profile: %#v", payload.Profile)
			}
			service.Active = &ref
			handoff = GenerationHandoffReceipt{Operation: payload.Operation, Reference: ref, Status: "applied"}
			_ = json.NewEncoder(w).Encode(GenerationHandoffDirectory{Handoff: &handoff})
		case "GET /v1/generation/handoffs/" + handoff.Operation:
			_ = json.NewEncoder(w).Encode(GenerationHandoffDirectory{Handoff: &handoff})
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})}
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Children(func() { a.generationWorkspaceFor(c, false, true) })
	}, 1200, 820)
	clickProjectUI(t, tt, "配置模型：agent-traex")
	clickProjectUI(t, tt, "为提炼单独选择")
	if !s.AgentModelPicker.Loading {
		t.Fatal("test must select custom before the catalog arrives")
	}
	drainReading(t, updates, func() bool { return !s.AgentModelPicker.Loading })
	tt.Frame()
	if !tt.HasText("低（low）") || !tt.HasText("思考强度") {
		t.Fatalf("current CLI effort was lost while loading: %v", tt.Texts())
	}
	clickProjectUI(t, tt, "低（low）")
	clickProjectUI(t, tt, "高（high）")
	if s.AgentModelPicker.Draft.ReasoningEffort != "high" {
		t.Fatal("explicit effort was not selected")
	}
	clickProjectUI(t, tt, "DeepSeek-V4.1-Flash")
	clickProjectUI(t, tt, "No effort")
	tt.Frame()
	if _, shown := tt.Find("思考强度"); shown || s.AgentModelPicker.Draft.ReasoningEffort != "" {
		t.Fatalf("model without effort retained previous setting: %v", tt.Texts())
	}
	clickProjectUI(t, tt, "取消")
	if s.AgentModelPicker.ID != "" || *s.Generation.Active != *g.Active || len(calls) != 0 {
		t.Fatal("cancelling a draft changed persisted state")
	}
	clickProjectUI(t, tt, "配置模型：agent-traex")
	drainReading(t, updates, func() bool { return !s.AgentModelPicker.Loading })
	tt.Frame()
	clickProjectUI(t, tt, "为提炼单独选择")
	clickProjectUI(t, tt, "DeepSeek-V4.1-Flash")
	clickProjectUI(t, tt, "DeepSeek V4 Pro")
	tt.Frame()
	if !tt.HasText("模型默认（high）") || s.AgentModelPicker.Draft.ReasoningEffort != "" {
		t.Fatalf("new model did not reset current CLI effort: %v", tt.Texts())
	}
	clickProjectUI(t, tt, "验证并启用")
	drainReading(t, updates, func() bool { return !s.Busy && s.HandoffReady })
	tt.Frame()
	if len(calls) != 4 || <-calls != "save" || <-calls != "validate" || <-calls != "receipt" || <-calls != "review" {
		t.Fatal("candidate was not saved and validated before handoff review")
	}
	if !tt.HasText("确认启用") || !tt.HasText("TRAE CLI · V4 Pro / 模型默认") || *s.Generation.Active != *g.Active {
		t.Fatalf("current changed before handoff confirmation: active=%v texts=%v", s.Generation.Active, tt.Texts())
	}
	clickProjectUI(t, tt, "确认启用")
	drainReading(t, updates, func() bool { return !s.Busy && s.HandoffOperation == "" })
	tt.Frame()
	if len(calls) != 1 || <-calls != "apply" || s.AgentModelPicker.ID != "" || *s.Generation.Active != ref {
		t.Fatalf("handoff did not activate validated candidate: state=%v", s.Generation.Active)
	}
	clickProjectUI(t, tt, "配置模型：agent-traex")
	drainReading(t, updates, func() bool { return !s.AgentModelPicker.Loading })
	tt.Frame()
	if s.AgentModelPicker.Draft.AgentModelMode != "custom" || s.AgentModelPicker.Draft.ReasoningEffort != "" || !tt.HasText("使用中 · V4 Pro · 模型默认") {
		t.Fatalf("reopen did not show active custom model: %v", tt.Texts())
	}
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
	if p.Draft.Model != "retired" || !tt.HasText("可选列表中没有「retired」") || !tt.HasText("选择模型") || p.canApply(agentModelPickerFixture()) {
		t.Fatalf("missing model was not left for the user to choose: %+v, %v", p.Draft, tt.Texts())
	}
	clickProjectUI(t, tt, "选择模型")
	clickProjectUI(t, tt, "available")
	if p.Draft.Model != "available" || tt.HasText("可选列表中没有") || !p.canApply(agentModelPickerFixture()) {
		t.Fatalf("manual selection did not clear the notice: %+v, %v", p.Draft, tt.Texts())
	}
}

func TestAgentModelPickerCatalogOnlyBridgeCanUseCustomModel(t *testing.T) {
	a := newTestHost(Config{}, nil)
	g := GenerationDirectory{
		AgentCatalogKinds: []string{"pi"},
		HandoffAvailable:  true,
	}
	a.integrations = IntegrationState{Loaded: true, GenerationLoaded: true, Generation: g}
	a.chooseGenerationSource("agent_bridge")
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Children(func() { a.generationWorkspaceFor(c, false, true) })
	}, 1200, 820)
	clickProjectUI(t, tt, "配置模型：agent-pi")
	picker := &a.integrations.AgentModelPicker
	if _, visible := tt.Find("切换"); visible || !tt.HasText("请先配置") {
		t.Fatalf("catalog-only CLI did not require configuration: %v", tt.Texts())
	}
	if picker.ID != "agent-pi" || picker.Draft.AgentModelMode != "custom" || a.integrations.hasAvailableProcessingBridge() {
		t.Fatalf("catalog-only bridge was not offered separately from follow: %#v", picker)
	}
	picker.Models = []agentModelOption{{Provider: "ollama", Model: "deepseek"}}
	picker.Error = ""
	picker.selectModel(0)
	if !picker.canApply(g) {
		t.Fatal("custom model was disabled by the unavailable CLI default")
	}
	picker.Draft.AgentModelMode = ""
	if picker.canApply(g) {
		t.Fatal("catalog-only bridge could incorrectly use follow mode")
	}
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
		if p.Draft.ReasoningEffort != want {
			t.Errorf("provider %q: effort %q, want %q", provider, p.Draft.ReasoningEffort, want)
		}
	}
}

func TestCaptureAgentModelPickerScreenshots(t *testing.T) {
	outDir := os.Getenv("MEMLANE_CAPTURE_UI_DIR")
	if outDir == "" {
		t.Skip("set MEMLANE_CAPTURE_UI_DIR to capture native screenshots")
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { applyAppearance(false) })
	for _, name := range []string{"light", "dark"} {
		dark := name == "dark"
		applyAppearance(dark)
		a := newTestHost(Config{}, nil)
		a.SetSection("记忆提炼")
		a.access.Loaded = true
		a.access.Directory.ToolGraph.GlobalEnabled = true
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
		if !tt.HasText("模型默认（max）") || !tt.HasText("使用中 · DeepSeek-V4.1-Flash · low") {
			t.Fatalf("screenshot is missing the inline editor or current CLI effort: %v", tt.Texts())
		}
		saveScreenshot := func(kind string) {
			t.Helper()
			path := filepath.Join(outDir, kind+"-"+name+".png")
			f, err := os.Create(path)
			if err != nil {
				t.Fatal(err)
			}
			err = png.Encode(f, tt.Image())
			if closeErr := f.Close(); err == nil {
				err = closeErr
			}
			if err != nil {
				t.Fatal(err)
			}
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
			!tt.HasText("使用中 · DeepSeek-V4.1-Flash · low") {
			t.Fatalf("screenshot must show active TRAE and selected Codex: %v", tt.Texts())
		}
		saveScreenshot("agent-choice-selected")
		a.integrations.AgentChoiceID = ""
		target := GenerationRef{ID: "agent-codex", Revision: 2}
		g.Profiles[target.ID] = []GenerationRow{{Revision: 2, Digest: "target", Profile: GenerationProfile{Mode: "agent_bridge", BridgeKind: "codex", AgentModelMode: "custom", Model: "gpt-5.6-luna", ReasoningEffort: "low"}}}
		a.integrations.Generation.Validations = map[string]GenerationValidation{"done": {Digest: "target", Status: "passed", Plain: true, Schema: true, Quality: true}}
		sw := &GenerationHandoffReceipt{Operation: "ui-switch", Reference: target, Status: "unknown"}
		a.integrations.Handoff.Handoff = sw
		for _, scene := range []struct{ status, label string }{
			{"unknown", "正在切换到 gpt-5.6-luna · low，可离开此页"},
			{"not_applied", "旧任务尚未确认结束，本次未切换，仍使用 TRAE CLI"},
			{"applied", "使用中 · gpt-5.6-luna · low"},
		} {
			sw.Status = scene.status
			if scene.status == "not_applied" {
				sw.Reason = "generation_stop_unconfirmed"
			}
			if scene.status == "applied" {
				a.integrations.Generation.Active = &target
			}
			tt.Frame()
			if !tt.HasText(scene.label) {
				t.Fatal(tt.Texts())
			}
			saveScreenshot("switch-" + scene.status)
		}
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

func TestAgentSwitchInlineStatusAndRetry(t *testing.T) {
	for _, status := range []string{"not_registered", "not_applied"} {
		t.Run(status, func(t *testing.T) {
			root := t.TempDir()
			a := newTestHost(Config{GenerationFile: filepath.Join(root, "generation.json"), ProjectControl: beta3ControlConfig(t, root)}, nil)
			g := agentModelPickerFixture()
			ref := GenerationRef{ID: "agent-codex", Revision: 2}
			profile := GenerationProfile{Mode: "agent_bridge", BridgeKind: "codex", AgentModelMode: "custom", Model: "gpt-5.6-luna", ReasoningEffort: "low"}
			// Only the requested revision belongs in the switch message, even when a newer draft exists.
			later := profile
			later.ReasoningEffort = "high"
			g.Profiles[ref.ID] = []GenerationRow{{Revision: 2, Digest: "tested", Profile: profile}, {Revision: 3, Digest: "newer", Profile: later}}
			g.Validations = map[string]GenerationValidation{"done": {Digest: "tested", Status: "passed", Plain: true, Schema: true, Quality: true}}
			s := &a.integrations
			s.Generation, s.GenerationLoaded, s.Loaded = g, true, true
			a.SetSection("记忆提炼")
			a.chooseGenerationSource("agent_bridge")
			receipt := GenerationHandoffReceipt{Operation: "ui-original", Reference: ref, Status: "unknown"}
			s.Handoff.Handoff = &receipt
			op := generationUIOperation{Operation: receipt.Operation, Kind: "handoffs", Profile: ref.ID, Revision: ref.Revision}
			if err := a.recordGenerationOperation(op); err != nil {
				t.Fatal(err)
			}
			s.HandoffOperation = op.Operation
			updates := make(chan func(), 16)
			a.dispatch = func(f func()) { updates <- f }
			var sent string
			a.client.HTTP = &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == "POST" && r.URL.Path == "/v1/generation/handoffs":
					var body struct {
						Operation string        `json:"operation_id"`
						Profile   GenerationRef `json:"profile"`
					}
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Profile != ref || sent != "" {
						t.Error("unexpected retry", body, err)
					}
					sent = body.Operation
				case r.Method == "GET" && r.URL.Path == "/v1/generation":
					out := g
					out.Active = &ref
					json.NewEncoder(w).Encode(out)
					return
				case r.Method == "GET" && r.URL.Path == "/v1/generation/handoffs/"+sent:
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				}
				json.NewEncoder(w).Encode(GenerationHandoffDirectory{Handoff: &GenerationHandoffReceipt{Operation: sent, Reference: ref, Status: "applied"}})
			})}
			tt := ui.NewTester(func(c *ui.Context) { ui.Column(c).Fill().Children(func() { a.globalSettingsPage(c) }) }, 1200, 820)
			if !tt.HasText("正在切换到 gpt-5.6-luna · low，可离开此页") || tt.HasText("核对原操作") || tt.HasText("查询切换结果") || tt.HasText("重试") {
				t.Fatal(tt.Texts())
			}
			pause := DualStateSummary{ExtractionPaused: true, Reason: handoffPauseReason}
			if !a.ShowsHandoffPauseInline(pause) {
				t.Fatal("duplicate model pause notice")
			}
			pause.EngineFault = true
			if a.ShowsHandoffPauseInline(pause) {
				t.Fatal("unrelated engine fault hidden")
			}
			s.Handoff.Handoff.Status = status
			if status == "not_applied" {
				s.Handoff.Handoff.Reason = "generation_stop_unconfirmed"
				if !a.finishGenerationOperation(op.Operation) {
					t.Fatal("finish original")
				}
				s.HandoffOperation = ""
			}
			tt.Frame()
			if status == "not_applied" && !tt.HasText("旧任务尚未确认结束，本次未切换，仍使用 TRAE CLI") {
				t.Fatal(tt.Texts())
			}
			clickProjectUI(t, tt, "重试")
			drainReading(t, updates, func() bool { return !s.Busy })
			tt.Frame()
			if sent == "" || (sent == op.Operation) != (status == "not_registered") || !tt.HasText("使用中 · gpt-5.6-luna · low") || tt.HasText("重试") || len(s.PendingOperations) != 0 {
				t.Fatal("unexpected retry result", sent, tt.Texts())
			}
		})
	}
}
