package app

import (
	"fmt"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/markdown"
	kitui "github.com/zwhu/memlane/kit/ui"
)

func profileUpdatedDay(ts float64) string {
	if ts <= 0 {
		return ""
	}
	t, now := time.Unix(int64(ts), 0).In(time.Local), time.Now().In(time.Local)
	if t.Year() == now.Year() && t.YearDay() == now.YearDay() {
		return "今天"
	}
	return t.Format("2006-01-02")
}

func profileGroupLabel(kind string) string {
	if kind == "manual" {
		return "其他 AI"
	}
	return "编码 Agent"
}

func profileHasMultipleGroups(profiles []userProfile) bool {
	first := ""
	for _, p := range profiles {
		g := profileGroupLabel(p.Kind)
		if first == "" {
			first = g
		} else if g != first {
			return true
		}
	}
	return false
}

func profileSourceMeta(p userProfile) (string, bool, string) {
	switch {
	case p.Status == "queued":
		return "等待导出", false, "run"
	case p.IsRunning():
		if sec := p.ElapsedSec(); sec > 0 {
			return fmt.Sprintf("正在导出 · %d 秒", sec), false, "run"
		}
		return "正在导出", false, "run"
	case p.Status == "saving":
		return "正在保存", false, "run"
	case p.Status == "failed":
		return "导入未完成", true, "fail"
	case p.Status == "unknown":
		return "结果待核对", true, "warn"
	case p.IsSaved() || (p.Document != nil && p.IsCancelled()):
		suffix := "自动生成"
		if p.Method == "manual" {
			suffix = "手动导入"
		}
		return orDefault(profileUpdatedDay(p.Updated), "已导入") + " · " + suffix, false, "ok"
	case p.IsCancelled():
		return "已取消导入", false, ""
	default:
		if p.Document != nil {
			suffix := "自动生成"
			if p.Method == "manual" {
				suffix = "手动导入"
			}
			return orDefault(profileUpdatedDay(p.Updated), "已导入") + " · " + suffix, false, "ok"
		}
		if p.CanGenerate {
			return "尚未导入", false, ""
		}
		return "待手动导入", false, ""
	}
}

func profileProgressCopy(p userProfile) (string, string) {
	name := profileDisplayName(p)
	sec, idle := p.ElapsedSec(), p.IdleSec()
	switch {
	case p.Status == "queued":
		return "正在排队等待导出", "上一个来源完成后将自动开始，可切换其他页面或点击底部「停止导入」"
	case p.Status == "saving" || p.Status == "exited":
		return "正在保存 " + name + " 画像", "已收到返回正文，正在写入本地记忆库，请稍候"
	case p.Status == "activity":
		if sec > 0 {
			return fmt.Sprintf("正在接收 %s 返回内容 · %d 秒", name, sec), "模型正在生成画像正文，完成后将自动展示"
		}
		return "正在接收 " + name + " 返回内容", "模型正在生成画像正文，完成后将自动展示"
	case idle >= 30:
		return fmt.Sprintf("等待 %s 返回 · %d 秒（已等待 %d 秒）", name, sec, idle), "若等待过久，可点击底部「停止导入」并改用手动导入"
	case sec > 0:
		return fmt.Sprintf("正在向 %s 请求画像 · %d 秒", name, sec), "正在调用本机 Agent 默认模型整理已保存记忆，通常需要几十秒"
	default:
		return "正在启动 " + name + " 并请求画像", "正在调用本机 Agent 默认模型整理已保存记忆，请稍候"
	}
}

func (a *App) userProfilesPage(c *ui.Context) {
	s := &a.userProfiles
	if !time.Now().Before(s.Next) && a.page == "用户画像" {
		a.refreshUserProfiles()
	}
	pageCol := ui.Column(c.Key("user-profiles-page")).Fill().MinHeight(0)
	if len(s.Directory.Profiles) > 0 && !s.Open && !a.searchUI.Open {
		if c.Shortcut(0, ui.KeyDown) {
			a.stepUserProfile(1)
		}
		if c.Shortcut(0, ui.KeyUp) {
			a.stepUserProfile(-1)
		}
	}
	pageCol.Children(func() {
		kitui.SplitReadingShell(c, &tok.Tokens, kitui.ReadingPaneOptions{
			Key: "profile-reading-split", ListWidth: &a.layout.ProfileListWidth, ListPaneKey: "profile-source-col",
			ListHeaderLabel: "用户画像来源头部", ListTitle: "来源",
			ListActions: func() {
				kitui.RefreshAction(c, &tok.Tokens, "刷新画像列表", func() { s.BodyKey = ""; a.refreshUserProfiles() }).Disabled(s.Loading)
			},
			ListBody:        func() { a.userProfileSourceList(c) },
			ListFooterLabel: "用户画像来源状态",
			ListFooter: func() {
				label := fmt.Sprintf("共 %d 个来源", len(s.Directory.Profiles))
				if !s.Loaded && s.Loading {
					label = "正在读取…"
				}
				homeText(c, label, homeMeta)
			},
			DetailPane: func() { a.userProfileReaderPane(c) },
		})
	})
}

func (a *App) stepUserProfile(delta int) {
	profiles := a.userProfiles.Directory.Profiles
	if len(profiles) == 0 {
		return
	}
	idx := 0
	for n, p := range profiles {
		if p.ID == a.userProfiles.Selected {
			idx = n
			break
		}
	}
	a.selectUserProfile(profiles[(idx+delta+len(profiles))%len(profiles)].ID)
}

func (a *App) userProfileSourceList(c *ui.Context) {
	s := &a.userProfiles
	var ind, activeBtn, listHost ui.Element
	hasList := false
	ui.Scroll(c.Key("profile-sources")).Grow(1).MinHeight(0).Padding(sp2).Children(func() {
		if !s.Loaded {
			kitui.SkeletonGroup(c, &tok.Tokens, 4, 2, true, false)
			return
		}
		if len(s.Directory.Profiles) == 0 {
			ui.Column(c.Key("profile-sources-empty")).FillWidth().Padding(sp6, sp4).AlignItems(ui.Center).Children(func() {
				homeText(c, "未检测到本机 AI 工具", homeMeta)
			})
			return
		}
		hasList = true
		listHost = ui.Column(c.Key("profile-sources-host")).FillWidth().MinWidth(0)
		listHost.Children(func() {
			indW := a.layout.ProfileListWidth
			if indW <= 0 {
				indW = listPaneW
			}
			ui.Box(c.Key("profile-ind-bg")).Size(0, 0).Shrink(0).PassThrough().Children(func() {
				ind = ui.Box(c.Key("profile-ind")).Width(max(float32(180), indW-2*sp2)).Height(52).Radius(radius).Background(tok.AccentSoft).PassThrough()
			})
			showGroups := profileHasMultipleGroups(s.Directory.Profiles)
			prevGroup := ""
			for _, profile := range s.Directory.Profiles {
				p := profile
				if showGroups {
					if group := profileGroupLabel(p.Kind); group != prevGroup {
						topPad := sp3
						if prevGroup == "" {
							topPad = sp1
						}
						ui.Text(c, group).Font(fontUI).FontSize(fsCaption).FontWeight(600).TextColor(tok.Text3).Padding(topPad, sp2, sp1, sp2)
						prevGroup = group
					}
				}
				on := s.Selected == p.ID
				metaText, isFail, dotState := profileSourceMeta(p)
				var subCol ui.Color
				if isFail {
					subCol = tok.Danger
				}
				var badges func()
				if dotState != "" {
					badges = func() { kitui.StatusDot(c, &tok.Tokens, dotState).Tooltip(p.Label()) }
				}
				name := profileDisplayName(p)
				btn := kitui.ListRow(c, &tok.Tokens, kitui.ListRowOptions{
					Key: "profile-source-" + p.ID, Label: name + "用户画像", Title: name, Subtitle: metaText, SubtitleColor: subCol,
					Selected: on, IndicatorActive: true, Leading: func() { agentLogo(c, agentBrandIconFor(p.Kind, name), 22) },
					Badges: badges, OnClick: func() { a.selectUserProfile(p.ID) },
				})
				if on {
					activeBtn = btn
				}
			}
		})
	})
	if hasList {
		kitui.SyncSpringIndicator(c, ind, listHost, activeBtn, &s.LastIndicatorY, kitui.SpringIndicatorOptions{MatchWidth: true})
	}
}

var (
	profileReaderThemeBase *ui.Theme
	profileReaderThemeVal  *ui.Theme
)

func profileReaderListTheme() *ui.Theme {
	if profileReaderThemeVal == nil || profileReaderThemeBase != homeTheme {
		t := *homeTheme
		t.SurfaceHover, t.SurfacePressed, t.Accent, t.AccentText = ui.Transparent, ui.Transparent, ui.Transparent, tok.Text1
		profileReaderThemeBase, profileReaderThemeVal = homeTheme, &t
	}
	return profileReaderThemeVal
}

func profileCachedMarkdownChunks(s *userProfilesState) (string, []string) {
	return s.Markdown.Resolve(s.BodyKey, s.Body)
}

func (a *App) userProfileReaderHeader(c *ui.Context, p userProfile, s *userProfilesState) {
	name := profileDisplayName(p)
	showUpdated := p.Document != nil && !p.Working() && (p.IsSaved() || s.Body != "")
	borderW := float32(1)
	if s.Scroll.Y > 2 {
		borderW = 0
	}
	ui.Row(c).Label("用户画像内容工具栏").FillWidth().MinHeight(28).Padding(0, 0, sp4, 0).Gap(sp2).AlignItems(ui.Center).
		BorderWidth(0, 0, borderW, 0).BorderColor(tok.Border).Children(func() {
		agentLogo(c, agentBrandIconFor(p.Kind, name), 22)
		ui.Text(c, name+" 对你的了解").Font(fontUI).FontSize(fsHeading).FontWeight(600).TextColor(tok.Text1).SingleLine()
		kitui.Badge(c, &tok.Tokens, p.Label(), p.StatusTone()).Tooltip(p.Label())
		ui.Spacer(c)
		if showUpdated {
			if day := profileUpdatedDay(p.Updated); day != "" {
				homeText(c, "更新于 "+day, homeMeta).FontFeatures("tnum").SingleLine()
			}
		} else {
			homeText(c, profileGroupLabel(p.Kind), homeMeta).SingleLine()
		}
	})
	if p.Working() && s.Body != "" {
		title, _ := profileProgressCopy(p)
		ui.Row(c).FillWidth().Padding(sp2, sp3).Radius(radius).Background(tok.AccentSoft).AlignItems(ui.Center).Gap(sp2).Children(func() {
			kitui.StageBlocks(c, &tok.Tokens)
			ui.Text(c, title).Font(fontUI).FontSize(fsFootnote).FontWeight(500).TextColor(tok.Accent).SingleLine()
		})
	}
	message := p.FailureLabel()
	if message == "" && !p.Working() {
		message = s.Message
	}
	if message != "" {
		kitui.AlertBanner(c, &tok.Tokens, "", "danger", message, "", nil)
	}
}

func (a *App) userProfileProgressBody(c *ui.Context, p userProfile) {
	title, hint := profileProgressCopy(p)
	ui.Column(c.Key("profile-progress-card-"+p.ID)).FillWidth().Padding(sp5).Gap(sp3).Radius(kitui.RadiusCard).
		Background(tok.Fill1).Border(1, tok.Border).Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(sp3).Children(func() {
			kitui.StageBlocks(c, &tok.Tokens)
			ui.Column(c).Grow(1).MinWidth(0).Gap(sp1).Children(func() {
				ui.Text(c, title).Font(fontUI).FontSize(fsBody).FontWeight(550).TextColor(tok.Text1)
				ui.Text(c, hint).Font(fontUI).FontSize(fsFootnote).FontWeight(400).TextColor(tok.Text3).LineHeight(1.5)
			})
		})
	})
	kitui.SkeletonGroup(c, &tok.Tokens, 4, 2, false, false)
}

func (a *App) userProfileEmptyPane(c *ui.Context, p userProfile) {
	s, name := &a.userProfiles, profileDisplayName(p)
	title := "尚未导入 " + name + " 对你的了解"
	hint := "可调用本机 " + name + " 自动导出，或复制提示词手动粘贴导入"
	autoText, autoAction := "尝试导入", "generate"
	showAuto, showManual := p.CanGenerate, true
	switch {
	case p.Status == "unknown":
		title = "上次导入结果待核对"
		hint = "请核对保存结果以同步最新状态，避免重复触发导入"
		showAuto, showManual = p.SaveUnknown, false
		if p.SaveUnknown {
			autoText, autoAction = "核对保存结果", "reconcile"
		}
	case p.Status == "failed":
		title = "上次从 " + name + " 导入未完成"
		hint = "可重新尝试自动导入，或通过手动导入粘贴画像正文"
		autoText = "重新导入"
	case p.IsCancelled():
		title = "已停止从 " + name + " 导入"
		hint = "可随时重新自动导入，或通过手动导入粘贴画像正文"
		autoText = "重新导入"
	case !p.CanGenerate:
		hint = "复制导出提示词发给 " + name + "，再将返回的 Markdown 正文粘贴保存"
	}
	ui.Column(c.Key("profile-empty-wrap-"+p.ID)).Grow(1).MinHeight(0).FillWidth().AlignItems(ui.Center).Justify(ui.Center).Gap(sp4).Padding(sp6).Children(func() {
		ui.Column(c).FillWidth().MaxHeight(200).AlignItems(ui.Center).Children(func() {
			kitui.EmptyState(c, &tok.Tokens, "profile-empty-body-"+p.ID, title, hint)
		})
		if showAuto || showManual {
			ui.Row(c).AlignItems(ui.Center).Justify(ui.Center).Gap(sp2).Children(func() {
				if showAuto {
					btn := kitui.PrimaryButton(c, &tok.Tokens, autoText, func() { a.userProfileAction(p, autoAction, "") }).Disabled(s.Busy)
					if autoAction == "generate" {
						btn.Label("从" + name + "导入画像").Tooltip("使用 Agent 默认模型")
					}
				}
				if showManual {
					if showAuto {
						kitui.OutlineButton(c, &tok.Tokens, "手动导入", v4IconUpload, func() { a.beginProfileImport(p) }).Label("导入此来源画像").Disabled(s.Busy)
					} else {
						kitui.PrimaryButton(c, &tok.Tokens, "手动导入", func() { a.beginProfileImport(p) }).Label("导入此来源画像").Disabled(s.Busy)
					}
				}
			})
		}
	})
}

func (a *App) userProfileReaderPane(c *ui.Context) {
	s := &a.userProfiles
	ui.Column(c.Key("profile-reader-pane")).Grow(1).MinWidth(0).MinHeight(0).FillHeight().Background(tok.Bg).Children(func() {
		p, ok := a.selectedUserProfile()
		if !ok {
			emptyTitle, emptyDesc := "选择一个 AI，查看它对你的了解", s.Message
			if s.Loaded && len(s.Directory.Profiles) == 0 {
				emptyTitle = "暂未检测到本机已安装的编码 Agent"
				if emptyDesc == "" {
					emptyDesc = "安装受支持的编码 Agent 后点击刷新"
				}
			}
			kitui.EmptyState(c, &tok.Tokens, "profile-empty-select", emptyTitle, emptyDesc)
			kitui.PaneFooter(c, &tok.Tokens, "用户画像操作栏", func() { homeText(c, "独立来源 · 仅作个人参考", homeMeta) }).Padding(0, sp6)
			return
		}
		if s.DocumentKey != p.ID {
			s.DocumentKey = p.ID
			s.DocumentEnter++
		}
		detailHeaderContainer(c, "profile-reader-header", s.Scroll.Y > 2, func() {
			a.userProfileReaderHeader(c, p, s)
		})
		normalized, chunks := s.Markdown.Resolve(s.BodyKey, s.Body)
		switch {
		case s.Body != "" && len(chunks) > 1:
			ui.Themed(c, profileReaderListTheme()).Grow(1).MinHeight(0).FillWidth().Background(ui.Transparent).Children(func() {
				RenderProfileWithHeader(c, p.ID, s.BodyKey, chunks, &s.ReaderList, &s.Scroll, readerMaxW,
					a.v4MarkdownOptions(fsReading), nil)
			})
		case s.Body != "":
			detailScrollBody(c, "user-profile-document-"+p.ID+"-"+s.BodyKey, &s.Scroll, sp4, func() {
				doc := ui.Column(c.Key(fmt.Sprintf("profile-doc-%d-%s", s.DocumentEnter, p.ID))).FillWidth().Gap(sp4)
				a.poseEnter.Apply(c, doc, "profile-doc", s.DocumentEnter, ui.Pose{Y: 6, Scale: 1, Fade: 1}, ui.Pose{Scale: 1}, 0, kitui.Smooth)
				doc.Children(func() {
					markdown.View(c.Key("user-profile-markdown-"+s.BodyKey), normalized, a.v4MarkdownOptions(fsReading))
				})
			})
		case p.Working():
			detailScrollBody(c, "user-profile-progress-"+p.ID, &s.Scroll, sp4, func() {
				a.userProfileProgressBody(c, p)
			})
		case s.Reading:
			detailScrollBody(c, "user-profile-loading-"+p.ID, &s.Scroll, sp4, func() {
				kitui.SkeletonGroup(c, &tok.Tokens, 3, 2, false, false)
			})
		default:
			a.userProfileEmptyPane(c, p)
		}
		a.userProfileFooterBar(c, p)
	})
}

func (a *App) userProfileFooterBar(c *ui.Context, p userProfile) {
	s, name := &a.userProfiles, profileDisplayName(p)
	hasBodyOrDoc := s.Body != "" || p.Document != nil
	autoText, autoLabel, autoAction := "重新导入", "从"+name+"导入画像", "generate"
	switch {
	case p.Status == "saving":
		autoText, autoLabel = "保存中…", "保存"+name+"画像"
	case p.SaveUnknown:
		autoText, autoAction = "核对保存结果", "reconcile"
	case p.Working():
		autoText, autoLabel, autoAction = "停止导入", "停止从"+name+"导入画像", "cancel"
	case p.Status == "unknown":
		autoText = "结果待确认"
	}
	kitui.PaneFooter(c, &tok.Tokens, "用户画像操作栏", func() {
		homeText(c, "独立来源 · 仅作个人参考", homeMeta)
		ui.Spacer(c)
		if !s.Open && time.Now().Before(s.CopyUntil) {
			homeText(c, s.Copied+"已复制", homeMeta)
		}
		if p.Working() {
			disabled := s.Busy || p.Status == "saving"
			kitui.DangerOutlineButton(c, &tok.Tokens, autoText, false, func() { a.userProfileAction(p, autoAction, "") }).
				Label(autoLabel).Tooltip("取消当前正在进行的导入任务").Disabled(disabled)
			return
		}
		if !hasBodyOrDoc {
			return
		}
		if p.CanGenerate || p.SaveUnknown || p.Status == "unknown" {
			onAuto := func() { a.userProfileAction(p, autoAction, "") }
			disabled := s.Busy || (!p.CanGenerate && !p.SaveUnknown) || (p.Status == "unknown" && !p.SaveUnknown)
			tip := "使用 Agent 默认模型"
			if autoAction == "reconcile" {
				tip = "核对后台保存状态"
			}
			kitui.OutlineButton(c, &tok.Tokens, autoText, kitui.IconRefresh, onAuto).Label(autoLabel).Tooltip(tip).Disabled(disabled)
		}
		kitui.OutlineButton(c, &tok.Tokens, "手动导入", v4IconUpload, func() { a.beginProfileImport(p) }).Label("导入此来源画像").Disabled(s.Busy || p.SaveUnknown)
		if s.Gateway && p.Document != nil {
			kitui.DangerOutlineButton(c, &tok.Tokens, "删除画像", false, func() { s.DeleteOpen = true }).Disabled(s.Busy)
		}
		kitui.OutlineButton(c, &tok.Tokens, "复制正文", kitui.IconCopy, func() {
			if body, ok := ProfileCopy(s.Body); ok {
				c.WriteClipboard(body)
			}
			s.Copied, s.CopyUntil = "正文", time.Now().Add(3*time.Second)
		}).Disabled(s.Body == "")
	}).Padding(0, sp6)
	if s.DeleteOpen {
		kitui.Dialog(c, &tok.Tokens, &s.DeleteOpen, kitui.DialogOptions{
			Key: "profile-delete-" + p.ID, Title: "删除此来源的画像？", Danger: true,
			CancelText: "保留画像", ConfirmText: "删除画像", ConfirmDisabled: s.Busy || p.Working(),
			OnConfirm: func() { s.DeleteOpen = false; a.userProfileAction(p, "delete", "") },
		})
	}
}

func (a *App) userProfileImportDialog(c *ui.Context) {
	s := &a.userProfiles
	if !s.Open {
		return
	}
	var source userProfile
	for _, p := range s.Directory.Profiles {
		if p.ID == s.DraftSource {
			source = p
		}
	}
	sourceName := profileDisplayName(source)
	promptCopied := time.Now().Before(s.CopyUntil) && s.Copied == "提示词"
	kitui.Dialog(c, &tok.Tokens, &s.Open, kitui.DialogOptions{
		Key: "user-profile-import-" + s.DraftSource, Title: "手动导入 " + sourceName + " 用户画像",
		Width: kitui.DialogLarge, ScrollBody: true, Hint: "支持直接粘贴任意 Markdown 正文，保留原文不做改写",
		CancelText: "取消", CancelDisabled: s.Busy, ConfirmText: "保存画像",
		ConfirmDisabled: s.Busy || strings.TrimSpace(s.Draft) == "" || len(s.Draft) > 256*1024 || source.ID == "",
		Leading:         func() { agentLogo(c, agentBrandIconFor(source.Kind, sourceName), 22) },
		Body: func() {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(sp2).Children(func() {
				homeText(c, "先将提示词发给 "+sourceName+"，再把返回的 Markdown 粘贴到下方：", homeBody).Grow(1).MinWidth(0)
				if s.Directory.Prompt != "" {
					toggleText := "查看提示词"
					if s.PromptExpanded {
						toggleText = "收起提示词"
					}
					kitui.SmallButton(c, &tok.Tokens, toggleText, nil, func() { s.PromptExpanded = !s.PromptExpanded })
				}
				copyText, copyIcon := "复制提示词", kitui.IconCopy
				if promptCopied {
					copyText, copyIcon = "已复制", kitui.IconCheck
				}
				kitui.SmallButton(c, &tok.Tokens, copyText, copyIcon, func() {
					c.WriteClipboard(s.Directory.Prompt)
					s.Copied, s.CopyUntil = "提示词", time.Now().Add(3*time.Second)
				}).Label("复制提示词").Disabled(s.Directory.Prompt == "")
			})
			if s.PromptExpanded && s.Directory.Prompt != "" {
				ui.Column(c.Key("profile-import-prompt-frame")).FillWidth().Height(156).Radius(radius).
					Background(tok.Fill1).Border(1, tok.Border).Padding(sp1).Children(func() {
					ui.Scroll(c.Key("profile-import-prompt-preview")).Grow(1).MinHeight(0).FillWidth().Padding(sp2, sp3).Children(func() {
						ui.Text(c, s.Directory.Prompt).Font(fontUI).FontSize(fsFootnote).FontWeight(400).TextColor(tok.Text2).LineHeight(1.6)
					})
				})
			}
			ui.TextArea(c.Key("profile-import-body-"+s.DraftSource), &s.Draft).Label("用户画像文档").
				Placeholder("粘贴 " + sourceName + " 返回的用户画像正文…").FillWidth().Height(220).FontSize(fsBody).Disabled(s.Busy).
				OnChange(func() { s.Drafts[s.DraftSource] = s.Draft })
			if s.Message != "" {
				homeText(c, s.Message, homeMeta).TextColor(tok.Danger)
			}
		},
		OnConfirm: func() { a.userProfileAction(source, "import", s.Draft) },
	})
}
