package domain

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCanonicalProjectAliases(t *testing.T) {
	dir := t.TempDir()
	realRepo := filepath.Join(dir, "repo")
	if err := os.MkdirAll(realRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	linkRepo := filepath.Join(dir, "repo-link")
	if err := os.Symlink(realRepo, linkRepo); err != nil {
		t.Fatal(err)
	}
	got := CanonicalProjectAliases([]string{"", "relative/path", realRepo, linkRepo, realRepo + "/"})
	if len(got) != 1 {
		t.Fatalf("expected 1 canonical alias, got %v", got)
	}
	want := CanonicalWorkspacePath(realRepo)
	if got[0] != want {
		t.Fatalf("alias = %q, want %q", got[0], want)
	}
}

func TestProjectRelativeReadPath(t *testing.T) {
	dir := t.TempDir()
	realRepo := filepath.Join(dir, "repo")
	subDir := filepath.Join(realRepo, "docs", "architecture")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	existingFile := filepath.Join(subDir, "boundaries.md")
	if err := os.WriteFile(existingFile, []byte("# boundaries\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	linkRepo := filepath.Join(dir, "repo-link")
	if err := os.Symlink(realRepo, linkRepo); err != nil {
		t.Fatal(err)
	}
	outsideFile := filepath.Join(dir, "outside.md")
	if err := os.WriteFile(outsideFile, []byte("# outside\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	outsideSub := filepath.Join(dir, "outside_dir", "sub")
	if err := os.MkdirAll(outsideSub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "outside_dir", "customer_contract.md"), []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	vendorLink := filepath.Join(realRepo, "vendor_link")
	if err := os.Symlink(outsideSub, vendorLink); err != nil {
		t.Fatal(err)
	}
	cwdLink := filepath.Join(dir, "current-sub")
	if err := os.Symlink(subDir, cwdLink); err != nil {
		t.Fatal(err)
	}

	aliases := CanonicalProjectAliases([]string{realRepo})

	cases := []struct {
		name    string
		raw     string
		cwd     string
		want    string
		wantOK  bool
	}{
		{"absolute file", existingFile, "", "docs/architecture/boundaries.md", true},
		{"file URI with hash line range", "file://" + existingFile + "#L10-L20", "", "docs/architecture/boundaries.md", true},
		{"file URI localhost", "file://localhost" + existingFile, "", "docs/architecture/boundaries.md", true},
		{"file URI non-localhost host rejected", "file://host/etc/hosts", realRepo, "", false},
		{"file URI relative rejected", "file://AGENTS.md", realRepo, "", false},
		{"colon line range", existingFile + ":12-34", "", "docs/architecture/boundaries.md", true},
		{"symlinked repo root", filepath.Join(linkRepo, "docs", "architecture", "boundaries.md"), "", "docs/architecture/boundaries.md", true},
		{"deleted historical file under existing parent", filepath.Join(linkRepo, "docs", "architecture", "deleted_legacy.md"), "", "docs/architecture/deleted_legacy.md", true},
		{"relative with absolute cwd", "boundaries.md", subDir, "docs/architecture/boundaries.md", true},
		{"relative with parent traversal inside repo", "../overview.md", subDir, "docs/overview.md", true},
		{"symlinked cwd into repo with parent traversal", "../overview.md", cwdLink, "docs/overview.md", true},
		{"symlink to outside cwd with parent traversal rejected", "../customer_contract.md", vendorLink, "", false},
		{"absolute path via outside symlink and dotdot rejected", realRepo + "/vendor_link/../customer_contract.md", "", "", false},
		{"relative path via outside symlink and dotdot rejected", "vendor_link/../customer_contract.md", realRepo, "", false},
		{"bare relative without cwd rejected", "AGENTS.md", "", "", false},
		{"bare relative with relative cwd rejected", "AGENTS.md", "docs", "", false},
		{"tilde path rejected", "~/.aws/credentials", realRepo, "", false},
		{"env var path rejected", "$HOME/.ssh/id_rsa", realRepo, "", false},
		{"dash rejected", "-", realRepo, "", false},
		{"empty rejected", "   ", realRepo, "", false},
		{"nul byte rejected", "AGENTS.md\x00", realRepo, "", false},
		{"escape outside repo rejected", "../../../outside.md", subDir, "", false},
		{"absolute outside repo rejected", outsideFile, "", "", false},
		{"repo root itself rejected", realRepo, "", "", false},
		{"sensitive env rejected", filepath.Join(realRepo, ".env.local"), "", "", false},
		{"sensitive credentials rejected", filepath.Join(realRepo, "config", "credentials"), "", "", false},
		{"sensitive aws dir rejected", filepath.Join(realRepo, ".aws", "config"), "", "", false},
		{"sensitive key rejected", filepath.Join(realRepo, "certs", "server.key"), "", "", false},
		{"over 256 bytes rejected", filepath.Join(realRepo, strings.Repeat("a", 260)+".md"), "", "", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := ProjectRelativeReadPath(tc.raw, tc.cwd, aliases)
			if ok != tc.wantOK || got != tc.want {
				t.Errorf("ProjectRelativeReadPath(%q, %q) = (%q, %v), want (%q, %v)", tc.raw, tc.cwd, got, ok, tc.want, tc.wantOK)
			}
		})
	}
}

func TestProjectRelativeReadPathResolvesGitWorktree(t *testing.T) {
	dir := t.TempDir()
	mainRepo := filepath.Join(dir, "main")
	wtRepo := filepath.Join(dir, "wt-feature")
	wtMeta := filepath.Join(mainRepo, ".git", "worktrees", "wt-feature")
	if err := os.MkdirAll(filepath.Join(mainRepo, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(wtMeta, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(wtRepo, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mainRepo, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	wtDotGit := filepath.Join(wtRepo, ".git")
	if err := os.WriteFile(wtDotGit, []byte("gitdir: "+wtMeta+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtMeta, "gitdir"), []byte(wtDotGit+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtMeta, "commondir"), []byte("../..\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	aliases := CanonicalProjectAliases([]string{mainRepo})
	got, ok := ProjectRelativeReadPath("docs/guide.md", wtRepo, aliases)
	if !ok || got != "docs/guide.md" {
		t.Fatalf("worktree path projection = (%q, %v), want (docs/guide.md, true)", got, ok)
	}
}

func TestProjectRelativeReadPathForSessionDeletedAntigravityWorktree(t *testing.T) {
	mainRepo := filepath.Join(t.TempDir(), "memlane")
	if err := os.MkdirAll(filepath.Join(mainRepo, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mainRepo, "AGENTS.md"), []byte("# agents\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	aliases := CanonicalProjectAliases([]string{mainRepo})

	// Deleted worktree matching session UUID across all 4 Antigravity prefixes.
	wtFile := "/Users/dev/.gemini/antigravity/worktrees/4c7c2cec-3a7e-4e2e-aa98-d82f20ef3cb6/swarm-worker-1/docs/deleted_legacy.md"
	for _, sid := range []string{
		"4c7c2cec-3a7e-4e2e-aa98-d82f20ef3cb6",
		"antigravity-4c7c2cec-3a7e-4e2e-aa98-d82f20ef3cb6",
		"antigravity_4c7c2cec-3a7e-4e2e-aa98-d82f20ef3cb6",
		"agy-4c7c2cec-3a7e-4e2e-aa98-d82f20ef3cb6",
		"agy_4c7c2cec-3a7e-4e2e-aa98-d82f20ef3cb6",
	} {
		got, ok := ProjectRelativeReadPathForSession(wtFile, "", aliases, sid)
		if !ok || got != "docs/deleted_legacy.md" {
			t.Fatalf("sid=%q matching conv-uuid worktree = (%q, %v), want (docs/deleted_legacy.md, true)", sid, got, ok)
		}
	}

	// Relative path with deleted worktree cwd matching session UUID.
	wtCWD := "/Users/dev/.gemini/antigravity/worktrees/4c7c2cec-3a7e-4e2e-aa98-d82f20ef3cb6/swarm-worker-1"
	got, ok := ProjectRelativeReadPathForSession("AGENTS.md", wtCWD, aliases, "4c7c2cec-3a7e-4e2e-aa98-d82f20ef3cb6")
	if !ok || got != "AGENTS.md" {
		t.Fatalf("relative path in matching deleted worktree = (%q, %v), want (AGENTS.md, true)", got, ok)
	}

	// Cross-session deleted worktree MUST be rejected even when AGENTS.md exists in mainRepo!
	if rel, ok := ProjectRelativeReadPathForSession("AGENTS.md", wtCWD, aliases, "other-session"); ok {
		t.Fatalf("expected cross-session deleted worktree AGENTS.md rejected, got (%q, true)", rel)
	}
	if rel, ok := ProjectRelativeReadPathForSession(wtFile, "", aliases); ok {
		t.Fatalf("expected deleted worktree with empty sessionIDs rejected, got (%q, true)", rel)
	}

	// Sensitive path inside deleted worktree MUST still be rejected.
	if rel, ok := ProjectRelativeReadPathForSession(wtCWD+"/.env.local", "", aliases, "antigravity-4c7c2cec-3a7e-4e2e-aa98-d82f20ef3cb6"); ok {
		t.Fatalf("expected sensitive path in worktree to be rejected, got %q", rel)
	}

	// Unrelated conv-uuid + non-existent file rejected when sessionIDs provided.
	if rel, ok := ProjectRelativeReadPathForSession("/Users/dev/.gemini/antigravity/worktrees/other-uuid/slug/nonexistent.md", "", aliases, "antigravity-4c7c2cec-3a7e-4e2e-aa98-d82f20ef3cb6"); ok {
		t.Fatalf("expected unrelated worktree non-existent file to be rejected, got %q", rel)
	}
}
