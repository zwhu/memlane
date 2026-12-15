package app

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/zwhu/memlane/app/api"
)

var (
	eventStreamMu             sync.Mutex
	eventStreamInitialBackoff time.Duration
)

type eventStreamRunner struct {
	cancel context.CancelFunc
	done   chan struct{}
	client *api.EventStreamClient
}

// StartEventStream starts the authenticated gateway SSE subscription if a local
// control endpoint is configured. It is idempotent and stops cleanly via StopEventStream.
func (a *App) StartEventStream() {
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
	runner := &eventStreamRunner{cancel: cancel, done: done}
	setActiveIfCurrent := func(active bool) {
		eventStreamMu.Lock()
		isCurrent := a.eventStream == runner
		eventStreamMu.Unlock()
		if isCurrent {
			a.eventStreamActive.Store(active)
		}
	}
	dispatchIfLive := func(fn func()) {
		if ctx.Err() != nil {
			return
		}
		if a.foregroundSilent.Load() {
			// Window is in the background: remember that something changed so the
			// next activation refreshes instead of showing stale caches.
			a.silentEventStale.Store(true)
			return
		}
		update(func() {
			if ctx.Err() == nil {
				fn()
			}
		})
	}
	client, err := api.NewEventStreamClient(api.EventStreamConfig{
		BaseURL:             a.Config.ProjectControl.URL,
		ManagementTokenFile: a.Config.ProjectControl.ManagementTokenFile,
		HTTPClient:          a.Client.HTTP,
		InitialBackoff:      eventStreamInitialBackoff,
		OnConnected:         func(api.EventConnected) { setActiveIfCurrent(true) },
		OnDisconnected:      func() { setActiveIfCurrent(false) },
		OnEvent:             func(ev api.GatewayEvent) { dispatchIfLive(func() { a.handleGatewayEvent(ev) }) },
		OnResync:            func(resync api.EventResync) { dispatchIfLive(func() { a.handleGatewayResync(resync) }) },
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

// StopEventStream stops the active SSE subscription without blocking on UI callbacks.
func (a *App) StopEventStream() {
	eventStreamMu.Lock()
	defer eventStreamMu.Unlock()
	if runner := a.eventStream; runner != nil && runner.cancel != nil {
		runner.cancel()
		runner.cancel = nil
	}
	a.eventStreamActive.Store(false)
}

// EventStreamConnected reports whether the SSE stream is currently connected
// (as opposed to disconnected or operating in polling fallback mode).
func (a *App) EventStreamConnected() bool {
	return a.eventStreamActive.Load()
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

func (a *App) refreshCurrentKnowledgeOrForgottenPane() {
	if a.page != "知识" {
		return
	}
	s := a.state()
	if s == nil || s.Loading {
		return
	}
	switch a.kind {
	case "知识":
		if s.Loaded {
			a.requestKnowledgeFeed(s, knowledgeCheckForChanges)
		} else {
			a.loadKnowledgeFeed(s)
		}
	case "遗忘盒子":
		a.loadForgottenMemories(s, true)
	}
}

func (a *App) gatewayEventsSuppressed() bool {
	return a.windowHidden || a.windowInactive || a.settingsController.InitialSetup() ||
		a.Config.GenerationSetupOnly || a.isExternalManagedStoreStopped()
}

func (a *App) handleGatewayEvent(ev api.GatewayEvent) {
	if a.gatewayEventsSuppressed() {
		if a.windowHidden || a.windowInactive {
			a.silentEventStale.Store(true)
		}
		return
	}
	now := time.Now()
	switch ev.Kind {
	case "memory_updated":
		a.markOverviewRefreshDue()
		if a.page == "总览" {
			a.refreshOverviewIfDue(now)
		}
		if a.eventMatchesCurrentProject(ev) {
			a.refreshCurrentKnowledgeOrForgottenPane()
		}
	case "forgotten_updated":
		a.markOverviewRefreshDue()
		if a.page == "总览" {
			a.refreshOverviewIfDue(now)
		}
		if a.eventMatchesCurrentProject(ev) {
			a.refreshCurrentKnowledgeOrForgottenPane()
		}
	case "session_updated":
		a.markOverviewRefreshDue()
		if a.page == "总览" {
			a.refreshOverviewIfDue(now)
		}
		if a.page == "知识" && isRawRecordKind(a.kind) && a.eventMatchesCurrentProject(ev) {
			if s := a.state(); s != nil && !s.Loading {
				a.load(s)
			}
		}
		a.markDocReadsStale(ev.ProjectID, ev.DatasetID)
		a.refreshDocReadsIfVisible(ev.ProjectID, ev.DatasetID)
	case "queue_updated":
		// Extraction progress changes the queue before/while new memories land;
		// treat it as a hint that visible memory lists and overview may be stale.
		a.markOverviewRefreshDue()
		if a.page == "总览" {
			a.refreshOverviewIfDue(now)
		}
		if a.eventMatchesCurrentProject(ev) {
			a.refreshCurrentKnowledgeOrForgottenPane()
		}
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
	if a.gatewayEventsSuppressed() {
		if a.windowHidden || a.windowInactive {
			a.silentEventStale.Store(true)
		}
		return
	}
	now := time.Now()
	a.markOverviewRefreshDue()
	a.RefreshProjectDirectory()
	a.RefreshVisibleStatus(now)
	a.refreshCurrentKnowledgeOrForgottenPane()
	a.markDocReadsStale("", "")
	a.refreshDocReadsIfVisible("", "")
}

// refreshAfterSilentEvents runs once when a backgrounded window becomes active
// again and gateway events were dropped meanwhile, so memory lists and the
// overview never stay on the pre-background snapshot.
func (a *App) refreshAfterSilentEvents() {
	if a.gatewayEventsSuppressed() {
		return
	}
	if !a.silentEventStale.Swap(false) {
		return
	}
	a.markOverviewRefreshDue()
	if a.page == "总览" {
		a.refreshOverviewIfDue(time.Now())
	}
	a.refreshCurrentKnowledgeOrForgottenPane()
	a.markDocReadsStale("", "")
	a.refreshDocReadsIfVisible("", "")
}
