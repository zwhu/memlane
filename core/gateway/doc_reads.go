package gateway

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/hooks"
)

const (
	docReadsDiskTTL        = 30 * time.Second
	docReadsGitTimeout     = 2 * time.Second
	docReadsWalkTimeout    = 1 * time.Second
	docReadsMaxWalkEntries = 5000
	docReadsFlightTimeout  = 10 * time.Second
	docReadsDailyBuckets   = 91 // index 0 = today-90d, index 90 = today
)

type docReadItem struct {
	Path                     string `json:"path"`
	RootSessionCount         int    `json:"root_session_count"`
	TopLevelSessionCount     int    `json:"top_level_session_count"`
	SubagentSessionCount     int    `json:"subagent_session_count"`
	EarlyTurnCount           int    `json:"early_turn_count"`
	LateOrPostErrorTurnCount int    `json:"late_or_post_error_turn_count"`
	LastReadAt               string `json:"last_read_at,omitempty"`
	ExistsOnDisk             bool   `json:"exists_on_disk"`
	DailySessions            []int  `json:"daily_sessions"`
	Sessions30d              int    `json:"sessions_30d"`
	Sessions90d              int    `json:"sessions_90d"`
	LastReadAt30d            string `json:"last_read_at_30d,omitempty"`
	LastReadAt90d            string `json:"last_read_at_90d,omitempty"`
}

type docReadsResponse struct {
	ProjectID                        string        `json:"project_id"`
	DatasetID                        string        `json:"dataset_id"`
	DiskTruncated                    bool          `json:"disk_truncated"`
	LegacyWatermarksWithoutReadPaths int           `json:"legacy_watermarks_without_read_paths,omitempty"`
	TodayDate                        string        `json:"today_date"`
	ActiveSessions30d                int           `json:"active_sessions_30d"`
	ActiveSessions90d                int           `json:"active_sessions_90d"`
	Items                            []docReadItem `json:"items"`
}

type docReadSessionItem struct {
	ID              string `json:"id"`
	DatasetID       string `json:"dataset_id"`
	SessionID       string `json:"session_id"`
	AgentID         string `json:"agent_id"`
	UserID          string `json:"user_id"`
	Agent           string `json:"agent"`
	Title           string `json:"title"`
	IsSubagent      bool   `json:"is_subagent"`
	ParentSessionID string `json:"parent_session_id"`
	ReadTurns       []int  `json:"read_turns"`
	ViaSubagent     bool   `json:"via_subagent"`
	LastReadAt      string `json:"last_read_at"`
}

type docReadSessionsResponse struct {
	Path       string               `json:"path"`
	Total      int                  `json:"total"`
	NextCursor string               `json:"next_cursor,omitempty"`
	Items      []docReadSessionItem `json:"items"`
}

type docReadsCacheEntry struct {
	gen       uint64
	expiresAt time.Time
	resp      docReadsResponse
}

type docReadsFlight struct {
	gen  uint64
	done chan struct{}
	resp docReadsResponse
	err  error
}

type cachedAliasesEntry struct {
	raw   []string
	canon []string
}

type cachedProjectDocsEntry struct {
	gen          uint64
	expiresAt    time.Time
	canonicalMap map[string]string
	onDisk       map[string]bool
	truncated    bool
}

type docReadsManager struct {
	mu       sync.Mutex
	now      func() time.Time
	gens     map[string]uint64
	cache    map[string]docReadsCacheEntry
	inflight map[string]*docReadsFlight
	aliases  map[string]cachedAliasesEntry
	diskDocs map[string]cachedProjectDocsEntry
}

func (m *docReadsManager) clock() time.Time {
	if m.now != nil {
		return m.now()
	}
	return time.Now()
}

func (m *docReadsManager) bump(datasetID string) {
	datasetID = strings.TrimSpace(datasetID)
	if datasetID == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.gens == nil {
		m.gens = make(map[string]uint64)
	}
	m.gens[datasetID]++
	prefix := datasetID + "|"
	for k := range m.cache {
		if k == datasetID || strings.HasPrefix(k, prefix) {
			delete(m.cache, k)
		}
	}
	for k := range m.inflight {
		if k == datasetID || strings.HasPrefix(k, prefix) {
			delete(m.inflight, k)
		}
	}
	delete(m.aliases, datasetID)
	delete(m.diskDocs, datasetID)
}

func (m *docReadsManager) projectDocs(ctx context.Context, datasetID string, aliases []string) (map[string]string, map[string]bool, bool) {
	if ctx.Err() != nil {
		return map[string]string{}, map[string]bool{}, false
	}
	now := m.clock()
	m.mu.Lock()
	curGen := m.gens[datasetID]
	if entry, ok := m.diskDocs[datasetID]; ok && entry.gen == curGen && now.Before(entry.expiresAt) {
		canon, onDisk, trunc := entry.canonicalMap, entry.onDisk, entry.truncated
		m.mu.Unlock()
		return canon, onDisk, trunc
	}
	m.mu.Unlock()

	enumCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), docReadsFlightTimeout)
	defer cancel()
	canon, onDisk, trunc := enumerateProjectDocsForAliases(enumCtx, aliases)
	m.mu.Lock()
	if enumCtx.Err() == nil && m.gens[datasetID] == curGen {
		if m.diskDocs == nil {
			m.diskDocs = make(map[string]cachedProjectDocsEntry)
		}
		m.diskDocs[datasetID] = cachedProjectDocsEntry{
			gen:          curGen,
			expiresAt:    m.clock().Add(docReadsDiskTTL),
			canonicalMap: canon,
			onDisk:       onDisk,
			truncated:    trunc,
		}
	}
	m.mu.Unlock()
	return canon, onDisk, trunc
}

func (m *docReadsManager) canonicalAliases(datasetID string, rawAliases []string) []string {
	datasetID = strings.TrimSpace(datasetID)
	if datasetID == "" {
		return domain.CanonicalProjectAliases(rawAliases)
	}
	m.mu.Lock()
	if entry, ok := m.aliases[datasetID]; ok && slices.Equal(entry.raw, rawAliases) {
		out := entry.canon
		m.mu.Unlock()
		return out
	}
	m.mu.Unlock()

	canon := domain.CanonicalProjectAliases(rawAliases)
	m.mu.Lock()
	if m.aliases == nil {
		m.aliases = make(map[string]cachedAliasesEntry)
	}
	m.aliases[datasetID] = cachedAliasesEntry{
		raw:   slices.Clone(rawAliases),
		canon: canon,
	}
	m.mu.Unlock()
	return canon
}

func (m *docReadsManager) get(ctx context.Context, datasetID string, compute func(context.Context) (docReadsResponse, error)) (docReadsResponse, error) {
	return m.getKeyed(ctx, datasetID, datasetID, compute)
}

func (m *docReadsManager) getKeyed(ctx context.Context, datasetID, cacheKey string, compute func(context.Context) (docReadsResponse, error)) (docReadsResponse, error) {
	if ctx.Err() != nil {
		return docReadsResponse{}, ctx.Err()
	}
	now := m.clock()
	m.mu.Lock()
	curGen := m.gens[datasetID]
	if entry, ok := m.cache[cacheKey]; ok && entry.gen == curGen && now.Before(entry.expiresAt) {
		resp := entry.resp
		m.mu.Unlock()
		return resp, nil
	}
	flight := m.inflight[cacheKey]
	if flight == nil || flight.gen != curGen {
		flight = &docReadsFlight{gen: curGen, done: make(chan struct{})}
		if m.inflight == nil {
			m.inflight = make(map[string]*docReadsFlight)
		}
		m.inflight[cacheKey] = flight
		startGen := curGen
		flightCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), docReadsFlightTimeout)
		go func() {
			defer cancel()
			var resp docReadsResponse
			var err error
			defer func() {
				if r := recover(); r != nil {
					err = fmt.Errorf("doc-reads compute panic: %v", r)
				}
				m.mu.Lock()
				flight.resp, flight.err = resp, err
				if err == nil && m.gens[datasetID] == startGen {
					if m.cache == nil {
						m.cache = make(map[string]docReadsCacheEntry)
					}
					m.cache[cacheKey] = docReadsCacheEntry{
						gen:       startGen,
						expiresAt: m.clock().Add(docReadsDiskTTL),
						resp:      resp,
					}
				}
				if m.inflight[cacheKey] == flight {
					delete(m.inflight, cacheKey)
				}
				close(flight.done)
				m.mu.Unlock()
			}()
			resp, err = compute(flightCtx)
		}()
	}
	m.mu.Unlock()

	select {
	case <-flight.done:
		return flight.resp, flight.err
	case <-ctx.Done():
		return docReadsResponse{}, ctx.Err()
	}
}

// BumpDocReadsGen invalidates cached doc-reads aggregations and alias mappings
// for datasetID. Called on every live write, dedup enrichment, trailing flush,
// archive erase, backfill, or project alias/unbind mutation.
func (s *Server) BumpDocReadsGen(datasetID string) {
	s.docReads.bump(datasetID)
}

func (s *Server) cachedProjectAliases(p domain.Project) []string {
	return s.docReads.canonicalAliases(p.DatasetID, p.Aliases)
}

func parseClientTimezone(q url.Values, now time.Time) (*time.Location, string, error) {
	if raw := strings.TrimSpace(q.Get("tz_offset_min")); raw != "" {
		mins, err := strconv.Atoi(raw)
		if err != nil || mins < -840 || mins > 840 {
			return nil, "", domain.ErrInvalidArgument
		}
		return time.FixedZone("client", mins*60), strconv.Itoa(mins), nil
	}
	_, offsetSec := now.In(time.Local).Zone()
	return time.Local, "local:" + strconv.Itoa(offsetSec/60), nil
}

func parseGatewayEventTime(raw string) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, false
	}
	for _, layout := range []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02T15:04:05.000000Z",
		"2006-01-02 15:04:05",
	} {
		if ts, err := time.Parse(layout, raw); err == nil {
			return ts, true
		}
	}
	return time.Time{}, false
}

// calendarDayDiff computes the exact integer calendar day difference
// (todayLocal - evLocal) using UTC midnight timestamps so DST 23h/25h days
// never cause off-by-one bucket shifts.
func calendarDayDiff(todayLocal, evLocal time.Time) int {
	tUTC := time.Date(todayLocal.Year(), todayLocal.Month(), todayLocal.Day(), 0, 0, 0, 0, time.UTC)
	eUTC := time.Date(evLocal.Year(), evLocal.Month(), evLocal.Day(), 0, 0, 0, 0, time.UTC)
	return int((tUTC.Unix() - eUTC.Unix()) / 86400)
}

func (s *Server) projectDocReads(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	s.ensureTraceReadPathsBackfill(ctx)
	p, err := s.archiveProject(ctx, r.PathValue("id"), "")
	if writeDomainError(w, err) {
		return
	}
	now := s.docReads.clock()
	loc, tzKey, err := parseClientTimezone(r.URL.Query(), now)
	if writeDomainError(w, err) {
		return
	}
	todayLocal := now.In(loc)
	todayDate := todayLocal.Format(time.DateOnly)
	cacheKey := p.DatasetID + "|tz=" + tzKey + "|day=" + todayDate
	resp, err := s.docReads.getKeyed(ctx, p.DatasetID, cacheKey, func(runCtx context.Context) (docReadsResponse, error) {
		return s.computeProjectDocReads(runCtx, p, loc, todayLocal)
	})
	if writeDomainError(w, err) {
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func isProjectDocPath(rel string) bool {
	rel = strings.TrimPrefix(strings.TrimSpace(filepath.ToSlash(rel)), "./")
	if rel == "" || strings.HasPrefix(rel, "/") || strings.Contains(rel, "..") || hooks.IsSensitiveCapturePath(rel) {
		return false
	}
	lower := strings.ToLower(rel)
	if lower == "docs/process" || strings.HasPrefix(lower, "docs/process/") || strings.Contains(lower, "/docs/process/") {
		return false
	}
	if strings.HasSuffix(lower, ".md") || strings.HasSuffix(lower, ".mdx") {
		return true
	}
	switch strings.ToLower(path.Base(lower)) {
	case "agents.md", "claude.md", "context.md", "skill.md":
		return true
	}
	return false
}

func enumerateProjectDocs(ctx context.Context, rootPath string) (canonicalMap map[string]string, onDisk map[string]bool, truncated bool) {
	return enumerateProjectDocsForAliases(ctx, []string{rootPath})
}

func enumerateProjectDocsForAliases(ctx context.Context, aliases []string) (canonicalMap map[string]string, onDisk map[string]bool, truncated bool) {
	canonicalMap = make(map[string]string)
	onDisk = make(map[string]bool)
	seenRoots := make(map[string]struct{}, len(aliases))
	for _, rawRoot := range aliases {
		rootPath := strings.TrimSpace(rawRoot)
		if rootPath == "" {
			continue
		}
		if _, dup := seenRoots[rootPath]; dup {
			continue
		}
		seenRoots[rootPath] = struct{}{}
		info, err := os.Stat(rootPath)
		if err != nil || !info.IsDir() {
			continue
		}
		if gitPaths, ok := gitListProjectDocs(ctx, rootPath); ok {
			for _, p := range gitPaths {
				if !isProjectDocPath(p) {
					continue
				}
				lower := strings.ToLower(p)
				if _, exists := canonicalMap[lower]; !exists {
					canonicalMap[lower] = p
				}
				onDisk[p] = true
			}
			continue
		}
		walkCanon, walkDisk, walkTrunc := walkProjectDocsBounded(ctx, rootPath)
		if walkTrunc {
			truncated = true
		}
		for k, v := range walkCanon {
			if _, exists := canonicalMap[k]; !exists {
				canonicalMap[k] = v
			}
		}
		for p := range walkDisk {
			onDisk[p] = true
		}
	}
	return canonicalMap, onDisk, truncated
}

func gitListProjectDocs(ctx context.Context, rootPath string) ([]string, bool) {
	gitCtx, cancel := context.WithTimeout(ctx, docReadsGitTimeout)
	defer cancel()
	cmd := exec.CommandContext(gitCtx, "git", "--no-replace-objects", "-C", rootPath, "ls-files", "-z", "--cached", "--others", "--exclude-standard")
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GIT_") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	out, err := cmd.Output()
	if err != nil {
		return nil, false
	}
	seen := make(map[string]struct{})
	var paths []string
	for _, raw := range bytes.Split(out, []byte{0}) {
		if len(raw) == 0 {
			continue
		}
		p := filepath.ToSlash(string(raw))
		if !isProjectDocPath(p) {
			continue
		}
		if _, dup := seen[p]; dup {
			continue
		}
		info, statErr := os.Lstat(filepath.Join(rootPath, filepath.FromSlash(p)))
		if statErr != nil || info.IsDir() || info.Mode()&fs.ModeSymlink != 0 {
			continue
		}
		seen[p] = struct{}{}
		paths = append(paths, p)
	}
	return paths, true
}

var docWalkSkippedDirs = map[string]bool{
	".git": true, "node_modules": true, ".venv": true, "venv": true,
	"pods": true, "deriveddata": true, "build": true, "dist": true,
	"target": true, ".cache": true, ".local": true, "vendor": true,
}

func walkProjectDocsBounded(ctx context.Context, rootPath string) (canonicalMap map[string]string, onDisk map[string]bool, truncated bool) {
	canonicalMap = make(map[string]string)
	onDisk = make(map[string]bool)
	walkCtx, cancel := context.WithTimeout(ctx, docReadsWalkTimeout)
	defer cancel()

	visited := 0
	var walkDir func(absDir, relPrefix string)
	walkDir = func(absDir, relPrefix string) {
		if truncated || walkCtx.Err() != nil {
			truncated = true
			return
		}
		entries, err := os.ReadDir(absDir)
		if err != nil {
			return
		}
		for _, entry := range entries {
			if walkCtx.Err() != nil {
				truncated = true
				return
			}
			visited++
			if visited > docReadsMaxWalkEntries {
				truncated = true
				return
			}
			// Never follow symlinks (O_NOFOLLOW discipline).
			if entry.Type()&fs.ModeSymlink != 0 {
				continue
			}
			name := entry.Name()
			rel := name
			if relPrefix != "" {
				rel = relPrefix + "/" + name
			}
			if entry.IsDir() {
				lowerRel := strings.ToLower(rel)
				if docWalkSkippedDirs[strings.ToLower(name)] || lowerRel == "docs/process" || strings.HasSuffix(lowerRel, "/docs/process") {
					continue
				}
				walkDir(filepath.Join(absDir, name), rel)
				continue
			}
			if isProjectDocPath(rel) {
				lower := strings.ToLower(rel)
				if _, exists := canonicalMap[lower]; !exists {
					canonicalMap[lower] = rel
				}
				onDisk[rel] = true
			}
		}
	}
	walkDir(rootPath, "")
	return canonicalMap, onDisk, truncated
}

func (s *Server) projectDocAliases(p domain.Project) []string {
	aliases := s.cachedProjectAliases(p)
	if len(aliases) == 0 {
		aliases = p.Aliases
	}
	return aliases
}

func eventTimeAfter(candidate, current string) bool {
	if candidate == "" {
		return false
	}
	if current == "" {
		return true
	}
	cTS, cOK := parseGatewayEventTime(candidate)
	curTS, curOK := parseGatewayEventTime(current)
	if cOK && curOK {
		if !cTS.Equal(curTS) {
			return cTS.After(curTS)
		}
	}
	return candidate > current
}

func compareEventTimeDesc(a, b string) int {
	aTS, aOK := parseGatewayEventTime(a)
	bTS, bOK := parseGatewayEventTime(b)
	if aOK && bOK {
		if aTS.After(bTS) {
			return -1
		}
		if bTS.After(aTS) {
			return 1
		}
	}
	return cmp.Compare(b, a)
}

// resolveOpenableDocReadSession enforces a single shared session-attribution
// contract between L1 (doc-reads) and L2 (doc-reads/sessions):
//  1. If the message's own sessions row exists: skip if deleted or codex_title,
//     otherwise attribute to s.session_id.
//  2. Else if an archive_parent_id sessions row exists: skip if deleted or
//     codex_title, otherwise attribute to its root_session_id (viaParent=true).
//  3. Otherwise no openable sessions row exists -> skip.
func resolveOpenableDocReadSession(
	sExists int, sStatus, sAuxKind, sID string,
	psExists int, psStatus, psAuxKind, psID, psRootID string,
) (targetSessionID string, viaParent bool, ok bool) {
	if sExists != 0 {
		if sStatus == "deleted" || sAuxKind == "codex_title" {
			return "", false, false
		}
		return sID, false, true
	}
	if psExists != 0 {
		if psStatus == "deleted" || psAuxKind == "codex_title" {
			return "", false, false
		}
		return cmp.Or(psRootID, psID), true, true
	}
	return "", false, false
}

func cleanDocReadSessionTitle(rawTitle, sessionID, agentName string, isSubagent, hostNamed bool) string {
	title := strings.TrimSpace(rawTitle)
	if !hostNamed && title != "" {
		title = engine.UnwrapQAPrompt(title)
		title = strings.Join(strings.Fields(title), " ")
		title = truncateRunes(title, 64)
	}
	if title == "" || title == strings.TrimSpace(sessionID) {
		prefix := docReadAgentDisplayName(agentName)
		if isSubagent {
			return prefix + " 子会话"
		}
		return prefix + " 会话"
	}
	return title
}

func docReadAgentDisplayName(agentName string) string {
	switch strings.ToLower(strings.TrimSpace(agentName)) {
	case "codex":
		return "Codex"
	case "claude", "claude-code", "claude_code":
		return "Claude Code"
	case "antigravity":
		return "Antigravity"
	case "pi":
		return "Pi"
	case "trae-cli", "traex":
		return "TraeX"
	case "trae-ide", "trae":
		return "Trae IDE"
	default:
		if trimmed := strings.TrimSpace(agentName); trimmed != "" {
			return trimmed
		}
		return "Agent"
	}
}

func (s *Server) computeProjectDocReads(ctx context.Context, p domain.Project, loc *time.Location, todayLocal time.Time) (docReadsResponse, error) {
	canonicalMap, onDisk, diskTruncated := s.docReads.projectDocs(ctx, p.DatasetID, s.projectDocAliases(p))

	type docAgg struct {
		path                     string
		rootSessions             map[string]struct{}
		topLevelSessions         map[string]struct{}
		subagentSessions         map[string]struct{}
		earlyTurnCount           int
		lateOrPostErrorTurnCount int
		lastReadAt               string
		dailySets                [docReadsDailyBuckets]map[string]struct{}
		sessions30d              map[string]struct{}
		sessions90d              map[string]struct{}
		lastReadAt30d            string
		lastReadAt90d            string
	}
	aggs := make(map[string]*docAgg, len(onDisk))
	getAgg := func(rawPath string) *docAgg {
		rawPath = strings.TrimPrefix(strings.TrimSpace(filepath.ToSlash(rawPath)), "./")
		if rawPath == "" {
			return nil
		}
		canonical := rawPath
		if mapped, ok := canonicalMap[strings.ToLower(rawPath)]; ok {
			canonical = mapped
		}
		if !isProjectDocPath(canonical) {
			return nil
		}
		agg, ok := aggs[canonical]
		if !ok {
			agg = &docAgg{
				path:             canonical,
				rootSessions:     make(map[string]struct{}),
				topLevelSessions: make(map[string]struct{}),
				subagentSessions: make(map[string]struct{}),
				sessions30d:      make(map[string]struct{}),
				sessions90d:      make(map[string]struct{}),
			}
			aggs[canonical] = agg
		}
		return agg
	}

	for diskPath := range onDisk {
		_ = getAgg(diskPath)
	}

	activeSessions30d := make(map[string]struct{})
	activeSessions90d := make(map[string]struct{})
	var legacyWatermarks int

	err := snapshot(ctx, s.store, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM ops_records
			WHERE scope_id=? AND kind='legacy_history' AND subject_id LIKE 'watermark:%'
			AND coalesce(json_extract(payload_json,'$.tombstoned'),0)=0
			AND coalesce(json_extract(payload_json,'$.read_paths_ver'),0)<?`,
			p.DatasetID, domain.HistoryReadPathsVersion).Scan(&legacyWatermarks); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT m.session_id, m.agent_id, m.user_id, m.kind, m.event_at,
			coalesce(json_extract(m.meta_json,'$.read_paths'),'[]'),
			coalesce(json_extract(m.meta_json,'$.post_error_read_paths'),'[]'),
			coalesce(json_extract(m.meta_json,'$.subagent_read_paths'),'[]'),
			CASE WHEN s.session_id IS NOT NULL THEN 1 ELSE 0 END AS s_exists,
			coalesce(s.status,''), coalesce(s.auxiliary_kind,''),
			coalesce(nullif(s.root_session_id,''), m.session_id),
			coalesce(s.is_top_level, 1),
			CASE WHEN ps.session_id IS NOT NULL THEN 1 ELSE 0 END AS ps_exists,
			coalesce(ps.status,''), coalesce(ps.auxiliary_kind,''),
			coalesce(ps.session_id,''), coalesce(nullif(ps.root_session_id,''), coalesce(ps.session_id,'')),
			CASE WHEN m.kind='capture_qa' THEN EXISTS(
				SELECT 1 FROM messages m2
				WHERE m2.dataset_id=m.dataset_id AND m2.session_id=m.session_id
				  AND m2.agent_id=m.agent_id AND m2.user_id=m.user_id
				  AND m2.archive_state='available' AND m2.kind='capture_qa'
				  AND (m2.event_at < m.event_at OR (m2.event_at = m.event_at AND m2.row_id < m.row_id))
			) ELSE 0 END AS is_later_turn
		FROM messages m
		LEFT JOIN sessions s
		  ON s.dataset_id=m.dataset_id AND s.session_id=m.session_id
		 AND s.agent_id=m.agent_id AND s.user_id=m.user_id
		LEFT JOIN sessions ps
		  ON ps.dataset_id=m.dataset_id
		 AND ps.session_id=coalesce(json_extract(m.meta_json,'$.archive_parent_id'),'')
		 AND ps.agent_id=m.agent_id AND ps.user_id=m.user_id
		WHERE m.dataset_id=? AND m.archive_state='available'
		  AND (json_array_length(m.meta_json,'$.read_paths')>0
		    OR json_array_length(m.meta_json,'$.post_error_read_paths')>0
		    OR json_array_length(m.meta_json,'$.subagent_read_paths')>0)`, p.DatasetID)
		if err != nil {
			return err
		}
		defer rows.Close()

		for rows.Next() {
			var sessionID, agentID, userID, kind, eventAt, readJSON, postErrJSON, subJSON string
			var sExists, isTopLevel, psExists, isLaterTurn int
			var sStatus, sAuxKind, rootSessionID, psStatus, psAuxKind, psID, psRootID string
			if err := rows.Scan(
				&sessionID, &agentID, &userID, &kind, &eventAt, &readJSON, &postErrJSON, &subJSON,
				&sExists, &sStatus, &sAuxKind, &rootSessionID, &isTopLevel,
				&psExists, &psStatus, &psAuxKind, &psID, &psRootID, &isLaterTurn,
			); err != nil {
				return err
			}
			targetSessionID, viaParent, ok := resolveOpenableDocReadSession(
				sExists, sStatus, sAuxKind, sessionID,
				psExists, psStatus, psAuxKind, psID, psRootID,
			)
			if !ok {
				continue
			}
			openableSessKey := targetSessionID + "\x00" + agentID + "\x00" + userID
			effectiveRoot := rootSessionID
			if viaParent {
				effectiveRoot = targetSessionID
			}
			rootKey := effectiveRoot + "\x00" + agentID + "\x00" + userID
			sessKey := targetSessionID + "\x00" + agentID + "\x00" + userID

			daysAgo := -1
			if evTime, ok := parseGatewayEventTime(eventAt); ok {
				daysAgo = calendarDayDiff(todayLocal, evTime.In(loc))
			}
			recordWindowHit := func(agg *docAgg) {
				if daysAgo < 0 || daysAgo >= docReadsDailyBuckets {
					return
				}
				bucket := (docReadsDailyBuckets - 1) - daysAgo
				if agg.dailySets[bucket] == nil {
					agg.dailySets[bucket] = make(map[string]struct{})
				}
				agg.dailySets[bucket][openableSessKey] = struct{}{}
				agg.sessions90d[openableSessKey] = struct{}{}
				activeSessions90d[openableSessKey] = struct{}{}
				if eventTimeAfter(eventAt, agg.lastReadAt90d) {
					agg.lastReadAt90d = eventAt
				}
				if daysAgo < 30 {
					agg.sessions30d[openableSessKey] = struct{}{}
					activeSessions30d[openableSessKey] = struct{}{}
					if eventTimeAfter(eventAt, agg.lastReadAt30d) {
						agg.lastReadAt30d = eventAt
					}
				}
			}

			var readPaths, postErrPaths, subPaths []string
			_ = json.Unmarshal([]byte(readJSON), &readPaths)
			_ = json.Unmarshal([]byte(postErrJSON), &postErrPaths)
			_ = json.Unmarshal([]byte(subJSON), &subPaths)

			postErrSet := make(map[string]struct{}, len(postErrPaths))
			for _, pe := range postErrPaths {
				pe = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(filepath.ToSlash(pe)), "./"))
				if pe != "" {
					postErrSet[pe] = struct{}{}
				}
			}

			seenTurnPath := make(map[string]struct{}, len(readPaths))
			for _, rp := range readPaths {
				agg := getAgg(rp)
				if agg == nil {
					continue
				}
				if _, dup := seenTurnPath[agg.path]; dup {
					continue
				}
				seenTurnPath[agg.path] = struct{}{}
				agg.rootSessions[rootKey] = struct{}{}
				if !viaParent && isTopLevel != 0 {
					agg.topLevelSessions[sessKey] = struct{}{}
				} else {
					agg.subagentSessions[sessKey] = struct{}{}
				}
				if kind == "capture_qa" && !viaParent {
					_, isPostErr := postErrSet[strings.ToLower(agg.path)]
					if isLaterTurn == 0 && !isPostErr {
						agg.earlyTurnCount++
					} else {
						agg.lateOrPostErrorTurnCount++
					}
				}
				if eventTimeAfter(eventAt, agg.lastReadAt) {
					agg.lastReadAt = eventAt
				}
				recordWindowHit(agg)
			}

			for _, sp := range subPaths {
				agg := getAgg(sp)
				if agg == nil {
					continue
				}
				agg.rootSessions[rootKey] = struct{}{}
				agg.subagentSessions["sub:"+sessKey] = struct{}{}
				if eventTimeAfter(eventAt, agg.lastReadAt) {
					agg.lastReadAt = eventAt
				}
				recordWindowHit(agg)
			}
		}
		return rows.Err()
	})
	if err != nil {
		return docReadsResponse{}, err
	}

	items := make([]docReadItem, 0, len(aggs))
	for _, agg := range aggs {
		daily := make([]int, docReadsDailyBuckets)
		for i := range docReadsDailyBuckets {
			daily[i] = len(agg.dailySets[i])
		}
		items = append(items, docReadItem{
			Path:                     agg.path,
			RootSessionCount:         len(agg.rootSessions),
			TopLevelSessionCount:     len(agg.topLevelSessions),
			SubagentSessionCount:     len(agg.subagentSessions),
			EarlyTurnCount:           agg.earlyTurnCount,
			LateOrPostErrorTurnCount: agg.lateOrPostErrorTurnCount,
			LastReadAt:               agg.lastReadAt,
			ExistsOnDisk:             onDisk[agg.path],
			DailySessions:            daily,
			Sessions30d:              len(agg.sessions30d),
			Sessions90d:              len(agg.sessions90d),
			LastReadAt30d:            agg.lastReadAt30d,
			LastReadAt90d:            agg.lastReadAt90d,
		})
	}
	slices.SortFunc(items, func(a, b docReadItem) int {
		if c := cmp.Compare(b.Sessions30d, a.Sessions30d); c != 0 {
			return c
		}
		if c := cmp.Compare(b.Sessions90d, a.Sessions90d); c != 0 {
			return c
		}
		if c := cmp.Compare(b.RootSessionCount, a.RootSessionCount); c != 0 {
			return c
		}
		if c := compareEventTimeDesc(a.LastReadAt, b.LastReadAt); c != 0 {
			return c
		}
		return cmp.Compare(a.Path, b.Path)
	})
	return docReadsResponse{
		ProjectID:                        p.ID,
		DatasetID:                        p.DatasetID,
		DiskTruncated:                    diskTruncated,
		LegacyWatermarksWithoutReadPaths: legacyWatermarks,
		TodayDate:                        todayLocal.Format(time.DateOnly),
		ActiveSessions30d:                len(activeSessions30d),
		ActiveSessions90d:                len(activeSessions90d),
		Items:                            items,
	}, nil
}

func parseDateBound(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	ts, err := time.Parse(time.DateOnly, raw)
	if err != nil {
		return "", domain.ErrInvalidArgument
	}
	return ts.Format(time.DateOnly), nil
}

func (s *Server) projectDocReadSessions(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	s.ensureTraceReadPathsBackfill(ctx)
	p, err := s.archiveProject(ctx, r.PathValue("id"), "")
	if writeDomainError(w, err) {
		return
	}
	q := r.URL.Query()
	reqPath := strings.TrimPrefix(strings.TrimSpace(filepath.ToSlash(q.Get("path"))), "./")
	if !isProjectDocPath(reqPath) {
		writeDomainError(w, domain.ErrInvalidArgument)
		return
	}
	fromDate, err := parseDateBound(q.Get("from"))
	if writeDomainError(w, err) {
		return
	}
	toDate, err := parseDateBound(q.Get("to"))
	if writeDomainError(w, err) {
		return
	}
	if fromDate != "" && toDate != "" && fromDate > toDate {
		writeDomainError(w, domain.ErrInvalidArgument)
		return
	}
	loc, _, err := parseClientTimezone(q, s.docReads.clock())
	if writeDomainError(w, err) {
		return
	}
	limit := parseLimit(q.Get("limit"), 30, 100)
	offset := 0
	if rawCursor := strings.TrimSpace(q.Get("cursor")); rawCursor != "" {
		parsed, parseErr := strconv.Atoi(rawCursor)
		if parseErr != nil || parsed < 0 {
			writeDomainError(w, domain.ErrInvalidArgument)
			return
		}
		offset = parsed
	}

	canonicalMap, _, _ := s.docReads.projectDocs(ctx, p.DatasetID, s.projectDocAliases(p))
	targetLower := strings.ToLower(reqPath)
	displayPath := reqPath
	if mapped, ok := canonicalMap[targetLower]; ok {
		displayPath = mapped
	}

	type sessionKey struct {
		sessionID, agentID, userID string
	}
	type sessionHit struct {
		key             sessionKey
		hitQARowIDs     map[int64]struct{}
		hitViaSubagent  bool
		lastReadAt      string
		archiveTitle    string
		isSubagent      bool
		parentSessionID string
	}
	hitsByKey := make(map[sessionKey]*sessionHit)

	err = snapshot(ctx, s.store, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT m.row_id, m.session_id, m.agent_id, m.user_id, m.kind, m.event_at,
			coalesce(json_extract(m.meta_json,'$.read_paths'),'[]'),
			coalesce(json_extract(m.meta_json,'$.subagent_read_paths'),'[]'),
			CASE WHEN s.session_id IS NOT NULL THEN 1 ELSE 0 END AS s_exists,
			coalesce(s.status,''), coalesce(s.auxiliary_kind,''),
			CASE WHEN ps.session_id IS NOT NULL THEN 1 ELSE 0 END AS ps_exists,
			coalesce(ps.status,''), coalesce(ps.auxiliary_kind,''),
			coalesce(ps.session_id,''), coalesce(nullif(ps.root_session_id,''), coalesce(ps.session_id,''))
		FROM messages m
		LEFT JOIN sessions s
		  ON s.dataset_id=m.dataset_id AND s.session_id=m.session_id
		 AND s.agent_id=m.agent_id AND s.user_id=m.user_id
		LEFT JOIN sessions ps
		  ON ps.dataset_id=m.dataset_id
		 AND ps.session_id=coalesce(json_extract(m.meta_json,'$.archive_parent_id'),'')
		 AND ps.agent_id=m.agent_id AND ps.user_id=m.user_id
		WHERE m.dataset_id=? AND m.archive_state='available'
		  AND (json_array_length(m.meta_json,'$.read_paths')>0
		    OR json_array_length(m.meta_json,'$.subagent_read_paths')>0)
		ORDER BY m.event_at ASC, m.row_id ASC`, p.DatasetID)
		if err != nil {
			return err
		}
		defer rows.Close()

		for rows.Next() {
			var rowID int64
			var sessionID, agentID, userID, kind, eventAt, readJSON, subJSON string
			var sExists, psExists int
			var sStatus, sAuxKind, psStatus, psAuxKind, psID, psRootID string
			if err := rows.Scan(
				&rowID, &sessionID, &agentID, &userID, &kind, &eventAt, &readJSON, &subJSON,
				&sExists, &sStatus, &sAuxKind, &psExists, &psStatus, &psAuxKind, &psID, &psRootID,
			); err != nil {
				return err
			}
			targetSessionID, viaParent, ok := resolveOpenableDocReadSession(
				sExists, sStatus, sAuxKind, sessionID,
				psExists, psStatus, psAuxKind, psID, psRootID,
			)
			if !ok {
				continue
			}
			if fromDate != "" || toDate != "" {
				evTime, ok := parseGatewayEventTime(eventAt)
				if !ok {
					continue
				}
				evDate := evTime.In(loc).Format(time.DateOnly)
				if fromDate != "" && evDate < fromDate {
					continue
				}
				if toDate != "" && evDate > toDate {
					continue
				}
			}

			var readPaths, subPaths []string
			_ = json.Unmarshal([]byte(readJSON), &readPaths)
			_ = json.Unmarshal([]byte(subJSON), &subPaths)

			matchedDirect := false
			for _, rp := range readPaths {
				norm := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(filepath.ToSlash(rp)), "./"))
				if norm == targetLower {
					matchedDirect = true
					break
				}
			}
			matchedSub := false
			for _, sp := range subPaths {
				norm := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(filepath.ToSlash(sp)), "./"))
				if norm == targetLower {
					matchedSub = true
					break
				}
			}
			if !matchedDirect && !matchedSub {
				continue
			}

			sk := sessionKey{sessionID: targetSessionID, agentID: agentID, userID: userID}
			h, ok := hitsByKey[sk]
			if !ok {
				h = &sessionHit{key: sk, hitQARowIDs: make(map[int64]struct{})}
				hitsByKey[sk] = h
			}
			if eventTimeAfter(eventAt, h.lastReadAt) {
				h.lastReadAt = eventAt
			}
			if matchedDirect && !viaParent && kind == "capture_qa" && targetSessionID == sessionID {
				h.hitQARowIDs[rowID] = struct{}{}
			} else {
				h.hitViaSubagent = true
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}

		// Populate session metadata for matched openable sessions.
		for _, h := range hitsByKey {
			var title, parentSID, subRole string
			var isTopLevel int
			if err := tx.QueryRowContext(ctx, `SELECT coalesce(title,''), coalesce(parent_session_id,''), coalesce(subagent_role,''), is_top_level
				FROM sessions WHERE dataset_id=? AND session_id=? AND agent_id=? AND user_id=? AND status<>'deleted' LIMIT 1`,
				p.DatasetID, h.key.sessionID, h.key.agentID, h.key.userID).Scan(&title, &parentSID, &subRole, &isTopLevel); err == nil {
				h.archiveTitle = strings.TrimSpace(title)
				h.parentSessionID = strings.TrimSpace(parentSID)
				h.isSubagent = isTopLevel == 0 || h.parentSessionID != "" || strings.TrimSpace(subRole) != ""
			}
		}
		return nil
	})
	if writeDomainError(w, err) {
		return
	}

	// Sort all matched sessions deterministically by parsed timestamp before pagination.
	allHits := make([]*sessionHit, 0, len(hitsByKey))
	for _, h := range hitsByKey {
		allHits = append(allHits, h)
	}
	slices.SortFunc(allHits, func(a, b *sessionHit) int {
		if c := compareEventTimeDesc(a.lastReadAt, b.lastReadAt); c != 0 {
			return c
		}
		if c := cmp.Compare(a.key.sessionID, b.key.sessionID); c != 0 {
			return c
		}
		if c := cmp.Compare(a.key.agentID, b.key.agentID); c != 0 {
			return c
		}
		return cmp.Compare(a.key.userID, b.key.userID)
	})

	total := len(allHits)
	if offset > total {
		offset = total
	}
	end := min(offset+limit, total)
	pageHits := allHits[offset:end]

	// Resolve 1-based read_turns, agent kind, and Codex thread names only for the current page.
	rawItems := make([]rawItem, len(pageHits))
	pageTurns := make([][]int, len(pageHits))
	err = snapshot(ctx, s.store, func(tx *sql.Tx) error {
		for i, h := range pageHits {
			rawItems[i] = rawItem{
				Kind:            "session",
				DatasetID:       p.DatasetID,
				ProjectID:       p.ID,
				SessionID:       h.key.sessionID,
				AgentID:         h.key.agentID,
				UserID:          h.key.userID,
				Title:           cmp.Or(h.archiveTitle, h.key.sessionID),
				Label:           h.archiveTitle,
				IsSubagent:      h.isSubagent,
				ParentSessionID: h.parentSessionID,
			}
			turns := []int{}
			if len(h.hitQARowIDs) > 0 {
				qaRows, err := tx.QueryContext(ctx, `SELECT row_id FROM messages
					WHERE dataset_id=? AND session_id=? AND agent_id=? AND user_id=?
					  AND archive_state='available' AND kind='capture_qa'
					ORDER BY event_at ASC, row_id ASC`,
					p.DatasetID, h.key.sessionID, h.key.agentID, h.key.userID)
				if err != nil {
					return err
				}
				turnNum := 0
				for qaRows.Next() {
					var rid int64
					if err := qaRows.Scan(&rid); err != nil {
						_ = qaRows.Close()
						return err
					}
					turnNum++
					if _, matched := h.hitQARowIDs[rid]; matched {
						turns = append(turns, turnNum)
					}
				}
				if err := qaRows.Err(); err != nil {
					_ = qaRows.Close()
					return err
				}
				_ = qaRows.Close()
			}
			pageTurns[i] = turns
		}
		return backfillRawSessionAgents(ctx, tx, rawItems)
	})
	if writeDomainError(w, err) {
		return
	}
	applyCodexThreadNames(ctx, s.store.Reader(), rawItems, s.cfg.DiscoveryOptions)

	items := make([]docReadSessionItem, len(pageHits))
	for i, h := range pageHits {
		ri := rawItems[i]
		agentName := cmp.Or(strings.TrimSpace(ri.AgentKind), h.key.agentID)
		rawTitle := cmp.Or(strings.TrimSpace(ri.Label), strings.TrimSpace(ri.Title))
		title := cleanDocReadSessionTitle(rawTitle, h.key.sessionID, agentName, h.isSubagent, ri.HostNamed)
		turns := pageTurns[i]
		viaSub := len(turns) == 0 && h.hitViaSubagent
		items[i] = docReadSessionItem{
			ID:              h.key.sessionID,
			DatasetID:       p.DatasetID,
			SessionID:       h.key.sessionID,
			AgentID:         h.key.agentID,
			UserID:          h.key.userID,
			Agent:           agentName,
			Title:           title,
			IsSubagent:      h.isSubagent,
			ParentSessionID: h.parentSessionID,
			ReadTurns:       turns,
			ViaSubagent:     viaSub,
			LastReadAt:      h.lastReadAt,
		}
	}
	nextCursor := ""
	if end < total {
		nextCursor = strconv.Itoa(end)
	}
	writeJSON(w, http.StatusOK, docReadSessionsResponse{
		Path:       displayPath,
		Total:      total,
		NextCursor: nextCursor,
		Items:      items,
	})
}
