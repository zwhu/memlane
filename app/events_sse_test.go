package app

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/api"
	"github.com/zwhu/memlane/app/settings"
)

func TestAppEventStreamRefreshesActiveViewsAndStopsCleanly(t *testing.T) {
	origInit := eventStreamInitialBackoff
	eventStreamInitialBackoff = 10 * time.Millisecond
	t.Cleanup(func() { eventStreamInitialBackoff = origInit })

	tokenFile := p1TestTokenFile(t)
	tokenBytes, err := readCachedToken(tokenFile, 32, true)
	requireNoErr(t, err)

	var (
		forgottenCalls atomic.Int32
		directoryCalls atomic.Int32
		streamCh       = make(chan string, 8)
		streamReady    = make(chan struct{}, 1)
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/events":
			if r.Header.Get("Authorization") != "Bearer "+tokenBytes {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Cache-Control", "no-cache")
			w.WriteHeader(http.StatusOK)
			flusher := w.(http.Flusher)
			fmt.Fprint(w, "event: connected\ndata: {\"daemon_epoch\":\"app-ep-1\",\"head_seq\":1}\n\n")
			flusher.Flush()
			select {
			case streamReady <- struct{}{}:
			default:
			}
			for {
				select {
				case <-r.Context().Done():
					return
				case frame := <-streamCh:
					fmt.Fprint(w, frame)
					flusher.Flush()
				}
			}
		case "/api/projects/p/forgotten":
			forgottenCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"items":[{"sort_key":10,"id":"mem-1","title":"旧结论 A","superseded_by_id":"mem-2"}],"next_cursor":""}`)
		case "/api/projects":
			directoryCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"revision":2,"projects":[{"id":"p","name":"Memlane","dataset_id":"ds","status":"verified"}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	a := New(Config{
		Projects: []Project{{ID: "p", Name: "Memlane", Dataset: "ds"}},
		ProjectControl: &ProjectControlConfig{
			URL:                 srv.URL,
			ManagementTokenFile: tokenFile,
		},
	}, nil)
	a.page, a.kind, a.project = "知识", "遗忘盒子", 0
	updates := make(chan func(), 64)
	a.Update = func(fn func()) { updates <- fn }
	t.Cleanup(a.StopEventStream)

	a.StartEventStream()
	select {
	case <-streamReady:
	case <-time.After(3 * time.Second):
		t.Fatal("app event stream did not connect")
	}
	deadline := time.Now().Add(2 * time.Second)
	for !a.EventStreamConnected() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	require(t, a.EventStreamConnected(), "EventStreamConnected() = false after connected frame")

	// 1. forgotten_updated event refreshes the active forgotten box pane immediately.
	streamCh <- "id: app-ep-1:2\nevent: forgotten_updated\ndata: {\"seq\":2,\"daemon_epoch\":\"app-ep-1\",\"kind\":\"forgotten_updated\",\"project_id\":\"p\",\"dataset_id\":\"ds\"}\n\n"
	drainReading(t, updates, func() bool { return forgottenCalls.Load() >= 1 && len(a.state().Items) == 1 && !a.state().Reading })

	// 2. project_updated event refreshes the project directory.
	streamCh <- "id: app-ep-1:3\nevent: project_updated\ndata: {\"seq\":3,\"daemon_epoch\":\"app-ep-1\",\"kind\":\"project_updated\",\"project_id\":\"p\",\"dataset_id\":\"ds\"}\n\n"
	drainReading(t, updates, func() bool { return directoryCalls.Load() >= 1 && a.access.Loaded && !a.access.Loading })

	// 3. Hidden window silences SSE UI wakeups completely.
	a.SetWindowHidden(true)
	beforeHidden := forgottenCalls.Load()
	streamCh <- "id: app-ep-1:4\nevent: forgotten_updated\ndata: {\"seq\":4,\"daemon_epoch\":\"app-ep-1\",\"kind\":\"forgotten_updated\",\"project_id\":\"p\",\"dataset_id\":\"ds\"}\n\n"
	select {
	case fn := <-updates:
		fn()
		t.Fatal("hidden window dispatched SSE update to UI thread")
	case <-time.After(60 * time.Millisecond):
	}
	require(t, forgottenCalls.Load() == beforeHidden, "hidden window refreshed forgotten list from SSE")

	// 4. Clean stop exits goroutine without leaking.
	eventStreamMu.Lock()
	done := a.eventStream.done
	eventStreamMu.Unlock()
	a.StopEventStream()
	a.StopEventStream()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("event stream goroutine did not exit after StopEventStream")
	}
	require(t, !(a.EventStreamConnected()), "EventStreamConnected() remained true after StopEventStream")
}

func TestAppEventStreamRapidRestartPreservesNewActiveFlag(t *testing.T) {
	tokenFile := p1TestTokenFile(t)
	var connects atomic.Int32
	connectedCh := make(chan int32, 4)
	releaseFirst := make(chan struct{}, 1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/events" {
			http.NotFound(w, r)
			return
		}
		n := connects.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher := w.(http.Flusher)
		fmt.Fprintf(w, "event: connected\ndata: {\"daemon_epoch\":\"ep-restart\",\"head_seq\":%d}\n\n", n)
		flusher.Flush()
		connectedCh <- n
		if n == 1 {
			select {
			case <-releaseFirst:
			case <-r.Context().Done():
			}
			return
		}
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)

	a := New(Config{
		ProjectControl: &ProjectControlConfig{
			URL:                 srv.URL,
			ManagementTokenFile: tokenFile,
		},
	}, nil)
	a.Update = func(fn func()) {
		if fn != nil {
			fn()
		}
	}
	t.Cleanup(a.StopEventStream)

	a.StartEventStream()
	select {
	case <-connectedCh:
	case <-time.After(3 * time.Second):
		t.Fatal("first event stream did not connect")
	}
	eventStreamMu.Lock()
	firstDone := a.eventStream.done
	eventStreamMu.Unlock()

	// Stop old runner and immediately start a new runner before the old goroutine finishes exiting.
	a.StopEventStream()
	a.StartEventStream()
	select {
	case <-connectedCh:
	case <-time.After(3 * time.Second):
		t.Fatal("second event stream did not connect")
	}
	deadline := time.Now().Add(2 * time.Second)
	for !a.EventStreamConnected() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	require(t, a.EventStreamConnected(), "second event stream did not become active")

	// Now let the first goroutine exit; it must NOT clobber the second runner's active state.
	releaseFirst <- struct{}{}
	select {
	case <-firstDone:
	case <-time.After(2 * time.Second):
		t.Fatal("first event stream goroutine did not exit")
	}
	require(t, a.EventStreamConnected(), "exiting old SSE goroutine clobbered new runner's EventStreamConnected flag")
}

func overviewExtractionSnapshot(now time.Time, count int, title, status, outcome string) overviewBootstrapResponse {
	today := now.Format("2006-01-02")
	at := now.UTC().Format(time.RFC3339)
	resp := overviewBootstrapResponse{
		Generation:          int64(count + 1),
		FirstUseDays:        1,
		TotalKnowledgeCount: count,
		Projects:            []api.ProjectSummary{{ProjectID: "p", DatasetID: "ds", SessionCount: 3}},
		PipelineRuns: []activityRow{{
			ID: "run-extract", Run: "run-extract", Dataset: "ds",
			Kind: "extraction", Pipeline: "cognify", Operation: "cognify",
			Status: status, Outcome: outcome, Origin: "antigravity",
			Created: at, Started: at, Ended: at,
		}},
	}
	if count > 0 {
		resp.DayBuckets = []api.DayBucket{{Day: today, Count: count}}
		resp.RecentItems = []api.CatalogItem{{
			DocID: "mem-" + fmt.Sprint(count), DatasetID: "ds", Kind: "knowledge", MemoryKind: "memory",
			Title: title, DocLabel: title, EffectiveDate: today,
		}}
	}
	return resp
}

func TestOverviewLiveSSERefreshesCountsRecentHeatmapAndActivity(t *testing.T) {
	origInit := eventStreamInitialBackoff
	eventStreamInitialBackoff = 10 * time.Millisecond
	t.Cleanup(func() { eventStreamInitialBackoff = origInit })

	tokenFile := p1TestTokenFile(t)
	tokenBytes, err := readCachedToken(tokenFile, 32, true)
	requireNoErr(t, err)

	now := time.Now()
	today := now.Format("2006-01-02")
	var (
		stage          atomic.Int32
		bootstrapCalls atomic.Int32
		streamCh       = make(chan string, 8)
		streamReady    = make(chan struct{}, 1)
		holdSecond    = make(chan struct{})
		releaseOnce   sync.Once
		releaseSecond = func() { releaseOnce.Do(func() { close(holdSecond) }) }
		secondEntered = make(chan struct{}, 1)
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/events":
			if r.Header.Get("Authorization") != "Bearer "+tokenBytes {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Cache-Control", "no-cache")
			w.WriteHeader(http.StatusOK)
			flusher := w.(http.Flusher)
			fmt.Fprint(w, "event: connected\ndata: {\"daemon_epoch\":\"ov-ep-1\",\"head_seq\":1}\n\n")
			flusher.Flush()
			select {
			case streamReady <- struct{}{}:
			default:
			}
			for {
				select {
				case <-r.Context().Done():
					return
				case frame := <-streamCh:
					fmt.Fprint(w, frame)
					flusher.Flush()
				}
			}
		case "/api/overview/bootstrap":
			call := bootstrapCalls.Add(1)
			if call == 2 {
				select {
				case secondEntered <- struct{}{}:
				default:
				}
				select {
				case <-holdSecond:
				case <-r.Context().Done():
					return
				}
			}
			w.Header().Set("Content-Type", "application/json")
			switch stage.Load() {
			case 0:
				_ = json.NewEncoder(w).Encode(overviewExtractionSnapshot(now, 0, "", "running", "running"))
			case 1:
				_ = json.NewEncoder(w).Encode(overviewExtractionSnapshot(now, 17, "纯 Go 单二进制架构约束", "succeeded", "succeeded"))
			default:
				_ = json.NewEncoder(w).Encode(overviewExtractionSnapshot(now, 37, "增量提炼完成并实时刷新", "succeeded", "succeeded"))
			}
		case "/api/projects":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"revision":1,"projects":[{"id":"p","name":"Memlane","dataset_id":"ds","status":"verified"}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(releaseSecond)

	a := New(Config{
		Projects:       []Project{{ID: "p", Name: "Memlane", Dataset: "ds"}},
		ProjectControl: &ProjectControlConfig{URL: srv.URL, ManagementTokenFile: tokenFile},
	}, nil)
	a.Client.PolicyRevision = "1"
	a.access.Loaded = true
	a.access.Directory.Revision = 1
	a.syncReadingIdentity()
	updates := make(chan func(), 64)
	a.Update = func(fn func()) { updates <- fn }
	t.Cleanup(a.StopEventStream)

	// 1. Initial load on 总览 shows 0 memories, empty recent list, unlit heatmap, and running extraction.
	a.loadOverview()
	drainReading(t, updates, func() bool { return bootstrapCalls.Load() == 1 && a.overviewState.Loaded && !a.overviewState.Loading })
	ttBefore := ui.NewTester(a.View, 1200, 820)
	ttBefore.SetPreferences(ui.Preferences{ReduceMotion: true})
	ttBefore.Frame()
	requiref(t, a.overviewState.V2TotalKnowledge == 0 && len(a.overviewState.Snapshot.Knowledge) == 0, "unexpected initial overview state: %+v", a.overviewState)
	requiref(t, len(a.overviewState.Events) == 1 && a.overviewState.Events[0].State == "处理中", "expected running extraction activity, got %+v", a.overviewState.Events)
	assertHasText(t, ttBefore, "暂无记忆", "Memlane · 处理中")
	pageRunBefore, knowledgeRunBefore := a.overviewState.PageRun, a.overviewState.KnowledgeRun

	// 2. Connect real SSE stream and deliver memory_updated while on 总览.
	a.StartEventStream()
	select {
	case <-streamReady:
	case <-time.After(3 * time.Second):
		t.Fatal("overview SSE stream did not connect")
	}
	stage.Store(1)
	streamCh <- "id: ov-ep-1:2\nevent: memory_updated\ndata: {\"seq\":2,\"daemon_epoch\":\"ov-ep-1\",\"kind\":\"memory_updated\",\"project_id\":\"p\",\"dataset_id\":\"ds\"}\n\n"

	// Drain UI updates until the SSE-triggered refresh enters /api/overview/bootstrap,
	// proving it fired immediately instead of deferring 30s.
	for waited := time.After(2 * time.Second); ; {
		select {
		case <-secondEntered:
			goto secondInFlight
		case fn := <-updates:
			fn()
		case <-waited:
			t.Fatal("memory_updated SSE did not trigger immediate overview refresh")
		}
	}
secondInFlight:
	// While that bootstrap is in flight, a second extraction batch commits (17 -> 37) and sends another memory_updated.
	stage.Store(2)
	streamCh <- "id: ov-ep-1:3\nevent: memory_updated\ndata: {\"seq\":3,\"daemon_epoch\":\"ov-ep-1\",\"kind\":\"memory_updated\",\"project_id\":\"p\",\"dataset_id\":\"ds\"}\n\n"
	// Drain until the in-flight SSE event marks RefreshDue=true, then release the blocked first SSE refresh.
	drainReading(t, updates, func() bool { return a.overview.RefreshDue })
	releaseSecond()

	// The settled overview must coalesce the mid-flight SSE into a follow-up refresh and land on 37 memories.
	drainReading(t, updates, func() bool {
		return bootstrapCalls.Load() >= 3 && !a.overviewState.Loading && !a.overviewState.ActivityLoading && a.overviewState.V2TotalKnowledge == 37
	})
	ttAfter := ui.NewTester(a.View, 1200, 820)
	ttAfter.SetPreferences(ui.Preferences{ReduceMotion: true})
	ttAfter.Frame()
	requiref(t, a.overviewState.V2TotalKnowledge == 37, "expected 37 memories after SSE refresh, got %d", a.overviewState.V2TotalKnowledge)
	requiref(t, a.overviewState.V2DayBuckets[today] == 37, "expected today bucket 37, got %d", a.overviewState.V2DayBuckets[today])
	requiref(t, len(a.overviewState.Snapshot.Knowledge) == 1 && a.overviewState.Snapshot.Knowledge[0].Title == "增量提炼完成并实时刷新", "unexpected recent items: %+v", a.overviewState.Snapshot.Knowledge)
	requiref(t, len(a.overviewState.Events) == 1 && a.overviewState.Events[0].State == "已完成", "expected completed extraction activity, got %+v", a.overviewState.Events)
	var todayCellLevel int
	for _, cell := range a.overviewState.HeatmapCache {
		if cell.Date == today {
			todayCellLevel = cell.Level
			break
		}
	}
	requiref(t, todayCellLevel == 2, "expected lit heatmap cell level 2 for today (count=37), got %d", todayCellLevel)
	assertHasText(t, ttAfter, "37", "增量提炼完成并实时刷新", "Memlane · 已完成")
	require(t, !ttAfter.HasText("暂无记忆") && !ttAfter.HasText("正在读取记忆"), "background SSE refresh left empty/spinner state")
	requiref(t, a.overviewState.PageRun == pageRunBefore && a.overviewState.KnowledgeRun == knowledgeRunBefore,
		"background SSE refresh replayed entrance animation: pageRun %d->%d knowledgeRun %d->%d",
		pageRunBefore, a.overviewState.PageRun, knowledgeRunBefore, a.overviewState.KnowledgeRun)

	// 3. RefreshVisibleStatus detecting TodayKnowledgeCount mismatch also refreshes immediately instead of deferring 30s.
	countNow := 42
	a.monitor.ControlReachable = true
	a.monitor.Snapshot = &ServiceMonitorSnapshot{Summary: &settings.MonitorBusinessSummary{TodayDay: today, TodayKnowledgeCount: &countNow}}
	a.monitor.LastCheckedAt = time.Now().Add(time.Second)
	a.overview.RefreshAt = time.Now().Add(time.Hour)
	callsBeforeMonitor := bootstrapCalls.Load()
	a.RefreshVisibleStatus(time.Now())
	drainReading(t, updates, func() bool { return bootstrapCalls.Load() == callsBeforeMonitor+1 && !a.overviewState.Loading })
}

func TestSilentSSEBackgroundedReactivationRefreshesOverview(t *testing.T) {
	origInit := eventStreamInitialBackoff
	eventStreamInitialBackoff = 10 * time.Millisecond
	t.Cleanup(func() { eventStreamInitialBackoff = origInit })

	tokenFile := p1TestTokenFile(t)
	tokenBytes, err := readCachedToken(tokenFile, 32, true)
	requireNoErr(t, err)

	now := time.Now()
	today := now.Format("2006-01-02")
	var (
		stage          atomic.Int32
		bootstrapCalls atomic.Int32
		streamCh       = make(chan string, 8)
		streamReady    = make(chan struct{}, 1)
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/events":
			if r.Header.Get("Authorization") != "Bearer "+tokenBytes {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Cache-Control", "no-cache")
			w.WriteHeader(http.StatusOK)
			flusher := w.(http.Flusher)
			fmt.Fprint(w, "event: connected\ndata: {\"daemon_epoch\":\"ov-bg-1\",\"head_seq\":1}\n\n")
			flusher.Flush()
			select {
			case streamReady <- struct{}{}:
			default:
			}
			for {
				select {
				case <-r.Context().Done():
					return
				case frame := <-streamCh:
					fmt.Fprint(w, frame)
					flusher.Flush()
				}
			}
		case "/api/overview/bootstrap":
			bootstrapCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			if stage.Load() == 0 {
				_ = json.NewEncoder(w).Encode(overviewExtractionSnapshot(now, 0, "", "running", "running"))
			} else {
				_ = json.NewEncoder(w).Encode(overviewExtractionSnapshot(now, 17, "后台提炼完成后切回前台刷新", "succeeded", "succeeded"))
			}
		case "/api/projects":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"revision":1,"projects":[{"id":"p","name":"Memlane","dataset_id":"ds","status":"verified"}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	a := New(Config{
		Projects:       []Project{{ID: "p", Name: "Memlane", Dataset: "ds"}},
		ProjectControl: &ProjectControlConfig{URL: srv.URL, ManagementTokenFile: tokenFile},
	}, nil)
	a.Client.PolicyRevision = "1"
	a.access.Loaded = true
	a.access.Directory.Revision = 1
	a.syncReadingIdentity()
	updates := make(chan func(), 64)
	a.Update = func(fn func()) { updates <- fn }
	t.Cleanup(a.StopEventStream)

	// Initial load on 总览 just completed (<3s ago, inside refreshReactivatedWindow's normal 3s window).
	a.loadOverview()
	drainReading(t, updates, func() bool { return bootstrapCalls.Load() == 1 && a.overviewState.Loaded && !a.overviewState.Loading })
	pageRunBefore := a.overviewState.PageRun

	a.StartEventStream()
	select {
	case <-streamReady:
	case <-time.After(3 * time.Second):
		t.Fatal("overview SSE stream did not connect")
	}

	// Background window receives extraction SSE -> marked silentEventStale without waking UI.
	a.SetWindowActive(false)
	stage.Store(1)
	streamCh <- "id: ov-bg-1:2\nevent: queue_updated\ndata: {\"seq\":2,\"daemon_epoch\":\"ov-bg-1\",\"kind\":\"queue_updated\",\"project_id\":\"p\",\"dataset_id\":\"ds\"}\n\n"
	streamCh <- "id: ov-bg-1:3\nevent: memory_updated\ndata: {\"seq\":3,\"daemon_epoch\":\"ov-bg-1\",\"kind\":\"memory_updated\",\"project_id\":\"p\",\"dataset_id\":\"ds\"}\n\n"
	deadline := time.Now().Add(2 * time.Second)
	for !a.silentEventStale.Load() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	require(t, a.silentEventStale.Load(), "background SSE did not set silentEventStale")
	requiref(t, bootstrapCalls.Load() == 1, "background SSE unexpectedly refreshed overview while inactive")

	// Reactivate window (bring_to_front): must immediately refresh 总览 cleanly in a single bootstrap call.
	a.SetWindowActive(true)
	drainReading(t, updates, func() bool {
		return bootstrapCalls.Load() == 2 && !a.overviewState.Loading && !a.overviewState.ActivityLoading && a.overviewState.V2TotalKnowledge == 17
	})
	require(t, !a.silentEventStale.Load(), "silentEventStale was not cleared after overview reactivation refresh")
	requiref(t, bootstrapCalls.Load() == 2, "expected single reactivation bootstrap, got %d", bootstrapCalls.Load())
	requiref(t, a.overviewState.V2DayBuckets[today] == 17, "expected today bucket 17, got %d", a.overviewState.V2DayBuckets[today])
	requiref(t, len(a.overviewState.Snapshot.Knowledge) == 1 && a.overviewState.Snapshot.Knowledge[0].Title == "后台提炼完成后切回前台刷新", "unexpected recent items: %+v", a.overviewState.Snapshot.Knowledge)
	requiref(t, len(a.overviewState.Events) == 1 && a.overviewState.Events[0].State == "已完成", "unexpected activity state: %+v", a.overviewState.Events)
	requiref(t, a.overviewState.PageRun == pageRunBefore, "reactivation overview refresh unexpectedly replayed page entrance")
}

func TestOverviewMonitorErrorUnreachableNoStormAndNavHopPreservesDue(t *testing.T) {
	tokenFile := p1TestTokenFile(t)
	tokenBytes, err := readCachedToken(tokenFile, 32, true)
	requireNoErr(t, err)

	now := time.Now()
	today := now.Format("2006-01-02")
	var (
		failBootstrap  atomic.Bool
		bootstrapCalls atomic.Int32
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/overview/bootstrap":
			if r.Header.Get("Authorization") != "Bearer "+tokenBytes {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			bootstrapCalls.Add(1)
			if failBootstrap.Load() {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"error":"temporary bootstrap failure"}`))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"generation":            1,
				"first_use_days":        1,
				"total_knowledge_count": 10,
				"projects":              []map[string]any{{"project_id": "p", "name": "Memlane", "dataset_id": "ds", "knowledge_count": 10, "catalog_version": "1"}},
				"day_buckets":           []map[string]any{{"day": today, "count": 10}},
				"recent_items":          []any{},
				"activity_events":       []any{},
				"activity_has_more":     false,
			})
		case "/api/projects":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"projects":[{"id":"p","name":"Memlane","dataset_id":"ds"}],"revision":1}`))
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer srv.Close()

	a := New(Config{
		Projects:       []Project{{ID: "p", Name: "Memlane", Dataset: "ds"}},
		ProjectControl: &ProjectControlConfig{URL: srv.URL, ManagementTokenFile: tokenFile},
	}, nil)
	a.access.Loaded = true
	a.access.Directory.Revision = 1
	a.syncReadingIdentity()
	updates := make(chan func(), 64)
	a.Update = func(fn func()) { updates <- fn }

	a.loadOverview()
	drainReading(t, updates, func() bool { return bootstrapCalls.Load() == 1 && a.overviewState.Loaded && !a.overviewState.Loading })

	// 1. Unreachable monitor with stale mismatched snapshot must NOT trigger overview reload.
	countDrift := 12
	a.monitor.ControlReachable = false
	a.monitor.Snapshot = &ServiceMonitorSnapshot{Summary: &settings.MonitorBusinessSummary{TodayDay: today, TodayKnowledgeCount: &countDrift}}
	a.monitor.LastCheckedAt = time.Now().Add(time.Second)
	a.overview.RefreshAt = time.Now().Add(time.Hour)
	a.RefreshVisibleStatus(time.Now())
	requiref(t, !a.overview.RefreshDue && bootstrapCalls.Load() == 1, "unreachable monitor triggered reload: due=%v calls=%d", a.overview.RefreshDue, bootstrapCalls.Load())

	// 2. Transient bootstrap failure must NOT loop every 5s RefreshVisibleStatus tick.
	failBootstrap.Store(true)
	a.monitor.ControlReachable = true
	a.monitor.LastCheckedAt = time.Now().Add(2 * time.Second)
	a.RefreshVisibleStatus(time.Now())
	drainReading(t, updates, func() bool { return bootstrapCalls.Load() == 2 && !a.overviewState.Loading })
	requiref(t, a.overviewState.Error != "", "expected bootstrap error state")

	for i := 1; i <= 3; i++ {
		a.monitor.LastCheckedAt = time.Now().Add(time.Duration(2+i*5) * time.Second)
		a.overview.RefreshAt = time.Now().Add(time.Hour)
		a.RefreshVisibleStatus(time.Now())
		requiref(t, !a.overview.RefreshDue, "tick %d: failed bootstrap re-marked RefreshDue", i)
	}
	requiref(t, bootstrapCalls.Load() == 2, "failed bootstrap triggered 5s reload storm: calls=%d", bootstrapCalls.Load())

	// 3. Fast tab hop away from 总览 within the 850ms transition delay preserves RefreshDue.
	failBootstrap.Store(false)
	a.overviewState.Error, a.overviewState.ActivityError = "", ""
	a.navigateKind("设置", 0, "")
	a.markOverviewRefreshDue()
	a.navigateKind("总览", 0, "")
	a.navigateKind("设置", 0, "")
	drainReading(t, updates, func() bool { return a.overview.RefreshDue })
	requiref(t, bootstrapCalls.Load() == 2, "aborted transition timer should restore RefreshDue instead of firing loadOverview: calls=%d", bootstrapCalls.Load())
}

func TestSessionUpdatedSSEPreservesToolsAndSubagentsTab(t *testing.T) {
	tokenFile := p1TestTokenFile(t)
	var historyCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/raw-records":
			_, _ = w.Write([]byte(`{"items":[{"kind":"session","session_id":"s-1","dataset_id":"ds-1","agent_id":"antigravity","user_id":"u-1","title":"继续","last_activity_at":"2026-12-06T09:03:42Z","msg_count":4,"tool_calls":153,"child_count":1,"children_preview":[{"kind":"session","session_id":"sub-1","dataset_id":"ds-1","agent_id":"antigravity","user_id":"u-1","title":"子会话","is_subagent":true}]}],"has_more":false}`))
		case "/api/raw-records/session-history":
			historyCalls.Add(1)
			_, _ = w.Write([]byte(`{"session_id":"s-1","dataset_id":"ds-1","agent_id":"antigravity","user_id":"u-1","title":"继续","history_paging":true,"page_limit":20,"msg_count":1,"tool_calls":1,"history_available":true,"qas":[{"qa_id":"qa-1","question":"继续","answer":"已处理"}],"traces":[{"id":"tr-1","origin_function":"read_file","method_parameters":{"Path":"a.go"},"method_return_value":null}]}`))
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer srv.Close()

	a := New(Config{
		Projects:       []Project{{ID: "p-1", Name: "memlane", Dataset: "ds-1"}},
		ProjectControl: &ProjectControlConfig{URL: srv.URL, ManagementTokenFile: tokenFile},
	}, nil)
	a.access.Loaded = true
	a.access.Directory.Revision = 1
	a.syncReadingIdentity()
	updates := make(chan func(), 64)
	a.Update = func(fn func()) { updates <- fn }

	a.navigateKind("知识", 0, "原始记录")
	s := a.state()
	drainReading(t, updates, func() bool { return s.Loaded && !s.Loading && s.Selected != nil && !s.Reading && s.SourcePage != nil })

	// User switches to 工具轨迹 tab.
	s.SessionTools = true
	s.SessionSubagents = false
	beforeCalls := historyCalls.Load()

	// Background session_updated SSE refreshes the raw-records list and re-reads the selected session.
	a.handleGatewayEvent(api.GatewayEvent{Kind: "session_updated", ProjectID: "p-1", DatasetID: "ds-1"})
	requiref(t, s.SessionTools, "session_updated must not clear SessionTools while reload starts")
	drainReading(t, updates, func() bool { return !s.Loading && !s.Reading && historyCalls.Load() > beforeCalls })
	requiref(t, s.SessionTools, "session_updated background reload must preserve SessionTools=true")
	requiref(t, !s.SessionSubagents, "session_updated must keep SessionSubagents=false")
	requiref(t, s.SourcePage != nil && len(s.SourcePage.Traces) == 1, "expected refreshed traces intact")

	// User switches to 子会话 tab; another session_updated preserves it when subagents exist.
	s.SessionTools = false
	s.SessionSubagents = true
	beforeCalls = historyCalls.Load()
	a.handleGatewayEvent(api.GatewayEvent{Kind: "session_updated", ProjectID: "p-1", DatasetID: "ds-1"})
	drainReading(t, updates, func() bool { return !s.Loading && !s.Reading && historyCalls.Load() > beforeCalls })
	requiref(t, s.SessionSubagents && !s.SessionTools, "session_updated must preserve SessionSubagents=true")
}

func TestEventStreamSessionUpdatedRefreshesDocReadsSilentlyAndRefreshParam(t *testing.T) {
	var (
		docCalls     atomic.Int32
		refreshCalls atomic.Int32
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/capabilities":
			writeJSON(w, ControlCapabilities{ReadingContract: readingContract})
		case "/api/projects/p-1/doc-reads":
			n := docCalls.Add(1)
			if r.URL.Query().Get("refresh") == "1" {
				refreshCalls.Add(1)
			}
			daily := make([]int, 91)
			daily[90] = int(n)
			writeJSON(w, api.ProjectDocReadsResponse{
				ProjectID:         "p-1",
				DatasetID:         "ds-1",
				TodayDate:         "2026-12-15",
				ActiveSessions30d: int(n) * 10,
				Items: []api.ProjectDocReadItem{
					{Path: "AGENTS.md", ExistsOnDisk: true, DailySessions: daily, Sessions30d: int(n)},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	a := New(Config{
		ServiceURL:     srv.URL,
		ProjectControl: readingControlConfig(t, srv.URL),
		Projects:       []Project{{ID: "p-1", Name: "Proj", Path: "/tmp/p1", Dataset: "ds-1"}},
	}, nil)
	updates := make(chan func(), 64)
	a.Update = func(fn func()) { updates <- fn }
	t.Cleanup(func() { a.cancelAndResetPanes() })

	a.navigateKind("知识", 0, "文档读取")
	st := a.docReadsStateFor(a.Config.Projects[0])
	drainReading(t, updates, func() bool { return st.Loaded && !st.Loading })
	st.TreeOpen = map[string]string{"": "all", "docs": "full"}
	st.TreeUserTouched = true
	st.L1Scroll.Y = 88
	st.WavePending = false

	// 1. SSE session_updated triggers silent refresh without refresh=1, preserving TreeOpen, L1Scroll.Y, and !WavePending.
	before := docCalls.Load()
	a.handleGatewayEvent(api.GatewayEvent{Kind: "session_updated", ProjectID: "p-1", DatasetID: "ds-1"})
	drainReading(t, updates, func() bool { return !st.Loading && docCalls.Load() > before })
	if refreshCalls.Load() != 0 {
		t.Fatalf("silent SSE refresh must not send refresh=1, got %d", refreshCalls.Load())
	}
	if st.TreeOpen["docs"] != "full" || st.L1Scroll.Y != 88 || st.WavePending {
		t.Fatalf("silent SSE refresh clobbered UI state: treeOpen=%v scrollY=%v wavePending=%v", st.TreeOpen, st.L1Scroll.Y, st.WavePending)
	}
	if st.Resp.ActiveSessions30d != 20 {
		t.Fatalf("expected updated ActiveSessions30d=20 after silent SSE refresh, got %d", st.Resp.ActiveSessions30d)
	}

	// 2. Background silent event -> refreshAfterSilentEvents refreshes visible 文档读取 tab.
	a.silentEventStale.Store(true)
	before = docCalls.Load()
	a.refreshAfterSilentEvents()
	drainReading(t, updates, func() bool { return !st.Loading && docCalls.Load() > before })
	if st.Resp.ActiveSessions30d != 30 {
		t.Fatalf("expected updated ActiveSessions30d=30 after foreground resume, got %d", st.Resp.ActiveSessions30d)
	}

	// 3. Manual force refresh sends ?refresh=1 and arms WavePending.
	before = docCalls.Load()
	a.loadProjectDocReads(a.Config.Projects[0], true)
	drainReading(t, updates, func() bool { return !st.Loading && docCalls.Load() > before })
	if refreshCalls.Load() != 1 || !st.WavePending {
		t.Fatalf("manual refresh expected refreshCalls=1 and WavePending=true, got calls=%d wavePending=%v", refreshCalls.Load(), st.WavePending)
	}
}
