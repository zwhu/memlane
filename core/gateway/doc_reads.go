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
	docReadsDiskTTL            = 30 * time.Second
	docReadsGitTimeout         = 2 * time.Second
	docReadsWalkTimeout        = 1 * time.Second
	docReadsMaxWalkEntries     = 5000
	docReadsIgnoredRootMaxDocs = 2000
	docReadsFlightTimeout      = 10 * time.Second
	docReadsDailyBuckets       = 91 // index 0 = today-90d, index 90 = today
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
	GitIgnored               bool   `json:"git_ignored,omitempty"`
	DailySessions            []int  `json:"daily_sessions"`
	Sessions30d              int    `json:"sessions_30d"`
	Sessions90d              int    `json:"sessions_90d"`
	LastReadAt30d            string `json:"last_read_at_30d,omitempty"`
	LastReadAt90d            string `json:"last_read_at_90d,omitempty"`
}

type docReadDirSummary struct {
	Path             string `json:"path"`
	DailySessions    []int  `json:"daily_sessions"`
	Sessions30d      int    `json:"sessions_30d"`
	Sessions90d      int    `json:"sessions_90d"`
	RootSessionCount int    `json:"root_session_count"`
	GitIgnored       bool   `json:"git_ignored,omitempty"`
}

type docReadsResponse struct {
	ProjectID                        string              `json:"project_id"`
	DatasetID                        string              `json:"dataset_id"`
	DiskTruncated                    bool                `json:"disk_truncated"`
	LegacyWatermarksWithoutReadPaths int                 `json:"legacy_watermarks_without_read_paths,omitempty"`
	TodayDate                        string              `json:"today_date"`
	ActiveSessions30d                int                 `json:"active_sessions_30d"`
	ActiveSessions90d                int                 `json:"active_sessions_90d"`
	IgnoredRoots                     []string            `json:"ignored_roots,omitempty"`
	Dirs                             []docReadDirSummary `json:"dirs,omitempty"`
	Items                            []docReadItem       `json:"items"`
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

type projectDiskDocs struct {
	canonicalMap    map[string]string
	onDisk          map[string]bool
	trackedSet      map[string]bool
	ignoredRoots    []string
	ignoredRootBase map[string]string // ignoredRoot -> absRepoRoot
	scannedIgnored  map[string]bool
	truncated       bool
	timedOut        bool
}

type cachedProjectDocsEntry struct {
	gen       uint64
	expiresAt time.Time
	docs      projectDiskDocs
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

func (m *docReadsManager) projectDocs(ctx context.Context, datasetID string, aliases []string) projectDiskDocs {
	if ctx.Err() != nil {
		return projectDiskDocs{
			canonicalMap: map[string]string{},
			onDisk:       map[string]bool{},
		}
	}
	now := m.clock()
	m.mu.Lock()
	curGen := m.gens[datasetID]
	if entry, ok := m.diskDocs[datasetID]; ok && entry.gen == curGen && now.Before(entry.expiresAt) {
		docs := entry.docs
		m.mu.Unlock()
		return docs
	}
	m.mu.Unlock()

	enumCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), docReadsFlightTimeout)
	defer cancel()
	docs := enumerateProjectDiskDocsForAliases(enumCtx, aliases)
	m.mu.Lock()
	if ctx.Err() == nil && enumCtx.Err() == nil && !docs.timedOut && m.gens[datasetID] == curGen {
		if m.diskDocs == nil {
			m.diskDocs = make(map[string]cachedProjectDocsEntry)
		}
		m.diskDocs[datasetID] = cachedProjectDocsEntry{
			gen:       curGen,
			expiresAt: m.clock().Add(docReadsDiskTTL),
			docs:      docs,
		}
	}
	m.mu.Unlock()
	return docs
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
	if r.URL.Query().Get("refresh") == "1" {
		s.BumpDocReadsGen(p.DatasetID)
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
	if lower == ".git" || strings.HasPrefix(lower, ".git/") || strings.Contains(lower, "/.git/") {
		return false
	}
	if strings.HasSuffix(lower, ".md") || strings.HasSuffix(lower, ".mdx") || strings.HasSuffix(lower, ".mdc") {
		return true
	}
	switch strings.ToLower(path.Base(lower)) {
	case "agents.md", "claude.md", "context.md", "skill.md", ".cursorrules":
		return true
	}
	return false
}

var docHardExcludedDirs = map[string]bool{
	".git": true, ".worktrees": true, "node_modules": true, "bower_components": true,
	"vendor": true, ".venv": true, "venv": true, "__pycache__": true,
	"pods": true, "carthage": true, "deriveddata": true, "build": true,
	"dist": true, "out": true, "target": true, ".next": true, ".nuxt": true,
	".turbo": true, ".cache": true, "coverage": true, ".gradle": true,
	".local": true, ".mygo": true, ".enola": true,
}

var docAgentRuleRoots = map[string]bool{
	".trae": true, ".claude": true, ".cursor": true, ".agents": true,
	".agent": true, ".codex": true, ".gemini": true, ".windsurf": true, ".github": true,
}

func hasHardExcludedDirSegment(rel string) bool {
	for _, seg := range strings.Split(strings.ToLower(strings.Trim(filepath.ToSlash(rel), "/")), "/") {
		if docHardExcludedDirs[seg] {
			return true
		}
	}
	return false
}

func isNestedGitDir(absDir string) bool {
	_, err := os.Lstat(filepath.Join(absDir, ".git"))
	return err == nil
}

func isInsideNestedGitRepo(rootPath, rel string, cache map[string]bool) bool {
	dir := path.Dir(strings.Trim(filepath.ToSlash(rel), "/"))
	for dir != "." && dir != "/" && dir != "" {
		if nested, ok := cache[dir]; ok {
			if nested {
				return true
			}
		} else {
			nested = isNestedGitDir(filepath.Join(rootPath, filepath.FromSlash(dir)))
			cache[dir] = nested
			if nested {
				return true
			}
		}
		next := path.Dir(dir)
		if next == dir {
			break
		}
		dir = next
	}
	return false
}

func isAgentRuleIgnoredEntry(entry string) bool {
	entry = strings.Trim(strings.TrimSpace(filepath.ToSlash(entry)), "/")
	if entry == "" {
		return false
	}
	lower := strings.ToLower(entry)
	first, _, hasSlash := strings.Cut(lower, "/")
	if docAgentRuleRoots[first] {
		return true
	}
	if !hasSlash && (strings.HasSuffix(lower, ".local.md") || lower == ".cursorrules") {
		return true
	}
	return false
}

func pathMatchesIgnoredRoot(relPath string, ignoredRoots []string) bool {
	lowerRel := strings.ToLower(strings.Trim(strings.TrimSpace(filepath.ToSlash(relPath)), "/"))
	if lowerRel == "" || len(ignoredRoots) == 0 {
		return false
	}
	for _, root := range ignoredRoots {
		lowerRoot := strings.ToLower(root)
		if lowerRel == lowerRoot || strings.HasPrefix(lowerRel, lowerRoot+"/") {
			return true
		}
	}
	return false
}

func enumerateProjectDocs(ctx context.Context, rootPath string) (canonicalMap map[string]string, onDisk map[string]bool, truncated bool) {
	docs := enumerateProjectDiskDocsForAliases(ctx, []string{rootPath})
	return docs.canonicalMap, docs.onDisk, docs.truncated
}

func enumerateProjectDiskDocsForAliases(ctx context.Context, aliases []string) projectDiskDocs {
	out := projectDiskDocs{
		canonicalMap:    make(map[string]string),
		onDisk:          make(map[string]bool),
		trackedSet:      make(map[string]bool),
		ignoredRootBase: make(map[string]string),
		scannedIgnored:  make(map[string]bool),
	}
	seenRoots := make(map[string]struct{}, len(aliases))
	seenIgnored := make(map[string]struct{})
	addDoc := func(p string, tracked bool) {
		if !isProjectDocPath(p) {
			return
		}
		lower := strings.ToLower(p)
		if _, exists := out.canonicalMap[lower]; !exists {
			out.canonicalMap[lower] = p
		}
		out.onDisk[p] = true
		if tracked {
			out.trackedSet[p] = true
		}
	}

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
		if tracked, untracked, ok := gitListProjectDocs(ctx, rootPath); ok {
			for _, p := range tracked {
				addDoc(p, true)
			}
			for _, p := range untracked {
				addDoc(p, false)
			}
			// Tier 3: discover git-ignored roots; always scan agent-rule roots immediately,
			// defer non-agent ignored roots until read-triggered during computeProjectDocReads.
			igRoots, igTrunc, igTimedOut := gitListIgnoredRoots(ctx, rootPath)
			if igTrunc {
				out.truncated = true
			}
			if igTimedOut {
				out.timedOut = true
			}
			for _, igRoot := range igRoots {
				lowerIG := strings.ToLower(igRoot)
				if _, dup := seenIgnored[lowerIG]; !dup {
					seenIgnored[lowerIG] = struct{}{}
					out.ignoredRoots = append(out.ignoredRoots, igRoot)
					out.ignoredRootBase[igRoot] = rootPath
				}
				if isAgentRuleIgnoredEntry(igRoot) && !out.scannedIgnored[igRoot] {
					out.scannedIgnored[igRoot] = true
					docs, trunc, timedOut := scanIgnoredRootEntry(ctx, rootPath, igRoot)
					if trunc {
						out.truncated = true
					}
					if timedOut {
						out.timedOut = true
					}
					for _, p := range docs {
						addDoc(p, false)
					}
				}
			}
			continue
		}
		walkCanon, walkDisk, walkTrunc := walkProjectDocsBounded(ctx, rootPath)
		if walkTrunc {
			out.truncated = true
			if ctx.Err() != nil {
				out.timedOut = true
			}
		}
		for k, v := range walkCanon {
			if _, exists := out.canonicalMap[k]; !exists {
				out.canonicalMap[k] = v
			}
		}
		for p := range walkDisk {
			out.onDisk[p] = true
		}
	}
	slices.Sort(out.ignoredRoots)
	return out
}

func runGitCommandNoEnv(ctx context.Context, rootPath string, stdin []byte, args ...string) ([]byte, error) {
	fullArgs := append([]string{"--no-replace-objects", "-C", rootPath}, args...)
	cmd := exec.CommandContext(ctx, "git", fullArgs...)
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GIT_") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	if len(stdin) > 0 {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	return cmd.Output()
}

const docReadsIgnoreProbeFile = "__memlane_ignore_probe__.md"

func gitListIgnoredRoots(ctx context.Context, rootPath string) (roots []string, truncated bool, timedOut bool) {
	if ctx.Err() != nil {
		return nil, true, true
	}
	gitCtx, cancel := context.WithTimeout(ctx, docReadsGitTimeout)
	defer cancel()
	out, err := runGitCommandNoEnv(gitCtx, rootPath, nil,
		"ls-files", "-z", "--others", "--ignored", "--exclude-standard", "--directory")
	if err != nil {
		if gitCtx.Err() != nil || ctx.Err() != nil {
			return nil, true, true
		}
		return nil, false, false
	}

	nestedCache := make(map[string]bool)
	var rawDirs []string
	var rawFiles []string
	seenRaw := make(map[string]struct{})
	candidateDirs := make(map[string]struct{})
	addCandidateAncestors := func(rel string, includeSelf bool) {
		cur := rel
		if !includeSelf {
			cur = path.Dir(rel)
		}
		for cur != "." && cur != "/" && cur != "" {
			if !hasHardExcludedDirSegment(cur) {
				absDir := filepath.Join(rootPath, filepath.FromSlash(cur))
				if !isNestedGitDir(absDir) && !isInsideNestedGitRepo(rootPath, cur, nestedCache) {
					candidateDirs[cur] = struct{}{}
				}
			}
			next := path.Dir(cur)
			if next == cur {
				break
			}
			cur = next
		}
	}

	for _, raw := range bytes.Split(out, []byte{0}) {
		if len(raw) == 0 {
			continue
		}
		rawStr := filepath.ToSlash(string(raw))
		hasTrailingSlash := strings.HasSuffix(rawStr, "/")
		entry := strings.TrimRight(rawStr, "/")
		if entry == "" || strings.HasPrefix(entry, "/") || strings.Contains(entry, "..") || hasHardExcludedDirSegment(entry) {
			continue
		}
		if _, dup := seenRaw[entry]; dup {
			continue
		}
		absEntry := filepath.Join(rootPath, filepath.FromSlash(entry))
		info, statErr := os.Lstat(absEntry)
		if statErr != nil || info.Mode()&fs.ModeSymlink != 0 {
			continue
		}
		isDir := hasTrailingSlash || info.IsDir()
		if isDir && isNestedGitDir(absEntry) {
			continue
		}
		if isInsideNestedGitRepo(rootPath, entry, nestedCache) {
			continue
		}
		seenRaw[entry] = struct{}{}
		if isDir {
			rawDirs = append(rawDirs, entry)
			addCandidateAncestors(entry, true)
		} else {
			rawFiles = append(rawFiles, entry)
			addCandidateAncestors(entry, false)
		}
	}

	// Single batched check-ignore probe to collapse `dir/* + !dir/README.md` into
	// the highest-level ignored ancestor directory `dir`.
	var collapsedDirs []string
	if len(candidateDirs) > 0 {
		candList := make([]string, 0, len(candidateDirs))
		for d := range candidateDirs {
			candList = append(candList, d)
		}
		slices.Sort(candList)
		var stdinBuf bytes.Buffer
		for _, d := range candList {
			stdinBuf.WriteString(d)
			stdinBuf.WriteByte('/')
			stdinBuf.WriteString(docReadsIgnoreProbeFile)
			stdinBuf.WriteByte(0)
		}
		checkOut, checkErr := runGitCommandNoEnv(gitCtx, rootPath, stdinBuf.Bytes(),
			"check-ignore", "-z", "--stdin")
		if checkErr != nil && (gitCtx.Err() != nil || ctx.Err() != nil) {
			return nil, true, true
		}
		var matchedDirs []string
		suffix := "/" + docReadsIgnoreProbeFile
		for _, raw := range bytes.Split(checkOut, []byte{0}) {
			if len(raw) == 0 {
				continue
			}
			p := filepath.ToSlash(string(raw))
			if dir, ok := strings.CutSuffix(p, suffix); ok && dir != "" {
				matchedDirs = append(matchedDirs, dir)
			}
		}
		// Keep only the highest-level ignored ancestor directory (fewest slashes first).
		slices.SortFunc(matchedDirs, func(a, b string) int {
			if c := cmp.Compare(strings.Count(a, "/"), strings.Count(b, "/")); c != 0 {
				return c
			}
			return cmp.Compare(a, b)
		})
		for _, d := range matchedDirs {
			if !pathMatchesIgnoredRoot(d, collapsedDirs) {
				collapsedDirs = append(collapsedDirs, d)
			}
		}
	}

	// Merge collapsed dirs, any remaining uncollapsed rawDirs, and doc-only rawFiles.
	roots = append(roots, collapsedDirs...)
	for _, d := range rawDirs {
		if !pathMatchesIgnoredRoot(d, roots) {
			roots = append(roots, d)
		}
	}
	for _, f := range rawFiles {
		if pathMatchesIgnoredRoot(f, roots) {
			continue
		}
		if isProjectDocPath(f) {
			roots = append(roots, f)
		}
	}
	return roots, false, false
}

func scanIgnoredRootEntry(ctx context.Context, repoRoot, entry string) ([]string, bool, bool) {
	if ctx.Err() != nil {
		return nil, true, true
	}
	absEntry := filepath.Join(repoRoot, filepath.FromSlash(entry))
	info, err := os.Lstat(absEntry)
	if err != nil || info.Mode()&fs.ModeSymlink != 0 {
		return nil, false, false
	}
	if !info.IsDir() {
		if isProjectDocPath(entry) {
			return []string{entry}, false, false
		}
		return nil, false, false
	}
	if isNestedGitDir(absEntry) {
		return nil, false, false
	}
	walkCtx, cancel := context.WithTimeout(ctx, docReadsWalkTimeout)
	defer cancel()
	var docs []string
	truncated := false
	timedOut := false
	visited := 0
	var walk func(absDir, relPrefix string)
	walk = func(absDir, relPrefix string) {
		if truncated || walkCtx.Err() != nil {
			truncated = true
			if walkCtx.Err() != nil {
				timedOut = true
			}
			return
		}
		entries, err := os.ReadDir(absDir)
		if err != nil {
			return
		}
		for _, de := range entries {
			if walkCtx.Err() != nil {
				truncated = true
				timedOut = true
				return
			}
			visited++
			if visited > docReadsMaxWalkEntries || len(docs) >= docReadsIgnoredRootMaxDocs {
				truncated = true
				return
			}
			if de.Type()&fs.ModeSymlink != 0 {
				continue
			}
			name := de.Name()
			rel := relPrefix + "/" + name
			absChild := filepath.Join(absDir, name)
			if de.IsDir() {
				if docHardExcludedDirs[strings.ToLower(name)] || isNestedGitDir(absChild) {
					continue
				}
				walk(absChild, rel)
				continue
			}
			if isProjectDocPath(rel) {
				docs = append(docs, rel)
			}
		}
	}
	walk(absEntry, entry)
	return docs, truncated, timedOut
}

func gitListProjectDocs(ctx context.Context, rootPath string) (tracked []string, untracked []string, ok bool) {
	gitCtx, cancel := context.WithTimeout(ctx, docReadsGitTimeout)
	defer cancel()
	cachedOut, err := runGitCommandNoEnv(gitCtx, rootPath, nil, "ls-files", "-z", "--cached")
	if err != nil {
		return nil, nil, false
	}
	othersOut, err := runGitCommandNoEnv(gitCtx, rootPath, nil, "ls-files", "-z", "--others", "--exclude-standard")
	if err != nil {
		return nil, nil, false
	}

	seen := make(map[string]struct{})
	for _, raw := range bytes.Split(cachedOut, []byte{0}) {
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
		if statErr != nil || !info.Mode().IsRegular() {
			continue
		}
		seen[p] = struct{}{}
		tracked = append(tracked, p)
	}

	nestedCache := make(map[string]bool)
	for _, raw := range bytes.Split(othersOut, []byte{0}) {
		if len(raw) == 0 {
			continue
		}
		p := filepath.ToSlash(string(raw))
		if !isProjectDocPath(p) || hasHardExcludedDirSegment(p) {
			continue
		}
		if _, dup := seen[p]; dup {
			continue
		}
		if isInsideNestedGitRepo(rootPath, p, nestedCache) {
			continue
		}
		info, statErr := os.Lstat(filepath.Join(rootPath, filepath.FromSlash(p)))
		if statErr != nil || !info.Mode().IsRegular() {
			continue
		}
		seen[p] = struct{}{}
		untracked = append(untracked, p)
	}
	return tracked, untracked, true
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
			absChild := filepath.Join(absDir, name)
			if entry.IsDir() {
				if docHardExcludedDirs[strings.ToLower(name)] || isNestedGitDir(absChild) {
					continue
				}
				walkDir(absChild, rel)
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
// contract between L1 (doc-reads) and L2 (doc-reads/sessions) across all agents
// (Codex, TraeX, Antigravity multi-level subagents, Claude Code, Pi):
//  1. If the message's own sessions row exists: skip if deleted or codex_title.
//     If its root_session_id points to a different openable (non-deleted,
//     non-codex_title) root session row, collapse to that root session
//     (viaParent=true); otherwise attribute to s.session_id (including orphan
//     subagents whose parent/root is missing or deleted).
//  2. Else if an archive_parent_id sessions row exists: skip if deleted or
//     codex_title, otherwise collapse to its openable root session (falling back
//     to ps.session_id) with viaParent=true.
//  3. Otherwise no openable sessions row exists -> skip.
func resolveOpenableDocReadSession(
	sExists int, sStatus, sAuxKind, sID string,
	rsExists int, rsStatus, rsAuxKind, rsID string,
	psExists int, psStatus, psAuxKind, psID string,
	prsExists int, prsStatus, prsAuxKind, prsID string,
) (targetSessionID string, viaParent bool, ok bool) {
	isOpenable := func(exists int, status, auxKind, id string) bool {
		return exists != 0 && id != "" && status != "deleted" && auxKind != "codex_title"
	}
	if sExists != 0 {
		if sStatus == "deleted" || sAuxKind == "codex_title" {
			return "", false, false
		}
		if rsID != "" && rsID != sID && isOpenable(rsExists, rsStatus, rsAuxKind, rsID) {
			return rsID, true, true
		}
		return sID, false, true
	}
	if psExists != 0 {
		if psStatus == "deleted" || psAuxKind == "codex_title" {
			return "", false, false
		}
		if prsID != "" && isOpenable(prsExists, prsStatus, prsAuxKind, prsID) {
			return prsID, true, true
		}
		return psID, true, true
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

func docRelExistsOnDisk(aliases []string, rel string) bool {
	if rel == "" {
		return false
	}
	nativeRel := filepath.FromSlash(rel)
	for _, alias := range aliases {
		root := strings.TrimSpace(alias)
		if root == "" {
			continue
		}
		fullPath := filepath.Join(root, nativeRel)
		info, err := os.Lstat(fullPath)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		resolvedRoot, err1 := filepath.EvalSymlinks(root)
		resolvedFull, err2 := filepath.EvalSymlinks(fullPath)
		if err1 != nil || err2 != nil {
			continue
		}
		resolvedRoot = filepath.Clean(resolvedRoot)
		resolvedFull = filepath.Clean(resolvedFull)
		prefix := resolvedRoot
		if !strings.HasSuffix(prefix, string(filepath.Separator)) {
			prefix += string(filepath.Separator)
		}
		if strings.HasPrefix(resolvedFull, prefix) {
			return true
		}
	}
	return false
}

func (s *Server) computeProjectDocReads(ctx context.Context, p domain.Project, loc *time.Location, todayLocal time.Time) (docReadsResponse, error) {
	aliases := s.projectDocAliases(p)
	diskDocs := s.docReads.projectDocs(ctx, p.DatasetID, aliases)
	diskTruncated := diskDocs.truncated
	extraCanonical := make(map[string]string)
	extraOnDisk := make(map[string]bool)

	lookupCanonical := func(lower string) (string, bool) {
		if v, ok := diskDocs.canonicalMap[lower]; ok {
			return v, true
		}
		v, ok := extraCanonical[lower]
		return v, ok
	}
	isOnDisk := func(rel string) bool {
		return diskDocs.onDisk[rel] || extraOnDisk[rel]
	}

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
	aggs := make(map[string]*docAgg, len(diskDocs.onDisk))
	aggByLower := make(map[string]string, len(diskDocs.onDisk))
	getAgg := func(rawPath string) *docAgg {
		rawPath = strings.TrimPrefix(strings.TrimSpace(filepath.ToSlash(rawPath)), "./")
		if rawPath == "" {
			return nil
		}
		lower := strings.ToLower(rawPath)
		canonical := rawPath
		if mapped, ok := lookupCanonical(lower); ok {
			canonical = mapped
		} else if existing, ok := aggByLower[lower]; ok {
			canonical = existing
		}
		if !isProjectDocPath(canonical) {
			return nil
		}
		if !diskDocs.trackedSet[canonical] && hasHardExcludedDirSegment(canonical) {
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
			aggByLower[strings.ToLower(canonical)] = canonical
		}
		return agg
	}

	for diskPath := range diskDocs.onDisk {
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
			coalesce(s.is_top_level, 1),
			CASE WHEN rs.session_id IS NOT NULL THEN 1 ELSE 0 END AS rs_exists,
			coalesce(rs.status,''), coalesce(rs.auxiliary_kind,''), coalesce(rs.session_id,''),
			CASE WHEN ps.session_id IS NOT NULL THEN 1 ELSE 0 END AS ps_exists,
			coalesce(ps.status,''), coalesce(ps.auxiliary_kind,''), coalesce(ps.session_id,''),
			CASE WHEN prs.session_id IS NOT NULL THEN 1 ELSE 0 END AS prs_exists,
			coalesce(prs.status,''), coalesce(prs.auxiliary_kind,''), coalesce(prs.session_id,''),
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
		LEFT JOIN sessions rs
		  ON rs.dataset_id=m.dataset_id
		 AND rs.session_id=coalesce(nullif(s.root_session_id,''),'')
		 AND rs.agent_id=m.agent_id AND rs.user_id=m.user_id
		LEFT JOIN sessions ps
		  ON ps.dataset_id=m.dataset_id
		 AND ps.session_id=coalesce(json_extract(m.meta_json,'$.archive_parent_id'),'')
		 AND ps.agent_id=m.agent_id AND ps.user_id=m.user_id
		LEFT JOIN sessions prs
		  ON prs.dataset_id=m.dataset_id
		 AND prs.session_id=coalesce(nullif(ps.root_session_id,''),'')
		 AND prs.agent_id=m.agent_id AND prs.user_id=m.user_id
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
			var sExists, isTopLevel, rsExists, psExists, prsExists, isLaterTurn int
			var sStatus, sAuxKind, rsStatus, rsAuxKind, rsID, psStatus, psAuxKind, psID, prsStatus, prsAuxKind, prsID string
			if err := rows.Scan(
				&sessionID, &agentID, &userID, &kind, &eventAt, &readJSON, &postErrJSON, &subJSON,
				&sExists, &sStatus, &sAuxKind, &isTopLevel,
				&rsExists, &rsStatus, &rsAuxKind, &rsID,
				&psExists, &psStatus, &psAuxKind, &psID,
				&prsExists, &prsStatus, &prsAuxKind, &prsID,
				&isLaterTurn,
			); err != nil {
				return err
			}
			targetSessionID, viaParent, ok := resolveOpenableDocReadSession(
				sExists, sStatus, sAuxKind, sessionID,
				rsExists, rsStatus, rsAuxKind, rsID,
				psExists, psStatus, psAuxKind, psID,
				prsExists, prsStatus, prsAuxKind, prsID,
			)
			if !ok {
				continue
			}
			rootKey := targetSessionID + "\x00" + agentID + "\x00" + userID
			msgSessKey := sessionID + "\x00" + agentID + "\x00" + userID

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
				agg.dailySets[bucket][rootKey] = struct{}{}
				agg.sessions90d[rootKey] = struct{}{}
				activeSessions90d[rootKey] = struct{}{}
				if eventTimeAfter(eventAt, agg.lastReadAt90d) {
					agg.lastReadAt90d = eventAt
				}
				if daysAgo < 30 {
					agg.sessions30d[rootKey] = struct{}{}
					activeSessions30d[rootKey] = struct{}{}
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
					agg.topLevelSessions[msgSessKey] = struct{}{}
				} else {
					agg.subagentSessions[msgSessKey] = struct{}{}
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
				agg.subagentSessions["sub:"+msgSessKey] = struct{}{}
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

	// Tier 3 (read-triggered): for non-agent ignored roots, scan bounded ONLY when
	// messages have actually read >=1 doc under that ignored root.
	if len(diskDocs.ignoredRoots) > 0 {
		for _, igRoot := range diskDocs.ignoredRoots {
			if diskDocs.scannedIgnored[igRoot] {
				continue
			}
			hasRead := false
			for _, agg := range aggs {
				if len(agg.rootSessions) == 0 && len(agg.sessions90d) == 0 {
					continue
				}
				if pathMatchesIgnoredRoot(agg.path, []string{igRoot}) {
					hasRead = true
					break
				}
			}
			if !hasRead {
				continue
			}
			baseDir := diskDocs.ignoredRootBase[igRoot]
			if baseDir == "" {
				continue
			}
			subDocs, subTrunc, _ := scanIgnoredRootEntry(ctx, baseDir, igRoot)
			if subTrunc {
				diskTruncated = true
			}
			for _, dPath := range subDocs {
				lower := strings.ToLower(dPath)
				if _, exists := diskDocs.canonicalMap[lower]; !exists {
					extraCanonical[lower] = dPath
				}
				if existing, ok := aggByLower[lower]; ok {
					extraOnDisk[existing] = true
				} else {
					extraOnDisk[dPath] = true
					_ = getAgg(dPath)
				}
			}
		}
	}

	// Verify on-disk existence directly via os.Lstat for any read path not already
	// confirmed on disk (e.g., inside a truncated or unscanned ignored directory).
	for _, agg := range aggs {
		if !isOnDisk(agg.path) && docRelExistsOnDisk(aliases, agg.path) {
			extraOnDisk[agg.path] = true
		}
	}

	type dirAgg struct {
		path         string
		rootSessions map[string]struct{}
		sessions30d  map[string]struct{}
		sessions90d  map[string]struct{}
		dailySets    [docReadsDailyBuckets]map[string]struct{}
	}
	dirAggs := make(map[string]*dirAgg)
	getDirAgg := func(dirPath string) *dirAgg {
		da, ok := dirAggs[dirPath]
		if !ok {
			da = &dirAgg{
				path:         dirPath,
				rootSessions: make(map[string]struct{}),
				sessions30d:  make(map[string]struct{}),
				sessions90d:  make(map[string]struct{}),
			}
			dirAggs[dirPath] = da
		}
		return da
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
			ExistsOnDisk:             isOnDisk(agg.path),
			GitIgnored:               !diskDocs.trackedSet[agg.path] && pathMatchesIgnoredRoot(agg.path, diskDocs.ignoredRoots),
			DailySessions:            daily,
			Sessions30d:              len(agg.sessions30d),
			Sessions90d:              len(agg.sessions90d),
			LastReadAt30d:            agg.lastReadAt30d,
			LastReadAt90d:            agg.lastReadAt90d,
		})

		dir := path.Dir(agg.path)
		for dir != "." && dir != "/" && dir != "" {
			da := getDirAgg(dir)
			for k := range agg.rootSessions {
				da.rootSessions[k] = struct{}{}
			}
			for k := range agg.sessions30d {
				da.sessions30d[k] = struct{}{}
			}
			for k := range agg.sessions90d {
				da.sessions90d[k] = struct{}{}
			}
			for i := range docReadsDailyBuckets {
				if len(agg.dailySets[i]) == 0 {
					continue
				}
				if da.dailySets[i] == nil {
					da.dailySets[i] = make(map[string]struct{}, len(agg.dailySets[i]))
				}
				for k := range agg.dailySets[i] {
					da.dailySets[i][k] = struct{}{}
				}
			}
			next := path.Dir(dir)
			if next == dir {
				break
			}
			dir = next
		}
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

	dirs := make([]docReadDirSummary, 0, len(dirAggs))
	for _, da := range dirAggs {
		daily := make([]int, docReadsDailyBuckets)
		for i := range docReadsDailyBuckets {
			daily[i] = len(da.dailySets[i])
		}
		dirs = append(dirs, docReadDirSummary{
			Path:             da.path,
			DailySessions:    daily,
			Sessions30d:      len(da.sessions30d),
			Sessions90d:      len(da.sessions90d),
			RootSessionCount: len(da.rootSessions),
			GitIgnored:       pathMatchesIgnoredRoot(da.path, diskDocs.ignoredRoots),
		})
	}
	slices.SortFunc(dirs, func(a, b docReadDirSummary) int {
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
		IgnoredRoots:                     slices.Clone(diskDocs.ignoredRoots),
		Dirs:                             dirs,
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

	diskDocs := s.docReads.projectDocs(ctx, p.DatasetID, s.projectDocAliases(p))
	targetLower := strings.ToLower(reqPath)
	displayPath := reqPath
	if mapped, ok := diskDocs.canonicalMap[targetLower]; ok {
		displayPath = mapped
	}
	if !diskDocs.trackedSet[displayPath] && hasHardExcludedDirSegment(displayPath) {
		writeDomainError(w, domain.ErrInvalidArgument)
		return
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
			CASE WHEN rs.session_id IS NOT NULL THEN 1 ELSE 0 END AS rs_exists,
			coalesce(rs.status,''), coalesce(rs.auxiliary_kind,''), coalesce(rs.session_id,''),
			CASE WHEN ps.session_id IS NOT NULL THEN 1 ELSE 0 END AS ps_exists,
			coalesce(ps.status,''), coalesce(ps.auxiliary_kind,''), coalesce(ps.session_id,''),
			CASE WHEN prs.session_id IS NOT NULL THEN 1 ELSE 0 END AS prs_exists,
			coalesce(prs.status,''), coalesce(prs.auxiliary_kind,''), coalesce(prs.session_id,'')
		FROM messages m
		LEFT JOIN sessions s
		  ON s.dataset_id=m.dataset_id AND s.session_id=m.session_id
		 AND s.agent_id=m.agent_id AND s.user_id=m.user_id
		LEFT JOIN sessions rs
		  ON rs.dataset_id=m.dataset_id
		 AND rs.session_id=coalesce(nullif(s.root_session_id,''),'')
		 AND rs.agent_id=m.agent_id AND rs.user_id=m.user_id
		LEFT JOIN sessions ps
		  ON ps.dataset_id=m.dataset_id
		 AND ps.session_id=coalesce(json_extract(m.meta_json,'$.archive_parent_id'),'')
		 AND ps.agent_id=m.agent_id AND ps.user_id=m.user_id
		LEFT JOIN sessions prs
		  ON prs.dataset_id=m.dataset_id
		 AND prs.session_id=coalesce(nullif(ps.root_session_id,''),'')
		 AND prs.agent_id=m.agent_id AND prs.user_id=m.user_id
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
			var sExists, rsExists, psExists, prsExists int
			var sStatus, sAuxKind, rsStatus, rsAuxKind, rsID, psStatus, psAuxKind, psID, prsStatus, prsAuxKind, prsID string
			if err := rows.Scan(
				&rowID, &sessionID, &agentID, &userID, &kind, &eventAt, &readJSON, &subJSON,
				&sExists, &sStatus, &sAuxKind,
				&rsExists, &rsStatus, &rsAuxKind, &rsID,
				&psExists, &psStatus, &psAuxKind, &psID,
				&prsExists, &prsStatus, &prsAuxKind, &prsID,
			); err != nil {
				return err
			}
			targetSessionID, viaParent, ok := resolveOpenableDocReadSession(
				sExists, sStatus, sAuxKind, sessionID,
				rsExists, rsStatus, rsAuxKind, rsID,
				psExists, psStatus, psAuxKind, psID,
				prsExists, prsStatus, prsAuxKind, prsID,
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
