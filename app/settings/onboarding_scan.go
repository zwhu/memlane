package settings

import (
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/api"
	kitui "github.com/zwhu/memlane/kit/ui"
)

func (a *Controller) loadOnboardingDiscoveredWorkspaces() {
	ob := &a.onboarding
	client, ok := a.accessClient()
	if !ok || ob.WorkspacesLoading || !a.canDispatch() {
		return
	}
	ob.WorkspacesLoading = true
	ob.WorkspacesError = ""
	ob.WorkspacesRequest++
	reqID := ob.WorkspacesRequest
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		apiCl, err := client.apiClient()
		var rows []api.DiscoveredWorkspace
		if err == nil {
			rows, err = apiCl.DiscoveredWorkspaces(ctx)
			if status, ok := HTTPStatusCode(err); ok && status == http.StatusNotFound {
				rows, err = nil, nil
			}
		}
		a.dispatch(func() {
			if ob.WorkspacesRequest != reqID {
				return
			}
			ob.WorkspacesLoading = false
			ob.WorkspacesLoaded = true
			if err != nil {
				ob.WorkspacesError = ControlUserError(err)
				return
			}
			ob.Discovered = rows
		})
	}()
}

func (a *Controller) onboardingScanStatus() (engineOK, engineFail, agentsDone, projectsDone, cliDone bool) {
	s := &a.environment
	engineFail = s.Error != "" && !s.Busy && a.onboardingNeedsRuntime()
	engineOK = !a.onboardingNeedsRuntime() && !engineFail
	if !engineOK {
		return false, engineFail, false, false, false
	}
	agentsDone = a.integrations.ConnectionsLoaded || a.integrations.ConnectionsError != ""
	projectsDone = a.onboarding.WorkspacesLoaded || a.onboarding.WorkspacesError != ""
	cliDone = a.integrations.GenerationLoaded || a.integrations.GenerationError != ""
	return engineOK, false, agentsDone, projectsDone, cliDone
}

func (a *Controller) onboardingScanComplete() bool {
	engineOK, engineFail, agentsDone, projectsDone, cliDone := a.onboardingScanStatus()
	return engineOK && !engineFail && agentsDone && projectsDone && cliDone
}

func (a *Controller) onboardingAvailableCLIs() []generationProfileItem {
	s := &a.integrations
	groups := generationWorkspaceGroups(s.Generation, "agent_bridge", false)
	var items []generationProfileItem
	for _, g := range groups {
		for _, item := range g.Items {
			if s.availableProcessingBridge(item.Icon) {
				items = append(items, item)
			}
		}
	}
	return items
}

func (a *Controller) onboardingScanBody(c *ui.Context, tok *kitui.Tokens) {
	s := &a.environment
	if a.onboardingNeedsRuntime() && !s.Busy && !s.AutoStartAttempted && a.canDispatch() {
		a.ensureLocalRuntimeStarted()
	}

	engineOK, engineFail, agentsDone, projectsDone, cliDone := a.onboardingScanStatus()
	availableAgents, _ := a.onboardingVisibleAgents()
	candidates := a.onboardingProjectCandidates()
	clis := a.onboardingAvailableCLIs()
	allDone := engineOK && !engineFail && agentsDone && projectsDone && cliDone

	if allDone {
		a.seedOnboardingDefaults()
	}

	ui.Column(c.Key("ob-scan-root")).FillWidth().AlignItems(ui.Center).Children(func() {
		if a.host.BrandMark != nil {
			ui.Image(c, a.host.BrandMark).Size(72, 72).Fit(ui.Contain).Margin(0, 0, kitui.Sp5, 0)
		}
		ui.Text(c, "换个 Agent，接着做。").Font(kitui.FontUI).FontSize(kitui.FSTitle).FontWeight(600).
			TextColor(tok.Text1).LineHeight(1.3).SingleLine()
		ui.Text(c, "Memlane 为你的每个项目积累记忆。\n无论下次用哪个编码 Agent，都能接着上次的进度。").
			Font(kitui.FontUI).FontSize(kitui.FSReading).FontWeight(400).TextColor(tok.Text2).
			LineHeight(1.7).TextAlign(ui.Center).MaxWidth(440).Margin(kitui.Sp2, 0, 0, 0)

		// 4-row real detection status group
		scanRow := func(key string, icon *ui.SVG, label, state string, renderValue func()) {
			ui.Row(c.Key(key)).FillWidth().MinHeight(44).Padding(kitui.Sp2, kitui.Sp4).
				AlignItems(ui.Center).Gap(kitui.Sp3).Children(func() {
				onboardingStatusCircle(c, tok, state)
				onboardingIconTile(c, tok, icon)
				ui.Text(c, label).Font(kitui.FontUI).FontSize(kitui.FSBody).FontWeight(400).
					TextColor(tok.Text2).Grow(1).MinWidth(0).SingleLine()
				renderValue()
			})
		}

		ui.Column(c.Key("ob-scan-group")).FillWidth().Margin(kitui.Sp8, 0, 0, 0).
			Radius(kitui.RadiusCard).Background(tok.Fill1).Border(1, tok.Border).
			Clip().Gap(1).Dividers(1, tok.Border).Children(func() {
			// Row 1: Local memory engine
			row1State := "run"
			if engineFail {
				row1State = "fail"
			} else if engineOK {
				row1State = "ok"
			}
			scanRow("ob-scan-engine", onboardingEngineIcon, "本地记忆引擎", row1State, func() {
				switch {
				case engineFail:
					ui.Text(c, "启动失败").Font(kitui.FontUI).FontSize(kitui.FSFootnote).FontWeight(500).TextColor(tok.Danger).SingleLine()
				case engineOK:
					ui.Text(c, "内嵌 SQLite · 已启动").Font(kitui.FontUI).FontSize(kitui.FSFootnote).FontWeight(400).TextColor(tok.Text1).SingleLine()
				default:
					ui.Text(c, "正在初始化本地记忆引擎…").Font(kitui.FontUI).FontSize(kitui.FSFootnote).FontWeight(400).TextColor(tok.Text4).SingleLine()
				}
			})

			// Row 2: Coding Agents
			row2State := "wait"
			if engineOK {
				row2State = ternary(agentsDone, "ok", "run")
			}
			scanRow("ob-scan-agents", onboardingTerminalIcon, "编码 Agent", row2State, func() {
				switch {
				case engineFail:
					ui.Text(c, "等待引擎").Font(kitui.FontUI).FontSize(kitui.FSFootnote).TextColor(tok.Text4).SingleLine()
				case !engineOK:
					ui.Text(c, "—").Font(kitui.FontUI).FontSize(kitui.FSFootnote).TextColor(tok.Text4).SingleLine()
				case !agentsDone:
					ui.Text(c, "检测中…").Font(kitui.FontUI).FontSize(kitui.FSFootnote).TextColor(tok.Text4).SingleLine()
				case len(availableAgents) > 0:
					ui.Row(c).AlignItems(ui.Center).Gap(6).Shrink(0).Children(func() {
						ui.Row(c).AlignItems(ui.Center).Gap(4).Children(func() {
							for _, ag := range availableAgents[:min(5, len(availableAgents))] {
								agentLogo(tok, c, agentOriginalIcon(ag.Kind), 16)
							}
						})
						ui.Text(c, fmt.Sprintf("%d 个", len(availableAgents))).Font(kitui.FontUI).FontSize(kitui.FSFootnote).FontWeight(400).TextColor(tok.Text1).SingleLine()
					})
				default:
					ui.Text(c, "未检测到").Font(kitui.FontUI).FontSize(kitui.FSFootnote).TextColor(tok.Text2).SingleLine()
				}
			})

			// Row 3: Projects discovered in conversations / history
			row3State := "wait"
			if engineOK {
				row3State = ternary(projectsDone, "ok", "run")
			}
			scanRow("ob-scan-projects", kitui.IconFolder, "对话里出现过的项目", row3State, func() {
				switch {
				case engineFail:
					ui.Text(c, "等待引擎").Font(kitui.FontUI).FontSize(kitui.FSFootnote).TextColor(tok.Text4).SingleLine()
				case !engineOK:
					ui.Text(c, "—").Font(kitui.FontUI).FontSize(kitui.FSFootnote).TextColor(tok.Text4).SingleLine()
				case !projectsDone:
					ui.Text(c, "检测中…").Font(kitui.FontUI).FontSize(kitui.FSFootnote).TextColor(tok.Text4).SingleLine()
				case len(candidates) > 0:
					ui.Text(c, fmt.Sprintf("%d 个", len(candidates))).Font(kitui.FontUI).FontSize(kitui.FSFootnote).TextColor(tok.Text1).SingleLine()
				default:
					ui.Text(c, "暂无").Font(kitui.FontUI).FontSize(kitui.FSFootnote).TextColor(tok.Text2).SingleLine()
				}
			})

			// Row 4: Local CLIs available for extraction
			row4State := "wait"
			if engineOK {
				row4State = ternary(cliDone, "ok", "run")
			}
			scanRow("ob-scan-cli", onboardingSparkIcon, "可用于提炼的本机 CLI", row4State, func() {
				switch {
				case engineFail:
					ui.Text(c, "等待引擎").Font(kitui.FontUI).FontSize(kitui.FSFootnote).TextColor(tok.Text4).SingleLine()
				case !engineOK:
					ui.Text(c, "—").Font(kitui.FontUI).FontSize(kitui.FSFootnote).TextColor(tok.Text4).SingleLine()
				case !cliDone:
					ui.Text(c, "检测中…").Font(kitui.FontUI).FontSize(kitui.FSFootnote).TextColor(tok.Text4).SingleLine()
				case len(clis) > 0:
					names := make([]string, 0, len(clis))
					for _, cli := range clis {
						names = append(names, AgentCLIName(cli.Icon))
					}
					ui.Text(c, strings.Join(names, "、")).Font(kitui.FontUI).FontSize(kitui.FSFootnote).TextColor(tok.Text1).SingleLine()
				default:
					ui.Text(c, "未检测到，可改用模型 API").Font(kitui.FontUI).FontSize(kitui.FSFootnote).TextColor(tok.Text2).SingleLine()
				}
			})
		})

		// Engine startup failure card
		if engineFail {
			ui.Row(c.Key("ob-scan-engine-error")).FillWidth().Margin(kitui.Sp3, 0, 0, 0).
				Padding(kitui.Sp3, kitui.Sp4).Gap(kitui.Sp3).AlignItems(ui.Center).
				Radius(kitui.RadiusCard).Background(tok.Danger.Alpha(0.10)).Children(func() {
				ui.Column(c).Grow(1).MinWidth(0).Gap(kitui.Sp1).Children(func() {
					ui.Text(c, "本地记忆服务未能启动").Font(kitui.FontUI).FontSize(kitui.FSBody).FontWeight(500).TextColor(tok.Danger).SingleLine()
					ui.Text(c, s.Error).Font(kitui.FontUI).FontSize(kitui.FSCaption).FontWeight(400).TextColor(tok.Text2).LineHeight(1.55)
				})
				ui.Row(c).Gap(kitui.Sp2).AlignItems(ui.Center).Shrink(0).Children(func() {
					kitui.SmallButton(c, tok, "复制诊断", kitui.IconCopy, func() {
						c.WriteClipboard(a.ServiceDiagnosticText() + "\nerror: " + s.Error)
						a.showOnboardingToast("已复制脱敏诊断，可交给 Agent 排查", true)
					})
					kitui.SmallPrimaryButton(c, tok, "重试", a.ensureLocalRuntimeStarted)
				})
			})
		}

		// Primary CTA + defer button
		ui.Column(c.Key("ob-scan-cta")).Margin(kitui.Sp8, 0, 0, 0).Gap(kitui.Sp2).AlignItems(ui.Center).Children(func() {
			if !engineFail {
				ctaLabel := ternary(allDone, "查看建议设置", "正在检查这台 Mac…")
				kitui.PrimaryButton(c, tok, ctaLabel, func() {
					a.goOnboardingStage(onboardingStageReview)
				}).Height(36).Padding(0, kitui.Sp5).Disabled(!allDone)
			}
			kitui.GhostButton(c, tok, "稍后设置，先进入 Memlane", nil, a.deferOnboarding).
				Disabled(s.Busy)
		})

		// Local-only assurance note
		ui.Row(c.Key("ob-scan-local-note")).Margin(kitui.Sp4, 0, 0, 0).Gap(6).AlignItems(ui.Center).Children(func() {
			ui.Icon(c, onboardingLockIcon).FontSize(12).TextColor(tok.Text3).Shrink(0)
			ui.Text(c, "全程在本机完成，不需要下载任何组件").Font(kitui.FontUI).FontSize(kitui.FSFootnote).FontWeight(400).TextColor(tok.Text3).SingleLine()
		})
	})
}

func (a *Controller) onboardingProjectCandidates() []onboardingProjectCandidate {
	ob := &a.onboarding
	seen := map[string]bool{}
	var out []onboardingProjectCandidate

	// 1. Already registered projects (shown as joined)
	for _, p := range a.access.Directory.Projects {
		if p.IsProtected() {
			continue
		}
		path := ""
		if len(p.Aliases) > 0 {
			path = filepath.Clean(strings.TrimSpace(p.Aliases[0]))
		}
		if path != "" {
			seen[path] = true
		}
		out = append(out, onboardingProjectCandidate{
			ID:     "joined:" + p.ID,
			Name:   p.Name,
			Path:   path,
			Joined: true,
		})
	}
	if len(out) == 0 {
		for _, p := range a.config.Projects {
			path := filepath.Clean(strings.TrimSpace(p.Path))
			if path != "" {
				seen[path] = true
			}
			out = append(out, onboardingProjectCandidate{
				ID:     "joined:" + p.ID,
				Name:   p.Name,
				Path:   path,
				Joined: true,
			})
		}
	}

	// 2. Discovered workspaces (default UNCHECKED)
	for _, ws := range ob.Discovered {
		clean := filepath.Clean(strings.TrimSpace(ws.Path))
		if clean == "" || !filepath.IsAbs(clean) || seen[clean] {
			continue
		}
		seen[clean] = true
		name := strings.TrimSpace(ws.Name)
		if name == "" {
			name = filepath.Base(clean)
		}
		out = append(out, onboardingProjectCandidate{
			ID:         "ws:" + clean,
			Name:       name,
			Path:       clean,
			AgentKind:  ws.AgentKind,
			AgentID:    ws.AgentID,
			LastSource: ws.LastSource,
		})
	}

	// 3. Manually chosen / dropped folders (default CHECKED)
	for _, mp := range ob.ManualProjects {
		clean := filepath.Clean(strings.TrimSpace(mp.Path))
		if clean == "" || seen[clean] {
			continue
		}
		seen[clean] = true
		out = append(out, mp)
	}
	return out
}
