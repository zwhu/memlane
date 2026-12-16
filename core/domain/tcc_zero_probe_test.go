package domain

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	"github.com/zwhu/memlane/kit/agents"
)

func TestProjectRelativeReadPathZeroTCCProbesAndDotDotEscape(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS TCC probe test runs on darwin")
	}
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	restoreHome := agents.SetUserHomeDirForTest(home)
	defer restoreHome()

	workRepo := filepath.Join(home, "work", "repo")
	docCodex := filepath.Join(home, "Documents", "Codex")
	docRepo := filepath.Join(home, "Documents", "my-repo")
	desktopDir := filepath.Join(home, "Desktop", "notes")
	for _, d := range []string{workRepo, docCodex, docRepo, desktopDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	var (
		mu        sync.Mutex
		tccProbes []string
	)
	restoreProbe := agents.SetPathProbeObserverForTest(func(op, path string) {
		if agents.IsTCCProtectedUserPath(path, home) {
			mu.Lock()
			tccProbes = append(tccProbes, op+":"+path)
			mu.Unlock()
		}
	})
	defer restoreProbe()

	// 1. Unmanaged project in ~/work/repo: absolute ~/Documents/secret.md and
	// relative ".." escape from cwd=~/Documents/Codex must BOTH be rejected with ZERO TCC probes.
	aliases := CanonicalProjectAliases([]string{workRepo})
	if rel, ok := ProjectRelativeReadPath(filepath.Join(home, "Documents", "secret.md"), workRepo, aliases); ok || rel != "" {
		t.Fatalf("expected unmanaged Documents absolute path rejected, got (%q, %v)", rel, ok)
	}
	if rel, ok := ProjectRelativeReadPath("../../work/repo/README.md", docCodex, aliases); ok || rel != "" {
		t.Fatalf("expected relative .. escape from unmanaged Documents cwd rejected, got (%q, %v)", rel, ok)
	}
	if len(tccProbes) > 0 {
		t.Fatalf("expected ZERO TCC probes for unmanaged project, got: %v", tccProbes)
	}

	// 2. Managed project in ~/Documents/my-repo: Documents allowed, Desktop still ZERO probes.
	docAliases := []string{docRepo}
	rel, ok := ProjectRelativeReadPath(filepath.Join(docRepo, "docs", "guide.md"), docRepo, docAliases)
	if !ok || rel != "docs/guide.md" {
		t.Fatalf("managed Documents repo ProjectRelativeReadPath = (%q, %v), want (docs/guide.md, true)", rel, ok)
	}
	mu.Lock()
	tccProbes = nil
	mu.Unlock()
	if rel, ok := ProjectRelativeReadPath(filepath.Join(desktopDir, "a.md"), docRepo, docAliases); ok || rel != "" {
		t.Fatalf("expected unmanaged Desktop path rejected even when Documents is managed, got (%q, %v)", rel, ok)
	}
	for _, hit := range tccProbes {
		if agents.TCCProtectedFolderKind(hit[len("eval_symlinks:"):], home) == agents.TCCFolderDesktop {
			t.Fatalf("unexpected Desktop probe when only Documents is managed: %v", tccProbes)
		}
	}
}

func TestExternalWorktreePointingIntoUnmanagedTCCZeroProbes(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS TCC probe test runs on darwin")
	}
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	restoreHome := agents.SetUserHomeDirForTest(home)
	defer restoreHome()

	// Create a fake external worktree under ~/.gemini/antigravity/worktrees/u1/docrepo
	// whose .git file points into ~/Documents/docrepo/.git/worktrees/u1.
	docMain := filepath.Join(home, "Documents", "docrepo")
	wtDir := filepath.Join(home, ".gemini", "antigravity", "worktrees", "u1", "docrepo")
	if err := os.MkdirAll(filepath.Join(docMain, ".git", "worktrees", "u1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(wtDir, 0o755); err != nil {
		t.Fatal(err)
	}
	gitdirTarget := filepath.Join(docMain, ".git", "worktrees", "u1")
	if err := os.WriteFile(filepath.Join(wtDir, ".git"), []byte("gitdir: "+gitdirTarget+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var (
		mu        sync.Mutex
		tccProbes []string
	)
	restoreProbe := agents.SetPathProbeObserverForTest(func(op, path string) {
		if agents.IsTCCProtectedUserPath(path, home) {
			mu.Lock()
			tccProbes = append(tccProbes, op+":"+path)
			mu.Unlock()
		}
	})
	defer restoreProbe()

	if _, _, ok := ResolveGitWorktreeMainPathWithTCC(wtDir, home, nil); ok {
		t.Fatal("expected external worktree pointing into unmanaged Documents to be blocked")
	}
	if IsBrokenGitWorktreeWithTCC(wtDir, home, nil) {
		t.Fatal("expected IsBrokenGitWorktreeWithTCC to skip unmanaged Documents target")
	}
	if len(tccProbes) > 0 {
		t.Fatalf("expected ZERO TCC probes when external worktree points into unmanaged Documents, got: %v", tccProbes)
	}
}

func TestMatchActiveProjectByPathAndMarkLinkedZeroTCCProbes(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS TCC probe test runs on darwin")
	}
	ctx := t.Context()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	restoreHome := agents.SetUserHomeDirForTest(home)
	defer restoreHome()

	workRepo := filepath.Join(home, "work", "app")
	docCodex := filepath.Join(home, "Documents", "Codex")
	if err := os.MkdirAll(workRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(docCodex, 0o755); err != nil {
		t.Fatal(err)
	}

	store, err := OpenStore(filepath.Join(home, "memlane.sqlite3"))
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer store.Close()

	if err := store.UpsertProject(ctx, Project{
		ID:        "proj-work",
		DatasetID: "ds-work",
		Name:      "Work App",
		Aliases:   []string{workRepo},
	}, 0); err != nil {
		t.Fatalf("UpsertProject: %v", err)
	}
	// Seed a legacy dirty pending discovered_workspace row in ~/Documents/Codex.
	if err := store.RecordDiscoveredWorkspace(ctx, DiscoveredWorkspaceInput{
		WorkspacePath: docCodex,
		Name:          "Codex",
		AgentID:       "codex",
		AgentKind:     "codex",
		Source:        "hook_403",
	}); err != nil {
		t.Fatalf("RecordDiscoveredWorkspace: %v", err)
	}

	var (
		mu        sync.Mutex
		tccProbes []string
	)
	restoreProbe := agents.SetPathProbeObserverForTest(func(op, path string) {
		if agents.IsTCCProtectedUserPath(path, home) {
			mu.Lock()
			tccProbes = append(tccProbes, op+":"+path)
			mu.Unlock()
		}
	})
	defer restoreProbe()

	if _, err := store.MatchProjectByPath(ctx, docCodex); !errors.Is(err, ErrNotFound) {
		t.Fatalf("MatchProjectByPath(~/Documents/Codex) err = %v, want ErrNotFound", err)
	}
	if err := store.MarkDiscoveredWorkspacesLinked(ctx, "proj-work", []string{workRepo}); err != nil {
		t.Fatalf("MarkDiscoveredWorkspacesLinked: %v", err)
	}
	if len(tccProbes) > 0 {
		t.Fatalf("expected ZERO TCC probes during MatchProjectByPath & MarkDiscoveredWorkspacesLinked, got: %v", tccProbes)
	}
}
