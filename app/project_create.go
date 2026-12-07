package app

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/settings"
	kitui "github.com/zwhu/memlane/kit/ui"
)

type projectCreateState struct {
	Open, Focus, Loading, Saving, Loaded            bool
	Name, Folder, TargetProject, Message, LoadError string
	Workspaces                                      []DiscoveredWorkspace
	Request, SuggestionRequest                      uint64
}

var cachedUserHomeDir = sync.OnceValue(func() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Clean(home)
})

func compactWorkspacePath(path string) string {
	if home := cachedUserHomeDir(); home != "" && strings.HasPrefix(path, home+string(filepath.Separator)) {
		return "~" + strings.TrimPrefix(path, home)
	}
	return path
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
	if !s.Loading && !s.Saving {
		a.loadProjectSuggestions()
	}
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
		known := map[string]bool{}
		for _, p := range registered {
			for _, alias := range p.Aliases {
				if clean := filepath.Clean(strings.TrimSpace(alias)); filepath.IsAbs(clean) {
					known[clean] = true
				}
			}
		}
		var workspaces []DiscoveredWorkspace
		for _, w := range wsRows {
			if clean := filepath.Clean(strings.TrimSpace(w.Path)); wsErr == nil && filepath.IsAbs(clean) && !known[clean] {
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
	s, clean := &a.projectCreate, filepath.Clean(strings.TrimSpace(w.Path))
	if s.Saving || !a.access.Loaded || a.access.Busy || clean == "" || !filepath.IsAbs(clean) {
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
	if path, err := a.ChooseProjectFolder(); err != nil {
		s.Message = "暂时无法打开文件夹选择器"
	} else if path != "" {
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
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 125*time.Second)
		defer cancel()
		var project AccessProject
		var directory AccessDirectory
		var err error
		if target != "" {
			project, err = client.rename(ctx, revision, target, name)
		} else {
			project, err = client.create(ctx, revision, name, folder, "", nil)
		}
		if err == nil {
			directory, err = client.directory(ctx)
		}
		a.Update(func() {
			if request != s.Request || a.Config.ProjectControl == nil || *a.Config.ProjectControl != client.Config {
				return
			}
			s.Saving, a.access.Busy = false, false
			if err != nil {
				if status, ok := httpStatusCode(err); ok && status == http.StatusConflict {
					s.Message = settings.ControlUserError(err)
				} else {
					s.Message = "未能保存，请检查项目名称与目录后重试。"
				}
				a.RefreshProjectDirectory()
				return
			}
			a.applyAccessDirectory(directory)
			if project.ID == "" {
				s.Message = "保存失败，请重试。"
				return
			}
			editing := s.TargetProject != ""
			*s = projectCreateState{Request: s.Request, SuggestionRequest: s.SuggestionRequest + 1}
			if editing {
				return
			}
			for index, p := range a.Config.Projects {
				if p.ID == project.ID {
					a.navigate("知识", index)
					return
				}
			}
			s.Message = fmt.Sprintf("项目 %s 已创建", project.ID)
		})
	}()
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
	if info, err := os.Stat(paths[0]); err != nil || !info.IsDir() || !filepath.IsAbs(paths[0]) {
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

const (
	projectCreateInputHeight float32 = 36
	projectCreateRowMinH     float32 = 60
	projectCreateActionWidth float32 = 96
)

func projectCreateSection(c *ui.Context, key, label, count string, content func()) ui.Element {
	ctx := c
	if key != "" {
		ctx = c.Key(key)
	}
	return ui.Column(ctx).FillWidth().Gap(sp2).Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(sp2).Children(func() {
			ui.Text(c, label).Font(fontUI).FontSize(fsFootnote).FontWeight(500).TextColor(tok.Text2).LineHeight(1.35).SingleLine()
			if count != "" {
				ui.Spacer(c)
				ui.Text(c, count).Font(fontUI).FontSize(fsCaption).FontWeight(400).FontFeatures("tnum").TextColor(tok.Text3).LineHeight(1.35).SingleLine().Shrink(0)
			}
		})
		if content != nil {
			content()
		}
	})
}

func projectCreateIconSlot(c *ui.Context, content func()) ui.Element {
	return ui.Box(c).Size(kitui.IconBox, kitui.IconBox).AlignItems(ui.Center).Justify(ui.Center).Shrink(0).Children(content)
}

func (a *App) projectCreateFolderZone(c *ui.Context) {
	s := &a.projectCreate
	zone := ui.Row(c.Key("create-project-folder-zone")).FillWidth().MinHeight(projectCreateRowMinH).
		Padding(sp3, sp4).Gap(sp3).AlignItems(ui.Center).
		Background(tok.Fill1).Border(1, tok.Border).Radius(kitui.RadiusCard).Children(func() {
		if s.Folder == "" {
			projectCreateIconSlot(c, func() {
				ui.Icon(c, kitui.IconFolder).FontSize(kitui.IconGlyph).TextColor(tok.Text3)
			})
			ui.Column(c).Grow(1).MinWidth(0).Children(func() {
				ui.Text(c, "选择或拖入这台电脑上的项目文件夹").
					Font(fontUI).FontSize(fsFootnote).FontWeight(400).TextColor(tok.Text3).
					LineHeight(1.35).FillWidth().MinWidth(0).SingleLine().Tooltip("选择或拖入这台电脑上的项目文件夹")
			})
			kitui.SmallButton(c, &tok.Tokens, "添加文件夹", kitui.IconPlus, a.selectProjectFolder).
				Width(projectCreateActionWidth).Justify(ui.Center).
				Disabled(s.Saving || a.ChooseProjectFolder == nil)
			return
		}
		folderName := filepath.Base(s.Folder)
		folderPath := compactWorkspacePath(s.Folder)
		projectCreateIconSlot(c, func() {
			ui.Icon(c, kitui.IconFolder).FontSize(kitui.IconGlyph).TextColor(tok.Text2)
		})
		ui.Column(c).Grow(1).MinWidth(0).Gap(sp1).Children(func() {
			ui.Text(c, folderName).Font(fontUI).FontSize(fsBody).FontWeight(500).TextColor(tok.Text1).
				LineHeight(1.35).FillWidth().MinWidth(0).SingleLine().Tooltip(folderName)
			ui.Text(c, folderPath).Font(fontUI).FontSize(fsFootnote).FontWeight(400).TextColor(tok.Text3).
				LineHeight(1.35).FillWidth().MinWidth(0).SingleLine().Tooltip(s.Folder)
		})
		removeBtn := ui.ButtonBase(c.Key("create-project-folder-remove")).Role(ui.RoleButton).
			Label("移除源文件夹").Tooltip("移除源文件夹").Cursor(ui.CursorPointer).
			Size(28, 28).Radius(radius).BorderWidth(0).
			AlignItems(ui.Center).Justify(ui.Center).Shrink(0).Disabled(s.Saving)
		removeBtn.Background(kitui.HoverColor(removeBtn, "folder-remove-bg", ui.Transparent, tok.Hover))
		kitui.ButtonPress(removeBtn, 0.92)
		icoCol := tok.Text3
		if removeBtn.Hovered() {
			icoCol = tok.Text1
		}
		removeBtn.Children(func() {
			ui.Icon(c, kitui.IconClose).FontSize(14).TextColor(icoCol)
		}).OnClick(func() { s.Folder = "" })
	})
	if !s.Saving {
		if zone.FileDragOver() {
			zone.BorderColor(tok.Accent).Background(tok.AccentSofter)
		}
		if files := zone.DroppedFiles(); len(files) > 0 {
			a.acceptProjectFolderDrop(files)
		}
	}
}

func (a *App) discoveredWorkspaceSection(c *ui.Context, key, title string, workspaces []DiscoveredWorkspace) {
	if len(workspaces) == 0 {
		return
	}
	s := &a.projectCreate
	projectCreateSection(c, key, title, strconv.Itoa(len(workspaces)), func() {
		ui.Column(c).FillWidth().Gap(1).Dividers(1, tok.Border).
			Background(tok.Fill1).Border(1, tok.Border).Radius(kitui.RadiusCard).Clip().Children(func() {
			for _, ws := range workspaces {
				ws := ws
				summary := discoveredWorkspaceSummary(ws)
				ui.Row(c.Key("discovered-ws-"+ws.Path)).FillWidth().MinHeight(projectCreateRowMinH).
					Padding(sp3, sp4).Gap(sp3).AlignItems(ui.Center).Children(func() {
					projectCreateIconSlot(c, func() {
						if kind, _, ok := resolveAgentBrand(ws.AgentKind, ws.AgentID); ok {
							agentLogo(c, agentBrandIcon(kind), kitui.IconGlyph)
							return
						}
						ui.Icon(c, kitui.IconFolder).FontSize(kitui.IconGlyph).TextColor(tok.Text2)
					})
					ui.Column(c).Grow(1).MinWidth(0).Gap(sp1).Children(func() {
						ui.Text(c, ws.Name).Font(fontUI).FontSize(fsBody).FontWeight(500).TextColor(tok.Text1).
							LineHeight(1.35).FillWidth().MinWidth(0).SingleLine().Tooltip(ws.Name)
						ui.Text(c, summary).Font(fontUI).FontSize(fsFootnote).FontWeight(400).TextColor(tok.Text3).
							LineHeight(1.35).FillWidth().MinWidth(0).SingleLine().Tooltip(summary)
					})
					kitui.SmallButton(c, &tok.Tokens, "加入项目", kitui.IconPlus, func() { a.quickAddDiscoveredWorkspace(ws) }).
						Width(projectCreateActionWidth).Justify(ui.Center).
						Label("一键加入项目：" + ws.Name).Disabled(s.Saving || !a.access.Loaded || a.access.Busy)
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
			ui.Column(c).FillWidth().Padding(sp1, 0).Gap(sp5).Children(func() {
				projectCreateSection(c, "create-project-name-field", "项目名称", "", func() {
					input := ui.TextInput(c.Key("create-project-name"), &s.Name).
						Label("项目名称").Placeholder("项目名称").
						Font(fontUI).FontSize(fsBody).Height(projectCreateInputHeight).
						FillWidth().Disabled(s.Saving)
					if s.Focus {
						input.Focus()
						s.Focus = false
					}
				})
				if s.TargetProject == "" {
					projectCreateSection(c, "create-project-folder-field", "源文件夹", "", func() {
						a.projectCreateFolderZone(c)
					})
					var chatWS, hostWS []DiscoveredWorkspace
					for _, ws := range s.Workspaces {
						if ws.LastSource == "host_history" {
							hostWS = append(hostWS, ws)
						} else {
							chatWS = append(chatWS, ws)
						}
					}
					a.discoveredWorkspaceSection(c, "create-project-chat-ws", "近期对话发现的项目", chatWS)
					a.discoveredWorkspaceSection(c, "create-project-host-ws", "本机历史项目", hostWS)
					if s.LoadError != "" {
						kitui.AlertBanner(c, &tok.Tokens, "create-project-load-err", "danger", s.LoadError, "", func() {
							kitui.SmallButton(c, &tok.Tokens, "重新读取", kitui.IconRefresh, a.loadProjectSuggestions).
								Width(projectCreateActionWidth).Justify(ui.Center).
								Disabled(s.Saving || s.Loading)
						}).Radius(kitui.RadiusCard)
					} else if s.Loaded && len(s.Workspaces) == 0 {
						kitui.EmptyState(c, &tok.Tokens, "create-project-no-ws", "没有发现尚未关联的项目",
							"在已接入的 Agent 中发起对话，或在「设置 → Agent 与模型」接入宿主后将自动发现项目").
							MinHeight(144).Padding(sp3, sp5)
					}
				}
				if s.Message != "" {
					kitui.AlertBanner(c, &tok.Tokens, "create-project-msg", "warn", s.Message, "", nil).Radius(kitui.RadiusCard)
				}
			})
		},
	})
}
