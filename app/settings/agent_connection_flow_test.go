package settings

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/internal/controlplane"
)

func TestPreparedAgentConnectionUsesFreshPreviewBeforeConfirmation(t *testing.T) {
	token := filepath.Join(t.TempDir(), "manager.token")
	requireNoErr(t, os.WriteFile(token, []byte(strings.Repeat("m", 40)), 0600))
	var stage, previews, activations atomic.Int32
	stage.Store(1)
	row := func() AgentConnection {
		r := AgentConnection{ID: "pi", Kind: "pi", Detected: true, Status: "not_connected"}
		if stage.Load() == 1 {
			r.Status = "prepared"
			r.Preview = &CodexConnectionPreview{ProposedSHA: "cached-stale", DisabledPlugins: []string{"old-cognee"}}
		}
		if stage.Load() == 2 {
			r.Status = "configured_pending_new_session"
		}
		return r
	}
	transport := queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			switch r.URL.Path {
			case "/api/connections/pi/activate":
				var body map[string]any
				json.NewDecoder(r.Body).Decode(&body)
				check(t, !(body["proposed_sha256"] != "reviewed" || body["expected_revision"] != float64(7)), "confirmation lost preview identity")
				activations.Add(1)
				stage.Store(2)
			default:
				t.Error("unexpected mutation", r.URL.Path)
			}
			writeJSON(w, map[string]any{"revision": stage.Load() + 1, "connection": row()})
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == "/api/connections/pi/preview" {
			previews.Add(1)
			writeJSON(w, map[string]any{"revision": 7, "ok": true, "instance_id": "pi", "kind": "pi", "status": "prepared", "proposed_sha256": "reviewed"})
			return
		}
		if r.URL.Path == "/api/connections" {
			writeJSON(w, ConnectionsDirectory{Revision: int64(stage.Load() + 1), Connections: []AgentConnection{row()}})
			return
		}
		writeJSON(w, AccessDirectory{})
	})
	a := newTestHost(Config{GenerationFile: filepath.Join(filepath.Dir(token), "generation.json"), ProjectControl: &ProjectControlConfig{URL: coldStartTestURL, ManagementTokenFile: token}}, nil)
	a.client.HTTP = &http.Client{Transport: transport}
	updates := make(chan func(), 32)
	a.dispatch = func(fn func()) { updates <- fn }
	a.integrations = IntegrationState{Loaded: true, Connections: ConnectionsDirectory{Connections: []AgentConnection{row()}}}
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Padding(24).Gap(12).Children(func() { a.agentConnectionSettings(c) })
	}, 900, 650)
	require(t, !(tt.HasText("连接所选（1）") || tt.HasText("准备所选 Agent") || tt.HasText("启用已准备项")), "technical or premature actions visible")
	clickAndDrain(t, tt, updates, "确认连接 pi", func() bool { return !a.integrations.Busy })
	require(t, !(previews.Load() != 1 || activations.Load() != 0 || !tt.HasText("确认连接")), "opening the fresh preview activated the connection or omitted confirmation")
	fixtureImage(t, tt, "agent-connection-confirmation")
	clickAndDrain(t, tt, updates, "确认连接", func() bool { return !a.integrations.Busy })
	require(t, !(activations.Load() != 1 || a.integrations.Selected["pi"]), "activation or selection cleanup incorrect")
	const restart = "1. 如果你原本已打开 pi，请先 ⌘Q 完全退出后重新打开。"
	require(t, !(!tt.HasText("等待采集验证") || !tt.HasText("收起步骤：pi") || !tt.HasText(restart)), "capture verification steps should be open by default")
	clickProjectUI(t, tt, "收起步骤：pi")
	require(t, !(tt.HasText(restart) || !tt.HasText("查看步骤：pi")), "explicit collapse was ignored")
	clickProjectUI(t, tt, "查看步骤：pi")
	require(t, tt.HasText(restart), "capture verification steps did not reopen")
	require(t, !(tt.HasText("选择 pi")), "configured Agent remains selectable")
	fixtureImage(t, tt, "agent-connection-waiting-session")
}

func TestBetaHiddenHostsStayVisibleWhenAlreadyConfiguredOrPending(t *testing.T) {
	a := settingsFixture()
	a.page = "设置"
	a.access.SettingsSection = "Agent 连接"
	a.integrations = IntegrationState{Loaded: true, Connections: ConnectionsDirectory{Connections: []AgentConnection{
		{ID: "claude-ready", Kind: "claude_code", Detected: true, Status: "configured_pending_new_session", NewSessions: 1},
		{ID: "cursor-prepared", Kind: "cursor", Detected: true, Status: "prepared", Preview: &CodexConnectionPreview{ProposedSHA: "reviewed"}},
		{ID: "opencode-unknown", Kind: "opencode", Detected: true, Status: "agent_creation_unconfirmed"},
		{ID: "claude-idle", Kind: "claude_code", Detected: true, Status: "not_connected"},
	}}}
	tt := ui.NewTester(a.View, 1200, 820)
	assertHasText(t, tt, "Claude Code", "Cursor", "OpenCode", "确认连接 Cursor", "核对连接")
	require(t, !(tt.HasText("连接 Claude Code")), "unconnected non-beta Claude Code row should be hidden")
}

func TestFocusedOnboardingConnectionBatch(t *testing.T) {
	for _, scenario := range []struct {
		name  string
		dark  bool
		drift bool
		all   bool
	}{
		{name: "all_light", all: true},
		{name: "dark", dark: true},
		{name: "changed_preview", drift: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			testFocusedOnboardingConnectionBatch(t, scenario.dark, scenario.drift, scenario.all, "")
		})
	}
}

func TestOnboardingLegacyPluginPreviewBeforeConnection(t *testing.T) {
	for _, confirmation := range []string{"batch", "single"} {
		t.Run(confirmation, func(t *testing.T) {
			testFocusedOnboardingConnectionBatch(t, false, false, true, confirmation)
		})
	}
}

func testFocusedOnboardingConnectionBatch(t *testing.T, dark, drift, all bool, legacyConfirmation string) {
	t.Helper()
	root := t.TempDir()
	a := newTestHost(Config{GenerationFile: filepath.Join(root, "generation.json"), ProjectControl: beta3ControlConfig(t, root)}, nil)
	a.initialSetup = true
	a.environment.InitialStep, a.environment.RuntimeStarted, a.environment.HostsLoaded = 3, true, true
	a.environment.SelectedAgents = []string{"pi", "trae_ide"}
	if legacyConfirmation != "" {
		a.environment.SelectedAgents[0] = "codex"
	}
	if !all {
		a.environment.SelectedAgents = []string{"codex", "pi", "trae_ide", "opencode"}
	}
	s := &a.integrations
	s.Loaded, s.ConnectionsLoaded = true, true
	s.NextReceiptCheck = time.Now().Add(time.Hour)
	s.PinnedAgentKinds = slices.Clone(a.environment.SelectedAgents)
	directory := ConnectionsDirectory{Revision: 7}
	for _, kind := range append(slices.Clone(a.environment.SelectedAgents), "traex") {
		directory.Connections = append(directory.Connections, AgentConnection{ID: kind, Kind: kind, Detected: true, Status: "not_connected"})
	}
	s.Connections = directory
	directory.Connections = slices.Clone(directory.Connections)
	previews := map[string]controlplane.ConnectionPreview{}
	for _, kind := range a.environment.SelectedAgents {
		previews[kind] = controlplane.ConnectionPreview{
			InstanceID: kind, Kind: kind, Target: "/profiles/" + kind + "/hooks.json", Revision: 7,
			OK: true, Status: "not_connected", BaselineSHA256: "baseline-" + kind, ProposedSHA256: "reviewed-" + kind,
		}
	}
	if legacyConfirmation != "" {
		preview := previews["codex"]
		preview.DisabledPlugins = []string{"legacy-cognee-a", "legacy-cognee-b"}
		previews["codex"] = preview
	}
	s.ConnectionPreviews = maps.Clone(previews)
	var mutations []string
	a.client.HTTP = &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
		var body any
		switch r.Method + " " + r.URL.Path {
		case "GET /api/connections/codex/preview", "GET /api/connections/pi/preview", "GET /api/connections/trae_ide/preview":
			parts := strings.Split(r.URL.Path, "/")
			current := previews[parts[3]]
			current.Revision = directory.Revision
			if current.Kind == "trae_ide" && drift {
				current.Target = "/changed/trae/hooks.json"
			}
			body = current
		case "POST /api/connections/codex/prepare", "POST /api/connections/codex/activate",
			"POST /api/connections/pi/prepare", "POST /api/connections/pi/activate",
			"POST /api/connections/trae_ide/prepare", "POST /api/connections/trae_ide/activate":
			parts := strings.Split(r.URL.Path, "/")
			id, action := parts[3], parts[4]
			mutations = append(mutations, id+"/"+action)
			var payload map[string]any
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Errorf("malformed %s payload: %v", action, err)
			}
			idx := slices.IndexFunc(directory.Connections, func(row AgentConnection) bool { return row.ID == id })
			row := &directory.Connections[idx]
			pending, err := loadGenerationOperationsFromDir(a.config.GenerationFile + ".ui-operations")
			if err != nil || len(pending) != 1 || pending[0].Operation != payload["operation_id"] ||
				float64(pending[0].Revision) != payload["expected_revision"] || payload["expected_revision"] != float64(directory.Revision) {
				t.Errorf("mutation lacks the corresponding persisted receipt or fresh revision: %s %+v %v", r.URL.Path, payload, pending)
			}
			if action == "prepare" {
				row.Status = "prepared"
				row.Preview = &CodexConnectionPreview{BaselineSHA256: previews[id].BaselineSHA256, ProposedSHA: previews[id].ProposedSHA256}
			} else {
				checkf(t, !(row.Status != "prepared" || payload["proposed_sha256"] != row.Preview.ProposedSHA), "activation did not match prepared preview: %+v", payload)
				row.Status = "configured_pending_new_session"
			}
			directory.Revision++
			body = map[string]any{"revision": directory.Revision, "connection": *row}
		case "GET /api/connections":
			body = directory
		case "GET /api/projects":
			body = AccessDirectory{}
		default:
			t.Errorf("unexpected connection request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		writeJSON(w, body)
	})}
	updates := make(chan func(), 32)
	a.dispatch = func(fn func()) { updates <- fn }
	if legacyConfirmation != "" {
		a.confirmOnboardingConnection(s.Connections.Connections[0])
		require(t, !(s.Busy), "single connection accepted before its legacy-plugin changes were shown")
		a.runOnboardingConnectionBatch()
		require(t, !(s.Busy), "batch connection accepted before its legacy-plugin changes were shown")
	}
	tt := ui.NewTester(a.View, 1200, 820)
	tt.SetDark(dark)
	if legacyConfirmation != "" {
		requiref(t, !(!tt.HasText("将停用旧插件：legacy-cognee-a") || !tt.HasText("将停用旧插件：legacy-cognee-b")), "missing same-page legacy plugin changes: %v", tt.Texts())
		expected := []string{"codex/prepare", "codex/activate"}
		if legacyConfirmation == "batch" {
			clickProjectUI(t, tt, "全部接入（2）")
			expected = append(expected, "trae_ide/prepare", "trae_ide/activate")
		} else {
			clickProjectUI(t, tt, "Codex 更多操作")
			clickProjectUI(t, tt, "只接入这个")
		}
		drainReading(t, updates, func() bool { return !s.Busy && !a.access.Loading })
		requiref(t, slices.Equal(mutations, expected), "preview confirmation did not apply the expected connections: %v", mutations)
		return
	}
	tt.Advance(700 * time.Millisecond)
	requiref(t, !(!tt.HasText("将写入 /profiles/pi/hooks.json") || tt.HasText("TRAE CLI") || tt.HasText("此 Agent 需要在准备配置后再次确认接入。") == all), "selected rows, paths, or second confirmation missing: %v", tt.Texts())
	clickProjectUI(t, tt, "查看变更预览：pi")
	require(t, tt.HasText("加入 Memlane 的记忆采集与召回入口"), "preview did not open in the same screen")
	clickProjectUI(t, tt, "收起变更预览：pi")
	action := "全部接入（2）"
	if !all {
		clickProjectUI(t, tt, "Codex 更多操作")
		requiref(t, !(!tt.HasText("跳过这个") || !tt.HasText("立即重新检测")), "row menu unavailable: %v", tt.Texts())
		tt.Key(0, ui.KeyEscape)
		require(t, !(tt.HasText("跳过这个") || a.onboardingConnection.Skipped["codex"]), "Escape did not close the row menu without acting")
		clickProjectUI(t, tt, "Codex 更多操作")
		clickProjectUI(t, tt, "跳过这个")
		require(t, !(!a.onboardingConnection.Skipped["codex"] || !tt.HasText("已跳过")), "row-local skip was not applied")
		action = "接入其余（2）"
	}
	clickProjectUI(t, tt, action)
	require(t, !(!a.onboardingConnection.BatchRunning || !tt.HasText("写入中")), "batch did not expose the current host's writing stage")
	drainAndFrame(t, tt, updates, func() bool { return !s.Busy && !a.access.Loading })
	expected := []string{"pi/prepare", "pi/activate"}
	if !drift {
		expected = append(expected, "trae_ide/prepare", "trae_ide/activate")
	}
	requiref(t, slices.Equal(mutations, expected), "unexpected writes, batch must be serial and leave second confirmations alone: %v", mutations)
	requiref(t, !(!tt.HasText("待新会话") || !tt.HasText("重新启动 pi，在项目里新建会话并发一条消息。") || len(s.PendingOperations) != 0), "new session state, host-specific instructions, or journal cleanup missing: %v", tt.Texts())
	if drift {
		requiref(t, !(!strings.Contains(s.Error, "配置变更预览已更新") || !strings.Contains(strings.Join(tt.Texts(), "\n"), "/changed/trae/hooks.json")), "changed file was not surfaced for another review: %v", tt.Texts())
	} else if !tt.HasText("在 TRAE CN「设置 → Hooks → 全局」打开开关并确认安全提示。") {
		t.Fatalf("TRAE CN instructions are missing from its row: %v", tt.Texts())
	}
	if !drift {
		theme := "light"
		if dark {
			theme = "dark"
		}
		fixtureImage(t, tt, "focused-onboarding-connect-"+theme)
	}
	if all {
		clickProjectUI(t, tt, "返回首页")
		require(t, a.onboardingPage() == onboardingEnv, "confirming all selected Agents did not allow moving to processing")
		return
	}
	clickProjectUI(t, tt, "稍后接入")
	require(t, !(a.onboardingPage() != onboardingEnv || !a.onboardingConnection.Skipped["opencode"]), "deferring the remaining Agent did not return home")
}

func TestFocusedOnboardingAllConnectionAction(t *testing.T) {
	a := newTestHost(Config{}, nil)
	a.environment.RuntimeStarted = true
	a.environment.SelectedAgents = []string{"pi"}
	s := &a.integrations
	s.ConnectionsLoaded = true
	s.Connections.Connections = []AgentConnection{{Kind: "pi", ID: "pi", Status: "not_connected", Detected: true}}
	s.ConnectionPreviews = map[string]controlplane.ConnectionPreview{"pi": {
		InstanceID: "pi", Kind: "pi", OK: true, Status: "not_connected", Target: "/pi/index.ts",
		BaselineSHA256: "original", ProposedSHA256: "reviewed",
	}}
	label, disabled, run := a.onboardingConnectAction()
	requiref(t, !(label != "全部接入（1）" || disabled || run == nil), "all selected Agents are ready to confirm, got %q disabled=%v", label, disabled)
	preview := s.ConnectionPreviews["pi"]
	preview.NeedsHookRepair = true
	s.ConnectionPreviews["pi"] = preview
	if _, disabled, run = a.onboardingConnectAction(); !disabled || run != nil {
		t.Fatal("a preview requiring repair must stay out of the batch")
	}
	a.environment.SelectedAgents = nil
	label, disabled, run = a.onboardingConnectAction()
	requiref(t, !(label != "返回首页" || disabled || run == nil), "empty selection must permit proceeding, got %q disabled=%v", label, disabled)
}

func TestOnboardingCaptureNeedsActionWithNewSessions(t *testing.T) {
	a := setupLayoutFixture()
	a.environment.InitialStep, a.environment.RuntimeStarted = 3, true
	a.environment.SelectedAgents = []string{"trae_ide", "codex"}
	a.integrations.ConnectionsLoaded = true
	a.integrations.Connections.Connections = []AgentConnection{
		{ID: "trae", Kind: "trae_ide", Status: "configured_pending_new_session", NewSessions: 2, Capture: &AgentCaptureState{State: "needs_permission"}},
		{ID: "codex", Kind: "codex", Status: "configured_pending_new_session", NewSessions: 2, Capture: &AgentCaptureState{State: "waiting_message"}},
	}
	tt := ui.NewTester(a.View, 1200, 820)
	requiref(t, !(tt.HasText("已生效") || !tt.HasText("待新会话") || !tt.HasText("在 TRAE CN「设置 → Hooks → 全局」打开开关并确认安全提示。")), "capture status hid the TRAE CN action: %v", tt.Texts())
	a.showOnboardingDone("Ollama")
	tt.Frame()
	requiref(t, !(!tt.HasText("0 个已生效 · 2 个待新会话") || !tt.HasText("在 TRAE CN「设置 → Hooks → 全局」打开开关并确认安全提示。")), "completion page hid remaining steps: %v", tt.Texts())
}

func TestOnboardingRecheckClearsSkipAfterExternalConnection(t *testing.T) {
	root := t.TempDir()
	a := newTestHost(Config{ProjectControl: beta3ControlConfig(t, root)}, nil)
	a.initialSetup = true
	a.environment.InitialStep, a.environment.RuntimeStarted = 3, true
	a.environment.SelectedAgents = []string{"codex"}
	s := &a.integrations
	s.ConnectionsLoaded = true
	row := AgentConnection{ID: "codex", Kind: "codex", Status: "not_connected"}
	s.Connections.Connections = []AgentConnection{row}
	a.skipOnboardingConnection(row.Kind)
	updates := make(chan func(), 16)
	a.dispatch = func(fn func()) { updates <- fn }
	row.Status = "configured_pending_new_session"
	a.client.HTTP = &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/connections" {
			writeJSON(w, ConnectionsDirectory{Connections: []AgentConnection{row}})
			return
		}
		http.NotFound(w, r)
	})}
	a.RefreshConnections()
	drainReading(t, updates, func() bool { return !s.Loading })
	require(t, !(a.onboardingConnection.Skipped[row.Kind]), "recheck retained the stale local skip")
	a.showOnboardingDone("Ollama")
	tt := ui.NewTester(a.View, 1200, 820)
	requiref(t, tt.HasText("0 个已生效 · 1 个待新会话"), "completion page did not count newly connected agent: %v", tt.Texts())
}

func TestOnboardingSkipWorksOnNeedsRepairRowAndUnblocksContinue(t *testing.T) {
	root := t.TempDir()
	a := newTestHost(Config{ProjectControl: beta3ControlConfig(t, root)}, nil)
	a.initialSetup = true
	a.environment.InitialStep, a.environment.RuntimeStarted = 3, true
	a.environment.SelectedAgents = []string{"trae_ide"}
	s := &a.integrations
	s.ConnectionsLoaded = true
	row := AgentConnection{ID: "trae-1", Kind: "trae_ide", Status: "configured_pending_new_session", NeedsHookRepair: true}
	s.Connections.Connections = []AgentConnection{row}
	if label, _ := a.onboardingConnectionStatus(row); label != "待修复" {
		t.Fatalf("status before skip = %q, want 待修复", label)
	}
	a.skipOnboardingConnection(row.Kind)
	if label, _ := a.onboardingConnectionStatus(row); label != "已跳过" {
		t.Fatalf("status after skip = %q, want 已跳过", label)
	}
	primary, disabled, _ := a.onboardingConnectAction()
	requiref(t, !(primary != "返回首页" || disabled), "skipping needs-repair row did not unblock continue: label=%q disabled=%v", primary, disabled)
	row.NeedsHookRepair = false
	a.acceptConnectionsDirectory(ConnectionsDirectory{Connections: []AgentConnection{row}})
	require(t, !(a.onboardingConnection.Skipped[row.Kind]), "repaired row retained stale skip flag")
	if label, _ := a.onboardingConnectionStatus(row); label != "待新会话" {
		t.Fatalf("status after repair = %q, want 待新会话", label)
	}
}

func TestLocalAgentDetectionSettingsShowsRefreshAndUnavailableBinding(t *testing.T) {
	a := settingsFixture()
	a.page = "设置"
	a.access.SettingsSection = "Agent 连接"
	a.integrations = IntegrationState{Loaded: true, Selected: map[string]bool{}, Connections: ConnectionsDirectory{Connections: []AgentConnection{
		{ID: "pi", Kind: "pi", Detected: true, Status: "not_connected"},
		{ID: "traex-discovery", Kind: "traex", Detected: true, Status: "component_unavailable"},
		{ID: "opencode-discovery", Kind: "opencode", Detected: true, Status: "integration_pending"},
		{ID: "claude-discovery", Kind: "claude_code", Detected: true, Status: "not_connected"},
		{ID: "cursor-discovery", Kind: "cursor", Detected: true, Status: "not_connected"},
	}}}
	tt := ui.NewTester(a.View, 1200, 820)
	assertHasText(t, tt, "重新检测", "pi", "未连接", "连接 pi", "其他 Agent（1）")
	for _, hidden := range []string{"OpenCode", "Claude Code", "Cursor", "TRAE CLI", "暂时无法连接"} {
		requiref(t, !(tt.HasText(hidden)), "unreleased/collapsed host %q should not be visible", hidden)
	}
	require(t, !(tt.HasText("批量连接")), "obsolete bulk connection toggle should be removed")
	clickProjectUI(t, tt, "其他 Agent（1）")
	require(t, !(!tt.HasText("TRAE CLI") || !tt.HasText("暂时无法连接")), "expanded unavailable beta host missing")
	require(t, !(tt.HasText("OpenCode") || tt.HasText("Claude Code") || tt.HasText("Cursor")), "unreleased hosts should remain hidden after expanding unavailable beta hosts")
	row := a.integrations.Connections.Connections[2]
	require(t, !(connectionActionAllowed(row, "prepare") || connectionActionAllowed(row, "activate")), "unfinished adapter allowed binding")
	require(t, connectionActionAllowed(a.integrations.Connections.Connections[0], "prepare"), "installed supported Agent cannot prepare")
}

func TestAgentEnvironmentChoiceBlocksWrongTargetAndExplainsReceipt(t *testing.T) {
	a := settingsFixture()
	a.page = "设置"
	a.access.SettingsSection = "Agent 连接"
	row := AgentConnection{ID: "traex", Kind: "traex", Detected: true,
		Status: "verification_environment", EnvironmentIssue: "verification_environment",
		Profile: "/synthetic/native-setup/traex", Environments: []AgentEnvironment{
			{Profile: "/synthetic/daily traex", Source: "default", Exists: true},
			{Profile: "/synthetic/native-setup/traex", Source: "configured", Exists: true, Verification: true},
		}}
	a.integrations = IntegrationState{Loaded: true, Connections: ConnectionsDirectory{Connections: []AgentConnection{row}}}
	tt := ui.NewTester(a.View, 1200, 820)
	require(t, !(!tt.HasText("需要更换配置目录") || connectionActionAllowed(row, "prepare")), "verification environment was offered as a valid daily connection")
	clickProjectUI(t, tt, "查看配置目录：TRAE CLI")
	require(t, !(!tt.HasText("默认目录：/synthetic/daily traex") || !tt.HasText("使用目录：/synthetic/daily traex")), "real daily environment choice is not visible")
	require(t, !(tt.HasText("使用目录：/synthetic/native-setup/traex")), "verification environment can be selected")
	row.Status, row.NewSessions, row.ReceiptOverdue = "configured_pending_new_session", 0, true
	require(t, connectionStatus(row) == "等待采集验证", "expired wait was presented as a connected host")
	row.Status, row.NewSessions = "environment_receipt_unconfirmed", 1
	require(t, connectionStatus(row) != "已连接", "unverified environment receipt was treated as verified")
}

func TestSelectingAgentEnvironmentOnlySelectsTarget(t *testing.T) {
	requests := 0
	server := newTestHTTP(func(w http.ResponseWriter, r *http.Request) {
		requests++
		check(t, !(r.Method != "POST" || r.URL.Path != "/api/connections/environment"), "environment selection unexpectedly installed or activated a host")
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		check(t, !(body["profile"] != "/synthetic/daily traex" || body["kind"] != "traex" || body["expected_revision"] != float64(4)), "wrong environment selection payload")
		writeJSON(w, ConnectionsDirectory{Revision: 5, Connections: []AgentConnection{{ID: "daily", Kind: "traex", Status: "not_connected"}}})
	})

	a := settingsFixture()
	a.config.ProjectControl.URL = server.URL
	a.client.HTTP = server.client
	key := filepath.Join(t.TempDir(), "manager.token")
	requireNoErr(t, os.WriteFile(key, []byte(strings.Repeat("x", 40)), 0600))
	a.config.ProjectControl.ManagementTokenFile = key
	a.integrations = IntegrationState{Connections: ConnectionsDirectory{Revision: 4}, Selected: map[string]bool{"old": true}}
	updates := make(chan func(), 10)
	a.dispatch = func(fn func()) { updates <- fn }
	a.selectAgentEnvironment(AgentConnection{Kind: "traex"}, "/synthetic/daily traex")
	drainReading(t, updates, func() bool { return !a.integrations.Busy })
	require(t, !(requests != 1 || a.integrations.Error != "" || a.integrations.Connections.Revision != 5 || len(a.integrations.Selected) != 0), "environment choice did not settle independently from installation")
}

func TestWaitingAgentReceiptSettlesFromIdleViewTimer(t *testing.T) {
	for _, status := range []string{"configured_pending_new_session", "environment_receipt_unconfirmed"} {
		t.Run(status, func(t *testing.T) {
			var requests atomic.Int32
			server := newTestHTTP(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				checkf(t, !(r.Method != "GET" || r.URL.Path != "/api/connections"), "idle receipt check attempted %s %s", r.Method, r.URL.Path)
				json.NewEncoder(w).Encode(ConnectionsDirectory{Revision: 9, Connections: []AgentConnection{{
					ID: "daily", Kind: "traex", Detected: true, Status: "configured_pending_new_session",
					NewSessions: 1, EnvironmentVerified: true,
				}}})
			})

			a := settingsFixture()
			a.page, a.access.SettingsSection = "设置", "Agent 连接"
			a.access.Next = time.Now().Add(time.Hour)
			a.config.ProjectControl.URL = server.URL
			a.client.HTTP = server.client
			key := filepath.Join(t.TempDir(), "manager.token")
			requireNoErr(t, os.WriteFile(key, []byte(strings.Repeat("x", 40)), 0600))
			a.config.ProjectControl.ManagementTokenFile = key
			a.integrations = IntegrationState{Loaded: true, NextReceiptCheck: time.Now().Add(time.Hour),
				Selected: map[string]bool{"other": true}, Connections: ConnectionsDirectory{Connections: []AgentConnection{{
					ID: "daily", Kind: "traex", Detected: true, Status: status,
				}}}}
			updates := make(chan func(), 10)
			a.dispatch = func(fn func()) { updates <- fn }
			tt := ui.NewTester(a.View, 1200, 820)
			require(t, requests.Load() == 0, "receipt polling ignored its deadline")
			// Expire the HTTP-check deadline, then advance only scheduled UI
			// frames. No input, manual redraw or direct refresh call may wake it.
			a.integrations.NextReceiptCheck = time.Time{}
			tt.Advance(2 * time.Second)
			drainAndFrame(t, tt, updates, func() bool { return a.integrations.Connections.Revision == 9 }) // the HTTP completion's native win.Update redraw
			require(t, !(requests.Load() != 1 || !a.integrations.Selected["other"] || !tt.HasText("等待采集验证")), "idle page did not settle the receipt while preserving selection")
			a.integrations.NextReceiptCheck = time.Time{}
			tt.Advance(time.Minute)
			drainReading(t, updates, func() bool { return !a.integrations.ReceiptCheckLoading })
			require(t, requests.Load() == 2, "bound connection stopped checking actual saved-message evidence")
		})
	}
}

func TestAgentReceiptRecoveryClearsOnlyItsOwnError(t *testing.T) {
	var fail atomic.Bool
	fail.Store(true)
	server := newTestHTTP(func(w http.ResponseWriter, r *http.Request) {
		if fail.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		json.NewEncoder(w).Encode(ConnectionsDirectory{Revision: 9, Connections: []AgentConnection{{
			ID: "daily", Kind: "traex", Status: "configured_pending_new_session", NewSessions: 1, EnvironmentVerified: true,
		}}})
	})

	a := settingsFixture()
	a.config.ProjectControl.URL = server.URL
	a.client.HTTP = server.client
	key := filepath.Join(t.TempDir(), "manager.token")
	requireNoErr(t, os.WriteFile(key, []byte(strings.Repeat("x", 40)), 0600))
	a.config.ProjectControl.ManagementTokenFile = key
	waiting := ConnectionsDirectory{Connections: []AgentConnection{{ID: "daily", Status: "environment_receipt_unconfirmed"}}}
	a.integrations = IntegrationState{Loaded: true, Connections: waiting}
	updates := make(chan func(), 10)
	a.dispatch = func(fn func()) { updates <- fn }
	now := time.Now()
	a.refreshAgentReceiptsIfDue(now)
	drainReading(t, updates, func() bool { return !a.integrations.ReceiptCheckLoading })
	require(t, !(a.integrations.Error != "接入状态暂时无法核对，保留上次结果。" || a.integrations.Connections.Revision == 9), "failed polling did not retain the last result with its error")
	fail.Store(false)
	a.refreshAgentReceiptsIfDue(now.Add(10 * time.Second))
	drainReading(t, updates, func() bool { return !a.integrations.ReceiptCheckLoading })
	require(t, !(a.integrations.Error != "" || connectionStatus(a.integrations.Connections.Connections[0]) != "等待采集验证"), "successful receipt recovery retained a stale polling error")
	a.integrations.Connections = waiting
	a.integrations.Error = "另一个操作结果未确认"
	a.refreshAgentReceiptsIfDue(now.Add(20 * time.Second))
	drainReading(t, updates, func() bool { return !a.integrations.ReceiptCheckLoading })
	require(t, a.integrations.Error == "另一个操作结果未确认", "polling recovery erased another operation's error")
}

func TestAgentReceiptPollingPausesWhileHiddenOrInactive(t *testing.T) {
	a := newTestHost(Config{ProjectControl: beta3ControlConfig(t, t.TempDir())}, nil)
	a.integrations.Loaded = true
	a.integrations.Connections = ConnectionsDirectory{Connections: []AgentConnection{
		{ID: "codex", Kind: "codex", Status: "configured_pending_new_session"},
	}}
	var requests atomic.Int32
	a.client.HTTP = &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		checkf(t, !(r.Method != http.MethodGet || r.URL.RequestURI() != "/api/connections"), "unexpected receipt request %s %s", r.Method, r.URL)
		writeJSON(w, ConnectionsDirectory{})
	})}
	updates := make(chan func(), 8)
	a.dispatch = func(fn func()) { updates <- fn }
	now := time.Now()

	for _, visibility := range []struct{ hidden, inactive bool }{{true, false}, {false, true}} {
		a.windowHidden, a.windowInactive = visibility.hidden, visibility.inactive
		a.refreshAgentReceiptsIfDue(now)
		requiref(t, !(a.integrations.ReceiptCheckLoading || !a.integrations.NextReceiptCheck.IsZero() || requests.Load() != 0), "background window scheduled receipt polling: %+v", visibility)
	}

	a.windowHidden, a.windowInactive = false, false
	a.refreshAgentReceiptsIfDue(now)
	drainReading(t, updates, func() bool { return !a.integrations.ReceiptCheckLoading })
	require(t, requests.Load() == 1, "active window did not resume receipt polling")
}

var (
	defaultLoadAgentVersionsFn func(context.Context, Config, []AgentConnection)
	settingsWarmScript         string
	settingsWarmScriptRaw      []byte
)

func TestMain(m *testing.M) {
	defaultLoadAgentVersionsFn = loadAgentVersionsFn
	loadAgentVersionsFn = func(context.Context, Config, []AgentConnection) {}

	var warmDir string
	if dir, err := os.MkdirTemp("", "memlane-settings-warm-"); err == nil {
		warmDir = dir
		p := filepath.Join(dir, "warm-dispatcher.sh")
		body := []byte("#!/bin/sh\nif [ -f \"$0.body.sh\" ]; then\n  . \"$0.body.sh\"\nfi\n")
		if os.WriteFile(p, body, 0500) == nil {
			_ = exec.Command(p).Run()
			settingsWarmScript = p
			settingsWarmScriptRaw = body
		}
	}
	code := m.Run()
	if warmDir != "" {
		_ = os.RemoveAll(warmDir)
	}
	os.Exit(code)
}

func writeWarmDesktopScript(t *testing.T, target, body string) []byte {
	t.Helper()
	if settingsWarmScript != "" {
		if err := os.WriteFile(target+".body.sh", []byte(body+"\n"), 0600); err == nil {
			if err := os.Link(settingsWarmScript, target); err == nil {
				return settingsWarmScriptRaw
			}
			_ = os.Remove(target + ".body.sh")
		}
	}
	raw := []byte("#!/bin/sh\n" + body + "\n")
	requireNoErr(t, os.WriteFile(target, raw, 0700))
	return raw
}

func TestAgentVersionsUseConfiguredHostAndDoNotRunUndetectedHost(t *testing.T) {
	t.Parallel()
	require(t, reflect.ValueOf(defaultLoadAgentVersionsFn).Pointer() == reflect.ValueOf(loadAgentVersions).Pointer(), "production default loadAgentVersionsFn must be loadAgentVersions")
	path := filepath.Join(t.TempDir(), "selected host")
	writeWarmDesktopScript(t, path, `[ "$1" = --version ] || exit 7`+"\n"+`printf 'pi 0.84.1\n'`)
	var config Config
	b, _ := json.Marshal(map[string]any{"agent_hosts": map[string]any{"pi": map[string]string{"executable": path}}})
	requireNoErr(t, json.Unmarshal(b, &config))
	rows := []AgentConnection{{Kind: "pi", Detected: true}, {Kind: "pi", Detected: false}}
	loadAgentVersions(context.Background(), config, rows)
	requiref(t, !(rows[0].HostVersion != "0.84.1" || rows[1].HostVersion != ""), "wrong host versions: %+v", rows)
}

func TestAgentVersionSurvivesCaptureStatusRefresh(t *testing.T) {
	// ui.NewTester shares MyGo's global scene.Atlas; keep UI raster tests sequential.
	a := newTestHost(Config{}, nil)
	a.integrations.HostVersions = map[string]string{"pi": "0.84.1"}
	row := AgentConnection{ID: "pi", Kind: "pi", Detected: true, Status: "configured_pending_new_session"}
	tt := ui.NewTester(func(c *ui.Context) { a.agentConnectionRow(c, row) }, 1000, 120)
	require(t, tt.HasText("0.84.1"), "capture refresh erased detected host version")
}

func TestAntigravityVersionDetectionUsesAgyBinary(t *testing.T) {
	dir := t.TempDir()
	agy := filepath.Join(dir, "agy")
	writeWarmDesktopScript(t, agy, `[ "$1" = --version ] || exit 7`+"\n"+`printf '1.5.13\n'`)
	t.Setenv("PATH", dir)
	rows := []AgentConnection{{Kind: "antigravity", Detected: true}}
	loadAgentVersions(context.Background(), Config{}, rows)
	requiref(t, rows[0].HostVersion == "1.5.13", "expected agy version 1.5.13, got %q", rows[0].HostVersion)
}

func TestTraexVersionResolvesExecutableAliases(t *testing.T) {
	for _, name := range []string{"traecli", "traex", "trae-cli"} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			bunBin := filepath.Join(home, ".bun", "bin")
			requireNoErr(t, os.MkdirAll(bunBin, 0700))
			pathBin := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("PATH", pathBin)
			bin := pathBin
			if name == "trae-cli" {
				bin = bunBin
			}
			binary := filepath.Join(bin, name)
			writeWarmDesktopScript(t, binary, `[ "$1" = --version ] || exit 7`+"\n"+`printf 'traecli 0.216.0\n'`)
			rows := []AgentConnection{{Kind: "traex", Detected: true}}
			loadAgentVersions(context.Background(), Config{}, rows)
			requiref(t, rows[0].HostVersion == "0.216.0", "expected %s version 0.216.0, got %q", name, rows[0].HostVersion)
		})
	}
}

func TestTraexVersionPrefersPATHAcrossAliases(t *testing.T) {
	home := t.TempDir()
	localBin := filepath.Join(home, ".local", "bin")
	requireNoErr(t, os.MkdirAll(localBin, 0700))
	pathBin := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", pathBin)
	for path, version := range map[string]string{
		filepath.Join(localBin, "traecli"): "0.100.0",
		filepath.Join(pathBin, "traex"):    "0.216.0",
	} {
		writeWarmDesktopScript(t, path, "[ \"$1\" = --version ] || exit 7\nprintf 'traecli "+version+"\\n'")
	}
	rows := []AgentConnection{{Kind: "traex", Detected: true}}
	loadAgentVersions(context.Background(), Config{}, rows)
	if got := rows[0].HostVersion; got != "0.216.0" {
		t.Fatalf("expected PATH alias version 0.216.0, got %q", got)
	}
}

func TestTraeVersionReadsBundleWithoutLaunchingExecutable(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	contents := filepath.Join(root, "Trae CN.app", "Contents")
	binary := filepath.Join(contents, "MacOS", "Trae CN")
	requireNoErr(t, os.MkdirAll(filepath.Dir(binary), 0700))
	requireNoErr(t, os.WriteFile(binary, []byte("#!/bin/sh\ntouch \"$0.was-launched\"\nprintf '9.9.9'\n"), 0700))
	if err := os.WriteFile(filepath.Join(contents, "Info.plist"), []byte(`<?xml version="1.0"?>
<plist version="1.0"><dict><key>CFBundleShortVersionString</key><string>2.1.23</string></dict></plist>`), 0600); err != nil {
		t.Fatal(err)
	}
	var config Config
	b, _ := json.Marshal(map[string]any{"agent_hosts": map[string]any{"trae_ide": map[string]string{"executable": binary}}})
	requireNoErr(t, json.Unmarshal(b, &config))
	rows := []AgentConnection{{Kind: "trae_ide", Detected: true}}
	loadAgentVersions(context.Background(), config, rows)
	requiref(t, rows[0].HostVersion == "2.1.23", "unexpected bundle version %q", rows[0].HostVersion)
	if _, err := os.Stat(binary + ".was-launched"); !os.IsNotExist(err) {
		t.Fatalf("TRAE executable was launched: %v", err)
	}
}

func TestLoadAgentVersionsPreservesServerHostVersion(t *testing.T) {
	dir := t.TempDir()
	agy := filepath.Join(dir, "agy")
	writeWarmDesktopScript(t, agy, `[ "$1" = --version ] || exit 7`+"\n"+`printf '1.5.18\n'`)
	t.Setenv("PATH", dir)
	rows := []AgentConnection{{Kind: "antigravity", Detected: true, HostVersion: "1.150.1.1579"}}
	loadAgentVersions(context.Background(), Config{}, rows)
	requiref(t, rows[0].HostVersion == "1.150.1.1579", "expected server HostVersion 1.150.1.1579 to be preserved, got %q", rows[0].HostVersion)
}

func TestOpenCodeKnownRejectedOperationClearsPendingWithoutMutation(t *testing.T) {
	root := t.TempDir()
	var mutations atomic.Int32
	transport := queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			mutations.Add(1)
			http.Error(w, "unexpected mutation", 500)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/connections/operations/ui-opencode-rejected":
			json.NewEncoder(w).Encode(map[string]any{
				"recorded": true, "status": "complete", "outcome": "rejected", "error_code": "host_configuration_changed",
				"operation_id": "ui-opencode-rejected", "instance_id": "opencode-test", "action": "activate",
				"result": map[string]any{"connection": AgentConnection{ID: "opencode-test", Kind: "opencode", Status: "prepared"}},
			})
		case "/api/connections":
			writeJSON(w, ConnectionsDirectory{})
		case "/api/generation":
			writeJSON(w, GenerationDirectory{})
		default:
			http.Error(w, "unexpected request", 500)
		}
	})
	a := newTestHost(Config{GenerationFile: filepath.Join(root, "generation.json"), ProjectControl: beta3ControlConfig(t, root)}, nil)
	a.client.HTTP = &http.Client{Transport: transport}
	updates := make(chan func(), 10)
	a.dispatch = func(fn func()) { updates <- fn }
	op := generationUIOperation{Operation: "ui-opencode-rejected", Kind: "connection_activate", Profile: "opencode-test"}
	requireNoErr(t, a.recordGenerationOperation(op))
	a.reviewConnectionOperation(op)
	generationUpdate(t, updates)
	require(t, strings.Contains(a.integrations.Message, "确认拒绝"), a.integrations.Message)
	pending, err := a.loadGenerationOperations()
	require(t, !(err != nil || len(pending) != 0), "known rejection remained unknown", pending, err)
	generationUpdate(t, updates)
	require(t, mutations.Load() == 0, "review resubmitted installation")
	if !connectionActionAllowed(AgentConnection{Kind: "opencode", Detected: true, Status: "prepared"}, "prepare") {
		t.Fatal("configuration conflict cannot be prepared again")
	}
	if connectionActionAllowed(AgentConnection{Kind: "opencode", Detected: true, Status: "integration_pending"}, "prepare") {
		t.Fatal("missing component became bindable")
	}
}

func TestConnectionExpandedDirectoryStaysInsideFirstUseWorkspace(t *testing.T) {
	for _, width := range []int{1200, 1440} {
		t.Run(fmt.Sprint(width), func(t *testing.T) {
			a := setupLayoutFixture()
			a.environment.RuntimeStarted = true
			a.environment.InitialStep = 3
			a.environment.SelectedAgents = []string{"traex"}
			a.integrations = IntegrationState{Loaded: true, ConnectionBulk: true,
				EnvironmentOpen: map[string]bool{"traex": true},
				Connections: ConnectionsDirectory{Connections: []AgentConnection{
					{ID: "pi", Kind: "pi", Detected: true, Status: "configured_pending_new_session", HostVersion: "0.84.1"},
					{ID: "traex", Kind: "traex", Detected: true, Status: "configured_pending_new_session", HostVersion: "0.215.0", Profile: "/Users/example/" + strings.Repeat("a-long-profile-directory/", 8)},
				}}}
			tt := ui.NewTester(a.View, width, 820)
			require(t, !(tt.HasText("确认连接（0）") || tt.HasText("已选 0 个") || tt.HasText("pi")), "completed selection left an empty bulk action bar")
			detail, ok := tt.Find("Agent目录详情：TRAE CLI")
			require(t, !(!ok || detail.W <= 0 || detail.X+detail.W > float32(width+onboardingWidth)/2+2), "directory detail escaped list inset", detail)
			fixtureImage(t, tt, fmt.Sprintf("first-use-expanded-agents-%d", width))
		})
	}
}

func TestConnectionCardsUseColumnsAndKeepBatchSelection(t *testing.T) {
	for _, width := range []int{1200, 1440} {
		t.Run(fmt.Sprint(width), func(t *testing.T) {
			a := settingsFixture()
			a.page = "设置"
			a.access.SettingsSection = "Agent 连接"
			a.integrations = IntegrationState{Loaded: true, Selected: map[string]bool{}, Connections: ConnectionsDirectory{Connections: []AgentConnection{
				{ID: "codex", Kind: "codex", Detected: true, Status: "configured_pending_new_session", NewSessions: 1},
				{ID: "pi", Kind: "pi", Detected: true, Status: "not_connected"},
				{ID: "traex", Kind: "traex", Detected: true, Status: "configured_pending_new_session", NewSessions: 1},
				{ID: "trae_ide", Kind: "trae_ide", Detected: true, Status: "configured_pending_new_session", NewSessions: 1},
				{ID: "antigravity", Kind: "antigravity", Detected: true, Status: "not_connected"},
				{ID: "claude", Kind: "claude_code", Detected: true, Status: "not_connected"},
			}}}
			tt := ui.NewTester(a.View, width, 820)
			codex, cOK := tt.Find("Codex")
			pi, pOK := tt.Find("pi")
			traex, tOK := tt.Find("TRAE CLI")
			agy, aOK := tt.Find("Gemini App")
			require(t, !(!cOK || !pOK || !tOK || !aOK || codex.X != pi.X || pi.X != traex.X || !(codex.Y < pi.Y && pi.Y < traex.Y && traex.Y < agy.Y)), "Agent connections are not aligned compact rows", codex, pi, traex, agy)
			require(t, !(!tt.HasText("TRAE CN") || tt.HasText("TRAE IDE")), "settings must use the current display name for the TRAE desktop host")
			require(t, !(tt.HasText("Claude Code")), "unreleased Claude Code row should be hidden in beta UI")
			require(t, !(tt.HasText("批量连接") || tt.HasText("选择 pi") || tt.HasText("连接所选")), "bulk connection controls should not appear")
			require(t, !(!tt.HasText("连接 pi") || !tt.HasText("连接 Gemini App")), "direct per-row connect actions missing")
		})
	}
}
