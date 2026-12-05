package settings

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/internal/bootstrap"
)

func firstGenerationFixture() (*testHost, GenerationRef) {
	a := setupLayoutFixture()
	a.environment.InitialStep, a.environment.RuntimeStarted = 3, true
	ref := GenerationRef{ID: "provider-setup", Revision: 2}
	row := GenerationRow{Revision: ref.Revision, Digest: "fixture-digest",
		Profile: GenerationProfile{Mode: "provider", Provider: "custom", Model: "example-model", Endpoint: "https://example.test/v1"}}
	s := &a.integrations
	s.Loaded, s.GenerationLoaded = true, true
	s.Generation = GenerationDirectory{Revision: 5, Profiles: map[string][]GenerationRow{ref.ID: {row}}}
	s.editProfile(ref.ID, row)
	return a, ref
}

func TestFirstGenerationSetupGuideAndEnableReasons(t *testing.T) {
	a, ref := firstGenerationFixture()
	s := &a.integrations
	a.onboarding.page = onboardingProcess
	for _, theme := range []string{"light", "dark"} {
		t.Run(theme, func(t *testing.T) {
			a.appearance = theme
			tt := ui.NewTester(a.View, 1200, 820)
			tt.SetPreferences(ui.Preferences{ReduceMotion: true})
			beta3RequireWindowLabels(t, tt, "用哪个模型提炼记忆？", "使用本机 Agent 的模型", "直接调用模型 API", "服务类型",
				"模型", "接口地址", "API Key", "验证并启用", "稍后配置，先进入 Memlane")
			for _, forbidden := range []string{"保存草稿", "设为待启用", "启用并完成", "Provider 配置"} {
				requiref(t, !(tt.HasText(forbidden)), "wizard exposed settings-only action %q: %v", forbidden, tt.Texts())
			}
			if _, shown := tt.Find("采样温度"); shown {
				t.Fatal("advanced fields were open by default")
			}
			if _, shown := tt.Find("最大输出 Token"); shown {
				t.Fatal("advanced fields were open by default")
			}
		})
	}
	// The settings and legacy resume paths still require each separate receipt.
	cases := []struct {
		change func()
		want   string
	}{
		{func() { a.environment.RuntimeStarted = false }, "记忆服务尚未启动"},
		{func() { a.environment.RuntimeStarted = true; s.Model = "unsaved" }, "请先保存当前草稿"},
		{func() { s.Model = "example-model" }, "草稿已保存，请先进行真实验证"},
		{func() { s.Validation = GenerationValidation{Status: "running"} }, "正在进行真实验证"},
		{func() { s.Validation = GenerationValidation{Status: "failed"} }, "验证尚未通过"},
		{func() {
			s.Validation = GenerationValidation{Status: "passed"}
			s.Generation.Validations = map[string]GenerationValidation{
				"passed": {Status: "passed", Digest: "fixture-digest", Plain: true, Schema: true, Quality: true},
			}
		}, "请先将当前配置设为待启用"},
		{func() { s.Generation.Next = &ref }, ""},
	}
	for _, tc := range cases {
		tc.change()
		if got := a.firstGenerationEnableBlocker(); !strings.Contains(got, tc.want) || tc.want == "" && got != "" {
			t.Fatalf("expected %q, got %q", tc.want, got)
		}
	}
}

func TestFirstGenerationDefaultsToSelectedCLIAndAllowsManualOverride(t *testing.T) {
	a, _ := firstGenerationFixture()
	s := &a.integrations
	s.Editor = false
	s.Generation.AgentBridges = map[string]GenerationProfile{
		"codex": {Mode: "agent_bridge", BridgeKind: "codex", Model: "codex-model"},
		"pi":    {Mode: "agent_bridge", BridgeKind: "pi", Model: "pi-model"},
		"traex": {Mode: "agent_bridge", BridgeKind: "traex"},
	}
	a.environment.SelectedAgents = []string{"traex"}
	if got := a.firstAvailableOnboardingCLI(); got != "codex" {
		t.Fatalf("unavailable selection should still allow the first available CLI, got %q", got)
	}
	a.environment.SelectedAgents = []string{"pi"}
	a.onboarding.page = onboardingProcess
	tt := ui.NewTester(a.View, 1200, 820)
	tt.SetPreferences(ui.Preferences{ReduceMotion: true})
	beta3RequireWindowLabels(t, tt, "使用 pi 当前账号 · pi-model", "验证会向所选模型发送测试请求。",
		"提炼时，会话和工具记录会交给这个 Agent 配置的模型服务，使用当前账号的额度。")
	clickProjectUI(t, tt, "使用 Codex 提炼")
	beta3RequireWindowLabels(t, tt, "使用 Codex 当前账号 · codex-model")
	clickProjectUI(t, tt, "直接调用模型 API")
	clickProjectUI(t, tt, "使用本机 Agent 的模型")
	beta3RequireWindowLabels(t, tt, "使用 Codex 当前账号 · codex-model")
}

func TestFirstGenerationRecommendsAgainAfterChangingCaptureAgents(t *testing.T) {
	for _, mode := range []string{"automatic", "manual_cli", "manual_api", "edited_api"} {
		t.Run(mode, func(t *testing.T) {
			a, _ := firstGenerationFixture()
			s := &a.integrations
			s.Editor = false
			s.Generation.AgentBridges = map[string]GenerationProfile{
				"codex": {Mode: "agent_bridge", BridgeKind: "codex", Model: "codex-model"},
				"pi":    {Mode: "agent_bridge", BridgeKind: "pi", Model: "pi-model"},
			}
			if mode == "edited_api" {
				s.Generation.AgentBridges = make(map[string]GenerationProfile)
			} else if mode == "manual_cli" {
				s.Generation.AgentBridges["traex"] = GenerationProfile{Mode: "agent_bridge", BridgeKind: "traex", Model: "trae-model"}
			}
			a.environment.SelectedAgents = []string{"codex"}
			a.showOnboardingProcess()
			tt := ui.NewTester(a.View, 1200, 820)
			tt.SetPreferences(ui.Preferences{ReduceMotion: true})
			if mode == "edited_api" {
				beta3RequireWindowLabels(t, tt, "接口地址")
				s.Model = "user-edited-model"
				s.Generation.AgentBridges["pi"] = GenerationProfile{Mode: "agent_bridge", BridgeKind: "pi", Model: "pi-model"}
			} else {
				beta3RequireWindowLabels(t, tt, "使用 Codex 当前账号 · codex-model")
			}
			switch mode {
			case "manual_cli":
				clickProjectUI(t, tt, "使用 TRAE CLI 提炼")
			case "manual_api":
				clickProjectUI(t, tt, "直接调用模型 API")
			}

			a.navigateOnboarding(onboardingAgents)
			tt.Frame()
			require(t, a.onboardingPage() == onboardingAgents, "did not return to Agent selection")
			a.environment.SelectedAgents = []string{"pi"}
			a.environment.InitialStep = 3
			a.showOnboardingProcess()
			tt.Frame()
			switch mode {
			case "automatic":
				beta3RequireWindowLabels(t, tt, "使用 pi 当前账号 · pi-model")
			case "manual_cli":
				beta3RequireWindowLabels(t, tt, "使用 TRAE CLI 当前账号 · trae-model")
			case "manual_api", "edited_api":
				beta3RequireWindowLabels(t, tt, "接口地址")
				requiref(t, !(mode == "edited_api" && s.Model != "user-edited-model"), "manual model edit was lost: %q", s.Model)
			}
		})
	}
}

func TestOnboardingAPITransferHintShowsOnlyServiceOrigin(t *testing.T) {
	for _, tc := range []struct {
		provider, endpoint, want string
	}{
		{"OpenAI 兼容", "https://example.test:8443/private/token?api_key=secret", "用于提炼的对话和工具记录会发送到 https://example.test:8443，费用按该服务的规则计算。"},
		{"OpenAI 兼容", "https://secret@example.test/v1", "用于提炼的对话和工具记录会发送到 配置的模型服务，费用按该服务的规则计算。"},
		{"Ollama", "http://127.0.0.1:11434", "提炼请求发送到本机 Ollama，无需 API Key。"},
	} {
		if got := onboardingAPITransferHint(tc.provider, tc.endpoint); got != tc.want {
			t.Errorf("transfer hint = %q, want %q", got, tc.want)
		}
	}
}

func TestFirstGenerationSetupShowsLivePhaseAndSlowNotice(t *testing.T) {
	a, _ := firstGenerationFixture()
	s := &a.integrations
	s.ValidationOperation = "slow"
	s.Validation = GenerationValidation{Status: "running", Phase: "probe"}
	s.ValidationStartedAt = time.Now().Add(-17 * time.Second)
	tt := ui.NewTester(func(c *ui.Context) { a.generationValidationStatus(c) }, 900, 300)
	assertHasText(t, tt, "正在向模型发送真实验证", "已等待 17 秒", "响应较慢", "停止验证")
	require(t, !(tt.HasText("重新验证")), "in-flight validation offered a retry")
	now := time.Unix(1000, 0)
	if elapsed := generationValidationElapsed(now, time.Time{}, GenerationValidation{Status: "running", StartedAt: 984.25}); elapsed != 15750*time.Millisecond {
		t.Fatalf("server start time not reflected: %v", elapsed)
	}
	s.rememberGenerationDraft()
	require(t, s.GenerationDrafts[s.ProfileID].ValidationStartedAt == s.ValidationStartedAt, "switching profiles would lose the client timer")
}

func TestFirstGenerationSetupRetriesSameSavedCandidate(t *testing.T) {
	for _, status := range []string{"failed", "result_unknown"} {
		t.Run(status, func(t *testing.T) {
			a, ref := firstGenerationFixture()
			s := &a.integrations
			code := "dns_resolution_failed"
			if status == "result_unknown" {
				code = "validation_timeout"
			}
			s.ValidationOperation = "ui-original-validation"
			s.Validation = GenerationValidation{Status: status, ErrorCode: code, FailedPhase: "probe",
				DiagnosticCode: "dns_resolution_failed", HTTPStatus: 502, NetworkError: "gaierror", ElapsedMs: 1200,
				BridgeErrorCode: "credential-secret-in-bridge-code"}
			tokenPath := filepath.Join(t.TempDir(), "manager")
			requireNoErr(t, os.WriteFile(tokenPath, []byte(strings.Repeat("a", 40)), 0600))
			type request struct {
				Profile   GenerationRef `json:"profile"`
				Operation string        `json:"operation_id"`
			}
			requests := make(chan request, 1)
			directory := s.Generation
			transport := queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/api/generation/validations":
					var body request
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Error(err)
					}
					requests <- body
					w.Write([]byte("{}"))
				case r.Method == http.MethodGet && r.URL.Path == "/api/generation":
					writeJSON(w, directory)
				default:
					http.NotFound(w, r)
				}
			})
			a.client.HTTP = &http.Client{Transport: transport}
			a.config.ProjectControl = &ProjectControlConfig{URL: "http://127.0.0.1:18777", ManagementTokenFile: tokenPath}
			a.dispatch = func(func()) {}
			if status == "result_unknown" {
				requireNoErr(t, a.recordGenerationOperation(generationUIOperation{Operation: s.ValidationOperation, Kind: "validations", Profile: ref.ID, Revision: ref.Revision}))
			}
			tt := ui.NewTester(func(c *ui.Context) { a.generationValidationStatus(c) }, 900, 300)
			assertHasText(t, tt, "失败阶段：向模型发送真实验证", "DNS 解析失败", "HTTP 502", "耗时 1.2 秒", "重新验证")
			requiref(t, !(status == "failed" && !tt.HasText("无法解析模型服务地址。")), "missing failure reason: %v", tt.Texts())
			requiref(t, !(status == "result_unknown" && !tt.HasText("验证超时，请重试。")), "timeout copy was lost: %v", tt.Texts())
			requiref(t, !(tt.HasText("核对原验证") || tt.HasText("已保留当前保存的配置")), "verbose boilerplate should not clutter validation status: %v", tt.Texts())
			require(t, !(tt.HasText("credential-secret") || tt.HasText("gaierror") || tt.HasText("dns_resolution_failed")), "rendered raw diagnostic code")
			select {
			case <-requests:
				t.Fatal("validation retried automatically")
			default:
			}
			clickProjectUI(t, tt, "重新验证")
			select {
			case got := <-requests:
				requiref(t, !(got.Profile != ref || got.Operation == "ui-original-validation"), "unexpected retry: %+v", got)
			case <-time.After(3 * time.Second):
				t.Fatal("explicit retry did not start")
			}
			require(t, !(*s.Saved != ref || !s.cleanSaved() || s.ValidationStartedAt.IsZero() || s.Validation.Phase != "queued"), "retry lost saved configuration or initial timing")
			if _, err := os.Stat(filepath.Join(a.generationOperationsDir(), "ui-original-validation.json")); !os.IsNotExist(err) {
				t.Fatalf("original pending operation was not cleared: %v", err)
			}
		})
	}
}

func TestFirstGenerationSetupNeverDisplaysUntrustedDiagnosticStrings(t *testing.T) {
	a, _ := firstGenerationFixture()
	s := &a.integrations
	s.ValidationOperation = "unsafe"
	s.Validation = GenerationValidation{Status: "failed", ErrorCode: "private-error", DiagnosticCode: "private-diagnostic",
		NetworkError: "private-network", BridgeErrorCode: "private-bridge", FailedPhase: "private-phase", HTTPStatus: 600}
	tt := ui.NewTester(func(c *ui.Context) { a.generationValidationStatus(c) }, 900, 300)
	requiref(t, !(tt.HasText("private-") || tt.HasText("HTTP 600") || !tt.HasText("验证未完成，请重试。") || !tt.HasText("重新验证")), "unexpected validation display: %v", tt.Texts())
}

func TestFirstGenerationSetupPoll404TransitionsToRetryableUnknownState(t *testing.T) {
	a, ref := firstGenerationFixture()
	tokenPath := filepath.Join(t.TempDir(), "manager")
	requireNoErr(t, os.WriteFile(tokenPath, []byte(strings.Repeat("a", 40)), 0600))
	transport := queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/generation/validations/") {
			w.WriteHeader(http.StatusNotFound)
			w.Write([]byte(`{"error":"generation_validation_not_found"}`))
			return
		}
		writeJSON(w, a.integrations.Generation)
	})
	a.client.HTTP = &http.Client{Transport: transport}
	a.config.ProjectControl = &ProjectControlConfig{URL: "http://127.0.0.1:18777", ManagementTokenFile: tokenPath}
	updates := make(chan func(), 8)
	a.dispatch = func(fn func()) { updates <- fn }
	a.integrations.ValidationOperation = "ui-missing-op"
	a.integrations.Validation = GenerationValidation{Status: "queued"}
	a.pollGenerationValidationWithTiming("ui-missing-op", time.Millisecond, 2*time.Second)
	select {
	case fn := <-updates:
		fn()
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for 404 poll update")
	}
	requiref(t, !(a.integrations.Validation.Status != "result_unknown" || a.integrations.Validation.ErrorCode != "validation_not_recorded"), "404 poll left validation stuck: %+v", a.integrations.Validation)
	require(t, !(!a.integrations.canRetryGenerationValidation() || *a.integrations.Saved != ref), "404 poll did not expose retry while preserving saved candidate")
}

type focusedGenerationHarness struct {
	a         *testHost
	updates   chan func()
	outcome   atomic.Value
	mu        sync.Mutex
	mutations []string
}

func newFocusedGenerationHarness(t *testing.T, outcome string) *focusedGenerationHarness {
	t.Helper()
	config, _ := beta3SetupRuntimeConfig(t)
	a := newTestHost(config, nil)
	a.initialSetup = true
	a.onboarding.page = onboardingProcess
	a.environment.InitialStep = 3
	a.environment.RuntimeStarted = true
	a.environment.RuntimePreparation = bootstrap.FirstRuntime{ConfigPath: config.ConfigFile}
	h := &focusedGenerationHarness{a: a, updates: make(chan func(), 32)}
	h.outcome.Store(outcome)
	a.dispatch = func(fn func()) { h.updates <- fn }

	ref := GenerationRef{ID: "provider-setup", Revision: 1}
	digest := strings.Repeat("d", 64)
	directory := GenerationDirectory{Revision: 4, Profiles: map[string][]GenerationRow{}, Validations: map[string]GenerationValidation{}}
	initial := GenerationDirectory{Revision: directory.Revision}
	a.integrations.Generation, a.integrations.GenerationLoaded = initial, true
	row := GenerationRow{Profile: GenerationProfile{Mode: "provider", Provider: "custom", Model: "demo-model", Endpoint: "https://example.test/v1"}}
	a.selectGenerationProfile(ref.ID, row)
	a.integrations.APIKey, a.integrations.Temperature = "test-api-key", "0"
	var validationOp string
	a.client.HTTP = &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		defer h.mu.Unlock()
		var req struct {
			Operation string          `json:"operation_id"`
			Revision  int64           `json:"expected_revision"`
			Profile   json.RawMessage `json:"profile"`
			Key       string          `json:"api_key"`
		}
		if r.Method != http.MethodGet {
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decode request %s: %v", r.URL.Path, err)
			}
			checkf(t, !(req.Revision != directory.Revision || req.Operation == ""), "stale revision or missing operation for %s: %+v", r.URL.Path, req)
		}
		switch {
		case r.Method == http.MethodPut && r.URL.Path == "/api/generation/profiles/"+ref.ID:
			h.mutations = append(h.mutations, "save")
			var profile GenerationProfile
			if err := json.Unmarshal(req.Profile, &profile); err != nil {
				t.Error(err)
			}
			checkf(t, !(profile.Temperature == nil || *profile.Temperature != 0 || profile.MaxOutputTokens != nil || req.Key != "test-api-key"), "wrong generation payload: %s", req.Profile)
			profile.CredentialConfigured, profile.CredentialVersion = true, "saved-credential"
			directory.Profiles[ref.ID] = []GenerationRow{{Revision: ref.Revision, Digest: digest, Profile: profile}}
			directory.Revision++
			writeJSON(w, map[string]any{"result": map[string]any{"id": ref.ID, "revision": ref.Revision, "digest": digest}})
		case r.Method == http.MethodPost && r.URL.Path == "/api/generation/validations":
			h.mutations = append(h.mutations, "validate")
			var candidate GenerationRef
			if err := json.Unmarshal(req.Profile, &candidate); err != nil || candidate != ref {
				t.Errorf("wrong validation reference: %+v (%v)", candidate, err)
			}
			validationOp = req.Operation
			directory.Revision++
			dirRef := ref
			directory.Validations[validationOp] = GenerationValidation{Status: "running", Digest: digest, Reference: &dirRef, RegisteredRevision: directory.Revision}
			writeJSON(w, map[string]any{"result": map[string]any{"operation_id": validationOp, "status": "queued"}})
		case r.Method == http.MethodGet && r.URL.Path == "/api/generation/validations/"+validationOp:
			validation := directory.Validations[validationOp]
			switch h.outcome.Load().(string) {
			case "pass", "activation conflict", "activation unknown":
				validation.Status, validation.Plain, validation.Schema, validation.Quality = "passed", true, true, true
			case "fail":
				validation.Status, validation.HTTPStatus, validation.ErrorCode = "failed", 401, "authentication_failed"
			case "timeout":
				validation.Status, validation.ErrorCode = "result_unknown", "validation_timeout"
			}
			directory.Validations[validationOp] = validation
			writeJSON(w, validation)
		case r.Method == http.MethodDelete && r.URL.Path == "/api/generation/validations/"+validationOp:
			h.mutations = append(h.mutations, "stop")
			validation := directory.Validations[validationOp]
			validation.Status, validation.ErrorCode = "failed", "validation_interrupted"
			directory.Validations[validationOp] = validation
			directory.Revision++
			writeJSON(w, map[string]any{"result": map[string]any{"operation_id": validationOp, "local_process_exited": true}})
		case r.Method == http.MethodPut && r.URL.Path == "/api/generation/next":
			h.mutations = append(h.mutations, "next")
			checkf(t, !(!directory.validated(&ref) || directory.Active != nil), "next requested before validation or with an earlier active: %+v", directory)
			directory.Next = &ref
			directory.Revision++
			writeJSON(w, map[string]any{"result": map[string]any{"next": directory.Next}})
		case r.Method == http.MethodGet && r.URL.Path == "/api/generation":
			writeJSON(w, directory)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	})}
	a.activateFirstRuntime = func(_ context.Context, prepared bootstrap.FirstRuntime, got bootstrap.FirstGenerationReference, gotDigest string, revision int64) error {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.mutations = append(h.mutations, "activate")
		if prepared.ConfigPath != config.ConfigFile || got.ID != ref.ID || got.Revision != ref.Revision ||
			gotDigest != digest || revision != directory.Revision || !directory.validated(&ref) ||
			directory.Next == nil || *directory.Next != ref || directory.Active != nil {
			t.Errorf("activation had wrong or incomplete prerequisites: %+v %s %d", got, gotDigest, revision)
		}
		switch h.outcome.Load().(string) {
		case "activation conflict":
			directory.Revision++
			return &ControlResponseError{Status: 409, Code: "revision_conflict", Phase: "pre_mutation"}
		case "activation unknown":
			return &ControlResponseError{Status: 409, Code: "revision_conflict", Phase: "post_mutation"}
		}
		directory.Active, directory.Next = &ref, nil
		var runtime map[string]any
		b, err := os.ReadFile(prepared.ConfigPath)
		if err != nil {
			return err
		}
		if err := json.Unmarshal(b, &runtime); err != nil {
			return err
		}
		runtime["first_install"] = bootstrap.FirstInstallation{Schema: 1, StoreID: config.FirstInstall.StoreID, Setup: false}
		runtime["generation_mode"], runtime["model"] = "provider", directory.Profiles[ref.ID][0].Profile.Model
		active, _ := json.Marshal(map[string]any{"schema_version": 2, "active": directory.Active, "profiles": directory.Profiles})
		if err := os.WriteFile(config.GenerationFile, active, 0600); err != nil {
			return err
		}
		state := []byte(`{"schema_version":1,"initialization_completed_at":"2026-11-25T12:34:56Z","first_used_date":"2026-11-25","first_used_timezone":"UTC"}`)
		if err := os.WriteFile(filepath.Join(filepath.Dir(config.ConfigFile), "client-state.json"), state, 0600); err != nil {
			return err
		}
		b, err = json.Marshal(runtime)
		if err != nil {
			return err
		}
		return os.WriteFile(prepared.ConfigPath, b, 0600)
	}
	return h
}

func (h *focusedGenerationHarness) requireMutations(t *testing.T, want ...string) {
	t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	requiref(t, reflect.DeepEqual(h.mutations, want), "mutations %v, want %v", h.mutations, want)
}

func TestFocusedOnboardingValidationEnablesOnlyAfterAllFourOperations(t *testing.T) {
	h := newFocusedGenerationHarness(t, "pass")
	tt := ui.NewTester(h.a.View, 1200, 820)
	tt.SetPreferences(ui.Preferences{ReduceMotion: true})
	clickProjectUI(t, tt, "模型 ID")
	require(t, tt.Focused("模型 ID"), "model field did not receive keyboard focus")
	tt.Key(0, ui.KeyEnter)
	tt.Compose("模型", 2)
	tt.Key(0, ui.KeyEnter)
	tt.Compose("", 0)
	require(t, !(h.a.integrations.Busy), "Enter or IME confirmation in the model field started verification")
	h.requireMutations(t)
	clickProjectUI(t, tt, "验证并启用")
	drainReading(t, h.updates, func() bool { return !h.a.integrations.Busy })
	h.requireMutations(t, "save", "validate", "next", "activate")
	requiref(t, !(h.a.onboardingPage() != onboardingDone || !h.a.initialSetup || h.a.integrations.Generation.Active == nil), "successful activation did not reach the completion page: page=%v error=%q", h.a.onboardingPage(), h.a.onboardingGeneration.failure)
	tt.Frame()
	beta3RequireWindowLabels(t, tt, "记忆提炼已启用", "进入 Memlane")
}

func TestFocusedOnboardingFailedVerificationKeepsSavedProfileForRetry(t *testing.T) {
	h := newFocusedGenerationHarness(t, "fail")
	h.a.runOnboardingGeneration()
	drainReading(t, h.updates, func() bool { return !h.a.integrations.Busy })
	h.requireMutations(t, "save", "validate")
	g, s := &h.a.onboardingGeneration, &h.a.integrations
	requiref(t, !(g.phase != onboardingValidating || s.Generation.Active != nil || s.Generation.Next != nil || !s.cleanSaved() || s.APIKey != "" || s.Temperature != "0"), "failed validation lost saved profile or selected an active profile: %+v", g)
	tt := ui.NewTester(h.a.View, 1200, 820)
	tt.SetPreferences(ui.Preferences{ReduceMotion: true})
	assertHasText(t, tt, "保存配置", "发送一次简短测试请求", "启用并启动记忆提炼", "HTTP 401", "请检查凭据和模型权限", "修改配置", "重新验证")
	h.outcome.Store("pass")
	clickProjectUI(t, tt, "重新验证")
	drainReading(t, h.updates, func() bool { return !s.Busy })
	h.requireMutations(t, "save", "validate", "validate", "next", "activate")
}

func TestFocusedOnboardingStopsSlowValidationWithoutSelectingNext(t *testing.T) {
	h := newFocusedGenerationHarness(t, "slow")
	h.a.runOnboardingGeneration()
	g, s := &h.a.onboardingGeneration, &h.a.integrations
	drainReading(t, h.updates, func() bool { return g.validation.Status == "running" })
	g.validationStarted = time.Now().Add(-16 * time.Second)
	tt := ui.NewTester(h.a.View, 1200, 820)
	tt.SetDark(true)
	tt.SetPreferences(ui.Preferences{ReduceMotion: true})
	requiref(t, tt.HasText("响应较慢"), "missing slow notice: %v", tt.Texts())
	tt.Scroll(600, 550, 0, 700)
	fixtureImage(t, tt, "focused-processing-slow-dark")
	clickProjectUI(t, tt, "停止验证")
	drainReading(t, h.updates, func() bool { return !s.Busy })
	h.requireMutations(t, "save", "validate", "stop")
	requiref(t, !(!strings.Contains(g.failure, "已停止验证") || !s.cleanSaved() || s.Generation.Active != nil || s.Generation.Next != nil), "cancellation did not preserve saved, inactive config: %+v", g)
}

func TestFocusedOnboardingGenerationDefaultsToLoggedInCLI(t *testing.T) {
	a, _ := firstGenerationFixture()
	a.onboarding.page = onboardingProcess
	a.integrations.Editor = false
	a.integrations.Generation = GenerationDirectory{
		Revision: 1,
		AgentBridges: map[string]GenerationProfile{
			"pi": {Mode: "agent_bridge", BridgeKind: "pi", Model: "pi-default-model"},
		},
		DetectedProcessingCLIs: []string{"pi", "traex"},
	}
	tt := ui.NewTester(a.View, 1200, 820)
	tt.SetPreferences(ui.Preferences{ReduceMotion: true})
	s := &a.integrations
	requiref(t, !(s.DraftMode != "agent_bridge" || s.BridgeKind != "pi" || !tt.HasText("推荐") || !tt.HasText("pi-default-model · 已登录")), "logged-in CLI was not recommended and selected: %v", tt.Texts())
	fixtureImage(t, tt, "focused-processing-agent-light")
	clickProjectUI(t, tt, "复制 TRAE CLI 登录命令")
	require(t, !(tt.Clipboard() != "traecli login" || s.BridgeKind != "pi"), "disabled CLI did not expose its login command")
	clickProjectUI(t, tt, "直接调用模型 API")
	requiref(t, !(s.ProviderLabel != "OpenAI 兼容" || !tt.HasText("API Key")), "unexpected API defaults: %v", tt.Texts())
	s.ProviderLabel = "Ollama"
	tt.Frame()
	if _, shown := tt.Find("API Key"); shown {
		t.Fatal("Ollama should hide the API key field")
	}
}

type generationTestTransport func(*http.Request) (*http.Response, error)

func (f generationTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestOnboardingValidationNotRegisteredCanBeRetried(t *testing.T) {
	h := newFocusedGenerationHarness(t, "pass")
	a := h.a
	original := a.client.HTTP.Transport
	var dropped atomic.Bool
	a.client.HTTP.Transport = generationTestTransport(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodPost && r.URL.Path == "/api/generation/validations" && !dropped.Swap(true) {
			return nil, io.ErrUnexpectedEOF
		}
		if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/generation/validations/") {
			h.mu.Lock()
			unregistered := len(h.mutations) == 1
			h.mu.Unlock()
			if unregistered {
				return queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
					w.WriteHeader(http.StatusNotFound)
					writeJSON(w, map[string]string{"error": "generation_validation_not_found"})
				}).RoundTrip(r)
			}
		}
		if r.URL.Path == "/api/connections" {
			return queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
				writeJSON(w, ConnectionsDirectory{})
			}).RoundTrip(r)
		}
		return original.RoundTrip(r)
	})
	a.runOnboardingGeneration()
	drainReading(t, h.updates, func() bool { return !a.integrations.Busy })
	require(t, a.integrations.hasPendingGeneration(), "the disconnected POST did not leave a receipt to check")
	tt := ui.NewTester(a.View, 1200, 820)
	clickProjectUI(t, tt, "核对原操作")
	drainReading(t, h.updates, func() bool {
		return a.integrations.Validation.Status == "result_unknown" && !a.integrations.Loading
	})
	tt.Frame()
	requiref(t, !(a.integrations.hasPendingGeneration() || !tt.HasText("服务端未登记这次验证")), "unregistered operation still locks the wizard: %v", tt.Texts())
	clickProjectUI(t, tt, "重新验证")
	drainReading(t, h.updates, func() bool { return !a.integrations.Busy })
	h.requireMutations(t, "save", "validate", "next", "activate")
	require(t, a.onboardingPage() == onboardingDone, "retry did not enable generation")
}

func TestOnboardingActivationPreMutationRejectionRefreshesRevision(t *testing.T) {
	h := newFocusedGenerationHarness(t, "activation conflict")
	a := h.a
	a.runOnboardingGeneration()
	drainReading(t, h.updates, func() bool { return !a.integrations.Busy })
	tt := ui.NewTester(a.View, 1200, 820)
	assertHasText(t, tt, "重新验证", "修改配置", "稍后配置，先进入 Memlane")
	requiref(t, !(tt.HasText("核对启用结果") || !a.canDeferFirstGenerationSetup() || a.integrations.Generation.Revision != 8), "stale activation retained: revision=%d", a.integrations.Generation.Revision)
	h.outcome.Store("pass")
	clickProjectUI(t, tt, "重新验证")
	drainReading(t, h.updates, func() bool { return !a.integrations.Busy })
	h.requireMutations(t, "save", "validate", "next", "activate", "validate", "next", "activate")
	require(t, a.onboardingPage() == onboardingDone, "retry did not enable generation at the refreshed revision")
}

func TestOnboardingUnknownActivationKeepsOriginalRequest(t *testing.T) {
	h := newFocusedGenerationHarness(t, "activation unknown")
	a := h.a
	a.runOnboardingGeneration()
	drainReading(t, h.updates, func() bool { return !a.integrations.Busy })
	tt := ui.NewTester(a.View, 1200, 820)
	requiref(t, !(!tt.HasText("核对启用结果") || tt.HasText("修改配置") || a.canDeferFirstGenerationSetup()), "unknown activation unlocked editing: %v", tt.Texts())
	h.outcome.Store("pass")
	clickProjectUI(t, tt, "核对启用结果")
	drainReading(t, h.updates, func() bool { return !a.integrations.Busy })
	h.requireMutations(t, "save", "validate", "next", "activate", "activate")
}

func TestFocusedOnboardingRecordedTimeoutClearsJournalAndAllowsImmediateRetry(t *testing.T) {
	prevPoll := onboardingValidationPollInterval
	onboardingValidationPollInterval = time.Millisecond
	t.Cleanup(func() { onboardingValidationPollInterval = prevPoll })

	h := newFocusedGenerationHarness(t, "timeout")
	a := h.a

	a.runOnboardingGeneration()
	drainReading(t, h.updates, func() bool { return !a.integrations.Busy })
	requiref(t, !(a.integrations.hasPendingGeneration()), "recorded validation_timeout left pending op locking wizard: %+v", a.integrations.PendingOperations)
	requiref(t, strings.Contains(a.onboardingGeneration.failure, "验证超时"), "missing timeout failure copy: %q", a.onboardingGeneration.failure)

	h.outcome.Store("pass")
	tt := ui.NewTester(a.View, 1200, 820)
	clickProjectUI(t, tt, "重新验证")
	drainReading(t, h.updates, func() bool { return !a.integrations.Busy })
	requiref(t, a.onboardingPage() == onboardingDone, "retry after recorded timeout did not complete onboarding: page=%v failure=%q", a.onboardingPage(), a.onboardingGeneration.failure)
}

func TestFocusedOnboardingStopValidation404ClearsJournalAndUnlocksRetry(t *testing.T) {
	prevPoll := onboardingValidationPollInterval
	onboardingValidationPollInterval = time.Millisecond
	t.Cleanup(func() { onboardingValidationPollInterval = prevPoll })

	h := newFocusedGenerationHarness(t, "slow")
	a := h.a
	orig := a.client.HTTP.Transport
	a.client.HTTP.Transport = generationTestTransport(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/api/generation/validations/") {
			return queueTestTransport(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusNotFound)
				w.Write([]byte(`{"error":"generation_validation_not_found"}`))
			}).RoundTrip(r)
		}
		return orig.RoundTrip(r)
	})

	a.runOnboardingGeneration()
	drainReading(t, h.updates, func() bool { return a.onboardingGeneration.validation.Status == "running" })
	a.stopOnboardingValidation()
	drainReading(t, h.updates, func() bool { return !a.integrations.Busy })
	requiref(t, !(a.integrations.hasPendingGeneration() || !strings.Contains(a.onboardingGeneration.failure, "已停止验证")), "delete 404 did not unlock onboarding: pending=%+v failure=%q", a.integrations.PendingOperations, a.onboardingGeneration.failure)
}
