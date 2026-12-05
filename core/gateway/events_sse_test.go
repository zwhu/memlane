package gateway

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zwhu/memlane/core/domain"
)

type parsedSSEFrame struct {
	ID    string
	Event string
	Data  string
}

func readSSEFrame(t *testing.T, reader *bufio.Reader) parsedSSEFrame {
	t.Helper()
	var frame parsedSSEFrame
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("readSSEFrame: %v", err)
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			if frame.Event != "" || frame.Data != "" || frame.ID != "" {
				return frame
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		if v, ok := strings.CutPrefix(line, "id:"); ok {
			frame.ID = strings.TrimSpace(v)
		} else if v, ok := strings.CutPrefix(line, "event:"); ok {
			frame.Event = strings.TrimSpace(v)
		} else if v, ok := strings.CutPrefix(line, "data:"); ok {
			frame.Data = strings.TrimSpace(v)
		}
	}
}

func newEventsSSEServer(t *testing.T) (*Server, *httptest.Server) {
	t.Helper()
	s := &Server{
		cfg:    Config{ManagementToken: "mgmt-secret-token"},
		events: newEventBus(),
	}
	s.events.heartbeat = 50 * time.Millisecond
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/events", s.handleEventsSSE)
	ts := httptest.NewServer(mux)
	t.Cleanup(func() {
		s.events.Close()
		ts.Close()
	})
	return s, ts
}

func TestEventsSSEAuthRejected(t *testing.T) {
	_, ts := newEventsSSEServer(t)
	for _, tc := range []struct {
		name  string
		token string
	}{
		{"missing", ""},
		{"wrong_token", "wrong-token"},
		{"agent_token", "agent-only-token"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+"/api/events", nil)
			if err != nil {
				t.Fatal(err)
			}
			if tc.token != "" {
				req.Header.Set("Authorization", "Bearer "+tc.token)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401", resp.StatusCode)
			}
		})
	}
}

func TestEventsSSERealtimeAndLastEventIDReplay(t *testing.T) {
	s, ts := newEventsSSEServer(t)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer mgmt-secret-token")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("Content-Type = %q", ct)
	}
	reader := bufio.NewReader(resp.Body)
	connected := readSSEFrame(t, reader)
	if connected.Event != "connected" {
		t.Fatalf("first event = %q, want connected", connected.Event)
	}

	ev1 := s.events.Publish("memory_updated", "proj-1", "ds-1")
	ev2 := s.events.Publish("queue_updated", "proj-1", "ds-1")
	f1 := readSSEFrame(t, reader)
	f2 := readSSEFrame(t, reader)
	if f1.Event != "memory_updated" || f2.Event != "queue_updated" {
		t.Fatalf("events = %q, %q", f1.Event, f2.Event)
	}
	var got1, got2 GatewayEvent
	if err := json.Unmarshal([]byte(f1.Data), &got1); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(f2.Data), &got2); err != nil {
		t.Fatal(err)
	}
	if got1.Seq != ev1.Seq || got2.Seq != ev2.Seq || got2.Seq != got1.Seq+1 {
		t.Fatalf("non-monotonic seq: %+v %+v", got1, got2)
	}
	cancel()

	// Publish one more while disconnected, then reconnect with Last-Event-ID = ev1.
	ev3 := s.events.Publish("generation_updated", "", "")
	ctx2, cancel2 := context.WithCancel(t.Context())
	defer cancel2()
	req2, err := http.NewRequestWithContext(ctx2, http.MethodGet, ts.URL+"/api/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	req2.Header.Set("Authorization", "Bearer mgmt-secret-token")
	req2.Header.Set("Last-Event-ID", fmt.Sprintf("%s:%d", ev1.DaemonEpoch, ev1.Seq))
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	r2 := bufio.NewReader(resp2.Body)
	_ = readSSEFrame(t, r2) // connected
	replay2 := readSSEFrame(t, r2)
	replay3 := readSSEFrame(t, r2)
	if replay2.Event != "queue_updated" || replay3.Event != "generation_updated" {
		t.Fatalf("replayed = %q, %q; want queue_updated, generation_updated (ev3=%d)", replay2.Event, replay3.Event, ev3.Seq)
	}
}

func TestEventsSSEResyncOnEpochChangeAndOverflow(t *testing.T) {
	s, ts := newEventsSSEServer(t)
	s.events.cap = 4
	for range 10 {
		s.events.Publish("project_updated", "p", "ds")
	}

	for _, tc := range []struct {
		name        string
		lastEventID string
		wantReason  string
	}{
		{"old_epoch", "old-daemon-epoch:1", "daemon_epoch_changed"},
		{"ring_overflow", fmt.Sprintf("%s:1", s.events.epoch), "ring_buffer_overflow"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/events", nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer mgmt-secret-token")
			req.Header.Set("Last-Event-ID", tc.lastEventID)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			r := bufio.NewReader(resp.Body)
			_ = readSSEFrame(t, r) // connected
			resync := readSSEFrame(t, r)
			if resync.Event != "resync_required" || !strings.Contains(resync.Data, tc.wantReason) {
				t.Fatalf("got event=%q data=%s, want resync_required (%s)", resync.Event, resync.Data, tc.wantReason)
			}
		})
	}
}

func TestEventsSSESlowConsumerDoesNotBlockAndShutdownClosesCleanly(t *testing.T) {
	s, ts := newEventsSSEServer(t)
	s.events.subBuf = 2

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer mgmt-secret-token")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	r := bufio.NewReader(resp.Body)
	_ = readSSEFrame(t, r) // connected

	// Burst 100 publishes without reading; must complete immediately without blocking.
	start := time.Now()
	for range 100 {
		s.events.Publish("memory_updated", "p", "ds")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("slow consumer blocked publisher for %v", elapsed)
	}

	// Eventually client receives resync_required.
	sawResync := false
	for range 10 {
		frame := readSSEFrame(t, r)
		if frame.Event == "resync_required" {
			sawResync = true
			break
		}
	}
	if !sawResync {
		t.Fatal("expected resync_required for slow consumer")
	}

	// Server close releases subscriber cleanly.
	s.events.Close()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		s.events.mu.Lock()
		n := len(s.events.subs)
		s.events.mu.Unlock()
		if n == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("subscriber not cleaned up after bus Close")
}

func TestEventsSSEUnifiedServerEndToEnd(t *testing.T) {
	ctx := t.Context()
	store, err := domain.OpenUnifiedStore(filepath.Join(t.TempDir(), "memlane.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	srv, err := NewServer(Config{
		Store:           store,
		Engine:          &monitorTestEngine{},
		ManagementToken: "unified-mgmt-token-at-least-24-bytes",
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		_ = srv.Shutdown(context.Background())
		ts.Close()
	})

	reqCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, ts.URL+"/api/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Memlane-Management", "unified-mgmt-token-at-least-24-bytes")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("v30 GET /api/events status = %d, want 200", resp.StatusCode)
	}
	reader := bufio.NewReader(resp.Body)
	connected := readSSEFrame(t, reader)
	if connected.Event != "connected" {
		t.Fatalf("first event = %q, want connected", connected.Event)
	}

	srv.PublishEvent("memory_updated", "proj-u", "ds-u")
	evFrame := readSSEFrame(t, reader)
	if evFrame.Event != "memory_updated" || !strings.Contains(evFrame.Data, `"project_id":"proj-u"`) {
		t.Fatalf("unexpected v30 SSE event: %+v", evFrame)
	}
}
