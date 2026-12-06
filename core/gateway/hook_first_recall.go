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

// firstRecallStore remembers which hook sessions already consumed their
// automatic first-eligible-turn fast recall. It is bounded and TTL-pruned;
// losing an entry only means one more fast recall, never data loss.
type firstRecallStore struct {
	mu      sync.Mutex
	now     func() time.Time
	entries map[sessionPromptKey]time.Time
	order   []sessionPromptKey
}

func (f *firstRecallStore) clock() time.Time {
	if f.now != nil {
		return f.now()
	}
	return time.Now()
}

func (f *firstRecallStore) pruneLocked(now time.Time) {
	f.order = slices.DeleteFunc(f.order, func(key sessionPromptKey) bool {
		at, ok := f.entries[key]
		expired := !ok || now.Sub(at) > firstRecallTTL
		if expired {
			delete(f.entries, key)
		}
		return expired
	})
}

func (f *firstRecallStore) has(agentID, sessionID string) bool {
	key := promptKey(agentID, sessionID)
	if key.agentID == "" || key.sessionID == "" {
		return false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pruneLocked(f.clock())
	_, ok := f.entries[key]
	return ok
}

func (f *firstRecallStore) mark(agentID, sessionID string) {
	key := promptKey(agentID, sessionID)
	if key.agentID == "" || key.sessionID == "" {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	now := f.clock()
	f.pruneLocked(now)
	if f.entries == nil {
		f.entries = make(map[sessionPromptKey]time.Time)
	}
	if _, ok := f.entries[key]; !ok {
		f.order = append(f.order, key)
	}
	f.entries[key] = now
	if len(f.order) > maxFirstRecallSessions {
		delete(f.entries, f.order[0])
		f.order = f.order[1:]
	}
}

func (f *firstRecallStore) clear(agentID, sessionID string) {
	key := promptKey(agentID, sessionID)
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.entries, key)
	if i := slices.Index(f.order, key); i >= 0 {
		f.order = slices.Delete(f.order, i, i+1)
	}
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
