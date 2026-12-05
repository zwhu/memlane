package settings

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
)

type ProjectAccessState struct {
	Directory                    AccessDirectory
	Loaded, Loading, Busy        bool
	Request                      uint64
	Next                         time.Time
	Message                      string
	DirectoryError               string
	Signature                    string
	Defaults                     ProjectPolicy
	DefaultsDirty                bool
	DefaultsRevision             int64
	OpenProject, SettingsSection string
	RevealQueueProject           string
	PermissionSaved              map[string]time.Time
	Queues                       map[string]*ProjectQueueState
	CheckboxPending              map[string]*ProjectCheckboxPending
	SidebarQueueIndex            int
	RemoveTarget                 *AccessProject
	RemoveOpen                   bool
	RemoveBusy                   bool
	RemoveError                  string
	RemoveSummaryLoading         bool
	RemoveSummaryLoaded          bool
	RemoveSummaryError           string
	RemoveSummaryRequest         uint64
	RemovePending                int
	RemoveProcessing             int
}

func (a *Controller) accessClient() (ProjectControlClient, bool) {
	if a.config.ProjectControl == nil || strings.TrimSpace(a.config.ProjectControl.URL) == "" {
		return ProjectControlClient{}, false
	}
	return ProjectControlClient{Config: *a.config.ProjectControl, HTTP: a.client.HTTP}, true
}

func (a *Controller) RefreshProjectDirectory() {
	if a.config.GenerationSetupOnly {
		return
	}
	client, ok := a.accessClient()
	if !ok || a.access.Loading || a.access.Busy || !a.canDispatch() {
		return
	}
	a.access.Loading = true
	a.access.Next = time.Now().Add(15 * time.Second)
	a.access.Request++
	request := a.access.Request
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		directory, err := client.directory(ctx)
		a.dispatch(func() {
			if request != a.access.Request {
				return
			}
			a.access.Loading = false
			if err != nil {
				a.access.DirectoryError = err.Error()
				if IsControlAuthDenied(err) || readingUnavailable(err) {
					a.invalidateReading("")
				}
				return
			}
			a.access.DirectoryError = ""
			a.ApplyAccessDirectory(directory)
		})
	}()
}

func (a *Controller) ApplyAccessDirectory(directory AccessDirectory) {
	if a.access.Loaded && directory.Revision < a.access.Directory.Revision {
		return
	}
	if directory.CodexConnection == nil {
		directory.CodexConnection = a.access.Directory.CodexConnection
	}
	directory.Projects = slices.DeleteFunc(slices.Clone(directory.Projects), AccessProject.IsProtected)
	data, _ := json.Marshal(directory)
	signature := fmt.Sprintf("%x", sha256.Sum256(data))
	changed := !a.access.Loaded || accessPolicyChanged(a.access.Directory, directory)
	a.confirmProjectCheckboxes(directory)
	a.access.Directory = directory
	a.access.Signature = signature
	a.access.Loaded = true
	if a.access.RemoveTarget != nil && !a.access.RemoveBusy {
		if !directoryHasExactProject(directory.Projects, a.access.RemoveTarget.ID, a.access.RemoveTarget.Dataset) {
			a.clearProjectRemoveDialog()
		}
	}
	if !a.access.DefaultsDirty {
		a.access.Defaults = directory.Defaults
		a.access.DefaultsRevision = directory.Revision
	}
	// The registry is authoritative. Keep presentation order by stable ID only.
	previous := a.config
	oldProjects := previous.Projects
	registered := make(map[string]Project, len(directory.Projects))
	for _, record := range directory.Projects {
		p := Project{ID: record.ID, Name: record.Name, Dataset: record.Dataset, CodeEnabled: record.CodeEnabled, CodeDataset: record.CodeDataset}
		if len(record.Aliases) > 0 {
			p.Path = record.Aliases[0]
		}
		registered[p.ID] = p
	}
	projects := make([]Project, 0, len(registered))
	for _, old := range oldProjects {
		if p, ok := registered[old.ID]; ok {
			projects = append(projects, p)
			delete(registered, old.ID)
		}
	}
	for _, record := range directory.Projects {
		if p, ok := registered[record.ID]; ok {
			projects = append(projects, p)
			delete(registered, record.ID)
		}
	}
	a.config.Projects = projects
	a.config.Common = nil
	if directory.Common != nil && directory.Common.Dataset != "" {
		common := Project{ID: directory.Common.ID, Name: "通用记忆", Dataset: directory.Common.Dataset}
		a.config.Common = []Project{common}
	}
	a.setConfig(a.config)
	if a.host.ProjectsChanged != nil {
		a.host.ProjectsChanged(previous, a.config)
	}
	if changed {
		a.setReadingPolicyRevision(signature)
	}
}

func accessPolicyChanged(before, after AccessDirectory) bool {
	encode := func(value any) string { b, _ := json.Marshal(value); return string(b) }
	agentDefaults := func(agents []AccessAgent) map[string]string {
		defaults := map[string]string{}
		for _, agent := range agents {
			defaults[agent.ID] = agent.DefaultAccess
		}
		return defaults
	}
	if before.Defaults != after.Defaults || encode(agentDefaults(before.Agents)) != encode(agentDefaults(after.Agents)) {
		return true
	}
	for _, old := range before.Projects {
		for _, current := range after.Projects {
			if old.ID != current.ID {
				continue
			}
			old.Name, current.Name = "", ""
			old.Aliases, current.Aliases = nil, nil
			old.ToolGraph, current.ToolGraph = ToolGraphSettings{}, ToolGraphSettings{}
			old.AutoCapture, current.AutoCapture = nil, nil
			old.AutoCaptureVersion, current.AutoCaptureVersion = 0, 0
			old.AutoCaptureUpdatedAt, current.AutoCaptureUpdatedAt = "", ""
			old.AutoCaptureActor, current.AutoCaptureActor = "", ""
			old.AutoCaptureReason, current.AutoCaptureReason = "", ""
			old.LastErrorAt, current.LastErrorAt = "", ""
			old.FilteredCount, current.FilteredCount = 0, 0
			old.RecentFiltered, current.RecentFiltered = nil, nil
			if encode(old) != encode(current) {
				return true
			}
			break
		}
		// Removed associations are withdrawn by reconcileProjectReading; they
		// must not invalidate unrelated, still-authorized reading panes.
	}
	return before.Common != nil && encode(before.Common) != encode(after.Common)
}

func (a *Controller) mutateAccess(operation func(context.Context, ProjectControlClient, int64) (AccessDirectory, error), onSuccess ...func()) {
	client, ok := a.accessClient()
	if !ok || !a.access.Loaded || a.access.Busy {
		return
	}
	a.access.Busy = true
	a.access.Loading = false
	a.access.Message = "正在保存并核对实际权限…"
	a.access.Request++
	request, revision := a.access.Request, a.access.Directory.Revision
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 125*time.Second)
		defer cancel()
		directory, err := operation(ctx, client, revision)
		a.dispatch(func() {
			if request != a.access.Request {
				return
			}
			a.access.Busy = false
			if err != nil {
				a.access.Message = err.Error()
				return
			}
			for _, fn := range onSuccess {
				fn()
			}
			a.ApplyAccessDirectory(directory)
			a.access.Message = "设置已保存；生效状态以官方核对结果为准"
		})
	}()
}
