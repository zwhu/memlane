package settings

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/internal/controlplane"
)

func TestSettingsAgentHandoffRecoversOriginalConfirmation(t *testing.T) {
	for _, tc := range []struct {
		name                        string
		configure                   bool
		validationForAnotherProfile bool
	}{
		{name: "saved_model_refreshes_unknown_result"},
		{name: "new_model_checks_saved_receipt", configure: true},
		{name: "another_profiles_receipt_cannot_enable_candidate", configure: true, validationForAnotherProfile: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			cfg := Config{GenerationFile: filepath.Join(root, "generation.json"), ProjectControl: beta3ControlConfig(t, root)}
			opsDir := controlplane.OperationsDir(cfg.GenerationFile, cfg.ProjectControl.ManagementTokenFile)
			active, target := GenerationRef{ID: "agent-codex", Revision: 1}, GenerationRef{ID: "agent-traex", Revision: 1}
			oldModel := GenerationProfile{Mode: "agent_bridge", BridgeKind: "codex", Model: "gpt-5.4"}
			newModel := GenerationProfile{Mode: "agent_bridge", BridgeKind: "traex", Model: "gpt-6.2"}
			directory := GenerationDirectory{
				Revision: 3, HandoffAvailable: true, Active: &active,
				AgentBridges: map[string]GenerationProfile{"codex": oldModel, "traex": newModel},
				Profiles: map[string][]GenerationRow{
					active.ID: {{Revision: 1, Digest: "current", Profile: oldModel}},
				},
			}
			passed := GenerationValidation{Digest: "candidate", Reference: &target, Status: "passed", Plain: true, Schema: true, Quality: true}
			candidate := GenerationRow{Revision: 1, Digest: passed.Digest, Profile: newModel}
			if !tc.configure {
				directory.Profiles[target.ID] = []GenerationRow{candidate}
				directory.Validations = map[string]GenerationValidation{"saved-validation": passed}
			}
			a := newTestHost(cfg, nil)
			a.SetSection("记忆提炼")
			s := &a.integrations
			s.Loaded, s.GenerationLoaded, s.Generation = true, true, directory
			a.chooseGenerationSource("agent_bridge")
			a.access.Next = time.Now().Add(time.Hour)
			updates := make(chan func(), 32)
			a.dispatch = func(f func()) { updates <- f }

			var writes, checkedOperations []string
			var original string
			applied := false
			a.client.HTTP = newTestHTTP(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer "+strings.Repeat("a", 40) {
					t.Errorf("model request lacked management authorization: %s %s", r.Method, r.URL.Path)
					http.Error(w, "unauthorized", http.StatusUnauthorized)
					return
				}
				type modelOperation struct {
					Operation string        `json:"operation_id"`
					Profile   GenerationRef `json:"profile"`
					Expected  int64         `json:"expected_revision"`
				}
				writeJSON := func(value any) { _ = json.NewEncoder(w).Encode(value) }
				switch r.Method + " " + r.URL.Path {
				case "GET /v1/generation/agent-models":
					writeJSON(map[string]any{"models": []agentModelOption{{Model: "gpt-6.2"}}})
				case "PUT /v1/generation/profiles/agent-traex":
					writes = append(writes, "save")
					var body struct {
						Profile GenerationProfile `json:"profile"`
					}
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Profile.Mode != newModel.Mode || body.Profile.BridgeKind != newModel.BridgeKind || body.Profile.Model != newModel.Model {
						t.Errorf("saved the wrong model: %+v, decode error=%v", body.Profile, err)
					}
					directory.Profiles = map[string][]GenerationRow{active.ID: directory.Profiles[active.ID], target.ID: {candidate}}
					directory.Revision++
					writeJSON(map[string]any{"result": target})
				case "POST /v1/generation/validations":
					writes = append(writes, "validate")
					var body modelOperation
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Operation == "" || body.Profile != target || body.Expected != directory.Revision || directory.Active == nil || *directory.Active != active {
						t.Errorf("validation did not use the candidate while keeping the current model: %+v, decode error=%v", body, err)
					}
					receipt := passed
					if tc.validationForAnotherProfile {
						receipt.Reference = &active
					}
					directory.Validations = map[string]GenerationValidation{body.Operation: receipt}
					directory.Revision++
					writeJSON(receipt)
				case "GET /v1/generation/handoffs":
					writeJSON(GenerationHandoffDirectory{Running: 2})
				case "POST /v1/generation/handoffs":
					writes = append(writes, "switch")
					var body modelOperation
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Operation == "" || body.Profile != target || body.Expected != directory.Revision || original != "" {
						t.Errorf("expected one switch for the reviewed candidate: %+v, previous operation=%q, decode error=%v", body, original, err)
					}
					pending, err := controlplane.LoadUIOperations(opsDir)
					want := controlplane.UIOperation{Kind: "handoffs", Operation: body.Operation, Profile: target.ID, Revision: target.Revision}
					if err != nil || !slices.Equal(pending, []controlplane.UIOperation{want}) {
						t.Errorf("missing durable recovery record at confirmation: %+v, err=%v", pending, err)
					}
					original = body.Operation
					directory.ActiveHandoff = &GenerationHandoffReceipt{Operation: original, Reference: target, Status: "unknown", Reason: "model_apply_unconfirmed"}
					if tc.configure {
						writeJSON(GenerationHandoffDirectory{Handoff: directory.ActiveHandoff})
						return
					}
					w.WriteHeader(http.StatusServiceUnavailable)
				case "GET /v1/generation/handoffs/" + original:
					checkedOperations = append(checkedOperations, r.URL.Path)
					if tc.configure || applied {
						directory.Active, directory.ActiveHandoff = &target, nil
						writeJSON(GenerationHandoffDirectory{Handoff: &GenerationHandoffReceipt{Operation: original, Reference: target, Status: "applied"}})
						return
					}
					writeJSON(GenerationHandoffDirectory{Handoff: directory.ActiveHandoff})
				case "GET /v1/generation":
					writeJSON(directory)
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
				}
			}).client

			tt := ui.NewTester(func(c *ui.Context) { ui.Column(c).Fill().Children(func() { a.ViewGlobal(c) }) }, 1200, 820)
			tt.SetPreferences(ui.Preferences{ReduceMotion: true})
			var wantWrites []string
			if tc.configure {
				clickProjectUI(t, tt, "配置模型：agent-traex")
				drainReading(t, updates, func() bool { return !s.AgentModelPicker.Loading })
				tt.Frame()
				clickProjectUI(t, tt, "验证并启用")
				wantWrites = []string{"save", "validate"}
			} else {
				clickProjectUI(t, tt, "选择 TRAE CLI")
				clickProjectUI(t, tt, "切换")
			}
			if tc.validationForAnotherProfile {
				drainReading(t, updates, func() bool { return !s.Busy })
				tt.Frame()
				if !slices.Equal(writes, wantWrites) || tt.HasText("确认启用") || !tt.HasText("使用中 · gpt-5.4") || !tt.HasText("已收到验证结果，尚未能核对候选配置。") {
					t.Fatalf("an unrelated validation receipt authorized the candidate or hid the mismatch: writes=%v, texts=%v", writes, tt.Texts())
				}
				return
			}
			drainReading(t, updates, func() bool { return !s.Busy && s.HandoffReady })
			tt.Frame()
			if !slices.Equal(writes, wantWrites) || !tt.HasText("使用中 · gpt-5.4") || !tt.HasText("正在提炼 2 个会话，切换后将接续提炼。") {
				t.Fatalf("preview changed the active model or skipped preparation: writes=%v, texts=%v", writes, tt.Texts())
			}
			clickProjectUI(t, tt, "确认启用")
			drainReading(t, updates, func() bool { return !s.Busy })
			tt.Frame()

			wantChecks := 1
			if !tc.configure {
				if !tt.HasText("正在切换到 gpt-6.2，可离开此页") || !tt.HasText("上次使用 · gpt-5.4") ||
					tt.HasText("切换未生效，仍使用原模型") || tt.HasText("核对原操作") || tt.HasText("查询切换结果") || tt.HasText("切换目标") {
					t.Fatalf("unknown confirmation must show both model statuses and check automatically: %v", tt.Texts())
				}
				pending, err := controlplane.LoadUIOperations(opsDir)
				if err != nil || len(pending) != 1 || pending[0].Operation != original {
					t.Fatalf("unknown confirmation lost the original recovery record: pending=%+v, journal error=%v", pending, err)
				}
				applied = true
				a.RefreshVisibleStatus(time.Now().Add(time.Minute))
				drainReading(t, updates, func() bool { return !s.Busy })
				tt.Frame()
				wantChecks++
			}
			pending, err := controlplane.LoadUIOperations(opsDir)
			wantWrites = append(wantWrites, "switch")
			if !tt.HasText("使用中 · gpt-6.2") || tt.HasText("切换目标") || tt.HasText("上次使用 · gpt-5.4") ||
				s.Generation.Active == nil || *s.Generation.Active != target || s.Message != "" || err != nil || len(pending) != 0 ||
				!slices.Equal(writes, wantWrites) || len(checkedOperations) != wantChecks {
				t.Fatalf("did not finish the original confirmation: writes=%v, receipt reads=%v, pending=%+v, journal error=%v, texts=%v", writes, checkedOperations, pending, err, tt.Texts())
			}
		})
	}
}
