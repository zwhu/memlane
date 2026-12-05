package app

import (
	"context"
	"fmt"
	kitui "github.com/zwhu/memlane/kit/ui"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/settings"
)

type projectCreateState struct {
	Open, Focus, Loading, Saving, Loaded            bool
	Name, Folder, TargetProject, Message, LoadError string
	Workspaces                                      []DiscoveredWorkspace
	AgentAccess                                     map[string]string
	Request, SuggestionRequest                      uint64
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

func (a *App) setProjectCreateFolder(path string) {
	s := &a.projectCreate
	s.Folder, s.Message = filepath.Clean(path), ""
	if strings.TrimSpace(s.Name) == "" {
		s.Name = filepath.Base(s.Folder)
	}
}

func (a *App) openProjectCreation(projectID string) {
	a.projectUI.SidebarMenuOpen = false
	a.closeUnifiedSearch()
	s := &a.projectCreate
	s.Open, s.Focus = true, true
	if s.TargetProject != projectID {
		*s = projectCreateState{Open: true, Focus: true, TargetProject: projectID, Request: s.Request + 1, SuggestionRequest: s.SuggestionRequest + 1}
	}
	if projectID != "" {
		for _, p := range a.access.Directory.Projects {
			if p.ID == projectID {
				s.Name = p.Name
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
	if !ok || a.Update == nil || s.Saving {
		return
	}
	s.Loading = true
	s.SuggestionRequest++
	request, registered := s.SuggestionRequest, append([]AccessProject(nil), a.access.Directory.Projects...)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		wsRows, wsErr := client.discoveredWorkspaces(ctx)
		if status, ok := httpStatusCode(wsErr); ok && status == http.StatusNotFound {
			wsRows, wsErr = nil, nil
		}
		knownAliases := map[string]bool{}
		for _, p := range registered {
			for _, alias := range p.Aliases {
				if clean := filepath.Clean(strings.TrimSpace(alias)); clean != "" && filepath.IsAbs(clean) {
					knownAliases[clean] = true
				}
			}
		}
		var workspaces []DiscoveredWorkspace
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
			s.Loading, s.Loaded, s.Workspaces, s.LoadError = false, true, workspaces, ""
			if wsErr != nil {
				s.LoadError = "暂时无法读取近期对话发现的项目"
			}
		})
	}()
}

func (a *App) quickAddDiscoveredWorkspace(w DiscoveredWorkspace) {
	s := &a.projectCreate
	if s.Saving || !a.access.Loaded || a.access.Busy {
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
	s.TargetProject, s.Name, s.Folder, s.Message = "", name, clean, ""
	a.submitProjectCreation()
}

func (a *App) selectProjectFolder() {
	s := &a.projectCreate
	if s.TargetProject != "" || s.Saving || a.ChooseProjectFolder == nil {
		return
	}
	path, err := a.ChooseProjectFolder()
	if err != nil {
		s.Message = "暂时无法打开文件夹选择器"
		return
	}
	if path != "" {
		a.setProjectCreateFolder(path)
	}
}

func (a *App) submitProjectCreation() {
	s := &a.projectCreate
	client, ok := a.accessClient()
	if !ok || s.Saving || !a.access.Loaded || a.access.Busy || a.Update == nil {
		return
	}
	name, folder := strings.TrimSpace(s.Name), strings.TrimSpace(s.Folder)
	if name == "" || (s.TargetProject == "" && folder == "") || (folder != "" && !filepath.IsAbs(folder)) {
		s.Message = "请填写项目名称并添加源文件夹"
		return
	}
	s.Saving, s.Message, a.access.Busy = true, "", true
	s.Request++
	request, revision, target := s.Request, a.access.Directory.Revision, s.TargetProject
	var agentAccess map[string]string
	if target == "" && !isProtectedProjectName(name) {
		a.syncProjectCreateAgentAccess()
		if agents := a.access.Directory.Agents; len(agents) > 0 {
			agentAccess = make(map[string]string, len(agents))
			for _, agent := range agents {
				if s.AgentAccess[agent.ID] == "none" {
					agentAccess[agent.ID] = "none"
				} else {
					agentAccess[agent.ID] = "maintain"
				}
			}
		}
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 125*time.Second)
		defer cancel()
		var project AccessProject
		var err error
		if target != "" {
			project, err = client.rename(ctx, revision, target, name)
		} else {
			project, err = client.create(ctx, revision, name, folder, "", agentAccess)
		}
		var directory AccessDirectory
		if err == nil {
			directory, err = client.directory(ctx)
		}
		a.Update(func() {
			if request != s.Request || a.Config.ProjectControl == nil || *a.Config.ProjectControl != client.Config {
				return
			}
			s.Saving, a.access.Busy = false, false
			if err != nil {
				if s.TargetProject == "" {
					a.syncProjectCreateAgentAccess()
				}
				if status, ok := httpStatusCode(err); ok && status == http.StatusConflict {
					s.Message = settings.ControlUserError(err)
				} else {
					s.Message = "未能保存，请检查项目名称与目录后重试。"
				}
				a.RefreshProjectDirectory()
				return
			}
			a.finishProjectCreation(directory, project.ID)
		})
	}()
}

func (a *App) finishProjectCreation(directory AccessDirectory, id string) {
	s := &a.projectCreate
	a.applyAccessDirectory(directory)
	if id == "" {
		s.Message = "保存失败，请重试。"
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
	if s.TargetProject != "" || s.Saving {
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
	a.setProjectCreateFolder(paths[0])
}

func resolveAgentBrand(kind, id string) (string, string, bool) {
	if k, name, ok := agentBrandFromKind(kind); ok {
		return k, name, true
	}
	return agentBrandFromID(id)
}

func discoveredWorkspaceSummary(ws DiscoveredWorkspace) string {
	_, brand, ok := resolveAgentBrand(ws.AgentKind, ws.AgentID)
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
	if kind, _, ok := resolveAgentBrand(ws.AgentKind, ws.AgentID); ok {
		agentLogo(c, agentBrandIcon(kind), 18).Shrink(0)
		return
	}
	ui.Icon(c, kitui.IconFolder).FontSize(16).TextColor(tok.Text2).Shrink(0)
}

func v4GroupBox(c *ui.Context, rows func()) {
	ui.Column(c).FillWidth().Gap(1).Dividers(1, tok.Border).Background(tok.Fill1).Border(1, tok.Border).Radius(radiusMenu).Clip().Children(rows)
}

func (a *App) discoveredWorkspaceSection(c *ui.Context, title string, workspaces []DiscoveredWorkspace) {
	if len(workspaces) == 0 {
		return
	}
	s := &a.projectCreate
	ui.Column(c).FillWidth().Gap(sp2).Children(func() {
		ui.Text(c, title).Font(fontUI).FontSize(fsCaption).FontWeight(600).TextColor(tok.Text3)
		v4GroupBox(c, func() {
			for _, ws := range workspaces {
				kitui.Row(c, &tok.Tokens, kitui.RowOptions{
					Key: "discovered-ws-" + ws.Path, Title: ws.Name, Desc: discoveredWorkspaceSummary(ws),
					HideChevron: true, Disabled: s.Saving,
					Leading: func() { discoveredWorkspaceLeading(c, ws) },
					Control: func() {
						kitui.SmallButton(c, &tok.Tokens, "加入项目", kitui.IconPlus, func() { a.quickAddDiscoveredWorkspace(ws) }).
							Label("一键加入项目：" + ws.Name).Disabled(s.Saving || !a.access.Loaded || a.access.Busy)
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
	if _, name, ok := resolveAgentBrand(agent.Kind, agent.ID); ok {
		return name
	}
	return agent.ID
}

func (a *App) projectCreateAgentSection(c *ui.Context) {
	s, disabled := &a.projectCreate, a.projectCreate.Saving
	ui.Column(c).FillWidth().Gap(sp2).Children(func() {
		ui.Column(c).Gap(sp1).Children(func() {
			ui.Text(c, "授权 Agent").Font(fontUI).FontSize(fsCaption).FontWeight(600).TextColor(tok.Text2)
			ui.Text(c, "新建或一键加入时默认开启读写，可按需取消").Font(fontUI).FontSize(fsCaption).TextColor(tok.Text2)
		})
		v4GroupBox(c, func() {
			for _, agent := range a.access.Directory.Agents {
				displayName, enabled := projectCreateAgentDisplayName(agent), s.AgentAccess[agent.ID] != "none"
				kitui.Row(c, &tok.Tokens, kitui.RowOptions{
					Key: "create-project-agent-" + agent.ID, Title: displayName, HideChevron: true, Disabled: disabled,
					Leading: func() { agentLogo(c, agentBrandIconFor(agent.Kind, agent.Name), 18).Shrink(0) },
					Control: func() {
						ui.Row(c).Gap(sp2).AlignItems(ui.Center).Children(func() {
							badge := "不可访问"
							if enabled {
								badge = "读写"
							}
							kitui.Badge(c, &tok.Tokens, badge, "")
							kitui.Switch(c, &tok.Tokens, "create-project-agent-switch-"+agent.ID, &enabled, "", func() {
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
	title, confirmText := "创建项目", "创建项目"
	if s.TargetProject != "" {
		title, confirmText = "编辑项目", "保存名称"
	}
	if s.Saving {
		confirmText = "保存中…"
	}
	confirmDisabled := s.Saving || strings.TrimSpace(s.Name) == "" || (s.TargetProject == "" && s.Folder == "") || !a.access.Loaded
	kitui.Dialog(c, &tok.Tokens, &s.Open, kitui.DialogOptions{
		Key: "project-editor-modal", Title: title, Label: "项目编辑弹框", Width: kitui.DialogLarge, ScrollBody: true,
		CancelText: "取消", ConfirmText: confirmText, ConfirmDisabled: confirmDisabled, OnConfirm: a.submitProjectCreation,
		Body: func() {
			ui.Column(c).FillWidth().Gap(sp4).Children(func() {
				ui.Field(c, "项目名称", func() {
					input := ui.TextInput(c.Key("create-project-name"), &s.Name).Label("项目名称").Placeholder("项目名称").FillWidth().Disabled(s.Saving)
					if s.Focus {
						input.Focus()
						s.Focus = false
					}
				})
				if s.TargetProject == "" {
					ui.Column(c).FillWidth().Gap(sp2).Children(func() {
						ui.Text(c, "源文件夹").Font(fontUI).FontSize(fsCaption).FontWeight(600).TextColor(tok.Text3)
						zone := ui.Column(c).FillWidth().MinHeight(104).Padding(sp4).Gap(sp3).Border(1, tok.Border).Radius(radius).Background(tok.Fill1).AlignItems(ui.Center).Justify(ui.Center).Children(func() {
							if s.Folder == "" {
								ui.Text(c, "选择或拖入这台电脑上的项目文件夹").Font(fontUI).FontSize(fsFootnote).TextColor(tok.Text3)
								kitui.SmallButton(c, &tok.Tokens, "添加文件夹", kitui.IconPlus, a.selectProjectFolder).Disabled(s.Saving || a.ChooseProjectFolder == nil)
							} else {
								ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(sp3).Children(func() {
									ui.Icon(c, kitui.IconFolder).FontSize(20).TextColor(tok.Text2).Shrink(0)
									ui.Column(c).Grow(1).MinWidth(0).Gap(4).Children(func() {
										ui.Text(c, filepath.Base(s.Folder)).Font(fontUI).FontSize(fsBody).FontWeight(500).TextColor(tok.Text1)
										ui.Text(c, s.Folder).Font(fontMono).FontSize(fsCaption).TextColor(tok.Text3).SingleLine().Tooltip(s.Folder)
									})
									kitui.GhostButton(c, &tok.Tokens, "", kitui.IconClose, func() { s.Folder = "" }).Label("移除源文件夹").Disabled(s.Saving)
								})
							}
						})
						if !s.Saving {
							if zone.FileDragOver() {
								zone.BorderColor(tok.Accent)
							}
							if files := zone.DroppedFiles(); len(files) > 0 {
								a.acceptProjectFolderDrop(files)
							}
						}
					})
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
					if s.LoadError != "" {
						ui.Row(c).Gap(sp2).AlignItems(ui.Center).Children(func() {
							ui.Text(c, s.LoadError).Font(fontUI).FontSize(fsCaption).TextColor(tok.Danger).Grow(1).MinWidth(0)
							kitui.SmallButton(c, &tok.Tokens, "重新读取", kitui.IconRefresh, a.loadProjectSuggestions).Disabled(s.Saving || s.Loading)
						})
					} else if s.Loaded && len(s.Workspaces) == 0 {
						ui.Column(c).FillWidth().Gap(sp1).Children(func() {
							ui.Text(c, "没有发现尚未关联的项目").Font(fontUI).FontSize(fsFootnote).TextColor(tok.Text3)
							ui.Text(c, "在已接入的 Agent 中发起对话，或在「设置 → Agent 与模型」接入宿主后将自动发现项目").Font(fontUI).FontSize(fsCaption).TextColor(tok.Text3).LineHeight(1.5)
						})
					}
				}
				if s.Message != "" {
					ui.Text(c, s.Message).Font(fontUI).FontSize(fsFootnote).TextColor(tok.Text2).MaxLines(3).LineHeight(1.5)
				}
			})
		},
	})
}
