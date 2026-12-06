package gateway

import (
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/zwhu/memlane/core/gateway/eventbus"
)

// GatewayEvent is a lightweight, redacted change notification broadcast over GET /api/events.
type GatewayEvent = eventbus.Event

type eventBus = eventbus.Bus

func newEventBus() *eventBus { return eventbus.New() }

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
	provided = firstNonEmptyString(provided, r.Header.Get("X-Memlane-Management"), r.Header.Get("X-Memlane-Token"))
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
	sub, epoch, headSeq, replay, resyncReason, closed := s.events.Subscribe(r.Header.Get("Last-Event-ID"))
	if closed {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "server_shutting_down"})
		return
	}
	defer s.events.Unsubscribe(sub)

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	writeSSEFrame(w, "", "connected", map[string]any{
		"daemon_epoch": epoch,
		"head_seq":     headSeq,
	})
	if resyncReason != "" {
		writeSSEResync(w, epoch, headSeq, resyncReason)
	} else {
		for _, ev := range replay {
			writeSSEEvent(w, ev)
		}
	}
	flusher.Flush()

	ticker := time.NewTicker(s.events.Heartbeat())
	defer ticker.Stop()

	ctx := r.Context()
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.events.ClosedCh():
			return
		case <-sub.Resync:
			for {
				select {
				case <-sub.Events:
				default:
					goto drained
				}
			}
		drained:
			writeSSEResync(w, epoch, s.events.HeadSeq(), "slow_consumer")
		case ev := <-sub.Events:
			writeSSEEvent(w, ev)
		case <-ticker.C:
			_, _ = fmt.Fprint(w, ": keepalive\n\n")
		}
		flusher.Flush()
	}
}

func writeSSEResync(w http.ResponseWriter, epoch string, seq uint64, reason string) {
	writeSSEFrame(w, "", "resync_required", map[string]any{"daemon_epoch": epoch, "head_seq": seq, "reason": reason})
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
