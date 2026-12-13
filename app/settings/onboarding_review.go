package settings

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/internal/controlplane"
	kitui "github.com/zwhu/memlane/kit/ui"
)

type onboardingAgentInstallHint struct {
	Cmd   string
	URL   string
	Label string
}

var onboardingAgentInstallHints = map[string]onboardingAgentInstallHint{
	"codex":       {Cmd: "npm i -g @openai/codex"},
	"trae_ide":    {URL: "https://www.trae.cn", Label: "下载"},
	"traex":       {Cmd: "curl -fsSL https://lf-cdn.trae.com.cn/obj/trae-com-cn/pkg/cli/install.sh | bash"},
	"pi":          {Cmd: "npm i -g @mariozechner/pi-coding-agent"},
	"antigravity": {URL: "https://antigravity.google", Label: "获取"},
}

func (a *Controller) onboardingVisibleAgents() (available, unavailable []AgentConnection) {
	for _, row := range a.integrations.Connections.Connections {
		if !isAgentVisibleInBeta(row) {
			continue
		}
		if connectionUnavailable(row) {
			unavailable = append(unavailable, row)
		} else {
			available = append(available, row)
		}
	}
	return available, unavailable
}

func onboardingRowActionable(row AgentConnection) bool {
	if onboardingConnectionConnected(row) && !needsHookRepair(row) {
		return false
	}
	return connectionCanConnect(row) || needsHookRepair(row)
}

func (a *Controller) seedOnboardingDefaults() {
	ob := &a.onboarding
	available, _ := a.onboardingVisibleAgents()
	if !ob.SelectionSeeded && len(available) > 0 {
		ob.SelectionSeeded = true
		if ob.SelectedAgents == nil {
			ob.SelectedAgents = map[string]bool{}
		}
		for _, row := range available {
			if onboardingRowActionable(row) {
				ob.SelectedAgents[row.ID] = true
			}
		}
	}
	if !ob.ProcChosen && a.integrations.GenerationLoaded {
		a.seedOnboardingProcDefault()
	}
}

func (a *Controller) seedOnboardingProcDefault() {
	s, ob := &a.integrations, &a.onboarding
	if ob.ProcChosen {
		return
	}
	if row, ok := s.Generation.row(s.Generation.Active); ok {
		ob.ProcChosen = true
		s.editProfile(s.Generation.Active.ID, row)
		return
	}
	clis := a.onboardingAvailableCLIs()
	if len(clis) > 0 {
		ob.ProcChosen = true
		a.selectGenerationProfile(clis[0].ID, clis[0].Row)
		return
	}
	// No CLI available: leave unchosen until user picks via "选择…"
	ob.ProcChosen = true
	s.DraftMode = ""
	s.ProfileID = ""
}

func (a *Controller) onboardingSelectedPendingAgents() []AgentConnection {
	ob := &a.onboarding
	available, _ := a.onboardingVisibleAgents()
	var pending []AgentConnection
	for _, row := range available {
		if onboardingRowActionable(row) && ob.SelectedAgents[row.ID] {
			pending = append(pending, row)
		}
	}
	return pending
}

func (a *Controller) onboardingSelectedPendingProjects() []onboardingProjectCandidate {
	ob := &a.onboarding
	var pending []onboardingProjectCandidate
	for _, cand := range a.onboardingProjectCandidates() {
		if !cand.Joined && ob.SelectedProjects[cand.Path] {
			pending = append(pending, cand)
		}
	}
	return pending
}

func (a *Controller) onboardingProcPending() bool {
	s := &a.integrations
	if s.DraftMode == "" {
		return false
	}
	if s.Generation.Active == nil {
		return true
	}
	activeRow, ok := s.Generation.row(s.Generation.Active)
	if !ok {
		return true
	}
	draft := s.draftProfile()
	return activeRow.Profile != draft
}

func (a *Controller) onboardingProcSummaryLabel() string {
	s := &a.integrations
	switch s.DraftMode {
	case "agent_bridge":
		model := firstNonEmptyText(generationAgentModelLabel(s.Generation, s.draftProfile()), generationDefaultModel(s.Generation, s.BridgeKind))
		cliName := AgentCLIName(s.BridgeKind)
		if model != "" {
			return cliName + " · " + model
		}
		return cliName
	case "provider":
		prov := firstNonEmptyText(s.ProviderLabel, providerToLabel[s.draftProfile().Provider], "模型 API")
		model := firstNonEmptyText(strings.TrimSpace(s.Model), "未填写模型")
		return prov + " · " + model
	default:
		return ""
	}
}

func (a *Controller) onboardingHistoryTargetPaths() []string {
	ob := &a.onboarding
	var paths []string
	for _, cand := range a.onboardingProjectCandidates() {
		if !cand.Joined && strings.TrimSpace(cand.Path) != "" && ob.SelectedProjects[cand.Path] && !ob.HistoryImportedPaths[cand.Path] {
			paths = append(paths, cand.Path)
		}
	}
	return paths
}

func (a *Controller) onboardingHistoryStatusNote() string {
	ob := &a.onboarding
	if ob.HistoryJobDone {
		if ob.HistoryJobQA > 0 {
			return fmt.Sprintf("已归档 %d 个会话 · %d 条问答（支持 ⌘K 搜索）", max(1, ob.HistoryJobSessions), ob.HistoryJobQA)
		}
		return "已完成历史会话核对归档（支持 ⌘K 搜索）"
	}
	if ob.HistoryJobRunning {
		if ob.HistoryJobQA > 0 {
			return fmt.Sprintf("已归档 %d 个会话 · %d 条问答 · 约需几分钟，无需在此等待", ob.HistoryJobSessions, ob.HistoryJobQA)
		}
		return fmt.Sprintf("已归档 %d 个会话 · 约需几分钟，无需在此等待", ob.HistoryJobSessions)
	}
	return "已在守护进程后台启动异步归档"
}

func (a *Controller) onboardingReviewSummary() (string, bool) {
	pendingAgents := a.onboardingSelectedPendingAgents()
	pendingProjects := a.onboardingSelectedPendingProjects()
	procPending := a.onboardingProcPending()
	historyPending := a.onboarding.ImportHistory && len(a.onboardingHistoryTargetPaths()) > 0

	var parts []string
	if len(pendingAgents) > 0 {
		parts = append(parts, fmt.Sprintf("连接 %d 个 Agent", len(pendingAgents)))
	}
	if len(pendingProjects) > 0 {
		parts = append(parts, fmt.Sprintf("加入 %d 个项目", len(pendingProjects)))
	}
	if procPending {
		if lbl := a.onboardingProcSummaryLabel(); lbl != "" {
			parts = append(parts, "用 "+lbl+" 提炼")
		}
	}
	if historyPending {
		parts = append(parts, "后台异步导入历史对话")
	}
	noProject := len(pendingProjects) == 0 && !a.onboardingAnyProjectJoined()
	if len(parts) > 0 {
		msg := "将" + strings.Join(parts, "，")
		if noProject {
			msg += " · 未选项目时不会采集任何对话"
		}
		return msg, true
	}
	if a.onboardingHasConnectedAgent() || a.onboardingAnyProjectJoined() {
		return "没有新的改动", false
	}
	return "选择项目或打开 Agent 后即可应用", false
}

func (a *Controller) prefetchOnboardingPreviews(available []AgentConnection) {
	s, ob := &a.integrations, &a.onboarding
	client, ok := a.accessClient()
	if !ok || !a.canDispatch() || len(available) == 0 {
		return
	}
	var toFetch []string
	for _, row := range available {
		if _, has := s.ConnectionPreviews[row.ID]; has {
			continue
		}
		if ob.PreviewPrefetched[row.ID] {
			continue
		}
		setMap(&ob.PreviewPrefetched, row.ID, true)
		toFetch = append(toFetch, row.ID)
	}
	if len(toFetch) == 0 {
		return
	}
	go func() {
		apiCl, err := client.apiClient()
		if err != nil {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		results := make(map[string]controlplane.ConnectionPreview, len(toFetch))
		for _, id := range toFetch {
			var preview controlplane.ConnectionPreview
			if err := apiCl.ControlConnectionAction(ctx, http.MethodGet, id, "preview", nil, &preview); err == nil {
				results[id] = preview
			}
		}
		if len(results) == 0 {
			return
		}
		a.dispatch(func() {
			for id, preview := range results {
				setMap(&s.ConnectionPreviews, id, preview)
			}
		})
	}()
}

func (a *Controller) addOnboardingManualFolder(rawPath string) {
	clean := filepath.Clean(strings.TrimSpace(rawPath))
	if clean == "" || !filepath.IsAbs(clean) {
		a.showOnboardingToast("请选择有效的项目文件夹", false)
		return
	}
	if info, err := os.Stat(clean); err != nil || !info.IsDir() {
		a.showOnboardingToast("请拖入或选择文件夹", false)
		return
	}
	ob := &a.onboarding
	for _, cand := range a.onboardingProjectCandidates() {
		if cand.Path == clean {
			if !cand.Joined {
				setMap(&ob.SelectedProjects, clean, true)
			}
			a.showOnboardingToast("「"+cand.Name+"」已在列表中", false)
			return
		}
	}
	name := filepath.Base(clean)
	ob.ManualProjects = append(ob.ManualProjects, onboardingProjectCandidate{
		ID:     "manual:" + clean,
		Name:   name,
		Path:   clean,
		Manual: true,
	})
	// User explicitly picked or dropped this folder: check by default.
	setMap(&ob.SelectedProjects, clean, true)
}

func (a *Controller) chooseOnboardingFolder() {
	if a.host.ChooseProjectFolder == nil {
		a.showOnboardingToast("当前环境暂不支持文件夹选择器", false)
		return
	}
	path, err := a.host.ChooseProjectFolder()
	if err != nil {
		a.showOnboardingToast("暂时无法打开文件夹选择器", false)
		return
	}
	if strings.TrimSpace(path) != "" {
		a.addOnboardingManualFolder(path)
	}
}

func onboardingWorkspaceSourceText(c onboardingProjectCandidate) string {
	if c.Manual {
		return "手动添加"
	}
	if c.Joined {
		return "已加入 Memlane"
	}
	brand := ""
	if k, ok := AgentKindFromName(c.AgentKind); ok {
		brand = AgentLabel(k)
	} else if k, ok := AgentKindFromName(c.AgentID); ok {
		brand = AgentLabel(k)
	}
	src := "近期对话"
	if c.LastSource == "host_history" {
		src = "本机历史"
	} else if strings.HasPrefix(c.LastSource, "mcp_") {
		src = "MCP 发现"
	}
	if brand != "" {
		return brand + " " + src
	}
	return src
}

func onboardingHostOf(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" {
		return u.Host
	}
	if strings.TrimSpace(rawURL) != "" {
		return strings.TrimSpace(rawURL)
	}
	return "未填写地址"
}

func (a *Controller) onboardingReviewBody(c *ui.Context, tok *kitui.Tokens) {
	ob := &a.onboarding
	available, unavailable := a.onboardingVisibleAgents()
	a.seedOnboardingDefaults()
	a.prefetchOnboardingPreviews(available)

	candidates := a.onboardingProjectCandidates()
	selectedProjCount := 0
	for _, cand := range candidates {
		if cand.Joined || ob.SelectedProjects[cand.Path] {
			selectedProjCount++
		}
	}
	anyApplied := a.onboardingHasConnectedAgent() || a.onboardingAnyProjectJoined() || a.onboardingGenerationActivated()

	ui.Column(c.Key("ob-review-root")).FillWidth().Children(func() {
		heading := ternary(anyApplied, "检查或补齐设置", "确认一下，就可以开始")
		ui.Text(c, heading).Font(kitui.FontUI).FontSize(kitui.FSTitle).FontWeight(600).TextColor(tok.Text1).LineHeight(1.3)
		ui.Text(c, "已经按这台 Mac 的情况填好建议。只有项目需要你亲自勾选——Memlane 不会读取你没选的目录。").
			Font(kitui.FontUI).FontSize(kitui.FSBody).FontWeight(400).TextColor(tok.Text2).LineHeight(1.65).Margin(kitui.Sp1, 0, 0, 0)

		// --- Section 1: Projects (top, discovered unchecked by default) ---
		projDesc := "选择要让 Memlane 记住的项目"
		if selectedProjCount > 0 {
			projDesc = fmt.Sprintf("已选 %d 个", selectedProjCount)
		}
		onboardingSectionHeader(c, tok, "项目", projDesc, nil)
		ui.Column(c.Key("ob-review-projects")).FillWidth().Radius(kitui.RadiusCard).Background(tok.Fill1).
			Border(1, tok.Border).Clip().Gap(1).Dividers(1, tok.Border).Children(func() {
			if len(candidates) == 0 {
				ui.Row(c.Key("ob-proj-empty")).FillWidth().MinHeight(48).Padding(kitui.Sp2, kitui.Sp4).
					AlignItems(ui.Center).Gap(kitui.Sp3).Children(func() {
					onboardingIconTile(c, tok, kitui.IconFolder)
					ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
						ui.Text(c, "对话记录里还没有出现过项目").Font(kitui.FontUI).FontSize(kitui.FSBody).FontWeight(500).TextColor(tok.Text1).SingleLine()
						ui.Text(c, "选择一个本机文件夹开始").Font(kitui.FontUI).FontSize(kitui.FSCaption).TextColor(tok.Text3).SingleLine()
					})
				})
			}
			for _, cand := range candidates {
				p := cand
				checked := ob.SelectedProjects[p.Path]
				row := ui.Row(c.Key("ob-proj-"+p.ID)).FillWidth().MinHeight(48).Padding(kitui.Sp2, kitui.Sp4).
					AlignItems(ui.Center).Gap(kitui.Sp3)
				if !p.Joined {
					row.Cursor(ui.CursorPointer).Background(kitui.HoverColor(row, "ob-proj-bg", ui.Transparent, tok.Hover)).
						OnClick(func() {
							setMap(&ob.SelectedProjects, p.Path, !checked)
						})
				}
				row.Children(func() {
					if p.Joined {
						onboardingStatusCircle(c, tok, "ok")
					} else {
						onboardingCheckbox(c, tok, checked)
					}
					if kind, ok := AgentKindFromName(p.AgentKind); ok {
						ui.Box(c).Size(24, 24).Shrink(0).AlignItems(ui.Center).Justify(ui.Center).Children(func() {
							agentLogo(tok, c, agentOriginalIcon(kind), 20)
						})
					} else {
						onboardingIconTile(c, tok, kitui.IconFolder)
					}
					ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
						ui.Row(c).AlignItems(ui.Center).Gap(kitui.Sp2).Children(func() {
							ui.Text(c, p.Name).Font(kitui.FontUI).FontSize(kitui.FSBody).FontWeight(500).TextColor(tok.Text1).SingleLine()
							if p.Path != "" {
								ui.Text(c, compactHomePath(p.Path)).Font(kitui.FontMono).FontSize(kitui.FSCaption).TextColor(tok.Text3).SingleLine()
							}
						})
						ui.Text(c, onboardingWorkspaceSourceText(p)).Font(kitui.FontUI).FontSize(kitui.FSCaption).TextColor(tok.Text3).SingleLine()
					})
					if p.Joined {
						ui.Text(c, "已加入").Font(kitui.FontUI).FontSize(kitui.FSFootnote).TextColor(tok.Text2).Shrink(0).SingleLine()
					}
				})
			}

			// Drag & drop / folder picker row
			dropZone := ui.Row(c.Key("ob-proj-drop")).FillWidth().MinHeight(48).Padding(kitui.Sp2, kitui.Sp4).
				AlignItems(ui.Center).Gap(kitui.Sp3)
			dragOver := dropZone.FileDragOver()
			if dragOver {
				dropZone.Background(tok.AccentSofter)
			}
			dropZone.Children(func() {
				onboardingIconTile(c, tok, kitui.IconFolder)
				ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
					title := ternary(dragOver, "松开以添加文件夹", "添加其他文件夹")
					desc := ternary(dragOver, "一次一个，加入后可在项目「管理」中改名", "或把文件夹拖到这里")
					ui.Text(c, title).Font(kitui.FontUI).FontSize(kitui.FSBody).FontWeight(500).TextColor(ternary(dragOver, tok.Accent, tok.Text1)).SingleLine()
					ui.Text(c, desc).Font(kitui.FontUI).FontSize(kitui.FSCaption).TextColor(ternary(dragOver, tok.Accent, tok.Text3)).SingleLine()
				})
				kitui.SmallButton(c, tok, "选择…", nil, a.chooseOnboardingFolder).Label("选择项目文件夹")
			})
			if files := dropZone.DroppedFiles(); len(files) > 0 {
				if len(files) > 1 {
					a.showOnboardingToast("请一次添加一个项目文件夹", false)
				} else {
					a.addOnboardingManualFolder(files[0])
				}
			}

			// Optional background historical conversation import row (default OFF)
			a.onboardingReviewHistoryRow(c, tok)
		})
		ui.Row(c.Key("ob-proj-note")).Margin(kitui.Sp2, 0, 0, 0).Gap(6).AlignItems(ui.Center).Children(func() {
			ui.Icon(c, onboardingLockIcon).FontSize(12).TextColor(tok.Text3).Shrink(0)
			ui.Text(c, "加入后，已连接的 Agent 默认可读写该项目的记忆；随时可在项目「管理」中改为只读或关闭。").
				Font(kitui.FontUI).FontSize(kitui.FSFootnote).TextColor(tok.Text3).LineHeight(1.5)
		})

		// --- Section 2: Coding Agents (switches default ON) ---
		agentSecDesc := ternary(len(available) > 0,
			"写入内置 Hooks 与 memlane-recall Skill，原配置自动备份",
			"没有检测到已安装的 Agent，安装后回来重新检测")
		onboardingSectionHeader(c, tok, "编码 Agent", agentSecDesc, func() {
			if len(available) > 0 {
				kitui.TextButton(c, tok, "查看将写入的文件", func() {
					ob.FilesSheetOpen = true
				})
			} else {
				kitui.SmallButton(c, tok, "重新检测", kitui.IconRefresh, func() {
					ob.PreviewPrefetched = nil
					a.RefreshConnections()
					a.showOnboardingToast("已重新检测本机 Agent", false)
				})
			}
		})
		ui.Column(c.Key("ob-review-agents")).FillWidth().Radius(kitui.RadiusCard).Background(tok.Fill1).
			Border(1, tok.Border).Clip().Gap(1).Dividers(1, tok.Border).Children(func() {
			for _, r := range available {
				row := r
				name := connectionName(row.Kind)
				connected := onboardingConnectionConnected(row)
				repair := needsHookRepair(row)
				actionable := onboardingRowActionable(row)
				on := actionable && ob.SelectedAgents[row.ID]
				isTraeIDE := row.Kind == "trae_ide"
				canExtract := a.integrations.availableProcessingBridge(row.Kind)

				line := ui.Row(c.Key("ob-rev-agent-"+row.ID)).FillWidth().MinHeight(48).Padding(kitui.Sp2, kitui.Sp4).
					AlignItems(ui.Center).Gap(kitui.Sp3)
				if actionable {
					line.Cursor(ui.CursorPointer).Background(kitui.HoverColor(line, "ob-ag-bg", ui.Transparent, tok.Hover)).
						OnClick(func() {
							setMap(&ob.SelectedAgents, row.ID, !on)
						})
				}
				line.Children(func() {
					ui.Box(c).Size(24, 24).Shrink(0).AlignItems(ui.Center).Justify(ui.Center).Children(func() {
						agentLogo(tok, c, agentOriginalIcon(row.Kind), 20)
					})
					ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
						ui.Row(c).AlignItems(ui.Center).Gap(kitui.Sp2).Children(func() {
							ui.Text(c, name).Font(kitui.FontUI).FontSize(kitui.FSBody).FontWeight(500).TextColor(tok.Text1).SingleLine()
							if row.HostVersion != "" {
								ui.Text(c, row.HostVersion).Font(kitui.FontMono).FontSize(kitui.FSCaption).TextColor(tok.Text3).SingleLine()
							}
						})
						desc := "自动采集 · 按需召回" + ternary(canExtract, " · 也可用于提炼", "")
						descCol := tok.Text3
						switch {
						case connected && !repair && isTraeIDE && !captureVerifiedHealthy(row):
							desc = "已连接 · 重启 TRAE CN 后生效"
							descCol = tok.Warning
						case connected && !repair:
							desc = ternary(captureVerifiedHealthy(row), "已连接 · 已生效", "已连接 · 新会话起生效")
						case repair:
							desc = "将同时修复旧版 Hooks 条目"
							descCol = tok.Warning
						case isTraeIDE:
							desc = "连接后需重启一次 TRAE CN"
						}
						ui.Text(c, desc).Font(kitui.FontUI).FontSize(kitui.FSCaption).TextColor(descCol).SingleLine()
					})
					if !actionable {
						onboardingStatusCircle(c, tok, "ok")
					} else {
						swVal := on
						kitui.Switch(c, tok, "ob-sw-"+row.ID, &swVal, "", func() {
							setMap(&ob.SelectedAgents, row.ID, swVal)
						}).Label("启用 " + name)
					}
				})
			}

			// Undetected supported agents (dimmed with install command / download entry)
			for _, r := range unavailable {
				row := r
				name := connectionName(row.Kind)
				hint := onboardingAgentInstallHints[row.Kind]
				ui.Row(c.Key("ob-rev-miss-"+row.ID)).FillWidth().MinHeight(44).Padding(kitui.Sp2, kitui.Sp4).
					AlignItems(ui.Center).Gap(kitui.Sp3).Children(func() {
					ui.Box(c).Size(24, 24).Shrink(0).Opacity(0.5).AlignItems(ui.Center).Justify(ui.Center).Children(func() {
						agentLogo(tok, c, agentOriginalIcon(row.Kind), 20)
					})
					ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
						ui.Text(c, name).Font(kitui.FontUI).FontSize(kitui.FSBody).FontWeight(500).TextColor(tok.Text3).SingleLine()
						ui.Text(c, "未安装").Font(kitui.FontUI).FontSize(kitui.FSCaption).TextColor(tok.Text4).SingleLine()
					})
					if hint.Cmd != "" {
						cmd := hint.Cmd
						kitui.SmallButton(c, tok, "安装命令", kitui.IconCopy, func() {
							c.WriteClipboard(cmd)
							a.showOnboardingToast("已复制 "+name+" 安装命令", true)
						})
					} else if hint.URL != "" {
						u := hint.URL
						lbl := firstNonEmptyText(hint.Label, "获取")
						kitui.SmallButton(c, tok, lbl, nil, func() {
							if a.host.OpenExternalURL != nil {
								_ = a.host.OpenExternalURL(u)
							}
						})
					}
				})
			}
		})

		// --- Section 3: Memory Extraction (single summary row + "更改…") ---
		onboardingSectionHeader(c, tok, "记忆提炼", "在后台把对话整理成可召回的记忆", nil)
		a.onboardingReviewProcCard(c, tok)
	})
}

func onboardingBadgePill(c *ui.Context, tok *kitui.Tokens, text string, bg, fg ui.Color) {
	ui.Row(c).Height(20).Padding(0, 6).Radius(kitui.RadiusSmall).Background(bg).
		AlignItems(ui.Center).Gap(4).Shrink(0).Children(func() {
		ui.Text(c, text).Font(kitui.FontUI).FontSize(kitui.FSCaption).FontWeight(500).TextColor(fg).SingleLine()
	})
}

func (a *Controller) onboardingReviewHistoryRow(c *ui.Context, tok *kitui.Tokens) {
	ob := &a.onboarding
	hTargets := a.onboardingHistoryTargetPaths()

	if len(hTargets) == 0 && (ob.HistoryJobRunning || ob.HistoryJobDone) {
		ui.Row(c.Key("ob-proj-history-status")).FillWidth().MinHeight(48).Padding(kitui.Sp2, kitui.Sp4).
			AlignItems(ui.Center).Gap(kitui.Sp3).Children(func() {
			onboardingIconTile(c, tok, onboardingClockIcon)
			ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
				ui.Text(c, "本机历史对话导入").Font(kitui.FontUI).FontSize(kitui.FSBody).FontWeight(500).TextColor(tok.Text1).SingleLine()
				ui.Text(c, a.onboardingHistoryStatusNote()).Font(kitui.FontUI).FontSize(kitui.FSCaption).TextColor(tok.Text3).LineHeight(1.45)
			})
			if ob.HistoryJobRunning {
				ui.Row(c).Height(22).Padding(0, kitui.Sp2).Radius(kitui.RadiusSmall).Background(tok.AccentSoft).
					AlignItems(ui.Center).Gap(5).Shrink(0).Children(func() {
					kitui.Spinner(c, tok)
					ui.Text(c, "后台运行中").Font(kitui.FontUI).FontSize(kitui.FSCaption).FontWeight(500).TextColor(tok.Accent).SingleLine()
				})
			} else {
				ui.Row(c).AlignItems(ui.Center).Gap(6).Shrink(0).Children(func() {
					kitui.StatusDot(c, tok, "ok")
					ui.Text(c, "已归档").Font(kitui.FontUI).FontSize(kitui.FSFootnote).TextColor(tok.Text2).SingleLine()
				})
			}
		})
		return
	}

	if len(hTargets) == 0 {
		row := ui.Row(c.Key("ob-proj-history")).FillWidth().MinHeight(48).Padding(kitui.Sp2, kitui.Sp4).
			AlignItems(ui.Center).Gap(kitui.Sp3).Opacity(0.55).Cursor(ui.CursorPointer).
			OnClick(func() {
				a.showOnboardingToast("请先在上方勾选至少一个要加入的项目", false)
			})
		row.Children(func() {
			onboardingIconTile(c, tok, onboardingClockIcon)
			ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
				ui.Row(c).AlignItems(ui.Center).Gap(kitui.Sp2).Children(func() {
					ui.Text(c, "同时导入本机已有的历史对话").Font(kitui.FontUI).FontSize(kitui.FSBody).FontWeight(500).TextColor(tok.Text1).SingleLine()
					onboardingBadgePill(c, tok, "默认关闭", tok.Fill2, tok.Text3)
				})
				ui.Text(c, "先勾选要加入的项目 · 会话较多时约需几分钟，也可进入后在项目「管理」中按需导入").
					Font(kitui.FontUI).FontSize(kitui.FSCaption).TextColor(tok.Text3).LineHeight(1.45)
			})
			swVal := false
			kitui.Switch(c, tok, "ob-sw-history-disabled", &swVal, "", func() {
				a.showOnboardingToast("请先在上方勾选至少一个要加入的项目", false)
			}).Disabled(true).Label("同时导入本机已有的历史对话")
		})
		return
	}

	ui.Column(c.Key("ob-proj-history-entry")).FillWidth().Gap(0).Children(func() {
		row := ui.Row(c.Key("ob-proj-history")).FillWidth().MinHeight(48).Padding(kitui.Sp2, kitui.Sp4).
			AlignItems(ui.Center).Gap(kitui.Sp3).Cursor(ui.CursorPointer)
		row.Background(kitui.HoverColor(row, "ob-hist-bg", ui.Transparent, tok.Hover)).
			OnClick(func() {
				ob.ImportHistory = !ob.ImportHistory
			})
		row.Children(func() {
			onboardingIconTile(c, tok, onboardingClockIcon)
			ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
				ui.Row(c).AlignItems(ui.Center).Gap(kitui.Sp2).Children(func() {
					ui.Text(c, "同时导入所选项目的本机历史对话").Font(kitui.FontUI).FontSize(kitui.FSBody).FontWeight(500).TextColor(tok.Text1).SingleLine()
					if ob.ImportHistory {
						onboardingBadgePill(c, tok, "约需几分钟 · 后台导入", tok.Warning.Alpha(0.14), tok.Warning)
					} else {
						onboardingBadgePill(c, tok, "默认关闭", tok.Fill2, tok.Text3)
					}
				})
				ui.Text(c, "归档 Codex、TRAE CLI、Claude Code、pi、Antigravity 已有会话供全文搜索，不消耗模型额度").
					Font(kitui.FontUI).FontSize(kitui.FSCaption).TextColor(tok.Text3).LineHeight(1.45)
			})
			swVal := ob.ImportHistory
			kitui.Switch(c, tok, "ob-sw-history", &swVal, "", func() {
				ob.ImportHistory = swVal
			}).Label("同时导入所选项目的本机历史对话")
		})

		if ob.ImportHistory {
			ui.Box(c.Key("ob-proj-history-warn")).FillWidth().Padding(0, kitui.Sp4, kitui.Sp3, kitui.Sp4+36).Children(func() {
				ui.Row(c).FillWidth().Padding(kitui.Sp2, kitui.Sp3).Gap(kitui.Sp2).Radius(kitui.Radius).
					Background(tok.Warning.Alpha(0.10)).Border(1, tok.Warning.Alpha(0.24)).AlignItems(ui.Start).Children(func() {
					ui.Box(c).Padding(2, 0, 0, 0).Shrink(0).Children(func() {
						ui.Icon(c, onboardingClockIcon).FontSize(13).TextColor(tok.Warning)
					})
					ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
						ui.Text(c, "历史会话较多时约需几分钟，将在后台导入").
							Font(kitui.FontUI).FontSize(kitui.FSFootnote).FontWeight(600).TextColor(tok.Text1).LineHeight(1.45)
						ui.Text(c, "仅在本地归档会话原文并建立全文索引，不调用大模型。点「应用」后交给守护进程在后台处理，不会阻塞向导；也可保持关闭，稍后在项目「管理」中按需导入。").
							Font(kitui.FontUI).FontSize(kitui.FSCaption).TextColor(tok.Text2).LineHeight(1.55)
					})
				})
			})
		}
	})
}

func onboardingSectionHeader(c *ui.Context, tok *kitui.Tokens, title, desc string, trailing func()) {
	ui.Row(c).FillWidth().Margin(kitui.Sp6, 0, kitui.Sp2, 0).MinHeight(22).AlignItems(ui.Center).Gap(kitui.Sp2).Children(func() {
		ui.Text(c, title).Font(kitui.FontUI).FontSize(kitui.FSBody).FontWeight(600).TextColor(tok.Text1).SingleLine()
		ui.Text(c, desc).Font(kitui.FontUI).FontSize(kitui.FSFootnote).FontWeight(400).TextColor(tok.Text3).Grow(1).MinWidth(0).SingleLine()
		if trailing != nil {
			trailing()
		}
	})
}

func (a *Controller) onboardingReviewProcCard(c *ui.Context, tok *kitui.Tokens) {
	s := &a.integrations
	procApplied := s.Generation.Active != nil && !a.onboardingProcPending()
	ui.Column(c.Key("ob-review-proc")).FillWidth().Radius(kitui.RadiusCard).Background(tok.Fill1).
		Border(1, tok.Border).Clip().Children(func() {
		ui.Row(c.Key("ob-proc-row")).FillWidth().MinHeight(56).Padding(kitui.Sp2, kitui.Sp4).
			AlignItems(ui.Center).Gap(kitui.Sp3).Children(func() {
			switch s.DraftMode {
			case "agent_bridge":
				draft := s.draftProfile()
				cliName := AgentCLIName(s.BridgeKind)
				model := firstNonEmptyText(generationAgentModelLabel(s.Generation, draft), generationDefaultModel(s.Generation, s.BridgeKind))
				ui.Box(c).Size(24, 24).Shrink(0).AlignItems(ui.Center).Justify(ui.Center).Children(func() {
					agentLogo(tok, c, agentCLIIcon(s.BridgeKind), 20)
				})
				ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
					ui.Row(c).AlignItems(ui.Center).Gap(kitui.Sp2).Children(func() {
						ui.Text(c, cliName).Font(kitui.FontUI).FontSize(kitui.FSBody).FontWeight(500).TextColor(tok.Text1).SingleLine()
						if model != "" {
							ui.Text(c, model).Font(kitui.FontMono).FontSize(kitui.FSCaption).TextColor(tok.Text3).SingleLine()
						}
					})
					modeDesc := ternary(draft.AgentModelMode == "custom", "为提炼单独选择", "跟随 CLI 设置")
					desc := "复用已登录账号，无需 API Key · " + modeDesc
					if draft.ReasoningEffort != "" {
						desc += " · 思考强度 " + draft.ReasoningEffort
					}
					ui.Text(c, desc).Font(kitui.FontUI).FontSize(kitui.FSCaption).TextColor(tok.Text3).SingleLine()
				})
			case "provider":
				prov := firstNonEmptyText(s.ProviderLabel, providerToLabel[s.draftProfile().Provider], "模型 API")
				model := firstNonEmptyText(strings.TrimSpace(s.Model), "未填写模型")
				onboardingIconTile(c, tok, onboardingAPIIcon)
				ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
					ui.Row(c).AlignItems(ui.Center).Gap(kitui.Sp2).Children(func() {
						ui.Text(c, prov).Font(kitui.FontUI).FontSize(kitui.FSBody).FontWeight(500).TextColor(tok.Text1).SingleLine()
						ui.Text(c, model).Font(kitui.FontMono).FontSize(kitui.FSCaption).TextColor(tok.Text3).SingleLine()
					})
					ui.Text(c, "直接调用模型 API · "+onboardingHostOf(s.Endpoint)).
						Font(kitui.FontUI).FontSize(kitui.FSCaption).TextColor(tok.Text3).SingleLine()
				})
			default:
				onboardingIconTile(c, tok, onboardingSparkIcon)
				ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
					ui.Text(c, "还没有选择提炼模型").Font(kitui.FontUI).FontSize(kitui.FSBody).FontWeight(500).TextColor(tok.Text1).SingleLine()
					ui.Text(c, "可接入 OpenAI、Anthropic、Gemini、兼容接口或本机 Ollama；不设置也会先保存原始记录").
						Font(kitui.FontUI).FontSize(kitui.FSCaption).TextColor(tok.Text3).SingleLine()
				})
			}

			ui.Row(c).AlignItems(ui.Center).Gap(kitui.Sp2).Shrink(0).Children(func() {
				if procApplied {
					kitui.StatusDot(c, tok, "ok")
					ui.Text(c, "已启用").Font(kitui.FontUI).FontSize(kitui.FSFootnote).TextColor(tok.Text2).SingleLine()
				}
				btnLabel := ternary(s.DraftMode == "", "选择…", "更改…")
				kitui.SmallButton(c, tok, btnLabel, nil, func() {
					a.openOnboardingProcSheet(false)
				}).Label("更改记忆提炼方式")
			})
		})
	})
}
