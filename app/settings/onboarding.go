package settings

import (
	"context"
	"slices"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/api"
	"github.com/zwhu/memlane/app/shell"
	"github.com/zwhu/memlane/internal/bootstrap"
	kitui "github.com/zwhu/memlane/kit/ui"
)

const (
	onboardingStepGeneration = 1
	onboardingStepConnect    = 2
)

type onboardingState struct {
	Step   int
	Scroll ui.ScrollState
}

type EnvironmentSetupState struct {
	Loading, Loaded, Busy bool
	RuntimeStarted        bool
	OwnerStatusChecked    bool
	InitialStep           int
	Error                 string
	Status                bootstrap.LocalRuntimeStatus
}

type firstMemoryGuide struct {
	since       time.Time
	path, store string
	probe       *firstMemoryProbe
	message     string
}

type firstMemoryProbe struct {
	identity        string
	authEpoch       uint64
	next            time.Time
	loading, failed bool
	progress        api.FirstMemoryProgress
}

func (a *Controller) isSetupOnlyRuntime() bool {
	return a.config.GenerationSetupOnly
}

func (a *Controller) onboardingStep() int {
	if a.onboarding.Step == onboardingStepConnect {
		return onboardingStepConnect
	}
	return onboardingStepGeneration
}

func (a *Controller) InspectOwnerRuntimeStatusAsync() {
	a.environment.OwnerStatusChecked = true
}

func (a *Controller) onboardingShortcuts(*ui.Context) {}

func (a *Controller) finishOnboarding() {
	a.initialSetup = false
	a.setupDeferredMode = false
	if a.config.ConfigFile != "" {
		_ = bootstrap.SaveFirstWizardState(a.config.ConfigFile, onboardingStepConnect, "completed")
	}
	a.restoreFirstMemoryGuide()
	a.Start()
	a.navigateOverview()
}

func (a *Controller) initialSetupShell(c *ui.Context) {
	tok := a.tokens()
	step := a.onboardingStep()
	if !a.integrations.Loaded && !a.integrations.Loading && a.config.ProjectControl != nil {
		a.RefreshIntegrations()
	}
	ui.Column(c.Key("onboarding-shell")).Fill().Background(tok.Bg).Children(func() {
		// Header with 2-step indicator
		ui.Row(c).FillWidth().Height(48).Padding(0, kitui.Sp8).AlignItems(ui.Center).Gap(kitui.Sp4).
			BorderWidth(0, 0, 1, 0).BorderColor(tok.Border).Shrink(0).Children(func() {
			kitui.Text(c, tok, "欢迎使用 Memlane", kitui.RoleHeading)
			ui.Spacer(c)
			for _, st := range []struct {
				num   int
				label string
			}{
				{onboardingStepGeneration, "1. 记忆加工引擎"},
				{onboardingStepConnect, "2. 接入 AI 工具"},
			} {
				active := step == st.num
				color := tok.Text3
				weight := 400
				if active {
					color, weight = tok.Accent, 600
				}
				ui.Text(c, st.label).Font(kitui.FontUI).FontSize(kitui.FSFootnote).FontWeight(weight).TextColor(color).SingleLine()
			}
		})
		// Main scrollable step body (reusing unified Settings panels!)
		ui.Scroll(c.Key("onboarding-body")).Grow(1).MinHeight(0).FillWidth().TrackScroll(&a.onboarding.Scroll).
			Padding(kitui.Sp6, kitui.Sp8, kitui.Sp8, kitui.Sp8).Background(tok.Bg).Children(func() {
			kitui.GroupWrap(c, func() {
				if step == onboardingStepGeneration {
					a.generationConfigurationFor(c, true, true)
				} else {
					a.agentConnectionSettings(c)
				}
			})
		})
		// Footer navigation bar
		ui.Row(c).FillWidth().Height(56).Padding(0, kitui.Sp8).AlignItems(ui.Center).Gap(kitui.Sp3).
			BorderWidth(1, 0, 0, 0).BorderColor(tok.Border).Shrink(0).Children(func() {
			if step == onboardingStepConnect {
				kitui.OutlineButton(c, tok, "上一步", nil, func() {
					a.onboarding.Step = onboardingStepGeneration
				})
			} else {
				kitui.GhostButton(c, tok, "稍后配置，先进入 Memlane", nil, func() {
					a.setupDeferredMode = true
					a.finishOnboarding()
				})
			}
			ui.Spacer(c)
			if step == onboardingStepGeneration {
				kitui.PrimaryButton(c, tok, "下一步：接入 AI 工具", func() {
					a.onboarding.Step = onboardingStepConnect
					a.RefreshConnections()
				})
			} else {
				kitui.PrimaryButton(c, tok, "完成进入 Memlane", a.finishOnboarding)
			}
		})
	})
}

// --- First memory guide ---

func (a *Controller) restoreFirstMemoryGuide() {
	g := firstMemoryGuide{}
	if first := a.config.FirstInstall; first != nil {
		g.path, g.store = a.config.ConfigFile, first.StoreID
		g.since, _ = bootstrap.FirstMemoryGuideSince(g.path)
	}
	a.firstMemory = g
}

func (a *Controller) activeFirstMemoryGuide() bool {
	g, cfg := &a.firstMemory, a.config
	return !g.since.IsZero() && cfg.FirstInstall != nil && g.store == cfg.FirstInstall.StoreID && g.path == cfg.ConfigFile
}

func (a *Controller) pollFirstMemory(c *ui.Context) {
	g := &a.firstMemory
	id, epoch := a.cachedBaseReadingIdentity(), a.authEpoch()
	p := g.probe
	if p == nil || p.identity != id || p.authEpoch != epoch {
		p = &firstMemoryProbe{identity: id, authEpoch: epoch}
		g.probe, g.message = p, ""
	}
	if a.windowIsHidden() || a.windowIsInactive() || !a.canDispatch() {
		return
	}
	control, ok := a.accessClient()
	if !ok {
		p.failed, p.progress = true, api.FirstMemoryProgress{}
		return
	}
	if p.loading {
		return
	}
	if until := time.Until(p.next); until > 0 {
		c.After(until)
		return
	}
	p.loading = true
	since := g.since
	a.goTimeout(8*time.Second, func(ctx context.Context) func() {
		var result api.FirstMemoryProgress
		apiClient, err := api.NewClient(api.Config{
			BaseURL: control.Config.URL, ManagementTokenFile: control.Config.ManagementTokenFile, HTTPClient: control.HTTP,
		})
		if err == nil {
			result, err = apiClient.FirstMemoryProgress(ctx, since)
		}
		return func() {
			if a.firstMemory.probe != p {
				return
			}
			p.loading = false
			if a.authEpoch() != epoch || a.cachedBaseReadingIdentity() != id || !a.activeFirstMemoryGuide() ||
				a.config.ProjectControl == nil || *a.config.ProjectControl != control.Config {
				a.firstMemory.probe = nil
				return
			}
			p.progress, p.failed, p.next = result, err != nil, time.Now().Add(5*time.Second)
			if err == nil && result.State == "ready" {
				if !a.guideProjectAvailable(result) {
					a.RefreshProjectDirectory()
				}
				p.next = time.Now().Add(30 * time.Second)
			}
		}
	})
}

func (a *Controller) guideProjectAvailable(p api.FirstMemoryProgress) bool {
	return slices.ContainsFunc(a.config.Projects, func(proj Project) bool {
		return proj.ID == p.ProjectID && api.SameDataset(proj.Dataset, p.DatasetID)
	})
}

var firstMemoryStateHints = map[string]string{
	"captured": "已采集这条会话。", "queued": "已采集这条会话，正在等待提炼。", "processing": "正在从这条会话中提炼记忆。",
	"publishing": "正在将提炼结果写入记忆目录。", "capture_failed": "这条会话采集失败，可在项目管理中查看原因。",
	"publish_failed": "提炼已完成，记忆目录更新失败。", "failed": "这条会话提炼失败，可在项目管理中查看原因。",
	"no_memory": "这条会话已处理，尚未生成可查看的记忆。", "unknown": "这条会话的提炼结果待核对。", "ready": "第一条记忆已生成",
}

func (a *Controller) firstMemoryHint(p api.FirstMemoryProgress) (string, string) {
	if hint, ok := firstMemoryStateHints[p.State]; ok {
		return hint, ""
	}
	s := &a.integrations
	if s.ConnectionsError != "" {
		return "暂时无法读取 Agent 接入状态。", "重新检测"
	}
	verified, attention := false, ""
	for _, row := range s.Connections.Connections {
		switch row.Status {
		case "connected", "verified":
			verified = true
		case "configured_pending_new_session":
			return "新开一次 " + connectionName(row.Kind) + " 对话后即可开始记录。", ""
		case "needs_repair", "needs_trust":
			attention = connectionName(row.Kind) + " 的接入配置需要检查。"
		}
	}
	if verified {
		return "已收到新会话，正在等待第一条采集记录。", ""
	}
	if attention != "" {
		return attention, "检查 Agent 接入"
	}
	if !s.ConnectionsLoaded {
		return "正在核对 Agent 接入状态…", ""
	}
	return "接入 Agent 后即可采集项目会话。", "接入第一个 Agent"
}

func (a *Controller) openFirstMemory(p api.FirstMemoryProgress, source bool) {
	if a.host.Shell.Router == nil || !a.guideProjectAvailable(p) {
		a.firstMemory.message = "暂时无法打开，请重新核对项目。"
		a.RefreshProjectDirectory()
		return
	}
	target := shell.ItemTarget{ProjectID: p.ProjectID, DatasetID: p.DatasetID, Kind: "知识", ItemID: p.DocID, SourceDocument: p.DocID, FromOverview: true}
	if source {
		target = shell.ItemTarget{ProjectID: p.ProjectID, DatasetID: p.DatasetID, Kind: "会话", ItemID: p.SessionID, ArchiveSession: true, AgentID: p.AgentID, UserID: p.UserID, FromOverview: true}
	}
	if err := a.host.Shell.Router.OpenItem(target); err != nil {
		a.firstMemory.message = "这条记录暂时无法打开，请重新核对。"
		return
	}
	if a.initialSetup {
		a.initialSetup = false
		a.Start()
	}
}

func (a *Controller) ViewFirstMemoryGuide(c *ui.Context) {
	if !a.activeFirstMemoryGuide() {
		return
	}
	g := &a.firstMemory
	a.pollFirstMemory(c)
	p := g.probe.progress
	if a.integrations.hasPendingAgentReceipts() {
		a.refreshAgentReceiptsIfDue(time.Now())
	}
	hint, action := a.firstMemoryHint(p)
	if g.probe.failed {
		hint, action = "暂时无法读取首条记忆进度。", ""
	}
	tok := a.tokens()
	ui.Row(c.Key("first-memory-guide")).FillWidth().AlignItems(ui.Center).Padding(kitui.Sp2, kitui.Sp3).Gap(kitui.Sp2).Radius(kitui.Radius).Background(tok.AccentSofter).Children(func() {
		kitui.Text(c, tok, hint, kitui.RoleMeta).TextColor(tok.Text2).Grow(1).MinWidth(0)
		if action == "重新检测" {
			kitui.SmallButton(c, tok, action, kitui.IconRefresh, a.RefreshConnections).Disabled(a.integrations.Loading || a.integrations.Busy)
		} else if action != "" {
			kitui.SmallButton(c, tok, action, nil, func() {
				if a.host.Shell.Router != nil {
					a.host.Shell.Router.NavigateSettings("Agent 连接")
				}
			})
		}
		if p.State == "ready" && p.DocID != "" {
			kitui.SmallButton(c, tok, "查看记忆", nil, func() { a.openFirstMemory(p, false) })
			kitui.SmallButton(c, tok, "查看来源会话", nil, func() { a.openFirstMemory(p, true) })
		}
		kitui.GhostButton(c, tok, "收起引导", nil, func() {
			if err := bootstrap.DismissFirstMemoryGuide(g.path, g.since); err != nil {
				g.message = "无法保存引导状态，请重试。"
				return
			}
			a.firstMemory = firstMemoryGuide{}
		})
	})
	if g.message != "" {
		kitui.Text(c, tok, g.message, kitui.RoleMeta)
	}
}
