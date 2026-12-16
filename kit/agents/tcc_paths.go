package agents

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
)

const (
	TCCFolderDocuments       = "Documents"
	TCCFolderDesktop         = "Desktop"
	TCCFolderDownloads       = "Downloads"
	TCCFolderMobileDocuments = "MobileDocuments"
)

var (
	pathProbeObserver atomic.Pointer[func(op, path string)]
	testHomeOverride  atomic.Pointer[string]
)

// SetPathProbeObserverForTest registers a test-only callback invoked immediately
// before ProbeStat, ProbeLstat, and ProbeEvalSymlinks touch the filesystem.
func SetPathProbeObserverForTest(fn func(op, path string)) func() {
	var next *func(op, path string)
	if fn != nil {
		f := fn
		next = &f
	}
	prev := pathProbeObserver.Swap(next)
	return func() {
		pathProbeObserver.Store(prev)
	}
}

// SetUserHomeDirForTest overrides CurrentUserHomeDir for tests.
func SetUserHomeDirForTest(home string) func() {
	cleaned := strings.TrimSpace(home)
	if cleaned != "" {
		cleaned = filepath.Clean(cleaned)
	}
	var next *string
	if cleaned != "" {
		s := cleaned
		next = &s
	}
	prev := testHomeOverride.Swap(next)
	return func() {
		testHomeOverride.Store(prev)
	}
}

// CurrentUserHomeDir returns the active user home directory, honoring any
// test-only override installed via SetUserHomeDirForTest.
func CurrentUserHomeDir() string {
	if p := testHomeOverride.Load(); p != nil && *p != "" {
		return *p
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Clean(strings.TrimSpace(home))
}

func observePathProbe(op, path string) {
	if fn := pathProbeObserver.Load(); fn != nil && *fn != nil {
		(*fn)(op, path)
	}
}

// ProbeStat wraps os.Stat with the test-only path probe observer.
func ProbeStat(path string) (os.FileInfo, error) {
	observePathProbe("stat", path)
	return os.Stat(path)
}

// ProbeLstat wraps os.Lstat with the test-only path probe observer.
func ProbeLstat(path string) (os.FileInfo, error) {
	observePathProbe("lstat", path)
	return os.Lstat(path)
}

// ProbeEvalSymlinks wraps filepath.EvalSymlinks with the test-only path probe observer.
func ProbeEvalSymlinks(path string) (string, error) {
	observePathProbe("eval_symlinks", path)
	return filepath.EvalSymlinks(path)
}

// TCCProtectedFolderKind reports which macOS TCC-protected user folder rawPath
// equals or sits under ("Documents", "Desktop", "Downloads", or "MobileDocuments"),
// or "" if it is outside those folders (or on non-darwin OS). Pure lexical: zero I/O.
func TCCProtectedFolderKind(rawPath, home string) string {
	return TCCProtectedFolderKindForOS(rawPath, home, runtime.GOOS)
}

// TCCProtectedFolderKindForOS is the OS-parameterized variant of TCCProtectedFolderKind.
func TCCProtectedFolderKindForOS(rawPath, home, goos string) string {
	if goos != "darwin" {
		return ""
	}
	if strings.TrimSpace(home) == "" {
		home = CurrentUserHomeDir()
	}
	normHome := normalizeLexicalPathForTCC(home, goos)
	normPath := normalizeLexicalPathForTCC(rawPath, goos)
	if normHome == "" || normPath == "" {
		return ""
	}
	rel, ok := lexicalRelativeUnderRoot(normHome, normPath, true)
	if !ok || rel == "" {
		return ""
	}
	first, rest, hasRest := strings.Cut(rel, string(filepath.Separator))
	switch {
	case strings.EqualFold(first, "Documents"):
		return TCCFolderDocuments
	case strings.EqualFold(first, "Desktop"):
		return TCCFolderDesktop
	case strings.EqualFold(first, "Downloads"):
		return TCCFolderDownloads
	case strings.EqualFold(first, "Library") && hasRest:
		second, _, _ := strings.Cut(rest, string(filepath.Separator))
		if strings.EqualFold(second, "Mobile Documents") {
			return TCCFolderMobileDocuments
		}
	}
	return ""
}

// IsTCCProtectedUserPath reports whether rawPath equals or sits under a macOS
// TCC-protected user folder (~/Documents, ~/Desktop, ~/Downloads, or
// ~/Library/Mobile Documents). Pure lexical: zero filesystem I/O.
func IsTCCProtectedUserPath(rawPath, home string) bool {
	return TCCProtectedFolderKind(rawPath, home) != ""
}

// IsTCCProtectedUserPathForOS is the OS-parameterized variant of IsTCCProtectedUserPath.
func IsTCCProtectedUserPathForOS(rawPath, home, goos string) bool {
	return TCCProtectedFolderKindForOS(rawPath, home, goos) != ""
}

// AllowedTCCFolders returns the set of macOS TCC folder kinds that contain at
// least one path in managedPaths. Returns nil when none of managedPaths sits
// inside a TCC-protected folder.
func AllowedTCCFolders(managedPaths []string, home string) map[string]bool {
	return AllowedTCCFoldersForOS(managedPaths, home, runtime.GOOS)
}

// AllowedTCCFoldersForOS is the OS-parameterized variant of AllowedTCCFolders.
func AllowedTCCFoldersForOS(managedPaths []string, home, goos string) map[string]bool {
	if goos != "darwin" || len(managedPaths) == 0 {
		return nil
	}
	var allowed map[string]bool
	for _, p := range managedPaths {
		if kind := TCCProtectedFolderKindForOS(p, home, goos); kind != "" {
			if allowed == nil {
				allowed = make(map[string]bool, 4)
			}
			allowed[kind] = true
		}
	}
	return allowed
}

// IsUnmanagedTCCPath reports whether rawPath falls inside a macOS TCC-protected
// user folder that is NOT present in allowedTCC.
func IsUnmanagedTCCPath(rawPath, home string, allowedTCC map[string]bool) bool {
	return IsUnmanagedTCCPathForOS(rawPath, home, runtime.GOOS, allowedTCC)
}

// IsUnmanagedTCCPathForOS is the OS-parameterized variant of IsUnmanagedTCCPath.
func IsUnmanagedTCCPathForOS(rawPath, home, goos string, allowedTCC map[string]bool) bool {
	kind := TCCProtectedFolderKindForOS(rawPath, home, goos)
	return kind != "" && !allowedTCC[kind]
}

// NormalizeLexicalPathForOS cleans an absolute path and, on darwin, strips the
// /System/Volumes/Data firmlink prefix and aligns /var -> /private/var and
// /tmp -> /private/tmp purely lexically without filesystem I/O.
func NormalizeLexicalPathForOS(rawPath, goos string) string {
	return normalizeLexicalPathForTCC(rawPath, goos)
}

func normalizeLexicalPathForTCC(rawPath, goos string) string {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" || strings.IndexByte(trimmed, 0) >= 0 || !filepath.IsAbs(trimmed) {
		return ""
	}
	cleaned := filepath.Clean(trimmed)
	if goos != "darwin" {
		return cleaned
	}
	const dataPrefix = "/System/Volumes/Data"
	if strings.EqualFold(cleaned, dataPrefix) {
		cleaned = string(filepath.Separator)
	} else if len(cleaned) > len(dataPrefix) &&
		strings.EqualFold(cleaned[:len(dataPrefix)], dataPrefix) &&
		cleaned[len(dataPrefix)] == filepath.Separator {
		cleaned = cleaned[len(dataPrefix):]
	}
	for _, alias := range []string{"/var", "/tmp"} {
		if strings.EqualFold(cleaned, alias) {
			return "/private" + alias
		}
		if len(cleaned) > len(alias) &&
			strings.EqualFold(cleaned[:len(alias)], alias) &&
			cleaned[len(alias)] == filepath.Separator {
			return "/private" + alias + cleaned[len(alias):]
		}
	}
	return cleaned
}

func lexicalRelativeUnderRoot(root, path string, foldCase bool) (string, bool) {
	if root == "" || path == "" {
		return "", false
	}
	if root == path || (foldCase && strings.EqualFold(root, path)) {
		return "", true
	}
	sep := string(filepath.Separator)
	prefix := strings.TrimSuffix(root, sep)
	if len(path) <= len(prefix) || path[len(prefix)] != filepath.Separator {
		return "", false
	}
	if foldCase {
		if !strings.EqualFold(prefix, path[:len(prefix)]) {
			return "", false
		}
	} else if prefix != path[:len(prefix)] {
		return "", false
	}
	return strings.TrimPrefix(path[len(prefix):], sep), true
}
