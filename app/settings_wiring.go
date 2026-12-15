package app

import (
	"errors"
	"time"

	"github.com/zwhu/memlane/app/settings"
	"github.com/zwhu/memlane/internal/runtimeassets"
)

type ProjectQueueState = settings.ProjectQueueState

func (a *App) settingsHost() settings.Host {
	return settings.Host{
		Shell:           a.shellContext(),
		Prefs:           appShellAdapter{a},
		RuntimeAssets:   runtimeassets.FS,
		BrandMark:       sidebarBrandMark,
		OverviewPending: a.coldStartOverviewPending,
		ConfigChanged:   func(config Config) { a.Config, a.Client.Config = config, config },
		RuntimeConfigLoaded: func(Config) {
			a.configError = ""
			a.overviewFirstUse = overviewFirstUseState{}
			if !a.access.Loaded {
				a.overviewPendingAfterRecovery = true
			}
			a.loadProjectVisibility()
		},
		RuntimeReady: a.startRuntime,
		ProjectsChanged: func(previous, _ Config) { a.reconcileProjectReading(previous.Projects, previous.Common) },
		EditProject:     a.openProjectCreation,
		OpenProjectManagement: func(id string) {
			for index, project := range a.Config.Projects {
				if project.ID == id {
					a.openProjectSettings(index)
					return
				}
			}
		},
		OpenProjectRawWithReadPath: func(projectID, readPath string) {
			for index, project := range a.Config.Projects {
				if project.ID == projectID {
					a.navigateKind("知识", index, "原始记录")
					a.setRawReadPathFilter(a.state(), readPath)
					return
				}
			}
		},
		BaseReadingIdentity:     a.cachedBaseReadingIdentity,
		ReadingPolicyChanged:    a.SetReadingPolicyRevision,
		InvalidateDataset:       a.InvalidateReading,
		KnowledgeCatalogChanged: a.handleKnowledgeCatalogVersionChanged,
		ChooseProjectFolder: func() (string, error) {
			if a.ChooseProjectFolder != nil {
				return a.ChooseProjectFolder()
			}
			return "", nil
		},
		OpenExternalURL: func(url string) error {
			if a.OpenExternalURL != nil {
				return a.OpenExternalURL(url)
			}
			return errors.New("无法打开链接")
		},
		RenderVersionUpdate: a.versionUpdateSettings,
		OnboardingExited: func(triggerCoach bool) {
			if triggerCoach {
				a.startCoachMarks()
			}
		},
		ReplayCoachMarks: func() {
			a.navigate("总览", 0)
			a.startCoachMarks()
		},
		TotalKnowledgeCount: func() int {
			return max(a.overviewState.V2TotalKnowledge, len(a.overviewState.Snapshot.Knowledge))
		},
	}
}

func (a *App) syncSettingsTransport() { a.settingsController.UseTransport(a.Config, a.Client.HTTP) }
func (a *App) Start()                 { a.syncSettingsTransport(); a.settingsController.Start() }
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
func (a *App) health() { a.syncSettingsTransport(); a.settingsController.RefreshServiceMonitor() }
func (a *App) refreshServiceMonitorIfDue(now time.Time) {
	a.syncSettingsTransport()
	a.settingsController.RefreshServiceMonitorIfDue(now)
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

func (a *App) RefreshVisibleStatus(now time.Time) {
	if a.windowHidden || a.windowInactive || a.settingsController.InitialSetup() || a.Config.GenerationSetupOnly || a.isExternalManagedStoreStopped() {
		return
	}
	a.syncSettingsTransport()
	a.settingsController.RefreshVisibleStatus(now)
	overviewAt := a.overviewState.V2LoadedAt
	if a.overviewState.LastBootstrapAttemptAt.After(overviewAt) {
		overviewAt = a.overviewState.LastBootstrapAttemptAt
	}
	if a.monitor.ControlReachable && a.overviewState.Error == "" && a.overviewState.ActivityError == "" {
		if snap := a.monitor.Snapshot; snap != nil && snap.Summary != nil && snap.Summary.TodayKnowledgeCount != nil &&
			snap.Summary.TodayDay != "" && a.overviewState.Loaded &&
			!a.monitor.LastCheckedAt.Before(overviewAt) &&
			!a.monitor.LastCheckedAt.Equal(a.overviewMonitorCheckedAt) &&
			a.overviewState.V2DayBuckets[snap.Summary.TodayDay] != *snap.Summary.TodayKnowledgeCount {
			a.overviewMonitorCheckedAt = a.monitor.LastCheckedAt
			a.markOverviewRefreshDue()
		}
	}
	a.refreshOverviewIfDue(now)
}

func (a *App) openProjectSettings(index int) {
	if index < 0 || index >= len(a.Config.Projects) {
		return
	}
	id, origin := a.Config.Projects[index].ID, a.readingLocation()
	a.navigateKind("知识", index, "管理")
	a.access.OpenProject, a.settingsOrigin, a.access.RevealQueueProject = id, origin, ""
}

func (a *App) openProjectQueueStatus(index int) {
	if index < 0 || index >= len(a.Config.Projects) {
		return
	}
	a.syncSettingsTransport()
	a.settingsController.OpenProjectQueue(a.Config.Projects[index].ID)
}
