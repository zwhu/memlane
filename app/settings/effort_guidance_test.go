package settings

import (
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/api"
)

func TestEffortPickerMarksRecommendedAndWarnsOnHighEffort(t *testing.T) {
	a := newTestHost(Config{}, nil)
	s := &a.integrations
	s.Generation = GenerationDirectory{
		AgentDefaults: map[string]AgentModelDefaults{
			"pi": {Model: "deepseek-flash", Provider: "deepseek", ThinkingLevel: "high"},
		},
		AgentBridges: map[string]GenerationProfile{
			"pi": {Mode: "agent_bridge", BridgeKind: "pi", BridgeProvider: "deepseek", Model: "deepseek-flash"},
		},
	}
	p := &s.AgentModelPicker
	p.ID = "agent-pi"
	p.Draft = GenerationProfile{Mode: "agent_bridge", BridgeKind: "pi", BridgeProvider: "deepseek", AgentModelMode: "custom", Model: "deepseek-flash"}
	p.Models = []agentModelOption{{
		Model:         "deepseek-flash",
		Provider:      "deepseek",
		DisplayName:   "DeepSeek V4.1 Flash",
		Efforts:       []string{"off", "high", "max"},
		DefaultEffort: "high",
	}}

	tt := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Children(func() { a.agentModelPickerContent(c, false) })
	}, 900, 500)
	tt.Frame()

	requiref(t, tt.HasText("模型默认（high）"), "expected transparent default effort in picker: %v", tt.Texts())
	requiref(t, tt.HasText("当前为高思考（high）"), "expected high-effort warning hint when default resolves to high: %v", tt.Texts())

	clickProjectUI(t, tt, "模型默认（high）")
	tt.Frame()
	requiref(t, tt.HasText("关闭（off） · 推荐"), "expected recommended marker on off for deepseek-flash: %v", tt.Texts())

	clickProjectUI(t, tt, "关闭（off） · 推荐")
	tt.Frame()
	requiref(t, p.Draft.ReasoningEffort == "off", "expected off selected, got %q", p.Draft.ReasoningEffort)
	requiref(t, !tt.HasText("当前为高思考"), "warning hint should clear after switching to off: %v", tt.Texts())
}

func TestTimeoutFailureCardShowsDowngradeButtonOnlyForHighEffortControllableAgent(t *testing.T) {
	makeController := func(profile GenerationProfile, defaults map[string]AgentModelDefaults) (*testHost, AccessProject, *ProjectQueueState) {
		a := newTestHost(Config{}, nil)
		ref := GenerationRef{ID: "agent-" + profile.BridgeKind, Revision: 1}
		a.integrations.Generation = GenerationDirectory{
			Active:        &ref,
			AgentDefaults: defaults,
			AgentBridges:  map[string]GenerationProfile{profile.BridgeKind: profile},
			Profiles: map[string][]GenerationRow{
				ref.ID: {{Revision: 1, Profile: profile}},
			},
		}
		proj := AccessProject{ID: "proj-1", Dataset: "ds-1", Name: "memlane"}
		q := a.ProjectQueue(proj)
		q.Loaded, q.inboxLoaded = true, true
		q.InboxFailed = 1
		q.RecentFailures = []api.InboxFailure{{
			ID:        "fail-1",
			ErrorCode: "pi_timeout",
			Summary:   "等待模型提炼响应超时",
			NextAction: "请稍后重试。",
			LastError: "pi_timeout",
		}}
		return a, proj, q
	}

	t.Run("high_effort_pi_shows_downgrade_button_and_opens_picker", func(t *testing.T) {
		a, proj, _ := makeController(
			GenerationProfile{Mode: "agent_bridge", BridgeKind: "pi", BridgeProvider: "deepseek", AgentModelMode: "custom", Model: "deepseek-flash", ReasoningEffort: "high"},
			map[string]AgentModelDefaults{"pi": {Model: "deepseek-flash", Provider: "deepseek", ThinkingLevel: "high"}},
		)
		tt := ui.NewTester(func(c *ui.Context) {
			ui.Column(c).Fill().Children(func() { a.projectQueueSection(c, proj) })
		}, 1000, 600)
		tt.Frame()
		requiref(t, tt.HasText("调低思考强度"), "expected downgrade button on high-effort timeout: %v", tt.Texts())
		requiref(t, tt.HasText("当前开启了高思考（high）"), "expected high-effort timeout explanation: %v", tt.Texts())

		clickProjectUI(t, tt, "调低思考强度")
		requiref(t, a.access.SettingsSection == "记忆提炼", "expected navigation to 记忆提炼, got %q", a.access.SettingsSection)
		requiref(t, a.integrations.AgentModelPicker.ID == "agent-pi" && a.integrations.AgentModelPicker.Draft.AgentModelMode == "custom",
			"expected inline custom picker opened for agent-pi, got %+v", a.integrations.AgentModelPicker)
	})

	t.Run("off_effort_pi_stays_silent", func(t *testing.T) {
		a, proj, _ := makeController(
			GenerationProfile{Mode: "agent_bridge", BridgeKind: "pi", BridgeProvider: "deepseek", AgentModelMode: "custom", Model: "deepseek-flash", ReasoningEffort: "off"},
			map[string]AgentModelDefaults{"pi": {Model: "deepseek-flash", Provider: "deepseek", ThinkingLevel: "high"}},
		)
		tt := ui.NewTester(func(c *ui.Context) {
			ui.Column(c).Fill().Children(func() { a.projectQueueSection(c, proj) })
		}, 1000, 600)
		tt.Frame()
		requiref(t, !tt.HasText("调低思考强度"), "must not show downgrade button when already off: %v", tt.Texts())
	})

	t.Run("high_effort_antigravity_shows_downgrade_button_and_opens_picker", func(t *testing.T) {
		a, proj, q := makeController(
			GenerationProfile{Mode: "agent_bridge", BridgeKind: "antigravity", Model: "Gemini 4 Neon (XHigh)"},
			map[string]AgentModelDefaults{"antigravity": {Model: "Gemini 4 Neon (XHigh)", Provider: "google", ReasoningEffort: "xhigh"}},
		)
		q.RecentFailures[0].ErrorCode = "antigravity_timeout"
		q.RecentFailures[0].LastError = "antigravity_timeout"
		tt := ui.NewTester(func(c *ui.Context) {
			ui.Column(c).Fill().Children(func() { a.projectQueueSection(c, proj) })
		}, 1000, 600)
		tt.Frame()
		requiref(t, tt.HasText("调低思考强度"), "expected downgrade button on high-effort antigravity timeout: %v", tt.Texts())
		requiref(t, tt.HasText("当前开启了高思考（xhigh）"), "expected high-effort explanation for antigravity: %v", tt.Texts())

		clickProjectUI(t, tt, "调低思考强度")
		requiref(t, a.access.SettingsSection == "记忆提炼", "expected navigation to 记忆提炼, got %q", a.access.SettingsSection)
		requiref(t, a.integrations.AgentModelPicker.ID == "agent-antigravity" && a.integrations.AgentModelPicker.Draft.AgentModelMode == "custom",
			"expected inline custom picker opened for agent-antigravity, got %+v", a.integrations.AgentModelPicker)
	})

	t.Run("unknown_opaque_host_stays_silent", func(t *testing.T) {
		a, proj, _ := makeController(
			GenerationProfile{Mode: "agent_bridge", BridgeKind: "opaque_custom", Model: "opaque-model"},
			map[string]AgentModelDefaults{"opaque_custom": {Model: "opaque-model", ReasoningEffort: "xhigh"}},
		)
		tt := ui.NewTester(func(c *ui.Context) {
			ui.Column(c).Fill().Children(func() { a.projectQueueSection(c, proj) })
		}, 1000, 600)
		tt.Frame()
		requiref(t, !tt.HasText("调低思考强度"), "must not show downgrade button for opaque host: %v", tt.Texts())
	})
}
