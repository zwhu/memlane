package history

import (
	"cmp"
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/zwhu/memlane/kit/agents"
)

var ephemeralWorkspaceMarkers = []string{
	"memlane-profile-",
	"memlane-task-",
	"memlane-carbon-",
	"memlane-agy-",
	"memlane-bridge",
	"memlane-codex-",
	"memlane-pi-",
	"memlane-trae-",
	"agy-profile-probe",
	"agy-init-",
}

var excludedSystemRoots = []string{
	"/System",
	"/usr",
	"/bin",
	"/sbin",
	"/etc",
	"/Library",
	"/Applications",
	"/private/etc",
	"/dev",
	"/proc",
	"/sys",
	"/opt/homebrew",
}

// ScanSources discovers deterministic plain-JSONL transcript files across the
// selected local Coding Agents without modifying any host directory or database.
func ScanSources(ctx context.Context, opts ScanOptions) ([]SourceFile, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	disc := opts.Discovery
	if strings.TrimSpace(disc.Home) == "" {
		if home := agents.CurrentUserHomeDir(); home != "" {
			disc.Home = home
		}
	}

	kinds := normalizeRequestedKinds(opts.Kinds)
	if len(kinds) == 0 {
		return nil, nil
	}

	wsCheck := newWorkspaceProbeFilter(disc.Home)
	var (
		seenFiles agents.FileIdentitySet
		out       []SourceFile
	)

	for _, kind := range kinds {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		profiles := collectCandidateProfiles(kind, disc, opts.ExtraProfiles)
		for _, profile := range profiles {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			var (
				found []SourceFile
				err   error
			)
			switch kind {
			case agents.HostCodex:
				found, err = scanCodexProfile(ctx, agents.HostCodex, profile, opts.IncludeSubagent, wsCheck, &seenFiles)
			case agents.HostTraeX:
				found, err = scanCodexProfile(ctx, agents.HostTraeX, profile, opts.IncludeSubagent, wsCheck, &seenFiles)
			case agents.HostClaudeCode:
				found, err = scanClaudeProfile(ctx, profile, opts.IncludeSubagent, wsCheck, &seenFiles)
			case agents.HostPi:
				found, err = scanPiProfile(ctx, profile, wsCheck, &seenFiles)
			case agents.HostAntigravity:
				found, err = scanAntigravityProfile(ctx, profile, opts.IncludeSubagent, wsCheck, &seenFiles)
			}
			if err != nil {
				return nil, err
			}
			out = append(out, found...)
		}
	}

	slices.SortFunc(out, func(a, b SourceFile) int {
		if order := cmp.Compare(b.MtimeNS, a.MtimeNS); order != 0 {
			return order
		}
		if order := cmp.Compare(a.AgentKind, b.AgentKind); order != 0 {
			return order
		}
		return cmp.Compare(a.SourcePath, b.SourcePath)
	})
	return out, nil
}

func normalizeRequestedKinds(requested []AgentKind) []AgentKind {
	supported := SupportedKinds()
	if requested == nil {
		return supported
	}
	if len(requested) == 0 {
		return supported
	}
	want := make(map[AgentKind]bool, len(requested))
	for _, k := range requested {
		want[NormalizeAgentKind(k)] = true
	}
	var out []AgentKind
	for _, k := range supported {
		if want[k] {
			out = append(out, k)
		}
	}
	return out
}

func collectCandidateProfiles(kind AgentKind, disc agents.DiscoveryOptions, extra map[string][]string) []string {
	var raw []string
	if runtime := agents.ResolveHostRuntime(kind, disc); runtime.ProfileDir != "" {
		raw = append(raw, runtime.ProfileDir)
	}
	if def := agents.DefaultProfileDir(kind, disc); def != "" {
		raw = append(raw, def)
	}
	for k, list := range extra {
		if NormalizeAgentKind(k) == kind {
			raw = append(raw, list...)
		}
	}
	if kind == agents.HostTraeX {
		var expanded []string
		for _, candidate := range raw {
			trimmed := strings.TrimSpace(candidate)
			if trimmed == "" {
				continue
			}
			cleaned := filepath.Clean(trimmed)
			expanded = append(expanded, cleaned)
			if filepath.Base(cleaned) != "cli" {
				expanded = append(expanded, filepath.Join(cleaned, "cli"))
			}
		}
		raw = expanded
	}

	var (
		seenPaths  = make(map[string]bool, len(raw))
		identities agents.FileIdentitySet
		profiles   []string
	)
	for _, candidate := range raw {
		candidate = strings.TrimSpace(candidate)
		if candidate == "" {
			continue
		}
		cleaned := filepath.Clean(candidate)
		if !filepath.IsAbs(cleaned) || seenPaths[cleaned] {
			continue
		}
		seenPaths[cleaned] = true
		resolved, err := filepath.EvalSymlinks(cleaned)
		if err != nil {
			continue
		}
		info, err := os.Stat(resolved)
		if err != nil || !info.IsDir() || !identities.Add(info) {
			continue
		}
		profiles = append(profiles, resolved)
	}
	return profiles
}

func isNonBTWSubagent(parentSessionID, role string) bool {
	parentSessionID = strings.TrimSpace(parentSessionID)
	role = strings.TrimSpace(role)
	return (parentSessionID != "" || role != "") && !strings.EqualFold(role, "btw")
}

func walkRegularJSONLFiles(ctx context.Context, root string, visit func(filePath string, relSlash string) error) error {
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil
	}
	info, err := os.Stat(resolvedRoot)
	if err != nil || !info.IsDir() {
		return nil
	}
	return filepath.WalkDir(resolvedRoot, func(filePath string, entry fs.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil {
			return nil
		}
		if filePath == resolvedRoot {
			return nil
		}
		if entry.Type()&os.ModeSymlink != 0 {
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if entry.IsDir() {
			return nil
		}
		if !entry.Type().IsRegular() || !strings.EqualFold(filepath.Ext(entry.Name()), ".jsonl") {
			return nil
		}
		rel, relErr := filepath.Rel(resolvedRoot, filePath)
		if relErr != nil {
			return nil
		}
		return visit(filePath, filepath.ToSlash(rel))
	})
}

func inspectSourceHeader(filePath string, seenFiles *agents.FileIdentitySet) (SourceFile, []byte, bool) {
	f, info, err := openRegularNoFollow(filePath)
	if err != nil {
		return SourceFile{}, nil, false
	}
	defer f.Close()
	if seenFiles != nil && !seenFiles.Add(info) {
		return SourceFile{}, nil, false
	}
	size := info.Size()
	head, err := readAtBounded(f, 0, min(size, maxHeaderPeekBytes))
	if err != nil {
		return SourceFile{}, nil, false
	}
	dev, ino := statDeviceInode(info)
	headSum := agents.SHA256Hex(head[:min(int64(len(head)), headFingerprintBytes)])
	return SourceFile{
		SourcePath:      filepath.Clean(filePath),
		Device:          dev,
		Inode:           ino,
		FileSize:        size,
		MtimeNS:         info.ModTime().UnixNano(),
		HeadFingerprint: headSum,
	}, head, true
}

type workspaceProbeFilter struct {
	rawHome      string
	homes        []string
	temps        []string
	homeExcluded [][3]string
	homeInTemp   bool
}

func newWorkspaceProbeFilter(home string) workspaceProbeFilter {
	f := workspaceProbeFilter{
		rawHome: strings.TrimSpace(home),
		homes:   pathAliases(home),
	}
	for _, p := range []string{"/tmp", "/private/tmp", "/var/folders", "/private/var/folders", os.TempDir()} {
		f.temps = append(f.temps, pathAliases(p)...)
	}
	for _, h := range f.homes {
		f.homeInTemp = f.homeInTemp || pathUnderAny(h, f.temps)
		f.homeExcluded = append(f.homeExcluded, [3]string{
			filepath.Join(h, "Library"),
			filepath.Join(h, "Documents", "Codex"),
			filepath.Join(h, "Documents", "ChatGPT"),
		})
	}
	return f
}

func (f workspaceProbeFilter) isTCCProtected(p string) bool {
	for _, h := range f.homes {
		if agents.IsTCCProtectedUserPath(p, h) {
			return true
		}
	}
	if f.rawHome != "" {
		return agents.IsTCCProtectedUserPath(p, f.rawHome)
	}
	return agents.IsTCCProtectedUserPath(p, "")
}

func (f workspaceProbeFilter) excludes(rawPath string) bool {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" {
		return false
	}
	if !filepath.IsAbs(trimmed) || strings.IndexByte(trimmed, 0) >= 0 {
		return true
	}
	cleaned := filepath.Clean(trimmed)
	if f.excludesSingle(cleaned) {
		return true
	}
	// Never probe macOS TCC-protected user folders with EvalSymlinks during
	// background scanning; keep non-excluded candidates so managed projects under
	// ~/Documents (etc.) can still match upstream by session ID / project alias.
	if f.isTCCProtected(cleaned) {
		return false
	}
	_, canonical := agents.ResolveExistingAncestorSymlinks(cleaned)
	if canonical != "" && canonical != cleaned {
		if f.excludesSingle(canonical) {
			return true
		}
	}
	return false
}

func (f workspaceProbeFilter) excludesSingle(p string) bool {
	if p == string(filepath.Separator) {
		return true
	}

	underHome := false
	relToScan := p
	for i, h := range f.homes {
		if rel, ok := relUnderRoot(h, p); ok {
			if rel == "" || pathUnderAny(p, f.homeExcluded[i][:]) {
				return true
			}
			underHome = true
			relToScan = rel
			break
		}
	}

	lowerScan := strings.ToLower(relToScan)
	for _, marker := range ephemeralWorkspaceMarkers {
		if strings.Contains(lowerScan, marker) {
			return true
		}
	}

	if pathUnderAny(p, f.temps) && !(f.homeInTemp && underHome) {
		return true
	}
	if pathUnderAny(p, excludedSystemRoots) {
		return true
	}
	if _, underVar := relUnderRoot("/private/var", p); underVar && !(f.homeInTemp && underHome) {
		return true
	}

	for seg := range strings.SplitSeq(relToScan, string(filepath.Separator)) {
		switch strings.ToLower(seg) {
		case ".local", ".cache", ".trash", ".memlane", ".codex", ".claude", ".trae", ".trae-cn",
			".pi", ".cursor", ".opencode", "node_modules",
			".ssh", ".gnupg", ".aws", ".kube", ".docker", ".npm", ".cargo", ".rustup", ".nvm", ".pyenv":
			return true
		case ".gemini":
			if f.isTCCProtected(p) {
				return true
			}
			return !isLinkedGitWorktreeDir(p)
		}
	}
	return false
}

func isLinkedGitWorktreeDir(dir string) bool {
	gitPath := filepath.Join(dir, ".git")
	info, err := agents.ProbeLstat(gitPath)
	return err == nil && info.Mode().IsRegular()
}

func pathAliases(p string) []string {
	return pathAliasesWithTCC(p, "")
}

func pathAliasesWithTCC(p, home string) []string {
	p = strings.TrimSpace(p)
	if p == "" || !filepath.IsAbs(p) {
		return nil
	}
	cleaned := filepath.Clean(p)
	if home != "" && agents.IsTCCProtectedUserPath(cleaned, home) {
		return []string{cleaned}
	}
	_, canon := agents.ResolveExistingAncestorSymlinks(cleaned)
	if canon != "" && canon != cleaned {
		return []string{cleaned, canon}
	}
	return []string{cleaned}
}

func relUnderRoot(root, target string) (string, bool) {
	if root == "" || target == "" {
		return "", false
	}
	if runtime.GOOS == "darwin" {
		normRoot := agents.NormalizeLexicalPathForOS(root, runtime.GOOS)
		normTarget := agents.NormalizeLexicalPathForOS(target, runtime.GOOS)
		if normRoot != "" && normTarget != "" {
			root, target = normRoot, normTarget
		}
		if strings.EqualFold(root, target) {
			return "", true
		}
		sep := string(filepath.Separator)
		prefix := strings.TrimSuffix(root, sep)
		if len(target) > len(prefix) && target[len(prefix)] == filepath.Separator && strings.EqualFold(target[:len(prefix)], prefix) {
			return strings.TrimPrefix(target[len(prefix):], sep), true
		}
		return "", false
	}
	if root == target {
		return "", true
	}
	prefix := strings.TrimSuffix(root, string(filepath.Separator)) + string(filepath.Separator)
	if rel, ok := strings.CutPrefix(target, prefix); ok {
		return rel, true
	}
	return "", false
}

func pathUnderAny(target string, roots []string) bool {
	for _, root := range roots {
		if _, ok := relUnderRoot(root, target); ok {
			return true
		}
	}
	return false
}
