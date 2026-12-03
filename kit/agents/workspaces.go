package agents

import (
	"bytes"
	"cmp"
	"encoding/json"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"slices"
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
func DiscoverHostWorkspaces(opts DiscoveryOptions) []HostWorkspace {
	opts = normalizeDiscovery(opts)
	kinds := AllowedKinds()
	if len(opts.Kinds) > 0 {
		kinds = NormalizeKinds(opts.Kinds)
	}

	filter := newWorkspacePathFilter(opts.Home)
	workspaces := make(map[string]HostWorkspace)
	for _, kind := range kinds {
		profile := func() string {
			spec, _ := HostSpecification(kind)
			return profileDir(spec, opts)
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
		switch kind {
		case HostCodex:
			if dir := profile(); dir != "" {
				scanCodexWorkspaceHistory(dir, add)
			}
		case HostClaudeCode:
			scanClaudeWorkspaceHistory(opts.Home, profile(), add)
		case HostTraeIDE, HostCursor:
			if opts.Home != "" {
				scanEditorWorkspaceHistory(opts.Home, kind, add)
			}
		case HostPi:
			if dir := profile(); dir != "" {
				scanRecentWorkspaceSessions(filepath.Join(dir, "sessions"), readPiWorkspaceSession, add)
			}
		}
	}

	var result []HostWorkspace
	for _, workspace := range workspaces {
		result = append(result, workspace)
	}
	slices.SortFunc(result, compareHostWorkspaces)
	return result[:min(len(result), 30)]
}

func compareHostWorkspaces(a, b HostWorkspace) int {
	if a.LastSeenAt != b.LastSeenAt {
		if a.LastSeenAt == "" {
			return 1
		}
		if b.LastSeenAt == "" {
			return -1
		}
		aTime, _ := time.Parse(time.RFC3339, a.LastSeenAt)
		bTime, _ := time.Parse(time.RFC3339, b.LastSeenAt)
		if order := bTime.Compare(aTime); order != 0 {
			return order
		}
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
	file, err := openRegular(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return io.ReadAll(io.LimitReader(file, maxBytes))
}

func scanCodexWorkspaceHistory(profile string, add func(string, string)) {
	scanCodexWorkspaceSessions(filepath.Join(profile, "sessions"), add)
	raw, err := SafeReadFile(filepath.Join(profile, "config.toml"), 512<<10)
	if err != nil {
		return
	}
	if config, err := ParseTOML(raw); err == nil {
		projects, _ := config["projects"].(map[string]any)
		for path := range projects {
			add(path, "")
		}
		return
	}

	for line := range strings.SplitSeq(string(raw), "\n") {
		p := tomlParser{s: line}
		p.space(false)
		if !p.take('[') {
			continue
		}
		keys, err := p.key()
		if err != nil || len(keys) != 2 || keys[0] != "projects" || !p.take(']') {
			continue
		}
		p.space(false)
		if p.i == len(p.s) || p.at() == '#' {
			add(keys[1], "")
		}
	}
}

func scanCodexWorkspaceSessions(root string, add func(string, string)) {
	remaining := 60
	for _, year := range workspaceDateDirs(root, 4) {
		yearDir := filepath.Join(root, year)
		for _, month := range workspaceDateDirs(yearDir, 2) {
			monthDir := filepath.Join(yearDir, month)
			for _, day := range workspaceDateDirs(monthDir, 2) {
				if _, err := time.Parse("2006/01/02", year+"/"+month+"/"+day); err != nil {
					continue
				}
				dayDir := filepath.Join(monthDir, day)
				files := workspaceHistoryEntries(dayDir, false)
				for _, file := range files[:min(len(files), remaining)] {
					var record struct {
						Type      string          `json:"type"`
						Timestamp json.RawMessage `json:"timestamp"`
						Payload   struct {
							CWD string `json:"cwd"`
						} `json:"payload"`
					}
					if readWorkspaceFirstRecord(filepath.Join(dayDir, file.Name()), &record) && record.Type == "session_meta" && record.Payload.CWD != "" {
						add(record.Payload.CWD, workspaceTimestamp(record.Timestamp))
					}
					remaining--
				}
				if remaining == 0 {
					return
				}
			}
		}
	}
}

func workspaceDateDirs(dir string, digits int) []string {
	entries, _ := os.ReadDir(dir)
	var names []string
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() && len(name) == digits && strings.Trim(name, "0123456789") == "" {
			names = append(names, name)
		}
	}
	slices.Reverse(names) // os.ReadDir returns entries in name order.
	return names
}

func workspaceHistoryEntries(dir string, directories bool) []os.FileInfo {
	entries, _ := os.ReadDir(dir)
	var result []os.FileInfo
	for _, entry := range entries {
		if directories != entry.IsDir() || !directories && filepath.Ext(entry.Name()) != ".jsonl" {
			continue
		}
		info, err := entry.Info()
		if err == nil && (info.IsDir() || info.Mode().IsRegular()) {
			result = append(result, info)
		}
	}
	slices.SortFunc(result, func(a, b os.FileInfo) int {
		if order := b.ModTime().Compare(a.ModTime()); order != 0 {
			return order
		}
		return cmp.Compare(b.Name(), a.Name())
	})
	return result
}

func scanRecentWorkspaceSessions(root string, readSession func(string) (string, string), add func(string, string)) {
	dirs := workspaceHistoryEntries(root, true)
	for _, dir := range dirs[:min(len(dirs), 40)] {
		path := filepath.Join(root, dir.Name())
		files := workspaceHistoryEntries(path, false)
		if len(files) > 0 {
			cwd, timestamp := readSession(filepath.Join(path, files[0].Name()))
			add(cwd, timestamp)
		}
	}
}

func scanClaudeWorkspaceHistory(home, profile string, add func(string, string)) {
	if home != "" {
		var config struct {
			Projects map[string]json.RawMessage `json:"projects"`
		}
		raw, err := SafeReadFile(filepath.Join(home, ".claude.json"), 2<<20)
		if err == nil && json.Unmarshal(raw, &config) == nil {
			for path := range config.Projects {
				add(path, "")
			}
		}
	}
	if profile != "" {
		scanRecentWorkspaceSessions(filepath.Join(profile, "projects"), readClaudeWorkspaceSession, add)
	}
}

func readClaudeWorkspaceSession(path string) (string, string) {
	raw, err := readFilePrefix(path, 32<<10)
	if err != nil {
		return "", ""
	}
	var fallback string
	for range 16 {
		line, rest, more := bytes.Cut(raw, []byte("\n"))
		var record struct {
			CWD       string          `json:"cwd"`
			Timestamp json.RawMessage `json:"timestamp"`
		}
		if json.Unmarshal(line, &record) == nil && strings.TrimSpace(record.CWD) != "" {
			if timestamp := workspaceTimestamp(record.Timestamp); timestamp != "" {
				return record.CWD, timestamp
			}
			if fallback == "" {
				fallback = record.CWD
			}
		}
		if !more {
			break
		}
		raw = rest
	}
	return fallback, ""
}

func readPiWorkspaceSession(path string) (string, string) {
	var record struct {
		Type      string          `json:"type"`
		CWD       string          `json:"cwd"`
		Timestamp json.RawMessage `json:"timestamp"`
	}
	if !readWorkspaceFirstRecord(path, &record) || record.Type != "session" || record.CWD == "" {
		return "", ""
	}
	return record.CWD, workspaceTimestamp(record.Timestamp)
}

func readWorkspaceFirstRecord(path string, record any) bool {
	raw, err := readFilePrefix(path, 8<<10)
	if err != nil {
		return false
	}
	line, _, _ := bytes.Cut(raw, []byte("\n"))
	return json.Unmarshal(line, record) == nil
}

func scanEditorWorkspaceHistory(home, kind string, add func(string, string)) {
	names := []string{"Cursor"}
	if kind == HostTraeIDE {
		names = []string{"Trae CN", "TRAE CN"}
	}
	var previous os.FileInfo
	for _, name := range names {
		path := filepath.Join(home, "Library", "Application Support", name, "User", "globalStorage", "storage.json")
		info, err := os.Stat(path)
		if err != nil || previous != nil && os.SameFile(previous, info) {
			continue
		}
		previous = info
		raw, err := SafeReadFile(path, 4<<20)
		if err != nil {
			continue
		}
		var state struct {
			BackupWorkspaces struct {
				Folders []struct {
					FolderURI string `json:"folderUri"`
				} `json:"folders"`
			} `json:"backupWorkspaces"`
			WindowsState struct {
				LastActiveWindow struct {
					Folder string `json:"folder"`
				} `json:"lastActiveWindow"`
				OpenedWindows []struct {
					Folder string `json:"folder"`
				} `json:"openedWindows"`
			} `json:"windowsState"`
			ProfileAssociations struct {
				Workspaces map[string]json.RawMessage `json:"workspaces"`
			} `json:"profileAssociations"`
		}
		if json.Unmarshal(raw, &state) != nil {
			continue
		}
		for _, folder := range state.BackupWorkspaces.Folders {
			add(workspaceURIPath(folder.FolderURI), "")
		}
		add(workspaceURIPath(state.WindowsState.LastActiveWindow.Folder), "")
		for _, window := range state.WindowsState.OpenedWindows {
			add(workspaceURIPath(window.Folder), "")
		}
		for uri := range state.ProfileAssociations.Workspaces {
			add(workspaceURIPath(uri), "")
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

type workspacePathFilter struct {
	home, temp []string
	homeInTemp bool
}

func newWorkspacePathFilter(home string) workspacePathFilter {
	filter := workspacePathFilter{home: workspacePathAliases(home)}
	for _, path := range []string{"/tmp", "/private/tmp", "/var/folders", "/private/var/folders", os.TempDir()} {
		filter.temp = append(filter.temp, workspacePathAliases(path)...)
	}
	for _, path := range filter.home {
		filter.homeInTemp = filter.homeInTemp || workspaceUnderAny(path, filter.temp)
	}
	return filter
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
	return strings.CutPrefix(path, strings.TrimSuffix(root, separator)+separator)
}

func workspaceUnderAny(path string, roots []string) bool {
	for _, root := range roots {
		if _, ok := workspaceRelativePath(root, path); ok {
			return true
		}
	}
	return false
}

func (filter workspacePathFilter) workspace(raw string) (path, canonical string, ok bool) {
	raw = strings.TrimSpace(raw)
	if !filepath.IsAbs(raw) || strings.IndexByte(raw, 0) >= 0 {
		return "", "", false
	}
	path = filepath.Clean(raw)
	canonical, ok = filter.allowedDirectory(path)
	if !ok {
		return "", "", false
	}
	root := filter.repoRoot(path)
	if root == "" && canonical != path {
		// A symlink to a repo subdirectory can hide its enclosing .git marker.
		root = filter.repoRoot(canonical)
	}
	if root != "" && root != path {
		path = root
		canonical, ok = filter.allowedDirectory(path)
	}
	return path, canonical, ok
}

func (filter workspacePathFilter) allowedDirectory(path string) (string, bool) {
	info, err := os.Stat(path)
	if err != nil || !info.IsDir() {
		return "", false
	}
	canonical, err := filepath.EvalSymlinks(path)
	if err != nil || filter.excluded(path) || filter.excluded(canonical) {
		return "", false
	}
	inTemp := workspaceUnderAny(path, filter.temp) || workspaceUnderAny(canonical, filter.temp)
	// A home rooted in a temp directory exempts only paths that stay inside it.
	inTempHome := filter.homeInTemp && workspaceUnderAny(path, filter.home) && workspaceUnderAny(canonical, filter.home)
	return canonical, !inTemp || inTempHome
}

func (filter workspacePathFilter) excluded(path string) bool {
	if path == string(filepath.Separator) || slices.Contains(filter.home, path) {
		return true
	}
	relative := path
	for _, home := range filter.home {
		if child, underHome := workspaceRelativePath(home, path); underHome {
			relative = child
			break
		}
	}
	if relative != path {
		for _, dir := range []string{"Library", filepath.Join("Documents", "Codex"), filepath.Join("Documents", "ChatGPT")} {
			if _, underDir := workspaceRelativePath(dir, relative); underDir {
				return true
			}
		}
	}
	for _, segment := range splitPath(relative) {
		switch segment {
		case ".local", ".cache", ".Trash", ".memlane", ".codex", ".claude", ".trae", ".trae-cn",
			".pi", ".gemini", ".cursor", ".opencode", "node_modules", ".worktrees", "worktrees":
			return true
		}
	}
	return false
}

func (filter workspacePathFilter) repoRoot(path string) string {
	for {
		parent := filepath.Dir(path)
		if parent == path || slices.Contains(filter.home, path) {
			return ""
		}
		if _, err := os.Lstat(filepath.Join(path, ".git")); err == nil {
			return path
		}
		path = parent
	}
}
