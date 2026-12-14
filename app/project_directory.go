package app

import (
	"encoding/json"
	"fmt"
	kitui "github.com/zwhu/memlane/kit/ui"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/settings"
)

type (
	ProjectPolicy          = settings.ProjectPolicy
	ProjectOverride        = settings.ProjectOverride
	AccessApplied          = settings.AccessApplied
	AccessProject          = settings.AccessProject
	AccessAgent            = settings.AccessAgent
	AgentInstallation      = settings.AgentInstallation
	ProjectBinding         = settings.ProjectBinding
	AccessDirectory   = settings.AccessDirectory
	CodexConnection   = settings.CodexConnection
)

type ProjectControlClient struct {
	Config ProjectControlConfig
	HTTP   *http.Client
}

func (a *App) accessClient() (ProjectControlClient, bool) {
	if a.Config.ProjectControl == nil || strings.TrimSpace(a.Config.ProjectControl.URL) == "" {
		return ProjectControlClient{}, false
	}
	return ProjectControlClient{Config: *a.Config.ProjectControl, HTTP: a.Client.HTTP}, true
}

func (a *App) projectAddMenu(c *ui.Context) {
	readingAction(c, "新建项目", kitui.IconPlus, func() { a.openProjectCreation("") }).Size(28, 28).BorderWidth(0).Background(ui.Transparent)
}

func (a *App) reconcileProjectReading(oldProjects, oldCommon []Project) {
	for _, old := range append(append([]Project(nil), oldProjects...), oldCommon...) {
		retained := false
		for _, p := range append(append([]Project(nil), a.Config.Projects...), a.Config.Common...) {
			if p.ID == old.ID && p.Dataset == old.Dataset {
				retained = true
				break
			}
		}
		if !retained {
			a.InvalidateReading(old.Dataset)
		}
	}
	indexFor := func(page string, index int) int {
		old, current := oldProjects, a.Config.Projects
		if page == "通用知识" {
			old, current = oldCommon, a.Config.Common
		}
		if index < 0 || index >= len(old) {
			return -1
		}
		for n, p := range current {
			if p.ID == old[index].ID && p.Dataset == old[index].Dataset {
				return n
			}
		}
		return -1
	}
	panes := make(map[string]*pane, len(a.panes))
	for key, state := range a.panes {
		r, ok := parsePaneRoute(key)
		if !ok || !r.IsProjectScoped() {
			panes[key] = state
			continue
		}
		if next := indexFor(r.Page, r.Project); next >= 0 {
			if next != r.Project {
				if state.cancel != nil {
					state.cancel()
					state.Loading = false
				}
				if state.readCancel != nil {
					state.readCancel()
					state.Reading = false
				}
			}
			panes[appRoute{Page: r.Page, Project: next, Kind: r.Kind}.Key()] = state
		} else {
			if state.cancel != nil {
				state.cancel()
			}
			if state.readCancel != nil {
				state.readCancel()
			}
		}
	}
	a.panes = panes
	if a.currentRoute().IsProjectScoped() {
		if next := indexFor(a.page, a.project); next >= 0 {
			a.project = next
		} else if !a.retainCommonRoute() {
			a.page, a.project = "总览", 0
			a.epoch++
			a.closeUnifiedSearch()
		}
	}
	if a.overviewPendingAfterRecovery && a.access.Loaded {
		a.overviewPendingAfterRecovery = false
		if !a.windowHidden && a.page == "总览" && a.Update != nil && !a.isExternalManagedStoreStopped() &&
			a.overviewState.ScopeKey != a.overviewScope() {
			a.loadOverview(true)
		}
	}
}

type projectVisibilityState struct {
	Version int             `json:"version"`
	Hidden  map[string]bool `json:"hidden_projects"`
	path    string
	loaded  bool
}

func (a *App) projectVisibilityPath() (string, error) {
	return a.clientStateSiblingPath("project-visibility.json", "项目隐藏设置存储位置不可用")
}

func readProjectVisibility(path string) (projectVisibilityState, error) {
	s := projectVisibilityState{Version: 1, Hidden: map[string]bool{}, path: path, loaded: true}
	if path == "" {
		return s, nil
	}
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return s, fmt.Errorf("项目隐藏设置无法读取")
	}
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return s, nil
	}
	if err != nil || json.Unmarshal(b, &s) != nil || s.Version != 1 || s.Hidden == nil {
		return projectVisibilityState{path: path, loaded: true}, fmt.Errorf("项目隐藏设置无法读取")
	}
	return s, nil
}

func (a *App) loadProjectVisibility() {
	path, _ := a.projectVisibilityPath()
	if !a.projectVisibility.loaded || a.projectVisibility.path != path {
		a.projectVisibility, _ = readProjectVisibility(path)
	}
}

func (a *App) projectIsHidden(p Project) bool {
	return a.projectVisibility.Hidden[p.ID+"/"+p.Dataset]
}

func (a *App) setProjectHidden(p Project, hidden bool) error {
	path, err := a.projectVisibilityPath()
	if err != nil {
		return err
	}
	next, err := readProjectVisibility(path)
	if err != nil {
		return err
	}
	key := p.ID + "/" + p.Dataset
	if hidden {
		next.Hidden[key] = true
	} else {
		delete(next.Hidden, key)
	}
	b, err := json.Marshal(next)
	if err != nil || writePrivateJSONFile(path, b) != nil {
		return fmt.Errorf("项目隐藏设置未保存")
	}
	a.projectVisibility = next
	return nil
}

func writePrivateJSONFile(path string, b []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".private-json-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err = f.Chmod(0600); err == nil {
		_, err = f.Write(b)
	}
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		if info, statErr := os.Lstat(path); statErr == nil && info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing to replace symbolic link: %s", path)
		} else if statErr != nil && !os.IsNotExist(statErr) {
			return statErr
		}
		err = os.Rename(f.Name(), path)
	}
	return err
}

func (a *App) projectVisibilityMenu(c *ui.Context, item ui.Element, project Project) {
	item.ContextMenu(func(m *ui.Menu) {
		hidden, label := a.projectIsHidden(project), "隐藏项目"
		if hidden {
			label = "取消隐藏"
		}
		kitui.BuildMenu(m, []kitui.MenuItem{{
			Label: label,
			OnSelect: func() {
				if err := a.setProjectHidden(project, !hidden); err != nil {
					c.Toast(err.Error())
				} else if hidden {
					c.Toast("已恢复显示「" + project.Name + "」")
				} else {
					c.Toast("已隐藏「" + project.Name + "」，可从全部项目中恢复")
				}
			},
		}})
	})
}

func (c *overviewController) openAllProjects() {
	c.allProjectsOpen = true
	c.allProjectsScroll = ui.ScrollState{}
}

func (a *App) allProjectsDialog(c *ui.Context) {
	if !a.allProjectsOpen {
		return
	}
	_, h := c.Size()
	maxListH := max(float32(180), h-240)
	kitui.Dialog(c, &tok.Tokens, &a.allProjectsOpen, kitui.DialogOptions{
		Key: "all-projects-modal", Title: "全部项目", Width: kitui.DialogLarge,
		Hint: "右键可清空项目通知或隐藏 / 恢复显示", CancelText: "关闭", HideConfirm: true,
		Body: func() {
			ui.Scroll(c.Key("all-projects-list")).FillWidth().MaxHeight(maxListH).MinHeight(0).TrackScroll(&a.allProjectsScroll).Children(func() {
				if len(a.Config.Projects) == 0 {
					ui.Text(c, "暂无项目").Font(fontUI).FontSize(fsFootnote).TextColor(tok.Text3).Padding(sp4, 0)
					return
				}
				ui.Column(c).FillWidth().Gap(0).Children(func() {
					for idx, p := range a.Config.Projects {
						index, project, hidden := idx, p, a.projectIsHidden(p)
						row := ui.Row(c.Key("all-project-"+project.ID)).Label("全部项目："+project.Name).
							FillWidth().MinHeight(56).AlignItems(ui.Center).Gap(sp3)
						if allProjectRowHasSeparator(idx, len(a.Config.Projects)) {
							row.BorderWidth(0, 0, 1, 0).BorderColor(tok.Border)
						}
						a.projectVisibilityMenu(c, row, project)
						row.Children(func() {
							open := ui.ButtonBase(c.Key("all-project-open-"+project.ID)).Role(ui.RoleButton).Label("打开项目："+project.Name).
								Grow(1).MinWidth(0).Justify(ui.Start).AlignItems(ui.Center).Gap(10).Padding(sp2, sp1).Radius(radius).BorderWidth(0).Cursor(ui.CursorPointer)
							open.Background(kitui.HoverColor(open, "all-project-surface", ui.Transparent, tok.Hover))
							kitui.ButtonPress(open, 0.995)
							open.Children(func() {
								ui.Icon(c, kitui.IconFolder).FontSize(16).TextColor(tok.Text2).Shrink(0)
								ui.Column(c).Grow(1).MinWidth(0).Gap(4).Children(func() {
									ui.Text(c, project.Name).Font(fontUI).FontSize(fsBody).FontWeight(500).TextColor(tok.Text1).MaxLines(2)
									path := project.Path
									if path == "" {
										path = "未关联路径"
									}
									ui.Text(c, path).Font(fontMono).FontSize(fsCaption).TextColor(tok.Text3).SingleLine().Tooltip(path)
								})
							}).OnClick(func() { a.allProjectsOpen = false; a.navigate("知识", index) })
							if hidden {
								ui.Row(c).Shrink(0).Gap(sp2).AlignItems(ui.Center).Children(func() {
									kitui.Badge(c, &tok.Tokens, "已隐藏", "")
									kitui.SmallButton(c, &tok.Tokens, "取消隐藏", nil, func() {
										if err := a.setProjectHidden(project, false); err != nil {
											c.Toast(err.Error())
										} else {
											c.Toast("已恢复显示「" + project.Name + "」")
										}
									}).Label("取消隐藏项目：" + project.Name)
								})
							}
						})
					}
				})
			})
		},
	})
}

// allProjectRowHasSeparator 只在相邻行之间画 1px 分隔线：列表无首顶线、无末底线，
// 单行列表因此不出现多余上下边框（与 kit/ui.Group 的分隔规则一致）。
func allProjectRowHasSeparator(index, count int) bool {
	return index >= 0 && index < count-1
}
