package domain

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/zwhu/memlane/kit/agents"
)

const maxGitWorktreeMetaBytes = 4096

// ResolveGitWorktreeMainPath resolves a path inside a linked Git worktree to
// the corresponding path inside its main repository without spawning git.
//
// It enforces a bidirectional gitdir handshake rooted under the main
// repository's .git/worktrees/<name> directory so an untrusted directory with
// a forged or self-signed .git metadata pair cannot gain access to another
// project's memories.
func ResolveGitWorktreeMainPath(rawPath string) (mappedMainPath string, mainRepoRoot string, ok bool) {
	return ResolveGitWorktreeMainPathWithTCC(rawPath, agents.CurrentUserHomeDir(), nil)
}

// ResolveGitWorktreeMainPathWithTCC resolves a linked Git worktree path while
// blocking filesystem probes into macOS TCC-protected user folders not present
// in allowedTCC (both for rawPath itself and for gitdir/commondir targets read
// from a worktree's .git metadata file).
func ResolveGitWorktreeMainPathWithTCC(rawPath, home string, allowedTCC map[string]bool) (mappedMainPath string, mainRepoRoot string, ok bool) {
	mappedMainPath, mainRepoRoot, _, ok = resolveGitWorktreeWithTCC(rawPath, home, allowedTCC)
	return mappedMainPath, mainRepoRoot, ok
}

// IsBrokenGitWorktree reports whether rawPath sits inside a directory whose
// nearest enclosing .git regular file declares a gitdir pointer that cannot
// resolve as an active linked worktree — either because the gitdir target does
// not exist (pruned or deleted worktree) or because it points into a
// .git/worktrees/* metadata tree without passing ResolveGitWorktreeMainPath
// (orphaned, moved, or forged worktree).
//
// Active linked worktrees, normal repositories (.git directories), non-git
// directories, and valid git submodules (whose .git file points to an existing
// .git/modules/* directory) all return false.
func IsBrokenGitWorktree(rawPath string) bool {
	return IsBrokenGitWorktreeWithTCC(rawPath, agents.CurrentUserHomeDir(), nil)
}

// IsBrokenGitWorktreeWithTCC is the TCC-aware variant of IsBrokenGitWorktree.
func IsBrokenGitWorktreeWithTCC(rawPath, home string, allowedTCC map[string]bool) bool {
	if agents.IsUnmanagedTCCPath(rawPath, home, allowedTCC) {
		return false
	}
	canon := CanonicalWorkspacePath(rawPath)
	if canon == "" || agents.IsUnmanagedTCCPath(canon, home, allowedTCC) {
		return false
	}

	var wtRoot, wtDotGit string
	for dir := canon; ; dir = filepath.Dir(dir) {
		if agents.IsUnmanagedTCCPath(dir, home, allowedTCC) {
			return false
		}
		dotGit := filepath.Join(dir, ".git")
		info, err := agents.ProbeLstat(dotGit)
		if err == nil {
			if info.IsDir() || !info.Mode().IsRegular() {
				return false
			}
			wtRoot = dir
			wtDotGit = dotGit
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return false
		}
	}

	rawDotGit, _, ok := readRegularGitMetaFile(wtDotGit)
	if !ok {
		return false
	}
	dotGitLine := strings.TrimSpace(rawDotGit)
	if !strings.HasPrefix(dotGitLine, "gitdir:") || strings.ContainsAny(dotGitLine, "\r\n") {
		return false
	}
	gitDirRaw := strings.TrimSpace(strings.TrimPrefix(dotGitLine, "gitdir:"))
	if gitDirRaw == "" {
		return true
	}
	if !filepath.IsAbs(gitDirRaw) {
		gitDirRaw = filepath.Join(wtRoot, gitDirRaw)
	}
	gitDirClean := filepath.Clean(gitDirRaw)
	if agents.IsUnmanagedTCCPath(gitDirClean, home, allowedTCC) {
		return false
	}

	// Valid active linked worktrees pass the bidirectional handshake and are not broken.
	if _, _, _, valid := resolveGitWorktreeWithTCC(wtRoot, home, allowedTCC); valid {
		return false
	}

	// Dangling gitdir target (e.g. pruned worktree or deleted main repository).
	info, err := agents.ProbeStat(gitDirClean)
	if err != nil || !info.IsDir() {
		return true
	}

	// Target exists inside .git/worktrees/* but failed the bidirectional handshake
	// (e.g. orphaned, moved, copied, corrupted, or forged worktree).
	if isGitWorktreesMetaPath(gitDirClean) {
		return true
	}
	if resolved, err := agents.ProbeEvalSymlinks(gitDirClean); err == nil && isGitWorktreesMetaPath(resolved) {
		return true
	}
	return false
}

func isGitWorktreesMetaPath(path string) bool {
	parts := strings.Split(filepath.ToSlash(filepath.Clean(path)), "/")
	for i := 0; i+1 < len(parts); i++ {
		if strings.EqualFold(parts[i], ".git") && strings.EqualFold(parts[i+1], "worktrees") {
			return true
		}
	}
	return false
}

func resolveGitWorktree(rawPath string) (mappedMainPath, mainRepoRoot, wtRootCanon string, ok bool) {
	return resolveGitWorktreeWithTCC(rawPath, agents.CurrentUserHomeDir(), nil)
}

func resolveGitWorktreeWithTCC(rawPath, home string, allowedTCC map[string]bool) (mappedMainPath, mainRepoRoot, wtRootCanon string, ok bool) {
	if agents.IsUnmanagedTCCPath(rawPath, home, allowedTCC) {
		return "", "", "", false
	}
	canon := CanonicalWorkspacePath(rawPath)
	if canon == "" || agents.IsUnmanagedTCCPath(canon, home, allowedTCC) {
		return "", "", "", false
	}

	var wtRoot, wtDotGit string
	for dir := canon; ; dir = filepath.Dir(dir) {
		if agents.IsUnmanagedTCCPath(dir, home, allowedTCC) {
			return "", "", "", false
		}
		dotGit := filepath.Join(dir, ".git")
		info, err := agents.ProbeLstat(dotGit)
		if err == nil {
			if info.IsDir() {
				// Already inside a normal main repository, not a linked worktree.
				return "", "", "", false
			}
			if !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > maxGitWorktreeMetaBytes {
				return "", "", "", false
			}
			wtRoot = dir
			wtDotGit = dotGit
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", "", "", false
		}
	}

	rawDotGit, wtDotGitInfo, ok := readRegularGitMetaFile(wtDotGit)
	if !ok {
		return "", "", "", false
	}
	dotGitLine := strings.TrimSpace(rawDotGit)
	if !strings.HasPrefix(dotGitLine, "gitdir:") || strings.ContainsAny(dotGitLine, "\r\n") {
		return "", "", "", false
	}
	gitDirRaw := strings.TrimSpace(strings.TrimPrefix(dotGitLine, "gitdir:"))
	if gitDirRaw == "" {
		return "", "", "", false
	}
	if !filepath.IsAbs(gitDirRaw) {
		gitDirRaw = filepath.Join(wtRoot, gitDirRaw)
	}
	if agents.IsUnmanagedTCCPath(gitDirRaw, home, allowedTCC) {
		return "", "", "", false
	}
	canonGitDir := CanonicalWorkspacePath(gitDirRaw)
	if canonGitDir == "" || agents.IsUnmanagedTCCPath(canonGitDir, home, allowedTCC) {
		return "", "", "", false
	}
	if info, err := agents.ProbeStat(canonGitDir); err != nil || !info.IsDir() {
		return "", "", "", false
	}

	// Bidirectional handshake: main repo's .git/worktrees/<name>/gitdir must
	// point back to this exact worktree's .git regular file.
	backPtrRaw, _, ok := readRegularGitMetaFile(filepath.Join(canonGitDir, "gitdir"))
	if !ok {
		return "", "", "", false
	}
	backPtr := strings.TrimSpace(backPtrRaw)
	if backPtr == "" || strings.ContainsAny(backPtr, "\r\n") {
		return "", "", "", false
	}
	if !filepath.IsAbs(backPtr) {
		backPtr = filepath.Join(canonGitDir, backPtr)
	}
	if agents.IsUnmanagedTCCPath(backPtr, home, allowedTCC) {
		return "", "", "", false
	}
	canonBackPtr := CanonicalWorkspacePath(backPtr)
	canonWtDotGit := CanonicalWorkspacePath(wtDotGit)
	if canonBackPtr == "" || canonWtDotGit == "" || canonBackPtr != canonWtDotGit {
		return "", "", "", false
	}
	backTargetInfo, err := agents.ProbeLstat(backPtr)
	if err != nil || !backTargetInfo.Mode().IsRegular() || !os.SameFile(wtDotGitInfo, backTargetInfo) {
		return "", "", "", false
	}

	// Resolve commondir back to the main repository's .git directory.
	commonDirRaw, _, ok := readRegularGitMetaFile(filepath.Join(canonGitDir, "commondir"))
	if !ok {
		return "", "", "", false
	}
	commonDir := strings.TrimSpace(commonDirRaw)
	if commonDir == "" || strings.ContainsAny(commonDir, "\r\n") {
		return "", "", "", false
	}
	if !filepath.IsAbs(commonDir) {
		commonDir = filepath.Join(canonGitDir, commonDir)
	}
	if agents.IsUnmanagedTCCPath(commonDir, home, allowedTCC) {
		return "", "", "", false
	}
	canonCommonGitDir := CanonicalWorkspacePath(commonDir)
	if canonCommonGitDir == "" || filepath.Base(canonCommonGitDir) != ".git" || agents.IsUnmanagedTCCPath(canonCommonGitDir, home, allowedTCC) {
		return "", "", "", false
	}
	if info, err := agents.ProbeStat(canonCommonGitDir); err != nil || !info.IsDir() {
		return "", "", "", false
	}
	if headInfo, err := agents.ProbeStat(filepath.Join(canonCommonGitDir, "HEAD")); err != nil || headInfo.IsDir() {
		return "", "", "", false
	}

	// Anchor canonGitDir directly under <main>/.git/worktrees/<name> with real
	// non-symlink directories so attacker-controlled metadata directories outside
	// the victim repository cannot self-sign a commondir pointing at a victim repo.
	worktreesDir := filepath.Join(canonCommonGitDir, "worktrees")
	if filepath.Dir(canonGitDir) != worktreesDir {
		return "", "", "", false
	}
	wtEntryName := filepath.Base(canonGitDir)
	if wtEntryName == "" || wtEntryName == "." || wtEntryName == ".." {
		return "", "", "", false
	}
	if wtParentInfo, err := agents.ProbeLstat(worktreesDir); err != nil || !wtParentInfo.IsDir() || wtParentInfo.Mode()&os.ModeSymlink != 0 {
		return "", "", "", false
	}
	if wtEntryInfo, err := agents.ProbeLstat(filepath.Join(worktreesDir, wtEntryName)); err != nil || !wtEntryInfo.IsDir() || wtEntryInfo.Mode()&os.ModeSymlink != 0 {
		return "", "", "", false
	}

	mainRepoRoot = filepath.Dir(canonCommonGitDir)
	if mainRepoRoot == "" || filepath.Dir(mainRepoRoot) == mainRepoRoot || agents.IsUnmanagedTCCPath(mainRepoRoot, home, allowedTCC) {
		return "", "", "", false
	}

	wtRootCanon = CanonicalWorkspacePath(wtRoot)
	if wtRootCanon == "" {
		return "", "", "", false
	}
	if canon == wtRootCanon {
		return mainRepoRoot, mainRepoRoot, wtRootCanon, true
	}
	rel, err := filepath.Rel(wtRootCanon, canon)
	if err != nil || rel == "" || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", "", "", false
	}
	return filepath.Join(mainRepoRoot, rel), mainRepoRoot, wtRootCanon, true
}

func readRegularGitMetaFile(path string) (string, os.FileInfo, bool) {
	linfo, err := agents.ProbeLstat(path)
	if err != nil || !linfo.Mode().IsRegular() || linfo.Size() <= 0 || linfo.Size() > maxGitWorktreeMetaBytes {
		return "", nil, false
	}
	f, err := os.Open(path)
	if err != nil {
		return "", nil, false
	}
	defer func() { _ = f.Close() }()
	fInfo, err := f.Stat()
	if err != nil || !fInfo.Mode().IsRegular() || !os.SameFile(linfo, fInfo) || fInfo.Size() <= 0 || fInfo.Size() > maxGitWorktreeMetaBytes {
		return "", nil, false
	}
	data, err := io.ReadAll(io.LimitReader(f, maxGitWorktreeMetaBytes+1))
	if err != nil || len(data) == 0 || len(data) > maxGitWorktreeMetaBytes || bytes.IndexByte(data, 0) >= 0 {
		return "", nil, false
	}
	return string(data), fInfo, true
}
