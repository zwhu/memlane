package agents

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
)

func TestTCCProtectedFolderKindForOS(t *testing.T) {
	home := "/Users/alice"
	cases := []struct {
		name string
		path string
		home string
		goos string
		want string
	}{
		{"documents child", "/Users/alice/Documents/Codex", home, "darwin", TCCFolderDocuments},
		{"documents root", "/Users/alice/Documents", home, "darwin", TCCFolderDocuments},
		{"documents lowercase", "/Users/alice/documents/codex/sub", home, "darwin", TCCFolderDocuments},
		{"documents firmlink", "/System/Volumes/Data/Users/alice/Documents/foo", home, "darwin", TCCFolderDocuments},
		{"desktop child", "/Users/alice/Desktop/notes", home, "darwin", TCCFolderDesktop},
		{"desktop uppercase", "/Users/alice/DESKTOP/notes", home, "darwin", TCCFolderDesktop},
		{"downloads child", "/Users/alice/Downloads/archive", home, "darwin", TCCFolderDownloads},
		{"icloud mobile documents", "/Users/alice/Library/Mobile Documents/com~apple~CloudDocs/a", home, "darwin", TCCFolderMobileDocuments},
		{"icloud case fold", "/Users/alice/library/mobile documents/foo", home, "darwin", TCCFolderMobileDocuments},
		{"var to private var alignment", "/private/var/folders/xx/Documents/Codex", "/var/folders/xx", "darwin", TCCFolderDocuments},
		{"tmp to private tmp alignment", "/tmp/home1/Desktop/proj", "/private/tmp/home1", "darwin", TCCFolderDesktop},
		{"documents sibling not matched", "/Users/alice/DocumentsBackup/foo", home, "darwin", ""},
		{"library non-icloud not matched", "/Users/alice/Library/Application Support/Cursor", home, "darwin", ""},
		{"regular work dir not matched", "/Users/alice/work/memlane", home, "darwin", ""},
		{"non-darwin disabled", "/Users/alice/Documents/Codex", home, "linux", ""},
		{"relative path ignored", "Documents/Codex", home, "darwin", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := TCCProtectedFolderKindForOS(tc.path, tc.home, tc.goos); got != tc.want {
				t.Fatalf("TCCProtectedFolderKindForOS(%q, %q, %q) = %q, want %q", tc.path, tc.home, tc.goos, got, tc.want)
			}
		})
	}
}

func TestAllowedTCCFoldersGranularity(t *testing.T) {
	home := "/Users/alice"
	allowed := AllowedTCCFoldersForOS([]string{"/Users/alice/Documents/my-repo", "/Users/alice/work/app"}, home, "darwin")
	if !allowed[TCCFolderDocuments] {
		t.Fatalf("expected Documents allowed, got %+v", allowed)
	}
	if IsUnmanagedTCCPathForOS("/Users/alice/Documents/my-repo/README.md", home, "darwin", allowed) {
		t.Fatal("expected Documents path to be managed")
	}
	for _, p := range []string{
		"/Users/alice/Desktop/notes.md",
		"/Users/alice/Downloads/file.txt",
		"/Users/alice/Library/Mobile Documents/iCloud/doc.md",
	} {
		if !IsUnmanagedTCCPathForOS(p, home, "darwin", allowed) {
			t.Fatalf("expected %q to remain unmanaged when only Documents is allowed", p)
		}
	}
}

func TestDiscoverHostWorkspacesZeroTCCProbes(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS TCC probe test runs on darwin")
	}
	opts := workspaceTestOptions(t, HostClaudeCode)
	valid := workspaceTestDir(t, filepath.Join(opts.Home, "work", "real-repo"))
	// Create TCC-protected dirs on disk BEFORE installing the probe observer so
	// setup itself is not counted.
	docCodex := workspaceTestDir(t, filepath.Join(opts.Home, "Documents", "Codex"))
	docChatGPT := workspaceTestDir(t, filepath.Join(opts.Home, "Documents", "ChatGPT"))
	docOther := workspaceTestDir(t, filepath.Join(opts.Home, "Documents", "secret"))
	desktopDir := workspaceTestDir(t, filepath.Join(opts.Home, "Desktop", "notes"))
	downloadsDir := workspaceTestDir(t, filepath.Join(opts.Home, "Downloads", "tmp"))
	icloudDir := workspaceTestDir(t, filepath.Join(opts.Home, "Library", "Mobile Documents", "cloud"))
	// Symlink outside TCC pointing into Documents: repoRoot must never probe .git inside Documents.
	linkIntoDocs := workspaceTestLink(t, docOther, filepath.Join(opts.Home, "work", "link-to-docs"))

	workspaceTestClaudeConfig(t, opts.Home,
		valid,
		docCodex,
		docChatGPT,
		docOther,
		filepath.Join(opts.Home, "documents", "codex"),
		"/System/Volumes/Data"+docOther,
		desktopDir,
		downloadsDir,
		icloudDir,
		linkIntoDocs,
	)

	var (
		mu         sync.Mutex
		tccProbes  []string
	)
	restore := SetPathProbeObserverForTest(func(op, path string) {
		if IsTCCProtectedUserPath(path, opts.Home) {
			mu.Lock()
			tccProbes = append(tccProbes, op+":"+path)
			mu.Unlock()
		}
	})
	defer restore()

	got := DiscoverHostWorkspaces(context.Background(), opts)
	if len(got) != 1 || got[0].Path != valid {
		t.Fatalf("DiscoverHostWorkspaces = %+v, want only %q", got, valid)
	}
	if len(tccProbes) > 0 {
		t.Fatalf("unexpected TCC filesystem probe during DiscoverHostWorkspaces: %v", tccProbes)
	}
}

func TestProbeHostHookTrustTOMLZeroTCCProbes(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS TCC probe test runs on darwin")
	}
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks(TempDir): %v", err)
	}
	restoreHome := SetUserHomeDirForTest(home)
	defer restoreHome()

	codexDir := filepath.Join(home, ".codex")
	if err := os.MkdirAll(codexDir, 0o755); err != nil {
		t.Fatalf("mkdir .codex: %v", err)
	}
	hooksPath := filepath.Join(codexDir, "hooks.json")
	testHookConfig(t, hooksPath, HostCodex, false, "SessionStart")
	// Include historical project-level .codex/hooks.json under ~/Documents in [hooks.state].
	docHook := filepath.Join(home, "Documents", "demo", ".codex", "hooks.json")
	configTOML := "[hooks.state.\"" + docHook + ":session_start:0:0\"]\nenabled = true\ntrusted_hash = \"abc\"\n\n" +
		"[hooks.state.\"" + hooksPath + ":session_start:0:0\"]\nenabled = true\ntrusted_hash = \"def\"\n"
	if err := os.WriteFile(filepath.Join(codexDir, "config.toml"), []byte(configTOML), 0o600); err != nil {
		t.Fatalf("write config.toml: %v", err)
	}

	var (
		mu        sync.Mutex
		tccProbes []string
	)
	restoreProbe := SetPathProbeObserverForTest(func(op, path string) {
		if IsTCCProtectedUserPath(path, home) {
			mu.Lock()
			tccProbes = append(tccProbes, op+":"+path)
			mu.Unlock()
		}
	})
	defer restoreProbe()

	report := ProbeHostHookTrust(context.Background(), HostCodex, "", codexDir, []string{hooksPath})
	if !report.Evaluated || report.TrustedCount != 1 {
		t.Fatalf("unexpected trust report: %+v", report)
	}
	if len(tccProbes) > 0 {
		t.Fatalf("expected zero TCC probes in ProbeHostHookTrust, got: %v", tccProbes)
	}
}
