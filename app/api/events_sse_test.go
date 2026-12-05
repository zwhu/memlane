package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestEventStreamClientAuthRealtimeAndLastEventIDReplay(t *testing.T) {
	const token = "sse-client-test-token-secret-1234"
	var (
		mu             sync.Mutex
		connectCount   int
		lastEventIDs   []string
		authHeaders    []string
	)
	secondConnected := make(chan struct{}, 1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/events" {
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		connectCount++
		attempt := connectCount
		authHeaders = append(authHeaders, r.Header.Get("Authorization"))
		lastEventIDs = append(lastEventIDs, r.Header.Get("Last-Event-ID"))
		mu.Unlock()

		if r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)
		flusher := w.(http.Flusher)

		if attempt == 1 {
			fmt.Fprint(w, ": keepalive\n\n")
			fmt.Fprint(w, "event: connected\ndata: {\"daemon_epoch\":\"ep-1\",\"head_seq\":1}\n\n")
			fmt.Fprint(w, "id: ep-1:2\nevent: memory_updated\ndata: {\"seq\":2,\"daemon_epoch\":\"ep-1\",\"kind\":\"memory_updated\",\"project_id\":\"proj-1\",\"dataset_id\":\"ds-1\"}\n\n")
			flusher.Flush()
			// Simulate abrupt server disconnect after first event.
			return
		}

		fmt.Fprint(w, "event: connected\ndata: {\"daemon_epoch\":\"ep-1\",\"head_seq\":3}\n\n")
		fmt.Fprint(w, "id: ep-1:3\nevent: forgotten_updated\ndata: {\"seq\":3,\"daemon_epoch\":\"ep-1\",\"kind\":\"forgotten_updated\",\"project_id\":\"proj-1\",\"dataset_id\":\"ds-1\"}\n\n")
		flusher.Flush()
		select {
		case secondConnected <- struct{}{}:
		default:
		}
		<-r.Context().Done()
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var (
		eventsMu sync.Mutex
		events   []GatewayEvent
		conns    []EventConnected
	)
	gotTwo := make(chan struct{}, 1)

	client, err := NewEventStreamClient(EventStreamConfig{
		BaseURL:         srv.URL,
		ManagementToken: token,
		InitialBackoff:  10 * time.Millisecond,
		MaxBackoff:      40 * time.Millisecond,
		OnConnected: func(c EventConnected) {
			eventsMu.Lock()
			conns = append(conns, c)
			eventsMu.Unlock()
		},
		OnEvent: func(ev GatewayEvent) {
			eventsMu.Lock()
			events = append(events, ev)
			n := len(events)
			eventsMu.Unlock()
			if n >= 2 {
				select {
				case gotTwo <- struct{}{}:
				default:
				}
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		client.Run(ctx)
	}()

	select {
	case <-gotTwo:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for replayed SSE event")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("EventStreamClient.Run did not exit on ctx.Done")
	}

	mu.Lock()
	defer mu.Unlock()
	if connectCount < 2 {
		t.Fatalf("connectCount = %d, want >= 2", connectCount)
	}
	if authHeaders[0] != "Bearer "+token || authHeaders[1] != "Bearer "+token {
		t.Fatalf("authHeaders = %v", authHeaders)
	}
	if lastEventIDs[0] != "" || lastEventIDs[1] != "ep-1:2" {
		t.Fatalf("lastEventIDs = %v, want ['', 'ep-1:2']", lastEventIDs)
	}
	eventsMu.Lock()
	defer eventsMu.Unlock()
	if len(events) != 2 || events[0].Kind != "memory_updated" || events[0].Seq != 2 ||
		events[1].Kind != "forgotten_updated" || events[1].Seq != 3 || events[1].ProjectID != "proj-1" {
		t.Fatalf("unexpected events: %+v", events)
	}
	if len(conns) < 2 || conns[0].DaemonEpoch != "ep-1" {
		t.Fatalf("unexpected conns: %+v", conns)
	}
	if client.LastEventID() != "ep-1:3" {
		t.Fatalf("LastEventID = %q, want ep-1:3", client.LastEventID())
	}
}

func TestEventStreamClientResyncRequired(t *testing.T) {
	const token = "sse-resync-token-123456"
	var attempt atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempt.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher := w.(http.Flusher)
		if n == 1 {
			fmt.Fprint(w, "event: connected\ndata: {\"daemon_epoch\":\"ep-old\",\"head_seq\":5}\n\n")
			fmt.Fprint(w, "id: ep-old:6\nevent: memory_updated\ndata: {\"seq\":6,\"daemon_epoch\":\"ep-old\",\"kind\":\"memory_updated\"}\n\n")
			flusher.Flush()
			return
		}
		fmt.Fprint(w, "event: connected\ndata: {\"daemon_epoch\":\"ep-new\",\"head_seq\":42}\n\n")
		fmt.Fprint(w, "event: resync_required\ndata: {\"daemon_epoch\":\"ep-new\",\"head_seq\":42,\"reason\":\"daemon_epoch_changed\"}\n\n")
		flusher.Flush()
		<-r.Context().Done()
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	resyncCh := make(chan EventResync, 4)
	client, err := NewEventStreamClient(EventStreamConfig{
		BaseURL:         srv.URL,
		ManagementToken: token,
		InitialBackoff:  10 * time.Millisecond,
		OnResync: func(r EventResync) {
			resyncCh <- r
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		client.Run(ctx)
	}()

	select {
	case resync := <-resyncCh:
		if resync.DaemonEpoch != "ep-new" || resync.HeadSeq != 42 || resync.Reason != "daemon_epoch_changed" {
			t.Fatalf("unexpected resync: %+v", resync)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for resync_required")
	}
	cancel()
	<-done

	// Must not double-fire OnResync when server sends both connected(new epoch) and resync_required.
	if len(resyncCh) != 0 {
		t.Fatalf("unexpected duplicate resync events: %d", len(resyncCh))
	}
	if client.LastEventID() != "ep-new:42" {
		t.Fatalf("LastEventID = %q, want ep-new:42", client.LastEventID())
	}
}

func TestEventStreamClientFallbackOn404AndRecovery(t *testing.T) {
	var sseEnabled atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !sseEnabled.Load() {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher := w.(http.Flusher)
		fmt.Fprint(w, "event: connected\ndata: {\"daemon_epoch\":\"ep-rec\",\"head_seq\":1}\n\n")
		fmt.Fprint(w, "id: ep-rec:2\nevent: project_updated\ndata: {\"seq\":2,\"daemon_epoch\":\"ep-rec\",\"kind\":\"project_updated\",\"project_id\":\"p1\"}\n\n")
		flusher.Flush()
		<-r.Context().Done()
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var (
		polls      atomic.Int32
		modeMu     sync.Mutex
		modes      []bool
		recovered  = make(chan GatewayEvent, 1)
		polledOnce = make(chan struct{}, 1)
	)
	client, err := NewEventStreamClient(EventStreamConfig{
		BaseURL:               srv.URL,
		ManagementToken:       "token-123",
		InitialBackoff:        10 * time.Millisecond,
		PollInterval:          15 * time.Millisecond,
		FallbackRetryInterval: 50 * time.Millisecond,
		OnPoll: func(context.Context) {
			if polls.Add(1) == 1 {
				select {
				case polledOnce <- struct{}{}:
				default:
				}
			}
		},
		OnModeChange: func(fallback bool, _ string) {
			modeMu.Lock()
			modes = append(modes, fallback)
			modeMu.Unlock()
		},
		OnEvent: func(ev GatewayEvent) {
			select {
			case recovered <- ev:
			default:
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		client.Run(ctx)
	}()

	select {
	case <-polledOnce:
	case <-time.After(2 * time.Second):
		t.Fatal("expected polling fallback after 404")
	}
	if !client.InFallback() {
		t.Fatal("client.InFallback() = false, want true")
	}

	// Enable SSE on the server and verify client recovers automatically.
	sseEnabled.Store(true)
	select {
	case ev := <-recovered:
		if ev.Kind != "project_updated" || ev.ProjectID != "p1" {
			t.Fatalf("unexpected recovered event: %+v", ev)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("client did not recover SSE from fallback")
	}
	if client.InFallback() {
		t.Fatal("client remained in fallback after SSE recovery")
	}

	cancel()
	<-done

	modeMu.Lock()
	defer modeMu.Unlock()
	if len(modes) < 2 || !modes[0] || modes[len(modes)-1] {
		t.Fatalf("unexpected mode transitions: %v", modes)
	}
}

func TestEventStreamClientFallbackOnConsecutiveDisconnectsAndNoLeak(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "unavailable"})
	}))
	defer srv.Close()

	baseGoroutines := runtime.NumGoroutine()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	polled := make(chan struct{}, 1)
	client, err := NewEventStreamClient(EventStreamConfig{
		BaseURL:               srv.URL,
		ManagementToken:       "token-123",
		InitialBackoff:        5 * time.Millisecond,
		MaxBackoff:            10 * time.Millisecond,
		DisconnectThreshold:   3,
		PollInterval:          15 * time.Millisecond,
		FallbackRetryInterval: 500 * time.Millisecond,
		OnPoll: func(context.Context) {
			select {
			case polled <- struct{}{}:
			default:
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		client.Run(ctx)
	}()

	select {
	case <-polled:
	case <-time.After(2 * time.Second):
		t.Fatal("did not switch to polling fallback after disconnect threshold")
	}
	if attempts.Load() < 3 || !client.InFallback() {
		t.Fatalf("attempts=%d inFallback=%v, want >=3 and true", attempts.Load(), client.InFallback())
	}

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not stop on cancel")
	}

	// Allow HTTP transport idle goroutines to settle and verify no leak.
	srv.CloseClientConnections()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if runtime.NumGoroutine() <= baseGoroutines+4 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	if cur := runtime.NumGoroutine(); cur > baseGoroutines+8 {
		t.Fatalf("potential goroutine leak: before=%d after=%d", baseGoroutines, cur)
	}
}

func TestEventStreamClientRejectsNonLoopbackOrigin(t *testing.T) {
	if _, err := NewEventStreamClient(EventStreamConfig{BaseURL: "https://example.com"}); err == nil {
		t.Fatal("expected non-loopback URL to be rejected")
	}
	if _, err := NewEventStreamClient(EventStreamConfig{BaseURL: "http://127.0.0.1:9999", ManagementToken: "bad\ntoken"}); err == nil {
		t.Fatal("expected control character in token to be rejected")
	}
	c, err := NewClient(Config{BaseURL: "http://127.0.0.1:9999", ManagementToken: "valid-token"})
	if err != nil {
		t.Fatal(err)
	}
	stream, err := c.NewEventStream(EventStreamConfig{})
	if err != nil {
		t.Fatalf("NewEventStream failed: %v", err)
	}
	if !strings.HasPrefix(stream.baseURL, "http://127.0.0.1:9999") {
		t.Fatalf("unexpected baseURL: %q", stream.baseURL)
	}
}
