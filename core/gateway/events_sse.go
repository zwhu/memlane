package gateway

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultEventRingCap    = 256
	defaultEventSubBufSize = 32
	defaultSSEHeartbeat    = 25 * time.Second
)

// GatewayEvent is a lightweight, redacted change notification broadcast over GET /v1/events.
// It carries only identifiers and monotonic sequence metadata—never raw content or secrets.
type GatewayEvent struct {
	Seq         uint64 `json:"seq"`
	DaemonEpoch string `json:"daemon_epoch"`
	Kind        string `json:"kind"`
	ProjectID   string `json:"project_id,omitempty"`
	DatasetID   string `json:"dataset_id,omitempty"`
}

type sseSubscriber struct {
	ch       chan GatewayEvent
	resyncCh chan struct{}
}

type eventBus struct {
	mu        sync.Mutex
	epoch     string
	cap       int
	subBuf    int
	heartbeat time.Duration
	seq       uint64
	ring      []GatewayEvent
	subs      map[*sseSubscriber]struct{}
	closed    bool
	closeCh   chan struct{}
}

func newEventBus() *eventBus {
	var raw [16]byte
	_, _ = rand.Read(raw[:])
	return &eventBus{
		epoch:     hex.EncodeToString(raw[:]),
		cap:       defaultEventRingCap,
		subBuf:    defaultEventSubBufSize,
		heartbeat: defaultSSEHeartbeat,
		subs:      make(map[*sseSubscriber]struct{}),
		closeCh:   make(chan struct{}),
	}
}

func (b *eventBus) Close() {
	if b == nil {
		return
	}
	b.mu.Lock()
	if !b.closed {
		b.closed = true
		close(b.closeCh)
	}
	b.mu.Unlock()
}

func (b *eventBus) Publish(kind, projectID, datasetID string) GatewayEvent {
	if b == nil || strings.TrimSpace(kind) == "" {
		return GatewayEvent{}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return GatewayEvent{}
	}
	b.seq++
	ev := GatewayEvent{
		Seq:         b.seq,
		DaemonEpoch: b.epoch,
		Kind:        kind,
		ProjectID:   projectID,
		DatasetID:   datasetID,
	}
	if len(b.ring) >= b.cap {
		copy(b.ring, b.ring[1:])
		b.ring[len(b.ring)-1] = ev
	} else {
		b.ring = append(b.ring, ev)
	}
	for sub := range b.subs {
		select {
		case sub.ch <- ev:
		default:
			// Slow consumer: never block writers; signal resync_required non-blockingly.
			select {
			case sub.resyncCh <- struct{}{}:
			default:
			}
		}
	}
	return ev
}

func (b *eventBus) subscribe(lastEventID string) (sub *sseSubscriber, epoch string, headSeq uint64, replay []GatewayEvent, resyncReason string, closed bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	epoch = b.epoch
	headSeq = b.seq
	if b.closed {
		return nil, epoch, headSeq, nil, "", true
	}
	sub = &sseSubscriber{
		ch:       make(chan GatewayEvent, b.subBuf),
		resyncCh: make(chan struct{}, 1),
	}
	b.subs[sub] = struct{}{}

	if trimmed := strings.TrimSpace(lastEventID); trimmed != "" {
		reqEpoch, reqSeq, ok := parseLastEventID(trimmed)
		if !ok {
			resyncReason = "invalid_last_event_id"
		} else if reqEpoch != "" && reqEpoch != b.epoch {
			resyncReason = "daemon_epoch_changed"
		} else if reqSeq > b.seq {
			resyncReason = "sequence_ahead_of_head"
		} else if reqSeq < b.seq {
			if len(b.ring) == 0 || reqSeq+1 < b.ring[0].Seq {
				resyncReason = "ring_buffer_overflow"
			} else {
				for _, ev := range b.ring {
					if ev.Seq > reqSeq {
						replay = append(replay, ev)
					}
				}
			}
		}
	}
	return sub, epoch, headSeq, replay, resyncReason, false
}

func (b *eventBus) unsubscribe(sub *sseSubscriber) {
	if b == nil || sub == nil {
		return
	}
	b.mu.Lock()
	delete(b.subs, sub)
	b.mu.Unlock()
}

func parseLastEventID(raw string) (epoch string, seq uint64, ok bool) {
	if idx := strings.LastIndexByte(raw, ':'); idx >= 0 {
		epoch = strings.TrimSpace(raw[:idx])
		n, err := strconv.ParseUint(strings.TrimSpace(raw[idx+1:]), 10, 64)
		return epoch, n, err == nil
	}
	n, err := strconv.ParseUint(raw, 10, 64)
	return "", n, err == nil
}

// PublishEvent broadcasts a lightweight redacted event to SSE subscribers without blocking.
func (s *Server) PublishEvent(kind, projectID, datasetID string) {
	if s == nil || s.events == nil {
		return
	}
	s.events.Publish(kind, projectID, datasetID)
}

func (s *Server) authorizeManagementSSE(r *http.Request) bool {
	expected := strings.TrimSpace(s.cfg.ManagementToken)
	if expected == "" {
		return false
	}
	provided := ""
	if auth := strings.TrimSpace(r.Header.Get("Authorization")); len(auth) > 7 && strings.EqualFold(auth[:7], "Bearer ") {
		provided = strings.TrimSpace(auth[7:])
	}
	if provided == "" {
		provided = strings.TrimSpace(r.Header.Get("X-Memlane-Management"))
	}
	if provided == "" {
		provided = strings.TrimSpace(r.Header.Get("X-Memlane-Token"))
	}
	if provided == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(provided), []byte(expected)) == 1
}

func (s *Server) handleEventsSSE(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeManagementSSE(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "streaming_unsupported"})
		return
	}
	sub, epoch, headSeq, replay, resyncReason, closed := s.events.subscribe(r.Header.Get("Last-Event-ID"))
	if closed {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "server_shutting_down"})
		return
	}
	defer s.events.unsubscribe(sub)

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	writeSSEFrame(w, "", "connected", map[string]any{
		"daemon_epoch": epoch,
		"head_seq":     headSeq,
	})
	if resyncReason != "" {
		writeSSEFrame(w, "", "resync_required", map[string]any{
			"daemon_epoch": epoch,
			"head_seq":     headSeq,
			"reason":       resyncReason,
		})
	} else {
		for _, ev := range replay {
			writeSSEEvent(w, ev)
		}
	}
	flusher.Flush()

	heartbeat := s.events.heartbeat
	if heartbeat <= 0 {
		heartbeat = defaultSSEHeartbeat
	}
	ticker := time.NewTicker(heartbeat)
	defer ticker.Stop()

	ctx := r.Context()
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.events.closeCh:
			return
		case <-sub.resyncCh:
			// Drain stale buffered events so client gets a clean resync signal.
			for {
				select {
				case <-sub.ch:
				default:
					goto drained
				}
			}
		drained:
			s.events.mu.Lock()
			curSeq := s.events.seq
			s.events.mu.Unlock()
			writeSSEFrame(w, "", "resync_required", map[string]any{
				"daemon_epoch": epoch,
				"head_seq":     curSeq,
				"reason":       "slow_consumer",
			})
			flusher.Flush()
		case ev := <-sub.ch:
			writeSSEEvent(w, ev)
			flusher.Flush()
		case <-ticker.C:
			_, _ = fmt.Fprint(w, ": keepalive\n\n")
			flusher.Flush()
		}
	}
}

func writeSSEEvent(w http.ResponseWriter, ev GatewayEvent) {
	id := fmt.Sprintf("%s:%d", ev.DaemonEpoch, ev.Seq)
	writeSSEFrame(w, id, ev.Kind, ev)
}

func writeSSEFrame(w http.ResponseWriter, id, event string, payload any) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return
	}
	if id != "" {
		_, _ = fmt.Fprintf(w, "id: %s\n", id)
	}
	if event != "" {
		_, _ = fmt.Fprintf(w, "event: %s\n", event)
	}
	_, _ = fmt.Fprintf(w, "data: %s\n\n", raw)
}
