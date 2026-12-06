package eventbus

import (
	"crypto/rand"
	"encoding/hex"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	DefaultRingCap    = 256
	DefaultSubBufSize = 32
	DefaultHeartbeat  = 25 * time.Second
)

// Event is a lightweight, redacted change notification broadcast over GET /api/events.
// It carries only identifiers and monotonic sequence metadata—never raw content or secrets.
type Event struct {
	Seq         uint64 `json:"seq"`
	DaemonEpoch string `json:"daemon_epoch"`
	Kind        string `json:"kind"`
	ProjectID   string `json:"project_id,omitempty"`
	DatasetID   string `json:"dataset_id,omitempty"`
}

// Subscriber receives published events and overflow resync signals.
type Subscriber struct {
	Events <-chan Event
	Resync <-chan struct{}

	ch       chan Event
	resyncCh chan struct{}
}

// Bus is a bounded ring-buffer pub/sub broker for non-blocking SSE fan-out.
type Bus struct {
	mu        sync.Mutex
	epoch     string
	cap       int
	subBuf    int
	heartbeat time.Duration
	seq       uint64
	ring      []Event
	subs      map[*Subscriber]struct{}
	closed    bool
	closeCh   chan struct{}
}

// New constructs a Bus with a random daemon epoch and default capacities.
func New() *Bus {
	var raw [16]byte
	_, _ = rand.Read(raw[:])
	return &Bus{
		epoch:     hex.EncodeToString(raw[:]),
		cap:       DefaultRingCap,
		subBuf:    DefaultSubBufSize,
		heartbeat: DefaultHeartbeat,
		subs:      make(map[*Subscriber]struct{}),
		closeCh:   make(chan struct{}),
	}
}

// SetCapacities overrides the ring and subscriber buffer sizes (intended for tests).
func (b *Bus) SetCapacities(ringCap, subBuf int) {
	b.mu.Lock()
	if ringCap > 0 {
		b.cap = ringCap
	}
	if subBuf > 0 {
		b.subBuf = subBuf
	}
	b.mu.Unlock()
}

// SetHeartbeat overrides the SSE keepalive interval.
func (b *Bus) SetHeartbeat(d time.Duration) {
	b.mu.Lock()
	b.heartbeat = d
	b.mu.Unlock()
}

// Heartbeat returns the configured SSE keepalive interval.
func (b *Bus) Heartbeat() time.Duration {
	b.mu.Lock()
	d := b.heartbeat
	b.mu.Unlock()
	if d <= 0 {
		return DefaultHeartbeat
	}
	return d
}

// ClosedCh returns a channel closed when Bus.Close is called.
func (b *Bus) ClosedCh() <-chan struct{} { return b.closeCh }

// Epoch returns the bus's daemon epoch identifier.
func (b *Bus) Epoch() string { return b.epoch }

// SubscriberCount returns the number of active subscribers.
func (b *Bus) SubscriberCount() int {
	b.mu.Lock()
	n := len(b.subs)
	b.mu.Unlock()
	return n
}

// HeadSeq returns the latest published sequence number.
func (b *Bus) HeadSeq() uint64 {
	b.mu.Lock()
	seq := b.seq
	b.mu.Unlock()
	return seq
}

// Close shuts down the bus and wakes all active subscribers.
func (b *Bus) Close() {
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

// Publish appends an event to the ring buffer and delivers it to subscribers without blocking.
func (b *Bus) Publish(kind, projectID, datasetID string) Event {
	if b == nil || strings.TrimSpace(kind) == "" {
		return Event{}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return Event{}
	}
	b.seq++
	ev := Event{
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
			select {
			case sub.resyncCh <- struct{}{}:
			default:
			}
		}
	}
	return ev
}

// Subscribe registers a subscriber and computes replay or resync state from Last-Event-ID.
func (b *Bus) Subscribe(lastEventID string) (sub *Subscriber, epoch string, headSeq uint64, replay []Event, resyncReason string, closed bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	epoch = b.epoch
	headSeq = b.seq
	if b.closed {
		return nil, epoch, headSeq, nil, "", true
	}
	ch := make(chan Event, b.subBuf)
	resyncCh := make(chan struct{}, 1)
	sub = &Subscriber{
		Events:   ch,
		Resync:   resyncCh,
		ch:       ch,
		resyncCh: resyncCh,
	}
	b.subs[sub] = struct{}{}

	lastEventID = strings.TrimSpace(lastEventID)
	if lastEventID == "" {
		return sub, epoch, headSeq, nil, "", false
	}
	reqEpoch, reqSeq, ok := parseLastEventID(lastEventID)
	switch {
	case !ok:
		resyncReason = "invalid_last_event_id"
	case reqEpoch != "" && reqEpoch != epoch:
		resyncReason = "daemon_epoch_changed"
	case reqSeq > headSeq:
		resyncReason = "sequence_ahead_of_head"
	case reqSeq < headSeq:
		if len(b.ring) == 0 || reqSeq+1 < b.ring[0].Seq {
			resyncReason = "ring_buffer_overflow"
		} else {
			replay = append(replay, b.ring[reqSeq+1-b.ring[0].Seq:]...)
		}
	}
	return sub, epoch, headSeq, replay, resyncReason, false
}

// Unsubscribe removes a subscriber from future fan-out.
func (b *Bus) Unsubscribe(sub *Subscriber) {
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
