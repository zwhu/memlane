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
	if home, err := os.UserHomeDir(); err == nil && home != "" && strings.HasPrefix(path, home) && (len(path) == len(home) || path[len(home)] == '/') {
		return "~" + path[len(home):]
	}
	return path
}

func insetMeta(c *ui.Context, tok *kitui.Tokens, text string, color ui.Color, lineHeight float32) {
	ui.Row(c).FillWidth().Padding(0, kitui.Sp4, kitui.Sp2, kitui.Sp4+36).Children(func() {
		t := kitui.Text(c, tok, text, kitui.RoleMeta)
		if color != (ui.Color{}) {
			t.TextColor(color)
		}
		if lineHeight > 0 {
			t.LineHeight(lineHeight)
		}
	})
}

func insetCard(c *ui.Context, tok *kitui.Tokens, key, label string, gap float32, fn func()) {
	col := ui.Column(c.Key(key)).FillWidth().Padding(0, kitui.Sp4, kitui.Sp3, kitui.Sp4+36)
	if label != "" {
		col.Label(label)
	}
	col.Children(func() {
		ui.Column(c).FillWidth().Padding(kitui.Sp3).Gap(gap).Background(tok.Bg).Border(1, tok.Border).Radius(kitui.RadiusCard).Children(fn)
	})
}

func (a *Controller) agentConnectionSettings(c *ui.Context) {
	tok, s := a.tokens(), &a.integrations
	a.refreshAgentReceiptsIfDue(time.Now())
	kitui.Group(c, tok, ternary(a.initialSetup, "Agent 接入", "本机编码 Agent"), ternary(a.initialSetup, "", "管理本机 Agent 接入，支持自动采集与记忆召回"), func() {
		kitui.SmallButton(c, tok, "重新检测", kitui.IconRefresh, a.RefreshConnections).Disabled(s.Busy || s.Loading)
	}, func() {
		connErr := firstNonEmptyText(s.ConnectionsError, ternary(!s.Loaded, s.Error, ""))
		if connErr != "" && len(s.Connections.Connections) == 0 {
			kitui.Row(c, tok, kitui.RowOptions{
				Title: "连接状态暂时不可用", Desc: connErr,
				Control: func() {
					kitui.SmallButton(c, tok, "重试", kitui.IconRefresh, a.RefreshIntegrations).Disabled(s.Busy || s.Loading)
				},
			})
		} else if !s.Loaded {
			kitui.SkeletonGroup(c, tok, 3, 2, true, true)
			return
		}
		var available, unavailable []AgentConnection
		for _, row := range s.Connections.Connections {
			if !isAgentVisibleInBeta(row) {
				continue
			}
			if connectionUnavailable(row) {
				unavailable = append(unavailable, row)
			} else {
				available = append(available, row)
			}
		}
		for _, row := range available {
			a.agentConnectionRow(c, row)
		}
		if len(unavailable) > 0 {
			kitui.Row(c, tok, kitui.RowOptions{
				Key: "agents-toggle-unavailable", Title: ternary(s.ShowUnavailable, "收起其他 Agent", fmt.Sprintf("其他 Agent（%d）", len(unavailable))),
				Clickable: true, HideChevron: true, OnClick: func() { s.ShowUnavailable = !s.ShowUnavailable },
				Control: func() {
					ui.Icon(c, ternary(s.ShowUnavailable, kitui.IconDown, kitui.IconChev)).FontSize(14).TextColor(tok.Text3).Shrink(0)
				},
			})
			if s.ShowUnavailable {
				for _, row := range unavailable {
					a.agentConnectionRow(c, row)
				}
			}
		}
		if s.Message != "" && s.MessageScope != "generation" {
			paddedMetaRow(c, tok, s.Message, tok.Text3)
		}
		if s.Error != "" && (s.Error != connErr || len(s.Connections.Connections) != 0) {
			paddedMetaRow(c, tok, s.Error, tok.Danger)
		}
	})
}

var (
	warnConnectionStatuses = []string{"environment_receipt_unconfirmed", "verification_environment", "environment_ambiguous", "environment_missing", "environment_unavailable", "staging_not_complete"}
	warnCaptureStates      = []string{"needs_permission", "needs_hook_trust", "project_disabled", "project_write_denied", "project_pending"}
	captureDescByState     = map[string]string{
		"needs_permission": "允许后将自动采集已授权项目的会话", "deferred": "可随时开启自动采集",
		"check_failed": "暂时无法读取采集状态，请重新检测", "awaiting_generation_activation": "启用记忆提炼后将自动验证保存",
		"project_disabled": "请检查最近会话所属项目的采集与权限设置", "project_write_denied": "请检查最近会话所属项目的采集与权限设置",
		"project_pending": "请检查最近会话所属项目的采集与权限设置",
	}
)

func agentConnectionSummary(row AgentConnection, repair, review bool) (tone, desc string, descMono bool) {
	switch {
	case repair || needsHookTrust(row):
		tone = "warn"
	case captureVerifiedHealthy(row):
		tone = "ok"
	case (row.Capture != nil && row.Capture.State == "check_failed") || row.Status == "check_failed":
		tone = "danger"
	case review || slices.Contains(warnConnectionStatuses, row.Status) || (row.Capture != nil && slices.Contains(warnCaptureStates, row.Capture.State)):
		tone = "warn"
	}
	if needsHookTrust(row) {
		return tone, hookTrustSummary(row), false
	}
	cp := compactHomePath(row.Profile)
	if row.Capture != nil && row.Capture.LastSavedAt > 0 {
		saved := "最近采集：" + formatUnixTimeLocal(row.Capture.LastSavedAt)
		return tone, ternary(cp != "", cp+" · "+saved, saved), false
	}
	if cp != "" {
		return tone, cp, true
	}
	switch {
	case repair:
		return tone, "检测到 Hooks 配置异常，修复后可恢复采集", false
	case review:
		return tone, "连接配置存在变更，请核对当前状态", false
	case row.Status == "registered":
		return tone, ternary(!row.Detected, "已在 Memlane 登记 · 未检测到本机程序", ternary(isProcessingCLIKind(row.Kind), "已在 Memlane 登记 · 支持自动采集、召回与提炼", "已在 Memlane 登记 · 支持自动采集与记忆召回")), false
	case captureVerifiedHealthy(row):
		return tone, "已验证自动采集与记忆召回", false
	case captureConnection(row):
		if row.Capture != nil && captureDescByState[row.Capture.State] != "" {
			return tone, captureDescByState[row.Capture.State], false
		}
		return tone, "新建会话发送消息后将自动验证采集", false
	case row.Status == "prepared":
		return tone, "已生成接入预览，确认后写入配置", false
	case row.Status == "integration_pending":
		return tone, "当前版本暂未开放该宿主接入", false
	default:
		return tone, ternary(row.Detected, "检测到本机程序，连接后可自动采集与召回", "未检测到本机程序"), false
	}
}

func (a *Controller) agentConnectionRow(c *ui.Context, row AgentConnection) {
	tok, s, name := a.tokens(), &a.integrations, connectionName(row.Kind)
	repair, traeIDERepair, review := needsHookRepair(row), needsTraeIDEHooksRepair(row), slices.Contains(reviewConnectionStatuses, row.Status)
	preview, previewOpen := s.ConnectionPreviews[row.ID]
	unknownReview, allowed, version := review && row.Status != "requires_review", connectionCanConnect(row), firstNonEmptyText(row.HostVersion, "—")
	tone, desc, descMono := agentConnectionSummary(row, repair, review)
	cp := compactHomePath(row.Profile)
	splitPathSaved := !needsHookTrust(row) && cp != "" && row.Capture != nil && row.Capture.LastSavedAt > 0
	var descExtra func()
	if splitPathSaved {
		savedText := "最近采集：" + formatUnixTimeLocal(row.Capture.LastSavedAt)
		desc = ""
		descExtra = func() {
			ui.Row(c).FillWidth().MinWidth(0).AlignItems(ui.Baseline).Gap(kitui.Sp1).Children(func() {
				ui.Text(c, cp).Font(kitui.FontMono).FontSize(kitui.FSCaption).FontFeatures("tnum").TextColor(tok.Text2).SingleLine().MinWidth(0).Tooltip(row.Profile)
				ui.Text(c, "·").Font(kitui.FontUI).FontSize(kitui.FSCaption).TextColor(tok.Text4).SingleLine().Shrink(0)
				ui.Text(c, savedText).Font(kitui.FontUI).FontSize(kitui.FSFootnote).FontFeatures("tnum").TextColor(tok.Text3).SingleLine().Shrink(0)
			})
		}
	}
	hasEnv := row.Profile != "" || row.EnvironmentIssue != "" || len(row.Environments) > 0
	ui.Column(c.Key("agent-connection-" + row.ID)).FillWidth().Gap(0).Children(func() {
		kitui.Row(c, tok, kitui.RowOptions{
			Key: "agent-row-" + row.ID, Title: name, Desc: desc, DescMono: descMono, DescExtra: descExtra,
			TitleExtra: func() {
				ui.Text(c, version).Font(kitui.FontMono).FontSize(kitui.FSCaption).TextColor(tok.Text3).Label(name + " 版本：" + version).SingleLine()
			},
			Leading: func() {
				ui.Box(c).Size(24, 24).Shrink(0).AlignItems(ui.Center).Justify(ui.Center).Children(func() { ui.Image(c, agentOriginalIcon(row.Kind)).Size(20, 20).Fit(ui.Contain).TextColor(tok.Text1) })
			},
			Control: func() {
				badge := kitui.Badge(c, tok, connectionStatus(row), tone)
				if savedTip := captureSavedTip(row); savedTip != "" {
					badge.Tooltip(savedTip)
				}
				if hasEnv {
					kitui.SmallButton(c, tok, ternary(s.EnvironmentOpen[row.ID], "收起目录", "配置目录"), nil, func() { toggleMap(&s.EnvironmentOpen, row.ID) }).Label("查看配置目录：" + name).Disabled(s.Busy)
				}
				if shouldExpandChecklist(row) {
					label := ternary(s.CaptureHelpCollapsed[row.ID], "查看步骤", "收起步骤")
					kitui.SmallButton(c, tok, label, nil, func() { toggleMap(&s.CaptureHelpCollapsed, row.ID) }).Label(label + "：" + name)
				}
				switch {
				case unknownReview || (review && !traeIDERepair):
					kitui.SmallButton(c, tok, "核对连接", nil, a.RefreshConnections).Label("核对连接：" + name).Disabled(s.Busy || s.Loading)
				case (traeIDERepair || repair) && !previewOpen:
					kitui.SmallPrimaryButton(c, tok, ternary(traeIDERepair, "一键修复 TRAE Hooks", "修复连接"), func() { a.previewConnection(row.ID) }).Disabled(s.Busy || s.Loading)
				case allowed && !previewOpen:
					label := ternary(row.Status == "prepared", "确认连接", "连接")
					kitui.SmallPrimaryButton(c, tok, label, func() { a.previewConnection(row.ID) }).Label(label + " " + name).Disabled(s.Busy || s.Loading)
				}
			},
		})
		if shouldExpandChecklist(row) || captureConnection(row) {
			a.captureConnectionDetails(c, row)
		}
		for _, m := range []struct {
			text  string
			color ui.Color
			lh    float32
		}{
			{connectionReviewNotice(name, row), ui.Color{}, 1.5},
			{ternary(repair && !unknownReview && !previewOpen, hookRepairNotice(row), ""), tok.Warning, 1.5},
			{ternary(row.Status == "environment_receipt_unconfirmed", ternary(row.AwaitingPostUpgradeReceipt, "应用更新后等待新一次会话回执，原有插件配置正常。", "已检测到会话，但还不能确认使用的是哪个配置目录。"), ""), ui.Color{}, 0},
			{s.ItemMessages[row.ID], ui.Color{}, 1.5},
		} {
			if m.text != "" {
				insetMeta(c, tok, m.text, m.color, m.lh)
			}
		}
		if previewOpen && (allowed || repair) {
			a.connectionPreviewDetails(c, row, preview, repair)
		}
		if repair || review || row.ErrorCode != "" || s.ItemMessages[row.ID] != "" || row.Status == "check_failed" ||
			(row.Capture != nil && row.Capture.State == "check_failed") || (row.LastHookError != nil && !captureVerifiedHealthy(row)) {
			ui.Row(c).Padding(0, kitui.Sp4, kitui.Sp2, kitui.Sp4+36).Children(func() {
				kitui.SmallButton(c, tok, "复制排障指令交给 Agent", kitui.IconCopy, func() { c.WriteClipboard(agentTakeoverConnectionTroubleshootPrompt(row.Kind)) })
			})
		}
		if hasEnv {
			a.agentEnvironmentDetails(c, row)
		}
	})
}

func (a *Controller) connectionPreviewDetails(c *ui.Context, row AgentConnection, preview controlplane.ConnectionPreview, repair bool) {
	tok, s := a.tokens(), &a.integrations
	insetCard(c, tok, "connection-preview-"+row.ID, "", kitui.Sp1, func() {
		heading := ternary(repair,
			ternary(row.Kind == "pi", "将更新 "+connectionName(row.Kind)+" 的 Memlane 扩展与绑定配置。", "将修复 "+connectionName(row.Kind)+" 的 Memlane Hooks 配置，原配置会自动备份。"),
			ternary(row.Kind == "pi", "将为 "+connectionName(row.Kind)+" 写入 Memlane 扩展与连接配置。", "将为 "+connectionName(row.Kind)+" 写入内置 Hooks 与连接配置，原配置会自动备份。"),
		)
		kitui.Text(c, tok, heading, kitui.RoleBody).FontWeight(500)
		files := preview.Files
		if len(files) == 0 && preview.Target != "" {
			files = []string{preview.Target}
		}
		for _, file := range files {
			kitui.Text(c, tok, "配置文件 "+compactHomePath(file), kitui.RoleMeta).Font(kitui.FontMono).FontSize(kitui.FSCaption)
		}
		if preview.SkillPath != "" {
			kitui.Text(c, tok, "召回 Skill "+compactHomePath(preview.SkillPath), kitui.RoleMeta).Font(kitui.FontMono).FontSize(kitui.FSCaption)
		}
		if len(preview.DisabledPlugins) > 0 {
			kitui.Text(c, tok, fmt.Sprintf("将替换 %d 个旧连接绑定。", len(preview.DisabledPlugins)), kitui.RoleMeta)
		}
		renderPreviewBlockers(c, tok, preview.BlockerDetails, preview.Blockers)
		ui.Row(c).Gap(kitui.Sp2).AlignItems(ui.Center).Children(func() {
			kitui.SmallPrimaryButton(c, tok, ternary(repair, "确认修复", "确认连接"), func() { a.applyConnection(row.ID, ternary(repair, "repair", "connect")) }).Disabled(s.Busy || s.Loading || !preview.OK)
			kitui.SmallButton(c, tok, "取消", nil, func() { delete(s.ConnectionPreviews, row.ID) })
		})
	})
}

func (a *Controller) agentEnvironmentDetails(c *ui.Context, row AgentConnection) {
	tok, s := a.tokens(), &a.integrations
	if row.EnvironmentIssue != "" {
		insetMeta(c, tok, ternary(row.EnvironmentIssue == "verification_environment", "当前是测试目录，请换成日常使用的配置目录。", "请选择你日常使用的配置目录。"), ui.Color{}, 0)
	}
	if !s.EnvironmentOpen[row.ID] {
		return
	}
	insetCard(c, tok, "environment-"+row.ID, "Agent目录详情："+connectionName(row.Kind), 8, func() {
		if row.Profile != "" {
			kitui.Text(c, tok, "配置目录："+row.Profile, kitui.RoleMeta).FillWidth().MinWidth(0).SingleLine().Tooltip(row.Profile)
		}
		switch {
		case row.EnvironmentVerified:
			kitui.Text(c, tok, "插件已确认 · "+row.PluginVersion, kitui.RoleMeta)
		case row.AwaitingPostUpgradeReceipt:
			kitui.Text(c, tok, "配置目录已确认，等待应用更新后的新一次会话回执。", kitui.RoleMeta)
		case row.LastReceiptAt > 0:
			kitui.Text(c, tok, "检测到会话活动，尚未确认来自此目录。", kitui.RoleMeta)
		}
		for _, option := range row.Environments {
			if option.Profile == row.Profile {
				continue
			}
			profile := option.Profile
			label := ternary(option.Verification, "测试目录 · 不可用于日常连接", firstNonEmptyText(map[string]string{"default": "默认目录", "environment": "启动时指定的目录"}[option.Source], "其他目录"))
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(kitui.Sp3).Children(func() {
				kitui.Text(c, tok, label+"："+profile, kitui.RoleMeta).Grow(1).MinWidth(0)
				if option.Exists && !option.Verification {
					kitui.SmallButton(c, tok, "使用此目录", nil, func() { a.selectAgentEnvironment(row, profile) }).Label("使用目录：" + profile).Disabled(s.Busy || s.Loading)
				}
			})
		}
		if a.host.ChooseProjectFolder != nil {
			kitui.SmallButton(c, tok, "更换目录", nil, func() {
				if path, err := a.host.ChooseProjectFolder(); err == nil && path != "" {
					a.selectAgentEnvironment(row, path)
				}
			}).Disabled(s.Busy || s.Loading).AlignSelf(ui.Start)
		}
	})
}

func (a *Controller) captureConnectionDetails(c *ui.Context, row AgentConnection) {
	tok, s := a.tokens(), &a.integrations
	if row.Capture != nil && row.Capture.State == "check_failed" {
		insetMeta(c, tok, "暂时无法读取采集结果，请重新检测。", ui.Color{}, 0)
	}
	if e := row.LastHookError; e != nil && (e.ErrorType == "dataset_read_denied" || row.Capture == nil || row.Capture.State != "healthy") {
		insetMeta(c, tok, ternary(e.ErrorType == "dataset_read_denied", "最近一次记忆召回被拒绝：", "最近一次 Hook 未记录：")+hookErrorSummary(e)+" · "+formatUnixTimeLocal(e.At), tok.Text2, 1.5)
	}
	if !shouldExpandChecklist(row) || s.CaptureHelpCollapsed[row.ID] {
		return
	}
	hostName, trust, copyKey := firstNonEmptyText(connectionName(row.Kind), "CLI"), needsHookTrust(row), firstNonEmptyText(row.ID, row.Kind)
	insetCard(c, tok, ternary(trust, "hook-trust-steps-"+copyKey, "capture-steps-"+row.ID), "", kitui.Sp2, func() {
		if !trust && row.Capture != nil {
			if msg := map[string]string{
				"project_disabled": "当前 Agent 在最近会话所属项目中的自动采集已暂停。", "project_pending": "最近会话所属项目的权限设置尚未生效。",
				"project_write_denied": "当前 Agent 没有最近会话所属项目的写入权限。",
			}[row.Capture.State]; msg != "" {
				kitui.Text(c, tok, msg, kitui.RoleMeta)
				if slices.ContainsFunc(a.config.Projects, func(p Project) bool { return p.ID == row.Capture.ProjectID }) {
					kitui.SmallButton(c, tok, "项目设置", nil, func() { a.OpenProjectManagement(row.Capture.ProjectID) }).AlignSelf(ui.Start)
				} else {
					kitui.Text(c, tok, "调整项目设置后，再发送新消息。", kitui.RoleMeta)
				}
				return
			}
		}
		var steps []string
		if trust {
			steps = []string{
				"1. 新开或重启 " + hostName + "；如弹出「Hooks need review」，选择「Trust all and continue」。",
				"2. 若未自动弹窗（或此前选过跳过），在 CLI 中输入 /hooks，选择 trust all（或批准带 Memlane 的条目）。",
				"3. 在已添加的项目目录发送一条新消息，再点击下方「重新检测」确认变绿。",
			}
		} else {
			steps = []string{ternary(row.Kind == "antigravity", "1. 如果你原本已打开 Gemini App，请先 ⌘Q 完全退出后重新打开，并在右上角打开 Antigravity。", "1. 如果你原本已打开 "+hostName+"，请先 ⌘Q 完全退出后重新打开。")}
			newSessionStep := ternary(a.initialSetup, "打开项目工作区新建会话，发送一条消息；无需等待此处变绿即可继续后续步骤。", "打开项目工作区新建会话，发送一条消息以完成采集验证。")
			if row.Kind == "trae_ide" {
				steps = append(steps, "2. 在 TRAE 设置 → Hooks → 全局 中开启开关并确认安全提示。", "3. "+newSessionStep)
			} else {
				steps = append(steps, "2. "+newSessionStep)
			}
		}
		for i, step := range steps {
			t := kitui.Text(c, tok, step, kitui.RoleMeta).LineHeight(1.5)
			if i == 0 {
				t.FontWeight(500).TextColor(tok.Text1)
			}
		}
		if trust {
			ui.Row(c).Gap(kitui.Sp2).AlignItems(ui.Center).AlignSelf(ui.Start).Children(func() {
				kitui.SmallButton(c, tok, "复制 /hooks", kitui.IconCopy, func() { c.WriteClipboard("/hooks"); setMap(&s.HookCommandCopiedAt, copyKey, c.Now()) }).Label("复制 /hooks：" + hostName)
				if copiedAt := s.HookCommandCopiedAt[copyKey]; !copiedAt.IsZero() {
					if elapsed := c.Now().Sub(copiedAt); elapsed < hookCommandCopyFeedbackDuration {
						c.After(hookCommandCopyFeedbackDuration - elapsed)
						ui.Icon(c, kitui.IconCheck).FontSize(12).TextColor(tok.OK)
						kitui.Text(c, tok, "已复制", kitui.RoleMeta).TextColor(tok.OK).SingleLine()
					}
				}
				kitui.SmallButton(c, tok, "重新检测", kitui.IconRefresh, a.RefreshConnections).Label("重新检测自动采集：" + hostName).Disabled(s.Busy || s.Loading)
				if s.Loading {
					ui.Spinner(c).Size(13, 13).TextColor(tok.Accent)
				}
			})
		}
	})
}
