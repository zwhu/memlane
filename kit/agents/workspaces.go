package agents

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"io"
	"iter"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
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

	filter := newWorkspacePathFilter(opts.Home)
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
		switch kind {
		case HostCodex, HostClaudeCode, HostPi:
			scanProfileWorkspaceHistory(ctx, opts, kind, extraProfiles[kind], add)
		case HostTraeIDE, HostCursor:
			if opts.Home != "" {
				scanEditorWorkspaceHistory(ctx, opts.Home, kind, add)
			}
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
		info, err := os.Stat(workspace.Path)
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
	if kind == HostClaudeCode {
		scanClaudeWorkspaceConfig(ctx, opts.Home, add)
	}
	if ctx.Err() != nil {
		return
	}
	spec, _ := hostSpecification(kind)
	profiles := append([]string{profileDir(spec, opts)}, extraProfiles...)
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
		switch kind {
		case HostCodex:
			scanCodexWorkspaceHistory(ctx, resolved, add)
		case HostClaudeCode:
			scanRecentWorkspaceSessions(ctx, filepath.Join(resolved, "projects"), readClaudeWorkspaceSession, add)
		case HostPi:
			scanRecentWorkspaceSessions(ctx, filepath.Join(resolved, "sessions"), readPiWorkspaceSession, add)
		}
	}
}

// FileIdentitySet tracks filesystem objects across different path spellings.
// Its zero value is ready to use.
type FileIdentitySet struct {
	unix  map[[2]uint64]struct{}
	other []os.FileInfo
}

func unixFileIdentity(info os.FileInfo) ([2]uint64, bool) {
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		return [2]uint64{uint64(stat.Dev), uint64(stat.Ino)}, true
	}
	return [2]uint64{}, false
}

// Contains reports whether the set already contains the file's identity.
func (s *FileIdentitySet) Contains(info os.FileInfo) bool {
	if id, ok := unixFileIdentity(info); ok {
		_, found := s.unix[id]
		return found
	}
	return slices.ContainsFunc(s.other, func(old os.FileInfo) bool { return os.SameFile(old, info) })
}

// Add records the file's identity and reports whether it was new.
func (s *FileIdentitySet) Add(info os.FileInfo) bool {
	if s.Contains(info) {
		return false
	}
	if id, ok := unixFileIdentity(info); ok {
		if s.unix == nil {
			s.unix = make(map[[2]uint64]struct{})
		}
		s.unix[id] = struct{}{}
	} else {
		s.other = append(s.other, info)
	}
	return true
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

func scanCodexWorkspaceHistory(ctx context.Context, profile string, add func(string, string)) {
	scanCodexWorkspaceSessions(ctx, filepath.Join(profile, "sessions"), add)
	if ctx.Err() != nil {
		return
	}
	config, _ := readConfig(filepath.Join(profile, "config.toml"), 512<<10, ParseTOML)
	projects, _ := config["projects"].(map[string]any)
	addWorkspaceProjects(ctx, projects, add)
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
	for day := range codexWorkspaceDays(ctx, root) {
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

func codexWorkspaceDays(ctx context.Context, root string) iter.Seq[string] {
	return func(yield func(string) bool) {
		for _, year := range workspaceDateDirs(ctx, root, 4) {
			for _, month := range workspaceDateDirs(ctx, filepath.Join(root, year), 2) {
				for _, day := range workspaceDateDirs(ctx, filepath.Join(root, year, month), 2) {
					date := year + "/" + month + "/" + day
					if _, err := time.Parse("2006/01/02", date); err == nil && !yield(filepath.Join(root, date)) {
						return
					}
				}
			}
		}
	}
}

func workspaceSessionFile(entry os.DirEntry) bool {
	return entry.Type().IsRegular() && filepath.Ext(entry.Name()) == ".jsonl"
}

func workspaceDateDirs(ctx context.Context, dir string, digits int) []string {
	if ctx.Err() != nil {
		return nil
	}
	entries, _ := os.ReadDir(dir)
	var names []string
	for i := len(entries) - 1; i >= 0; i-- {
		if ctx.Err() != nil {
			return nil
		}
		entry := entries[i]
		name := entry.Name()
		if entry.IsDir() && len(name) == digits && strings.Trim(name, "0123456789") == "" {
			names = append(names, name)
		}
	}
	return names
}

// Read directory entries in batches without sorting or retaining the full directory.
func workspaceHistoryDirEntries(ctx context.Context, path string) iter.Seq[os.DirEntry] {
	return func(yield func(os.DirEntry) bool) {
		if ctx.Err() != nil {
			return
		}
		dir, err := os.OpenFile(path, os.O_RDONLY|syscall.O_DIRECTORY, 0)
		if err != nil {
			return
		}
		defer dir.Close()
		for ctx.Err() == nil {
			entries, err := dir.ReadDir(128)
			for _, entry := range entries {
				if ctx.Err() != nil || !yield(entry) {
					return
				}
			}
			if err != nil {
				return
			}
		}
	}
}

func compareWorkspaceHistoryMtime(a, b os.FileInfo) int {
	if order := b.ModTime().Compare(a.ModTime()); order != 0 {
		return order
	}
	return cmp.Compare(b.Name(), a.Name())
}

func recentWorkspaceSessionDirs(ctx context.Context, root string) []os.FileInfo {
	const limit = 40
	dirs := make([]os.FileInfo, 0, limit)
	for entry := range workspaceHistoryDirEntries(ctx, root) {
		if !entry.IsDir() {
			continue
		}
		info, err := entry.Info()
		if err != nil || !info.IsDir() {
			continue
		}
		index, _ := slices.BinarySearchFunc(dirs, info, compareWorkspaceHistoryMtime)
		if index < limit {
			if len(dirs) == limit {
				dirs = dirs[:limit-1]
			}
			dirs = slices.Insert(dirs, index, info)
		}
	}
	return dirs
}

func newestWorkspaceSession(ctx context.Context, path string) os.FileInfo {
	var newest os.FileInfo
	for entry := range workspaceHistoryDirEntries(ctx, path) {
		if !workspaceSessionFile(entry) {
			continue
		}
		info, err := entry.Info()
		if err == nil && info.Mode().IsRegular() && (newest == nil || compareWorkspaceHistoryMtime(info, newest) < 0) {
			newest = info
		}
	}
	return newest
}

func scanRecentWorkspaceSessions(ctx context.Context, root string, readSession func(string) (string, string), add func(string, string)) {
	for _, dir := range recentWorkspaceSessionDirs(ctx, root) {
		path := filepath.Join(root, dir.Name())
		file := newestWorkspaceSession(ctx, path)
		if ctx.Err() != nil {
			return
		}
		if file != nil {
			cwd, timestamp := readSession(filepath.Join(path, file.Name()))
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

type editorWorkspaceStorage struct {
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

func scanEditorWorkspaceHistory(ctx context.Context, home, kind string, add func(string, string)) {
	names := []string{"Cursor"}
	if kind == HostTraeIDE {
		names = []string{"Trae CN", "TRAE CN"}
	}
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
		for _, folder := range state.BackupWorkspaces.Folders {
			if ctx.Err() != nil {
				return
			}
			add(workspaceURIPath(folder.FolderURI), "")
		}
		add(workspaceURIPath(state.WindowsState.LastActiveWindow.Folder), "")
		for _, window := range state.WindowsState.OpenedWindows {
			if ctx.Err() != nil {
				return
			}
			add(workspaceURIPath(window.Folder), "")
		}
		for uri := range state.ProfileAssociations.Workspaces {
			if ctx.Err() != nil {
				return
			}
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
	first, firstErr := os.Stat(a)
	second, secondErr := os.Stat(b)
	return firstErr == nil && secondErr == nil && os.SameFile(first, second)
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
	if path == string(filepath.Separator) {
		return true
	}
	relative := path
	parent := string(filepath.Separator)
	for _, home := range filter.home {
		if child, underHome := workspaceRelativePath(home, path); underHome {
			if child == "" || workspaceUnderAny(path, []string{
				filepath.Join(home, "Library"), filepath.Join(home, "Documents", "Codex"), filepath.Join(home, "Documents", "ChatGPT"),
			}) {
				return true
			}
			relative = child
			parent = home
			break
		}
	}
	if workspaceUnderAny(path, []string{
		"/System", "/usr", "/bin", "/sbin", "/etc", "/Library", "/Applications", "/private/etc",
		"/dev", "/proc", "/sys", "/opt/homebrew",
	}) {
		return true
	}
	if _, underPrivateVar := workspaceRelativePath("/private/var", path); underPrivateVar && !(filter.homeInTemp && relative != path) {
		return true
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

func (filter workspacePathFilter) repoRoot(path string) string {
	for {
		parent := filepath.Dir(path)
		if parent == path || slices.ContainsFunc(filter.home, func(home string) bool {
			return strings.EqualFold(home, path) && sameWorkspaceDirectory(home, path)
		}) {
			return ""
		}
		if _, err := os.Lstat(filepath.Join(path, ".git")); err == nil {
			return path
		}
		path = parent
	}
}
