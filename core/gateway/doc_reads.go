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
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/hooks"
)

const (
	docReadsDiskTTL        = 30 * time.Second
	docReadsGitTimeout     = 2 * time.Second
	docReadsWalkTimeout    = 1 * time.Second
	docReadsMaxWalkEntries = 5000
	docReadsFlightTimeout  = 10 * time.Second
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
}

type docReadsResponse struct {
	ProjectID                        string        `json:"project_id"`
	DatasetID                        string        `json:"dataset_id"`
	DiskTruncated                    bool          `json:"disk_truncated"`
	LegacyWatermarksWithoutReadPaths int           `json:"legacy_watermarks_without_read_paths,omitempty"`
	Items                            []docReadItem `json:"items"`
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

type docReadsManager struct {
	mu       sync.Mutex
	now      func() time.Time
	gens     map[string]uint64
	cache    map[string]docReadsCacheEntry
	inflight map[string]*docReadsFlight
	aliases  map[string]cachedAliasesEntry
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
	delete(m.cache, datasetID)
	delete(m.inflight, datasetID)
	delete(m.aliases, datasetID)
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
	if ctx.Err() != nil {
		return docReadsResponse{}, ctx.Err()
	}
	now := m.clock()
	m.mu.Lock()
	curGen := m.gens[datasetID]
	if entry, ok := m.cache[datasetID]; ok && entry.gen == curGen && now.Before(entry.expiresAt) {
		resp := entry.resp
		m.mu.Unlock()
		return resp, nil
	}
	flight := m.inflight[datasetID]
	if flight == nil || flight.gen != curGen {
		flight = &docReadsFlight{gen: curGen, done: make(chan struct{})}
		if m.inflight == nil {
			m.inflight = make(map[string]*docReadsFlight)
		}
		m.inflight[datasetID] = flight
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
					m.cache[datasetID] = docReadsCacheEntry{
						gen:       startGen,
						expiresAt: m.clock().Add(docReadsDiskTTL),
						resp:      resp,
					}
				}
				if m.inflight[datasetID] == flight {
					delete(m.inflight, datasetID)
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

func (s *Server) projectDocReads(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, err := s.archiveProject(ctx, r.PathValue("id"), "")
	if writeDomainError(w, err) {
		return
	}
	resp, err := s.docReads.get(ctx, p.DatasetID, func(runCtx context.Context) (docReadsResponse, error) {
		return s.computeProjectDocReads(runCtx, p)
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
	canonicalMap = make(map[string]string)
	onDisk = make(map[string]bool)
	rootPath = strings.TrimSpace(rootPath)
	if rootPath == "" {
		return canonicalMap, onDisk, false
	}
	info, err := os.Stat(rootPath)
	if err != nil || !info.IsDir() {
		return canonicalMap, onDisk, false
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
		return canonicalMap, onDisk, false
	}
	return walkProjectDocsBounded(ctx, rootPath)
}

func gitListProjectDocs(ctx context.Context, rootPath string) ([]string, bool) {
	gitCtx, cancel := context.WithTimeout(ctx, docReadsGitTimeout)
	defer cancel()
	cmd := exec.CommandContext(gitCtx, "git", "--no-replace-objects", "-C", rootPath, "ls-files", "-z")
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GIT_") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	out, err := cmd.Output()
	if err != nil {
		return nil, false
	}
	var paths []string
	for _, raw := range bytes.Split(out, []byte{0}) {
		if len(raw) == 0 {
			continue
		}
		p := filepath.ToSlash(string(raw))
		if isProjectDocPath(p) {
			paths = append(paths, p)
		}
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

func (s *Server) computeProjectDocReads(ctx context.Context, p domain.Project) (docReadsResponse, error) {
	rootPath := ""
	if len(p.Aliases) > 0 {
		rootPath = p.Aliases[0]
	}
	canonicalMap, onDisk, diskTruncated := enumerateProjectDocs(ctx, rootPath)

	type docAgg struct {
		path                     string
		rootSessions             map[string]struct{}
		topLevelSessions         map[string]struct{}
		subagentSessions         map[string]struct{}
		earlyTurnCount           int
		lateOrPostErrorTurnCount int
		lastReadAt               string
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
			}
			aggs[canonical] = agg
		}
		return agg
	}

	for diskPath := range onDisk {
		_ = getAgg(diskPath)
	}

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
			coalesce(nullif(s.root_session_id,''), m.session_id),
			coalesce(s.is_top_level, 1),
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
		 AND s.agent_id=m.agent_id AND s.user_id=m.user_id AND s.status<>'deleted'
		WHERE m.dataset_id=? AND m.archive_state='available'
		  AND (json_array_length(m.meta_json,'$.read_paths')>0
		    OR json_array_length(m.meta_json,'$.post_error_read_paths')>0
		    OR json_array_length(m.meta_json,'$.subagent_read_paths')>0)`, p.DatasetID)
		if err != nil {
			return err
		}
		defer rows.Close()

		for rows.Next() {
			var sessionID, agentID, userID, kind, eventAt, readJSON, postErrJSON, subJSON, rootSessionID string
			var isTopLevel, isLaterTurn int
			if err := rows.Scan(&sessionID, &agentID, &userID, &kind, &eventAt, &readJSON, &postErrJSON, &subJSON, &rootSessionID, &isTopLevel, &isLaterTurn); err != nil {
				return err
			}
			rootKey := rootSessionID + "\x00" + agentID + "\x00" + userID
			sessKey := sessionID + "\x00" + agentID + "\x00" + userID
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
				if isTopLevel != 0 {
					agg.topLevelSessions[sessKey] = struct{}{}
				} else {
					agg.subagentSessions[sessKey] = struct{}{}
				}
				if kind == "capture_qa" {
					_, isPostErr := postErrSet[strings.ToLower(agg.path)]
					if isLaterTurn == 0 && !isPostErr {
						agg.earlyTurnCount++
					} else {
						agg.lateOrPostErrorTurnCount++
					}
				}
				if eventAt > agg.lastReadAt {
					agg.lastReadAt = eventAt
				}
			}

			for _, sp := range subPaths {
				agg := getAgg(sp)
				if agg == nil {
					continue
				}
				agg.rootSessions[rootKey] = struct{}{}
				agg.subagentSessions["sub:"+sessKey] = struct{}{}
				if eventAt > agg.lastReadAt {
					agg.lastReadAt = eventAt
				}
			}
		}
		return rows.Err()
	})
	if err != nil {
		return docReadsResponse{}, err
	}

	items := make([]docReadItem, 0, len(aggs))
	for _, agg := range aggs {
		items = append(items, docReadItem{
			Path:                     agg.path,
			RootSessionCount:         len(agg.rootSessions),
			TopLevelSessionCount:     len(agg.topLevelSessions),
			SubagentSessionCount:     len(agg.subagentSessions),
			EarlyTurnCount:           agg.earlyTurnCount,
			LateOrPostErrorTurnCount: agg.lateOrPostErrorTurnCount,
			LastReadAt:               agg.lastReadAt,
			ExistsOnDisk:             onDisk[agg.path],
		})
	}
	slices.SortFunc(items, func(a, b docReadItem) int {
		if c := cmp.Compare(b.RootSessionCount, a.RootSessionCount); c != 0 {
			return c
		}
		if c := cmp.Compare(b.LastReadAt, a.LastReadAt); c != 0 {
			return c
		}
		return cmp.Compare(a.Path, b.Path)
	})
	return docReadsResponse{
		ProjectID:                        p.ID,
		DatasetID:                        p.DatasetID,
		DiskTruncated:                    diskTruncated,
		LegacyWatermarksWithoutReadPaths: legacyWatermarks,
		Items:                            items,
	}, nil
}
