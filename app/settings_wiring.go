package app

import (
	"errors"
	"time"

	"github.com/zwhu/memlane/app/settings"
	"github.com/zwhu/memlane/internal/runtimeassets"
)

func (a *App) settingsHost() settings.Host {
	shell := appShellAdapter{a}
	return settings.Host{
		Dispatcher: shell, Router: shell, Session: shell, Theme: shell,
		DispatchReady: func() bool { return a.Update != nil },
		RuntimeAssets: runtimeassets.FS, BrandMark: sidebarBrandMark,
		WindowHidden:    func() bool { return a.windowHidden },
		WindowInactive:  func() bool { return a.windowInactive },
		OverviewPending: a.coldStartOverviewPending,
		ConfigChanged:   func(config Config) { a.Config, a.Client.Config = config, config },
		RuntimeConfigLoaded: func(Config) {
			a.configError = ""
			a.overviewFirstUse = overviewFirstUseState{}
			a.loadProjectVisibility()
		},
		RuntimeReady: a.startRuntime,
		ProjectsChanged: func(previous, _ Config) {
			if s := &a.projectCreate; s.Open && s.TargetProject == "" && !s.Saving {
				a.syncProjectCreateAgentAccess()
			}
			a.reconcileProjectReading(previous.Projects, previous.Common)
		},
		CurrentProject: a.current, EditProject: a.openProjectCreation,
		OpenProjectManagement: func(id string) {
			for index, project := range a.Config.Projects {
				if project.ID == id {
					a.openProjectSettings(index)
					return
				}
			}
		},
		BaseReadingIdentity:     a.cachedBaseReadingIdentity,
		ReadingPolicyChanged:    a.SetReadingPolicyRevision,
		InvalidateDataset:       a.InvalidateReading,
		KnowledgeCatalogChanged: a.handleKnowledgeCatalogVersionChanged,
		ReloadGraphAssets:       a.reloadGraphAssetsAfterOwnerSwitch,
		RefreshGraph:            a.loadGraph,
		ChooseProjectFolder: func() (string, error) {
			if a.ChooseProjectFolder != nil {
				return a.ChooseProjectFolder()
			}
			return "", nil
		},
		ChooseDiagnosticPath: func() (string, error) {
			if a.ChooseDiagnosticPath != nil {
				return a.ChooseDiagnosticPath()
			}
			return "", nil
		},
		OpenExistingAgent: func(path string) error {
			if a.OpenExistingAgent != nil {
				return a.OpenExistingAgent(path)
			}
			return errors.New("无法打开 Agent")
		},
		OpenExternalURL: func(url string) error {
			if a.OpenExternalURL != nil {
				return a.OpenExternalURL(url)
			}
			return errors.New("无法打开链接")
		},
		Appearance: a.AppearancePreference, SetAppearance: a.setAppearancePreference,
		KeepAliveOnQuit: a.KeepAliveOnQuit, SetKeepAliveOnQuit: a.SetKeepAliveOnQuit,
		RefreshOpenAtLogin: a.RefreshOpenAtLoginAsync,
		OpenAtLogin:        a.OpenAtLogin, ToggleOpenAtLogin: a.ToggleOpenAtLogin, OpenAtLoginError: func() string { return a.desktopPrefs.LoginError },
		RenderVersionUpdate: a.versionUpdateSettings,
	}
}

func (a *App) Start() {
	a.syncSettingsTransport()
	a.settingsController.Start()
}

func (a *App) syncSettingsTransport() {
	a.settingsController.UseTransport(a.Config, a.Client.HTTP)
}

func (a *App) RefreshProjectDirectory() {
	a.syncSettingsTransport()
	a.settingsController.RefreshProjectDirectory()
}

func (a *App) RefreshIntegrations() {
	a.syncSettingsTransport()
	a.settingsController.RefreshIntegrations()
}

func (a *App) applyAccessDirectory(directory AccessDirectory) {
	a.syncSettingsTransport()
	a.settingsController.ApplyAccessDirectory(directory)
}

func (a *App) health() {
	a.syncSettingsTransport()
	a.settingsController.RefreshServiceMonitor()
}

func (a *App) refreshServiceMonitorIfDue(now time.Time) {
	a.syncSettingsTransport()
	a.settingsController.RefreshServiceMonitorIfDue(now)
}

func (a *App) RefreshVisibleStatus(now time.Time) {
	if a.windowHidden || a.windowInactive || a.settingsController.InitialSetup() || a.Config.GenerationSetupOnly {
		return
	}
	if a.isExternalManagedStoreStopped() {
		return
	}
	a.syncSettingsTransport()
	a.settingsController.RefreshVisibleStatus(now)
	if snap := a.monitor.Snapshot; snap != nil && snap.Summary != nil && snap.Summary.TodayKnowledgeCount != nil &&
		snap.Summary.TodayDay != "" && a.overviewState.Loaded &&
		!a.monitor.LastCheckedAt.Before(a.overviewState.V2LoadedAt) &&
		a.overviewState.V2DayBuckets[snap.Summary.TodayDay] != *snap.Summary.TodayKnowledgeCount {
		a.overview.RefreshAt = time.Time{}
	}
	a.refreshOverviewIfDue(now)
}

func (a *App) refreshSidebarQueueIfDue(now time.Time) {
	a.syncSettingsTransport()
	a.settingsController.RefreshSidebarQueueIfDue(now)
}

func (a *App) refreshSidebarQueueForTray(now time.Time) {
	a.syncSettingsTransport()
	a.settingsController.RefreshSidebarQueueForTray(now)
}

func (a *App) pollServiceMonitor(allowLogs bool) {
	a.syncSettingsTransport()
	a.settingsController.PollServiceMonitor(allowLogs)
}

func (a *App) projectQueueStateForAsync(p AccessProject) *ProjectQueueState {
	return a.settingsController.ProjectQueue(p)
}

func (a *App) projectQueueStateFor(p AccessProject) *ProjectQueueState {
	return a.settingsController.ProjectQueue(p)
}

func (a *App) existingProjectQueueState(p AccessProject) *ProjectQueueState {
	return a.settingsController.ExistingProjectQueue(p)
}

func (a *App) isSetupOnlyRuntime() bool {
	a.syncSettingsTransport()
	return a.settingsController.SetupOnlyRuntime()
}

type ProjectQueueState = settings.ProjectQueueState

func (a *App) openProjectSettings(index int) {
	if index < 0 || index >= len(a.Config.Projects) {
		return
	}
	id, origin := a.Config.Projects[index].ID, a.readingLocation()
	a.navigateKind("知识", index, "管理")
	a.access.OpenProject, a.settingsOrigin = id, origin
	a.access.RevealQueueProject = ""
}

func (a *App) openProjectQueueStatus(index int) {
	if index < 0 || index >= len(a.Config.Projects) {
		return
	}
	a.syncSettingsTransport()
	a.settingsController.OpenProjectQueue(a.Config.Projects[index].ID)
}

func (a *App) openSettingsFromDeferredBanner() {
	appShellAdapter{a}.NavigateSettings("记忆提炼")
}
