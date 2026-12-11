package settings

import (
	"fmt"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/api"
	kitui "github.com/zwhu/memlane/kit/ui"
)

func (a *Controller) onboardingConnectedAgents() []AgentConnection {
	var out []AgentConnection
	for _, row := range a.integrations.Connections.Connections {
		if isAgentVisibleInBeta(row) && onboardingConnectionConnected(row) {
			out = append(out, row)
		}
	}
	return out
}

func (a *Controller) onboardingSelectedTryAgent(connected []AgentConnection) (AgentConnection, bool) {
	if len(connected) == 0 {
		return AgentConnection{}, false
	}
	for _, row := range connected {
		if row.ID == a.onboarding.TryAgentID {
			return row, true
		}
	}
	return connected[0], true
}

func onboardingSecondAgent(connected []AgentConnection, primary AgentConnection) AgentConnection {
	for _, row := range connected {
		if row.ID != primary.ID && row.Kind != "trae_ide" {
			return row
		}
	}
	for _, row := range connected {
		if row.ID != primary.ID {
			return row
		}
	}
	return primary
}

func (a *Controller) onboardingFirstProject() (string, string, bool) {
	for _, p := range a.access.Directory.Projects {
		if !p.IsProtected() {
			return p.ID, p.Name, true
		}
	}
	for _, p := range a.config.Projects {
		return p.ID, p.Name, true
	}
	return "", "", false
}

func firstMemoryProgressRank(p api.FirstMemoryProgress) int {
	switch p.State {
	case "captured":
		return 2
	case "queued":
		return 3
	case "processing":
		return 4
	case "publishing":
		return 5
	case "ready":
		if p.CrossAgentRecalled {
			return 7
		}
		return 6
	default:
		return 0
	}
}

func (a *Controller) onboardingTryBody(c *ui.Context, tok *kitui.Tokens) {
	connected := a.onboardingConnectedAgents()
	tryAg, hasAgent := a.onboardingSelectedTryAgent(connected)
	_, projName, hasProj := a.onboardingFirstProject()

	if !hasAgent || !hasProj {
		ui.Column(c.Key("ob-try-missing")).Fill().AlignItems(ui.Center).Justify(ui.Center).Padding(kitui.Sp8).Children(func() {
			ui.Column(c).MaxWidth(onboardingNarrowWidth).AlignItems(ui.Center).Gap(kitui.Sp2).Children(func() {
				ui.Text(c, "还差一步").Font(kitui.FontUI).FontSize(kitui.FSTitle).FontWeight(600).TextColor(tok.Text1)
				msg := ternary(!hasProj, "Memlane 只采集你加入的项目。回到确认页勾选一个项目，就能开始试了。", "需要先连接一个编码 Agent。回到确认页打开一个 Agent，就能开始试了。")
				ui.Text(c, msg).Font(kitui.FontUI).FontSize(kitui.FSBody).TextColor(tok.Text2).LineHeight(1.6).TextAlign(ui.Center)
				ui.Box(c).Margin(kitui.Sp4, 0, 0, 0).Children(func() {
					kitui.PrimaryButton(c, tok, "返回确认", func() {
						a.goOnboardingStage(onboardingStageReview)
					}).Height(32).Padding(0, kitui.Sp4)
				})
			})
		})
		return
	}

	a.ensureOnboardingFirstMemorySince()
	a.pollFirstMemoryInterval(c, 2*time.Second)

	probe := a.firstMemory.probe
	p := api.FirstMemoryProgress{}
	probeFailed := false
	if probe != nil {
		p = probe.progress
		probeFailed = probe.failed
	}

	recallAg := onboardingSecondAgent(connected, tryAg)
	rank := firstMemoryProgressRank(p)
	isErrState := p.State == "failed" || p.State == "capture_failed" || p.State == "publish_failed" || p.State == "no_memory" || p.State == "unknown"
	s1Done := rank >= 1 || isErrState
	s2Done := rank >= 2 || isErrState
	s3Done := rank >= 7
	ready := rank >= 6

	ui.Row(c.Key("ob-try-wrap-center")).Fill().Justify(ui.Center).Padding(kitui.Sp8, kitui.Sp8, kitui.Sp6, kitui.Sp8).Children(func() {
		ui.Row(c.Key("ob-try-grid")).FillWidth().MaxWidth(onboardingTryWidth).FillHeight().Gap(kitui.Sp10).AlignItems(ui.Stretch).Children(func() {
			// Left column (420px): 3-step guided actions
			ui.Column(c.Key("ob-try-left")).Width(420).Shrink(0).Children(func() {
				ui.Text(c, "试一下：让 Agent 记住一件事").Font(kitui.FontUI).FontSize(kitui.FSTitle).FontWeight(600).TextColor(tok.Text1).LineHeight(1.3)
				ui.Text(c, "感受 Memlane 最快的方式，大约一分钟。随时可以跳过。").
					Font(kitui.FontUI).FontSize(kitui.FSBody).TextColor(tok.Text2).LineHeight(1.65).Margin(kitui.Sp1, 0, 0, 0)

				stepRow := func(num int, done, now, later bool, body func()) {
					row := ui.Row(c.Key(fmt.Sprintf("ob-try-step-%d", num))).FillWidth().Padding(kitui.Sp4, 0).Gap(kitui.Sp3).AlignItems(ui.Start)
					if num > 1 {
						row.BorderWidth(1, 0, 0, 0).BorderColor(tok.Border)
					}
					if later {
						row.Opacity(0.45)
					}
					row.Children(func() {
						bg, fg := tok.Fill2, tok.Text2
						if done {
							bg, fg = tok.OK, tok.OnAccent
						} else if now {
							bg, fg = tok.Accent, tok.OnAccent
						}
						ui.Box(c).Size(22, 22).Radius(11).Shrink(0).Background(bg).AlignItems(ui.Center).Justify(ui.Center).Children(func() {
							if done {
								ui.Icon(c, kitui.IconCheck).FontSize(11).TextColor(fg)
							} else {
								ui.Text(c, fmt.Sprintf("%d", num)).Font(kitui.FontMono).FontSize(kitui.FSCaption).FontWeight(600).TextColor(fg).SingleLine()
							}
						})
						ui.Column(c).Grow(1).MinWidth(0).Gap(kitui.Sp2).Children(body)
					})
				}

				ui.Column(c.Key("ob-try-steps")).FillWidth().Margin(kitui.Sp6, 0, 0, 0).Children(func() {
					// Step 1: Select agent & start new session
					stepRow(1, s1Done, !s1Done, false, func() {
						ui.Text(c, fmt.Sprintf("在 %s 里，用 %s 新开一个会话", projName, connectionName(tryAg.Kind))).
							Font(kitui.FontUI).FontSize(kitui.FSBody).FontWeight(500).TextColor(tok.Text1).LineHeight(1.5)
						ui.Row(c.Key("ob-try-chips")).FillWidth().Wrap().Gap(6).Children(func() {
							for _, ag := range connected {
								item := ag
								on := item.ID == tryAg.ID
								chip := ui.ButtonBase(c.Key("ob-try-chip-"+item.ID)).Role(ui.RoleButton).Label(connectionName(item.Kind)).
									Height(26).Padding(0, kitui.Sp2).Gap(6).Radius(13).AlignItems(ui.Center).Shrink(0).
									Cursor(ui.CursorPointer).Disabled(rank >= 1)
								if on {
									chip.Background(tok.AccentSoft).Border(1, tok.Accent)
								} else {
									chip.Background(tok.BgElevated).Border(1, tok.BorderStrong)
								}
								chip.OnClick(func() {
									a.onboarding.TryAgentID = item.ID
								}).Children(func() {
									agentLogo(tok, c, agentOriginalIcon(item.Kind), 14)
									ui.Text(c, connectionName(item.Kind)).Font(kitui.FontUI).FontSize(kitui.FSFootnote).
										FontWeight(ternary(on, 500, 400)).TextColor(ternary(on, tok.Accent, tok.Text1)).SingleLine()
								})
							}
						})
						sub := "已经打开的旧会话不会加载新配置。"
						subCol := tok.Text3
						if tryAg.Kind == "trae_ide" {
							sub = "TRAE CN 需要先 ⌘Q 完全退出并重启一次。"
							subCol = tok.Warning
						}
						ui.Text(c, sub).Font(kitui.FontUI).FontSize(kitui.FSFootnote).TextColor(subCol).LineHeight(1.5)
					})

					// Step 2: Send a clear convention
					stepRow(2, s2Done, s1Done && !s2Done, false, func() {
						ui.Text(c, "发一句带明确结论的话").Font(kitui.FontUI).FontSize(kitui.FSBody).FontWeight(500).TextColor(tok.Text1).LineHeight(1.5)
						onboardingQuoteBox(c, tok, "ob-quote-sample", onboardingSampleConvention, func() {
							c.WriteClipboard(onboardingSampleConvention)
							a.showOnboardingToast("已复制示例话术", true)
						})
					})

					// Step 3: Ask another Agent
					stepRow(3, s3Done, ready && !s3Done, !ready, func() {
						ui.Text(c, "换一个 Agent，问问它").Font(kitui.FontUI).FontSize(kitui.FSBody).FontWeight(500).TextColor(tok.Text1).LineHeight(1.5)
						onboardingQuoteBox(c, tok, "ob-quote-recall", onboardingSampleRecallQ, func() {
							c.WriteClipboard(onboardingSampleRecallQ)
							a.showOnboardingToast("已复制提问", true)
						})
						sub := fmt.Sprintf("在 %s 里新开会话提问——它从没听过这件事。", connectionName(recallAg.Kind))
						if recallAg.ID == tryAg.ID {
							sub = fmt.Sprintf("在 %s 里再开一个新会话提问。", connectionName(recallAg.Kind))
						}
						ui.Text(c, sub).Font(kitui.FontUI).FontSize(kitui.FSFootnote).TextColor(tok.Text3).LineHeight(1.5)
					})
				})
			})

			// Right column: Live monitor panel
			a.onboardingTryLivePanel(c, tok, projName, tryAg, recallAg, p, probeFailed, rank)
		})
	})
}

func onboardingQuoteBox(c *ui.Context, tok *kitui.Tokens, key, text string, onCopy func()) {
	ui.Row(c.Key(key)).FillWidth().Padding(kitui.Sp1, kitui.Sp2, kitui.Sp1, kitui.Sp3).Gap(kitui.Sp2).
		AlignItems(ui.Center).Radius(kitui.Radius).Background(tok.Fill1).Border(1, tok.Border).Children(func() {
		ui.Text(c, text).Font(kitui.FontUI).FontSize(kitui.FSBody).TextColor(tok.Text1).Grow(1).MinWidth(0).LineHeight(1.5)
		kitui.SmallButton(c, tok, "复制", kitui.IconCopy, onCopy)
	})
}

func (a *Controller) onboardingTryLivePanel(c *ui.Context, tok *kitui.Tokens, projName string, tryAg, recallAg AgentConnection, p api.FirstMemoryProgress, probeFailed bool, rank int) {
	isLive := !probeFailed && p.State != "ready" && p.State != "no_memory" && p.State != "failed" && p.State != "capture_failed" && p.State != "publish_failed"
	sourceAgentName := connectionName(tryAg.Kind)
	if p.AgentKind != "" {
		sourceAgentName = AgentLabel(p.AgentKind)
	} else if p.AgentID != "" {
		sourceAgentName = AgentLabel(p.AgentID)
	}
	recallAgentName := connectionName(recallAg.Kind)
	if p.RecallAgentKind != "" {
		recallAgentName = AgentLabel(p.RecallAgentKind)
	} else if p.RecallAgentID != "" {
		recallAgentName = AgentLabel(p.RecallAgentID)
	}

	ui.Column(c.Key("ob-live-panel")).Grow(1).MinWidth(0).FillHeight().Radius(kitui.RadiusCard).
		Background(tok.Fill1).Border(1, tok.Border).Clip().Children(func() {
		// Header
		ui.Row(c.Key("ob-live-head")).FillWidth().Height(40).Shrink(0).Padding(0, kitui.Sp4).Gap(kitui.Sp2).
			AlignItems(ui.Center).BorderWidth(0, 0, 1, 0).BorderColor(tok.Border).Children(func() {
			ui.Text(c, "实时").Font(kitui.FontUI).FontSize(kitui.FSFootnote).TextColor(tok.Text2).SingleLine()
			ui.Text(c, "·").Font(kitui.FontUI).FontSize(kitui.FSFootnote).TextColor(tok.Text4).SingleLine()
			ui.Text(c, projName).Font(kitui.FontUI).FontSize(kitui.FSFootnote).FontWeight(500).TextColor(tok.Text1).SingleLine()
			ui.Spacer(c)
			dotState, statusText := "run", "监听中"
			if p.State == "ready" {
				dotState, statusText = "ok", "已完成"
			} else if !isLive {
				dotState, statusText = "warn", "已停止"
			}
			kitui.StatusDot(c, tok, dotState)
			ui.Text(c, statusText).Font(kitui.FontUI).FontSize(kitui.FSFootnote).TextColor(tok.Text3).SingleLine()
		})

		// Body
		ui.Scroll(c.Key("ob-live-body")).Grow(1).MinHeight(0).FillWidth().TrackScroll(&a.onboarding.TryScroll).Children(func() {
			ui.Column(c).FillWidth().Padding(kitui.Sp4).Gap(kitui.Sp3).Children(func() {
				if probeFailed {
					a.onboardingLiveEvent(c, tok, "ev-unavail", "fail", kitui.IconClose, "暂时读不到进度",
						"本地服务读取失败，不代表采集停止；稍后会自动重试。", func() {
							kitui.SmallButton(c, tok, "重新读取", kitui.IconRefresh, func() {
								if a.firstMemory.probe != nil {
									a.firstMemory.probe.next = time.Time{}
								}
							})
						})
					return
				}

				if rank == 0 && p.State != "no_memory" && p.State != "failed" && p.State != "capture_failed" && p.State != "publish_failed" && p.State != "unknown" {
					ui.Column(c.Key("ob-live-waiting")).FillWidth().Padding(kitui.Sp10, kitui.Sp4).Gap(kitui.Sp3).AlignItems(ui.Center).Children(func() {
						if a.host.BrandMark != nil {
							ui.Image(c, a.host.BrandMark).Size(44, 44).Fit(ui.Contain)
						}
						ui.Text(c, "正在等待 "+connectionName(tryAg.Kind)+" 的新会话…").
							Font(kitui.FontUI).FontSize(kitui.FSBody).FontWeight(500).TextColor(tok.Text2).SingleLine()
						ui.Text(c, "只会采集 "+projName+" 里的对话。其他目录不会被读取。").
							Font(kitui.FontUI).FontSize(kitui.FSFootnote).TextColor(tok.Text3).TextAlign(ui.Center).MaxWidth(300).LineHeight(1.55)
					})
					return
				}

				hasProc := a.onboardingGenerationActivated()
				isErr := p.State == "no_memory" || p.State == "failed" || p.State == "capture_failed" || p.State == "publish_failed" || p.State == "unknown"

				if rank >= 1 || isErr {
					a.onboardingLiveEvent(c, tok, "ev-sess", "", onboardingCaptureIcon, sourceAgentName+" 新会话", projName+" · 已加入的项目，开始采集", nil)
				}
				if rank >= 2 || isErr {
					a.onboardingLiveEvent(c, tok, "ev-cap", "", onboardingCaptureIcon, "已采集对话", "已写入本地归档，准备提炼", nil)
				}
				if p.State == "capture_failed" {
					a.onboardingLiveEvent(c, tok, "ev-cap-fail", "fail", kitui.IconClose, "这条会话采集失败", "可在项目「管理」中查看原因。", nil)
					return
				}
				if rank >= 3 || p.State == "no_memory" || p.State == "failed" || p.State == "publish_failed" || p.State == "unknown" {
					sub := "已进入后台提炼队列"
					if hasProc {
						lbl := generationLabel(a.integrations.Generation, a.integrations.Generation.Active)
						if lbl != "" && lbl != "尚未配置" {
							sub = "将由 " + lbl + " 处理"
						}
					} else {
						sub = "还没有设置提炼模型：对话已保存为原始记录"
					}
					a.onboardingLiveEvent(c, tok, "ev-queue", "", onboardingClockIcon, "排队等待提炼", sub, nil)
				}
				if !hasProc && p.State != "ready" {
					a.onboardingLiveEvent(c, tok, "ev-no-proc", "warn", onboardingBangIcon, "设置提炼后才会生成记忆",
						"已采集的对话不会丢，配置后自动补上。", func() {
							kitui.SmallButton(c, tok, "去设置", nil, func() {
								a.goOnboardingStage(onboardingStageReview)
							})
						})
					return
				}
				if p.State == "failed" || p.State == "publish_failed" || p.State == "unknown" {
					title := "这条会话提炼失败"
					sub := "会话保存在原始记录里，可在项目「管理」中查看原因并重试。"
					if p.State == "publish_failed" {
						title = "记忆目录更新失败"
					} else if p.State == "unknown" {
						title = "这条会话的提炼结果待核对"
					}
					a.onboardingLiveEvent(c, tok, "ev-fail", "fail", kitui.IconClose, title, sub, nil)
					return
				}
				if rank >= 4 || p.State == "no_memory" {
					procSub := generationLabel(a.integrations.Generation, a.integrations.Generation.Active)
					if procSub == "尚未配置" {
						procSub = ""
					}
					if rank == 4 {
						a.onboardingLiveSpinnerEvent(c, tok, "ev-proc", "正在提炼…", procSub)
					} else {
						a.onboardingLiveEvent(c, tok, "ev-proc", "", onboardingSparkIcon, "提炼完成", procSub, nil)
					}
				}
				if p.State == "no_memory" {
					a.onboardingLiveEvent(c, tok, "ev-nomem", "warn", onboardingBangIcon, "这次没有生成记忆",
						"闲聊或没有明确结论时不会生成。换一句带明确约定的话再试一次。", nil)
					return
				}
				if rank >= 5 {
					if rank == 5 {
						a.onboardingLiveSpinnerEvent(c, tok, "ev-pub", "正在写入项目记忆…", "")
					} else {
						a.onboardingLiveEvent(c, tok, "ev-pub", "", kitui.IconCheck, "已写入项目记忆", "", nil)
					}
				}
				if rank >= 6 {
					a.onboardingLiveMemoryCard(c, tok, projName, sourceAgentName, p)
				}
				if p.Recalled {
					qText := firstNonEmptyText(p.RecallQuery, onboardingSampleRecallQ)
					sub := fmt.Sprintf("“%s” → 命中 1 条记忆", qText)
					a.onboardingLiveEvent(c, tok, "ev-recall", "", kitui.IconRecall,
						recallAgentName+" 新会话 · 调用 memlane-recall", sub, nil)
				}
			})
		})

		// Bottom Aha bar when cross-agent recall is confirmed
		if p.State == "ready" && p.CrossAgentRecalled {
			ui.Row(c.Key("ob-live-aha")).FillWidth().Padding(kitui.Sp3, kitui.Sp4).Gap(kitui.Sp3).
				AlignItems(ui.Center).BorderWidth(1, 0, 0, 0).BorderColor(tok.Border).
				Background(tok.OK.Alpha(0.08)).Shrink(0).Children(func() {
				onboardingStatusCircle(c, tok, "ok")
				ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
					ui.Text(c, "换个 Agent，接着做。").Font(kitui.FontUI).FontSize(kitui.FSBody).FontWeight(600).TextColor(tok.Text1).SingleLine()
					ui.Text(c, "这条约定会在所有已连接 Agent 的新会话里按需出现。").Font(kitui.FontUI).FontSize(kitui.FSFootnote).TextColor(tok.Text2).SingleLine()
				})
			})
		}
	})
}

func (a *Controller) onboardingLiveEvent(c *ui.Context, tok *kitui.Tokens, key, tone string, icon *ui.SVG, title, sub string, action func()) {
	txtCol := tok.Text1
	icCol := tok.Text3
	if tone == "warn" {
		txtCol, icCol = tok.Warning, tok.Warning
	} else if tone == "fail" {
		txtCol, icCol = tok.Danger, tok.Danger
	}
	ui.Row(c.Key(key)).FillWidth().Gap(kitui.Sp3).AlignItems(ui.Start).Children(func() {
		ui.Box(c).Size(20, 20).Shrink(0).AlignItems(ui.Center).Justify(ui.Center).Children(func() {
			ui.Icon(c, icon).FontSize(13).TextColor(icCol)
		})
		ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
			ui.Text(c, title).Font(kitui.FontUI).FontSize(kitui.FSBody).FontWeight(400).TextColor(txtCol).LineHeight(1.45)
			if sub != "" {
				ui.Text(c, sub).Font(kitui.FontUI).FontSize(kitui.FSFootnote).TextColor(tok.Text3).LineHeight(1.5)
			}
			if action != nil {
				ui.Row(c).Margin(kitui.Sp1, 0, 0, 0).Children(action)
			}
		})
	})
}

func (a *Controller) onboardingLiveSpinnerEvent(c *ui.Context, tok *kitui.Tokens, key, title, sub string) {
	ui.Row(c.Key(key)).FillWidth().Gap(kitui.Sp3).AlignItems(ui.Start).Children(func() {
		ui.Box(c).Size(20, 20).Shrink(0).AlignItems(ui.Center).Justify(ui.Center).Children(func() {
			kitui.Spinner(c, tok)
		})
		ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
			ui.Text(c, title).Font(kitui.FontUI).FontSize(kitui.FSBody).FontWeight(500).TextColor(tok.Text1).LineHeight(1.45)
			if sub != "" {
				ui.Text(c, sub).Font(kitui.FontUI).FontSize(kitui.FSFootnote).TextColor(tok.Text3).LineHeight(1.5)
			}
		})
	})
}

func (a *Controller) onboardingLiveMemoryCard(c *ui.Context, tok *kitui.Tokens, projName, agentName string, p api.FirstMemoryProgress) {
	title := firstNonEmptyText(strings.TrimSpace(p.DocTitle), "第一条项目记忆")
	preview := strings.TrimSpace(p.DocPreview)
	category := firstNonEmptyText(strings.TrimSpace(p.DocCategory), "项目记忆")
	recallText := fmt.Sprintf("召回 %d 次", p.RecallCount)

	card := ui.Column(c.Key("ob-live-mem-card")).FillWidth().Padding(kitui.Sp3, kitui.Sp4).Gap(kitui.Sp2).
		Radius(kitui.RadiusCard).Background(tok.BgElevated).Border(1, tok.Border).
		Cursor(ui.CursorPointer).OnClick(func() {
		a.openFirstMemory(p, false)
	})
	card.Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(kitui.Sp2).Children(func() {
			kitui.CategoryChip(c, tok, category, "")
			ui.Text(c, projName+" · 来自 "+agentName).Font(kitui.FontUI).FontSize(kitui.FSCaption).TextColor(tok.Text3).SingleLine()
			ui.Spacer(c)
			kitui.RecallChip(c, tok, recallText, "", p.RecallCount)
		})
		ui.Text(c, title).Font(kitui.FontUI).FontSize(kitui.FSBody).FontWeight(600).TextColor(tok.Text1).LineHeight(1.45)
		if preview != "" {
			ui.Text(c, preview).Font(kitui.FontUI).FontSize(kitui.FSFootnote).TextColor(tok.Text2).LineHeight(1.55)
		}
		ui.Row(c).FillWidth().Margin(kitui.Sp1, 0, 0, 0).Gap(kitui.Sp2).AlignItems(ui.Center).Children(func() {
			kitui.SmallButton(c, tok, "查看记忆", nil, func() { a.openFirstMemory(p, false) })
			kitui.SmallButton(c, tok, "查看来源会话", nil, func() { a.openFirstMemory(p, true) })
		})
	})
}
