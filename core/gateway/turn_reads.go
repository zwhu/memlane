package gateway

import (
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/zwhu/memlane/core/domain"
)

const (
	maxTurnReadSessions = 512
	turnReadSessionTTL  = 12 * time.Hour
	maxTurnSubSlots     = 16
)

type turnReadKey struct {
	agentID, sessionID, datasetID string
}

func makeTurnReadKey(agentID, sessionID, datasetID string) turnReadKey {
	return turnReadKey{
		agentID:   strings.TrimSpace(agentID),
		sessionID: strings.TrimSpace(sessionID),
		datasetID: strings.TrimSpace(datasetID),
	}
}

func (k turnReadKey) valid() bool {
	return k.agentID != "" && k.sessionID != "" && k.datasetID != ""
}

type turnReadSlot struct {
	seenError      bool
	paths          []string
	postErrorPaths []string
	subagentPaths  []string
	truncated      int
}

func (s *turnReadSlot) addReads(incoming []string) {
	for _, p := range incoming {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if slices.Contains(s.paths, p) {
			continue
		}
		if len(s.paths) < domain.MaxTurnReadPaths {
			s.paths = append(s.paths, p)
			if s.seenError && len(s.postErrorPaths) < domain.MaxTurnReadPaths && !slices.Contains(s.postErrorPaths, p) {
				s.postErrorPaths = append(s.postErrorPaths, p)
			}
		} else {
			s.truncated++
		}
	}
}

func (s *turnReadSlot) addSubagentReads(incoming []string) {
	for _, p := range incoming {
		p = strings.TrimSpace(p)
		if p == "" || slices.Contains(s.subagentPaths, p) {
			continue
		}
		if len(s.subagentPaths) < domain.MaxTurnReadPaths {
			s.subagentPaths = append(s.subagentPaths, p)
		}
	}
}

func (s *turnReadSlot) toDelta() domain.ReadPathDelta {
	return domain.ReadPathDelta{
		ReadPaths:          slices.Clone(s.paths),
		PostErrorReadPaths: slices.Clone(s.postErrorPaths),
		SubagentReadPaths:  slices.Clone(s.subagentPaths),
		ReadPathsTruncated: s.truncated,
	}
}

func mergeTurnReadDeltas(deltas ...domain.ReadPathDelta) domain.ReadPathDelta {
	var out domain.ReadPathDelta
	for _, d := range deltas {
		if d.Empty() {
			continue
		}
		for _, p := range d.ReadPaths {
			if p == "" || slices.Contains(out.ReadPaths, p) {
				continue
			}
			if len(out.ReadPaths) < domain.MaxTurnReadPaths {
				out.ReadPaths = append(out.ReadPaths, p)
			} else {
				out.ReadPathsTruncated++
			}
		}
		for _, p := range d.PostErrorReadPaths {
			if p == "" || slices.Contains(out.PostErrorReadPaths, p) {
				continue
			}
			if len(out.PostErrorReadPaths) < domain.MaxTurnReadPaths {
				out.PostErrorReadPaths = append(out.PostErrorReadPaths, p)
			}
		}
		for _, p := range d.SubagentReadPaths {
			if p == "" || slices.Contains(out.SubagentReadPaths, p) {
				continue
			}
			if len(out.SubagentReadPaths) < domain.MaxTurnReadPaths {
				out.SubagentReadPaths = append(out.SubagentReadPaths, p)
			}
		}
		out.ReadPathsTruncated += max(0, d.ReadPathsTruncated)
	}
	return out
}

type turnReadSession struct {
	seen            time.Time
	parentSessionID string
	defaultSlot     turnReadSlot
	turnSlots       map[string]*turnReadSlot
	turnOrder       []string
}

func (s *turnReadSession) slotFor(turnID string) *turnReadSlot {
	turnID = strings.TrimSpace(turnID)
	if turnID == "" {
		return &s.defaultSlot
	}
	if s.turnSlots == nil {
		s.turnSlots = make(map[string]*turnReadSlot)
	}
	if slot, ok := s.turnSlots[turnID]; ok {
		return slot
	}
	for len(s.turnOrder) >= maxTurnSubSlots {
		evict := s.turnOrder[0]
		s.turnOrder = s.turnOrder[1:]
		delete(s.turnSlots, evict)
	}
	slot := &turnReadSlot{}
	s.turnSlots[turnID] = slot
	s.turnOrder = append(s.turnOrder, turnID)
	return slot
}

func (s *turnReadSession) empty() bool {
	if s.defaultSlot.seenError || len(s.defaultSlot.paths) > 0 || len(s.defaultSlot.postErrorPaths) > 0 ||
		len(s.defaultSlot.subagentPaths) > 0 || s.defaultSlot.truncated > 0 {
		return false
	}
	return len(s.turnSlots) == 0
}

// turnReadTracker buffers direct file reads and error transitions per active
// (agentID, sessionID, datasetID) turn until the QA turn closes or /session-end
// flushes trailing reads.
type turnReadTracker struct {
	mu       sync.Mutex
	now      func() time.Time
	sessions map[turnReadKey]*turnReadSession
	order    []turnReadKey
}

func (t *turnReadTracker) clock() time.Time {
	if t.now != nil {
		return t.now()
	}
	return time.Now()
}

func (t *turnReadTracker) pruneLocked(now time.Time) {
	t.order = slices.DeleteFunc(t.order, func(k turnReadKey) bool {
		sess, ok := t.sessions[k]
		expired := !ok || now.Sub(sess.seen) > turnReadSessionTTL
		if expired {
			delete(t.sessions, k)
		}
		return expired
	})
}

func (t *turnReadTracker) touchOrderLocked(k turnReadKey) {
	if i := slices.Index(t.order, k); i >= 0 {
		t.order = slices.Delete(t.order, i, i+1)
	}
	t.order = append(t.order, k)
	for len(t.order) > maxTurnReadSessions {
		evict := t.order[0]
		t.order[0] = turnReadKey{}
		t.order = t.order[1:]
		delete(t.sessions, evict)
	}
}

func (t *turnReadTracker) getOrCreateLocked(k turnReadKey) *turnReadSession {
	now := t.clock()
	t.pruneLocked(now)
	if t.sessions == nil {
		t.sessions = make(map[turnReadKey]*turnReadSession)
	}
	sess, ok := t.sessions[k]
	if !ok {
		sess = &turnReadSession{}
		t.sessions[k] = sess
	}
	sess.seen = now
	t.touchOrderLocked(k)
	return sess
}

func (t *turnReadTracker) deleteKeyLocked(k turnReadKey) {
	delete(t.sessions, k)
	if i := slices.Index(t.order, k); i >= 0 {
		t.order = slices.Delete(t.order, i, i+1)
	}
}

func (t *turnReadTracker) recordReads(agentID, sessionID, datasetID, turnID string, paths []string) {
	if len(paths) == 0 {
		return
	}
	k := makeTurnReadKey(agentID, sessionID, datasetID)
	if !k.valid() {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	sess := t.getOrCreateLocked(k)
	sess.slotFor(turnID).addReads(paths)
}

func (t *turnReadTracker) recordError(agentID, sessionID, datasetID, turnID string) {
	k := makeTurnReadKey(agentID, sessionID, datasetID)
	if !k.valid() {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	sess := t.getOrCreateLocked(k)
	sess.slotFor(turnID).seenError = true
}

func (t *turnReadTracker) recordParentSession(agentID, sessionID, datasetID, parentSessionID string) {
	parentSessionID = strings.TrimSpace(parentSessionID)
	if parentSessionID == "" || parentSessionID == strings.TrimSpace(sessionID) {
		return
	}
	k := makeTurnReadKey(agentID, sessionID, datasetID)
	if !k.valid() {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	sess := t.getOrCreateLocked(k)
	sess.parentSessionID = parentSessionID
}

func (t *turnReadTracker) recordSubagentReads(agentID, parentSessionID, datasetID string, paths []string) {
	if len(paths) == 0 {
		return
	}
	k := makeTurnReadKey(agentID, parentSessionID, datasetID)
	if !k.valid() {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	sess := t.getOrCreateLocked(k)
	sess.defaultSlot.addSubagentReads(paths)
}

func (t *turnReadTracker) hasActiveSession(agentID, sessionID, datasetID string) bool {
	k := makeTurnReadKey(agentID, sessionID, datasetID)
	if !k.valid() {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.pruneLocked(t.clock())
	_, ok := t.sessions[k]
	return ok
}

// consumeTurn atomically extracts and clears buffered reads for the closing QA
// turn. When turnID is non-empty, both defaultSlot (untagged traces) and the
// matching turnSlot are consumed; when turnID is empty, all buffered slots in
// the session are consumed in encounter order.
func (t *turnReadTracker) consumeTurn(agentID, sessionID, datasetID, turnID string) domain.ReadPathDelta {
	k := makeTurnReadKey(agentID, sessionID, datasetID)
	if !k.valid() {
		return domain.ReadPathDelta{}
	}
	turnID = strings.TrimSpace(turnID)
	t.mu.Lock()
	defer t.mu.Unlock()
	t.pruneLocked(t.clock())
	sess, ok := t.sessions[k]
	if !ok {
		return domain.ReadPathDelta{}
	}
	var deltas []domain.ReadPathDelta
	if d := sess.defaultSlot.toDelta(); !d.Empty() {
		deltas = append(deltas, d)
	}
	sess.defaultSlot = turnReadSlot{}
	if turnID != "" {
		if slot, exists := sess.turnSlots[turnID]; exists {
			if d := slot.toDelta(); !d.Empty() {
				deltas = append(deltas, d)
			}
			delete(sess.turnSlots, turnID)
			if i := slices.Index(sess.turnOrder, turnID); i >= 0 {
				sess.turnOrder = slices.Delete(sess.turnOrder, i, i+1)
			}
		}
	} else {
		for _, id := range sess.turnOrder {
			if slot, exists := sess.turnSlots[id]; exists {
				if d := slot.toDelta(); !d.Empty() {
					deltas = append(deltas, d)
				}
			}
		}
		sess.turnSlots = nil
		sess.turnOrder = nil
	}
	if sess.empty() {
		t.deleteKeyLocked(k)
	}
	return mergeTurnReadDeltas(deltas...)
}

// discardTurn drops buffered reads for a rejected/failed/auxiliary turn so
// they never leak into subsequent turns.
func (t *turnReadTracker) discardTurn(agentID, sessionID, datasetID, turnID string) {
	_ = t.consumeTurn(agentID, sessionID, datasetID, turnID)
}

// discardTurnSlotOnly drops only the named turn_id sub-slot without touching
// the active defaultSlot (used when a stale/mismatched turn_id is skipped).
func (t *turnReadTracker) discardTurnSlotOnly(agentID, sessionID, datasetID, turnID string) {
	turnID = strings.TrimSpace(turnID)
	if turnID == "" {
		return
	}
	k := makeTurnReadKey(agentID, sessionID, datasetID)
	if !k.valid() {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.pruneLocked(t.clock())
	sess, ok := t.sessions[k]
	if !ok {
		return
	}
	delete(sess.turnSlots, turnID)
	if i := slices.Index(sess.turnOrder, turnID); i >= 0 {
		sess.turnOrder = slices.Delete(sess.turnOrder, i, i+1)
	}
	if sess.empty() && sess.parentSessionID == "" {
		t.deleteKeyLocked(k)
	}
}

// consumeSession atomically drains and removes all remaining buffered reads for
// the session on /session-end, returning both the merged delta and any cached
// parent_session_id observed during tool traces.
func (t *turnReadTracker) consumeSession(agentID, sessionID, datasetID string) (domain.ReadPathDelta, string) {
	k := makeTurnReadKey(agentID, sessionID, datasetID)
	if !k.valid() {
		return domain.ReadPathDelta{}, ""
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.pruneLocked(t.clock())
	sess, ok := t.sessions[k]
	if !ok {
		return domain.ReadPathDelta{}, ""
	}
	parentSID := sess.parentSessionID
	var deltas []domain.ReadPathDelta
	if d := sess.defaultSlot.toDelta(); !d.Empty() {
		deltas = append(deltas, d)
	}
	for _, id := range sess.turnOrder {
		if slot, exists := sess.turnSlots[id]; exists {
			if d := slot.toDelta(); !d.Empty() {
				deltas = append(deltas, d)
			}
		}
	}
	t.deleteKeyLocked(k)
	return mergeTurnReadDeltas(deltas...), parentSID
}

func (t *turnReadTracker) clearSession(agentID, sessionID, datasetID string) {
	k := makeTurnReadKey(agentID, sessionID, datasetID)
	if !k.valid() {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.deleteKeyLocked(k)
}

func (t *turnReadTracker) clearDataset(datasetID string) {
	datasetID = strings.TrimSpace(datasetID)
	if datasetID == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.order = slices.DeleteFunc(t.order, func(k turnReadKey) bool {
		if k.datasetID == datasetID {
			delete(t.sessions, k)
			return true
		}
		return false
	})
}

func (t *turnReadTracker) clearAgentDataset(agentID, datasetID string) {
	agentID = strings.TrimSpace(agentID)
	datasetID = strings.TrimSpace(datasetID)
	if agentID == "" || datasetID == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.order = slices.DeleteFunc(t.order, func(k turnReadKey) bool {
		if k.agentID == agentID && k.datasetID == datasetID {
			delete(t.sessions, k)
			return true
		}
		return false
	})
}
