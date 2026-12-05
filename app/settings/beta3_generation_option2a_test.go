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
	"github.com/zwhu/memlane/internal/bootstrap"
)

func beta3ControlConfig(t *testing.T, root string) *ProjectControlConfig {
	t.Helper()
	token := filepath.Join(root, "manager.token")
	requireNoErr(t, os.WriteFile(token, []byte(strings.Repeat("a", 40)), 0600))
	return &ProjectControlConfig{URL: coldStartTestURL, ManagementTokenFile: token}
}

func beta3GenerationTester(a *testHost) *ui.Tester {
	return ui.NewTester(func(c *ui.Context) {
		applyAppearance(a.effectiveDark(c.Theme().Dark))
		ui.Themed(c, homeTheme).Fill().Padding(24).Children(func() { a.generationWorkspaceContent(c, true, true) })
	}, 1200, 820)
}

func TestBeta3DiscoveredCLIRequiresExplicitSaveValidationAndActivate(t *testing.T) {
	root := t.TempDir()
	profile := GenerationProfile{Mode: "agent_bridge", BridgeKind: "codex", Model: "codex-model"}
	ref := GenerationRef{ID: "agent-codex", Revision: 1}
	row := GenerationRow{Revision: 1, Profile: profile, Digest: strings.Repeat("a", 64)}
	directory := GenerationDirectory{Revision: 5, AgentBridges: map[string]GenerationProfile{"codex": profile}}
	var saved, validated, activated atomic.Int32
	receipt := GenerationValidation{Digest: row.Digest, RegisteredRevision: 7, Status: "passed", Plain: true, Schema: true, Quality: true}
	transport := queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "PUT" && r.URL.Path == "/api/generation/profiles/"+ref.ID:
			saved.Add(1)
			writeJSON(w, map[string]any{"result": ref})
		case r.Method == "POST" && r.URL.Path == "/api/generation/validations":
			validated.Add(1)
			w.Write([]byte("{}"))
		case r.Method == "POST" && r.URL.Path == "/api/generation/activate":
			activated.Add(1)
			w.Write([]byte("{}"))
		case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/api/generation/validations/"):
			writeJSON(w, receipt)
		case r.Method == "GET" && r.URL.Path == "/api/generation":
			result := directory
			if saved.Load() > 0 {
				result.Revision = 6
				result.Profiles = map[string][]GenerationRow{ref.ID: {row}}
			}
			if validated.Load() > 0 {
				result.Revision = 7
				result.Validations = map[string]GenerationValidation{"probe": receipt}
			}
			if activated.Load() > 0 {
				result.Revision = 8
				result.Active = &ref
			}
			writeJSON(w, result)
		case r.Method == "GET" && r.URL.Path == "/api/connections":
			w.Write([]byte("{}"))
		default:
			t.Errorf("unexpected generation request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	})
	a := newTestHost(Config{GenerationFile: filepath.Join(root, "generation.json"), ProjectControl: beta3ControlConfig(t, root)}, nil)
	a.client.HTTP = &http.Client{Transport: transport}
	updates := make(chan func(), 16)
	a.dispatch = func(fn func()) { updates <- fn }
	a.initialSetup, a.environment.RuntimeStarted = true, true
	s := &a.integrations
	s.Loaded, s.Generation = true, directory
	a.newGenerationProfile("agent_bridge")
	tt := beta3GenerationTester(a)
	clickProjectUI(t, tt, "配置模型："+ref.ID)
	require(t, !(s.ProfileID != ref.ID || s.BridgeKind != "codex" || !s.availableProcessingBridge("codex")), "CLI was not selectable independently of capture")
	s.GenerationAgentApply = true
	clickProjectUI(t, tt, "保存配置")
	drainReading(t, updates, func() bool { return !s.Busy })
	require(t, !(saved.Load() != 1 || validated.Load() != 0 || activated.Load() != 0 || !s.cleanSaved() || s.GenerationAgentApply), "save did more than persist the draft")
	require(t, !a.generationCanUse(&ref), "unvalidated bridge can be used")
	tt.Frame()
	clickProjectUI(t, tt, "验证（会消耗额度）")
	drainReading(t, updates, func() bool { return s.Validation.Status == "passed" && !s.Loading })
	require(t, !(validated.Load() != 1 || activated.Load() != 0 || !a.generationCanUse(&ref)), "verification did not publish eligibility")
	tt.Frame()
	clickProjectUI(t, tt, "启用")
	drainReading(t, updates, func() bool { return !s.Busy })
	require(t, !(activated.Load() != 1 || s.Generation.Active == nil || *s.Generation.Active != ref), "activate did not activate validated profile")
}

func TestBeta3EmptyProcessingCLIGuideActions(t *testing.T) {
	root := t.TempDir()
	var refreshes atomic.Int32
	a := newTestHost(Config{GenerationFile: filepath.Join(root, "generation.json"), ProjectControl: beta3ControlConfig(t, root)}, nil)
	a.client.HTTP = &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/generation" {
			refreshes.Add(1)
			json.NewEncoder(w).Encode(GenerationDirectory{AgentBridges: map[string]GenerationProfile{
				"codex": {Mode: "agent_bridge", BridgeKind: "codex", Model: "discovered-model"},
			}})
			return
		}
		w.Write([]byte("{}"))
	})}
	updates := make(chan func(), 8)
	a.dispatch = func(fn func()) { updates <- fn }
	a.integrations.Connections.Connections = []AgentConnection{{Kind: "trae_ide", Detected: true}}
	a.chooseGenerationSource("agent_bridge")
	var docs string
	a.host.OpenExternalURL = func(url string) error { docs = url; return nil }
	tt := beta3GenerationTester(a)
	requiref(t, !(tt.HasText("知识") || tt.HasText("未检测到 CLI") || !tt.HasText("未检测到可用于记忆提炼的本地 CLI 工具")), "unexpected empty state: %v", tt.Texts())
	for _, cli := range bootstrap.RecommendedProcessingCLIs() {
		checkf(t, !(!tt.HasText(cli.DisplayName) || !tt.HasText(cli.LoginHint)), "missing recommendation for %s", cli.DisplayName)
		if cli.InstallCommand != "" {
			checkf(t, tt.HasText(cli.InstallCommand), "missing install command for %s", cli.DisplayName)
			clickProjectUI(t, tt, "复制命令 "+cli.DisplayName)
			requiref(t, tt.Clipboard() == cli.InstallCommand, "incorrect install command for %s", cli.DisplayName)
		}
		if cli.DocsURL != "" {
			clickProjectUI(t, tt, "查看文档 "+cli.DisplayName)
			requiref(t, docs == cli.DocsURL, "incorrect documentation URL for %s", cli.DisplayName)
		}
	}
	clickProjectUI(t, tt, "复制指令，让 TRAE CN 帮我安装 CLI")
	prompt := tt.Clipboard()
	requiref(t, !(prompt != agentTakeoverInstallCLIPrompt("TRAE CN") || !strings.Contains(prompt, "记忆") || strings.Contains(prompt, "知识") || strings.Contains(prompt, "xattr")), "incorrect takeover prompt: %q", prompt)
	a.integrations.Connections.Connections = []AgentConnection{{Kind: "codex", Status: "configured_pending_new_session"}}
	require(t, !(a.integrations.availableProcessingBridge("codex") || a.integrations.hasAvailableProcessingBridge()), "a capture connection was mistaken for a usable processing CLI")
	tt.Frame()
	require(t, tt.HasText("未检测到可用于记忆提炼的本地 CLI 工具"), "an unavailable capture-connected CLI hid the installation guide")
	clickProjectUI(t, tt, "改用模型 API / Ollama")
	require(t, a.integrations.DraftMode == "provider", "provider action did not change the source")
	a.chooseGenerationSource("agent_bridge")
	tt.Frame()
	clickAndDrain(t, tt, updates, "已装好，重新检测", func() bool { return !a.integrations.Loading })
	require(t, !(refreshes.Load() != 1 || !tt.HasText("Codex CLI") || tt.HasText("已装好，重新检测")), "live detection did not replace the guide with the new CLI")
}

func TestBeta3UnconfiguredProcessingCLIGuide(t *testing.T) {
	const heading = "已检测到本机 CLI，请先完成登录与默认模型配置"
	for _, mode := range []string{"light", "dark"} {
		t.Run(mode, func(t *testing.T) {
			a := newTestHost(Config{}, nil)
			a.appearance = mode
			s := &a.integrations
			s.Loaded, s.GenerationLoaded = true, true
			requireNoErr(t, json.Unmarshal([]byte(`{"detected_processing_clis":["codex","pi","traex","opencode"]}`), &s.Generation))
			a.chooseGenerationSource("agent_bridge")
			require(t, a.hasDetectedProcessingCLI() && a.isDetectedProcessingCLI("codex") && a.isDetectedProcessingCLI("pi") && a.isDetectedProcessingCLI("traex") && !a.isDetectedProcessingCLI("opencode"), "unexpected detected processing CLIs")
			guide := beta3GenerationTester(a)
			requiref(t, guide.HasText(heading) && guide.HasText("Codex") && guide.HasText("pi") && guide.HasText("TRAE CLI") && guide.HasText("已登录，重新检测"), "missing unconfigured CLI guide: %v", guide.Texts())
			s.Generation.AgentBridges = map[string]GenerationProfile{"pi": {}}
			unconfigured := a.detectedUnconfiguredProcessingCLIs()
			requiref(t, !(len(unconfigured) != 2 || unconfigured[0].Kind != "codex" || unconfigured[1].Kind != "traex"), "available bridge was not filtered in recommendation order: %+v", unconfigured)
			s.Generation = GenerationDirectory{}
			requireNoErr(t, json.Unmarshal([]byte(`{"detected_processing_clis":[]}`), &s.Generation))
			require(t, !a.hasDetectedProcessingCLI(), "explicit empty detected_processing_clis should report none")
		})
	}
}

func TestBeta3GenerationRefreshKeepsCLIWhenConnectionsFail(t *testing.T) {
	root := t.TempDir()
	a := newTestHost(Config{GenerationFile: filepath.Join(root, "generation.json"), ProjectControl: beta3ControlConfig(t, root)}, nil)
	s := &a.integrations
	s.Connections.Revision = 4
	a.client.HTTP = &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/connections" && r.URL.Query().Get("force") == "1":
			w.WriteHeader(http.StatusInternalServerError)
		case r.Method == http.MethodGet && r.URL.Path == "/api/generation":
			json.NewEncoder(w).Encode(GenerationDirectory{Revision: 12, AgentBridges: map[string]GenerationProfile{
				"codex": {Mode: "agent_bridge", BridgeKind: "codex", Model: "discovered-model"},
			}})
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		}
	})}
	updates := make(chan func(), 8)
	a.dispatch = func(fn func()) { updates <- fn }
	a.chooseGenerationSource("agent_bridge")
	a.RefreshIntegrations()
	drainReading(t, updates, func() bool { return !s.Loading })
	requiref(t, !(!s.Loaded || s.Generation.Revision != 12 || s.Connections.Revision != 4 || s.Selected == nil || s.ItemMessages == nil || s.Error == "" || !s.availableProcessingBridge("codex")), "partial refresh did not commit generation: %+v", s)
	tt := beta3GenerationTester(a)
	requiref(t, !(!tt.HasText("Codex CLI") || tt.HasText("未检测到可用于记忆提炼的本地 CLI 工具")), "available CLI missing from generation settings: %v", tt.Texts())
	connections := ui.NewTester(func(c *ui.Context) { a.agentConnectionSettings(c) }, 1200, 820)
	require(t, connections.HasText("连接状态暂时不可用"), "connection settings did not show its read error")
}

func TestBeta3GenerationLoadFailureWithConnectionsReady(t *testing.T) {
	root := t.TempDir()
	a := newTestHost(Config{GenerationFile: filepath.Join(root, "generation.json"), ProjectControl: beta3ControlConfig(t, root)}, nil)
	s := &a.integrations
	a.client.HTTP = &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /api/connections":
			writeJSON(w, ConnectionsDirectory{Revision: 5})
		case "GET /api/generation":
			w.WriteHeader(http.StatusServiceUnavailable)
			w.Write([]byte(`{"error":"generation_unavailable"}`))
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	})}
	updates := make(chan func(), 8)
	a.dispatch = func(fn func()) { updates <- fn }
	a.RefreshIntegrations()
	drainReading(t, updates, func() bool { return !s.Loading })
	requiref(t, !(!s.Loaded || !s.ConnectionsLoaded || s.Connections.Revision != 5 || s.generationReady() || s.GenerationError == "" || s.Error != s.GenerationError), "connection success hid generation load failure: %+v", s)
	tt := ui.NewTester(func(c *ui.Context) { a.generationConfigurationFor(c, true, true) }, 1200, 820)
	requiref(t, !(!tt.HasText("记忆提炼配置尚未载入") || !tt.HasText(s.GenerationError) || !tt.HasText("读取记忆提炼配置")), "unexpected first-load generation UI: %v", tt.Texts())
}

func TestBeta3ConnectionRefreshDoesNotLoadGeneration(t *testing.T) {
	root := t.TempDir()
	a := newTestHost(Config{GenerationFile: filepath.Join(root, "generation.json"), ProjectControl: beta3ControlConfig(t, root)}, nil)
	a.client.HTTP = &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
		checkf(t, !(r.Method != http.MethodGet || r.URL.RequestURI() != "/api/connections?force=1"), "unexpected request %s %s", r.Method, r.URL)
		writeJSON(w, ConnectionsDirectory{Revision: 5})
	})}
	updates := make(chan func(), 8)
	a.dispatch = func(fn func()) { updates <- fn }
	s := &a.integrations
	a.RefreshConnections()
	drainReading(t, updates, func() bool { return !s.Loading })
	requiref(t, !(!s.ConnectionsLoaded || s.Connections.Revision != 5 || s.GenerationLoaded || s.generationReady()), "connection refresh changed generation readiness: %+v", s)
	tt := ui.NewTester(func(c *ui.Context) { a.generationConfigurationFor(c, true, true) }, 1200, 820)
	requiref(t, tt.HasText("记忆提炼配置尚未载入"), "connection refresh rendered the wrong generation state: %v", tt.Texts())
}
