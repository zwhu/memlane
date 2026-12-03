package settings

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/internal/controlplane"
)

func TestTraeHooksRepairPreviewAndConfirmedWrite(t *testing.T) {
	t.Run("explicit_zero_revision", func(t *testing.T) { testTraeHooksRepairPreviewAndConfirmedWrite(t, new(int64), 0) })
	t.Run("omitted_revision", func(t *testing.T) { testTraeHooksRepairPreviewAndConfirmedWrite(t, nil, 9) })
}

func testTraeHooksRepairPreviewAndConfirmedWrite(t *testing.T, revision *int64, expectedRevision int64) {
	t.Helper()
	id := "trae"
	cfg := Config{GenerationFile: filepath.Join(t.TempDir(), "generation.json"), ProjectControl: &ProjectControlConfig{
		URL: coldStartTestURL, ManagementTokenFile: p1TestTokenFile(t),
	}}
	var previews, writes atomic.Int32
	row := AgentConnection{ID: id, Kind: "trae_ide", Detected: true, Status: "configured_pending_new_session",
		NeedsHookRepair: true, ErrorCode: "trae_ide_unsupported_hook_events", Capture: &AgentCaptureState{State: "waiting_session"}}
	transport := queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/connections/trae/repair-trae-hooks":
			var body struct {
				DryRun    bool   `json:"dry_run"`
				Operation string `json:"operation_id"`
				Revision  *int64 `json:"expected_revision"`
				SHA       string `json:"reviewed_sha"`
			}
			json.NewDecoder(r.Body).Decode(&body)
			ops, err := loadGenerationOperationsFromDir(cfg.GenerationFile + ".ui-operations")
			if r.Method != http.MethodPost || err != nil {
				t.Errorf("invalid repair request: %s %v", r.Method, err)
			}
			if body.DryRun {
				var previewRevision *int64
				if previews.Add(1) == 2 {
					previewRevision = revision
				}
				if body.Operation != "" || body.SHA != "" || len(ops) != 0 {
					t.Error("repair preview recorded a mutation")
				}
				json.NewEncoder(w).Encode(struct {
					controlplane.TraeHooksRepairResult
					Revision *int64 `json:"revision,omitempty"`
				}{
					TraeHooksRepairResult: controlplane.TraeHooksRepairResult{
						Repairable: true, ReviewedSHA: "reviewed-hooks", Summary: "将 TRAE CN 连接迁移到四个受支持事件",
						RemovedEvents:             []string{"PostToolUseFailure", "SessionEnd"},
						RetainedEvents:            []string{"SessionStart", "UserPromptSubmit", "PostToolUse", "Stop"},
						PreservedThirdPartyGroups: 2, BackupPlan: "hooks.json.memlane-repair-backup",
					},
					Revision: previewRevision,
				})
				return
			}
			writes.Add(1)
			if body.Revision == nil || *body.Revision != expectedRevision || body.SHA != "reviewed-hooks" || len(ops) != 1 ||
				ops[0].Operation != body.Operation || ops[0].Revision != expectedRevision || ops[0].Kind != "connection_repair_trae_hooks" {
				t.Errorf("repair sent before durable reviewed operation: %+v, %v", body, ops)
			}
			json.NewEncoder(w).Encode(controlplane.TraeHooksRepairResult{Repaired: true, OperationID: body.Operation})
		case "/v1/connections":
			repaired := row
			repaired.NeedsHookRepair, repaired.ErrorCode = false, ""
			json.NewEncoder(w).Encode(ConnectionsDirectory{Revision: 8, Connections: []AgentConnection{repaired}})
		case "/v1/projects":
			json.NewEncoder(w).Encode(AccessDirectory{})
		default:
			t.Errorf("unexpected repair request %s %s", r.Method, r.URL.Path)
		}
	})
	a := newTestHost(cfg, nil)
	a.client.HTTP = &http.Client{Transport: transport}
	a.integrations.Connections = ConnectionsDirectory{Revision: 9, Connections: []AgentConnection{row}}
	updates := make(chan func(), 8)
	a.dispatch = func(fn func()) { updates <- fn }
	tt := ui.NewTester(func(c *ui.Context) {
		a.agentConnectionRow(c, a.integrations.Connections.Connections[0])
	}, 1000, 550)
	if !tt.HasText("Hooks 需修复") || !tt.HasText("2. 在 TRAE 设置 → Hooks → 全局 中开启开关并确认安全提示。") ||
		!tt.HasText(formatControlConflictMessage(row.ErrorCode, "")) {
		t.Fatal("capture row hid repair or verification instructions")
	}
	clickProjectUI(t, tt, "复制排障指令交给 Agent")
	if prompt := tt.Clipboard(); prompt != agentTakeoverConnectionTroubleshootPrompt("trae_ide") || !strings.Contains(prompt, "--agent trae_ide --json") ||
		strings.Contains(prompt, "xattr") || strings.Contains(prompt, "知识") {
		t.Fatal("repair escape action copied an invalid prompt")
	}
	openPreview := func() {
		t.Helper()
		clickProjectUI(t, tt, "一键修复 TRAE Hooks")
		drainReading(t, updates, func() bool { return !a.integrations.Busy })
		tt.Frame()
		if writes.Load() != 0 {
			t.Fatal("repair preview applied changes without confirmation")
		}
	}
	openPreview()
	if got := a.integrations.TraeRepairPreview[id].Revision; got != 9 {
		t.Fatalf("missing preview revision did not fall back to the directory: %d", got)
	}
	for _, text := range []string{
		"将 TRAE CN 连接迁移到四个受支持事件",
		"移除事件 PostToolUseFailure、SessionEnd",
		"保留事件 SessionStart、UserPromptSubmit、PostToolUse、Stop",
		"保留 2 组第三方 Hooks",
		"备份原配置为 hooks.json.memlane-repair-backup",
		"确认修复", "取消",
	} {
		if !tt.HasText(text) {
			t.Fatalf("repair preview missing %q", text)
		}
	}
	clickProjectUI(t, tt, "取消")
	if tt.HasText("确认修复") || writes.Load() != 0 {
		t.Fatal("cancel did not dismiss preview without writing")
	}
	openPreview()
	if a.integrations.TraeRepairHasRevision[id] != (revision != nil) ||
		a.integrations.TraeRepairPreview[id].Revision != expectedRevision {
		t.Fatal("repair preview lost the revision or its presence")
	}
	clickProjectUI(t, tt, "确认修复")
	drainReading(t, updates, func() bool { return !a.integrations.Busy && !a.access.Loading })
	tt.Frame()
	ops, err := a.loadGenerationOperations()
	if _, present := a.integrations.TraeRepairHasRevision[id]; present {
		t.Fatal("repair revision presence survived apply")
	}
	if err != nil || len(ops) != 0 || previews.Load() != 2 || writes.Load() != 1 || tt.HasText("一键修复 TRAE Hooks") {
		t.Fatalf("unexpected confirmed repair result: ops=%v err=%v previews=%d writes=%d", ops, err, previews.Load(), writes.Load())
	}
}

func TestConnectionPreviewBindsPrepareAndActivateToReviewedDigest(t *testing.T) {
	for _, scenario := range []struct{ name, proposed, baseline, kind, status string }{
		{"matching", "reviewed", "original", "pi", "not_connected"},
		{"codex_incomplete_staging", "reviewed", "original", "codex", "staging_not_complete"},
		{"proposed_drift", "changed", "original", "pi", "not_connected"},
		{"baseline_drift", "reviewed", "changed", "pi", "not_connected"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			matches := scenario.proposed == "reviewed" && scenario.baseline == "original"
			cfg := Config{GenerationFile: filepath.Join(t.TempDir(), "generation.json"), ProjectControl: &ProjectControlConfig{
				URL: coldStartTestURL, ManagementTokenFile: p1TestTokenFile(t),
			}}
			var prepared, activated atomic.Bool
			var previewReads atomic.Int32
			row := AgentConnection{ID: scenario.kind, Kind: scenario.kind, Detected: true, Status: scenario.status}
			preview := controlplane.ConnectionPreview{OK: true, InstanceID: row.ID, Kind: row.Kind, Status: row.Status, ProposedSHA256: "reviewed", BaselineSHA256: "original", Revision: 7}
			if !connectionActionAllowed(row, "prepare") || !previewEligibleForConfirm(preview) {
				t.Fatalf("cannot resume preparation and confirmation for %s", row.Status)
			}
			if row.Status == "staging_not_complete" && connectionStatus(row) != "上次准备未完成" {
				t.Fatal("incomplete staging did not have a specific status label")
			}
			path := "/v1/connections/" + row.ID
			transport := queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case path + "/preview":
					if r.Method != http.MethodGet {
						t.Error("connection preview was not read-only")
					}
					response := preview
					if previewReads.Add(1) == 2 && !matches {
						response.Status, response.Revision = "prepared", 8
						response.ProposedSHA256, response.BaselineSHA256 = scenario.proposed, scenario.baseline
					}
					json.NewEncoder(w).Encode(response)
				case path + "/prepare", path + "/activate":
					var body map[string]any
					json.NewDecoder(r.Body).Decode(&body)
					ops, err := loadGenerationOperationsFromDir(cfg.GenerationFile + ".ui-operations")
					if r.Method != http.MethodPost || err != nil || len(ops) != 1 || ops[0].Operation != body["operation_id"] {
						t.Error("action preceded durable operation", ops, err)
					}
					result := row
					revision := int64(8)
					if strings.HasSuffix(r.URL.Path, "/prepare") {
						if body["expected_revision"] != float64(7) {
							t.Error("prepare ignored the preview revision")
						}
						prepared.Store(true)
						result.Status = "prepared"
						result.Preview = &CodexConnectionPreview{ProposedSHA: scenario.proposed, BaselineSHA256: scenario.baseline}
					} else {
						if body["expected_revision"] != float64(8) || body["proposed_sha256"] != "reviewed" || !prepared.Load() {
							t.Error("activate did not use the verified proposal")
						}
						activated.Store(true)
						revision++
						result.Status = "configured_pending_new_session"
					}
					json.NewEncoder(w).Encode(map[string]any{"revision": revision, "connection": result})
				case "/v1/connections":
					json.NewEncoder(w).Encode(ConnectionsDirectory{})
				case "/v1/projects":
					json.NewEncoder(w).Encode(AccessDirectory{})
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				}
			})
			a := newTestHost(cfg, nil)
			a.client.HTTP = &http.Client{Transport: transport}
			updates := make(chan func(), 8)
			a.dispatch = func(fn func()) { updates <- fn }
			a.integrations.NextReceiptCheck = time.Now().Add(time.Hour)
			a.confirmPrepareAndActivateConnection(row.ID, "reviewed")
			if a.integrations.Busy {
				t.Fatal("connection started without a reviewed preview")
			}
			a.integrations.PinnedAgentKinds = []string{row.Kind}
			tt := ui.NewTester(func(c *ui.Context) { a.agentConnectionRow(c, row) }, 1200, 820)
			clickProjectUI(t, tt, "连接 "+connectionName(row.Kind))
			drainReading(t, updates, func() bool { return !a.integrations.Busy })
			tt.Frame()
			if prepared.Load() || activated.Load() || !tt.HasText("一键确认接入") {
				t.Fatal("read-only preview changed host configuration or omitted confirmation")
			}
			clickProjectUI(t, tt, "一键确认接入")
			drainReading(t, updates, func() bool { return !a.integrations.Busy && !a.access.Loading })
			if !prepared.Load() || activated.Load() != matches {
				t.Fatalf("unexpected action sequence prepare=%v activate=%v", prepared.Load(), activated.Load())
			}
			if matches && (a.integrations.Error != "" || len(a.integrations.PendingOperations) != 0) {
				t.Fatalf("successful activation left an error or pending operation: %q, %v", a.integrations.Error, a.integrations.PendingOperations)
			}
			if !matches {
				refreshed := a.integrations.ConnectionPreviews[row.ID]
				if previewReads.Load() != 2 || refreshed.Revision != 8 || refreshed.BaselineSHA256 != scenario.baseline ||
					refreshed.ProposedSHA256 != scenario.proposed ||
					!strings.Contains(a.integrations.Error, "准备后的接入配置或宿主文件已变化，请重新确认连接") {
					t.Fatalf("changed preparation did not display the refreshed preview and drift error: %+v, %q", refreshed, a.integrations.Error)
				}
			}
		})
	}
}

func TestTraeSetupCaptureChecklistCollapsesWhenHealthy(t *testing.T) {
	for _, theme := range []struct {
		name string
		dark bool
	}{{"light", false}, {"dark", true}} {
		t.Run(theme.name, func(t *testing.T) {
			defer applyAppearance(false)
			a := newTestHost(Config{}, nil)
			row := AgentConnection{ID: "trae", Kind: "trae_ide", Detected: true, Status: "configured_pending_new_session",
				Capture: &AgentCaptureState{State: "awaiting_generation_activation"}}
			tt := ui.NewTester(func(c *ui.Context) {
				applyAppearance(c.Theme().Dark)
				a.agentConnectionRow(c, row)
			}, 1000, 400)
			tt.SetDark(theme.dark)
			const hooks = "2. 在 TRAE 设置 → Hooks → 全局 中开启开关并确认安全提示。"
			if !tt.HasText(hooks) || !tt.HasText("等待启用提炼后验证保存") || tt.HasText("采集状态读取失败") {
				t.Fatal("setup capture did not show calm status and verification steps")
			}
			row.Capture.State = "healthy"
			tt.Frame()
			if !tt.HasText("自动采集正常") || tt.HasText(hooks) || tt.HasText("收起步骤：TRAE CN") {
				t.Fatal("verified capture did not collapse the checklist")
			}
		})
	}
}

func TestAgentTakeoverPromptsUseMemoryAndAskBeforeChanges(t *testing.T) {
	for _, test := range []struct {
		prompt   string
		required []string
	}{
		{agentTakeoverBeta2RescuePrompt(), []string{"保留原记忆库", "不读凭据", "--dry-run --json 给我确认"}},
		{agentTakeoverConnectionTroubleshootPrompt("pi"), []string{"不手工编辑宿主配置文件或读取凭据", "先预览、经我确认再 --apply", "--agent pi --json"}},
		{agentTakeoverInstallCLIPrompt("TRAE CN"), []string{"记忆", "请勿读取或输出密钥", "等我确认后再执行"}},
	} {
		if strings.Contains(test.prompt, "知识") || strings.Contains(test.prompt, "xattr") {
			t.Fatalf("unexpected takeover prompt %q", test.prompt)
		}
		for _, required := range test.required {
			if !strings.Contains(test.prompt, required) {
				t.Errorf("takeover prompt must contain %q", required)
			}
		}
	}
}

func TestTraeHooksRepairWaitsForUnknownConnectionReview(t *testing.T) {
	a := newTestHost(Config{}, nil)
	row := AgentConnection{ID: "trae", Kind: "trae_ide", Detected: true, NeedsHookRepair: true}
	tt := ui.NewTester(func(c *ui.Context) { a.agentConnectionRow(c, row) }, 1200, 820)
	for _, status := range []string{"activation_unknown", "preparation_unknown", "staging_unknown", "agent_creation_unconfirmed"} {
		row.Status = status
		tt.Frame()
		if !tt.HasText("核对连接") || tt.HasText("一键修复 TRAE Hooks") {
			t.Fatalf("%s did not prioritize review: %v", status, tt.Texts())
		}
	}
	for _, status := range []string{"requires_review", "configured_pending_new_session"} {
		row.Status = status
		tt.Frame()
		if !tt.HasText("一键修复 TRAE Hooks") || slices.Contains(tt.Texts(), "核对连接") ||
			tt.HasText("核对连接状态") != (status == "requires_review") {
			t.Fatalf("%s did not offer repair: %v", status, tt.Texts())
		}
	}
}

func TestOpenCodePreparationRequiresFreshSecondConfirmation(t *testing.T) {
	root := t.TempDir()
	cfg := Config{GenerationFile: filepath.Join(root, "generation.json"), ProjectControl: beta3ControlConfig(t, root)}
	a := newTestHost(cfg, nil)
	const id = "opencode"
	initial := AgentConnection{ID: id, Kind: id, Status: "not_connected", Detected: true}
	prepared := initial
	prepared.Status = "prepared"
	prepared.Preview = &CodexConnectionPreview{ProposedSHA: "loader-digest"}
	connected := initial
	connected.Status = "configured_pending_new_session"
	var prepares, activates, previews atomic.Int32
	a.client.HTTP = &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
		var result any
		switch r.Method + " " + r.URL.Path {
		case "GET /v1/connections/opencode/preview":
			p := controlplane.ConnectionPreview{OK: true, InstanceID: id, Kind: id, Status: "not_connected",
				Revision: 1, PlanDigest: "baseline-digest", BaselineSHA256: "baseline-digest"}
			if prepares.Load() != 0 {
				p.Status, p.Revision, p.ProposedSHA256 = "prepared", 2, "loader-digest"
				p.PlanDigest = p.ProposedSHA256
			}
			previews.Add(1)
			result = p
		case "POST /v1/connections/opencode/prepare":
			prepares.Add(1)
			result = map[string]any{"revision": 2, "connection": prepared}
		case "POST /v1/connections/opencode/activate":
			var payload map[string]any
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil ||
				payload["expected_revision"] != float64(2) || payload["proposed_sha256"] != "loader-digest" {
				t.Errorf("activation ignored the fresh prepared preview: %v (%v)", payload, err)
			}
			activates.Add(1)
			result = map[string]any{"revision": 3, "connection": connected}
		case "GET /v1/connections":
			row, rev := prepared, int64(2)
			if activates.Load() > 0 {
				row, rev = connected, 3
			}
			result = ConnectionsDirectory{Revision: rev, Connections: []AgentConnection{row}}
		case "GET /v1/projects":
			result = AccessDirectory{}
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		json.NewEncoder(w).Encode(result)
	})}
	updates := make(chan func(), 16)
	a.dispatch = func(fn func()) { updates <- fn }
	s := &a.integrations
	s.Connections.Connections = []AgentConnection{initial}
	tt := ui.NewTester(func(c *ui.Context) { a.agentConnectionRow(c, s.Connections.Connections[0]) }, 1200, 820)
	clickProjectUI(t, tt, "连接 OpenCode")
	drainReading(t, updates, func() bool { return !s.Busy })
	tt.Frame()
	if prepares.Load() != 0 || activates.Load() != 0 || !tt.HasText("准备连接") {
		t.Fatal("baseline-only preview did not require explicit preparation")
	}
	clickProjectUI(t, tt, "准备连接")
	drainReading(t, updates, func() bool { return !s.Busy })
	tt.Frame()
	if previews.Load() != 2 || prepares.Load() != 1 || activates.Load() != 0 || !tt.HasText("确认连接") {
		t.Fatal("preparation did not fetch a fresh preview for second confirmation")
	}
	clickProjectUI(t, tt, "确认连接")
	drainReading(t, updates, func() bool { return !s.Busy })
	if activates.Load() != 1 || prepares.Load() != 1 || s.Connections.Connections[0].Status != connected.Status {
		t.Fatal("second confirmation did not activate the prepared proposal exactly once")
	}
}

func TestConnectionConfirmRejectsNonEligiblePreviewStatuses(t *testing.T) {
	root := t.TempDir()
	a := newTestHost(Config{GenerationFile: filepath.Join(root, "generation.json"), ProjectControl: beta3ControlConfig(t, root)}, nil)
	var requests atomic.Int32
	a.client.HTTP = &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		t.Errorf("ineligible preview sent %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
	})}
	a.dispatch = func(func()) {}
	for _, status := range []string{"configured_pending_new_session", "requires_review"} {
		preview := controlplane.ConnectionPreview{OK: true, InstanceID: "pi", Kind: "pi", Status: status, ProposedSHA256: "reviewed"}
		a.integrations.ConnectionPreviews = map[string]controlplane.ConnectionPreview{"pi": preview}
		a.confirmPrepareAndActivateConnection("pi", "reviewed")
		if a.integrations.Busy || requests.Load() != 0 || a.integrations.ConnectionPreviews["pi"].Status != status {
			t.Fatalf("confirmation accepted preview in %q", status)
		}
	}
}

func TestNeedsHookRepairSemanticsSplitBetweenGenericAndTraeIDE(t *testing.T) {
	cases := []struct {
		name           string
		row            AgentConnection
		wantRepair     bool
		wantTraeRepair bool
	}{
		{
			name:           "traex_needs_hook_repair",
			row:            AgentConnection{ID: "traex", Kind: "traex", NeedsHookRepair: true},
			wantRepair:     true,
			wantTraeRepair: false,
		},
		{
			name:           "traex_ignores_trae_ide_error_code_for_ide_repair_action",
			row:            AgentConnection{ID: "traex", Kind: "traex", ErrorCode: "trae_ide_unsupported_hook_events"},
			wantRepair:     true,
			wantTraeRepair: false,
		},
		{
			name:           "trae_ide_needs_hook_repair",
			row:            AgentConnection{ID: "trae", Kind: "trae_ide", NeedsHookRepair: true},
			wantRepair:     true,
			wantTraeRepair: true,
		},
		{
			name:           "empty_kind_with_explicit_trae_ide_error_code",
			row:            AgentConnection{ID: "trae", ErrorCode: "trae_ide_hook_changed_requires_review"},
			wantRepair:     true,
			wantTraeRepair: true,
		},
		{
			name:           "empty_kind_without_trae_ide_error_code",
			row:            AgentConnection{ID: "unknown", NeedsHookRepair: true},
			wantRepair:     true,
			wantTraeRepair: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := needsHookRepair(tc.row); got != tc.wantRepair {
				t.Fatalf("needsHookRepair(%+v) = %v, want %v", tc.row, got, tc.wantRepair)
			}
			if got := needsTraeIDEHooksRepair(tc.row); got != tc.wantTraeRepair {
				t.Fatalf("needsTraeIDEHooksRepair(%+v) = %v, want %v", tc.row, got, tc.wantTraeRepair)
			}
		})
	}
}

func TestTraexNeedsHookRepairOmitsTraeIDERepairAndRestartChecklist(t *testing.T) {
	scenarios := []struct {
		name       string
		row        AgentConnection
		wantReview bool
	}{
		{
			name: "registered_legacy_hooks_only",
			row:  AgentConnection{ID: "traex-1", Kind: "traex", Detected: true, Status: "registered", NeedsHookRepair: true, Profile: "/Users/example/.trae"},
		},
		{
			name: "configured_waiting_session",
			row: AgentConnection{
				ID: "traex-1", Kind: "traex", Detected: true, Status: "configured_pending_new_session",
				NeedsHookRepair: true, Capture: &AgentCaptureState{State: "waiting_session", Permission: "observed"},
			},
		},
		{
			name: "configured_historical_healthy",
			row: AgentConnection{
				ID: "traex-1", Kind: "traex", Detected: true, Status: "configured_pending_new_session",
				NeedsHookRepair: true, NewSessions: 2,
				Capture: &AgentCaptureState{State: "healthy", Permission: "observed", LastSavedAt: 1794931200},
			},
		},
		{
			name:       "requires_review",
			row:        AgentConnection{ID: "traex-1", Kind: "traex", Detected: true, Status: "requires_review", NeedsHookRepair: true},
			wantReview: true,
		},
	}
	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			root := t.TempDir()
			a := newTestHost(Config{GenerationFile: filepath.Join(root, "generation.json"), ProjectControl: beta3ControlConfig(t, root)}, nil)
			var requests atomic.Int32
			a.client.HTTP = &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				t.Errorf("unexpected HTTP request %s %s", r.Method, r.URL.Path)
				http.NotFound(w, r)
			})}
			a.dispatch = func(fn func()) { fn() }
			a.integrations.Loaded = true
			a.integrations.Connections = ConnectionsDirectory{Revision: 5, Connections: []AgentConnection{sc.row}}
			if connectionUnavailable(sc.row) {
				t.Fatal("traex needing hook repair must not be hidden as unavailable")
			}
			if tone := agentConnectionBadgeTone(sc.row, nil, false, needsHookRepair(sc.row), connectionNeedsReview(sc.row)); tone != "warn" {
				t.Fatalf("badge tone = %q, want warn", tone)
			}
			if shouldExpandChecklist(sc.row) {
				t.Fatal("traex needing hook repair must not expand the restart checklist")
			}
			tt := ui.NewTester(func(c *ui.Context) { a.agentConnectionRow(c, sc.row) }, 1000, 500)
			if !tt.HasText("Hooks 需修复") {
				t.Fatalf("missing Hooks 需修复 badge: %v", tt.Texts())
			}
			for _, forbidden := range []string{"一键修复 TRAE Hooks", "查看 TRAE Hooks 修复预览", "⌘Q", "新建会话", "收起步骤：TRAE CLI", "查看步骤：TRAE CLI", "核对连接状态"} {
				if tt.HasText(forbidden) {
					t.Fatalf("unexpected text %q for traex hook repair: %v", forbidden, tt.Texts())
				}
			}
			if sc.wantReview != tt.HasText("核对连接") {
				t.Fatalf("核对连接 visibility = %v, want %v: %v", tt.HasText("核对连接"), sc.wantReview, tt.Texts())
			}
			joined := strings.Join(tt.Texts(), "\n")
			if !strings.Contains(joined, "connect --agent traex") || !strings.Contains(joined, "~/.trae/cli/hooks.json") {
				t.Fatalf("missing traex migration guidance: %v", tt.Texts())
			}
			clickProjectUI(t, tt, "复制排障指令交给 Agent")
			if prompt := tt.Clipboard(); prompt != agentTakeoverConnectionTroubleshootPrompt("traex") ||
				!strings.Contains(prompt, "doctor --include-logs --json") || !strings.Contains(prompt, "--agent traex --json") {
				t.Fatalf("unexpected troubleshoot prompt: %q", prompt)
			}
			a.previewTraeHooksRepair(sc.row.ID)
			if requests.Load() != 0 {
				t.Fatalf("previewTraeHooksRepair sent %d requests for traex", requests.Load())
			}
		})
	}
}

func TestCaptureVerifiedHealthyRequiresNoHookRepair(t *testing.T) {
	for _, row := range []AgentConnection{
		{Kind: "codex", Status: "configured_pending_new_session", Capture: &AgentCaptureState{State: "healthy"}},
		{Kind: "claude_code", Status: "configured_pending_new_session", NewSessions: 2},
	} {
		t.Run(row.Kind, func(t *testing.T) {
			if !captureVerifiedHealthy(row) {
				t.Fatalf("expected healthy capture before repair: %+v", row)
			}
			row.NeedsHookRepair = true
			if captureVerifiedHealthy(row) {
				t.Fatalf("historical capture evidence must not override repair: %+v", row)
			}
		})
	}
}

func TestAgentConnectionHookBindingMismatchNotice(t *testing.T) {
	row := AgentConnection{
		ID: "traex-1", Kind: "traex", Detected: true, AgentRegistered: true,
		Status: "configured_pending_new_session", NeedsHookRepair: true, NewSessions: 2,
		Capture: &AgentCaptureState{
			State: "needs_hook_repair", Permission: "observed", Reason: "hook_binding_mismatch",
			LastSavedAt: 1794931200,
		},
	}
	const notice = "当前记忆库的 Hook 动态绑定与宿主配置不一致（或绑定文件缺失），请运行修复/同步命令更新绑定；更新后切换记忆库不会再触发宿主重新信任。"
	if got := hookRepairNotice(row); got != notice {
		t.Fatalf("hookRepairNotice = %q, want %q", got, notice)
	}
	legacy := AgentConnection{Kind: "codex", NeedsHookRepair: true}
	const legacyNotice = "检测到旧版 Hook 配置（命令内嵌网关与密钥路径），建议执行一次迁移升级；升级后切换记忆库或重新构建将不再触发宿主重新信任。"
	if got := hookRepairNotice(legacy); got != legacyNotice {
		t.Fatalf("legacy hookRepairNotice = %q, want %q", got, legacyNotice)
	}
	unknown := row
	unknown.Kind = ""
	if got := hookRepairNotice(unknown); got != notice {
		t.Fatalf("hookRepairNotice with no host = %q, want %q", got, notice)
	}
	if tone := agentConnectionBadgeTone(row, nil, false, needsHookRepair(row), false); tone != "warn" {
		t.Fatalf("badge tone = %q, want warn", tone)
	}
	root := t.TempDir()
	a := newTestHost(Config{GenerationFile: filepath.Join(root, "generation.json"), ProjectControl: beta3ControlConfig(t, root)}, nil)
	a.integrations.Loaded = true
	tt := ui.NewTester(func(c *ui.Context) {
		applyAppearance(c.Theme().Dark)
		ui.Themed(c, homeTheme).Fill().FontWeight(400).Children(func() {
			ui.Column(c).Fill().Background(a.tokens().Bg).Padding(sp4).Children(func() {
				a.agentConnectionRow(c, row)
			})
		})
	}, 1200, 820)
	t.Cleanup(func() { applyAppearance(false) })
	tt.SetScale(2)
	for _, appearance := range []struct {
		name string
		dark bool
	}{{"light", false}, {"dark", true}} {
		tt.SetDark(appearance.dark)
		tt.Frame()
		fixtureImage(t, tt, "hook-binding-mismatch-"+appearance.name)
		if !tt.HasText("Hooks 需修复") || !tt.HasText(notice) || tt.HasText("自动采集正常") || tt.HasText("connect --agent traex") {
			t.Fatalf("%s appearance must show binding repair guidance: %v", appearance.name, tt.Texts())
		}
	}
	row.RepairSummary = "请使用管理员提供的修复指引。"
	if got := hookRepairNotice(row); got != row.RepairSummary {
		t.Fatalf("hookRepairNotice = %q, want repair summary %q", got, row.RepairSummary)
	}
	tt.Frame()
	if !tt.HasText(row.RepairSummary) || tt.HasText(notice) {
		t.Fatalf("repair summary must override binding guidance: %v", tt.Texts())
	}
	row.ID, row.Kind, row.RepairSummary = "trae-1", "trae_ide", ""
	if needsTraeIDEHooksRepair(row) {
		t.Fatal("TRAE CN binding mismatch should use troubleshooting guidance")
	}
	for _, appearance := range []struct {
		name string
		dark bool
	}{{"light", false}, {"dark", true}} {
		tt.SetDark(appearance.dark)
		tt.Frame()
		fixtureImage(t, tt, "trae-hook-binding-mismatch-"+appearance.name)
		if tt.HasText("一键修复 TRAE Hooks") || !tt.HasText(notice) || !tt.HasText("复制排障指令交给 Agent") {
			t.Fatalf("%s appearance must show TRAE CN binding guidance: %v", appearance.name, tt.Texts())
		}
	}
}

func TestOnboardingTraexNeedsHookRepairUsesGuidanceInsteadOfTraeIDERepairPreview(t *testing.T) {
	root := t.TempDir()
	a := newTestHost(Config{GenerationFile: filepath.Join(root, "generation.json"), ProjectControl: beta3ControlConfig(t, root)}, nil)
	a.initialSetup = true
	a.environment.InitialStep, a.environment.RuntimeStarted, a.environment.HostsLoaded = 3, true, true
	a.environment.SelectedAgents = []string{"traex"}
	s := &a.integrations
	s.Loaded, s.ConnectionsLoaded = true, true
	s.NextReceiptCheck = time.Now().Add(time.Hour)
	traexRow := AgentConnection{ID: "traex-1", Kind: "traex", Detected: true, Status: "registered", NeedsHookRepair: true}
	s.Connections = ConnectionsDirectory{Revision: 3, Connections: []AgentConnection{traexRow}}

	if label, tone := a.onboardingConnectionStatus(traexRow); label != "待修复" || tone != "warn" {
		t.Fatalf("onboarding status = (%q, %q), want (待修复, warn)", label, tone)
	}
	tt := ui.NewTester(a.View, 1200, 820)
	if !tt.HasText("待修复") {
		t.Fatalf("missing 待修复 badge: %v", tt.Texts())
	}
	for _, forbidden := range []string{"查看 TRAE Hooks 修复预览", "一键修复 TRAE Hooks", "重新启动 TRAE CLI，在项目里新建会话并发一条消息。"} {
		if tt.HasText(forbidden) {
			t.Fatalf("unexpected onboarding text %q for traex hook repair: %v", forbidden, tt.Texts())
		}
	}
	joined := strings.Join(tt.Texts(), "\n")
	if !strings.Contains(joined, "connect --agent traex") || !strings.Contains(joined, "~/.trae/cli/hooks.json") {
		t.Fatalf("missing onboarding traex migration guidance: %v", tt.Texts())
	}
	clickProjectUI(t, tt, "复制排障指令交给 Agent")
	if prompt := tt.Clipboard(); prompt != agentTakeoverConnectionTroubleshootPrompt("traex") {
		t.Fatalf("unexpected onboarding troubleshoot prompt: %q", prompt)
	}

	// Verify TRAE IDE still exposes the dedicated TRAE Hooks repair preview button in onboarding.
	a.environment.SelectedAgents = []string{"trae_ide"}
	traeIDERow := AgentConnection{ID: "trae-1", Kind: "trae_ide", Detected: true, Status: "configured_pending_new_session", NeedsHookRepair: true}
	s.Connections = ConnectionsDirectory{Revision: 4, Connections: []AgentConnection{traeIDERow}}
	tt.Frame()
	if !tt.HasText("查看 TRAE Hooks 修复预览") {
		t.Fatalf("trae_ide lost its onboarding repair preview button: %v", tt.Texts())
	}
}

func TestCaptureUsesSavedEvidenceInsteadOfNewSessionCount(t *testing.T) {
	a := newTestHost(Config{}, nil)
	a.integrations.Loaded = true
	for _, kind := range []string{"codex", "pi", "traex"} {
		a.integrations.Connections.Connections = append(a.integrations.Connections.Connections, AgentConnection{
			ID: kind, Kind: kind, Detected: true, Status: "configured_pending_new_session", NewSessions: 20,
			Capture: &AgentCaptureState{State: "waiting_message", Permission: "observed"}})
	}
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Padding(24).Children(func() { a.agentConnectionSettings(c) })
	}, 1000, 650)
	if tt.HasText("已连接") || tt.HasText("自动采集正常") || !tt.HasText("等待消息采集") {
		t.Fatal("a session binding was presented as a completed save")
	}
	a.integrations.Connections.Connections[0].Capture = &AgentCaptureState{State: "healthy", LastSavedAt: 1794931200}
	tt.Frame()
	if !tt.HasText("自动采集正常") {
		t.Fatal("verified save is not visible")
	}
	a.captureReadFailed()
	tt.Frame()
	if tt.HasText("自动采集正常") || !tt.HasText("采集状态读取失败") || a.integrations.Connections.Connections[0].Capture.LastSavedAt != 1794931200 {
		t.Fatal("read failure kept a green status or erased previous save evidence")
	}
}

func TestCodexCaptureConsentIsReviewedAndUnknownWriteIsOnlyReconciled(t *testing.T) {
	for _, action := range []string{"allow_capture", "defer_capture", "changed_review", "unknown_allow"} {
		t.Run(action, func(t *testing.T) {
			root := t.TempDir()
			token := filepath.Join(root, "token")
			if err := os.WriteFile(token, []byte(strings.Repeat("m", 40)), 0600); err != nil {
				t.Fatal(err)
			}
			var posts, stage atomic.Int32
			var operation string
			row := func() AgentConnection {
				capture := &AgentCaptureState{State: "needs_permission", Permission: "required", ReviewSHA: "reviewed"}
				if stage.Load() == 1 {
					capture.State, capture.Permission = "waiting_message", "granted"
					if action == "defer_capture" {
						capture.State, capture.Permission = "deferred", "required"
					}
				}
				return AgentConnection{ID: "codex", Kind: "codex", Detected: true, Status: "configured_pending_new_session", Capture: capture}
			}
			transport := queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "POST" {
					posts.Add(1)
					var payload struct {
						SHA       string `json:"proposed_sha256"`
						Operation string `json:"operation_id"`
					}
					json.NewDecoder(r.Body).Decode(&payload)
					if payload.SHA != "reviewed" {
						t.Error("consent lost the reviewed hook identity")
					}
					operation = payload.Operation
					stage.Store(1)
					if action == "unknown_allow" {
						w.WriteHeader(503)
						return
					}
					json.NewEncoder(w).Encode(map[string]any{"revision": 2, "connection": row()})
					return
				}
				if strings.HasPrefix(r.URL.Path, "/v1/connections/operations/") {
					json.NewEncoder(w).Encode(map[string]any{
						"recorded": true, "status": "complete", "operation_id": operation, "instance_id": row().ID, "action": "allow_capture",
						"result": map[string]any{"connection": row()},
					})
				} else if r.URL.Path == "/v1/connections" {
					value := row()
					if action == "changed_review" {
						value.Capture.ReviewSHA = "changed"
					}
					json.NewEncoder(w).Encode(ConnectionsDirectory{Revision: 2, Connections: []AgentConnection{value}})
				} else {
					json.NewEncoder(w).Encode(AccessDirectory{})
				}
			})
			a := newTestHost(Config{GenerationFile: filepath.Join(root, "generation.json"),
				ProjectControl: &ProjectControlConfig{URL: coldStartTestURL, ManagementTokenFile: token}}, nil)
			updates := make(chan func(), 32)
			a.client.HTTP = &http.Client{Transport: transport}
			a.dispatch = func(fn func()) { updates <- fn }
			a.integrations = IntegrationState{Loaded: true, NextReceiptCheck: time.Now().Add(time.Hour),
				Connections: ConnectionsDirectory{Revision: 1, Connections: []AgentConnection{row()}}}
			tt := ui.NewTester(func(c *ui.Context) {
				ui.Column(c).Fill().Padding(24).Children(func() { a.agentConnectionSettings(c) })
			}, 1000, 650)
			clickProjectUI(t, tt, "允许自动采集：Codex")
			if posts.Load() != 0 || !tt.HasText("确认允许自动采集：Codex") || !tt.HasText("暂不开启自动采集：Codex") {
				t.Fatal("permission was changed before the explicit confirmation")
			}
			if action == "allow_capture" {
				fixtureImage(t, tt, "capture-consent")
			}
			label := "确认允许自动采集：Codex"
			if action == "defer_capture" {
				label = "暂不开启自动采集：Codex"
			}
			clickProjectUI(t, tt, label)
			drainReading(t, updates, func() bool { return !a.integrations.Busy })
			tt.Frame()
			if action == "changed_review" {
				if posts.Load() != 0 {
					t.Fatal("changed source was silently trusted")
				}
				return
			}
			if posts.Load() != 1 {
				t.Fatal("expected exactly one permission decision")
			}
			if action == "unknown_allow" {
				pending := a.integrations.pendingConnection("codex")
				if pending == nil || pending.Operation != operation {
					t.Fatal("unknown trust result lost its operation")
				}
				a.reviewConnectionOperation(*pending)
				drainReading(t, updates, func() bool { return !a.integrations.Busy && !a.integrations.Loading })
				if posts.Load() != 1 || a.integrations.pendingConnection("codex") != nil {
					t.Fatal("recovery repeated the permission write")
				}
			} else if action == "defer_capture" && connectionStatus(a.integrations.Connections.Connections[0]) != "自动采集未开启" {
				t.Fatal("decline was not displayed as an explicit user choice")
			}
		})
	}
}

func TestAntigravityHookErrorDisplayAndHealthyHide(t *testing.T) {
	a := newTestHost(Config{}, nil)
	a.integrations.Loaded = true
	a.integrations.Connections.Connections = []AgentConnection{
		{
			ID:       "antigravity-test",
			Kind:     "antigravity",
			Detected: true,
			Status:   "configured_pending_new_session",
			Capture:  &AgentCaptureState{State: "waiting_session", Permission: "observed"},
			LastHookError: &AgentHookError{
				At:        1795096000,
				Script:    "store-user-prompt.py",
				ErrorType: "NotReady",
				Reason:    "native_transcript_identity_required",
			},
		},
	}
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Padding(24).Children(func() { a.agentConnectionSettings(c) })
	}, 1000, 650)
	if !tt.HasText("最近一次 Hook 未记录：会话文件路径未通过校验（native_transcript_identity_required）") {
		t.Fatal("expected hook error diagnostic message to render when waiting_session")
	}
	a.integrations.Connections.Connections[0].Capture = &AgentCaptureState{State: "healthy", LastSavedAt: 1795096100}
	tt.Frame()
	if tt.HasText("最近一次 Hook 未记录：") {
		t.Fatal("expected hook error diagnostic message to hide once capture is healthy")
	}
}

func TestNeedsHookTrustSettingsAndOnboardingGuidance(t *testing.T) {
	root := t.TempDir()
	var refreshCount atomic.Int32
	codexRow := AgentConnection{
		ID:                 "agent-codex",
		Kind:               "codex",
		Detected:           true,
		AgentRegistered:    true,
		Status:             "configured_pending_new_session",
		Profile:            "/Users/example/.codex",
		NewSessions:        3,
		NeedsHookTrust:     true,
		UntrustedHookCount: 3,
		ModifiedHookCount:  3,
		Capture: &AgentCaptureState{
			State:       "needs_hook_trust",
			Permission:  "observed",
			Reason:      "host_hooks_untrusted",
			LastSavedAt: 1794931200,
		},
	}
	traexRow := AgentConnection{
		ID:                 "agent-traex",
		Kind:               "traex",
		Detected:           true,
		AgentRegistered:    true,
		Status:             "configured_pending_new_session",
		Profile:            "/Users/example/.trae",
		NeedsHookTrust:     true,
		UntrustedHookCount: 7,
		Capture: &AgentCaptureState{
			State:      "needs_hook_trust",
			Permission: "observed",
			Reason:     "host_hooks_untrusted",
		},
	}

	a := newTestHost(Config{
		GenerationFile: filepath.Join(root, "generation.json"),
		ProjectControl: beta3ControlConfig(t, root),
	}, nil)
	updates := make(chan func(), 32)
	a.dispatch = func(fn func()) { updates <- fn }
	a.client.HTTP = &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/connections" {
			refreshCount.Add(1)
			if r.URL.Query().Get("force") != "1" {
				t.Errorf("RefreshConnections did not pass force=1: %s", r.URL.RequestURI())
			}
			trustedCodex := codexRow
			trustedCodex.NeedsHookTrust = false
			trustedCodex.UntrustedHookCount, trustedCodex.ModifiedHookCount = 0, 0
			trustedCodex.EnvironmentVerified = true
			trustedCodex.Capture = &AgentCaptureState{State: "healthy", Permission: "observed", LastSavedAt: 1794931200}
			json.NewEncoder(w).Encode(ConnectionsDirectory{Revision: 9, Connections: []AgentConnection{trustedCodex, traexRow}})
			return
		}
		http.NotFound(w, r)
	})}
	a.integrations = IntegrationState{
		Loaded:            true,
		ConnectionsLoaded: true,
		NextReceiptCheck:  time.Now().Add(time.Hour),
		Connections:       ConnectionsDirectory{Revision: 8, Connections: []AgentConnection{codexRow, traexRow}},
	}

	if captureVerifiedHealthy(codexRow) {
		t.Fatal("needs_hook_trust row must never report captureVerifiedHealthy")
	}
	if !shouldExpandChecklist(codexRow) || !shouldExpandChecklist(traexRow) {
		t.Fatal("needs_hook_trust rows must expand checklist by default")
	}
	if tone := agentConnectionBadgeTone(codexRow, nil, false, false, false); tone != "warn" {
		t.Fatalf("badge tone = %q, want warn", tone)
	}
	if connectionUnavailable(codexRow) || connectionUnavailable(traexRow) {
		t.Fatal("needs_hook_trust rows must stay visible")
	}

	tt := ui.NewTester(func(c *ui.Context) {
		applyAppearance(c.Theme().Dark)
		ui.Themed(c, homeTheme).Fill().FontWeight(400).Children(func() {
			ui.Column(c).Fill().Background(a.tokens().Bg).Padding(24).Children(func() { a.agentConnectionSettings(c) })
		})
	}, 1100, 900)
	t.Cleanup(func() { applyAppearance(false) })
	tt.SetDark(false)
	tt.Frame()
	fixtureImage(t, tt, "hook-trust-settings-light")
	tt.SetDark(true)
	tt.Advance(500 * time.Millisecond)
	fixtureImage(t, tt, "hook-trust-settings-dark")
	tt.SetDark(false)
	tt.Advance(500 * time.Millisecond)
	for _, want := range []string{
		"待信任 Hooks",
		"Codex 中有 6 条 Memlane Hook 待信任（3 条新增、3 条已变更），当前不会触发采集",
		"TRAE CLI 中有 7 条 Memlane Hook 待信任（7 条新增），当前不会触发采集",
		"Hooks need review",
		"Trust all and continue",
		"/hooks",
		"trust all",
		"复制 /hooks",
		"重新检测",
	} {
		if !tt.HasText(want) {
			t.Fatalf("settings agent connections missing %q; texts=%v", want, tt.Texts())
		}
	}
	if tt.HasText("自动采集正常") {
		t.Fatalf("needs_hook_trust must never show green 自动采集正常: %v", tt.Texts())
	}

	// Copy /hooks button writes "/hooks" to clipboard and shows brief "已复制" feedback.
	clickProjectUI(t, tt, "复制 /hooks：Codex")
	if got := tt.Clipboard(); got != "/hooks" {
		t.Fatalf("clipboard = %q, want /hooks", got)
	}
	if !tt.HasText("已复制") {
		t.Fatalf("missing brief 已复制 feedback after clicking 复制 /hooks: %v", tt.Texts())
	}
	tt.Advance(hookCommandCopyFeedbackDuration + 100*time.Millisecond)
	if tt.HasText("已复制") {
		t.Fatalf("已复制 feedback should expire after brief delay: %v", tt.Texts())
	}

	// Clicking 重新检测 refreshes with force=1 and flips Codex to healthy when trusted.
	clickProjectUI(t, tt, "重新检测自动采集：Codex")
	drainReading(t, updates, func() bool { return !a.integrations.Loading })
	tt.Frame()
	if refreshCount.Load() != 1 || !tt.HasText("自动采集正常") {
		t.Fatalf("expected force refresh to recover Codex to 自动采集正常: calls=%d texts=%v", refreshCount.Load(), tt.Texts())
	}

	// Onboarding step 3 renders the same amber status and 3-step /hooks card.
	a.initialSetup = true
	a.environment.InitialStep, a.environment.RuntimeStarted, a.environment.HostsLoaded = 3, true, true
	a.environment.SelectedAgents = []string{"traex"}
	if label, tone := a.onboardingConnectionStatus(traexRow); label != "待信任 Hooks" || tone != "warn" {
		t.Fatalf("onboarding status = (%q, %q), want (待信任 Hooks, warn)", label, tone)
	}
	onboardingTT := ui.NewTester(a.View, 1200, 900)
	onboardingTT.SetDark(false)
	onboardingTT.Advance(700 * time.Millisecond)
	fixtureImage(t, onboardingTT, "hook-trust-onboarding-light")
	onboardingTT.SetDark(true)
	onboardingTT.Advance(500 * time.Millisecond)
	fixtureImage(t, onboardingTT, "hook-trust-onboarding-dark")
	onboardingTT.SetDark(false)
	onboardingTT.Advance(500 * time.Millisecond)
	for _, want := range []string{
		"待信任 Hooks",
		"TRAE CLI 中有 7 条 Memlane Hook 待信任（7 条新增），当前不会触发采集",
		"Hooks need review",
		"Trust all and continue",
		"复制 /hooks",
		"重新检测",
	} {
		if !onboardingTT.HasText(want) {
			t.Fatalf("onboarding connect view missing %q; texts=%v", want, onboardingTT.Texts())
		}
	}
	clickProjectUI(t, onboardingTT, "复制 /hooks：TRAE CLI")
	if got := onboardingTT.Clipboard(); got != "/hooks" || !onboardingTT.HasText("已复制") {
		t.Fatalf("onboarding 复制 /hooks did not copy /hooks or show 已复制: clip=%q texts=%v", got, onboardingTT.Texts())
	}
}
