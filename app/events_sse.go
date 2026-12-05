package app

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/zwhu/memlane/app/api"
)

var (
	eventStreamMu                    sync.Mutex
	eventStreamInitialBackoff        time.Duration
	eventStreamFallbackRetryInterval time.Duration
	eventStreamPollInterval          time.Duration
)

type eventStreamRunner struct {
	cancel context.CancelFunc
	done   chan struct{}
	client *api.EventStreamClient
}

// StartEventStream starts the authenticated gateway SSE subscription if a local
// control endpoint is configured. It is idempotent and stops cleanly via StopEventStream.
func (a *App) StartEventStream() {
	a.startEventStream()
}

// StopEventStream stops the active SSE subscription without blocking on UI callbacks.
func (a *App) StopEventStream() {
	a.stopEventStream()
}

// EventStreamConnected reports whether the SSE stream is currently connected
// (as opposed to disconnected or operating in polling fallback mode).
func (a *App) EventStreamConnected() bool {
	return a.eventStreamActive.Load()
}

func (a *App) startEventStream() {
	update := a.Update
	if update == nil || a.Config.ProjectControl == nil || strings.TrimSpace(a.Config.ProjectControl.URL) == "" {
		return
	}
	eventStreamMu.Lock()
	defer eventStreamMu.Unlock()
	if a.eventStream != nil && a.eventStream.cancel != nil {
		return
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	runner := &eventStreamRunner{
		cancel: cancel,
		done:   done,
	}
	setActiveIfCurrent := func(active bool) {
		eventStreamMu.Lock()
		isCurrent := a.eventStream == runner
		eventStreamMu.Unlock()
		if isCurrent {
			a.eventStreamActive.Store(active)
		}
	}
	client, err := api.NewEventStreamClient(api.EventStreamConfig{
		BaseURL:               a.Config.ProjectControl.URL,
		ManagementTokenFile:   a.Config.ProjectControl.ManagementTokenFile,
		HTTPClient:            a.Client.HTTP,
		InitialBackoff:        eventStreamInitialBackoff,
		FallbackRetryInterval: eventStreamFallbackRetryInterval,
		PollInterval:          eventStreamPollInterval,
		OnConnected: func(api.EventConnected) {
			setActiveIfCurrent(true)
		},
		OnModeChange: func(fallback bool, _ string) {
			setActiveIfCurrent(!fallback)
		},
		OnEvent: func(ev api.GatewayEvent) {
			if ctx.Err() != nil || a.foregroundSilent.Load() {
				return
			}
			update(func() {
				if ctx.Err() != nil {
					return
				}
				a.handleGatewayEvent(ev)
			})
		},
		OnResync: func(resync api.EventResync) {
			if ctx.Err() != nil || a.foregroundSilent.Load() {
				return
			}
			update(func() {
				if ctx.Err() != nil {
					return
				}
				a.handleGatewayResync(resync)
			})
		},
	})
	if err != nil {
		cancel()
		return
	}

	runner.client = client
	a.eventStream = runner
	go func() {
		defer close(done)
		defer setActiveIfCurrent(false)
		client.Run(ctx)
	}()
}

func (a *App) stopEventStream() {
	eventStreamMu.Lock()
	defer eventStreamMu.Unlock()
	if runner := a.eventStream; runner != nil && runner.cancel != nil {
		runner.cancel()
		runner.cancel = nil
	}
	a.eventStreamActive.Store(false)
}

func (a *App) eventMatchesCurrentProject(ev api.GatewayEvent) bool {
	p, ok := a.current()
	if !ok {
		return false
	}
	if ev.ProjectID == "" && ev.DatasetID == "" {
		return true
	}
	if ev.ProjectID != "" && p.ID == ev.ProjectID {
		return true
	}
	if ev.DatasetID != "" && api.SameDataset(p.Dataset, ev.DatasetID) {
		return true
	}
	return false
}

func (a *App) handleGatewayEvent(ev api.GatewayEvent) {
	if a.windowHidden || a.windowInactive || a.settingsController.InitialSetup() ||
		a.Config.GenerationSetupOnly || a.isExternalManagedStoreStopped() {
		return
	}
	now := time.Now()
	switch ev.Kind {
	case "memory_updated":
		a.overview.RefreshAt = time.Time{}
		if a.page == "总览" {
			a.refreshOverviewIfDue(now)
		}
		if a.page == "知识" && a.eventMatchesCurrentProject(ev) {
			s := a.state()
			switch a.kind {
			case "知识":
				if s != nil && s.Loaded && !s.Loading {
					a.requestKnowledgeFeed(s, knowledgeCheckForChanges)
				}
			case "遗忘盒子":
				if s != nil && !s.Loading {
					a.loadForgottenMemories(s, true)
				}
			}
		}
	case "forgotten_updated":
		a.overview.RefreshAt = time.Time{}
		if a.page == "知识" && a.eventMatchesCurrentProject(ev) {
			s := a.state()
			switch a.kind {
			case "遗忘盒子":
				if s != nil && !s.Loading {
					a.loadForgottenMemories(s, true)
				}
			case "知识":
				if s != nil && s.Loaded && !s.Loading {
					a.requestKnowledgeFeed(s, knowledgeCheckForChanges)
				}
			}
		}
	case "session_updated":
		a.overview.RefreshAt = time.Time{}
		if a.page == "总览" {
			a.refreshOverviewIfDue(now)
		}
		if a.page == "知识" && isRawRecordKind(a.kind) && a.eventMatchesCurrentProject(ev) {
			if s := a.state(); s != nil && !s.Loading {
				a.load(s)
			}
		}
	case "queue_updated":
		for _, ap := range a.access.Directory.Projects {
			if (ev.ProjectID != "" && ap.ID == ev.ProjectID) ||
				(ev.DatasetID != "" && api.SameDataset(ap.Dataset, ev.DatasetID)) ||
				(ev.ProjectID == "" && ev.DatasetID == "") {
				if q := a.settingsController.ExistingProjectQueue(ap); q != nil {
					q.Next = time.Time{}
				}
			}
		}
		a.refreshSidebarQueueIfDue(now)
	case "project_updated":
		a.RefreshProjectDirectory()
	case "generation_updated":
		a.RefreshIntegrations()
	}
}

func (a *App) handleGatewayResync(_ api.EventResync) {
	if a.windowHidden || a.windowInactive || a.settingsController.InitialSetup() ||
		a.Config.GenerationSetupOnly || a.isExternalManagedStoreStopped() {
		return
	}
	now := time.Now()
	a.overview.RefreshAt = time.Time{}
	a.RefreshProjectDirectory()
	a.RefreshVisibleStatus(now)
	if a.page == "知识" {
		s := a.state()
		switch a.kind {
		case "知识":
			if s != nil && s.Loaded && !s.Loading {
				a.requestKnowledgeFeed(s, knowledgeCheckForChanges)
			}
		case "遗忘盒子":
			if s != nil && !s.Loading {
				a.loadForgottenMemories(s, true)
			}
		}
	}
}
