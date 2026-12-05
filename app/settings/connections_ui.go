package settings

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/internal/controlplane"
	kitui "github.com/zwhu/memlane/kit/ui"
)

func compactHomePath(path string) string {
	if path == "" {
		return ""
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		if path == home {
			return "~"
		}
		if strings.HasPrefix(path, home+"/") {
			return "~" + path[len(home):]
		}
	}
	return path
}

func insetMeta(c *ui.Context, tok *kitui.Tokens, text string, color ui.Color, lineHeight float32) {
	ui.Row(c).FillWidth().Padding(0, sp4, sp2, sp4+36).Children(func() {
		t := kitui.Text(c, tok, text, kitui.RoleMeta)
		if color != (ui.Color{}) {
			t.TextColor(color)
		}
		if lineHeight > 0 {
			t.LineHeight(lineHeight)
		}
	})
}

func insetCard(c *ui.Context, tok *kitui.Tokens, key string, gap float32, fn func()) {
	ui.Column(c.Key(key)).FillWidth().Padding(0, sp4, sp3, sp4+36).Children(func() {
		ui.Column(c).FillWidth().Padding(sp3).Gap(gap).Background(tok.Bg).Border(1, tok.Border).Radius(radius).Children(fn)
	})
}

func (a *Controller) agentConnectionSettings(c *ui.Context) {
	ui.Column(c).FillWidth().Gap(0).Children(func() { a.agentConnectionSettingsContent(c) })
}

func (a *Controller) agentConnectionGrid(c *ui.Context, rows []AgentConnection) {
	for _, row := range rows {
		a.agentConnectionRow(c, row)
	}
}

func (a *Controller) agentConnectionSettingsContent(c *ui.Context) {
	tok, s := a.tokens(), &a.integrations
	a.refreshAgentReceiptsIfDue(time.Now())
	title := "Agent 连接"
	if a.initialSetup {
		title = "Agent 接入"
	}
	kitui.Group(c, tok, title, "", func() {
		kitui.SmallButton(c, tok, "重新检测", kitui.IconRefresh, a.RefreshConnections).Disabled(s.Busy || s.Loading)
	}, func() {
		connectionsError := s.ConnectionsError
		if !s.Loaded && connectionsError == "" {
			connectionsError = s.Error
		}
		if connectionsError != "" && len(s.Connections.Connections) == 0 {
			kitui.Row(c, tok, kitui.RowOptions{
				Title:   "连接状态暂时不可用",
				Desc:    connectionsError,
				Control: func() { kitui.SmallButton(c, tok, "重试", kitui.IconRefresh, a.RefreshIntegrations).Disabled(s.Busy || s.Loading) },
			})
		} else if !s.Loaded {
			kitui.SkeletonGroup(c, tok, 3, 2, true, true)
			return
		}
		if s.Selected == nil {
			s.Selected = map[string]bool{}
		}
		var pinned, available, unavailable []AgentConnection
		for _, row := range s.Connections.Connections {
			if !isAgentVisibleInBeta(row, s.pendingConnection(row.ID)) {
				continue
			}
			if slices.Contains(s.PinnedAgentKinds, row.Kind) {
				pinned = append(pinned, row)
			} else if connectionUnavailable(row) && s.pendingConnection(row.ID) == nil {
				unavailable = append(unavailable, row)
			} else {
				available = append(available, row)
			}
		}
		a.agentConnectionGrid(c, append(pinned, available...))
		if len(unavailable) > 0 {
			label, ico := fmt.Sprintf("其他 Agent（%d）", len(unavailable)), kitui.IconChev
			if s.ShowUnavailable {
				label, ico = "收起其他 Agent", kitui.IconDown
			}
			kitui.Row(c, tok, kitui.RowOptions{
				Key: "agents-toggle-unavailable", Title: label, Clickable: true, HideChevron: true,
				Control: func() { ui.Icon(c, ico).FontSize(14).TextColor(tok.Text3).Shrink(0) },
				OnClick: func() { s.ShowUnavailable = !s.ShowUnavailable },
			})
			if s.ShowUnavailable {
				a.agentConnectionGrid(c, unavailable)
			}
		}
		for _, pending := range s.PendingOperations {
			if !pending.IsConnection() || slices.ContainsFunc(s.Connections.Connections, func(r AgentConnection) bool { return r.ID == pending.Profile }) {
				continue
			}
			o := pending
			ui.Column(c.Key("pending-connection-item-" + o.Operation)).FillWidth().Gap(0).Children(func() {
				kitui.Row(c, tok, kitui.RowOptions{
					Key: "pending-connection-" + o.Operation, Title: "Agent 的连接结果尚未确认",
					Leading: func() { agentLogo(tok, c, AgentBrandIconFor("", "Agent"), 16) },
					Control: func() {
						kitui.SmallButton(c, tok, "检查连接", nil, func() { a.reviewConnectionOperation(o) }).Label("检查连接：Agent " + o.Operation).Disabled(s.Busy)
					},
				})
				a.pendingConnectionReconcileDetails(c, o, "")
			})
		}
		if s.Message != "" && s.MessageScope != "generation" {
			ui.Row(c).FillWidth().Padding(sp2, sp4).Children(func() { kitui.Text(c, tok, s.Message, kitui.RoleMeta) })
		}
		if s.Error != "" && (s.Error != connectionsError || len(s.Connections.Connections) != 0) {
			ui.Row(c).FillWidth().Padding(sp2, sp4).Children(func() { kitui.Text(c, tok, s.Error, kitui.RoleMeta).TextColor(tok.Danger) })
		}
	})
}

func agentConnectionBadgeTone(row AgentConnection, pending *generationUIOperation, busy, repair, review bool) string {
	if pending != nil {
		if busy {
			return "accent"
		}
		return "warn"
	}
	if repair || needsHookTrust(row) {
		return "warn"
	}
	if captureVerifiedHealthy(row) {
		return "ok"
	}
	if (row.Capture != nil && row.Capture.State == "check_failed") || row.Status == "check_failed" {
		return "danger"
	}
	if review {
		return "warn"
	}
	switch row.Status {
	case "environment_receipt_unconfirmed", "verification_environment", "environment_ambiguous",
		"environment_missing", "environment_unavailable", "staging_not_complete":
		return "warn"
	}
	if row.Capture != nil {
		switch row.Capture.State {
		case "needs_permission", "needs_hook_trust", "project_disabled", "project_write_denied", "project_pending":
			return "warn"
		}
	}
	return ""
}

func agentConnectionDesc(row AgentConnection, pending *generationUIOperation, repair, review bool) (string, bool) {
	if pending == nil && needsHookTrust(row) {
		return hookTrustSummary(row), false
	}
	compactProfile := compactHomePath(row.Profile)
	if row.Capture != nil && row.Capture.LastSavedAt > 0 {
		saved := "最近采集：" + formatUnixTimeLocal(row.Capture.LastSavedAt)
		if compactProfile != "" {
			return compactProfile + " · " + saved, false
		}
		return saved, false
	}
	if compactProfile != "" {
		return compactProfile, true
	}
	if pending != nil {
		return "上一次连接操作结果尚未确认", false
	}
	if repair {
		return "检测到 Hooks 配置异常，修复后可恢复采集", false
	}
	if review {
		return "连接配置存在变更，请核对当前状态", false
	}
	if row.Status == "registered" {
		if !row.Detected {
			return "已在 Memlane 登记 · 未检测到本机程序", false
		}
		switch row.Kind {
		case "codex", "pi", "traex", "antigravity":
			return "已在 Memlane 登记 · 支持自动采集、召回与提炼", false
		default:
			return "已在 Memlane 登记 · 支持自动采集与记忆召回", false
		}
	}
	if captureVerifiedHealthy(row) {
		return "已验证自动采集与记忆召回", false
	}
	if captureConnection(row) {
		if row.Capture != nil {
			switch row.Capture.State {
			case "needs_permission":
				return "允许后将自动采集已授权项目的会话", false
			case "deferred":
				return "可随时开启自动采集", false
			case "check_failed":
				return "暂时无法读取采集状态，请重新检测", false
			case "awaiting_generation_activation":
				return "启用记忆提炼后将自动验证保存", false
			case "project_disabled", "project_write_denied", "project_pending":
				return "请检查最近会话所属项目的采集与权限设置", false
			}
		}
		return "新建会话发送消息后将自动验证采集", false
	}
	switch row.Status {
	case "prepared":
		return "已生成接入预览，确认后写入配置", false
	case "integration_pending":
		return "当前版本暂未开放该宿主接入", false
	}
	if !row.Detected {
		return "未检测到本机程序", false
	}
	return "检测到本机程序，连接后可自动采集与召回", false
}

func (a *Controller) agentConnectionRow(c *ui.Context, row AgentConnection) {
	tok, s := a.tokens(), &a.integrations
	name := connectionName(row.Kind)
	if s.EnvironmentOpen == nil {
		s.EnvironmentOpen = map[string]bool{}
	}
	pending := s.pendingConnection(row.ID)
	repair, traeIDERepair := needsHookRepair(row), needsTraeIDEHooksRepair(row)
	preview, previewOpen := s.ConnectionPreviews[row.ID]
	repairPreview, repairPreviewOpen := s.TraeRepairPreview[row.ID]
	if !traeIDERepair {
		repairPreviewOpen = false
	}
	review := connectionNeedsReview(row)
	unknownReview := review && row.Status != "requires_review"
	allowed := connectionActionAllowed(row, "prepare") || row.Status == "prepared"
	version := firstNonEmptyText(row.HostVersion, s.HostVersions[row.Kind], "—")
	status := connectionStatus(row)
	if pending != nil {
		isCap := pending.Kind == "connection_allow_capture" || pending.Kind == "connection_defer_capture"
		switch {
		case s.Busy && isCap:
			status = "正在设置自动采集…"
		case s.Busy:
			status = "正在连接…"
		case isCap:
			status = "自动采集设置待确认"
		default:
			status = "连接结果待确认"
		}
	}
	badgeTone := agentConnectionBadgeTone(row, pending, s.Busy, repair, review)
	desc, descMono := agentConnectionDesc(row, pending, repair, review)
	savedTip := captureSavedTip(row)
	ui.Column(c.Key("agent-connection-" + row.ID)).FillWidth().Gap(0).Children(func() {
		kitui.Row(c, tok, kitui.RowOptions{
			Key: "agent-row-" + row.ID, Title: name, Desc: desc, DescMono: descMono,
			TitleExtra: func() {
				ui.Text(c, version).Font(kitui.FontMono).FontSize(fsCaption).TextColor(tok.Text3).Label(name + " 版本：" + version).SingleLine()
				if slices.Contains(s.PinnedAgentKinds, row.Kind) {
					kitui.Badge(c, tok, "已选", "")
				}
			},
			Leading: func() {
				ui.Box(c).Size(24, 24).Shrink(0).AlignItems(ui.Center).Justify(ui.Center).Children(func() {
					ui.Image(c, agentOriginalIcon(row.Kind)).Size(20, 20).Fit(ui.Contain).TextColor(tok.Text1)
				})
			},
			Control: func() {
				badge := kitui.Badge(c, tok, status, badgeTone)
				if savedTip != "" {
					badge.Tooltip(savedTip)
				}
				if row.Profile != "" || row.EnvironmentIssue != "" || len(row.Environments) > 0 {
					label := "配置目录"
					if s.EnvironmentOpen[row.ID] {
						label = "收起目录"
					}
					kitui.SmallButton(c, tok, label, nil, func() { s.EnvironmentOpen[row.ID] = !s.EnvironmentOpen[row.ID] }).Label("查看配置目录：" + name).Disabled(s.Busy)
				}
				if shouldExpandChecklist(row) || captureConnection(row) {
					a.captureConnectionAction(c, row)
				}
				if pending == nil && review && !unknownReview && traeIDERepair &&
					(!repairPreviewOpen || repairPreview.Repairable && len(repairPreview.Blockers) == 0) {
					kitui.SmallButton(c, tok, "核对连接状态", nil, func() { a.connectAgents("review", []string{row.ID}) }).Disabled(s.Busy || s.Loading)
				}
				switch {
				case pending != nil:
					kitui.SmallButton(c, tok, "核对连接", nil, func() { a.reviewConnectionOperation(*pending) }).Label("核对连接：" + name).Disabled(s.Busy || s.Loading)
				case unknownReview || (review && !traeIDERepair):
					kitui.SmallButton(c, tok, "核对连接", nil, func() { a.connectAgents("review", []string{row.ID}) }).Label("核对连接：" + name).Disabled(s.Busy || s.Loading)
				case traeIDERepair && !repairPreviewOpen:
					kitui.SmallPrimaryButton(c, tok, "一键修复 TRAE Hooks", func() { a.previewTraeHooksRepair(row.ID) }).Disabled(s.Busy || s.Loading)
				case repair:
				case allowed && !previewOpen:
					label := "连接"
					if row.Status == "prepared" {
						label = "确认连接"
					}
					kitui.SmallPrimaryButton(c, tok, label, func() { a.preloadConnectionPreviews([]string{row.ID}) }).Label(label + " " + name).Disabled(s.Busy || s.Loading)
				}
			},
		})
		if row.Status == "prepared" && row.Preview != nil && !previewOpen && !repair {
			ui.Column(c).FillWidth().Padding(0, sp4, sp3, sp4+36).Gap(4).Children(func() {
				kitui.Text(c, tok, "将为 "+name+" 添加 Memlane 连接，确认后生效。", kitui.RoleMeta)
				if len(row.Preview.DisabledPlugins) > 0 {
					kitui.Text(c, tok, fmt.Sprintf("将替换 %d 个旧 Cognee 连接。", len(row.Preview.DisabledPlugins)), kitui.RoleMeta)
				}
			})
		}
		if shouldExpandChecklist(row) || captureConnection(row) {
			a.captureConnectionDetails(c, row)
		}
		if notice := connectionReviewNotice(name, row); notice != "" {
			insetMeta(c, tok, notice, ui.Color{}, 1.5)
		}
		if repair && pending == nil && !unknownReview {
			if traeIDERepair && repairPreviewOpen {
				a.traeHooksRepairDetails(c, row.ID, repairPreview, review)
			} else if summary := hookRepairNotice(row); summary != "" {
				insetMeta(c, tok, summary, tok.Warning, 1.5)
			}
		}
		if previewOpen && pending == nil && !repair && allowed {
			a.connectionPreviewDetails(c, row, preview)
		}
		ambiguityAction := false
		if pending != nil {
			ambiguityAction = a.pendingConnectionReconcileDetails(c, *pending, row.Kind)
		}
		if !ambiguityAction && (repair || review || row.ErrorCode != "" || s.ItemMessages[row.ID] != "" || row.Status == "check_failed" ||
			(row.Capture != nil && row.Capture.State == "check_failed") || row.LastHookError != nil && !captureVerifiedHealthy(row)) {
			ui.Row(c).Padding(0, sp4, sp2, sp4+36).Children(func() { copyConnectionTroubleshooting(tok, c, row.Kind) })
		}
		if row.Profile != "" || row.EnvironmentIssue != "" || len(row.Environments) > 0 {
			a.agentEnvironmentDetails(c, row)
		}
		if row.Status == "environment_receipt_unconfirmed" {
			msg := "已检测到会话，但还不能确认使用的是哪个配置目录。"
			if row.AwaitingPostUpgradeReceipt {
				msg = "应用更新后等待新一次会话回执，原有插件配置正常。"
			}
			insetMeta(c, tok, msg, ui.Color{}, 0)
		}
		if message := s.ItemMessages[row.ID]; message != "" {
			insetMeta(c, tok, message, ui.Color{}, 1.5)
		}
	})
}

func copyConnectionTroubleshooting(tok *kitui.Tokens, c *ui.Context, kind string) {
	kitui.TextButton(c, tok, "复制排障指令交给 Agent", func() {
		c.WriteClipboard(agentTakeoverConnectionTroubleshootPrompt(kind))
	})
}

func (a *Controller) pendingConnectionReconcileDetails(c *ui.Context, pending generationUIOperation, kind string) bool {
	tok, s := a.tokens(), &a.integrations
	preview, present := s.PendingReconcile[pending.Operation]
	if !present {
		return false
	}
	safe := canSafelyUnlockPreview(preview)
	reviewHost := preview.Recorded && (preview.Status == "unknown" || preview.Phase == "post_mutation")
	if !reviewHost {
		reviewHost = slices.ContainsFunc(s.Connections.Connections, func(r AgentConnection) bool {
			return r.ID == pending.Profile && connectionNeedsReview(r)
		})
	}
	insetCard(c, tok, "reconcile-"+pending.Operation, sp2, func() {
		if safe {
			kitui.Text(c, tok, "服务端已确认未写入宿主文件。", kitui.RoleMeta)
			kitui.SmallPrimaryButton(c, tok, "安全解锁", func() { a.reconcilePendingConnectionOperation(pending) }).AlignSelf(ui.Start).Disabled(s.Busy || s.Loading)
		} else {
			kitui.Text(c, tok, "该待核对操作存在写入风险，需人工核对", kitui.RoleMeta).TextColor(tok.Warning)
			ui.Row(c).Gap(sp2).AlignItems(ui.Center).Children(func() {
				if reviewHost {
					kitui.SmallButton(c, tok, "核对连接状态", nil, func() { a.reviewHostStateForPendingOperation(pending) }).Disabled(s.Busy || s.Loading)
				}
				copyConnectionTroubleshooting(tok, c, kind)
			})
		}
	})
	return !safe
}

func (a *Controller) traeHooksRepairDetails(c *ui.Context, id string, preview controlplane.TraeHooksRepairResult, review bool) {
	tok, s := a.tokens(), &a.integrations
	insetCard(c, tok, "repair-preview-"+id, sp1, func() {
		if summary := firstNonEmptyText(preview.Summary, preview.RepairSummary); summary != "" {
			kitui.Text(c, tok, summary, kitui.RoleBody).FontWeight(500)
		}
		if len(preview.RemovedEvents) != 0 {
			kitui.Text(c, tok, "移除事件 "+strings.Join(preview.RemovedEvents, "、"), kitui.RoleMeta)
		}
		if len(preview.RetainedEvents) != 0 {
			kitui.Text(c, tok, "保留事件 "+strings.Join(preview.RetainedEvents, "、"), kitui.RoleMeta)
		}
		kitui.Text(c, tok, fmt.Sprintf("保留 %d 组第三方 Hooks", preview.PreservedThirdPartyGroups), kitui.RoleMeta)
		if preview.BackupPlan != "" {
			kitui.Text(c, tok, "备份原配置为 "+preview.BackupPlan, kitui.RoleMeta)
		}
		for _, blocker := range preview.Blockers {
			kitui.Text(c, tok, formatControlConflictMessage(blocker.Code, blocker.Phase), kitui.RoleMeta).TextColor(tok.Warning)
		}
		ui.Row(c).Gap(sp2).AlignItems(ui.Center).Children(func() {
			kitui.SmallPrimaryButton(c, tok, "确认修复", func() { a.applyTraeHooksRepair(id) }).Disabled(s.Busy || s.Loading || !preview.Repairable || preview.ReviewedSHA == "" || len(preview.Blockers) != 0)
			if review && (!preview.Repairable || len(preview.Blockers) != 0) {
				kitui.SmallButton(c, tok, "核对连接状态", nil, func() { a.connectAgents("review", []string{id}) }).Disabled(s.Busy || s.Loading)
			}
			kitui.TextButton(c, tok, "取消", func() { s.clearTraeRepairPreview(id) })
		})
	})
}

func (a *Controller) connectionPreviewDetails(c *ui.Context, row AgentConnection, preview controlplane.ConnectionPreview) {
	tok, s := a.tokens(), &a.integrations
	sha := preview.EffectiveProposedSHA()
	insetCard(c, tok, "connection-preview-"+row.ID, sp1, func() {
		kitui.Text(c, tok, "将为 "+connectionName(row.Kind)+" 添加 Memlane 连接。", kitui.RoleBody).FontWeight(500)
		if preview.NeedsHookRepair {
			msg := "请重新检测连接，然后打开「一键修复 TRAE Hooks」预览。"
			if effectiveKind := firstNonEmptyText(row.Kind, preview.Kind); effectiveKind != "trae_ide" {
				r := row
				r.Kind = effectiveKind
				msg = hookRepairNotice(r)
			}
			if msg != "" {
				kitui.Text(c, tok, msg, kitui.RoleMeta).TextColor(tok.Warning)
			}
		}
		if preview.Target != "" {
			kitui.Text(c, tok, "配置文件 "+preview.Target, kitui.RoleMeta)
		}
		if len(preview.DisabledPlugins) > 0 {
			kitui.Text(c, tok, fmt.Sprintf("将替换 %d 个旧 Cognee 连接。", len(preview.DisabledPlugins)), kitui.RoleMeta)
		}
		for _, blocker := range preview.BlockerDetails {
			kitui.Text(c, tok, formatControlConflictMessage(blocker.Code, blocker.Phase), kitui.RoleMeta).TextColor(tok.Warning)
		}
		if len(preview.BlockerDetails) == 0 {
			for _, code := range preview.Blockers {
				kitui.Text(c, tok, formatControlConflictMessage(code, ""), kitui.RoleMeta).TextColor(tok.Warning)
			}
		}
		label, prepared := "确认连接", preview.Status == "prepared"
		if prepared && preview.OK && sha == "" {
			kitui.Text(c, tok, "接入预览缺少确认信息，请重新预览。", kitui.RoleMeta).TextColor(tok.Warning)
		}
		if !prepared && (sha == "" || preview.Kind == "opencode") {
			label = "准备连接"
		} else if !prepared && slices.Contains(s.PinnedAgentKinds, row.Kind) && preview.OK && !preview.NeedsHookRepair {
			label = "一键确认接入"
		}
		ui.Row(c).Gap(sp2).AlignItems(ui.Center).Children(func() {
			kitui.SmallPrimaryButton(c, tok, label, func() { a.confirmPrepareAndActivateConnection(row.ID, sha) }).Disabled(s.Busy || s.Loading || !previewEligibleForConfirm(preview) || !preview.OK || preview.NeedsHookRepair || (prepared && sha == ""))
			kitui.TextButton(c, tok, "取消", func() { delete(s.ConnectionPreviews, row.ID) })
		})
	})
}

func (a *Controller) agentEnvironmentDetails(c *ui.Context, row AgentConnection) {
	tok, s := a.tokens(), &a.integrations
	if row.EnvironmentIssue != "" {
		msg := "请选择你日常使用的配置目录。"
		if row.EnvironmentIssue == "verification_environment" {
			msg = "当前是测试目录，请换成日常使用的配置目录。"
		}
		insetMeta(c, tok, msg, ui.Color{}, 0)
	}
	if !s.EnvironmentOpen[row.ID] {
		return
	}
	ui.Column(c.Key("environment-"+row.ID)).Label("Agent目录详情："+connectionName(row.Kind)).FillWidth().Padding(0, sp4, sp3, sp4+36).Children(func() {
		ui.Column(c).FillWidth().Padding(sp3).Gap(8).Background(tok.Bg).Border(1, tok.Border).Radius(radius).Children(func() {
			if row.Profile != "" {
				kitui.Text(c, tok, "配置目录："+row.Profile, kitui.RoleMeta).FillWidth().MinWidth(0).SingleLine().Tooltip(row.Profile)
			}
			if row.EnvironmentVerified {
				kitui.Text(c, tok, "插件已确认 · "+row.PluginVersion, kitui.RoleMeta)
			} else if row.AwaitingPostUpgradeReceipt {
				kitui.Text(c, tok, "配置目录已确认，等待应用更新后的新一次会话回执。", kitui.RoleMeta)
			} else if row.LastReceiptAt > 0 {
				kitui.Text(c, tok, "检测到会话活动，尚未确认来自此目录。", kitui.RoleMeta)
			}
			for _, candidate := range row.Environments {
				option := candidate
				if option.Profile == row.Profile {
					continue
				}
				label := "其他目录"
				switch {
				case option.Verification:
					label = "测试目录 · 不可用于日常连接"
				case option.Source == "default":
					label = "默认目录"
				case option.Source == "environment":
					label = "启动时指定的目录"
				}
				ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(12).Children(func() {
					kitui.Text(c, tok, label+"："+option.Profile, kitui.RoleMeta).Grow(1).MinWidth(0)
					if option.Exists && !option.Verification {
						kitui.TextButton(c, tok, "使用此目录", func() { a.selectAgentEnvironment(row, option.Profile) }).Label("使用目录：" + option.Profile).Disabled(s.Busy || s.Loading)
					}
				})
			}
			if a.host.ChooseProjectFolder != nil {
				kitui.TextButton(c, tok, "更换目录", func() {
					if path, err := a.host.ChooseProjectFolder(); err == nil && path != "" {
						a.selectAgentEnvironment(row, path)
					}
				}).Disabled(s.Busy || s.Loading).AlignSelf(ui.Start)
			}
		})
	})
}

func (a *Controller) captureConnectionAction(c *ui.Context, row AgentConnection) {
	tok, s := a.tokens(), &a.integrations
	if shouldExpandChecklist(row) {
		label := "收起步骤"
		if s.CaptureHelpCollapsed[row.ID] {
			label = "查看步骤"
		}
		kitui.SmallButton(c, tok, label, nil, func() {
			if s.CaptureHelpCollapsed == nil {
				s.CaptureHelpCollapsed = make(map[string]bool)
			}
			s.CaptureHelpCollapsed[row.ID] = !s.CaptureHelpCollapsed[row.ID]
		}).Label(label + "：" + connectionName(row.Kind))
	}
	if row.Capture != nil && row.Capture.State == "deferred" && s.pendingConnection(row.ID) == nil {
		a.capturePermissionButton(c, row, "开启")
	}
}

func (a *Controller) capturePermissionButton(c *ui.Context, row AgentConnection, label string) {
	tok, s := a.tokens(), &a.integrations
	kitui.TextButton(c, tok, label, func() {
		if s.CaptureReview == nil {
			s.CaptureReview = make(map[string]string)
		}
		s.CaptureReview[row.ID] = row.Capture.ReviewSHA
	}).Label(label + "：" + connectionName(row.Kind)).Disabled(s.Busy || s.Loading || row.Capture.ReviewSHA == "")
}

func (a *Controller) captureConnectionDetails(c *ui.Context, row AgentConnection) {
	tok, s := a.tokens(), &a.integrations
	reviewed, consentOpen := s.CaptureReview[row.ID]
	canConsent := s.pendingConnection(row.ID) == nil && connectionActionAllowed(row, "allow_capture")
	if consentOpen && canConsent {
		ui.Column(c).FillWidth().Padding(0, sp4, sp3, sp4+36).Children(func() {
			ui.Column(c.Key("capture-consent-"+row.ID)).FillWidth().Padding(sp3).Gap(12).Background(tok.Bg).Border(1, tok.Border).Radius(radius).Children(func() {
				kitui.Text(c, tok, "允许 Codex 自动采集已授权项目中的会话到 Memlane。", kitui.RoleBody).FontSize(12)
				ui.Row(c).Gap(16).AlignItems(ui.Center).Children(func() {
					ui.Button(c, "确认允许").Label("确认允许自动采集："+connectionName(row.Kind)).Padding(4, 12).Disabled(s.Busy || s.Loading).OnClick(func() {
						a.connectAgentsReviewed("allow_capture", []string{row.ID}, reviewed)
					})
					kitui.TextButton(c, tok, "取消", func() { delete(s.CaptureReview, row.ID) }).Disabled(s.Busy)
					kitui.TextButton(c, tok, "暂不开启", func() {
						a.connectAgentsReviewed("defer_capture", []string{row.ID}, reviewed)
					}).Label("暂不开启自动采集：" + connectionName(row.Kind)).Disabled(s.Busy || s.Loading)
				})
			})
		})
	}
	if row.Capture != nil && row.Capture.State == "check_failed" {
		insetMeta(c, tok, "暂时无法读取采集结果，请重新检测。", ui.Color{}, 0)
	}
	if e := row.LastHookError; e != nil {
		readDenied := e.ErrorType == "dataset_read_denied"
		if readDenied || row.Capture == nil || row.Capture.State != "healthy" {
			prefix := "最近一次 Hook 未记录："
			if readDenied {
				prefix = "最近一次记忆召回被拒绝："
			}
			insetMeta(c, tok, prefix+hookErrorSummary(e)+" · "+formatUnixTimeLocal(e.At), tok.Text2, 1.5)
		}
	}
	if !shouldExpandChecklist(row) || s.CaptureHelpCollapsed[row.ID] {
		return
	}
	if needsHookTrust(row) {
		a.hookTrustStepsCard(c, row, true)
		return
	}
	insetCard(c, tok, "capture-steps-"+row.ID, 8, func() {
		projectMsg := ""
		if row.Capture != nil {
			switch row.Capture.State {
			case "project_disabled":
				projectMsg = "当前 Agent 在最近会话所属项目中的自动采集已暂停。"
			case "project_pending":
				projectMsg = "最近会话所属项目的权限设置尚未生效。"
			case "project_write_denied":
				projectMsg = "当前 Agent 没有最近会话所属项目的写入权限。"
			}
		}
		if projectMsg != "" {
			kitui.Text(c, tok, projectMsg, kitui.RoleMeta)
			for _, project := range a.config.Projects {
				if project.ID == row.Capture.ProjectID {
					kitui.TextButton(c, tok, "项目设置", func() { a.OpenProjectManagement(project.ID) }).AlignSelf(ui.Start)
					return
				}
			}
			kitui.Text(c, tok, "调整项目设置后，再发送新消息。", kitui.RoleMeta)
			return
		}
		restart := "1. 如果你原本已打开 " + connectionName(row.Kind) + "，请先 ⌘Q 完全退出后重新打开。"
		if row.Kind == "antigravity" {
			restart = "1. 如果你原本已打开 Gemini App，请先 ⌘Q 完全退出后重新打开，并在右上角打开 Antigravity。"
		}
		kitui.Text(c, tok, restart, kitui.RoleMeta).FontWeight(500).TextColor(tok.Text1)
		newSessionStep := "打开项目工作区新建会话，发送一条消息；无需等待此处变绿即可继续后续步骤。"
		if row.Kind == "trae_ide" {
			kitui.Text(c, tok, "2. 在 TRAE 设置 → Hooks → 全局 中开启开关并确认安全提示。", kitui.RoleMeta)
			kitui.Text(c, tok, "3. "+newSessionStep, kitui.RoleMeta)
		} else {
			kitui.Text(c, tok, "2. "+newSessionStep, kitui.RoleMeta)
		}
		ui.Row(c).Gap(sp2).AlignItems(ui.Center).AlignSelf(ui.Start).Children(func() {
			if canConsent && !consentOpen && row.Capture.State == "needs_permission" {
				a.capturePermissionButton(c, row, "允许自动采集")
			}
			kitui.SmallButton(c, tok, "重新检测", kitui.IconRefresh, a.RefreshConnections).Label("重新检测自动采集：" + connectionName(row.Kind)).Disabled(s.Busy || s.Loading)
			if s.Loading {
				ui.Spinner(c).Size(13, 13).TextColor(tok.Accent)
			}
		})
	})
}

func (a *Controller) hookTrustStepsCard(c *ui.Context, row AgentConnection, inset bool) {
	tok, s := a.tokens(), &a.integrations
	hostName := firstNonEmptyText(connectionName(row.Kind), "CLI")
	copyKey := firstNonEmptyText(row.ID, row.Kind)
	copiedRecently := false
	if copiedAt := s.HookCommandCopiedAt[copyKey]; !copiedAt.IsZero() {
		if elapsed := c.Now().Sub(copiedAt); elapsed < hookCommandCopyFeedbackDuration {
			copiedRecently = true
			c.After(hookCommandCopyFeedbackDuration - elapsed)
		}
	}
	renderCard := func() {
		ui.Column(c.Key("hook-trust-card-"+copyKey)).FillWidth().Padding(sp3).Gap(sp2).Background(tok.Bg).Border(1, tok.Border).Radius(radius).Children(func() {
			kitui.Text(c, tok, "1. 新开或重启 "+hostName+"；如弹出「Hooks need review」，选择「Trust all and continue」。", kitui.RoleMeta).FontWeight(500).TextColor(tok.Text1).LineHeight(1.5)
			kitui.Text(c, tok, "2. 若未自动弹窗（或此前选过跳过），在 CLI 中输入 /hooks，选择 trust all（或批准带 Memlane 的条目）。", kitui.RoleMeta).LineHeight(1.5)
			kitui.Text(c, tok, "3. 在已添加的项目目录发送一条新消息，再点击下方「重新检测」确认变绿。", kitui.RoleMeta).LineHeight(1.5)
			ui.Row(c).Gap(sp2).AlignItems(ui.Center).AlignSelf(ui.Start).Children(func() {
				kitui.SmallButton(c, tok, "复制 /hooks", kitui.IconCopy, func() {
					c.WriteClipboard("/hooks")
					if s.HookCommandCopiedAt == nil {
						s.HookCommandCopiedAt = make(map[string]time.Time)
					}
					s.HookCommandCopiedAt[copyKey] = c.Now()
				}).Label("复制 /hooks：" + hostName)
				if copiedRecently {
					ui.Row(c).Gap(sp1).AlignItems(ui.Center).Children(func() {
						ui.Icon(c, kitui.IconCheck).FontSize(12).TextColor(tok.OK)
						kitui.Text(c, tok, "已复制", kitui.RoleMeta).TextColor(tok.OK).SingleLine()
					})
				}
				kitui.SmallButton(c, tok, "重新检测", kitui.IconRefresh, a.RefreshConnections).Label("重新检测自动采集：" + hostName).Disabled(s.Busy || s.Loading)
				if s.Loading {
					ui.Spinner(c).Size(13, 13).TextColor(tok.Accent)
				}
			})
		})
	}
	if inset {
		ui.Column(c.Key("hook-trust-steps-"+copyKey)).FillWidth().Padding(0, sp4, sp3, sp4+36).Children(renderCard)
		return
	}
	ui.Column(c.Key("hook-trust-steps-"+copyKey)).FillWidth().Padding(0, 0, sp2, 0).Children(renderCard)
}
