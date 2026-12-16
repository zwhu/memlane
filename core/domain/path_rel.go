package domain

import (
	"io/fs"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/zwhu/memlane/core/hooks"
	"github.com/zwhu/memlane/kit/agents"
)

// MaxReadPathBytes bounds a stored repo-relative read path in UTF-8 bytes.
const MaxReadPathBytes = 256

var (
	readPathLineColonSuffix = regexp.MustCompile(`:[0-9]+(?:-[0-9]+)?$`)
	readPathLineHashSuffix  = regexp.MustCompile(`#[Ll][0-9]+(?:-[Ll]?[0-9]+)?$`)
)

// CanonicalProjectAliases pre-normalizes and deduplicates absolute project
// workspace aliases so callers can cache them and avoid repeated EvalSymlinks
// calls on every read-path projection.
func CanonicalProjectAliases(aliases []string) []string {
	if len(aliases) == 0 {
		return nil
	}
	out := make([]string, 0, len(aliases))
	seen := make(map[string]struct{}, len(aliases))
	for _, alias := range aliases {
		canon := CanonicalWorkspacePath(strings.TrimSpace(alias))
		if canon == "" {
			continue
		}
		if _, dup := seen[canon]; dup {
			continue
		}
		seen[canon] = struct{}{}
		out = append(out, canon)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// ValidRepoRelativePath reports whether rel is a clean, non-escaping,
// slash-separated repository-relative file path within MaxReadPathBytes.
func ValidRepoRelativePath(rel string) bool {
	if rel == "" || rel == "." || rel == ".." || strings.HasPrefix(rel, "../") {
		return false
	}
	if len(rel) > MaxReadPathBytes || strings.ContainsAny(rel, "\\:\x00\r\n") {
		return false
	}
	return fs.ValidPath(rel)
}

// ProjectRelativeReadPath anchors rawPath (joining with cwd when relative)
// against pre-canonicalized project workspace aliases (including linked Git
// worktree resolution back to the main repository) and returns a clean,
// non-sensitive, slash-separated repo-relative path.
//
// Bare relative paths without an absolute cwd, unexpanded ~/$ paths, out-of-repo
// paths, and sensitive paths are rejected.
func ProjectRelativeReadPath(rawPath, cwd string, canonicalAliases []string) (string, bool) {
	if len(canonicalAliases) == 0 {
		return "", false
	}
	cleaned := strings.TrimSpace(rawPath)
	if cleaned == "" || strings.ContainsAny(cleaned, "\x00\r\n") {
		return "", false
	}
	if len(cleaned) >= len("file://") && strings.EqualFold(cleaned[:len("file://")], "file://") {
		rest := strings.TrimSpace(cleaned[len("file://"):])
		if len(rest) >= len("localhost/") && strings.EqualFold(rest[:len("localhost/")], "localhost/") {
			rest = rest[len("localhost"):]
		}
		if !filepath.IsAbs(rest) {
			return "", false
		}
		cleaned = rest
	}
	cleaned = readPathLineHashSuffix.ReplaceAllString(cleaned, "")
	cleaned = readPathLineColonSuffix.ReplaceAllString(strings.TrimSuffix(cleaned, ":"), "")
	cleaned = strings.TrimSpace(cleaned)
	if cleaned == "" || cleaned == "-" || strings.HasPrefix(cleaned, "~") || strings.HasPrefix(cleaned, "$") {
		return "", false
	}

	home := agents.CurrentUserHomeDir()
	allowedTCC := agents.AllowedTCCFolders(canonicalAliases, home)

	var baseAbs string
	if filepath.IsAbs(cleaned) {
		if agents.IsUnmanagedTCCPath(cleaned, home, allowedTCC) {
			return "", false
		}
		baseAbs = string(filepath.Separator)
	} else {
		cwd = strings.TrimSpace(cwd)
		if cwd == "" || !filepath.IsAbs(cwd) || strings.ContainsAny(cwd, "\x00\r\n") ||
			strings.HasPrefix(cwd, "~") || strings.HasPrefix(cwd, "$") {
			return "", false
		}
		// Independently check cwd and the lexically joined path so a relative
		// path containing ".." (e.g. cwd=~/Documents/Codex, raw=../../work/repo/a.go)
		// cannot trigger CanonicalWorkspacePath(cwd) on an unmanaged TCC folder.
		if agents.IsUnmanagedTCCPath(cwd, home, allowedTCC) ||
			agents.IsUnmanagedTCCPath(filepath.Clean(filepath.Join(cwd, cleaned)), home, allowedTCC) {
			return "", false
		}
		baseAbs = CanonicalWorkspacePath(cwd)
		if baseAbs == "" {
			return "", false
		}
	}

	target := resolvePathWithSymlinkParents(baseAbs, cleaned)
	if target == "" {
		return "", false
	}

	matchAliases := func(candidate string) string {
		for _, alias := range canonicalAliases {
			if alias == "" || !filepath.IsAbs(alias) {
				continue
			}
			r, err := filepath.Rel(alias, candidate)
			if err == nil && r != "" && r != "." && r != ".." && !strings.HasPrefix(r, ".."+string(filepath.Separator)) {
				return filepath.ToSlash(r)
			}
		}
		return ""
	}

	rel := matchAliases(target)
	if rel == "" {
		if mapped, _, ok := ResolveGitWorktreeMainPathWithTCC(target, home, allowedTCC); ok {
			rel = matchAliases(mapped)
		}
	}
	if !ValidRepoRelativePath(rel) || hooks.IsSensitiveCapturePath(rel) {
		return "", false
	}
	return rel, true
}

// resolvePathWithSymlinkParents resolves relOrAbs from canonical baseAbs while
// resolving symlinks on the accumulated prefix before stepping up any ".."
// segment, matching POSIX kernel path lookup so `<symlink-to-outside>/..`
// cannot collapse lexically back inside the repository.
func resolvePathWithSymlinkParents(baseAbs, relOrAbs string) string {
	slashPath := filepath.ToSlash(relOrAbs)
	if !strings.Contains(slashPath, "..") {
		if filepath.IsAbs(relOrAbs) {
			return CanonicalWorkspacePath(relOrAbs)
		}
		return CanonicalWorkspacePath(filepath.Join(baseAbs, relOrAbs))
	}
	cur := baseAbs
	for _, seg := range strings.Split(slashPath, "/") {
		switch seg {
		case "", ".":
			continue
		case "..":
			cur = CanonicalWorkspacePath(cur)
			if cur == "" {
				return ""
			}
			cur = filepath.Dir(cur)
		default:
			cur = filepath.Join(cur, seg)
		}
	}
	return CanonicalWorkspacePath(cur)
}

const antigravityWorktreesMarker = "/.gemini/antigravity/worktrees/"

// ProjectRelativeReadPathForSession extends ProjectRelativeReadPath with a safe
// fallback for historical Antigravity Swarm worktree paths whose directories
// were already removed (`<home>/.gemini/antigravity/worktrees/<conv-uuid>/<slug>/<rel>`).
// When the caller has already verified the session belongs to the target project,
// `<rel>` is accepted if `<conv-uuid>` matches one of sessionIDs (stripping any
// "antigravity-" prefix) or `<rel>` exists under canonicalAliases (or when
// sessionIDs is empty), and `<rel>` passes ValidRepoRelativePath + non-sensitive.
func ProjectRelativeReadPathForSession(rawPath, cwd string, canonicalAliases []string, sessionIDs ...string) (string, bool) {
	if rel, ok := ProjectRelativeReadPath(rawPath, cwd, canonicalAliases); ok {
		return rel, true
	}
	if len(canonicalAliases) == 0 {
		return "", false
	}
	cleaned := strings.TrimSpace(rawPath)
	if cleaned == "" || strings.ContainsAny(cleaned, "\x00\r\n") {
		return "", false
	}
	if len(cleaned) >= len("file://") && strings.EqualFold(cleaned[:len("file://")], "file://") {
		rest := strings.TrimSpace(cleaned[len("file://"):])
		if len(rest) >= len("localhost/") && strings.EqualFold(rest[:len("localhost/")], "localhost/") {
			rest = rest[len("localhost"):]
		}
		if !filepath.IsAbs(rest) {
			return "", false
		}
		cleaned = rest
	}
	cleaned = readPathLineHashSuffix.ReplaceAllString(cleaned, "")
	cleaned = readPathLineColonSuffix.ReplaceAllString(strings.TrimSuffix(cleaned, ":"), "")
	cleaned = strings.TrimSpace(cleaned)
	if cleaned == "" || cleaned == "-" || strings.HasPrefix(cleaned, "~") || strings.HasPrefix(cleaned, "$") {
		return "", false
	}

	absPath := cleaned
	if !filepath.IsAbs(absPath) {
		cwd = strings.TrimSpace(cwd)
		if cwd == "" || !filepath.IsAbs(cwd) || strings.ContainsAny(cwd, "\x00\r\n") ||
			strings.HasPrefix(cwd, "~") || strings.HasPrefix(cwd, "$") {
			return "", false
		}
		absPath = filepath.Join(cwd, absPath)
	}
	slashPath := filepath.ToSlash(filepath.Clean(absPath))
	idx := strings.Index(slashPath, antigravityWorktreesMarker)
	if idx < 0 {
		return "", false
	}
	rest := slashPath[idx+len(antigravityWorktreesMarker):]
	convUUID, afterConv, ok1 := strings.Cut(rest, "/")
	slug, rel, ok2 := strings.Cut(afterConv, "/")
	if !ok1 || !ok2 || convUUID == "" || slug == "" || rel == "" {
		return "", false
	}
	if !ValidRepoRelativePath(rel) || hooks.IsSensitiveCapturePath(rel) {
		return "", false
	}

	if len(sessionIDs) == 0 {
		return "", false
	}
	matchedSession := false
	for _, sid := range sessionIDs {
		sid = strings.TrimSpace(sid)
		if sid == "" {
			continue
		}
		lowerSID := strings.ToLower(sid)
		stripped := lowerSID
		for _, prefix := range []string{"antigravity-", "antigravity_", "agy-", "agy_"} {
			if strings.HasPrefix(stripped, prefix) {
				stripped = strings.TrimPrefix(stripped, prefix)
				break
			}
		}
		if strings.EqualFold(convUUID, sid) || strings.EqualFold(convUUID, stripped) {
			matchedSession = true
			break
		}
	}
	if !matchedSession {
		return "", false
	}
	return rel, true
}
