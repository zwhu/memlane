package settings

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/api"
	"github.com/zwhu/memlane/app/shell"
	"github.com/zwhu/memlane/internal/bootstrap"
	"github.com/zwhu/memlane/internal/controlplane"
	kitui "github.com/zwhu/memlane/kit/ui"
)

const onboardingTraePermission = "在 TRAE CN「设置 → Hooks → 全局」打开开关并确认安全提示。"

var onboardingMoreIcon = kitui.IconSVG(`<path stroke-width="2.6" d="M4 10h.01M10 10h.01M16 10h.01"/>`)

type onboardingConnectionState struct {
	Skipped                 map[string]bool
	PreviewOpen             map[string]bool
	displayedLegacyPreviews map[string]controlplane.ConnectionPreview
	Writing                 string
	StopBatch               bool
	BatchRunning            bool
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

// --- Agent selection step ---

func onboardingSelectionPath(path string) (string, error) {
	if path != "" {
		return path, nil
	}
	return bootstrap.DefaultRuntimeConfig()
}

func (a *Controller) refreshLocalHosts() {
	s := &a.environment
	if s.HostsLoading || !a.canDispatch() {
		return
	}
	s.HostsLoading = true
	s.HostDetectGen++
	gen, detect := s.HostDetectGen, a.detectLocalHosts
	if detect == nil {
		detect = bootstrap.DetectLocalHosts
	}
	configPath, root, loadSelection := a.config.ConfigFile, os.Getenv("MEMLANE_BOOTSTRAP_ROOT"), !s.HostsLoaded && !s.SelectedAgentsExplicit
	go func() {
		hosts := detect(bootstrap.HostDetectOptions{BetaPrimaryOnly: true})
		var saved bootstrap.Selections
		var err error
		if loadSelection {
			if path, e := onboardingSelectionPath(configPath); e == nil {
				saved, err = bootstrap.LoadSelections(root, path)
			} else {
				err = e
			}
		}
		a.dispatch(func() {
			if s.HostDetectGen != gen {
				return
			}
			s.Hosts, s.HostsLoading, s.HostsLoaded = hosts, false, true
			if !s.SelectedAgentsExplicit {
				if loadSelection && err == nil && (saved.SelectedAgentsConfigured || len(saved.SelectedAgents) > 0) {
					s.SelectedAgents, s.SelectedAgentsExplicit = bootstrap.NormalizeSelectedAgents(saved.SelectedAgents), true
				} else if err != nil && !errors.Is(err, os.ErrNotExist) {
					s.Message = "无法读取已保存的 Agent 选择，请核对后重试。"
				}
			}
			if a.initialSetup && s.InitialStep == 3 && s.RuntimeStarted {
				a.integrations.PinnedAgentKinds = s.SelectedAgents
				a.preloadPinnedConnectionPreviews()
			}
		})
	}()
}

func (a *Controller) toggleSelectedAgent(kind string) {
	s := &a.environment
	selected := slices.Clone(s.SelectedAgents)
	if i := slices.Index(selected, kind); i >= 0 {
		selected = slices.Delete(selected, i, i+1)
	} else {
		selected = append(selected, kind)
	}
	s.SelectedAgents = bootstrap.NormalizeSelectedAgents(selected)
	a.saveSelectedAgentsAsync()
}

func (a *Controller) saveSelectedAgentsAsync() {
	s := &a.environment
	s.SelectedAgentsExplicit = true
	if !a.canDispatch() {
		return
	}
	if s.selectedAgentsSaving {
		s.selectedAgentsDirty = true
		return
	}
	s.selectedAgentsSaving = true
	selected, configPath, root := slices.Clone(s.SelectedAgents), a.config.ConfigFile, os.Getenv("MEMLANE_BOOTSTRAP_ROOT")
	go func() {
		path, err := onboardingSelectionPath(configPath)
		if err == nil {
			err = bootstrap.SaveSelectedAgents(root, path, selected)
		}
		a.dispatch(func() {
			s.selectedAgentsSaving = false
			defer a.advanceFirstRuntimeStartup()
			if s.selectedAgentsDirty {
				s.selectedAgentsDirty = false
				a.saveSelectedAgentsAsync()
				return
			}
			if err != nil {
				s.Message = "未能保存 Agent 选择，请重试。"
			}
		})
	}()
}

func (s *EnvironmentSetupState) detectedOnboardingHosts() []bootstrap.DetectedHost {
	var detected []bootstrap.DetectedHost
	for _, h := range s.Hosts {
		if h.BetaPrimary && h.Detected {
			detected = append(detected, h)
		}
	}
	return detected
}

func (a *Controller) initialSelectAgentStep(c *ui.Context) {
	tok, s := a.tokens(), &a.environment
	hosts := s.detectedOnboardingHosts()
	if s.HostsLoaded && len(hosts) == 0 {
		onboardingHeading(tok, c, "还没有检测到支持的 Agent", "安装下面任一 Agent 后点「重新检测」；也可以稍后到「设置 › Agent 连接」接入。")
		kitui.Group(c, tok, "Memlane 支持的 Agent", "", func() {
			kitui.GhostButton(c, tok, "重新检测", kitui.IconRefresh, a.refreshLocalHosts).Disabled(s.HostsLoading)
		}, func() { a.onboardingSupportRows(c) })
		return
	}
	onboardingHeading(tok, c, "从哪些 Agent 采集对话？", "选择后，你可以查看并确认要修改的配置。")
	summary := "本机已检测到…"
	if s.HostsLoaded {
		summary = fmt.Sprintf("本机已检测到 %d 个", len(hosts))
	}
	ui.Column(c).FillWidth().Gap(sp2).Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Height(28).BorderWidth(0, 0, 1, 0).BorderColor(tok.Border).Children(func() {
			ui.Text(c, summary).FontSize(fsCaption).TextColor(tok.Text3).FontWeight(600).Grow(1)
			kitui.GhostButton(c, tok, "重新检测", kitui.IconRefresh, a.refreshLocalHosts).Disabled(s.HostsLoading)
		})
		if !s.HostsLoaded {
			for range 2 {
				ui.Row(c).FillWidth().Gap(sp2).Children(func() {
					for range 2 {
						ui.Row(c).Grow(1).Height(60).Gap(sp3).Padding(sp3).AlignItems(ui.Center).Border(1, tok.Border).Radius(8).Children(func() {
							kitui.SkeletonBar(c, tok, 28, 28, 7)
							ui.Column(c).Gap(sp2).Children(func() { kitui.SkeletonBar(c, tok, 100, 10, 4); kitui.SkeletonBar(c, tok, 70, 8, 4) })
						})
					}
				})
			}
			return
		}
		for i := 0; i < len(hosts); i += 2 {
			ui.Row(c).FillWidth().Gap(sp2).Children(func() {
				a.onboardingAgentCard(c, hosts[i])
				if i+1 < len(hosts) {
					a.onboardingAgentCard(c, hosts[i+1])
				}
			})
		}
	})
	if s.HostsLoaded {
		selected := 0
		for _, h := range hosts {
			if slices.Contains(s.SelectedAgents, h.Kind) {
				selected++
			}
		}
		if selected > 0 {
			ui.Row(c).Gap(sp2).AlignItems(ui.Center).Children(func() {
				ui.Icon(c, kitui.IconCheck).FontSize(13).TextColor(tok.OK)
				ui.Text(c, fmt.Sprintf("已选 %d 个", selected)).FontSize(fsFootnote).TextColor(tok.Text2)
			})
		} else {
			kitui.Text(c, tok, "不选也可以继续，之后在「设置 › Agent 连接」里接入", kitui.RoleMeta)
		}
	}
	ui.Row(c).Gap(4).AlignItems(ui.Center).Children(func() {
		kitui.Text(c, tok, "没找到你的 Agent？", kitui.RoleMeta)
		kitui.GhostButton(c, tok, "查看支持列表", nil, func() { a.onboarding.support = true })
	})
	if s.Message != "" {
		kitui.Text(c, tok, s.Message, kitui.RoleMeta)
	}
}

func (a *Controller) onboardingAgentCard(c *ui.Context, host bootstrap.DetectedHost) {
	tok := a.tokens()
	selected := slices.Contains(a.environment.SelectedAgents, host.Kind)
	bg, rim := tok.Bg, tok.Border
	if selected {
		bg, rim = tok.AccentSofter, tok.Accent
	}
	card := ui.ButtonBase(c.Key(host.Kind)).Role(ui.RoleCheckBox).Label("选择 "+host.DisplayName).Checked(selected).
		Width((onboardingWidth-sp2)/2).MinHeight(60).Radius(8).Border(1, rim).Padding(sp3).Gap(sp3).
		AlignItems(ui.Center).Justify(ui.Start).Cursor(ui.CursorPointer).OnClick(func() { a.toggleSelectedAgent(host.Kind) })
	card.Background(kitui.HoverColor(card, "agent-card", bg, tok.Hover))
	kitui.ButtonPress(card, 0.99)
	card.Children(func() {
		ui.Image(c, agentOriginalIcon(host.Kind)).Size(28, 28).Shrink(0).Fit(ui.Contain)
		ui.Column(c).Grow(1).MinWidth(0).Gap(4).Children(func() {
			ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
				kitui.Text(c, tok, host.DisplayName, kitui.RoleBody).FontWeight(600).SingleLine()
				if host.Version != "" {
					ui.Text(c, host.Version).Font(kitui.FontMono).FontSize(fsCaption).TextColor(tok.Text3).SingleLine()
				}
			})
			capability := "自动采集与召回"
			if host.SupportsProcessingCLI && host.Executable != "" {
				capability = "也可用于提炼记忆"
			}
			ui.Text(c, capability).FontSize(fsCaption).TextColor(tok.Text3).SingleLine()
		})
		onboardingSelectionCheck(tok, c.Key(selected), selected, 4)
	})
}

func (a *Controller) onboardingSupportRows(c *ui.Context) {
	tok := a.tokens()
	for _, host := range a.environment.Hosts {
		if !host.BetaPrimary {
			continue
		}
		desc := "自动采集与召回"
		if host.SupportsProcessingCLI {
			desc += " · 也可用于提炼记忆"
		}
		kitui.Row(c, tok, kitui.RowOptions{
			Key: "supported-" + host.Kind, Title: host.DisplayName, Desc: desc,
			Leading: func() { ui.Image(c, agentOriginalIcon(host.Kind)).Size(22, 22).Fit(ui.Contain) },
			DescExtra: func() {
				if !host.Detected && host.InstallCommand != "" {
					ui.Text(c, host.InstallCommand).Font(kitui.FontMono).FontSize(fsCaption).TextColor(tok.Text3)
				}
			},
			Control: func() {
				switch {
				case host.Detected:
					kitui.Badge(c, tok, "已检测到", "ok")
				case host.InstallCommand != "":
					kitui.SmallButton(c, tok, "复制安装命令", kitui.IconCopy, func() {
						c.WriteClipboard(host.InstallCommand)
						a.showOnboardingToast("已复制 " + host.DisplayName + " 安装命令")
					}).Label("复制安装命令 " + host.DisplayName)
				case host.DocsURL != "":
					kitui.SmallButton(c, tok, "下载 "+host.DisplayName, nil, func() {
						if a.host.OpenExternalURL == nil {
							c.OpenURL(host.DocsURL)
						} else if err := a.host.OpenExternalURL(host.DocsURL); err != nil {
							a.showOnboardingToast(bootstrap.RedactInstallerText(err.Error()))
						}
					})
				}
			},
		})
	}
}

func (a *Controller) onboardingSupportDialog(c *ui.Context) {
	tok := a.tokens()
	kitui.Dialog(c, tok, &a.onboarding.support, kitui.DialogOptions{
		Key: "onboarding-support-list", Title: "Memlane 支持的 Agent", Width: kitui.DialogSmall, ScrollBody: true,
		Hint: "安装完成后回到这里点「重新检测」", CancelText: "关闭", ConfirmText: "重新检测",
		ConfirmDisabled: a.environment.HostsLoading, OnConfirm: a.refreshLocalHosts,
		Body: func() {
			kitui.Text(c, tok, "公测阶段重点支持以下 Agent。检测依据是本机能找到对应程序（命令行工具或 /Applications 中的应用）。", kitui.RoleMeta)
			a.onboardingSupportRows(c)
		},
	})
}

// --- Connection batch & row UI ---

func (a *Controller) onboardingConnectionRows() []AgentConnection {
	rows := make([]AgentConnection, 0, len(a.environment.SelectedAgents))
	for _, kind := range a.environment.SelectedAgents {
		if i := slices.IndexFunc(a.integrations.Connections.Connections, func(r AgentConnection) bool { return r.Kind == kind }); i >= 0 {
			rows = append(rows, a.integrations.Connections.Connections[i])
		} else {
			rows = append(rows, AgentConnection{Kind: kind})
		}
	}
	return rows
}

func (a *Controller) onboardingConnectionStatus(row AgentConnection) (string, string) {
	s := &a.integrations
	needsAttention := s.pendingConnection(row.ID) != nil || connectionNeedsReview(row) ||
		needsHookRepair(row) || needsHookTrust(row) || s.ConnectionPreviews[row.ID].NeedsHookRepair
	switch {
	case row.ID != "" && a.onboardingConnection.Writing == row.ID:
		return "写入中", "accent"
	case !needsAttention && captureVerifiedHealthy(row):
		return "已生效", "ok"
	case !needsAttention && (row.Status == "configured_pending_new_session" || row.Status == "environment_receipt_unconfirmed"):
		return "待新会话", "accent"
	case a.onboardingConnection.Skipped[row.Kind]:
		return "已跳过", "plain"
	case s.pendingConnection(row.ID) != nil, connectionNeedsReview(row):
		return "待核对", "warn"
	case needsHookRepair(row), s.ConnectionPreviews[row.ID].NeedsHookRepair:
		return "待修复", "warn"
	case needsHookTrust(row):
		return "待信任 Hooks", "warn"
	default:
		return "待接入", ""
	}
}

func (a *Controller) onboardingConnectionPreview(row AgentConnection) (controlplane.ConnectionPreview, bool) {
	s := &a.integrations
	p, ok := s.ConnectionPreviews[row.ID]
	eligible := row.ID != "" && p.InstanceID == row.ID && p.Kind == row.Kind && p.Target != "" && p.OK &&
		!p.NeedsHookRepair && len(p.Blockers) == 0 && len(p.BlockerDetails) == 0 &&
		!needsHookRepair(row) && !needsHookTrust(row) && !connectionNeedsReview(row) && s.pendingConnection(row.ID) == nil &&
		(connectionActionAllowed(row, "prepare") || row.Status == "prepared") && previewEligibleForConfirm(p)
	return p, ok && eligible
}

func (a *Controller) acceptConnectionsDirectory(directory ConnectionsDirectory) {
	s := &a.integrations
	s.Connections = directory
	for _, row := range directory.Connections {
		needsAttention := s.pendingConnection(row.ID) != nil || connectionNeedsReview(row) ||
			needsHookRepair(row) || needsHookTrust(row) || s.ConnectionPreviews[row.ID].NeedsHookRepair
		if !needsAttention && (captureVerifiedHealthy(row) || row.Status == "configured_pending_new_session" || row.Status == "environment_receipt_unconfirmed") {
			delete(a.onboardingConnection.Skipped, row.Kind)
		}
	}
}

func (s *onboardingConnectionState) previewNeedsDisplay(p controlplane.ConnectionPreview) bool {
	shown, ok := s.displayedLegacyPreviews[p.InstanceID]
	return len(p.DisabledPlugins) != 0 && (!ok || !sameReviewedOnboardingPreview(shown, p))
}

func (a *Controller) onboardingConnectionBatch(rows []AgentConnection) (int, []controlplane.ConnectionPreview) {
	pending, unseen := 0, false
	var previews []controlplane.ConnectionPreview
	for _, row := range rows {
		if label, _ := a.onboardingConnectionStatus(row); label == "已跳过" || label == "已生效" || label == "待新会话" {
			continue
		}
		pending++
		if p, eligible := a.onboardingConnectionPreview(row); eligible {
			if a.onboardingConnection.previewNeedsDisplay(p) {
				unseen = true
			}
			if p.Kind != "opencode" && p.EffectiveProposedSHA() != "" {
				previews = append(previews, p)
			}
		}
	}
	if unseen {
		return pending, nil
	}
	return pending, previews
}

func (a *Controller) onboardingConnectionBusy() bool {
	s := &a.environment
	return !s.RuntimeStarted || s.staleRuntimeOwner() || s.Busy || s.RestartingStaleDaemon || a.integrations.Loading || a.integrations.Busy
}

func (a *Controller) onboardingConnectAction() (string, bool, func()) {
	rows := a.onboardingConnectionRows()
	pending, previews := a.onboardingConnectionBatch(rows)
	busy := a.onboardingConnectionBusy() || a.environment.HostsLoading || (len(rows) > 0 && !a.integrations.ConnectionsLoaded && !a.integrations.Loaded)
	if a.onboardingConnection.BatchRunning || a.onboardingConnection.Writing != "" {
		return "接入中…", true, nil
	}
	if pending == 0 {
		return "返回首页", busy, func() { a.navigateOnboarding(onboardingEnv) }
	}
	if len(previews) == 0 {
		return "继续", true, nil
	}
	label := "接入其余"
	if len(rows) == len(previews) {
		label = "全部接入"
	}
	return fmt.Sprintf("%s（%d）", label, len(previews)), busy, func() { a.runOnboardingConnectionBatch() }
}

func (a *Controller) onboardingConnectHint() string {
	pending, previews := a.onboardingConnectionBatch(a.onboardingConnectionRows())
	if len(previews) > 0 || a.onboardingConnection.BatchRunning {
		return "写入前会自动备份原配置文件"
	}
	if pending != 0 && !a.onboardingConnectionBusy() {
		return "请在对应行处理待确认项，也可以稍后接入"
	}
	return ""
}

func (a *Controller) canDeferOnboardingConnections() bool {
	pending, _ := a.onboardingConnectionBatch(a.onboardingConnectionRows())
	return pending != 0 && !a.onboardingConnectionBusy()
}

func (a *Controller) skipOnboardingConnection(kind string) {
	if a.onboardingConnectionBusy() {
		return
	}
	if a.onboardingConnection.Skipped == nil {
		a.onboardingConnection.Skipped = map[string]bool{}
	}
	a.onboardingConnection.Skipped[kind] = true
}

func (a *Controller) deferOnboardingConnections() {
	if !a.canDeferOnboardingConnections() {
		return
	}
	for _, row := range a.onboardingConnectionRows() {
		if status, _ := a.onboardingConnectionStatus(row); status != "已生效" && status != "待新会话" {
			a.skipOnboardingConnection(row.Kind)
		}
	}
	a.navigateOnboarding(onboardingEnv)
}

func sameReviewedOnboardingPreview(prev, cur controlplane.ConnectionPreview) bool {
	eqBool := func(a, b *bool) bool { return (a == nil && b == nil) || (a != nil && b != nil && *a == *b) }
	return cur.OK && !cur.NeedsHookRepair && len(cur.Blockers) == 0 && len(cur.BlockerDetails) == 0 &&
		cur.InstanceID == prev.InstanceID && cur.Kind == prev.Kind && cur.Status == prev.Status &&
		cur.Target == prev.Target && cur.BaselineSHA256 == prev.BaselineSHA256 && cur.PlanDigest == prev.PlanDigest &&
		cur.EffectiveProposedSHA() == prev.EffectiveProposedSHA() && cur.Summary == prev.Summary && cur.DiffSummary == prev.DiffSummary &&
		cur.BackupPlan == prev.BackupPlan && cur.EnabledPlugin == prev.EnabledPlugin &&
		eqBool(cur.RequiresReload, prev.RequiresReload) && eqBool(cur.RequiresHostTrust, prev.RequiresHostTrust) &&
		eqBool(cur.PreserveOtherPlugins, prev.PreserveOtherPlugins) && slices.Equal(cur.DisabledPlugins, prev.DisabledPlugins)
}

func refreshReviewedOnboardingPreview(ctx context.Context, client ProjectControlClient, reviewed controlplane.ConnectionPreview) (controlplane.ConnectionPreview, error) {
	current, err := client.controlPlaneClient().PreviewConnection(ctx, reviewed.InstanceID)
	if err == nil && !sameReviewedOnboardingPreview(reviewed, current) {
		err = fmt.Errorf("%s 的配置变更预览已更新，请重新核对", connectionName(reviewed.Kind))
	}
	return current, err
}

func (a *Controller) runOnboardingConnectionBatch() {
	client, ok := a.accessClient()
	if !ok || !a.canDispatch() || a.onboardingConnectionBusy() {
		return
	}
	_, previews := a.onboardingConnectionBatch(a.onboardingConnectionRows())
	if len(previews) == 0 {
		return
	}
	s, flow := &a.integrations, &a.onboardingConnection
	s.Busy, s.Error, s.Message, flow.BatchRunning, flow.StopBatch = true, "", "", true, false
	a.runNextOnboardingConnection(client, a.generationOperationsDir(), previews, 0)
}

func (a *Controller) runNextOnboardingConnection(client ProjectControlClient, root string, previews []controlplane.ConnectionPreview, completed int) {
	s, flow := &a.integrations, &a.onboardingConnection
	if len(previews) == 0 || flow.StopBatch {
		flow.BatchRunning, flow.Writing, s.Busy = false, "", false
		if completed > 0 {
			a.showOnboardingToast(fmt.Sprintf("已接入 %d 个 Agent，原配置已备份", completed))
		}
		a.RefreshProjectDirectory()
		return
	}
	previous := previews[0]
	flow.Writing = previous.InstanceID
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
		defer cancel()
		current, err := client.controlPlaneClient().PreviewConnection(ctx, previous.InstanceID)
		if err == nil && !sameReviewedOnboardingPreview(previous, current) {
			err = fmt.Errorf("%s 的配置变更预览已更新，请重新核对", connectionName(previous.Kind))
		}
		var latestPreview *controlplane.ConnectionPreview
		if current.InstanceID == previous.InstanceID {
			latestPreview = &current
		}
		if err == nil {
			_, refreshed, applyErr := applyReviewedConnection(ctx, client, root, current)
			err = applyErr
			if refreshed != nil {
				latestPreview = refreshed
			}
		}
		pending, journalErr := loadGenerationOperationsFromDir(root)
		readCtx, endRead := context.WithTimeout(context.Background(), 20*time.Second)
		defer endRead()
		var directory ConnectionsDirectory
		readErr := client.request(readCtx, http.MethodGet, "/v1/connections", nil, &directory)
		if err == nil && readErr == nil && !slices.ContainsFunc(directory.Connections, func(r AgentConnection) bool {
			return r.ID == previous.InstanceID && (r.Status == "configured_pending_new_session" || r.Status == "environment_receipt_unconfirmed")
		}) {
			err = fmt.Errorf("%s 的接入结果尚未确认，请重新检测", connectionName(previous.Kind))
		}
		a.dispatch(func() {
			if readErr == nil {
				a.acceptConnectionsDirectory(directory)
			}
			if journalErr == nil {
				s.PendingOperations = pending
			} else {
				journalErr = fmt.Errorf("无法读取待核对操作，请重新检测连接")
			}
			if latestPreview != nil {
				s.ConnectionPreviews[previous.InstanceID] = *latestPreview
			}
			for _, opErr := range []error{journalErr, err, readErr} {
				if opErr != nil {
					flow.StopBatch, s.Error = true, bootstrap.RedactInstallerText(ControlUserError(opErr))
					if flow.PreviewOpen == nil {
						flow.PreviewOpen = map[string]bool{}
					}
					flow.PreviewOpen[previous.InstanceID] = true
					break
				}
			}
			if journalErr == nil && err == nil && readErr == nil {
				completed++
			}
			a.runNextOnboardingConnection(client, root, previews[1:], completed)
		})
	}()
}

func onboardingRestartHint(kind string) string {
	return fmt.Sprintf("重新启动 %s，在项目里新建会话并发一条消息。", connectionName(kind))
}

func (a *Controller) onboardingConnect(c *ui.Context) {
	tok, s := a.tokens(), &a.integrations
	if !a.windowIsHidden() && !a.windowIsInactive() && s.hasPendingAgentReceipts() {
		c.After(2 * time.Second)
		a.refreshAgentReceiptsIfDue(time.Now())
	}
	rows := a.onboardingConnectionRows()
	if len(rows) == 0 {
		if a.environment.HostsLoading {
			onboardingHeading(tok, c, "接入 Agent", "正在读取 Agent 选择…")
			kitui.Spinner(c, tok)
			return
		}
		onboardingHeading(tok, c, "接入 Agent", "当前未选择 Agent。")
		ui.Row(c).FillWidth().Padding(sp4).Gap(sp3).Radius(8).Background(tok.Fill1).AlignItems(ui.Center).Children(func() {
			ui.Image(c, kitui.IconSettings).Size(32, 32).TextColor(tok.Accent)
			ui.Column(c).Grow(1).MinWidth(0).Gap(4).Children(func() {
				kitui.Text(c, tok, "暂不接入也可以", kitui.RoleBody).FontWeight(600)
				kitui.Text(c, tok, "记忆提炼仍可先配置好。之后在「设置 › Agent 连接」随时接入。", kitui.RoleMeta)
			})
			kitui.SmallButton(c, tok, "返回选择", nil, func() { a.navigateOnboarding(onboardingAgents) }).Disabled(a.onboardingConnectionBusy())
		})
		return
	}
	ui.Column(c).FillWidth().Gap(sp1).Children(func() {
		kitui.Text(c, tok, "第 3 步，共 4 步", kitui.RoleMeta).FontSize(fsCaption)
		ui.Row(c).FillWidth().AlignItems(ui.Center).Children(func() {
			setupHeading(tok, c, "接入你选择的 Agent")
			ui.Spacer(c)
			kitui.GhostButton(c, tok, "调整选择", nil, func() { a.navigateOnboarding(onboardingAgents) }).Disabled(a.onboardingConnectionBusy())
		})
		setupDescription(tok, c, "Memlane 会在这些 Agent 的配置里加入记忆采集与召回入口。只改动下面列出的文件，改动前自动备份。")
	})
	if s.Error != "" {
		kitui.Text(c, tok, bootstrap.RedactInstallerText(s.Error), kitui.RoleMeta).TextColor(tok.Danger)
	}
	kitui.Group(c, tok, fmt.Sprintf("%d 个 Agent", len(rows)), "", func() {
		if a.onboardingConnection.BatchRunning {
			kitui.SmallButton(c, tok, "停止接入", nil, func() { a.onboardingConnection.StopBatch = true }).Disabled(a.onboardingConnection.StopBatch)
		}
	}, func() {
		for _, row := range rows {
			a.onboardingConnectRow(c, row)
		}
	})
}

func (a *Controller) onboardingConnectRow(c *ui.Context, row AgentConnection) {
	tok, s := a.tokens(), &a.integrations
	name, preview, previewPresent := connectionName(row.Kind), s.ConnectionPreviews[row.ID], false
	preview, previewPresent = s.ConnectionPreviews[row.ID]
	status, tone := a.onboardingConnectionStatus(row)
	path := bootstrap.RedactInstallerText(preview.Target)
	switch {
	case status == "写入中":
		path = "正在写入接入配置并备份原文件…"
	case path != "" && status != "待接入":
		path = "配置文件 " + path
	case path != "":
		path = "将写入 " + path
	case status == "待信任 Hooks" && row.Profile != "":
		path = "配置目录 " + bootstrap.RedactInstallerText(compactHomePath(row.Profile))
	case status != "已跳过":
		path = "配置文件尚未确认"
		if s.Busy || s.Loading {
			path = "正在核对配置文件…"
		}
	}
	version := firstNonEmptyText(row.HostVersion, s.HostVersions[row.Kind])
	locked := a.onboardingConnectionBusy()
	ui.Column(c.Key("onboarding-connect-item-" + row.Kind)).FillWidth().Gap(0).Children(func() {
		kitui.Row(c, tok, kitui.RowOptions{
			Key: "onboarding-connect-" + row.Kind, Title: name, Desc: path, DescMono: true, Tooltip: path,
			TitleExtra: func() {
				if version != "" {
					kitui.Text(c, tok, version, kitui.RoleMeta).Font(kitui.FontMono).Label(name + " 版本：" + version).SingleLine()
				}
			},
			Leading: func() {
				logo := agentLogo(tok, c, agentOriginalIcon(row.Kind), 22)
				if status == "已跳过" {
					logo.Opacity(0.5)
				}
			},
			DescExtra: func() {
				note := map[string]string{"待新会话": onboardingRestartHint(row.Kind), "已生效": "已收到新会话", "已跳过": "之后可在「设置 › Agent 连接」接入"}[status]
				if status == "待新会话" && row.Status == "environment_receipt_unconfirmed" {
					kitui.Text(c, tok, "已检测到会话，等待确认使用了此配置目录", kitui.RoleMeta)
				}
				if note != "" || previewPresent {
					ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(sp2).Children(func() {
						if note != "" {
							kitui.Text(c, tok, note, kitui.RoleMeta).TextColor(tok.Text2).Grow(1).MinWidth(0)
						}
						if previewPresent {
							label := "查看变更预览"
							if a.onboardingConnection.PreviewOpen[row.ID] || a.onboardingConnection.previewNeedsDisplay(preview) {
								label = "收起变更预览"
							}
							kitui.TextButton(c, tok, label, func() {
								if a.onboardingConnection.PreviewOpen == nil {
									a.onboardingConnection.PreviewOpen = map[string]bool{}
								}
								a.onboardingConnection.PreviewOpen[row.ID] = !a.onboardingConnection.PreviewOpen[row.ID]
							}).Label(label + "：" + name).Shrink(0)
						}
					})
				}
				if status == "待新会话" && row.Kind == "trae_ide" {
					kitui.Text(c, tok, onboardingTraePermission, kitui.RoleMeta).TextColor(tok.Warning)
				}
			},
			Control: func() {
				switch tone {
				case "ok":
					ui.Row(c).Height(20).Padding(0, sp2).Gap(4).Radius(10).Background(tok.OK.Alpha(0.14)).Shrink(0).AlignItems(ui.Center).Children(func() {
						ui.Icon(c, kitui.IconCheck).FontSize(11).TextColor(tok.OK)
						kitui.Text(c, tok, status, kitui.RoleMeta).FontSize(fsCaption).TextColor(tok.OK).SingleLine()
					})
				case "plain":
					kitui.Text(c, tok, status, kitui.RoleMeta).FontSize(fsCaption).SingleLine().Shrink(0)
				default:
					kitui.Badge(c, tok, status, tone).Radius(10)
				}
				btn := ui.ButtonBase(c.Key("onboarding-connect-menu-"+row.Kind)).Label(name+" 更多操作").Size(26, 26).
					Radius(radius).BorderWidth(0).AlignItems(ui.Center).Justify(ui.Center).Disabled(locked)
				btn.Background(kitui.HoverColor(btn, "onboarding-connect-menu-bg", ui.Transparent, tok.Hover))
				btn.Children(func() { ui.Icon(c, onboardingMoreIcon).FontSize(14).TextColor(tok.Text3) })
				btn.PopoverMenuButton(func(m *ui.Menu) { a.onboardingConnectionMenu(m, row, status) })
			},
		})
		ui.Column(c.Key("onboarding-connect-details-"+row.Kind)).FillWidth().Padding(0, sp4, 0, sp4+36).Gap(sp1).Children(func() {
			a.onboardingConnectionRowDetails(c, row, preview, status)
		})
	})
}

func (a *Controller) onboardingConnectionMenu(m *ui.Menu, row AgentConnection, status string) {
	p, eligible := a.onboardingConnectionPreview(row)
	kitui.BuildMenu(m, []kitui.MenuItem{
		{Label: "只接入这个", Disabled: !eligible || a.onboardingConnection.previewNeedsDisplay(p) || (status != "待接入" && status != "已跳过"), OnSelect: func() { a.confirmOnboardingConnection(row) }},
		{Label: "跳过这个", Disabled: status != "待接入" && status != "待修复" && status != "待核对" && status != "待信任 Hooks", OnSelect: func() { a.skipOnboardingConnection(row.Kind) }},
		{Label: "更换配置目录…", Disabled: row.ID == "" || a.integrations.pendingConnection(row.ID) != nil || (a.host.ChooseProjectFolder == nil && len(row.Environments) == 0), OnSelect: func() {
			if a.host.ChooseProjectFolder != nil {
				if path, err := a.host.ChooseProjectFolder(); err != nil {
					a.showOnboardingToast("无法选择目录：" + bootstrap.RedactInstallerText(err.Error()))
				} else if path != "" {
					a.selectAgentEnvironment(row, path)
				}
				return
			}
			if a.integrations.EnvironmentOpen == nil {
				a.integrations.EnvironmentOpen = map[string]bool{}
			}
			a.integrations.EnvironmentOpen[row.ID] = true
		}},
		{Label: "立即重新检测", OnSelect: func() { a.environment.pinnedPreviewRequested = nil; a.RefreshConnections() }},
	})
}

func (a *Controller) confirmOnboardingConnection(row AgentConnection) {
	p, eligible := a.onboardingConnectionPreview(row)
	if !eligible || a.onboardingConnection.previewNeedsDisplay(p) || a.onboardingConnectionBusy() || (p.Status == "prepared" && p.EffectiveProposedSHA() == "") {
		return
	}
	delete(a.onboardingConnection.Skipped, row.Kind)
	a.startReviewedConnectionMutation(p, true)
}

func (a *Controller) onboardingConnectionRowDetails(c *ui.Context, row AgentConnection, preview controlplane.ConnectionPreview, status string) {
	tok, s, flow := a.tokens(), &a.integrations, &a.onboardingConnection
	locked, pending := a.onboardingConnectionBusy(), s.pendingConnection(row.ID)
	effectiveKind := firstNonEmptyText(row.Kind, preview.Kind)
	traeIDERepair := needsTraeIDEHooksRepair(row) || (preview.NeedsHookRepair && effectiveKind == "trae_ide")
	switch {
	case pending != nil:
		kitui.SmallButton(c, tok, "核对连接", nil, func() { a.reviewConnectionOperation(*pending) }).Disabled(locked).AlignSelf(ui.Start)
		a.pendingConnectionReconcileDetails(c, *pending, row.Kind)
	case connectionNeedsReview(row) && row.Status != "requires_review":
		kitui.SmallButton(c, tok, "核对连接", nil, func() { a.connectAgents("review", []string{row.ID}) }).Disabled(locked).AlignSelf(ui.Start)
	case traeIDERepair:
		if p, ok := s.TraeRepairPreview[row.ID]; ok {
			a.traeHooksRepairDetails(c, row.ID, p, connectionNeedsReview(row))
		} else {
			if row.RepairSummary != "" {
				kitui.Text(c, tok, bootstrap.RedactInstallerText(row.RepairSummary), kitui.RoleMeta).TextColor(tok.Warning)
			}
			kitui.SmallButton(c, tok, "查看 TRAE Hooks 修复预览", nil, func() { a.previewTraeHooksRepair(row.ID) }).Disabled(locked).AlignSelf(ui.Start)
		}
	case needsHookRepair(row), preview.NeedsHookRepair:
		r := row
		r.Kind = effectiveKind
		summary := hookRepairNotice(r)
		if row.RepairSummary == "" && preview.RepairSummary != "" {
			summary = preview.RepairSummary
		}
		if summary != "" {
			kitui.Text(c, tok, bootstrap.RedactInstallerText(summary), kitui.RoleMeta).TextColor(tok.Warning).LineHeight(1.5)
		}
		ui.Row(c).Gap(sp2).AlignItems(ui.Center).Margin(0, 0, sp2, 0).Children(func() {
			if connectionNeedsReview(row) {
				kitui.SmallButton(c, tok, "核对连接", nil, func() { a.connectAgents("review", []string{row.ID}) }).Disabled(locked)
			}
			copyConnectionTroubleshooting(tok, c, effectiveKind)
		})
	case needsHookTrust(row):
		kitui.Text(c, tok, hookTrustSummary(row), kitui.RoleMeta).TextColor(tok.Warning).LineHeight(1.5)
		a.hookTrustStepsCard(c, row, false)
	case connectionNeedsReview(row):
		kitui.SmallButton(c, tok, "核对连接", nil, func() { a.connectAgents("review", []string{row.ID}) }).Disabled(locked).AlignSelf(ui.Start)
	}
	_, eligible := a.onboardingConnectionPreview(row)
	sha := preview.EffectiveProposedSHA()
	manual := eligible && (preview.Kind == "opencode" || sha == "")
	if flow.previewNeedsDisplay(preview) && eligible {
		if flow.PreviewOpen == nil {
			flow.PreviewOpen = map[string]bool{}
		}
		flow.PreviewOpen[row.ID] = true
	}
	if flow.PreviewOpen[row.ID] && preview.InstanceID != "" {
		ui.Column(c).FillWidth().Padding(sp3).Margin(sp2, 0).Gap(sp1).Radius(radius).Background(tok.Fill1).Children(func() {
			if preview.Target != "" {
				kitui.Text(c, tok, bootstrap.RedactInstallerText(preview.Target), kitui.RoleMeta).Font(kitui.FontMono)
			}
			kitui.Text(c, tok, bootstrap.RedactInstallerText(firstNonEmptyText(preview.DiffSummary, preview.Summary, "加入 Memlane 的记忆采集与召回入口")), kitui.RoleMeta)
			if preview.EnabledPlugin != "" {
				kitui.Text(c, tok, "启用 "+bootstrap.RedactInstallerText(preview.EnabledPlugin), kitui.RoleMeta)
			}
			for _, plugin := range preview.DisabledPlugins {
				kitui.Text(c, tok, "将停用旧插件："+bootstrap.RedactInstallerText(plugin), kitui.RoleMeta).TextColor(tok.Warning)
			}
			if preview.RepairSummary != "" {
				kitui.Text(c, tok, bootstrap.RedactInstallerText(preview.RepairSummary), kitui.RoleMeta)
			}
			backup := "写入前自动备份原配置文件"
			if preview.BackupPlan != "" {
				backup = "备份位置 " + bootstrap.RedactInstallerText(preview.BackupPlan)
			}
			kitui.Text(c, tok, backup, kitui.RoleMeta)
			for _, b := range preview.BlockerDetails {
				kitui.Text(c, tok, formatControlConflictMessage(b.Code, b.Phase), kitui.RoleMeta).TextColor(tok.Warning)
			}
			if len(preview.BlockerDetails) == 0 {
				for _, code := range preview.Blockers {
					kitui.Text(c, tok, formatControlConflictMessage(code, ""), kitui.RoleMeta).TextColor(tok.Warning)
				}
			}
		})
		if eligible && len(preview.DisabledPlugins) != 0 {
			if flow.displayedLegacyPreviews == nil {
				flow.displayedLegacyPreviews = map[string]controlplane.ConnectionPreview{}
			}
			flow.displayedLegacyPreviews[row.ID] = preview
		}
	}
	if ((flow.PreviewOpen[row.ID] && eligible) || manual) && (status == "待接入" || status == "已跳过") {
		label := "确认接入"
		if manual && preview.Status != "prepared" {
			kitui.Text(c, tok, "此 Agent 需要在准备配置后再次确认接入。", kitui.RoleMeta)
			label = "准备接入"
		}
		kitui.SmallButton(c, tok, label, nil, func() { a.confirmOnboardingConnection(row) }).Disabled(locked || (preview.Status == "prepared" && sha == "")).AlignSelf(ui.Start).Margin(0, 0, sp2, 0)
	}
	if s.EnvironmentOpen[row.ID] || row.EnvironmentIssue != "" {
		a.agentEnvironmentDetails(c, row)
	}
	if message := s.ItemMessages[row.ID]; message != "" {
		kitui.Text(c, tok, bootstrap.RedactInstallerText(message), kitui.RoleMeta).TextColor(tok.Danger)
	}
	if pending == nil && connectionActionAllowed(row, "allow_capture") {
		if s.CaptureHelpCollapsed == nil {
			s.CaptureHelpCollapsed = map[string]bool{}
		}
		wasCollapsed, hadChoice := s.CaptureHelpCollapsed[row.ID]
		s.CaptureHelpCollapsed[row.ID] = true
		a.captureConnectionDetails(c, row)
		if hadChoice {
			s.CaptureHelpCollapsed[row.ID] = wasCollapsed
		} else {
			delete(s.CaptureHelpCollapsed, row.ID)
		}
		if _, consentOpen := s.CaptureReview[row.ID]; !consentOpen {
			a.capturePermissionButton(c, row, "允许自动采集")
		}
	}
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
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		var result api.FirstMemoryProgress
		apiClient, err := newAppAPIClient(control)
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
			p.progress, p.failed, p.next = result, err != nil, time.Now().Add(5*time.Second)
			if err == nil && result.State == "ready" {
				if !a.guideProjectAvailable(result) {
					a.RefreshProjectDirectory()
				}
				p.next = time.Now().Add(30 * time.Second)
			}
		})
	}()
}

func (a *Controller) guideProjectAvailable(p api.FirstMemoryProgress) bool {
	return slices.ContainsFunc(a.config.Projects, func(proj Project) bool {
		return proj.ID == p.ProjectID && api.SameDataset(proj.Dataset, p.DatasetID)
	})
}

var firstMemoryStateHints = map[string]string{
	"captured":       "已采集这条会话。",
	"queued":         "已采集这条会话，正在等待提炼。",
	"processing":     "正在从这条会话中提炼记忆。",
	"publishing":     "正在将提炼结果写入记忆目录。",
	"capture_failed": "这条会话采集失败，可在项目管理中查看原因。",
	"publish_failed": "提炼已完成，记忆目录更新失败。",
	"failed":         "这条会话提炼失败，可在项目管理中查看原因。",
	"no_memory":      "这条会话已处理，尚未生成可查看的记忆。",
	"unknown":        "这条会话的提炼结果待核对。",
	"ready":          "第一条记忆已生成",
}

func (a *Controller) firstMemoryHint(p api.FirstMemoryProgress) (string, string) {
	if hint, ok := firstMemoryStateHints[p.State]; ok {
		return hint, ""
	}
	s := &a.integrations
	if s.ConnectionsError != "" {
		return "暂时无法读取 Agent 接入状态。", "重新检测"
	}
	rows := s.Connections.Connections
	if a.initialSetup {
		rows = a.onboardingConnectionRows()
	}
	verified, attention := false, ""
	for _, row := range rows {
		status, _ := a.onboardingConnectionStatus(row)
		switch status {
		case "待新会话":
			if row.Kind == "trae_ide" && row.Capture != nil && row.Capture.State == "needs_permission" {
				return onboardingTraePermission, ""
			}
			return onboardingRestartHint(row.Kind), ""
		case "待核对", "待修复", "待信任 Hooks":
			attention = connectionName(row.Kind) + " 的接入配置需要检查。"
		case "已生效":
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
	target := shell.ItemTarget{ProjectID: p.ProjectID, DatasetID: p.DatasetID, Kind: "知识", ItemID: p.DocID, SourceDocument: p.DocID, FromOverview: true}
	if source {
		target = shell.ItemTarget{ProjectID: p.ProjectID, DatasetID: p.DatasetID, Kind: "会话", ItemID: p.SessionID, ArchiveSession: true, AgentID: p.AgentID, UserID: p.UserID, FromOverview: true}
	}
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
	active, done := a.activeFirstMemoryGuide(), a.initialSetup && a.onboardingPage() == onboardingDone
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
