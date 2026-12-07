package domain

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
)

const maxGitWorktreeMetaBytes = 4096

// ResolveGitWorktreeMainPath resolves a path inside a linked Git worktree to
// the corresponding path inside its main repository without spawning git.
//
// It enforces a bidirectional gitdir handshake so an untrusted directory with
// a forged .git file pointing into a managed repository's .git/worktrees/*
// metadata cannot gain access to that project's memories.
func ResolveGitWorktreeMainPath(rawPath string) (mappedMainPath string, mainRepoRoot string, ok bool) {
	canon := CanonicalWorkspacePath(rawPath)
	if canon == "" {
		return "", "", false
	}

	var wtRoot, wtDotGit string
	for dir := canon; ; dir = filepath.Dir(dir) {
		dotGit := filepath.Join(dir, ".git")
		info, err := os.Lstat(dotGit)
		if err == nil {
			if info.IsDir() {
				// Already inside a normal main repository, not a linked worktree.
				return "", "", false
			}
			if !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > maxGitWorktreeMetaBytes {
				return "", "", false
			}
			wtRoot = dir
			wtDotGit = dotGit
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", "", false
		}
	}

	rawDotGit, ok := readRegularGitMetaFile(wtDotGit)
	if !ok {
		return "", "", false
	}
	dotGitLine := strings.TrimSpace(rawDotGit)
	if !strings.HasPrefix(dotGitLine, "gitdir:") || strings.ContainsAny(dotGitLine, "\r\n") {
		return "", "", false
	}
	gitDirRaw := strings.TrimSpace(strings.TrimPrefix(dotGitLine, "gitdir:"))
	if gitDirRaw == "" {
		return "", "", false
	}
	if !filepath.IsAbs(gitDirRaw) {
		gitDirRaw = filepath.Join(wtRoot, gitDirRaw)
	}
	canonGitDir := CanonicalWorkspacePath(gitDirRaw)
	if canonGitDir == "" {
		return "", "", false
	}
	if info, err := os.Stat(canonGitDir); err != nil || !info.IsDir() {
		return "", "", false
	}

	// Bidirectional handshake: main repo's .git/worktrees/<name>/gitdir must
	// point back to this exact worktree's .git file.
	backPtrRaw, ok := readRegularGitMetaFile(filepath.Join(canonGitDir, "gitdir"))
	if !ok {
		return "", "", false
	}
	backPtr := strings.TrimSpace(backPtrRaw)
	if backPtr == "" || strings.ContainsAny(backPtr, "\r\n") {
		return "", "", false
	}
	if !filepath.IsAbs(backPtr) {
		backPtr = filepath.Join(canonGitDir, backPtr)
	}
	canonBackPtr := CanonicalWorkspacePath(backPtr)
	canonWtDotGit := CanonicalWorkspacePath(wtDotGit)
	if canonBackPtr == "" || canonWtDotGit == "" || canonBackPtr != canonWtDotGit {
		return "", "", false
	}

	// Resolve commondir back to the main repository's .git directory.
	commonDirRaw, ok := readRegularGitMetaFile(filepath.Join(canonGitDir, "commondir"))
	if !ok {
		return "", "", false
	}
	commonDir := strings.TrimSpace(commonDirRaw)
	if commonDir == "" || strings.ContainsAny(commonDir, "\r\n") {
		return "", "", false
	}
	if !filepath.IsAbs(commonDir) {
		commonDir = filepath.Join(canonGitDir, commonDir)
	}
	canonCommonGitDir := CanonicalWorkspacePath(commonDir)
	if canonCommonGitDir == "" || filepath.Base(canonCommonGitDir) != ".git" {
		return "", "", false
	}
	if info, err := os.Stat(canonCommonGitDir); err != nil || !info.IsDir() {
		return "", "", false
	}
	if headInfo, err := os.Stat(filepath.Join(canonCommonGitDir, "HEAD")); err != nil || headInfo.IsDir() {
		return "", "", false
	}

	mainRepoRoot = filepath.Dir(canonCommonGitDir)
	if mainRepoRoot == "" || filepath.Dir(mainRepoRoot) == mainRepoRoot {
		return "", "", false
	}

	wtRootCanon := CanonicalWorkspacePath(wtRoot)
	if wtRootCanon == "" {
		return "", "", false
	}
	if canon == wtRootCanon {
		return mainRepoRoot, mainRepoRoot, true
	}
	rel, err := filepath.Rel(wtRootCanon, canon)
	if err != nil || rel == "" || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", "", false
	}
	return filepath.Join(mainRepoRoot, rel), mainRepoRoot, true
}

func readRegularGitMetaFile(path string) (string, bool) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > maxGitWorktreeMetaBytes {
		return "", false
	}
	f, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer func() { _ = f.Close() }()
	fInfo, err := f.Stat()
	if err != nil || !fInfo.Mode().IsRegular() || fInfo.Size() <= 0 || fInfo.Size() > maxGitWorktreeMetaBytes {
		return "", false
	}
	data, err := io.ReadAll(io.LimitReader(f, maxGitWorktreeMetaBytes+1))
	if err != nil || len(data) == 0 || len(data) > maxGitWorktreeMetaBytes || bytes.IndexByte(data, 0) >= 0 {
		return "", false
	}
	return string(data), true
}
