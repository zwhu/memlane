package app

import (
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/egoist/mygo/ui"
)

var (
	userHomeOnce sync.Once
	userHomePath string
)

func cachedUserHomeDir() string {
	userHomeOnce.Do(func() {
		if home, err := os.UserHomeDir(); err == nil {
			userHomePath = filepath.Clean(home)
		}
	})
	return userHomePath
}

func compactWorkspacePath(path string) string {
	home := cachedUserHomeDir()
	if home != "" && strings.HasPrefix(path, home+string(filepath.Separator)) {
		return "~" + strings.TrimPrefix(path, home)
	}
	return path
}

func discoveredWorkspaceSummary(ws DiscoveredWorkspace) string {
	_, brand, ok := agentBrandFromKind(ws.AgentKind)
	if !ok {
		_, brand, ok = agentBrandFromID(ws.AgentID)
	}

	source, summary := "对话发现", "近期对话发现"
	switch {
	case ws.LastSource == "host_history":
		source, summary = "本机历史", "本机历史项目"
	case strings.HasPrefix(ws.LastSource, "mcp_"):
		source, summary = "MCP 发现", "近期 MCP 发现"
	}
	if ok {
		summary = brand + " " + source
	}
	return summary + " · " + compactWorkspacePath(ws.Path)
}

func discoveredWorkspaceLeading(c *ui.Context, ws DiscoveredWorkspace) {
	if kind, _, ok := agentBrandFromKind(ws.AgentKind); ok {
		agentLogo(c, agentBrandIcon(kind), 18).Shrink(0)
		return
	}
	if kind, _, ok := agentBrandFromID(ws.AgentID); ok {
		agentLogo(c, agentBrandIcon(kind), 18).Shrink(0)
		return
	}
	ui.Icon(c, v4IconFolder).FontSize(16).TextColor(tok.Text2).Shrink(0)
}

func (a *App) discoveredWorkspaceSection(c *ui.Context, title string, workspaces []DiscoveredWorkspace) {
	if len(workspaces) == 0 {
		return
	}
	s := &a.projectCreate
	ui.Column(c).FillWidth().Gap(sp2).Children(func() {
		ui.Text(c, title).Font(fontUI).FontSize(fsCaption).FontWeight(600).TextColor(tok.Text3)
		ui.Column(c).FillWidth().Gap(1).Dividers(1, tok.Border).Background(tok.Fill1).Border(1, tok.Border).Radius(radiusMenu).Clip().Children(func() {
			for _, ws := range workspaces {
				v4Row(c, v4RowOptions{
					Key:         "discovered-ws-" + ws.Path,
					Title:       ws.Name,
					Desc:        discoveredWorkspaceSummary(ws),
					HideChevron: true,
					Disabled:    s.Saving || s.Submitted,
					Leading:     func() { discoveredWorkspaceLeading(c, ws) },
					Control: func() {
						v4SmallButton(c, "加入项目", v4IconPlus, func() {
							a.quickAddDiscoveredWorkspace(ws)
						}).Label("一键加入项目：" + ws.Name).Disabled(s.Saving || s.Submitted || !a.access.Loaded || a.access.Busy)
					},
				})
			}
		})
	})
}

func projectCreateAgentDisplayName(agent AccessAgent) string {
	if name := strings.TrimSpace(agent.Name); name != "" {
		return name
	}
	if _, name, ok := agentBrandFromKind(agent.Kind); ok {
		return name
	}
	if _, name, ok := agentBrandFromID(agent.ID); ok {
		return name
	}
	return agent.ID
}

func (a *App) projectCreateAgentSection(c *ui.Context) {
	s := &a.projectCreate
	disabled := s.Saving || s.Submitted
	ui.Column(c).FillWidth().Gap(sp2).Children(func() {
		ui.Column(c).Gap(sp1).Children(func() {
			ui.Text(c, "授权 Agent").Font(fontUI).FontSize(fsCaption).FontWeight(600).TextColor(tok.Text2)
			ui.Text(c, "新建或一键加入时默认开启读写，可按需取消").Font(fontUI).FontSize(fsCaption).TextColor(tok.Text2)
		})
		ui.Column(c).FillWidth().Gap(1).Dividers(1, tok.Border).Background(tok.Fill1).Border(1, tok.Border).Radius(radiusMenu).Clip().Children(func() {
			for _, agent := range a.access.Directory.Agents {
				displayName := projectCreateAgentDisplayName(agent)
				enabled := s.AgentAccess[agent.ID] != "none"
				v4Row(c, v4RowOptions{
					Key:         "create-project-agent-" + agent.ID,
					Title:       displayName,
					HideChevron: true,
					Disabled:    disabled,
					Leading:     func() { agentLogo(c, agentBrandIconFor(agent.Kind, agent.Name), 18).Shrink(0) },
					Control: func() {
						ui.Row(c).Gap(sp2).AlignItems(ui.Center).Children(func() {
							if enabled {
								v4Badge(c, "读写", "")
							} else {
								v4Badge(c, "不可访问", "")
							}
							v4Switch(c, "create-project-agent-switch-"+agent.ID, &enabled, "", func() {
								level := "none"
								if enabled {
									level = "maintain"
								}
								if s.AgentAccess == nil {
									a.syncProjectCreateAgentAccess()
								}
								if s.AgentAccess == nil {
									s.AgentAccess = make(map[string]string)
								}
								s.AgentAccess[agent.ID] = level
							}).Label("授权 Agent：" + displayName).Disabled(disabled)
						})
					},
				})
			}
		})
	})
}

func (a *App) projectCreateDialog(c *ui.Context) {
	s := &a.projectCreate
	if !s.Open {
		return
	}
	title := "创建项目"
	if s.TargetProject != "" {
		title = "编辑项目"
	}

	confirmText := "创建项目"
	confirmFn := a.submitProjectCreation
	confirmDisabled := s.Saving || s.Submitted || strings.TrimSpace(s.Name) == "" || (s.TargetProject == "" && s.Selected == nil && s.Folder == "") || !a.access.Loaded
	if s.Submitted && !s.Saving {
		confirmText = "核对保存结果"
		confirmFn = a.confirmProjectCreation
		confirmDisabled = false
	} else {
		if s.Selected != nil {
			confirmText = "关联项目"
		}
		if s.TargetProject != "" {
			confirmText = "保存名称"
		}
		if s.Saving {
			confirmText = "保存中…"
		}
	}

	v4Dialog(c, &s.Open, v4DialogOptions{
		Key:             "project-editor-modal",
		Title:           title,
		Label:           "项目编辑弹框",
		Width:           v4DialogLarge,
		ScrollBody:      true,
		CancelText:      "取消",
		ConfirmText:     confirmText,
		ConfirmDisabled: confirmDisabled,
		OnConfirm:       confirmFn,
		Body: func() {
			ui.Column(c).FillWidth().Gap(sp4).Children(func() {
				ui.Field(c, "项目名称", func() {
					input := ui.TextInput(c.Key("create-project-name"), &s.Name).Label("项目名称").Placeholder("项目名称").FillWidth().Disabled(s.Saving || s.Submitted || (s.TargetProject == "" && s.Selected != nil && s.Selected.Kind == "project"))
					if s.Focus {
						input.Focus()
						s.Focus = false
					}
				})
				if s.TargetProject == "" {
					if s.Selected == nil {
						ui.Column(c).FillWidth().Gap(sp2).Children(func() {
							ui.Text(c, "源文件夹").Font(fontUI).FontSize(fsCaption).FontWeight(600).TextColor(tok.Text3)
							zone := ui.Column(c).FillWidth().MinHeight(104).Padding(sp4).Gap(sp3).
								Border(1, tok.Border).Radius(radius).Background(tok.Fill1).
								AlignItems(ui.Center).Justify(ui.Center).Children(func() {
								if s.Folder == "" {
									ui.Text(c, "选择或拖入这台电脑上的项目文件夹").Font(fontUI).FontSize(fsFootnote).TextColor(tok.Text3)
									v4SmallButton(c, "添加文件夹", v4IconPlus, a.selectProjectFolder).Disabled(s.Saving || s.Submitted || a.ChooseProjectFolder == nil)
								} else {
									ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(sp3).Children(func() {
										ui.Icon(c, v4IconFolder).FontSize(20).TextColor(tok.Text2).Shrink(0)
										ui.Column(c).Grow(1).MinWidth(0).Gap(4).Children(func() {
											ui.Text(c, filepath.Base(s.Folder)).Font(fontUI).FontSize(fsBody).FontWeight(500).TextColor(tok.Text1)
											ui.Text(c, s.Folder).Font(fontMono).FontSize(fsCaption).TextColor(tok.Text3).SingleLine().Tooltip(s.Folder)
										})
										v4GhostButton(c, "", v4IconClose, func() { s.Folder = "" }).Label("移除源文件夹").Disabled(s.Saving || s.Submitted)
									})
								}
							})
							if !s.Saving && !s.Submitted {
								if zone.FileDragOver() {
									zone.BorderColor(tok.Accent)
								}
								if files := zone.DroppedFiles(); len(files) > 0 {
									a.acceptProjectFolderDrop(files)
								}
							}
						})
					}
					if s.Selected != nil {
						ui.Row(c).FillWidth().Padding(sp3).Gap(sp3).Background(tok.AccentSofter).
							Border(1, tok.Accent.Alpha(0.25)).Radius(radius).AlignItems(ui.Center).Children(func() {
							ui.Column(c).Grow(1).MinWidth(0).Gap(4).Children(func() {
								ui.Text(c, "将关联已有项目记录").Font(fontUI).FontSize(fsCaption).TextColor(tok.Text3)
								ui.Text(c, s.Selected.Name).Font(fontUI).FontSize(fsBody).FontWeight(500).TextColor(tok.Text1).SingleLine()
							})
							if s.TargetProject == "" {
								v4SmallButton(c, "取消选择", nil, func() { s.Selected = nil; s.Name = "" }).Disabled(s.Saving || s.Submitted)
							}
						})
					} else if s.TargetProject == "" {
						if len(a.access.Directory.Agents) > 0 && !isProtectedProjectName(s.Name) {
							a.projectCreateAgentSection(c)
						}
						var chatWorkspaces, hostWorkspaces []DiscoveredWorkspace
						for _, ws := range s.Workspaces {
							if ws.LastSource == "host_history" {
								hostWorkspaces = append(hostWorkspaces, ws)
							} else {
								chatWorkspaces = append(chatWorkspaces, ws)
							}
						}
						a.discoveredWorkspaceSection(c, "近期对话发现的项目", chatWorkspaces)
						a.discoveredWorkspaceSection(c, "本机历史项目", hostWorkspaces)
						if len(s.Workspaces) == 0 || len(s.Suggestions) > 0 || s.Loading || s.SuggestionError != "" {
							ui.Column(c).FillWidth().Gap(sp2).Children(func() {
								ui.Row(c).FillWidth().AlignItems(ui.Center).Children(func() {
									ui.Text(c, "已有项目记录").Font(fontUI).FontSize(fsCaption).FontWeight(600).TextColor(tok.Text3)
									ui.Spacer(c)
									if s.Loading {
										ui.Row(c).AlignItems(ui.Center).Gap(4).Children(func() {
											v4Spinner(c)
											ui.Text(c, "读取中…").Font(fontUI).FontSize(fsCaption).TextColor(tok.Text3)
										})
									}
								})
								if s.SuggestionError != "" {
									ui.Row(c).Gap(sp2).AlignItems(ui.Center).Children(func() {
										ui.Text(c, s.SuggestionError).Font(fontUI).FontSize(fsCaption).TextColor(tok.Danger).Grow(1).MinWidth(0)
										v4SmallButton(c, "重新读取", v4IconRefresh, a.loadProjectSuggestions).Disabled(s.Saving || s.Submitted || s.Loading)
									})
								}
								if s.Loaded && len(s.Suggestions) == 0 && len(s.Workspaces) == 0 && s.SuggestionError == "" {
									ui.Column(c).FillWidth().Gap(sp1).Children(func() {
										ui.Text(c, "没有发现尚未关联的项目").Font(fontUI).FontSize(fsFootnote).TextColor(tok.Text3)
										ui.Text(c, "在已接入的 Agent 中发起对话，或在「设置 → Agent 与模型」接入宿主后将自动发现项目").Font(fontUI).FontSize(fsCaption).TextColor(tok.Text3).LineHeight(1.5)
									})
								}
								if len(s.Suggestions) > 0 {
									ui.Column(c).FillWidth().Gap(1).Dividers(1, tok.Border).Background(tok.Fill1).Border(1, tok.Border).Radius(radiusMenu).Clip().Children(func() {
										for _, row := range s.Suggestions {
											suggestion := row
											v4Row(c, v4RowOptions{
												Key:         "suggest-" + suggestion.ID,
												Label:       "建议关联：" + suggestion.Name,
												Title:       suggestion.Name,
												Desc:        "已有记录，尚未加入项目列表",
												Clickable:   true,
												HideChevron: true,
												Disabled:    s.Saving || s.Submitted,
												Leading:     func() { ui.Icon(c, v4IconFolder).FontSize(16).TextColor(tok.Text2) },
												Control:     func() { v4Badge(c, "建议关联", "accent") },
												OnClick:     func() { s.Selected = &suggestion; s.Name = suggestion.Name; s.Folder = "" },
											})
										}
									})
								}
							})
						}
					}
				}
				if s.Message != "" {
					ui.Text(c, s.Message).Font(fontUI).FontSize(fsFootnote).TextColor(tok.Text2).MaxLines(3).LineHeight(1.5)
				}
			})
		},
	})
}
