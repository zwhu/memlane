package gateway

import (
	"context"
	"encoding/json"
	"log"
	"maps"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/gateway/tracepolicy"
	"github.com/zwhu/memlane/core/hooks"
	"github.com/zwhu/memlane/kit/agents"
)

// Anchor adoption feedback (C1): after /recall injects memories that name
// repository files, a successful read or edit of one of those files later in
// the same (agent, session, dataset) window is credited once per session to the
// memory's meta_json counters. The tracker is in-memory, bounded and
// TTL-pruned; losing an entry only loses telemetry, never data.
const (
	maxAdoptionSessions = 512
	adoptionSessionTTL  = 12 * time.Hour
	// A memory stays observable until more than adoptionTurnBudget capture_qa
	// turns closed after its (latest) recall; the recall turn's own answer is
	// the first of them.
	adoptionTurnBudget  = 8
	maxAdoptionMemories = 64
	maxAdoptionAnchors  = 32
)

type adoptionMemory struct {
	anchors []string
	turn    int // session QA turn count at the latest registration
	eventID string
	// Per-session credit state: never reset by re-registration, so one session
	// counts at most once toward recall_adopted_sessions/_reads/_edits.
	session, read, edit bool
}

type adoptionSession struct {
	seen     time.Time
	turns    int
	memories map[string]*adoptionMemory
}

type anchorAdoptionTracker struct {
	mu       sync.Mutex
	now      func() time.Time
	sessions map[firstRecallKey]*adoptionSession
	order    []firstRecallKey
}

func (a *anchorAdoptionTracker) clock() time.Time {
	if a.now != nil {
		return a.now()
	}
	return time.Now()
}

func (a *anchorAdoptionTracker) pruneLocked(now time.Time) {
	a.order = slices.DeleteFunc(a.order, func(key firstRecallKey) bool {
		sess, ok := a.sessions[key]
		expired := !ok || now.Sub(sess.seen) > adoptionSessionTTL
		if expired {
			delete(a.sessions, key)
		}
		return expired
	})
}

func (a *anchorAdoptionTracker) lookupLocked(agentID, sessionID, datasetID string) (*adoptionSession, firstRecallKey, bool) {
	key := makeFirstRecallKey(agentID, sessionID, datasetID)
	if key.agentID == "" || key.sessionID == "" || key.datasetID == "" {
		return nil, key, false
	}
	a.pruneLocked(a.clock())
	sess, ok := a.sessions[key]
	return sess, key, ok
}

// register opens (or refreshes) the observation window for recalled memories
// and their repo-relative anchor paths.
func (a *anchorAdoptionTracker) register(agentID, sessionID, datasetID string, anchors map[string][]string) {
	a.registerWithEvent(agentID, sessionID, datasetID, "", anchors)
}

func (a *anchorAdoptionTracker) registerWithEvent(agentID, sessionID, datasetID, eventID string, anchors map[string][]string) {
	if len(anchors) == 0 {
		return
	}
	eventID = strings.TrimSpace(eventID)
	filtered := make(map[string][]string, len(anchors))
	for id, rawPaths := range anchors {
		id = strings.TrimSpace(id)
		if id == "" || len(rawPaths) == 0 {
			continue
		}
		var valid []string
		for _, p := range rawPaths {
			if rel := adoptionRelPath(p, nil); rel != "" && !slices.Contains(valid, rel) {
				valid = append(valid, rel)
				if len(valid) >= maxAdoptionAnchors {
					break
				}
			}
		}
		if len(valid) > 0 {
			filtered[id] = valid
		}
	}
	if len(filtered) == 0 {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	sess, key, ok := a.lookupLocked(agentID, sessionID, datasetID)
	if key.agentID == "" || key.sessionID == "" || key.datasetID == "" {
		return
	}
	now := a.clock()
	if !ok {
		if a.sessions == nil {
			a.sessions = make(map[firstRecallKey]*adoptionSession)
		}
		sess = &adoptionSession{memories: make(map[string]*adoptionMemory)}
		a.sessions[key] = sess
		a.order = append(a.order, key)
	}
	sess.seen = now
	for _, id := range slices.Sorted(maps.Keys(filtered)) {
		paths := filtered[id]
		mem, exists := sess.memories[id]
		if !exists {
			if len(sess.memories) >= maxAdoptionMemories && !sess.evictExpiredLocked() {
				continue
			}
			mem = &adoptionMemory{}
			sess.memories[id] = mem
		}
		mem.anchors, mem.turn = paths, sess.turns
		if eventID != "" {
			mem.eventID = eventID
		}
	}
	for len(a.order) > maxAdoptionSessions {
		delete(a.sessions, a.order[0])
		a.order[0] = firstRecallKey{}
		a.order = a.order[1:]
	}
}

// evictExpiredLocked drops one memory whose window already closed and that
// carries no credit; it reports whether room was made.
func (s *adoptionSession) evictExpiredLocked() bool {
	for id, mem := range s.memories {
		if s.turns-mem.turn > adoptionTurnBudget && !mem.session {
			delete(s.memories, id)
			return true
		}
	}
	return false
}

// tickTurn records one closed capture_qa turn for an already tracked session.
func (a *anchorAdoptionTracker) tickTurn(agentID, sessionID, datasetID string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if sess, _, ok := a.lookupLocked(agentID, sessionID, datasetID); ok {
		sess.turns++
		sess.seen = a.clock()
	}
}

// active reports whether any memory window is still open, so trace parsing is
// skipped for sessions without a recent recall.
func (a *anchorAdoptionTracker) active(agentID, sessionID, datasetID string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	sess, _, ok := a.lookupLocked(agentID, sessionID, datasetID)
	if !ok {
		return false
	}
	for _, mem := range sess.memories {
		if sess.turns-mem.turn <= adoptionTurnBudget {
			return true
		}
	}
	return false
}

// observe marks touched anchors and returns the idempotent per-session credits
// to persist. A read credits the session once; an edit upgrades it once.
func (a *anchorAdoptionTracker) observe(agentID, sessionID, datasetID string, paths []string, edit bool) []domain.AnchorAdoptionInput {
	if len(paths) == 0 {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	sess, key, ok := a.lookupLocked(agentID, sessionID, datasetID)
	if !ok {
		return nil
	}
	now := a.clock()
	sess.seen = now
	var credits []domain.AnchorAdoptionInput
	for id, mem := range sess.memories {
		if sess.turns-mem.turn > adoptionTurnBudget || !mem.touchedBy(paths) {
			continue
		}
		in := domain.AnchorAdoptionInput{
			DatasetID:  key.datasetID,
			DocumentID: id,
			AgentID:    key.agentID,
			EventID:    mem.eventID,
			AdoptedAt:  domain.FormatUTCMicro(now),
		}
		switch {
		case edit && !mem.edit:
			in.AddEdit, mem.edit = true, true
		case !edit && !mem.read && !mem.edit:
			in.AddRead, mem.read = true, true
		default:
			continue
		}
		if !mem.session {
			in.AddSession, mem.session = true, true
		}
		credits = append(credits, in)
	}
	slices.SortFunc(credits, func(x, y domain.AnchorAdoptionInput) int { return strings.Compare(x.DocumentID, y.DocumentID) })
	return credits
}

func (a *anchorAdoptionTracker) clear(agentID, sessionID, datasetID string) {
	key := makeFirstRecallKey(agentID, sessionID, datasetID)
	if key.agentID == "" || key.sessionID == "" || key.datasetID == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.sessions, key)
	if i := slices.Index(a.order, key); i >= 0 {
		a.order = slices.Delete(a.order, i, i+1)
	}
}

func (m *adoptionMemory) touchedBy(paths []string) bool {
	for _, anchor := range m.anchors {
		for _, touched := range paths {
			if anchorPathMatches(anchor, touched) {
				return true
			}
		}
	}
	return false
}

// anchorPathMatches accepts equal repo-relative paths, or a multi-segment
// suffix match when the workspace alias is nested inside (or above) the Git
// root the anchor is relative to. Bare file names never suffix-match.
func anchorPathMatches(anchor, touched string) bool {
	if anchor == touched {
		return true
	}
	if strings.Contains(touched, "/") && strings.HasSuffix(anchor, "/"+touched) {
		return true
	}
	return strings.Contains(anchor, "/") && strings.HasSuffix(touched, "/"+anchor)
}

var recognizedRootAnchorExts = map[string]bool{
	".go": true, ".md": true, ".sql": true, ".json": true, ".toml": true,
	".yaml": true, ".yml": true, ".sh": true, ".ts": true, ".tsx": true,
	".js": true, ".mjs": true, ".html": true, ".css": true, ".txt": true,
	".mod": true, ".sum": true,
}

func anchorTokenLooksLikePath(rel string) bool {
	if !anchorPathPattern.MatchString(rel) {
		return false
	}
	ext := strings.ToLower(path.Ext(rel))
	if !strings.ContainsAny(ext, "abcdefghijklmnopqrstuvwxyz") {
		return false
	}
	return strings.Contains(rel, "/") || recognizedRootAnchorExts[ext]
}

// anchorPathTokens extracts repo-relative path-shaped tokens from free text
// (memory title/snippet or a literal shell command).
func anchorPathTokens(text string, aliases []string) []string {
	var out []string
	for _, token := range strings.FieldsFunc(text, func(r rune) bool {
		return strings.ContainsRune(" \t\r\n\x60\"'()[]{},;!?<>|&=", r)
	}) {
		if rel := adoptionRelPath(token, aliases); rel != "" && anchorTokenLooksLikePath(rel) && !slices.Contains(out, rel) {
			out = append(out, rel)
		}
	}
	return out
}

// adoptionRelPath converts a tool path into a clean slash-separated
// repo-relative path; absolute paths must sit under a project alias.
func adoptionRelPath(raw string, aliases []string) string {
	raw = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(raw), "file://"))
	raw = anchorLineSuffix.ReplaceAllString(strings.TrimSuffix(raw, ":"), "")
	if raw == "" {
		return ""
	}
	var rel string
	if filepath.IsAbs(raw) {
		if len(aliases) == 0 {
			return ""
		}
		home := agents.CurrentUserHomeDir()
		allowedTCC := agents.AllowedTCCFolders(aliases, home)
		if agents.IsUnmanagedTCCPath(raw, home, allowedTCC) {
			return ""
		}
		target := domain.CanonicalWorkspacePath(raw)
		if target == "" {
			return ""
		}
		matchAliases := func(candidate string) string {
			for _, alias := range aliases {
				canonAlias := domain.CanonicalWorkspacePath(alias)
				if canonAlias == "" {
					continue
				}
				r, err := filepath.Rel(canonAlias, candidate)
				if err == nil && r != "." && r != ".." && !strings.HasPrefix(r, ".."+string(filepath.Separator)) {
					return filepath.ToSlash(r)
				}
			}
			return ""
		}
		rel = matchAliases(target)
		if rel == "" {
			if mapped, _, ok := domain.ResolveGitWorktreeMainPathWithTCC(target, home, allowedTCC); ok {
				rel = matchAliases(mapped)
			}
		}
		if rel == "" {
			return ""
		}
	} else {
		rel = strings.TrimPrefix(path.Clean(filepath.ToSlash(raw)), "./")
	}
	if !validAnchorPath(rel) {
		return ""
	}
	return rel
}

var adoptionPathKeys = map[string]bool{
	"path": true, "file_path": true, "filepath": true, "targetfile": true, "target_file": true, "file": true,
	"filename": true, "absolutepath": true, "absolute_path": true, "notebook_path": true, "notebookpath": true,
}

var adoptionPathListKeys = map[string]bool{"paths": true, "file_paths": true, "files": true}

var adoptionEnvelopeKeys = map[string]bool{
	"method_params": true, "tool_input": true, "params": true, "arguments": true, "args": true, "input": true,
}

var adoptionPatchPrefixes = []string{"*** Update File: ", "*** Add File: ", "*** Delete File: ", "*** Move to: "}

// adoptionTouchedPaths returns repo-relative paths named by a tool call, and
// whether the call edited them.
func adoptionTouchedPaths(fields map[string]any, command hooks.TraceCommand, aliases []string) (paths []string, edit bool) {
	edit = adoptionEditTool(tracepolicy.ToolName(fields))
	add := func(raw string) {
		if rel := adoptionRelPath(raw, aliases); rel != "" && !slices.Contains(paths, rel) {
			paths = append(paths, rel)
		}
	}
	patch := func(text string) {
		for line := range strings.SplitSeq(text, "\n") {
			line = strings.TrimSpace(line)
			for _, prefix := range adoptionPatchPrefixes {
				if name, ok := strings.CutPrefix(line, prefix); ok {
					add(name)
					edit = true
				}
			}
		}
	}
	var collect func(layer map[string]any, depth int)
	collect = func(layer map[string]any, depth int) {
		for key, raw := range layer {
			name := strings.ToLower(strings.TrimSpace(key))
			switch value := raw.(type) {
			case string:
				switch {
				case adoptionPathKeys[name]:
					add(value)
				case adoptionEnvelopeKeys[name] && depth == 0:
					var nested map[string]any
					if json.Unmarshal([]byte(value), &nested) == nil {
						collect(nested, depth+1)
					} else {
						patch(value)
					}
				case name == "patch":
					patch(value)
				}
			case []any:
				if adoptionPathListKeys[name] {
					for _, item := range value {
						if text, ok := item.(string); ok {
							add(text)
						}
					}
				}
			case map[string]any:
				if adoptionEnvelopeKeys[name] && depth == 0 {
					collect(value, depth+1)
				}
			}
		}
	}
	collect(fields, 0)
	if !command.Ambiguous && command.Text != "" {
		if strings.Contains(command.Text, "*** Begin Patch") {
			patch(command.Text)
		} else {
			for _, token := range anchorPathTokens(command.Text, aliases) {
				add(token)
			}
		}
	}
	return paths, edit
}

func adoptionEditTool(name string) bool {
	name = strings.ToLower(strings.TrimSpace(name))
	if i := strings.LastIndex(name, "__"); i >= 0 {
		name = name[i+2:]
	}
	if i := strings.LastIndex(name, "."); i >= 0 {
		name = name[i+1:]
	}
	switch name {
	case "edit", "edit_file", "write", "write_file", "write_to_file", "create_file", "delete_file",
		"replace_file_content", "multi_replace_file_content", "multiedit", "multi_edit", "apply_patch",
		"str_replace", "str_replace_editor", "str_replace_based_edit_tool", "search_replace",
		"insert_edit_into_file", "notebookedit", "notebook_edit":
		return true
	}
	return false
}

// adoptionTraceFailed only lets successful or outcome-unknown tool calls
// credit adoption: a failed read of a mistyped path is not a use.
func adoptionTraceFailed(fields map[string]any) bool {
	switch strings.ToLower(strings.TrimSpace(stringField(fields, "status"))) {
	case "error", "failed", "failure", "cancelled", "canceled", "denied", "rejected", "timeout", "timed_out":
		return true
	}
	if hooks.TraceControlFailed(fields) {
		return true
	}
	for _, key := range []string{"event", "event_name", "hook_event_name"} {
		if strings.EqualFold(stringField(fields, key), hooks.PostToolUseFailure) {
			return true
		}
	}
	for _, key := range []string{"method_return_value", "result"} {
		if result, ok := fields[key].(map[string]any); ok && hooks.TraceControlFailed(result) {
			return true
		}
	}
	return false
}

// observeAnchorAdoption credits recalled memories whose anchors this
// normalized trace touched. It runs before trace skip policies (successful
// reads are low-signal for capture, yet they are genuine adoption) and never
// fails the caller: telemetry errors are logged sanitized.
func (s *Server) observeAnchorAdoption(ctx context.Context, agent domain.Agent, p domain.Project, sessionID string, fields map[string]any, command hooks.TraceCommand) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" || p.DatasetID == "" || !s.adoption.active(agent.ID, sessionID, p.DatasetID) || adoptionTraceFailed(fields) {
		return
	}
	paths, edit := adoptionTouchedPaths(fields, command, p.Aliases)
	for _, credit := range s.adoption.observe(agent.ID, sessionID, p.DatasetID, paths, edit) {
		if _, err := s.store.RecordMemoryAnchorAdoption(ctx, credit); err != nil {
			log.Printf("gateway anchor adoption: %s", sanitizeError(err))
		}
	}
}

// registerAnchorAdoption opens adoption windows for recalled distilled
// memories in the session's project datasets. Anchors come from the bound
// code_anchors_json plus path-shaped tokens in the hit text, so freshly
// distilled memories work before the periodic anchor check binds them.
func (s *Server) registerAnchorAdoption(ctx context.Context, agentID, sessionID, eventID string, datasets []string, hits []engine.SearchHit) {
	byDataset := map[string][]engine.SearchHit{}
	for _, hit := range hits {
		if hit.DocumentID == "" || strings.HasPrefix(hit.DocumentID, "rawqa:") || !slices.Contains(datasets, hit.DatasetID) {
			continue
		}
		byDataset[hit.DatasetID] = append(byDataset[hit.DatasetID], hit)
	}
	for dataset, group := range byDataset {
		ids := make([]string, 0, len(group))
		for _, hit := range group {
			ids = append(ids, hit.DocumentID)
		}
		bound := map[string][]string{}
		contents := map[string]string{}
		rawIDs, _ := json.Marshal(ids)
		rows, err := s.store.Reader().QueryContext(ctx, `SELECT id,code_anchors_json,content FROM memories
 WHERE dataset_id=? AND id IN (SELECT value FROM json_each(?))`, dataset, string(rawIDs))
		if err != nil {
			log.Printf("gateway anchor adoption anchors: %s", sanitizeError(err))
		} else {
			for rows.Next() {
				var id, raw, content string
				if rows.Scan(&id, &raw, &content) != nil {
					continue
				}
				contents[id] = content
				var anchors []codeAnchor
				if strings.TrimSpace(raw) != "" && json.Unmarshal([]byte(raw), &anchors) == nil {
					for _, anchor := range anchors {
						if validAnchorPath(anchor.Path) && !slices.Contains(bound[id], anchor.Path) {
							bound[id] = append(bound[id], anchor.Path)
						}
					}
				}
			}
			if err := rows.Err(); err != nil {
				log.Printf("gateway anchor adoption anchors: %s", sanitizeError(err))
			}
			rows.Close()
		}
		register := map[string][]string{}
		for _, hit := range group {
			paths := bound[hit.DocumentID]
			text := hit.Title + "\n" + hit.Snippet
			if full, ok := contents[hit.DocumentID]; ok && full != "" {
				text = hit.Title + "\n" + full
			}
			for _, token := range anchorPathTokens(text, nil) {
				if !slices.Contains(paths, token) {
					paths = append(paths, token)
				}
			}
			if len(paths) > 0 {
				register[hit.DocumentID] = paths[:min(len(paths), maxAdoptionAnchors)]
			}
		}
		s.adoption.registerWithEvent(agentID, sessionID, dataset, eventID, register)
	}
}
