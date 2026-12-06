package gateway

import (
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	maxFirstRecallSessions = 512
	firstRecallTTL         = 12 * time.Hour
)

type firstRecallKey struct {
	agentID   string
	sessionID string
	datasetID string
}

func makeFirstRecallKey(agentID, sessionID, datasetID string) firstRecallKey {
	return firstRecallKey{
		agentID:   strings.TrimSpace(agentID),
		sessionID: strings.TrimSpace(sessionID),
		datasetID: strings.TrimSpace(datasetID),
	}
}

// firstRecallStore remembers which (agent, session, dataset) slots already
// consumed their automatic first-eligible-turn fast recall. It is bounded and
// TTL-pruned; losing an entry only means one more fast recall, never data loss.
type firstRecallStore struct {
	mu      sync.Mutex
	now     func() time.Time
	entries map[firstRecallKey]time.Time
	order   []firstRecallKey
}

func (f *firstRecallStore) clock() time.Time {
	if f.now != nil {
		return f.now()
	}
	return time.Now()
}

func (f *firstRecallStore) pruneLocked(now time.Time) {
	f.order = slices.DeleteFunc(f.order, func(key firstRecallKey) bool {
		at, ok := f.entries[key]
		expired := !ok || now.Sub(at) > firstRecallTTL
		if expired {
			delete(f.entries, key)
		}
		return expired
	})
}

func (f *firstRecallStore) hasAll(agentID, sessionID string, datasets []string) bool {
	agentID = strings.TrimSpace(agentID)
	sessionID = strings.TrimSpace(sessionID)
	if agentID == "" || sessionID == "" || len(datasets) == 0 {
		return false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pruneLocked(f.clock())
	checked := 0
	for _, rawDS := range datasets {
		ds := strings.TrimSpace(rawDS)
		if ds == "" {
			continue
		}
		checked++
		if _, ok := f.entries[firstRecallKey{agentID: agentID, sessionID: sessionID, datasetID: ds}]; !ok {
			return false
		}
	}
	return checked > 0
}

func (f *firstRecallStore) mark(agentID, sessionID string, datasets []string) {
	agentID = strings.TrimSpace(agentID)
	sessionID = strings.TrimSpace(sessionID)
	if agentID == "" || sessionID == "" || len(datasets) == 0 {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	now := f.clock()
	f.pruneLocked(now)
	if f.entries == nil {
		f.entries = make(map[firstRecallKey]time.Time)
	}
	for _, rawDS := range datasets {
		key := makeFirstRecallKey(agentID, sessionID, rawDS)
		if key.datasetID == "" {
			continue
		}
		if _, ok := f.entries[key]; !ok {
			f.order = append(f.order, key)
		}
		f.entries[key] = now
	}
	for len(f.order) > maxFirstRecallSessions {
		delete(f.entries, f.order[0])
		f.order[0] = firstRecallKey{}
		f.order = f.order[1:]
	}
}

func (f *firstRecallStore) clear(agentID, sessionID, datasetID string) {
	key := makeFirstRecallKey(agentID, sessionID, datasetID)
	if key.agentID == "" || key.sessionID == "" || key.datasetID == "" {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.entries, key)
	if i := slices.Index(f.order, key); i >= 0 {
		f.order = slices.Delete(f.order, i, i+1)
	}
}

// archivedHistoryHasEligiblePrompt reports whether any archived turn already
// carried a non-trivial prompt, so archived greetings never consume Turn 2's
// first-eligible-turn fast recall slot.
func archivedHistoryHasEligiblePrompt(history []archivedSessionQA) bool {
	for _, item := range history {
		if !trivialHookPrompt(item.QA.Question) {
			return true
		}
	}
	return false
}

// trivialHookPrompt reports short acknowledgements or greetings that carry no
// ASCII identifier, so they must not consume the session's first fast recall.
func trivialHookPrompt(query string) bool {
	query = strings.TrimSpace(query)
	if utf8.RuneCountInString(query) >= 4 {
		return false
	}
	for _, r := range query {
		if r < utf8.RuneSelf && (r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z') {
			return false
		}
	}
	return true
}
