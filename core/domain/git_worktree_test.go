package domain

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Memlane Test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Memlane Test",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, string(out))
	}
}

func setupTestGitRepoWithWorktree(t *testing.T) (mainRepo, wtDir string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available in PATH")
	}
	base := t.TempDir()
	mainRepo = filepath.Join(base, "main-repo")
	wtDir = filepath.Join(base, "worktrees", "wt-feature")
	if err := os.MkdirAll(filepath.Join(mainRepo, "packages", "api", "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(mainRepo, "packages", "web", "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mainRepo, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mainRepo, "packages", "api", "src", "main.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mainRepo, "packages", "web", "src", "index.ts"), []byte("export {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, mainRepo, "init")
	runGit(t, mainRepo, "add", ".")
	runGit(t, mainRepo, "commit", "-m", "initial")
	runGit(t, mainRepo, "worktree", "add", "-b", "feature/test", wtDir)
	return mainRepo, wtDir
}

func TestResolveGitWorktreeMainPathAndProjectRouting(t *testing.T) {
	mainRepo, wtDir := setupTestGitRepoWithWorktree(t)
	canonMain := CanonicalWorkspacePath(mainRepo)
	wtAPISrc := filepath.Join(wtDir, "packages", "api", "src")
	wtWebSrc := filepath.Join(wtDir, "packages", "web", "src")

	// 1. Worktree root resolves to mainRepo root.
	mapped, root, ok := ResolveGitWorktreeMainPath(wtDir)
	if !ok || mapped != canonMain || root != canonMain {
		t.Fatalf("ResolveGitWorktreeMainPath(wtDir) = (%q, %q, %v), want (%q, %q, true)", mapped, root, ok, canonMain, canonMain)
	}

	// 2. Nested subdirectory inside worktree preserves relative path.
	mappedSub, rootSub, ok := ResolveGitWorktreeMainPath(wtAPISrc)
	wantSub := filepath.Join(canonMain, "packages", "api", "src")
	if !ok || mappedSub != wantSub || rootSub != canonMain {
		t.Fatalf("ResolveGitWorktreeMainPath(wtAPISrc) = (%q, %q, %v), want (%q, %q, true)", mappedSub, rootSub, ok, wantSub, canonMain)
	}

	// 3. Normal main repository is not treated as a linked worktree.
	if m, r, ok := ResolveGitWorktreeMainPath(mainRepo); ok {
		t.Fatalf("expected mainRepo to return ok=false, got (%q, %q, true)", m, r)
	}
	if m, r, ok := ResolveGitWorktreeMainPath(filepath.Join(mainRepo, "packages", "api")); ok {
		t.Fatalf("expected mainRepo subdir to return ok=false, got (%q, %q, true)", m, r)
	}

	// 4. Project routing: monorepo root + sub-package + explicit worktree project priority.
	ctx := context.Background()
	store, err := OpenStore(filepath.Join(t.TempDir(), "memlane.sqlite3"))
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	if err := store.UpsertProject(ctx, Project{
		ID: "proj-root", DatasetID: "ds-root", Name: "Root", Aliases: []string{mainRepo},
	}); err != nil {
		t.Fatalf("UpsertProject root: %v", err)
	}
	if err := store.UpsertProject(ctx, Project{
		ID: "proj-api", DatasetID: "ds-api", Name: "API", Aliases: []string{filepath.Join(mainRepo, "packages", "api")},
	}); err != nil {
		t.Fatalf("UpsertProject api: %v", err)
	}

	// Worktree root -> proj-root.
	p, err := store.MatchProjectByPath(ctx, wtDir)
	if err != nil || p.ID != "proj-root" {
		t.Fatalf("MatchProjectByPath(wtDir) = (%q, %v), want proj-root", p.ID, err)
	}
	// Worktree web subdir -> proj-root.
	p, err = store.MatchProjectByPath(ctx, wtWebSrc)
	if err != nil || p.ID != "proj-root" {
		t.Fatalf("MatchProjectByPath(wtWebSrc) = (%q, %v), want proj-root", p.ID, err)
	}
	// Worktree api subdir -> proj-api (monorepo deepest match).
	p, err = store.MatchProjectByPath(ctx, wtAPISrc)
	if err != nil || p.ID != "proj-api" {
		t.Fatalf("MatchProjectByPath(wtAPISrc) = (%q, %v), want proj-api", p.ID, err)
	}

	// Register worktree itself as an independent project -> must take priority over main repo!
	if err := store.UpsertProject(ctx, Project{
		ID: "proj-wt", DatasetID: "ds-wt", Name: "Worktree Project", Aliases: []string{wtDir},
	}); err != nil {
		t.Fatalf("UpsertProject wt: %v", err)
	}
	p, err = store.MatchProjectByPath(ctx, wtDir)
	if err != nil || p.ID != "proj-wt" {
		t.Fatalf("explicit worktree project MatchProjectByPath(wtDir) = (%q, %v), want proj-wt", p.ID, err)
	}
	p, err = store.MatchProjectByPath(ctx, wtAPISrc)
	if err != nil || p.ID != "proj-wt" {
		t.Fatalf("explicit worktree project MatchProjectByPath(wtAPISrc) = (%q, %v), want proj-wt", p.ID, err)
	}
}

func TestResolveGitWorktreeSecurityRedlines(t *testing.T) {
	mainRepo, wtDir := setupTestGitRepoWithWorktree(t)

	ctx := context.Background()
	store, err := OpenStore(filepath.Join(t.TempDir(), "memlane.sqlite3"))
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	if err := store.UpsertProject(ctx, Project{
		ID: "proj-main", DatasetID: "ds-main", Name: "Main", Aliases: []string{mainRepo},
	}); err != nil {
		t.Fatalf("UpsertProject: %v", err)
	}

	// Read real worktree's .git content so attacker can copy it verbatim.
	realDotGitContent, err := os.ReadFile(filepath.Join(wtDir, ".git"))
	if err != nil {
		t.Fatalf("read real .git: %v", err)
	}

	// 1. Forged .git file in external directory pointing to real mainRepo/.git/worktrees/<name>.
	evilDir := filepath.Join(t.TempDir(), "evil-forged")
	if err := os.MkdirAll(evilDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(evilDir, ".git"), realDotGitContent, 0o644); err != nil {
		t.Fatal(err)
	}
	if m, r, ok := ResolveGitWorktreeMainPath(evilDir); ok {
		t.Fatalf("forged .git must be rejected, got (%q, %q, true)", m, r)
	}
	if _, err := store.MatchProjectByPath(ctx, evilDir); !errors.Is(err, ErrNotFound) {
		t.Fatalf("forged .git MatchProjectByPath err = %v, want ErrNotFound", err)
	}

	// 1b. Self-signed external metadata dir: evil/.git -> evil-meta, evil-meta/gitdir -> evil/.git,
	// evil-meta/commondir -> victim mainRepo/.git. Must be rejected because canonGitDir is not
	// anchored under victim mainRepo/.git/worktrees/<name>.
	selfSignedBase := t.TempDir()
	selfSignedEvil := filepath.Join(selfSignedBase, "evil-self-signed")
	selfSignedMeta := filepath.Join(selfSignedBase, "evil-meta")
	if err := os.MkdirAll(selfSignedEvil, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(selfSignedMeta, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(selfSignedEvil, ".git"), []byte("gitdir: "+selfSignedMeta+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(selfSignedMeta, "gitdir"), []byte(filepath.Join(selfSignedEvil, ".git")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(selfSignedMeta, "commondir"), []byte(filepath.Join(mainRepo, ".git")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if m, r, ok := ResolveGitWorktreeMainPath(selfSignedEvil); ok {
		t.Fatalf("self-signed external gitdir/commondir must be rejected, got (%q, %q, true)", m, r)
	}
	if _, err := store.MatchProjectByPath(ctx, selfSignedEvil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("self-signed external gitdir MatchProjectByPath err = %v, want ErrNotFound", err)
	}

	// 2. .git is a symlink to the real worktree's .git file.
	evilSymlink := filepath.Join(t.TempDir(), "evil-symlink")
	if err := os.MkdirAll(evilSymlink, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(wtDir, ".git"), filepath.Join(evilSymlink, ".git")); err != nil {
		t.Fatal(err)
	}
	if m, r, ok := ResolveGitWorktreeMainPath(evilSymlink); ok {
		t.Fatalf("symlink .git must be rejected, got (%q, %q, true)", m, r)
	}

	// 3. Oversized .git file (> 4096 bytes) and NUL byte.
	oversizedDir := filepath.Join(t.TempDir(), "oversized")
	if err := os.MkdirAll(oversizedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	oversized := string(realDotGitContent) + strings.Repeat(" ", 4100)
	if err := os.WriteFile(filepath.Join(oversizedDir, ".git"), []byte(oversized), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := ResolveGitWorktreeMainPath(oversizedDir); ok {
		t.Fatal("oversized .git must be rejected")
	}

	nulDir := filepath.Join(t.TempDir(), "nul-byte")
	if err := os.MkdirAll(nulDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nulDir, ".git"), append([]byte(nil), append(realDotGitContent, 0)...), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := ResolveGitWorktreeMainPath(nulDir); ok {
		t.Fatal("NUL byte .git must be rejected")
	}

	// 4. Submodule .git pointing to .git/modules/submod.
	submodDir := filepath.Join(mainRepo, "deps", "submod")
	submodMeta := filepath.Join(mainRepo, ".git", "modules", "submod")
	if err := os.MkdirAll(submodDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(submodMeta, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(submodDir, ".git"), []byte("gitdir: ../../.git/modules/submod\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(submodMeta, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Even if someone places gitdir + commondir pointing to .git/modules/submod (base != ".git"), must reject.
	if err := os.WriteFile(filepath.Join(submodMeta, "gitdir"), []byte(filepath.Join(submodDir, ".git")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(submodMeta, "commondir"), []byte(".\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if m, r, ok := ResolveGitWorktreeMainPath(submodDir); ok {
		t.Fatalf("submodule must be rejected, got (%q, %q, true)", m, r)
	}

	// 5. gitdir / commondir inside .git/worktrees/<name> replaced with symlinks must be rejected.
	realGitDir := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(string(realDotGitContent)), "gitdir:"))
	backPtrPath := filepath.Join(realGitDir, "gitdir")
	commonDirPath := filepath.Join(realGitDir, "commondir")
	origBackPtr, err := os.ReadFile(backPtrPath)
	if err != nil {
		t.Fatal(err)
	}
	origCommonDir, err := os.ReadFile(commonDirPath)
	if err != nil {
		t.Fatal(err)
	}

	tmpTarget := filepath.Join(t.TempDir(), "target")
	if err := os.WriteFile(tmpTarget, origBackPtr, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(backPtrPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(tmpTarget, backPtrPath); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := ResolveGitWorktreeMainPath(wtDir); ok {
		t.Fatal("symlink gitdir back-pointer must be rejected")
	}
	// Restore backPtrPath as regular file and test symlink commondir.
	if err := os.Remove(backPtrPath); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(backPtrPath, origBackPtr, 0o644); err != nil {
		t.Fatal(err)
	}
	tmpCommon := filepath.Join(t.TempDir(), "common-target")
	if err := os.WriteFile(tmpCommon, origCommonDir, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(commonDirPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(tmpCommon, commonDirPath); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := ResolveGitWorktreeMainPath(wtDir); ok {
		t.Fatal("symlink commondir must be rejected")
	}
}

func TestMarkDiscoveredWorkspacesLinkedCoversGitWorktree(t *testing.T) {
	mainRepo, wtDir := setupTestGitRepoWithWorktree(t)

	ctx := context.Background()
	store, err := OpenStore(filepath.Join(t.TempDir(), "memlane.sqlite3"))
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	// Record a historical pending discovered workspace pointing to the worktree directory.
	if err := store.RecordDiscoveredWorkspace(ctx, DiscoveredWorkspaceInput{
		WorkspacePath: wtDir,
		AgentID:       "e2e-codex",
		AgentKind:     "codex",
		Source:        "hook_recall",
		SessionID:     "sess-wt",
	}); err != nil {
		t.Fatalf("RecordDiscoveredWorkspace: %v", err)
	}

	pendingBefore, err := store.ListPendingDiscoveredWorkspaces(ctx, 20)
	if err != nil || len(pendingBefore) != 1 {
		t.Fatalf("pendingBefore = (%d, %v), want 1", len(pendingBefore), err)
	}

	// Linking the main repository automatically marks the derived worktree record as linked.
	if err := store.MarkDiscoveredWorkspacesLinked(ctx, "proj-main", []string{mainRepo}); err != nil {
		t.Fatalf("MarkDiscoveredWorkspacesLinked: %v", err)
	}

	pendingAfter, err := store.ListPendingDiscoveredWorkspaces(ctx, 20)
	if err != nil || len(pendingAfter) != 0 {
		t.Fatalf("pendingAfter = (%+v, %v), want 0", pendingAfter, err)
	}
}

func TestNestedGitWorktreeBoundaryRouting(t *testing.T) {
	mainRepo, _ := setupTestGitRepoWithWorktree(t)

	// 1. Worktree nested inside the main repo itself (e.g. <repo>/.claude/worktrees/nested-wt).
	nestedWT := filepath.Join(mainRepo, ".claude", "worktrees", "nested-wt")
	runGit(t, mainRepo, "worktree", "add", "-b", "feature/nested", nestedWT)

	// 2. External unregistered repo whose worktree is mounted inside the managed mainRepo directory.
	extBase := t.TempDir()
	extRepo := filepath.Join(extBase, "ext-unregistered")
	if err := os.MkdirAll(extRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(extRepo, "README.md"), []byte("ext\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, extRepo, "init")
	runGit(t, extRepo, "add", ".")
	runGit(t, extRepo, "commit", "-m", "init ext")
	extMountedWT := filepath.Join(mainRepo, ".nested-external", "ext-wt")
	runGit(t, extRepo, "worktree", "add", "-b", "feature/ext", extMountedWT)

	ctx := context.Background()
	store, err := OpenStore(filepath.Join(t.TempDir(), "memlane.sqlite3"))
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	if err := store.UpsertProject(ctx, Project{
		ID: "proj-root", DatasetID: "ds-root", Name: "Root", Aliases: []string{mainRepo},
	}); err != nil {
		t.Fatalf("UpsertProject root: %v", err)
	}
	if err := store.UpsertProject(ctx, Project{
		ID: "proj-api", DatasetID: "ds-api", Name: "API", Aliases: []string{filepath.Join(mainRepo, "packages", "api")},
	}); err != nil {
		t.Fatalf("UpsertProject api: %v", err)
	}

	// Nested worktree subpackage must hit proj-api (not enclosing proj-root!).
	p, err := store.MatchProjectByPath(ctx, filepath.Join(nestedWT, "packages", "api", "src"))
	if err != nil || p.ID != "proj-api" {
		t.Fatalf("nested worktree api subdir = (%q, %v), want proj-api", p.ID, err)
	}
	// Nested worktree other subdir hits proj-root via mapped main path.
	p, err = store.MatchProjectByPath(ctx, filepath.Join(nestedWT, "packages", "web", "src"))
	if err != nil || p.ID != "proj-root" {
		t.Fatalf("nested worktree web subdir = (%q, %v), want proj-root", p.ID, err)
	}
	// External unregistered repo's worktree mounted inside managed mainRepo must NOT inherit proj-root!
	if got, err := store.MatchProjectByPath(ctx, extMountedWT); !errors.Is(err, ErrNotFound) {
		t.Fatalf("external unregistered worktree mounted under mainRepo = (%q, %v), want ErrNotFound", got.ID, err)
	}

	// Explicitly registering the nested worktree itself must still take priority.
	if err := store.UpsertProject(ctx, Project{
		ID: "proj-nested-wt", DatasetID: "ds-nested-wt", Name: "Nested WT", Aliases: []string{nestedWT},
	}); err != nil {
		t.Fatalf("UpsertProject nested-wt: %v", err)
	}
	p, err = store.MatchProjectByPath(ctx, filepath.Join(nestedWT, "packages", "api", "src"))
	if err != nil || p.ID != "proj-nested-wt" {
		t.Fatalf("explicitly registered nested worktree = (%q, %v), want proj-nested-wt", p.ID, err)
	}
}

func TestIsBrokenGitWorktree(t *testing.T) {
	mainRepo, wtDir := setupTestGitRepoWithWorktree(t)

	// 1. Active linked worktree, normal main repo, and plain directory are NOT broken.
	plainDir := filepath.Join(t.TempDir(), "plain-project")
	if err := os.MkdirAll(plainDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{
		wtDir,
		filepath.Join(wtDir, "packages", "api", "src"),
		mainRepo,
		filepath.Join(mainRepo, "packages", "api"),
		plainDir,
	} {
		if IsBrokenGitWorktree(path) {
			t.Errorf("IsBrokenGitWorktree(%q) = true, want false", path)
		}
	}

	// 2. Valid git submodule (.git file -> existing ../../.git/modules/submod) is NOT broken.
	submodDir := filepath.Join(mainRepo, "deps", "submod")
	submodSub := filepath.Join(submodDir, "src")
	submodMeta := filepath.Join(mainRepo, ".git", "modules", "submod")
	for _, d := range []string{submodSub, submodMeta} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(submodDir, ".git"), []byte("gitdir: ../../.git/modules/submod\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(submodMeta, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{submodDir, submodSub} {
		if IsBrokenGitWorktree(path) {
			t.Errorf("valid git submodule IsBrokenGitWorktree(%q) = true, want false", path)
		}
	}

	// 3. Forged/copied .git pointing to existing mainRepo/.git/worktrees/<name> (handshake fails) IS broken.
	realDotGit, err := os.ReadFile(filepath.Join(wtDir, ".git"))
	if err != nil {
		t.Fatal(err)
	}
	forgedDir := filepath.Join(t.TempDir(), "forged-or-moved-wt")
	forgedSub := filepath.Join(forgedDir, "pkg")
	if err := os.MkdirAll(forgedSub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(forgedDir, ".git"), realDotGit, 0o644); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{forgedDir, forgedSub} {
		if !IsBrokenGitWorktree(path) {
			t.Errorf("forged/moved worktree IsBrokenGitWorktree(%q) = false, want true", path)
		}
	}

	// 4. Pruned / orphaned worktree (.git points to deleted .git/worktrees/<name>) IS broken.
	realGitDir := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(string(realDotGit)), "gitdir:"))
	if err := os.RemoveAll(realGitDir); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{wtDir, filepath.Join(wtDir, "packages", "api", "src")} {
		if !IsBrokenGitWorktree(path) {
			t.Errorf("pruned/orphaned worktree IsBrokenGitWorktree(%q) = false, want true", path)
		}
	}

	// 5. Dangling non-worktree gitdir target and empty gitdir pointer ARE broken.
	danglingDir := filepath.Join(t.TempDir(), "dangling-gitdir")
	if err := os.MkdirAll(danglingDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(danglingDir, ".git"), []byte("gitdir: /nonexistent/path/.git/modules/deleted\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !IsBrokenGitWorktree(danglingDir) {
		t.Errorf("dangling gitdir IsBrokenGitWorktree(%q) = false, want true", danglingDir)
	}
	emptyGitDir := filepath.Join(t.TempDir(), "empty-gitdir")
	if err := os.MkdirAll(emptyGitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(emptyGitDir, ".git"), []byte("gitdir:   \n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !IsBrokenGitWorktree(emptyGitDir) {
		t.Errorf("empty gitdir IsBrokenGitWorktree(%q) = false, want true", emptyGitDir)
	}
}
