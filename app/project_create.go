package app

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/settings"
)

type projectSuggestion struct{ ID, Name, Kind string }
type projectCreateState struct {
	Open, Focus, Loading, Saving, Submitted, Loaded                 bool
	Name, Folder, TargetProject, ResultID, Message, SuggestionError string
	Selected                                                        *projectSuggestion
	Suggestions                                                     []projectSuggestion
	Workspaces                                                      []DiscoveredWorkspace
	AgentAccess                                                     map[string]string
	Request, SuggestionRequest                                      uint64
}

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
	if home := cachedUserHomeDir(); home != "" && strings.HasPrefix(path, home+string(filepath.Separator)) {
		return "~" + strings.TrimPrefix(path, home)
	}
	return path
}

func isProtectedProjectName(name string) bool {
	return strings.EqualFold(strings.TrimSpace(name), "ml-user-profiles")
}

func (a *App) openProjectCreation(projectID string) {
	a.projectUI.SidebarMenuOpen = false
	a.closeUnifiedSearch()
	s := &a.projectCreate
	s.Open, s.Focus = true, true
	if s.Submitted {
		return
	}
	if s.TargetProject != projectID {
		*s = projectCreateState{Open: true, Focus: true, TargetProject: projectID, Request: s.Request + 1, SuggestionRequest: s.SuggestionRequest + 1}
	}
	if projectID != "" {
		for _, p := range a.access.Directory.Projects {
			if p.ID == projectID {
				s.Selected, s.Name = &projectSuggestion{p.ID, p.Name, "project"}, p.Name
				break
			}
		}
		return
	}
	a.syncProjectCreateAgentAccess()
	if !s.Loading && !s.Saving {
		a.loadProjectSuggestions()
	}
}

func (a *App) syncProjectCreateAgentAccess() {
	agents := a.access.Directory.Agents
	if len(agents) == 0 {
		if a.access.Loaded {
			a.projectCreate.AgentAccess = nil
		}
		return
	}
	s := &a.projectCreate
	access := make(map[string]string, len(agents))
	for _, agent := range agents {
		if level, ok := s.AgentAccess[agent.ID]; ok {
			access[agent.ID] = level
		} else {
			access[agent.ID] = "maintain"
		}
	}
	s.AgentAccess = access
}

func (a *App) loadProjectSuggestions() {
	s := &a.projectCreate
	client, ok := a.accessClient()
	if !ok || a.Update == nil || s.Saving || s.Submitted {
		return
	}
	s.Loading = true
	s.SuggestionRequest++
	request, registered := s.SuggestionRequest, append([]AccessProject(nil), a.access.Directory.Projects...)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		rows, dsErr := client.linkableDatasets(ctx)
		wsRows, wsErr := client.discoveredWorkspaces(ctx)
		if wsErr != nil {
			if status, ok := httpStatusCode(wsErr); ok && status == http.StatusNotFound {
				wsRows, wsErr = nil, nil
			}
		}
		known, knownAliases := map[string]bool{}, map[string]bool{}
		for _, p := range registered {
			known[p.Dataset] = true
			for _, alias := range p.Aliases {
				if clean := filepath.Clean(strings.TrimSpace(alias)); clean != "" && filepath.IsAbs(clean) {
					knownAliases[clean] = true
				}
			}
		}
		suggestions, workspaces := []projectSuggestion{}, []DiscoveredWorkspace{}
		if dsErr == nil {
			for _, d := range rows {
				if !known[d.ID] {
					suggestions = append(suggestions, projectSuggestion{d.ID, d.Name, "dataset"})
				}
			}
		}
		if wsErr == nil {
			for _, w := range wsRows {
				clean := filepath.Clean(strings.TrimSpace(w.Path))
				if clean == "" || !filepath.IsAbs(clean) || knownAliases[clean] {
					continue
				}
				w.Path = clean
				if strings.TrimSpace(w.Name) == "" {
					w.Name = filepath.Base(clean)
				}
				workspaces = append(workspaces, w)
			}
		}
		a.Update(func() {
			if request != s.SuggestionRequest || a.Config.ProjectControl == nil || *a.Config.ProjectControl != client.Config {
				return
			}
			s.Loading, s.Loaded, s.Suggestions, s.Workspaces, s.SuggestionError = false, true, suggestions, workspaces, ""
			switch {
			case dsErr != nil && wsErr != nil:
				s.SuggestionError = "暂时无法读取已有项目与近期对话记录"
			case dsErr != nil && len(workspaces) == 0:
				s.SuggestionError = "暂时无法读取已有项目记录"
			case wsErr != nil:
				s.SuggestionError = "暂时无法读取近期对话发现的项目"
			}
		})
	}()
}

func (a *App) quickAddDiscoveredWorkspace(w DiscoveredWorkspace) {
	s := &a.projectCreate
	if s.Saving || s.Submitted || !a.access.Loaded || a.access.Busy {
		return
	}
	clean := filepath.Clean(strings.TrimSpace(w.Path))
	if clean == "" || !filepath.IsAbs(clean) {
		return
	}
	name := strings.TrimSpace(w.Name)
	if name == "" {
		name = filepath.Base(clean)
	}
	s.TargetProject, s.Selected, s.Name, s.Folder, s.Message = "", nil, name, clean, ""
	a.submitProjectCreation()
}

func (a *App) selectProjectFolder() {
	s := &a.projectCreate
	if s.TargetProject != "" || s.Saving || s.Submitted || a.ChooseProjectFolder == nil {
		return
	}
	path, err := a.ChooseProjectFolder()
	if err != nil {
		s.Message = "暂时无法打开文件夹选择器"
		return
	}
	if path == "" {
		return
	}
	s.Folder, s.Message = filepath.Clean(path), ""
	if strings.TrimSpace(s.Name) == "" {
		s.Name = filepath.Base(s.Folder)
	}
}

func (a *App) submitProjectCreation() {
	s := &a.projectCreate
	client, ok := a.accessClient()
	if !ok || s.Saving || s.Submitted || !a.access.Loaded || a.access.Busy || a.Update == nil {
		return
	}
	name, folder := strings.TrimSpace(s.Name), strings.TrimSpace(s.Folder)
	if name == "" || (s.TargetProject == "" && s.Selected == nil && folder == "") || (folder != "" && !filepath.IsAbs(folder)) {
		s.Message = "请填写项目名称并添加源文件夹"
		return
	}
	s.Saving, s.Submitted, s.Message, a.access.Busy = true, true, "", true
	s.Request++
	request, revision, selected, target := s.Request, a.access.Directory.Revision, s.Selected, s.TargetProject
	var agentAccess map[string]string
	if target == "" && selected == nil && !isProtectedProjectName(name) {
		a.syncProjectCreateAgentAccess()
		if agents := a.access.Directory.Agents; len(agents) > 0 {
			agentAccess = make(map[string]string, len(agents))
			for _, agent := range agents {
				level := s.AgentAccess[agent.ID]
				if level != "none" {
					level = "maintain"
				}
				agentAccess[agent.ID] = level
			}
		}
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 125*time.Second)
		defer cancel()
		var project AccessProject
		var err error
		switch {
		case target != "":
			project, err = client.rename(ctx, revision, target, name)
		case selected != nil && selected.Kind == "project" && folder == "":
			project.ID = selected.ID
		case selected != nil && selected.Kind == "project":
			project, err = client.alias(ctx, revision, selected.ID, folder)
		default:
			dataset := ""
			if selected != nil {
				dataset = selected.ID
			}
			project, err = client.create(ctx, revision, name, folder, dataset, agentAccess)
		}
		var directory AccessDirectory
		if err == nil {
			directory, err = client.directory(ctx)
			if err == nil && target == "" && selected != nil && selected.Kind == "project" && folder == "" {
				found := false
				for _, row := range directory.Projects {
					if row.ID == selected.ID {
						project, found = row, true
						break
					}
				}
				if !found {
					err = &ControlResponseError{Status: 404, Message: "项目管理请求未确认（HTTP 404），请核对原操作"}
				}
			}
		}
		a.Update(func() {
			if request != s.Request || a.Config.ProjectControl == nil || *a.Config.ProjectControl != client.Config {
				return
			}
			s.Saving, a.access.Busy, s.ResultID = false, false, project.ID
			if err != nil {
				s.Message = "保存结果尚未确认，请核对本次操作。"
				if status, hasStatus := httpStatusCode(err); hasStatus && (status == 409 || status == 400 || status == 403 || status == 404) {
					s.Submitted = false
					if s.TargetProject == "" {
						a.syncProjectCreateAgentAccess()
					}
					s.Message = "未能保存，请检查项目名称与记录后重试。"
					if status == http.StatusConflict {
						s.Message = settings.ControlUserError(err)
					}
					a.RefreshProjectDirectory()
				}
				return
			}
			a.finishProjectCreation(directory, project.ID)
		})
	}()
}

func (a *App) confirmProjectCreation() {
	s := &a.projectCreate
	client, ok := a.accessClient()
	if !ok || s.Saving || !s.Submitted || a.Update == nil {
		return
	}
	s.Saving = true
	request := s.Request
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
		defer cancel()
		directory, err := client.directory(ctx)
		a.Update(func() {
			if request != s.Request || a.Config.ProjectControl == nil || *a.Config.ProjectControl != client.Config {
				return
			}
			s.Saving = false
			if err != nil {
				s.Message = "暂时无法核对，原保存操作已保留。"
				return
			}
			id := ""
			for _, p := range directory.Projects {
				if s.TargetProject != "" {
					if p.ID == s.TargetProject && p.Name == strings.TrimSpace(s.Name) {
						id = p.ID
					}
					continue
				}
				if s.Selected != nil && ((s.Selected.Kind == "project" && p.ID != s.Selected.ID) || (s.Selected.Kind == "dataset" && p.Dataset != s.Selected.ID)) {
					continue
				}
				if s.Selected != nil && s.Folder == "" && p.Name == strings.TrimSpace(s.Name) {
					id = p.ID
					break
				}
				for _, alias := range p.Aliases {
					if filepath.Clean(alias) == filepath.Clean(s.Folder) {
						id = p.ID
						break
					}
				}
			}
			if id == "" {
				a.applyAccessDirectory(directory)
				s.Message = "尚未确认本次保存结果，未重复提交。"
				return
			}
			a.finishProjectCreation(directory, id)
		})
	}()
}

func (a *App) finishProjectCreation(directory AccessDirectory, id string) {
	s := &a.projectCreate
	a.applyAccessDirectory(directory)
	if id == "" {
		s.Message = "项目记录尚未确认，请核对本次操作。"
		return
	}
	editing := s.TargetProject != ""
	*s = projectCreateState{Request: s.Request, SuggestionRequest: s.SuggestionRequest + 1}
	if editing {
		return
	}
	for index, p := range a.Config.Projects {
		if p.ID == id {
			a.navigate("知识", index)
			return
		}
	}
	s.Message = fmt.Sprintf("项目 %s 已创建", id)
}

func (a *App) acceptProjectFolderDrop(paths []string) {
	s := &a.projectCreate
	if s.TargetProject != "" || s.Saving || s.Submitted {
		return
	}
	if len(paths) != 1 {
		s.Message = "请一次添加一个项目文件夹"
		return
	}
	info, err := os.Stat(paths[0])
	if err != nil || !info.IsDir() || !filepath.IsAbs(paths[0]) {
		s.Message = "请拖入文件夹"
		return
	}
	s.Folder, s.Message = filepath.Clean(paths[0]), ""
	if strings.TrimSpace(s.Name) == "" {
		s.Name = filepath.Base(s.Folder)
	}
}

func discoveredWorkspaceSummary(ws DiscoveredWorkspace) string {
	_, brand, ok := agentBrandFromKind(ws.AgentKind)
	if !ok {
		_, brand, ok = agentBrandFromID(ws.AgentID)
	}
	source, summary := "对话发现", "近期对话发现"
	if ws.LastSource == "host_history" {
		source, summary = "本机历史", "本机历史项目"
	} else if strings.HasPrefix(ws.LastSource, "mcp_") {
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
					Key: "discovered-ws-" + ws.Path, Title: ws.Name, Desc: discoveredWorkspaceSummary(ws),
					HideChevron: true, Disabled: s.Saving || s.Submitted,
					Leading: func() { discoveredWorkspaceLeading(c, ws) },
					Control: func() {
						v4SmallButton(c, "加入项目", v4IconPlus, func() { a.quickAddDiscoveredWorkspace(ws) }).
							Label("一键加入项目：" + ws.Name).Disabled(s.Saving || s.Submitted || !a.access.Loaded || a.access.Busy)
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
	s, disabled := &a.projectCreate, a.projectCreate.Saving || a.projectCreate.Submitted
	ui.Column(c).FillWidth().Gap(sp2).Children(func() {
		ui.Column(c).Gap(sp1).Children(func() {
			ui.Text(c, "授权 Agent").Font(fontUI).FontSize(fsCaption).FontWeight(600).TextColor(tok.Text2)
			ui.Text(c, "新建或一键加入时默认开启读写，可按需取消").Font(fontUI).FontSize(fsCaption).TextColor(tok.Text2)
		})
		ui.Column(c).FillWidth().Gap(1).Dividers(1, tok.Border).Background(tok.Fill1).Border(1, tok.Border).Radius(radiusMenu).Clip().Children(func() {
			for _, agent := range a.access.Directory.Agents {
				displayName, enabled := projectCreateAgentDisplayName(agent), s.AgentAccess[agent.ID] != "none"
				v4Row(c, v4RowOptions{
					Key: "create-project-agent-" + agent.ID, Title: displayName, HideChevron: true, Disabled: disabled,
					Leading: func() { agentLogo(c, agentBrandIconFor(agent.Kind, agent.Name), 18).Shrink(0) },
					Control: func() {
						ui.Row(c).Gap(sp2).AlignItems(ui.Center).Children(func() {
							badge := "不可访问"
							if enabled {
								badge = "读写"
							}
							v4Badge(c, badge, "")
							v4Switch(c, "create-project-agent-switch-"+agent.ID, &enabled, "", func() {
								level := "none"
								if enabled {
									level = "maintain"
								}
								if s.AgentAccess == nil {
									a.syncProjectCreateAgentAccess()
								}
								if s.AgentAccess == nil {
									s.AgentAccess = map[string]string{}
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
	title, confirmText, confirmFn := "创建项目", "创建项目", a.submitProjectCreation
	if s.TargetProject != "" {
		title = "编辑项目"
	}
	confirmDisabled := s.Saving || s.Submitted || strings.TrimSpace(s.Name) == "" || (s.TargetProject == "" && s.Selected == nil && s.Folder == "") || !a.access.Loaded
	if s.Submitted && !s.Saving {
		confirmText, confirmFn, confirmDisabled = "核对保存结果", a.confirmProjectCreation, false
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
		Key: "project-editor-modal", Title: title, Label: "项目编辑弹框", Width: v4DialogLarge, ScrollBody: true,
		CancelText: "取消", ConfirmText: confirmText, ConfirmDisabled: confirmDisabled, OnConfirm: confirmFn,
		Body: func() {
			ui.Column(c).FillWidth().Gap(sp4).Children(func() {
				ui.Field(c, "项目名称", func() {
					input := ui.TextInput(c.Key("create-project-name"), &s.Name).Label("项目名称").Placeholder("项目名称").FillWidth().
						Disabled(s.Saving || s.Submitted || (s.TargetProject == "" && s.Selected != nil && s.Selected.Kind == "project"))
					if s.Focus {
						input.Focus()
						s.Focus = false
					}
				})
				if s.TargetProject == "" {
					if s.Selected == nil {
						ui.Column(c).FillWidth().Gap(sp2).Children(func() {
							ui.Text(c, "源文件夹").Font(fontUI).FontSize(fsCaption).FontWeight(600).TextColor(tok.Text3)
							zone := ui.Column(c).FillWidth().MinHeight(104).Padding(sp4).Gap(sp3).Border(1, tok.Border).Radius(radius).Background(tok.Fill1).AlignItems(ui.Center).Justify(ui.Center).Children(func() {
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
						ui.Row(c).FillWidth().Padding(sp3).Gap(sp3).Background(tok.AccentSofter).Border(1, tok.Accent.Alpha(0.25)).Radius(radius).AlignItems(ui.Center).Children(func() {
							ui.Column(c).Grow(1).MinWidth(0).Gap(4).Children(func() {
								ui.Text(c, "将关联已有项目记录").Font(fontUI).FontSize(fsCaption).TextColor(tok.Text3)
								ui.Text(c, s.Selected.Name).Font(fontUI).FontSize(fsBody).FontWeight(500).TextColor(tok.Text1).SingleLine()
							})
							v4SmallButton(c, "取消选择", nil, func() { s.Selected, s.Name = nil, "" }).Disabled(s.Saving || s.Submitted)
						})
					} else {
						if len(a.access.Directory.Agents) > 0 && !isProtectedProjectName(s.Name) {
							a.projectCreateAgentSection(c)
						}
						var chatWS, hostWS []DiscoveredWorkspace
						for _, ws := range s.Workspaces {
							if ws.LastSource == "host_history" {
								hostWS = append(hostWS, ws)
							} else {
								chatWS = append(chatWS, ws)
							}
						}
						a.discoveredWorkspaceSection(c, "近期对话发现的项目", chatWS)
						a.discoveredWorkspaceSection(c, "本机历史项目", hostWS)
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
												Key: "suggest-" + suggestion.ID, Label: "建议关联：" + suggestion.Name, Title: suggestion.Name,
												Desc: "已有记录，尚未加入项目列表", Clickable: true, HideChevron: true, Disabled: s.Saving || s.Submitted,
												Leading: func() { ui.Icon(c, v4IconFolder).FontSize(16).TextColor(tok.Text2) },
												Control: func() { v4Badge(c, "建议关联", "accent") },
												OnClick: func() { s.Selected, s.Name, s.Folder = &suggestion, suggestion.Name, "" },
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
