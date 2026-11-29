package settings

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
)

func TestFirstGenerationSetupReadsOnlyConfigurationAndReusesProviderEditor(t *testing.T) {
	root := t.TempDir()
	token := filepath.Join(root, "manager")
	if err := os.WriteFile(token, []byte(strings.Repeat("x", 40)), 0600); err != nil {
		t.Fatal(err)
	}
	requests := make(chan string, 10)
	server := newTestHTTP(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.Method + " " + r.URL.Path
		if r.URL.Path != "/v1/generation" || r.Header.Get("Authorization") != "Bearer "+strings.Repeat("x", 40) {
			http.Error(w, "unexpected first-setup request", 500)
			return
		}
		json.NewEncoder(w).Encode(GenerationDirectory{Profiles: map[string][]GenerationRow{}, Validations: map[string]GenerationValidation{}})
	})

	a := newTestHost(Config{GenerationSetupOnly: true, ServiceURL: server.URL,
		GenerationFile: filepath.Join(root, "generation.json"),
		ProjectControl: &ProjectControlConfig{URL: server.URL, ManagementTokenFile: token}}, nil)
	a.client.HTTP = server.client
	updates := make(chan func(), 10)
	a.dispatch = func(fn func()) { updates <- fn }
	a.Start()
	generationUpdate(t, updates)
	if got := <-requests; got != "GET /v1/generation" {
		t.Fatalf("first setup sent %q", got)
	}
	tt := ui.NewTester(a.View, 1200, 820)
	if !tt.HasText("配置记忆提炼") || !tt.HasText("添加配置") || !a.integrations.Loaded {
		t.Fatal("first setup did not show the existing provider editor")
	}
	if len(requests) != 0 || a.integrations.Generation.Active != nil || a.integrations.Generation.Next != nil {
		t.Fatal("first setup read content or fabricated an active configuration")
	}
}

func TestGenerationTerminalValidationClearsObsoleteRunningMessage(t *testing.T) {
	root := t.TempDir()
	token := filepath.Join(root, "manager")
	if err := os.WriteFile(token, []byte(strings.Repeat("x", 40)), 0600); err != nil {
		t.Fatal(err)
	}
	server := newTestHTTP(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(GenerationValidation{Status: "passed", Plain: true, Schema: true, Quality: true})
	})

	a := newTestHost(Config{GenerationSetupOnly: true, GenerationFile: filepath.Join(root, "generation.json"),
		ProjectControl: &ProjectControlConfig{URL: server.URL, ManagementTokenFile: token}}, nil)
	a.client.HTTP = server.client
	updates := make(chan func(), 10)
	a.dispatch = func(fn func()) { updates <- fn }
	operation := "ui-first-validation"
	if err := a.recordGenerationOperation(generationUIOperation{Operation: operation, Kind: "validations", Profile: "api", Revision: 1}); err != nil {
		t.Fatal(err)
	}
	a.integrations.ValidationOperation = operation
	a.integrations.Message = "正在验证，会使用所选 Provider 的额度"
	a.pollGenerationValidation(operation)
	generationUpdate(t, updates)
	if a.integrations.Validation.Status != "passed" || a.integrations.Message != "" {
		t.Fatal("completed validation still claims a model call is running")
	}
	if a.integrations.ValidationCancel != nil {
		a.integrations.ValidationCancel()
	}
}

func TestGenerationEditingSeparatesActiveRevisionAndInvalidatesDraftValidation(t *testing.T) {
	s := IntegrationState{Generation: GenerationDirectory{Active: &GenerationRef{ID: "old", Revision: 1}, Profiles: map[string][]GenerationRow{
		"api": {{Revision: 2, Digest: "verified", Profile: GenerationProfile{Mode: "provider", Provider: "custom", Model: "test-model", Endpoint: "https://example.test/v1", CredentialConfigured: true, CredentialVersion: "version"}}}},
		Validations: map[string]GenerationValidation{"v": {Status: "passed", Digest: "verified", Plain: true, Schema: true, Quality: true}}}}
	s.editProfile("api", s.Generation.Profiles["api"][0])
	if !s.cleanSaved() || !s.Generation.validated(s.Saved) {
		t.Fatal("saved validated candidate missing")
	}
	s.Model = "edited-model"
	if s.cleanSaved() {
		t.Fatal("edited draft used old validation")
	}
	if s.Generation.Active.ID != "old" {
		t.Fatal("editing switched active processing")
	}
	s.Model = "test-model"
	s.APIKey = "replacement"
	if s.cleanSaved() {
		t.Fatal("new key reused old validation")
	}
}

func TestGenerationNewestUnknownResultWithdrawsOldSuccessAndShowsSafeReason(t *testing.T) {
	a := settingsFixture()
	a.page = "设置"
	a.access.SettingsSection = "记忆提炼"
	ref := &GenerationRef{ID: "api", Revision: 1}
	row := GenerationRow{Revision: 1, Digest: "same", Profile: GenerationProfile{Mode: "provider", Provider: "custom", Model: "synthetic", Endpoint: "https://example.test/v1"}}
	g := GenerationDirectory{Profiles: map[string][]GenerationRow{"api": {row}}, Validations: map[string]GenerationValidation{
		"z-old": {Status: "passed", Digest: "same", Plain: true, Schema: true, Quality: true, RegisteredRevision: 2},
		"a-new": {Status: "result_unknown", Digest: "same", ErrorCode: "validation_timeout", RegisteredRevision: 3, StructuredMode: "json_object", ModeEvidence: "official_adapter_request"},
	}}
	if g.validated(ref) {
		t.Fatal("old success concealed a newer unknown result")
	}
	a.integrations = IntegrationState{Loaded: true, GenerationLoaded: true, Editor: true, GenerationProviderDialog: true, ProfileID: "api", DraftMode: "provider", ProviderLabel: "OpenAI 兼容", Model: "synthetic", Endpoint: "https://example.test/v1", Saved: ref, Generation: g, ValidationOperation: "a-new", Validation: g.Validations["a-new"]}
	a.integrations.ValidationOperation = ""
	a.integrations.Validation = GenerationValidation{}
	a.integrations.editProfile("api", row)
	if a.integrations.ValidationOperation != "a-new" || a.integrations.Validation.ErrorCode != "validation_timeout" {
		t.Fatal("opening saved profile lost its original validation receipt")
	}
	tt := ui.NewTester(a.View, 1200, 820)
	if !tt.HasText("验证超时，请重试。") {
		t.Fatalf("timeout reason missing from rendered settings: %v", tt.Texts())
	}
	if !tt.HasText("本次结构化请求：JSON 对象") {
		t.Fatal("observed request mode missing from rendered settings")
	}
	a.integrations.Validation.ErrorCode = "synthetic-secret-never-show"
	tt = ui.NewTester(a.View, 1200, 820)
	for _, text := range tt.Texts() {
		if strings.Contains(text, "synthetic-secret-never-show") {
			t.Fatal("unknown error body leaked to settings")
		}
	}
	for key, v := range g.Validations {
		v.RegisteredRevision = 0
		g.Validations[key] = v
	}
	if g.validated(ref) {
		t.Fatal("unordered legacy conflict was treated as validated")
	}
}

func TestGenerationUnknownSaveClearsInputAndDoesNotRepeatMutation(t *testing.T) {
	root := t.TempDir()
	token := filepath.Join(root, "manager.token")
	if err := os.WriteFile(token, []byte(strings.Repeat("x", 40)), 0600); err != nil {
		t.Fatal(err)
	}
	var mutations atomic.Int32
	server := newTestHTTP(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "PUT" {
			mutations.Add(1)
			var body map[string]any
			json.NewDecoder(r.Body).Decode(&body)
			if body["api_key"] != "synthetic-secret" {
				t.Error("key missing from authenticated request")
			}
			w.WriteHeader(503)
			w.Write([]byte(`{"error":"unconfirmed"}`))
			return
		}
		w.Write([]byte(`{"recorded":false}`))
	})

	a := newTestHost(Config{ProjectControl: &ProjectControlConfig{URL: server.URL, ManagementTokenFile: token}}, nil)
	a.client.HTTP = server.client
	updates := make(chan func(), 8)
	a.dispatch = func(fn func()) { updates <- fn }
	a.integrations = IntegrationState{Loaded: true, Editor: true, GenerationProviderDialog: true, ProfileID: "api", DraftMode: "provider", ProviderLabel: "OpenAI", Model: "test", Endpoint: "https://example.test/v1", APIKey: "synthetic-secret"}
	a.saveGeneration()
	if a.integrations.KeyEpoch == 0 {
		t.Fatal("submitted password widget retained its old identity")
	}
	if a.integrations.APIKey != "" {
		t.Fatal("submitted key retained in editor")
	}
	select {
	case fn := <-updates:
		fn()
	case <-time.After(5 * time.Second):
		t.Fatal("save did not return")
	}
	if a.integrations.SaveOperation == "" {
		t.Fatal("unknown save lost original operation")
	}
	a.saveGeneration()
	if mutations.Load() != 1 {
		t.Fatal("unknown write repeated")
	}
	a.reviewGenerationSave()
	select {
	case fn := <-updates:
		fn()
	case <-time.After(5 * time.Second):
		t.Fatal("review did not return")
	}
	if mutations.Load() != 1 || a.integrations.SaveOperation == "" {
		t.Fatal("absent receipt was treated as safe to resubmit")
	}
}

func TestIntegrationSettingsUseSeparatePagesAndMaskProviderKey(t *testing.T) {
	a := settingsFixture()
	a.page = "设置"
	a.access.SettingsSection = "记忆提炼"
	a.integrations = IntegrationState{Loaded: true, GenerationLoaded: true, Editor: true, GenerationProviderDialog: true, ProfileID: "api", DraftMode: "provider", ProviderLabel: "OpenAI", Model: "synthetic", Endpoint: "https://example.test/v1", APIKey: "synthetic-secret-never-show",
		Generation: GenerationDirectory{Active: &GenerationRef{ID: "existing-codex", Revision: 1}, Profiles: map[string][]GenerationRow{"existing-codex": {{Revision: 1, Profile: GenerationProfile{Mode: "agent_bridge", Model: "old-model"}}}}}}
	tt := ui.NewTester(a.View, 1200, 820)
	for _, label := range []string{"提炼方式", "供应商协议", "API 地址", "API Key", "保存配置"} {
		if !tt.HasText(label) {
			t.Fatal("missing", label)
		}
	}
	for _, text := range tt.Texts() {
		if strings.Contains(text, "synthetic-secret-never-show") {
			t.Fatal("key appeared in rendered text")
		}
	}
	if tt.HasText("准备所选 Agent") {
		t.Fatal("Agent and Provider actions mixed")
	}
	fixtureImage(t, tt, "multi-agent-provider-1200x820-editor")
}

func TestIntegrationAgentListShowsDirectActionsAndHostLimits(t *testing.T) {
	a := settingsFixture()
	a.page = "设置"
	a.access.SettingsSection = "Agent 连接"
	a.integrations = IntegrationState{Loaded: true, Connections: ConnectionsDirectory{Connections: []AgentConnection{
		{ID: "codex", Kind: "codex", Status: "configured_pending_new_session", NewSessions: 1},
		{ID: "pi", Kind: "pi", Detected: true, Status: "prepared", Preview: &CodexConnectionPreview{ProposedSHA: "reviewed"}},
		{ID: "traex", Kind: "traex", Detected: true, Status: "activation_unknown"},
		{ID: "trae-ide", Kind: "trae_ide", Detected: true},
		{ID: "antigravity", Kind: "antigravity", Detected: true},
		{ID: "antigravity-uninstalled", Kind: "antigravity"},
		{ID: "claude", Kind: "claude_code", Detected: true},
		{ID: "cursor", Kind: "cursor"},
	}}}
	tt := ui.NewTester(a.View, 1200, 820)
	for _, label := range []string{"Codex", "pi", "TRAE CLI", "TRAE CN", "Gemini App", "其他 Agent（1）", "确认连接 pi", "连接 Gemini App", "等待确认", "等待采集验证"} {
		if !tt.HasText(label) {
			t.Fatal("missing Agent control", label)
		}
	}
	if tt.HasText("Claude Code") || tt.HasText("Cursor") {
		t.Fatal("unreleased non-beta hosts should be hidden")
	}
	if tt.HasText("批量连接") {
		t.Fatal("bulk connection toggle should be removed")
	}
	fixtureImage(t, tt, "multi-agent-1200x820-connections")
}

func TestHostExecutableChangedShowsClearReviewNoticeAndStatus(t *testing.T) {
	a := settingsFixture()
	a.page = "设置"
	a.access.SettingsSection = "Agent 连接"
	a.integrations = IntegrationState{Loaded: true, Connections: ConnectionsDirectory{Connections: []AgentConnection{
		{ID: "antigravity-1", Kind: "antigravity", Detected: true, Status: "requires_review", ErrorCode: "host_executable_changed", HostVersion: "1.5.13"},
	}}}
	tt := ui.NewTester(a.View, 1200, 820)
	for _, want := range []string{
		"Gemini App",
		"1.5.13",
		"应用已更新，待核对",
		"检测到 Gemini App 应用已更新，点击右侧「核对连接」确认后即可恢复正常。",
		"核对连接",
	} {
		if !tt.HasText(want) {
			t.Fatalf("missing expected text %q", want)
		}
	}
}

func TestAgentConnectionRowRegisteredAndHealthyShowBalancedBadges(t *testing.T) {
	a := settingsFixture()
	a.page = "设置"
	a.access.SettingsSection = "Agent 连接"
	a.integrations = IntegrationState{
		Loaded: true,
		Connections: ConnectionsDirectory{Connections: []AgentConnection{
			{ID: "codex", Kind: "codex", Detected: true, Status: "registered", HostVersion: "0.114.0"},
			{ID: "antigravity", Kind: "antigravity", Detected: true, Status: "registered", HostVersion: "1.150.1.1579"},
			{ID: "pi", Kind: "pi", Detected: true, Status: "configured_pending_new_session", HostVersion: "0.84.1",
				Capture: &AgentCaptureState{State: "healthy", LastSavedAt: 1794931200}},
		}},
	}
	tt := ui.NewTester(a.View, 1200, 820)
	for _, want := range []string{"Codex", "0.114.0", "已登记", "已在 Memlane 登记", "Gemini App", "1.150.1.1579", "自动采集正常", "最近采集"} {
		if !tt.HasText(want) {
			t.Fatalf("missing expected connection row text %q in %v", want, tt.Texts())
		}
	}
	titleBox, tOK := tt.Find("Codex")
	badgeBox, bOK := tt.Find("已登记")
	if !tOK || !bOK || badgeBox.X <= titleBox.X+200 {
		t.Fatalf("expected registered status badge in right control column: title=%+v badge=%+v", titleBox, badgeBox)
	}
}

func TestGenerationSourceEmptyGuideHasSpacingWithoutOverlap(t *testing.T) {
	for _, dark := range []bool{false, true} {
		a := settingsFixture()
		if dark {
			a.appearance = "dark"
		} else {
			a.appearance = "light"
		}
		applyAppearance(dark)
		t.Cleanup(func() { applyAppearance(false) })
		a.page = "设置"
		a.access.SettingsSection = "记忆提炼"
		a.integrations = IntegrationState{
			Loaded:           true,
			GenerationLoaded: true,
			Editor:           true,
			DraftMode:        "agent_bridge",
			Generation:       GenerationDirectory{},
		}
		tt := ui.NewTester(a.View, 1200, 820)
		titleBox, tOK := tt.Find("提炼来源")
		guideBox, gOK := tt.Find("未检测到可用于记忆提炼的本地 CLI 工具")
		if !tOK || !gOK {
			t.Fatalf("dark=%v missing source row or empty guide: %v", dark, tt.Texts())
		}
		if guideBox.Y <= titleBox.Y+titleBox.H+20 {
			t.Fatalf("dark=%v empty guide too close to source row: title=%+v guide=%+v", dark, titleBox, guideBox)
		}
	}
}

func TestAgentRefreshUsesForceAndKeepsLayoutStableWhileSpinning(t *testing.T) {
	root := t.TempDir()
	token := filepath.Join(root, "manager.token")
	if err := os.WriteFile(token, []byte(strings.Repeat("x", 40)), 0600); err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	var gotQuery string
	var gotGeneration atomic.Int32
	server := newTestHTTP(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/generation" {
			gotGeneration.Add(1)
		}
		if r.URL.Path == "/v1/connections" {
			gotQuery = r.URL.RawQuery
			select {
			case started <- struct{}{}:
			default:
			}
			<-release
			json.NewEncoder(w).Encode(ConnectionsDirectory{Revision: 2, Connections: []AgentConnection{
				{ID: "codex", Kind: "codex", Detected: true, Status: "configured_pending_new_session", Capture: &AgentCaptureState{State: "healthy"}},
			}})
			return
		}
		w.WriteHeader(404)
	})

	a := settingsFixture()
	a.config.ProjectControl = &ProjectControlConfig{URL: server.URL, ManagementTokenFile: token}
	a.client.HTTP = server.client
	updates := make(chan func(), 16)
	a.dispatch = func(fn func()) { updates <- fn }
	a.integrations = IntegrationState{Loaded: true, Connections: ConnectionsDirectory{Revision: 1, Connections: []AgentConnection{
		{ID: "codex", Kind: "codex", Detected: true, Status: "configured_pending_new_session", Capture: &AgentCaptureState{State: "waiting_message"}},
	}}}

	tt := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Padding(24).Children(func() { a.agentConnectionSettings(c) })
	}, 1000, 650)
	beforeCodex, ok := tt.Find("Codex")
	if !ok {
		t.Fatal("missing Codex row before refresh")
	}

	clickProjectUI(t, tt, "重新检测")
	<-started
	if tt.HasText("正在检测…") {
		t.Fatal("loading text banner should not appear above connections list")
	}
	loadingCodex, ok := tt.Find("Codex")
	if !ok || loadingCodex.Y != beforeCodex.Y {
		t.Fatalf("refresh shifted Codex row Y from %v to %v", beforeCodex.Y, loadingCodex.Y)
	}
	close(release)
	drainReading(t, updates, func() bool { return !a.integrations.Loading })
	tt.Frame()
	if gotQuery != "force=1" {
		t.Fatalf("expected force=1 query, got %q", gotQuery)
	}
	if gotGeneration.Load() != 0 {
		t.Fatal("connection recheck unexpectedly blocked on /v1/generation")
	}
	if !tt.HasText("自动采集正常") {
		t.Fatal("forced refresh did not update capture status")
	}
}

func TestIntegrationRecoveryActionsRemainVisibleWithoutAnOpenEditor(t *testing.T) {
	a := settingsFixture()
	a.page = "设置"
	a.access.SettingsSection = "记忆提炼"
	a.integrations = IntegrationState{Loaded: true, GenerationLoaded: true, PendingOperations: []generationUIOperation{
		{Operation: "ui-unconfirmed", Kind: "save", Profile: "saved-before-exit"},
	}}
	tt := ui.NewTester(a.View, 1200, 820)
	for _, label := range []string{"待核对操作", "保存配置 · saved-before-exit", "核对原操作"} {
		if !tt.HasText(label) {
			t.Fatal("reopened recovery control missing", label)
		}
	}
	if a.integrations.SaveOperation != "" || a.integrations.APIKey != "" {
		t.Fatal("reading recovery submitted or populated credentials")
	}
}

func TestConnectionUnknownMutationSurvivesReopenAndDoesNotResubmit(t *testing.T) {
	for _, action := range []string{"prepare", "activate"} {
		t.Run(action, func(t *testing.T) {
			root := t.TempDir()
			token := filepath.Join(root, "manager.token")
			if err := os.WriteFile(token, []byte(strings.Repeat("x", 40)), 0600); err != nil {
				t.Fatal(err)
			}
			var mutations atomic.Int32
			var receiptReady atomic.Bool
			transport := queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "POST" {
					if strings.HasPrefix(r.URL.Path, "/v1/connections/operations/") && strings.HasSuffix(r.URL.Path, "/reconcile") {
						var payload map[string]any
						if err := json.NewDecoder(r.Body).Decode(&payload); err != nil || payload["dry_run"] != true {
							t.Errorf("receipt review sent a mutating reconcile request: %v, %v", payload, err)
						}
						w.Write([]byte(`{"recorded":false,"status":"unrecorded","reconcilable":false}`))
						return
					}
					mutations.Add(1)
					pending, err := newTestHost(Config{ProjectControl: &ProjectControlConfig{ManagementTokenFile: token}}, nil).loadGenerationOperations()
					var payload map[string]any
					json.NewDecoder(r.Body).Decode(&payload)
					if err != nil || len(pending) != 1 || pending[0].Kind != "connection_"+action || pending[0].Operation != payload["operation_id"] {
						t.Error("installation preceded durable original operation", pending, err)
					}
					w.WriteHeader(503)
					w.Write([]byte(`{"error":"unconfirmed"}`))
					return
				}
				if strings.HasPrefix(r.URL.Path, "/v1/connections/operations/") {
					if receiptReady.Load() {
						json.NewEncoder(w).Encode(map[string]any{
							"recorded": true, "status": "complete", "operation_id": filepath.Base(r.URL.Path), "instance_id": "pi-test", "action": action,
							"result": map[string]any{"connection": AgentConnection{ID: "pi-test", Status: "prepared"}},
						})
					} else {
						w.Write([]byte(`{"recorded":false}`))
					}
					return
				}
				status := "not_connected"
				if action == "activate" {
					status = "prepared"
				}
				json.NewEncoder(w).Encode(ConnectionsDirectory{Revision: 1, Connections: []AgentConnection{{ID: "pi-test", Kind: "pi", Detected: true, Status: status, Preview: &CodexConnectionPreview{ProposedSHA: "reviewed"}}}})
			})
			config := Config{ProjectControl: &ProjectControlConfig{URL: coldStartTestURL, ManagementTokenFile: token}}
			a := newTestHost(config, nil)
			a.client.HTTP = &http.Client{Transport: transport}
			updates := make(chan func(), 16)
			a.dispatch = func(fn func()) { updates <- fn }
			a.connectAgents(action, []string{"pi-test"})
			deadline := time.After(5 * time.Second)
			for a.integrations.Busy {
				select {
				case fn := <-updates:
					fn()
				case <-deadline:
					t.Fatal("connection did not finish")
				}
			}
			reopened := newTestHost(config, nil)
			reopened.client.HTTP = a.client.HTTP
			pending, err := reopened.loadGenerationOperations()
			if err != nil || len(pending) != 1 {
				t.Fatalf("unknown connection operation lost on reopen: %v %v", pending, err)
			}
			reopened.integrations.PendingOperations = pending
			reopened.dispatch = a.dispatch
			reopened.connectAgents(action, []string{"pi-test"})
			if reopened.integrations.Busy || mutations.Load() != 1 {
				t.Fatal("unknown connection mutation resubmitted")
			}
			for _, ready := range []bool{false, true} {
				receiptReady.Store(ready)
				reopened.reviewConnectionOperation(pending[0])
				deadline = time.After(5 * time.Second)
				for reopened.integrations.Busy {
					select {
					case fn := <-updates:
						fn()
					case <-deadline:
						t.Fatal("receipt review did not finish")
					}
				}
				remaining, err := reopened.loadGenerationOperations()
				if err != nil || (len(remaining) == 0) != ready {
					t.Fatalf("incorrect review outcome: %v %v", remaining, err)
				}
				if mutations.Load() != 1 {
					t.Fatal("receipt review repeated installation")
				}
			}
		})
	}
}

func TestConnectionBatchCancellationPreservesFirstSuccessAndSkipsRemaining(t *testing.T) {
	root := t.TempDir()
	token := filepath.Join(root, "manager.token")
	if err := os.WriteFile(token, []byte(strings.Repeat("x", 40)), 0600); err != nil {
		t.Fatal(err)
	}
	started, release := make(chan struct{}), make(chan struct{})
	var released atomic.Bool
	defer func() {
		if released.CompareAndSwap(false, true) {
			close(release)
		}
	}()
	var mutations atomic.Int32
	var prepared atomic.Bool
	server := newTestHTTP(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			if mutations.Add(1) != 1 {
				t.Error("second batch item started after cancellation")
			}
			close(started)
			<-release
			prepared.Store(true)
			w.Write([]byte(`{"revision":2,"connection":{"instance_id":"pi-first","kind":"pi","detected":true,"status":"prepared","preview":{"proposed_sha256":"reviewed"}}}`))
			return
		}
		status := "not_connected"
		if prepared.Load() {
			status = "prepared"
		}
		json.NewEncoder(w).Encode(ConnectionsDirectory{Revision: 2, Connections: []AgentConnection{
			{ID: "pi-first", Kind: "pi", Detected: true, Status: status, Preview: &CodexConnectionPreview{ProposedSHA: "reviewed"}},
			{ID: "traex-second", Kind: "traex", Detected: true, Status: "not_connected"},
		}})
	})
	// Release the synthetic installer even if an assertion fails.
	defer func() {
		if released.CompareAndSwap(false, true) {
			close(release)
		}

	}()
	a := newTestHost(Config{ProjectControl: &ProjectControlConfig{URL: server.URL, ManagementTokenFile: token}}, nil)
	a.client.HTTP = server.client
	updates := make(chan func(), 16)
	a.dispatch = func(fn func()) { updates <- fn }
	a.connectAgents("prepare", []string{"pi-first", "traex-second"})
	deadline := time.After(5 * time.Second)
	waiting := true
	for waiting {
		select {
		case fn := <-updates:
			fn()
		case <-started:
			waiting = false
		case <-deadline:
			t.Fatal("first installer did not start")
		}
	}
	a.integrations.BatchStop.Store(true)
	released.Store(true)
	close(release)
	for a.integrations.Busy {
		select {
		case fn := <-updates:
			fn()
		case <-deadline:
			t.Fatal("cancelled batch did not finish")
		}
	}
	if mutations.Load() != 1 || len(a.integrations.Connections.Connections) != 2 || a.integrations.Connections.Connections[0].Status != "prepared" {
		t.Fatal("cancellation lost successful item or started remaining item")
	}
	if pending, err := a.loadGenerationOperations(); err != nil || len(pending) != 0 {
		t.Fatalf("successful original receipt not cleared: %v %v", pending, err)
	}
}

func TestConnectionBatchRechecksEligibilityFromServerBeforeMutation(t *testing.T) {
	root := t.TempDir()
	token := filepath.Join(root, "manager.token")
	if err := os.WriteFile(token, []byte(strings.Repeat("x", 40)), 0600); err != nil {
		t.Fatal(err)
	}
	var mutations atomic.Int32
	rows := []AgentConnection{
		{ID: "missing", Kind: "cursor", Status: "not_connected"},
		{ID: "connected", Kind: "pi", Detected: true, Status: "configured_pending_new_session"},
		{ID: "conflict", Kind: "traex", Detected: true, Status: "requires_review"},
		{ID: "staging", Kind: "codex", Detected: true, Status: "staging_unknown"},
		{ID: "identity", Kind: "claude_code", Detected: true, Status: "agent_creation_unconfirmed"},
		{ID: "prepared", Kind: "pi", Detected: true, Status: "prepared", Preview: &CodexConnectionPreview{ProposedSHA: "reviewed"}},
	}
	server := newTestHTTP(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			mutations.Add(1)
			t.Error("stale ineligible batch selection mutated host")
		}
		json.NewEncoder(w).Encode(ConnectionsDirectory{Revision: 1, Connections: rows})
	})

	a := newTestHost(Config{ProjectControl: &ProjectControlConfig{URL: server.URL, ManagementTokenFile: token}}, nil)
	a.client.HTTP = server.client
	updates := make(chan func(), 16)
	a.dispatch = func(fn func()) { updates <- fn }
	var ids []string
	for _, row := range rows {
		ids = append(ids, row.ID)
	}
	a.connectAgents("prepare", ids)
	deadline := time.After(5 * time.Second)
	for a.integrations.Busy {
		select {
		case fn := <-updates:
			fn()
		case <-deadline:
			t.Fatal("batch did not finish")
		}
	}
	if mutations.Load() != 0 {
		t.Fatal("ineligible item submitted")
	}
	if !connectionActionAllowed(rows[5], "activate") {
		t.Fatal("prepared item cannot be explicitly activated")
	}
}

func TestConnectionMissingComponentCannotPrepare(t *testing.T) {
	for _, detected := range []bool{true, false} {
		row := AgentConnection{ID: "pi-fixture", Kind: "pi", Status: "component_unavailable", Detected: detected}
		if connectionActionAllowed(row, "prepare") || connectionActionAllowed(row, "activate") {
			t.Fatal("missing component must not allow preparation or activation")
		}
		expected := "暂时无法连接"
		if !detected {
			expected = "未安装"
		}
		if got := connectionStatus(row); got != expected {
			t.Fatalf("status = %q, want %q", got, expected)
		}
	}
}

func TestPostUpgradeReceiptNoticeDoesNotClaimUnconfirmedDirectoryLightAndDark(t *testing.T) {
	for _, appearance := range []string{"light", "dark"} {
		t.Run(appearance, func(t *testing.T) {
			a := settingsFixture()
			a.config.ConfigFile = filepath.Join(t.TempDir(), "runtime.json")
			a.setAppearancePreference(appearance)
			a.page = "设置"
			a.access.SettingsSection = "Agent 连接"
			a.integrations = IntegrationState{
				Loaded:          true,
				EnvironmentOpen: map[string]bool{"antigravity-1": true},
				Connections: ConnectionsDirectory{Connections: []AgentConnection{{
					ID:                         "antigravity-1",
					Kind:                       "antigravity",
					Detected:                   true,
					Status:                     "environment_receipt_unconfirmed",
					HostVersion:                "1.5.14",
					Profile:                    "/Users/example/.gemini/config",
					EnvironmentVerified:        false,
					AwaitingPostUpgradeReceipt: true,
					LastReceiptAt:              1700000000,
					Capture:                    &AgentCaptureState{State: "waiting_session"},
				}}},
			}
			tt := ui.NewTester(a.View, 1200, 820)
			if !tt.HasText("应用更新后等待新一次会话回执，原有插件配置正常。") {
				t.Fatalf("[%s] missing calm post-upgrade message; texts=%v", appearance, tt.Texts())
			}
			if !tt.HasText("配置目录已确认，等待应用更新后的新一次会话回执。") {
				t.Fatalf("[%s] missing expanded directory post-upgrade message; texts=%v", appearance, tt.Texts())
			}
			if tt.HasText("已检测到会话，但还不能确认使用的是哪个配置目录。") {
				t.Fatalf("[%s] misleading directory unconfirmed copy appeared during post-upgrade wait; texts=%v", appearance, tt.Texts())
			}

			// Without AwaitingPostUpgradeReceipt, genuine unconfirmed directory still renders original guidance.
			a.integrations.Connections.Connections[0].AwaitingPostUpgradeReceipt = false
			tt.Frame()
			if !tt.HasText("已检测到会话，但还不能确认使用的是哪个配置目录。") {
				t.Fatalf("[%s] expected genuine directory-unconfirmed copy when not awaiting upgrade receipt; texts=%v", appearance, tt.Texts())
			}
		})
	}
}

func TestGenerationAgentApplyClearedOnErrorAndNavigation(t *testing.T) {
	root := t.TempDir()
	token := filepath.Join(root, "manager.token")
	if err := os.WriteFile(token, []byte(strings.Repeat("x", 40)), 0600); err != nil {
		t.Fatal(err)
	}
	var nextRequests atomic.Int32
	var handoffRequests atomic.Int32
	var putCount atomic.Int32
	server := newTestHTTP(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "PUT" && strings.HasPrefix(r.URL.Path, "/v1/generation/profiles/"):
			n := putCount.Add(1)
			if n == 1 {
				w.WriteHeader(400)
				w.Write([]byte(`{"error":"invalid_generation_profile"}`))
				return
			}
			w.Write([]byte(`{"result":{"id":"prov-1","revision":1}}`))
		case r.Method == "GET" && r.URL.Path == "/v1/generation":
			json.NewEncoder(w).Encode(GenerationDirectory{
				Revision:         2,
				HandoffAvailable: false,
				Active:           &GenerationRef{ID: "existing-codex", Revision: 1},
				Profiles: map[string][]GenerationRow{
					"prov-1": {{
						Revision: 1,
						Digest:   "d-prov",
						Profile:  GenerationProfile{Mode: "provider", Provider: "openai", Model: "gpt-test", Endpoint: "https://example.test/v1", CredentialConfigured: true, CredentialVersion: "v1"},
					}},
				},
				Validations: map[string]GenerationValidation{},
			})
		case r.Method == "PUT" && r.URL.Path == "/v1/generation/next":
			nextRequests.Add(1)
			w.WriteHeader(200)
			w.Write([]byte(`{}`))
		case strings.Contains(r.URL.Path, "/v1/generation/handoffs"):
			handoffRequests.Add(1)
			w.WriteHeader(200)
			w.Write([]byte(`{}`))
		default:
			w.WriteHeader(200)
			w.Write([]byte(`{}`))
		}
	})

	a := newTestHost(Config{
		GenerationFile: filepath.Join(root, "generation.json"),
		ProjectControl: &ProjectControlConfig{URL: server.URL, ManagementTokenFile: token},
	}, nil)
	a.client.HTTP = server.client
	updates := make(chan func(), 16)
	a.dispatch = func(fn func()) { updates <- fn }

	// 1. Synchronous validation failure must clear GenerationAgentApply immediately.
	a.integrations = IntegrationState{
		Loaded:               true,
		Editor:               true,
		ProfileID:            "agent-pi",
		DraftMode:            "agent_bridge",
		BridgeKind:           "pi",
		Model:                "",
		GenerationAgentApply: true,
	}
	a.saveGeneration()
	if a.integrations.GenerationAgentApply {
		t.Fatal("GenerationAgentApply leaked after synchronous save validation error")
	}

	// 2. Navigation helpers must clear GenerationAgentApply.
	a.integrations.GenerationAgentApply = true
	a.selectGenerationProfile("other", GenerationRow{Profile: GenerationProfile{Mode: "provider", Provider: "openai"}})
	if a.integrations.GenerationAgentApply {
		t.Fatal("selectGenerationProfile did not clear GenerationAgentApply")
	}
	a.integrations.GenerationAgentApply = true
	a.chooseGenerationSource("agent_bridge")
	if a.integrations.GenerationAgentApply {
		t.Fatal("chooseGenerationSource did not clear GenerationAgentApply")
	}
	a.integrations.GenerationAgentApply = true
	a.discardGenerationDraft()
	if a.integrations.GenerationAgentApply {
		t.Fatal("discardGenerationDraft did not clear GenerationAgentApply")
	}

	// 3. Failed 4xx agent save followed by successful Provider save must never trigger apply/next/handoff.
	a.integrations = IntegrationState{
		Loaded:               true,
		Editor:               true,
		ProfileID:            "agent-pi",
		DraftMode:            "agent_bridge",
		BridgeKind:           "pi",
		BridgeProvider:       "deepseek",
		Model:                "pi-model",
		GenerationAgentApply: true,
	}
	a.saveGeneration()
	generationUpdate(t, updates)
	if a.integrations.GenerationAgentApply {
		t.Fatal("GenerationAgentApply leaked after 4xx save failure")
	}

	a.integrations.ProfileID = "prov-1"
	a.integrations.DraftMode = "provider"
	a.integrations.ProviderLabel = "OpenAI"
	a.integrations.Model = "gpt-test"
	a.integrations.Endpoint = "https://example.test/v1"
	a.integrations.APIKey = "synthetic-key"
	a.saveGeneration()
	generationUpdate(t, updates)
	if nextRequests.Load() != 0 || handoffRequests.Load() != 0 || a.integrations.HandoffOpen {
		t.Fatalf("saving provider after failed agent apply triggered switch: next=%d handoff=%d open=%v",
			nextRequests.Load(), handoffRequests.Load(), a.integrations.HandoffOpen)
	}
}

func TestGenerationSaveConflictRetainsRevisionGuidanceAndClearsKey(t *testing.T) {
	root := t.TempDir()
	a := newTestHost(Config{GenerationFile: filepath.Join(root, "generation.json"), ProjectControl: beta3ControlConfig(t, root)}, nil)
	a.client.HTTP = &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut || r.URL.Path != "/v1/generation/profiles/api" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		w.WriteHeader(http.StatusConflict)
		w.Write([]byte(`{"code":"revision_conflict","phase":"pre_mutation"}`))
	})}
	s := &a.integrations
	s.Editor, s.ProfileID, s.DraftMode = true, "api", "provider"
	s.ProviderLabel, s.Model, s.Endpoint, s.APIKey = "OpenAI", "model", "https://example.test/v1", "synthetic-key"
	updates := make(chan func(), 8)
	a.dispatch = func(fn func()) { updates <- fn }
	a.saveGeneration()
	drainReading(t, updates, func() bool { return !s.Busy })
	if s.SaveOperation != "" || s.APIKey != "" ||
		!strings.Contains(s.Error, "设置已被其他窗口或命令行更新，请刷新后再试（revision_conflict）") ||
		!strings.Contains(s.Error, "新密钥需要重新填写") {
		t.Fatalf("revision conflict lost its guidance or key handling: %q", s.Error)
	}
}

func TestOllamaEditorHidesCloudCredentialAndKeepsSavedConfiguration(t *testing.T) {
	a := settingsFixture()
	a.page = "设置"
	a.access.SettingsSection = "记忆提炼"
	s := &a.integrations
	s.Loaded, s.GenerationLoaded = true, true
	row := GenerationRow{Revision: 1, Profile: GenerationProfile{Mode: "provider", Provider: "ollama", Model: "qwen3:4b", Endpoint: "http://127.0.0.1:11434"}}
	s.editProfile("local", row)
	s.GenerationProviderDialog = true
	s.APIKey = "previous-provider-draft"
	s.CredentialVersion = "previous-provider-version"
	p := s.draftProfile()
	if p.Provider != "ollama" || p.CredentialVersion != "" || !s.cleanSaved() {
		t.Fatal("local draft inherited cloud credential state")
	}
	tt := ui.NewTester(a.View, 1200, 820)
	for _, label := range tt.Texts() {
		if label == "API Key" || label == "Provider API Key" {
			t.Fatal("local provider showed a cloud credential field")
		}
	}
	if !tt.HasText("Ollama") || !tt.HasText("填写Ollama 地址，例如 http://127.0.0.1:11434，无需 API Key；模型需已在服务中可用。") {
		t.Fatalf("local provider editor did not explain its address/auth contract: %q", tt.Texts())
	}
}

func TestOllamaSaveUsesExistingManagementAPIWithoutACloudKeyOrActiveSwitch(t *testing.T) {
	root := t.TempDir()
	token := filepath.Join(root, "manager")
	if err := os.WriteFile(token, []byte(strings.Repeat("x", 40)), 0600); err != nil {
		t.Fatal(err)
	}
	requests := make(chan string, 8)
	profile := GenerationProfile{Mode: "provider", Provider: "ollama", Model: "qwen3:4b", Endpoint: "http://127.0.0.1:11434"}
	server := newTestHTTP(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.Method + " " + r.URL.Path
		if r.Header.Get("Authorization") != "Bearer "+strings.Repeat("x", 40) {
			t.Error("missing management authentication")
		}
		if r.Method == "PUT" && r.URL.Path == "/v1/generation/profiles/local" {
			var body map[string]json.RawMessage
			if json.NewDecoder(r.Body).Decode(&body) != nil || body["api_key"] != nil {
				t.Error("local save sent an invalid body or a cloud key")
			}
			var submitted GenerationProfile
			if json.Unmarshal(body["profile"], &submitted) != nil || submitted != profile {
				t.Error("local provider identity/address changed")
			}
			json.NewEncoder(w).Encode(map[string]any{"result": GenerationRef{ID: "local", Revision: 1}})
			return
		}
		if r.Method == "GET" && r.URL.Path == "/v1/generation" {
			json.NewEncoder(w).Encode(GenerationDirectory{Profiles: map[string][]GenerationRow{"local": {{Revision: 1, Profile: profile}}}})
			return
		}
		t.Error("save issued an unexpected request")
		http.Error(w, "unexpected request", 500)
	})

	a := newTestHost(Config{GenerationSetupOnly: true, GenerationFile: filepath.Join(root, "generation.json"),
		ProjectControl: &ProjectControlConfig{URL: server.URL, ManagementTokenFile: token}}, nil)
	a.client.HTTP = server.client
	updates := make(chan func(), 8)
	a.dispatch = func(fn func()) { updates <- fn }
	a.integrations.editProfile("local", GenerationRow{Profile: profile})
	a.integrations.APIKey = "previous-provider-draft"
	a.saveGeneration()
	if !a.integrations.Busy {
		t.Fatalf("local save rejected before request: %s", a.integrations.Error)
	}
	generationUpdate(t, updates)
	if a.integrations.Error != "" || a.integrations.Busy || !a.integrations.cleanSaved() {
		t.Fatalf("save not reconciled: %s", a.integrations.Error)
	}
	if a.integrations.Generation.Active != nil || a.integrations.Generation.Next != nil {
		t.Fatal("save selected or activated the local model")
	}
	if len(requests) != 2 {
		t.Fatal("save did not use exactly PUT then configuration read")
	}
}
