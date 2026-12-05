package app

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestAppEventStreamRefreshesActiveViewsAndStopsCleanly(t *testing.T) {
	origInit := eventStreamInitialBackoff
	origRetry := eventStreamFallbackRetryInterval
	eventStreamInitialBackoff = 10 * time.Millisecond
	eventStreamFallbackRetryInterval = 40 * time.Millisecond
	t.Cleanup(func() {
		eventStreamInitialBackoff = origInit
		eventStreamFallbackRetryInterval = origRetry
	})

	tokenFile := p1TestTokenFile(t)
	tokenBytes, err := readCachedToken(tokenFile, 32, true)
	if err != nil {
		t.Fatal(err)
	}

	var (
		forgottenCalls atomic.Int32
		directoryCalls atomic.Int32
		streamCh       = make(chan string, 8)
		streamReady    = make(chan struct{}, 1)
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/events":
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
		case "/v1/projects":
			directoryCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"revision":2,"projects":[{"id":"p","name":"Memlane","dataset_id":"ds","status":"verified"}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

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
	if !a.EventStreamConnected() {
		t.Fatal("EventStreamConnected() = false after connected frame")
	}

	// 1. forgotten_updated event refreshes the active forgotten box pane immediately.
	streamCh <- "id: app-ep-1:2\nevent: forgotten_updated\ndata: {\"seq\":2,\"daemon_epoch\":\"app-ep-1\",\"kind\":\"forgotten_updated\",\"project_id\":\"p\",\"dataset_id\":\"ds\"}\n\n"
	drainReading(t, updates, func() bool { return forgottenCalls.Load() >= 1 && len(a.state().Items) == 1 })

	// 2. project_updated event refreshes the project directory.
	streamCh <- "id: app-ep-1:3\nevent: project_updated\ndata: {\"seq\":3,\"daemon_epoch\":\"app-ep-1\",\"kind\":\"project_updated\",\"project_id\":\"p\",\"dataset_id\":\"ds\"}\n\n"
	drainReading(t, updates, func() bool { return directoryCalls.Load() >= 1 })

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
	if forgottenCalls.Load() != beforeHidden {
		t.Fatal("hidden window refreshed forgotten list from SSE")
	}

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
	if a.EventStreamConnected() {
		t.Fatal("EventStreamConnected() remained true after StopEventStream")
	}
}

func TestAppEventStreamRapidRestartPreservesNewActiveFlag(t *testing.T) {
	tokenFile := p1TestTokenFile(t)
	var connects atomic.Int32
	connectedCh := make(chan int32, 4)
	releaseFirst := make(chan struct{}, 1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/events" {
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
	if !a.EventStreamConnected() {
		t.Fatal("second event stream did not become active")
	}

	// Now let the first goroutine exit; it must NOT clobber the second runner's active state.
	releaseFirst <- struct{}{}
	select {
	case <-firstDone:
	case <-time.After(2 * time.Second):
		t.Fatal("first event stream goroutine did not exit")
	}
	if !a.EventStreamConnected() {
		t.Fatal("exiting old SSE goroutine clobbered new runner's EventStreamConnected flag")
	}
}
