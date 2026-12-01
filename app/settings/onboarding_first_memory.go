package settings

import (
	"context"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/api"
	"github.com/zwhu/memlane/app/shell"
	"github.com/zwhu/memlane/internal/bootstrap"
	kitui "github.com/zwhu/memlane/kit/ui"
)

// Only installations which entered this wizard have a start time. Keep content
// and document IDs out of the wizard receipt; the gateway rechecks readability.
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
		g.probe = p
		g.message = ""
	}
	if a.windowIsHidden() || a.windowIsInactive() || !a.canDispatch() {
		return
	}
	control, ok := a.accessClient()
	if !ok {
		p.failed = true
		p.progress = api.FirstMemoryProgress{}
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
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		apiClient, err := newAppAPIClient(control)
		var result api.FirstMemoryProgress
		if err == nil {
			result, err = apiClient.FirstMemoryProgress(ctx, since)
		}
		a.dispatch(func() {
			if a.firstMemory.probe != p {
				return
			}
			p.loading = false
			if a.authEpoch() != epoch || a.cachedBaseReadingIdentity() != id || !a.activeFirstMemoryGuide() ||
				a.config.ProjectControl == nil || *a.config.ProjectControl != control.Config {
				a.firstMemory.probe = nil
				return
			}
			p.progress, p.failed = result, err != nil
			p.next = time.Now().Add(5 * time.Second)
			if err == nil && result.State == "ready" {
				// The first inbound message can register a project while the
				// completion screen is still open.
				if !a.guideProjectAvailable(result) {
					a.RefreshProjectDirectory()
				}
				p.next = time.Now().Add(30 * time.Second)
			}
		})
	}()
}

func (a *Controller) guideProjectAvailable(p api.FirstMemoryProgress) bool {
	for _, project := range a.config.Projects {
		if project.ID == p.ProjectID && api.SameDataset(project.Dataset, p.DatasetID) {
			return true
		}
	}
	return false
}

func (a *Controller) firstMemoryHint(p api.FirstMemoryProgress) (string, string) {
	switch p.State {
	case "captured":
		return "已采集这条会话。", ""
	case "queued":
		return "已采集这条会话，正在等待提炼。", ""
	case "processing":
		return "正在从这条会话中提炼记忆。", ""
	case "publishing":
		return "正在将提炼结果写入记忆目录。", ""
	case "capture_failed":
		return "这条会话采集失败，可在项目管理中查看原因。", ""
	case "publish_failed":
		return "提炼已完成，记忆目录更新失败。", ""
	case "failed":
		return "这条会话提炼失败，可在项目管理中查看原因。", ""
	case "no_memory":
		return "这条会话已处理，尚未生成可查看的记忆。", ""
	case "unknown":
		return "这条会话的提炼结果待核对。", ""
	case "ready":
		return "第一条记忆已生成", ""
	}
	s := &a.integrations
	if s.ConnectionsError != "" {
		return "暂时无法读取 Agent 接入状态。", "重新检测"
	}
	rows := s.Connections.Connections
	if a.initialSetup {
		rows = a.onboardingConnectionRows()
	}
	verified := false
	var attention string
	for _, row := range rows {
		status, _ := a.onboardingConnectionStatus(row)
		if status == "待新会话" {
			if row.Kind == "trae_ide" && row.Capture != nil && row.Capture.State == "needs_permission" {
				return onboardingTraePermission, ""
			}
			return onboardingRestartHint(row.Kind), ""
		}
		switch status {
		case "待核对", "待修复", "待信任 Hooks":
			attention = connectionName(row.Kind) + " 的接入配置需要检查。"
		}
		if status == "已生效" {
			verified = true
		}
	}
	if verified {
		return "已收到新会话，正在等待第一条采集记录。", ""
	}
	if attention != "" {
		return attention, "检查 Agent 接入"
	}
	if !s.ConnectionsLoaded && !(a.initialSetup && a.skipsOnboardingConnections()) {
		return "正在核对 Agent 接入状态…", ""
	}
	return "接入 Agent 后即可采集项目会话。", "接入第一个 Agent"
}

func (a *Controller) openFirstMemory(p api.FirstMemoryProgress, source bool) {
	if a.host.Router == nil || !a.guideProjectAvailable(p) {
		a.firstMemory.message = "暂时无法打开，请重新核对项目。"
		a.RefreshProjectDirectory()
		return
	}
	target := shell.ItemTarget{ProjectID: p.ProjectID, DatasetID: p.DatasetID, Kind: "知识", ItemID: p.DocID, SourceDocument: p.DocID}
	if source {
		target = shell.ItemTarget{ProjectID: p.ProjectID, DatasetID: p.DatasetID, Kind: "会话", ItemID: p.SessionID,
			ArchiveSession: true, AgentID: p.AgentID, UserID: p.UserID}
	}
	target.FromOverview = true
	if err := a.host.Router.OpenItem(target); err != nil {
		a.firstMemory.message = "这条记录暂时无法打开，请重新核对。"
		return
	}
	if a.initialSetup {
		a.initialSetup = false
		a.Start()
	}
}

func (a *Controller) ViewFirstMemoryGuide(c *ui.Context) {
	active := a.activeFirstMemoryGuide()
	done := a.initialSetup && a.onboardingPage() == onboardingDone
	if !active && !done {
		return
	}
	g := &a.firstMemory
	var p api.FirstMemoryProgress
	if active {
		a.pollFirstMemory(c)
		p = g.probe.progress
		if a.integrations.hasPendingAgentReceipts() {
			a.refreshAgentReceiptsIfDue(time.Now())
		}
	}
	hint, action := a.firstMemoryHint(p)
	if active && g.probe.failed {
		hint, action = "暂时无法读取首条记忆进度。", ""
	}
	tok := a.tokens()
	ui.Row(c.Key("first-memory-guide")).FillWidth().AlignItems(ui.Center).Padding(sp2, sp3).Gap(sp2).Radius(radius).Background(tok.AccentSofter).Children(func() {
		kitui.Text(c, tok, hint, kitui.RoleMeta).TextColor(tok.Text2).Grow(1).MinWidth(0)
		if action == "重新检测" {
			kitui.SmallButton(c, tok, action, kitui.IconRefresh, a.RefreshConnections).Disabled(a.integrations.Loading || a.integrations.Busy)
		} else if action != "" {
			kitui.SmallButton(c, tok, action, nil, func() {
				if a.initialSetup {
					a.finishOnboarding()
				}
				if a.host.Router != nil {
					a.host.Router.NavigateSettings("Agent 连接")
				}
			})
		}
		if p.State == "ready" && p.DocID != "" {
			kitui.SmallButton(c, tok, "查看记忆", nil, func() { a.openFirstMemory(p, false) })
			kitui.SmallButton(c, tok, "查看来源会话", nil, func() { a.openFirstMemory(p, true) })
		}
		if !done && active {
			kitui.GhostButton(c, tok, "收起引导", nil, func() {
				if err := bootstrap.DismissFirstMemoryGuide(g.path, g.since); err != nil {
					g.message = "无法保存引导状态，请重试。"
					return
				}
				a.firstMemory = firstMemoryGuide{}
			})
		}
	})
	if g.message != "" {
		kitui.Text(c, tok, g.message, kitui.RoleMeta)
	}
}
