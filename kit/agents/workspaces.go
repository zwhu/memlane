package agents

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
)

// HostWorkspace is an existing directory found in a host's workspace history.
type HostWorkspace struct {
	Path       string
	Name       string
	HostKind   string
	Source     string // "host_history"
	LastSeenAt string // RFC3339 UTC timestamp if available, else ""
}

// DiscoverHostWorkspaces returns recent workspace directories from local host history.
func DiscoverHostWorkspaces(ctx context.Context, opts DiscoveryOptions) []HostWorkspace {
	return DiscoverHostWorkspacesForProfiles(ctx, opts, nil)
}

// DiscoverHostWorkspacesForProfiles includes additional profile directories for the selected hosts.
func DiscoverHostWorkspacesForProfiles(ctx context.Context, opts DiscoveryOptions, extraProfiles map[string][]string) []HostWorkspace {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return nil
	}
	opts = normalizeDiscovery(opts)
	kinds := NormalizeKinds(opts.Kinds)
	if len(opts.Kinds) == 0 {
		kinds = AllowedKinds()
	}

	filter := NewWorkspacePathFilter(opts.Home)
	workspaces := make(map[string]HostWorkspace)
	for _, kind := range kinds {
		if ctx.Err() != nil {
			return nil
		}
		add := func(path, lastSeenAt string) {
			path, canonical, ok := filter.workspace(path)
			if !ok {
				return
			}
			entry := HostWorkspace{
				Path: path, Name: filepath.Base(path), HostKind: kind,
				Source: "host_history", LastSeenAt: lastSeenAt,
			}
			if old, found := workspaces[canonical]; !found || compareHostWorkspaces(entry, old) < 0 {
				workspaces[canonical] = entry
			}
		}
		def := hostDefinitions[kind]
		if kind == HostAntigravity {
			scanAntigravityWorkspaceHistory(ctx, opts, extraProfiles[kind], add)
		} else if def.profileHistory != "" {
			scanProfileWorkspaceHistory(ctx, opts, kind, extraProfiles[kind], add)
		} else if opts.Home != "" && len(def.editorStorage) > 0 {
			scanEditorWorkspaceHistory(ctx, opts.Home, def.editorStorage, add)
		}
	}

	var sorted []HostWorkspace
	for _, workspace := range workspaces {
		if ctx.Err() != nil {
			return nil
		}
		sorted = append(sorted, workspace)
	}
	slices.SortFunc(sorted, compareHostWorkspaces)
	var identities FileIdentitySet
	result := sorted[:0]
	for _, workspace := range sorted {
		if ctx.Err() != nil {
			return nil
		}
		info, err := ProbeStat(workspace.Path)
		if err == nil && info.IsDir() && identities.Add(info) {
			result = append(result, workspace)
		}
	}
	if ctx.Err() != nil {
		return nil
	}
	return result
}

func scanProfileWorkspaceHistory(ctx context.Context, opts DiscoveryOptions, kind string, extraProfiles []string, add func(string, string)) {
	def := hostDefinitions[kind]
	if def == nil || def.profileHistory == "" {
		return
	}
	var readSession func(string) (string, string)
	switch def.Kind {
	case HostClaudeCode:
		scanClaudeWorkspaceConfig(ctx, opts.Home, add)
		readSession = readClaudeWorkspaceSession
	case HostPi:
		readSession = readPiWorkspaceSession
	}
	if ctx.Err() != nil {
		return
	}
	profiles := append([]string{profileDir(def.HostSpec, opts)}, extraProfiles...)
	if def.Kind == HostTraeX {
		var expanded []string
		for _, p := range profiles {
			if p == "" {
				continue
			}
			cleaned := filepath.Clean(p)
			expanded = append(expanded, cleaned)
			if filepath.Base(cleaned) != "cli" {
				expanded = append(expanded, filepath.Join(cleaned, "cli"))
			}
		}
		profiles = expanded
	}
	seen := make(map[string]bool, len(profiles))
	var identities FileIdentitySet
	for _, profile := range profiles {
		if ctx.Err() != nil {
			return
		}
		if profile == "" {
			continue
		}
		profile = filepath.Clean(profile)
		if seen[profile] {
			continue
		}
		seen[profile] = true
		resolved, err := filepath.EvalSymlinks(profile)
		if err != nil {
			continue
		}
		info, err := os.Stat(resolved)
		if err != nil || !info.IsDir() || !identities.Add(info) {
			continue
		}
		history := filepath.Join(resolved, def.profileHistory)
		if readSession != nil {
			scanRecentWorkspaceSessions(ctx, history, readSession, add)
		} else {
			scanCodexWorkspaceHistory(ctx, resolved, history, add)
		}
	}
}

func compareHostWorkspaces(a, b HostWorkspace) int {
	// All discovered timestamps are UTC with fixed-width, second precision.
	if order := cmp.Compare(b.LastSeenAt, a.LastSeenAt); order != 0 {
		return order
	}
	if order := cmp.Compare(a.Path, b.Path); order != 0 {
		return order
	}
	return cmp.Compare(a.HostKind, b.HostKind)
}

func workspaceTimestamp(raw json.RawMessage) string {
	var value string
	if json.Unmarshal(raw, &value) == nil {
		if timestamp, err := time.Parse(time.RFC3339Nano, value); err == nil {
			return timestamp.UTC().Format(time.RFC3339)
		}
	}
	return ""
}

func readFilePrefix(path string, maxBytes int64) ([]byte, error) {
	file, _, err := openRegular(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return io.ReadAll(io.LimitReader(file, maxBytes))
}

func scanCodexWorkspaceHistory(ctx context.Context, profile, history string, add func(string, string)) {
	scanCodexWorkspaceSessions(ctx, history, add)
	if ctx.Err() != nil {
		return
	}
	scanCodexStateDBWorkspaces(ctx, profile, add)
	if ctx.Err() != nil {
		return
	}
	for _, cfgName := range []string{"config.toml", "traecli.toml"} {
		config, err := readConfig(filepath.Join(profile, cfgName), 512<<10, ParseTOML)
		if err == nil {
			addWorkspaceProjects(ctx, object(config["projects"]), add)
		}
	}
}

// LatestVersionedSQLite finds the highest-numbered `<prefix><N>.sqlite` file
// directly inside dir (for example `state_5.sqlite` or `thread_history_2.sqlite`).
func LatestVersionedSQLite(dir, prefix string) string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	var bestPath string
	bestVer := -1
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		part, ok := strings.CutPrefix(name, prefix)
		if !ok {
			continue
		}
		part, ok = strings.CutSuffix(part, ".sqlite")
		if !ok || part == "" {
			continue
		}
		v, err := strconv.Atoi(part)
		if err != nil || v <= bestVer {
			continue
		}
		bestVer = v
		bestPath = filepath.Join(dir, name)
	}
	return bestPath
}

func scanCodexStateDBWorkspaces(ctx context.Context, profile string, add func(string, string)) {
	dbPath := LatestVersionedSQLite(profile, "state_")
	if dbPath == "" || ctx.Err() != nil {
		return
	}
	type row struct {
		cwd string
		ts  string
	}
	rows, err := ReadHostSessionDB(dbPath, func(db *sql.DB) ([]row, error) {
		cols, cErr := hostSQLiteColumns(ctx, db, "threads")
		if cErr != nil || !slices.Contains(cols, "cwd") {
			return nil, cErr
		}
		tsExpr := "''"
		orderExpr := ""
		switch {
		case slices.Contains(cols, "updated_at_ms"):
			tsExpr = "coalesce(cast(updated_at_ms as text), '')"
			orderExpr = " ORDER BY updated_at_ms DESC"
		case slices.Contains(cols, "updated_at"):
			tsExpr = "coalesce(cast(updated_at as text), '')"
			orderExpr = " ORDER BY updated_at DESC"
		}
		query := fmt.Sprintf("SELECT coalesce(cwd, ''), %s FROM threads WHERE coalesce(cwd, '') <> ''%s LIMIT 120", tsExpr, orderExpr)
		sqlRows, qErr := db.QueryContext(ctx, query)
		if qErr != nil {
			return nil, qErr
		}
		defer sqlRows.Close()
		var out []row
		for sqlRows.Next() {
			var cwd, rawTS string
			if err := sqlRows.Scan(&cwd, &rawTS); err != nil {
				return nil, err
			}
			out = append(out, row{cwd: strings.TrimSpace(cwd), ts: parseHostTimestamp(rawTS)})
		}
		return out, sqlRows.Err()
	})
	if err != nil {
		return
	}
	for _, r := range rows {
		if ctx.Err() != nil {
			return
		}
		if r.cwd != "" {
			add(r.cwd, r.ts)
		}
	}
}

func scanAntigravityWorkspaceHistory(ctx context.Context, opts DiscoveryOptions, extraProfiles []string, add func(string, string)) {
	def := hostDefinitions[HostAntigravity]
	if def == nil || ctx.Err() != nil {
		return
	}
	profiles := append([]string{profileDir(def.HostSpec, opts)}, extraProfiles...)
	seenDBs := make(map[string]bool)
	var identities FileIdentitySet
	for _, profile := range profiles {
		if ctx.Err() != nil {
			return
		}
		profile = strings.TrimSpace(profile)
		if profile == "" {
			continue
		}
		cleaned := filepath.Clean(profile)
		candidates := []string{
			filepath.Join(filepath.Dir(cleaned), "antigravity", "conversation_summaries.db"),
			filepath.Join(cleaned, "conversation_summaries.db"),
		}
		for _, dbPath := range candidates {
			if ctx.Err() != nil {
				return
			}
			if seenDBs[dbPath] {
				continue
			}
			seenDBs[dbPath] = true
			info, err := os.Stat(dbPath)
			if err != nil || !info.Mode().IsRegular() || !identities.Add(info) {
				continue
			}
			scanAntigravitySummaryDBWorkspaces(ctx, dbPath, add)
		}
	}
}

func scanAntigravitySummaryDBWorkspaces(ctx context.Context, dbPath string, add func(string, string)) {
	type row struct {
		uris string
		ts   string
	}
	rows, err := ReadHostSessionDB(dbPath, func(db *sql.DB) ([]row, error) {
		cols, cErr := hostSQLiteColumns(ctx, db, "conversation_summaries")
		if cErr != nil || !slices.Contains(cols, "workspace_uris") {
			return nil, cErr
		}
		tsExpr := "''"
		orderExpr := ""
		if slices.Contains(cols, "last_modified_time") {
			tsExpr = "coalesce(cast(last_modified_time as text), '')"
			orderExpr = " ORDER BY last_modified_time DESC"
		}
		query := fmt.Sprintf("SELECT coalesce(workspace_uris, ''), %s FROM conversation_summaries WHERE coalesce(workspace_uris, '') <> ''%s LIMIT 120", tsExpr, orderExpr)
		sqlRows, qErr := db.QueryContext(ctx, query)
		if qErr != nil {
			return nil, qErr
		}
		defer sqlRows.Close()
		var out []row
		for sqlRows.Next() {
			var uris, rawTS string
			if err := sqlRows.Scan(&uris, &rawTS); err != nil {
				return nil, err
			}
			out = append(out, row{uris: strings.TrimSpace(uris), ts: parseHostTimestamp(rawTS)})
		}
		return out, sqlRows.Err()
	})
	if err != nil {
		return
	}
	for _, r := range rows {
		if ctx.Err() != nil {
			return
		}
		var items []string
		if strings.HasPrefix(r.uris, "[") {
			_ = json.Unmarshal([]byte(r.uris), &items)
		} else if r.uris != "" {
			items = []string{r.uris}
		}
		for _, item := range items {
			item = strings.TrimSpace(item)
			if item == "" {
				continue
			}
			p := workspaceURIPath(item)
			if p == "" && filepath.IsAbs(item) {
				p = item
			}
			if p != "" {
				add(p, r.ts)
			}
		}
	}
}

func hostSQLiteColumns(ctx context.Context, db *sql.DB, table string) ([]string, error) {
	rows, err := db.QueryContext(ctx, "PRAGMA table_info("+table+")")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var cols []string
	for rows.Next() {
		var name string
		var cid, typ, notNull, dflt, pk any
		if err := rows.Scan(&cid, &name, &typ, &notNull, &dflt, &pk); err != nil {
			return nil, err
		}
		cols = append(cols, name)
	}
	return cols, rows.Err()
}

func parseHostTimestamp(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if ts, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return ts.UTC().Format(time.RFC3339)
	}
	if n, err := strconv.ParseInt(raw, 10, 64); err == nil && n > 0 {
		if n >= 1_000_000_000_000 {
			return time.UnixMilli(n).UTC().Format(time.RFC3339)
		}
		return time.Unix(n, 0).UTC().Format(time.RFC3339)
	}
	return ""
}

func addWorkspaceProjects[V any](ctx context.Context, projects map[string]V, add func(string, string)) {
	for path := range projects {
		if ctx.Err() != nil {
			return
		}
		add(path, "")
	}
}

func scanCodexWorkspaceSessions(ctx context.Context, root string, add func(string, string)) {
	remaining := 60
	for _, day := range codexWorkspaceDays(ctx, root) {
		files, _ := os.ReadDir(day)
		// Rollout filenames are ordered by their timestamp.
		for _, file := range slices.Backward(files) {
			if ctx.Err() != nil {
				return
			}
			if !workspaceSessionFile(file) {
				continue
			}
			var record struct {
				Type      string          `json:"type"`
				Timestamp json.RawMessage `json:"timestamp"`
				Payload   struct {
					CWD string `json:"cwd"`
				} `json:"payload"`
			}
			read, parsed := readWorkspaceFirstRecord(filepath.Join(day, file.Name()), &record)
			if !read {
				continue
			}
			if parsed && record.Type == "session_meta" && record.Payload.CWD != "" {
				add(record.Payload.CWD, workspaceTimestamp(record.Timestamp))
			}
			remaining--
			if remaining == 0 {
				return
			}
		}
	}
}

func codexWorkspaceDays(ctx context.Context, root string) []string {
	// ReadDir used to follow a symlink at the history root. WalkDir follows
	// only real directories, so resolve the root before walking.
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil
	}
	var days []string
	_ = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil || !entry.IsDir() || path == root {
			return nil
		}
		date := strings.TrimPrefix(path, root+string(filepath.Separator))
		switch strings.Count(date, string(filepath.Separator)) {
		case 0:
			if len(date) == 4 && strings.Trim(date, "0123456789") == "" {
				return nil
			}
		case 1:
			if _, err := time.Parse("2006/01", date); err == nil {
				return nil
			}
		case 2:
			if _, err := time.Parse("2006/01/02", date); err == nil {
				days = append(days, path)
			}
		}
		return filepath.SkipDir
	})
	slices.SortFunc(days, func(a, b string) int { return cmp.Compare(b, a) })
	return days
}

func workspaceSessionFile(entry os.DirEntry) bool {
	return entry.Type().IsRegular() && filepath.Ext(entry.Name()) == ".jsonl"
}

func compareWorkspaceHistoryMtime(a, b os.FileInfo) int {
	if order := b.ModTime().Compare(a.ModTime()); order != 0 {
		return order
	}
	return cmp.Compare(b.Name(), a.Name())
}

func recentWorkspaceEntries(ctx context.Context, root string, limit int, directories bool) []os.FileInfo {
	files, _ := os.ReadDir(root)
	var entries []os.FileInfo
	for _, entry := range files {
		if ctx.Err() != nil {
			return nil
		}
		if directories && !entry.IsDir() || !directories && !workspaceSessionFile(entry) {
			continue
		}
		info, err := entry.Info()
		if err == nil && (directories && info.IsDir() || !directories && info.Mode().IsRegular()) {
			entries = append(entries, info)
		}
	}
	slices.SortFunc(entries, compareWorkspaceHistoryMtime)
	return entries[:min(len(entries), limit)]
}

func scanRecentWorkspaceSessions(ctx context.Context, root string, readSession func(string) (string, string), add func(string, string)) {
	for _, dir := range recentWorkspaceEntries(ctx, root, 40, true) {
		path := filepath.Join(root, dir.Name())
		latest := recentWorkspaceEntries(ctx, path, 1, false)
		if ctx.Err() != nil {
			return
		}
		if len(latest) > 0 {
			cwd, timestamp := readSession(filepath.Join(path, latest[0].Name()))
			add(cwd, timestamp)
		}
	}
}

func scanClaudeWorkspaceConfig(ctx context.Context, home string, add func(string, string)) {
	if home == "" || ctx.Err() != nil {
		return
	}
	config, err := readConfig(filepath.Join(home, ".claude.json"), 2<<20, jsonConfig[struct {
		Projects map[string]json.RawMessage
	}])
	if err == nil {
		addWorkspaceProjects(ctx, config.Projects, add)
	}
}

type workspaceRecord struct {
	Type      string          `json:"type"`
	CWD       string          `json:"cwd"`
	Timestamp json.RawMessage `json:"timestamp"`
}

func readClaudeWorkspaceSession(path string) (string, string) {
	raw, err := readFilePrefix(path, 32<<10)
	if err != nil {
		return "", ""
	}
	var fallback string
	lines := 0
	for line := range bytes.Lines(raw) {
		if lines == 16 {
			break
		}
		lines++
		var record struct {
			CWD       string          `json:"cwd"`
			Timestamp json.RawMessage `json:"timestamp"`
		}
		if json.Unmarshal(line, &record) != nil || strings.TrimSpace(record.CWD) == "" {
			continue
		}
		if timestamp := workspaceTimestamp(record.Timestamp); timestamp != "" {
			return record.CWD, timestamp
		}
		fallback = cmp.Or(fallback, record.CWD)
	}
	return fallback, ""
}

func readPiWorkspaceSession(path string) (string, string) {
	var record workspaceRecord
	if _, parsed := readWorkspaceFirstRecord(path, &record); !parsed || record.Type != "session" || record.CWD == "" {
		return "", ""
	}
	return record.CWD, workspaceTimestamp(record.Timestamp)
}

func readWorkspaceFirstRecord(path string, record any) (read, parsed bool) {
	raw, err := readFilePrefix(path, 128<<10)
	if err != nil {
		return false, false
	}
	line, _, _ := bytes.Cut(raw, []byte("\n"))
	return true, json.Unmarshal(line, record) == nil
}

type editorFolder struct {
	Folder string `json:"folder"`
}

type editorWorkspaceStorage struct {
	BackupWorkspaces struct {
		Folders []struct {
			FolderURI string `json:"folderUri"`
		} `json:"folders"`
	} `json:"backupWorkspaces"`
	WindowsState struct {
		LastActiveWindow editorFolder   `json:"lastActiveWindow"`
		OpenedWindows    []editorFolder `json:"openedWindows"`
	} `json:"windowsState"`
	ProfileAssociations struct {
		Workspaces map[string]json.RawMessage `json:"workspaces"`
	} `json:"profileAssociations"`
}

func scanEditorWorkspaceHistory(ctx context.Context, home string, names []string, add func(string, string)) {
	var previous os.FileInfo
	for _, name := range names {
		if ctx.Err() != nil {
			return
		}
		path := filepath.Join(home, "Library", "Application Support", name, "User", "globalStorage", "storage.json")
		info, err := os.Stat(path)
		if err != nil || previous != nil && os.SameFile(previous, info) {
			continue
		}
		raw, err := SafeReadFile(path, 4<<20)
		if err != nil {
			continue
		}
		previous = info
		state, err := jsonConfig[editorWorkspaceStorage](raw)
		if err != nil {
			continue
		}
		addURI := func(uri string) bool {
			if ctx.Err() != nil {
				return false
			}
			add(workspaceURIPath(uri), "")
			return true
		}
		for _, folder := range state.BackupWorkspaces.Folders {
			if !addURI(folder.FolderURI) {
				return
			}
		}
		addURI(state.WindowsState.LastActiveWindow.Folder)
		for _, window := range state.WindowsState.OpenedWindows {
			if !addURI(window.Folder) {
				return
			}
		}
		for uri := range state.ProfileAssociations.Workspaces {
			if !addURI(uri) {
				return
			}
		}
	}
}

func workspaceURIPath(raw string) string {
	u, err := url.Parse(raw)
	_, authority, _ := strings.Cut(raw, ":")
	if err != nil || !strings.EqualFold(u.Scheme, "file") || !strings.HasPrefix(authority, "//") ||
		u.User != nil || u.Host != "" && !strings.EqualFold(u.Host, "localhost") {
		return ""
	}
	path, err := url.PathUnescape(u.EscapedPath())
	if err != nil {
		return ""
	}
	return path
}

// WorkspacePathFilter filters candidate workspace directories using the same
// host-internal, system, credential, and temporary-directory exclusions as
// local host workspace discovery.
type WorkspacePathFilter struct {
	home, temp   []string
	homeExcluded [][3]string
	homeInTemp   bool
}

// NewWorkspacePathFilter constructs a WorkspacePathFilter rooted at home.
// When home is empty, CurrentUserHomeDir is used.
func NewWorkspacePathFilter(home string) WorkspacePathFilter {
	home = strings.TrimSpace(home)
	if home == "" {
		home = CurrentUserHomeDir()
	}
	return newWorkspacePathFilter(home)
}

func newWorkspacePathFilter(home string) WorkspacePathFilter {
	filter := WorkspacePathFilter{home: workspacePathAliases(home)}
	for _, path := range []string{"/tmp", "/private/tmp", "/var/folders", "/private/var/folders", os.TempDir()} {
		filter.temp = append(filter.temp, workspacePathAliases(path)...)
	}
	for _, path := range filter.home {
		filter.homeInTemp = filter.homeInTemp || workspaceUnderAny(path, filter.temp)
		filter.homeExcluded = append(filter.homeExcluded, [3]string{
			filepath.Join(path, "Library"), filepath.Join(path, "Documents", "Codex"), filepath.Join(path, "Documents", "ChatGPT"),
		})
	}
	return filter
}

// Home returns the primary home directory configured on this filter.
func (filter WorkspacePathFilter) Home() string {
	if len(filter.home) > 0 && filter.home[0] != "" {
		return filter.home[0]
	}
	return CurrentUserHomeDir()
}

// IsTCCProtected reports whether raw falls inside a macOS TCC-protected user
// folder (~/Documents, ~/Desktop, ~/Downloads, or ~/Library/Mobile Documents)
// relative to this filter's home directory, using purely lexical checks (zero I/O).
func (filter WorkspacePathFilter) IsTCCProtected(raw string) bool {
	raw = strings.TrimSpace(raw)
	if !filepath.IsAbs(raw) || strings.IndexByte(raw, 0) >= 0 {
		return false
	}
	cleaned := filepath.Clean(raw)
	for _, home := range filter.home {
		if IsTCCProtectedUserPath(cleaned, home) {
			return true
		}
	}
	if len(filter.home) == 0 {
		return IsTCCProtectedUserPath(cleaned, "")
	}
	return false
}

// RejectsLexically reports whether raw is rejected purely lexically (zero I/O):
// non-absolute/NUL paths, macOS TCC-protected user folders, host-internal,
// system, credential, or temporary directories.
func (filter WorkspacePathFilter) RejectsLexically(raw string) bool {
	raw = strings.TrimSpace(raw)
	if !filepath.IsAbs(raw) || strings.IndexByte(raw, 0) >= 0 {
		return true
	}
	cleaned := filepath.Clean(raw)
	if filter.IsTCCProtected(cleaned) || filter.excludedLexical(cleaned) {
		return true
	}
	inTemp := workspaceUnderAnyLexical(cleaned, filter.temp)
	inTempHome := filter.homeInTemp && workspaceUnderAnyLexical(cleaned, filter.home)
	return inTemp && !inTempHome
}

// AllowsDirectory reports whether raw is an existing absolute directory that
// passes the filter's host-internal, system, credential, and temp exclusions.
func (filter WorkspacePathFilter) AllowsDirectory(raw string) bool {
	raw = strings.TrimSpace(raw)
	if !filepath.IsAbs(raw) || strings.IndexByte(raw, 0) >= 0 {
		return false
	}
	_, ok := filter.allowedDirectory(filepath.Clean(raw))
	return ok
}

// ResolveWorkspace validates raw against the filter and, when it sits inside a
// Git repository, climbs to the enclosing repository root while re-checking the
// root against the same exclusions.
func (filter WorkspacePathFilter) ResolveWorkspace(raw string) (path, canonical string, ok bool) {
	return filter.workspace(raw)
}

func workspacePathAliases(path string) []string {
	if path == "" {
		return nil
	}
	path = filepath.Clean(path)
	if resolved, err := filepath.EvalSymlinks(path); err == nil && resolved != path {
		return []string{path, resolved}
	}
	return []string{path}
}

func workspaceRelativePath(root, path string) (string, bool) {
	if root == path {
		return "", true
	}
	separator := string(filepath.Separator)
	prefix := strings.TrimSuffix(root, separator)
	if relative, ok := strings.CutPrefix(path, prefix+separator); ok {
		return relative, true
	}
	// On a case-insensitive volume the caller can spell any ancestor differently.
	if len(path) < len(prefix) || !strings.EqualFold(prefix, path[:len(prefix)]) {
		return "", false
	}
	remainder := path[len(prefix):]
	if remainder != "" && !strings.HasPrefix(remainder, separator) {
		return "", false
	}
	if !sameWorkspaceDirectory(root, path[:len(prefix)]) {
		return "", false
	}
	return strings.TrimPrefix(remainder, separator), true
}

func workspaceUnderAny(path string, roots []string) bool {
	return slices.ContainsFunc(roots, func(root string) bool {
		_, under := workspaceRelativePath(root, path)
		return under
	})
}

func (filter WorkspacePathFilter) workspace(raw string) (path, canonical string, ok bool) {
	raw = strings.TrimSpace(raw)
	if !filepath.IsAbs(raw) || strings.IndexByte(raw, 0) >= 0 {
		return "", "", false
	}
	path = filepath.Clean(raw)
	canonical, ok = filter.allowedDirectory(path)
	if !ok {
		return "", "", false
	}
	canonicalRoot := filter.repoRoot(canonical)
	if canonicalRoot == "" {
		return path, canonical, true
	}
	if path != canonical {
		logicalRoot := filter.repoRoot(path)
		if logicalRoot != "" {
			if resolved, allowed := filter.allowedDirectory(logicalRoot); allowed && sameWorkspaceDirectory(resolved, canonicalRoot) {
				return logicalRoot, resolved, true
			}
		}
	}
	canonical, ok = filter.allowedDirectory(canonicalRoot)
	return canonicalRoot, canonical, ok
}

func sameWorkspaceDirectory(a, b string) bool {
	if a == b {
		return true
	}
	first, err := os.Stat(a)
	if err != nil {
		return false
	}
	second, err := os.Stat(b)
	return err == nil && os.SameFile(first, second)
}

func workspaceRelativePathLexical(root, path string) (string, bool) {
	if runtime.GOOS == "darwin" {
		normRoot := normalizeLexicalPathForTCC(root, runtime.GOOS)
		normPath := normalizeLexicalPathForTCC(path, runtime.GOOS)
		if normRoot != "" && normPath != "" {
			return lexicalRelativeUnderRoot(normRoot, normPath, true)
		}
	}
	return lexicalRelativeUnderRoot(root, path, runtime.GOOS == "darwin")
}

func workspaceUnderAnyLexical(path string, roots []string) bool {
	return slices.ContainsFunc(roots, func(root string) bool {
		_, under := workspaceRelativePathLexical(root, path)
		return under
	})
}

func (filter WorkspacePathFilter) allowedDirectory(path string) (string, bool) {
	if filter.RejectsLexically(path) {
		return "", false
	}
	info, err := ProbeStat(path)
	if err != nil || !info.IsDir() {
		return "", false
	}
	canonical, err := ProbeEvalSymlinks(path)
	if err != nil || filter.RejectsLexically(canonical) || filter.excluded(path) || filter.excluded(canonical) {
		return "", false
	}
	inTemp := workspaceUnderAnyLexical(path, filter.temp) || workspaceUnderAnyLexical(canonical, filter.temp)
	// A home rooted in a temp directory exempts only paths that stay inside it.
	inTempHome := filter.homeInTemp && workspaceUnderAnyLexical(path, filter.home) && workspaceUnderAnyLexical(canonical, filter.home)
	return canonical, !inTemp || inTempHome
}

var workspaceSystemRoots = []string{
	"/System", "/usr", "/bin", "/sbin", "/etc", "/Library", "/Applications", "/private/etc",
	"/dev", "/proc", "/sys", "/opt/homebrew",
}

func (filter WorkspacePathFilter) excludedLexical(path string) bool {
	if path == string(filepath.Separator) {
		return true
	}
	relative := path
	for i, home := range filter.home {
		if child, underHome := workspaceRelativePathLexical(home, path); underHome {
			if child == "" || workspaceUnderAnyLexical(path, filter.homeExcluded[i][:]) {
				return true
			}
			relative = child
			break
		}
	}
	if workspaceUnderAnyLexical(path, workspaceSystemRoots) {
		return true
	}
	if _, underPrivateVar := workspaceRelativePathLexical("/private/var", path); underPrivateVar && !(filter.homeInTemp && relative != path) {
		return true
	}
	for _, segment := range splitPath(relative) {
		blocked := strings.ToLower(segment)
		switch blocked {
		case ".local", ".cache", ".trash", ".memlane", ".codex", ".claude", ".trae", ".trae-cn",
			".pi", ".gemini", ".cursor", ".opencode", "node_modules", ".worktrees", "worktrees",
			".ssh", ".gnupg", ".aws", ".kube", ".docker", ".npm", ".cargo", ".rustup", ".nvm", ".pyenv":
			if blocked == ".trash" {
				blocked = ".Trash"
			}
			if segment == blocked || runtime.GOOS == "darwin" {
				return true
			}
		}
	}
	return false
}

func (filter WorkspacePathFilter) excluded(path string) bool {
	if filter.excludedLexical(path) {
		return true
	}
	if runtime.GOOS == "darwin" {
		return false
	}
	relative := path
	parent := string(filepath.Separator)
	for i, home := range filter.home {
		if child, underHome := workspaceRelativePath(home, path); underHome {
			if child == "" || workspaceUnderAny(path, filter.homeExcluded[i][:]) {
				return true
			}
			relative = child
			parent = home
			break
		}
	}
	for _, segment := range splitPath(relative) {
		dir := filepath.Join(parent, segment)
		blocked := strings.ToLower(segment)
		switch blocked {
		case ".local", ".cache", ".trash", ".memlane", ".codex", ".claude", ".trae", ".trae-cn",
			".pi", ".gemini", ".cursor", ".opencode", "node_modules", ".worktrees", "worktrees",
			".ssh", ".gnupg", ".aws", ".kube", ".docker", ".npm", ".cargo", ".rustup", ".nvm", ".pyenv":
			if blocked == ".trash" {
				blocked = ".Trash"
			}
			if segment == blocked || sameWorkspaceDirectory(dir, filepath.Join(parent, blocked)) {
				return true
			}
		}
		parent = dir
	}
	return false
}

func (filter WorkspacePathFilter) repoRoot(path string) string {
	for {
		parent := filepath.Dir(path)
		if parent == path || filter.IsTCCProtected(path) || slices.ContainsFunc(filter.home, func(home string) bool {
			if runtime.GOOS == "darwin" {
				rel, ok := workspaceRelativePathLexical(home, path)
				return ok && rel == ""
			}
			return strings.EqualFold(home, path) && sameWorkspaceDirectory(home, path)
		}) {
			return ""
		}
		if _, err := ProbeLstat(filepath.Join(path, ".git")); err == nil {
			return path
		}
		path = parent
	}
}
