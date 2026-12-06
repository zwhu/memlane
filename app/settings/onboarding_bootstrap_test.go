package settings

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/egoist/mygo/ui"
)

func TestOnboardingTwoStepNavigationAndCompletion(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "runtime.json")
	a := newTestHost(Config{
		ConfigFile:     cfgPath,
		ProjectControl: &ProjectControlConfig{URL: "http://127.0.0.1:18790"},
	}, nil)
	a.initialSetup = true
	a.integrations = IntegrationState{
		Loaded:            true,
		GenerationLoaded:  true,
		ConnectionsLoaded: true,
		Generation: GenerationDirectory{
			Revision: 1,
			Profiles: map[string][]GenerationRow{},
			AgentBridges: map[string]GenerationProfile{
				"codex": {Mode: "agent_bridge", BridgeKind: "codex", Model: "gpt-6.2-astra"},
			},
		},
		Connections: ConnectionsDirectory{
			Revision: 1,
			Connections: []AgentConnection{
				{ID: "codex", Kind: "codex", Detected: true, Status: "not_connected", Profile: "/Users/demo/.codex"},
			},
		},
	}

	tt := ui.NewTester(func(c *ui.Context) { a.ViewOnboarding(c) }, 1200, 820)
	tt.Frame()
	assertHasText(t, tt, "欢迎使用 Memlane", "1. 记忆加工引擎", "2. 接入 AI 工具", "稍后配置，先进入 Memlane", "下一步：接入 AI 工具")

	// Advance to step 2 (Connect AI tools)
	clickProjectUI(t, tt, "下一步：接入 AI 工具")
	tt.Frame()
	require(t, a.onboardingStep() == onboardingStepConnect, "expected step 2 after clicking next")
	assertHasText(t, tt, "上一步", "完成进入 Memlane", "Codex")

	// Back to step 1
	clickProjectUI(t, tt, "上一步")
	tt.Frame()
	require(t, a.onboardingStep() == onboardingStepGeneration, "expected step 1 after clicking back")

	// Advance and complete
	clickProjectUI(t, tt, "下一步：接入 AI 工具")
	tt.Frame()
	clickProjectUI(t, tt, "完成进入 Memlane")
	require(t, !a.InitialSetup(), "expected finishOnboarding to exit initialSetup")
	require(t, !a.SetupDeferred(), "expected normal completion not to set setupDeferredMode")
}

func TestOnboardingDeferExitsInitialSetupAndPreservesDeferredMode(t *testing.T) {
	a := newTestHost(Config{
		ConfigFile:          filepath.Join(t.TempDir(), "runtime.json"),
		GenerationSetupOnly: true,
		ProjectControl:      &ProjectControlConfig{URL: "http://127.0.0.1:18790"},
	}, nil)
	a.initialSetup = true
	a.integrations.Loaded = true
	a.integrations.GenerationLoaded = true

	tt := ui.NewTester(func(c *ui.Context) { a.ViewOnboarding(c) }, 1200, 820)
	tt.Frame()
	clickProjectUI(t, tt, "稍后配置，先进入 Memlane")

	require(t, !a.InitialSetup(), "expected defer button to exit initialSetup")
	require(t, a.SetupDeferred(), "expected defer button to set setupDeferredMode")
	require(t, !a.UseFirstGenerationView(), "expected deferred mode not to bounce into generation setup view")
}

func TestOnboardingMissingDefaultConfigEntersInitialSetup(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "runtime.json")
	a := newTestHost(Config{ConfigFile: cfgPath, FirstInstallDefault: true}, os.ErrNotExist)
	require(t, a.InitialSetup(), "expected missing default config to enter initialSetup")
	require(t, a.onboardingStep() == onboardingStepGeneration, "expected initial onboarding step to be generation")
}
