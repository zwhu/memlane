package app

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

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
	Request                                                         uint64
	SuggestionRequest                                               uint64
}

func (a *App) openProjectCreation(projectID string) {
	a.projectUI.SidebarMenuOpen = false
	a.closeUnifiedSearch()
	s := &a.projectCreate
	s.Open = true
	s.Focus = true
	if s.Submitted {
		return
	}
	if s.TargetProject != projectID {
		*s = projectCreateState{
			Open: true, Focus: true, TargetProject: projectID,
			Request: s.Request + 1, SuggestionRequest: s.SuggestionRequest + 1,
		}
	}
	if projectID != "" {
		for _, p := range a.access.Directory.Projects {
			if p.ID == projectID {
				s.Selected = &projectSuggestion{p.ID, p.Name, "project"}
				s.Name = p.Name
				break
			}
		}
	} else {
		a.syncProjectCreateAgentAccess()
	}
	if projectID == "" && !s.Loading && !s.Saving {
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

func isProtectedProjectName(name string) bool {
	return strings.EqualFold(strings.TrimSpace(name), "ml-user-profiles")
}

func (a *App) loadProjectSuggestions() {
	s := &a.projectCreate
	client, ok := a.accessClient()
	if !ok || a.Update == nil || s.Saving || s.Submitted {
		return
	}
	s.Loading = true
	s.SuggestionRequest++
	request := s.SuggestionRequest
	registered := append([]AccessProject(nil), a.access.Directory.Projects...)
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
		suggestions := []projectSuggestion{}
		known := map[string]bool{}
		knownAliases := map[string]bool{}
		for _, p := range registered {
			known[p.Dataset] = true
			for _, alias := range p.Aliases {
				if clean := filepath.Clean(strings.TrimSpace(alias)); clean != "" && filepath.IsAbs(clean) {
					knownAliases[clean] = true
				}
			}
		}
		if dsErr == nil {
			for _, d := range rows {
				if !known[d.ID] {
					suggestions = append(suggestions, projectSuggestion{d.ID, d.Name, "dataset"})
				}
			}
		}
		workspaces := []DiscoveredWorkspace{}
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
			s.Loading = false
			s.Loaded = true
			s.Suggestions = suggestions
			s.Workspaces = workspaces
			s.SuggestionError = ""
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
	s.TargetProject = ""
	s.Selected = nil
	s.Name = name
	s.Folder = clean
	s.Message = ""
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
	s.Folder = filepath.Clean(path)
	s.Message = ""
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
	s.Saving = true
	s.Submitted = true
	s.Message = ""
	a.access.Busy = true
	s.Request++
	request := s.Request
	revision := a.access.Directory.Revision
	selected := s.Selected
	target := s.TargetProject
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
		if target != "" {
			project, err = client.rename(ctx, revision, target, name)
		} else if selected != nil && selected.Kind == "project" && folder == "" {
			project.ID = selected.ID
		} else if selected != nil && selected.Kind == "project" {
			project, err = client.alias(ctx, revision, selected.ID, folder)
		} else {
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
						project = row
						found = true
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
			s.Saving = false
			a.access.Busy = false
			s.ResultID = project.ID
			if err != nil {
				s.Message = "保存结果尚未确认，请核对本次操作。"
				status, hasStatus := httpStatusCode(err)
				if hasStatus && (status == http.StatusConflict || status == http.StatusBadRequest || status == http.StatusForbidden || status == http.StatusNotFound) {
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
	s.Open = false
	s.Loading = false
	s.Submitted = false
	s.SuggestionRequest++
	s.Name = ""
	s.Folder = ""
	s.Selected = nil
	s.ResultID = ""
	s.SuggestionError = ""
	s.Loaded = false
	s.Suggestions = nil
	s.Workspaces = nil
	s.AgentAccess = nil
	s.TargetProject = ""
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
	s.Folder = filepath.Clean(paths[0])
	s.Message = ""
	if strings.TrimSpace(s.Name) == "" {
		s.Name = filepath.Base(s.Folder)
	}
}
