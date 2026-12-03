package agents

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	workspaceOlder = "2025-12-03T01:00:00Z"
	workspaceNewer = "2025-12-03T02:00:00Z"
)

func workspaceTestOptions(t *testing.T, kinds ...string) DiscoveryOptions {
	t.Helper()
	return DiscoveryOptions{
		Home: t.TempDir(), Kinds: kinds,
		Environ: func(string) string { return "" },
	}
}

func workspaceTestDir(t *testing.T, path string) string {
	t.Helper()
	if err := os.MkdirAll(path, 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func workspaceTestWrite(t *testing.T, path, content string) {
	t.Helper()
	workspaceTestDir(t, filepath.Dir(path))
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func workspaceTestJSON(t *testing.T, value any) string {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func workspaceTestMtime(t *testing.T, path string, seconds int64) {
	t.Helper()
	stamp := time.Unix(1_700_000_000+seconds, 0)
	if err := os.Chtimes(path, stamp, stamp); err != nil {
		t.Fatal(err)
	}
}

func workspaceTestLink(t *testing.T, target, path string) string {
	t.Helper()
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	return path
}

func workspaceTestEntry(kind, path, timestamp string) HostWorkspace {
	return HostWorkspace{
		Path: path, Name: filepath.Base(path), HostKind: kind,
		Source: "host_history", LastSeenAt: timestamp,
	}
}

func workspaceTestWant(t *testing.T, opts DiscoveryOptions, want ...HostWorkspace) {
	t.Helper()
	if got := DiscoverHostWorkspaces(t.Context(), opts); !slices.Equal(got, want) {
		t.Fatalf("workspaces = %+v\nwant        %+v", got, want)
	}
}

func workspaceTestCodexRecord(t *testing.T, path string, timestamp any) string {
	t.Helper()
	return workspaceTestJSON(t, map[string]any{
		"type": "session_meta", "timestamp": timestamp, "payload": map[string]string{"cwd": path},
	})
}

func workspaceTestClaudeConfig(t *testing.T, home string, paths ...string) {
	t.Helper()
	projects := make(map[string]any)
	for _, path := range paths {
		projects[path] = map[string]any{}
	}
	workspaceTestWrite(t, filepath.Join(home, ".claude.json"),
		workspaceTestJSON(t, map[string]any{"projects": projects}))
}

func TestDiscoverHostWorkspacesCodexSessionOrderAndLimit(t *testing.T) {
	opts := workspaceTestOptions(t, HostCodex)
	root := filepath.Join(opts.Home, ".codex", "sessions")
	newestDay := filepath.Join(root, "2025", "12", "03")
	for i := range 58 {
		file := filepath.Join(newestDay, fmt.Sprintf("rollout-2025-12-03T03-00-%02d-invalid.jsonl", i))
		workspaceTestWrite(t, file, "{\"type\":\"message\"}\n")
		workspaceTestMtime(t, file, 3)
	}
	for _, tc := range []struct {
		name, date, file, timestamp string
		mtime                       int64
		large                       bool
	}{
		{"large", "2025/12/03", "rollout-2025-12-03T02-00-00-large.jsonl", "2025-12-03T10:00:00.123+08:00", 2, true},
		{"last-included", "2025/12/03", "rollout-2025-12-03T01-00-01-included.jsonl", workspaceOlder, 1, false},
		{"first-excluded", "2025/12/03", "rollout-2025-12-03T01-00-00-excluded.jsonl", workspaceNewer, 9, false},
		{"older-day", "2025/12/02", "session.jsonl", workspaceNewer, 9, false},
		{"older-month", "2025/11/30", "session.jsonl", workspaceNewer, 9, false},
		{"older-year", "2024/12/31", "session.jsonl", workspaceNewer, 9, false},
	} {
		path := workspaceTestDir(t, filepath.Join(opts.Home, tc.name))
		record := workspaceTestCodexRecord(t, path, tc.timestamp)
		if tc.large {
			record = workspaceTestJSON(t, map[string]any{
				"type": "session_meta", "timestamp": tc.timestamp,
				"payload": map[string]string{"cwd": path, "base_instructions": strings.Repeat("x", 40<<10)},
			})
		}
		file := filepath.Join(root, tc.date, tc.file)
		workspaceTestWrite(t, file, record+"\n"+strings.Repeat("{}\n", 4000))
		workspaceTestMtime(t, file, tc.mtime)
	}
	// A non-regular JSONL entry cannot consume a slot.
	workspaceTestDir(t, filepath.Join(newestDay, "zzz.jsonl"))
	workspaceTestLink(t, filepath.Join(newestDay, "rollout-2025-12-03T02-00-00-large.jsonl"), filepath.Join(newestDay, "symlink.jsonl"))
	workspaceTestWant(t, opts,
		workspaceTestEntry(HostCodex, filepath.Join(opts.Home, "large"), workspaceNewer),
		workspaceTestEntry(HostCodex, filepath.Join(opts.Home, "last-included"), workspaceOlder))
}

func TestDiscoverHostWorkspacesCodexConfig(t *testing.T) {
	for _, valid := range []bool{true, false} {
		t.Run(fmt.Sprintf("valid=%t", valid), func(t *testing.T) {
			opts := workspaceTestOptions(t, HostCodex)
			profile := filepath.Join(opts.Home, ".codex")
			active := workspaceTestDir(t, filepath.Join(opts.Home, "active\"repo"))
			configOnly := workspaceTestDir(t, filepath.Join(opts.Home, "config # [repo]"))
			badTime := workspaceTestDir(t, filepath.Join(opts.Home, "bad-time"))
			later := workspaceTestDir(t, filepath.Join(opts.Home, "only-on-second-line"))
			config := fmt.Sprintf("[projects.%q]\ntrust_level = 'trusted'\n", active) +
				fmt.Sprintf("  [ projects . '%s' ] # comment\n", configOnly) +
				fmt.Sprintf("# [projects.%q]\n[other.%q]\n", later, later)
			if !valid {
				config = fmt.Sprintf("instructions = \"\"\"\n[projects.%q]\n\"\"\"\nunrelated = @unsupported-value\n", later) + config
			}
			workspaceTestWrite(t, filepath.Join(profile, "config.toml"), config)
			day := filepath.Join(profile, "sessions", "2025", "12", "03")
			workspaceTestWrite(t, filepath.Join(day, "active.jsonl"), workspaceTestCodexRecord(t, active, workspaceNewer))
			workspaceTestWrite(t, filepath.Join(day, "bad-time.jsonl"), workspaceTestCodexRecord(t, badTime, 123))
			workspaceTestWrite(t, filepath.Join(day, "ignore.jsonl"),
				"{\"type\":\"message\"}\n"+workspaceTestCodexRecord(t, later, workspaceNewer))
			want := []HostWorkspace{
				workspaceTestEntry(HostCodex, active, workspaceNewer),
				workspaceTestEntry(HostCodex, badTime, ""),
			}
			if valid {
				want = append(want, workspaceTestEntry(HostCodex, configOnly, ""))
			}
			workspaceTestWant(t, opts, want...)
		})
	}
}

func TestDiscoverHostWorkspacesClaudeConfigAndSessionPrefix(t *testing.T) {
	opts := workspaceTestOptions(t, HostClaudeCode)
	configOnly := workspaceTestDir(t, filepath.Join(opts.Home, "config-only"))
	firstCWD := workspaceTestDir(t, filepath.Join(opts.Home, "first-cwd"))
	onlyAfterLimit := workspaceTestDir(t, filepath.Join(opts.Home, "after-limit"))
	fallback := workspaceTestDir(t, filepath.Join(opts.Home, "fallback"))
	active := workspaceTestDir(t, filepath.Join(opts.Home, "active"))
	workspaceTestClaudeConfig(t, opts.Home, configOnly, active, "relative", "/")
	record := func(path, timestamp string) string {
		return workspaceTestJSON(t, map[string]string{"cwd": path, "timestamp": timestamp}) + "\n"
	}
	projects := filepath.Join(opts.Home, ".claude", "projects")
	workspaceTestWrite(t, filepath.Join(projects, "has-timestamp", "session.jsonl"),
		"broken json\n"+record(firstCWD, "invalid")+strings.Repeat("{}\n", 13)+
			record(active, "2025-12-02T21:00:00-05:00")+strings.Repeat("{}\n", 12000))
	workspaceTestWrite(t, filepath.Join(projects, "line-cap", "session.jsonl"),
		record(fallback, "")+strings.Repeat("{}\n", 15)+record(onlyAfterLimit, workspaceNewer))
	workspaceTestWrite(t, filepath.Join(projects, "byte-cap", "session.jsonl"),
		strings.Repeat(" ", 32<<10)+"\n"+record(onlyAfterLimit, workspaceNewer))
	workspaceTestWant(t, opts,
		workspaceTestEntry(HostClaudeCode, active, workspaceNewer),
		workspaceTestEntry(HostClaudeCode, configOnly, ""),
		workspaceTestEntry(HostClaudeCode, fallback, ""))
}

func TestDiscoverHostWorkspacesRecentSessionDirectoryLimits(t *testing.T) {
	for _, tc := range []struct {
		kind, historyDir string
		record           func(*testing.T, string, string) string
		ignored          string
	}{
		{
			kind: HostClaudeCode, historyDir: ".claude/projects",
			record: func(t *testing.T, path, timestamp string) string {
				return workspaceTestJSON(t, map[string]string{"cwd": path, "timestamp": timestamp})
			},
			ignored: "{}",
		},
		{
			kind: HostPi, historyDir: ".pi/agent/sessions",
			record: func(t *testing.T, path, timestamp string) string {
				return workspaceTestJSON(t, map[string]string{"type": "session", "cwd": path, "timestamp": timestamp})
			},
			ignored: "{\"type\":\"message\"}",
		},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			opts := workspaceTestOptions(t, tc.kind)
			history := filepath.Join(opts.Home, tc.historyDir)
			for i := range 38 {
				dir := filepath.Join(history, fmt.Sprintf("ignored-%02d", i))
				workspaceTestWrite(t, filepath.Join(dir, "invalid.jsonl"), tc.ignored+"\n")
				workspaceTestMtime(t, dir, 3)
			}
			for _, project := range []struct {
				name  string
				mtime int64
			}{
				{"a-newest", 2},
				{"z-tie", 1},
				{"y-outside-limit", 1},
			} {
				dir := filepath.Join(history, project.name)
				path := workspaceTestDir(t, filepath.Join(opts.Home, project.name))
				winner := filepath.Join(dir, "b-winner.jsonl")
				data := tc.record(t, path, "2025-12-03T03:00:00.99+01:00") + "\n" + strings.Repeat("{}\n", 3000)
				workspaceTestWrite(t, winner, data)
				workspaceTestMtime(t, winner, 2)
				for _, file := range []struct {
					name  string
					mtime int64
				}{
					{"z-older.jsonl", 1},
					{"a-tie.jsonl", 2},
				} {
					loser := workspaceTestDir(t, filepath.Join(opts.Home, project.name+"-"+file.name))
					session := filepath.Join(dir, file.name)
					workspaceTestWrite(t, session, tc.record(t, loser, workspaceNewer))
					workspaceTestMtime(t, session, file.mtime)
				}
				workspaceTestMtime(t, dir, project.mtime)
			}
			workspaceTestWant(t, opts,
				workspaceTestEntry(tc.kind, filepath.Join(opts.Home, "a-newest"), workspaceNewer),
				workspaceTestEntry(tc.kind, filepath.Join(opts.Home, "z-tie"), workspaceNewer))
		})
	}
}

func TestDiscoverHostWorkspacesPiRequiresSessionFirstLine(t *testing.T) {
	opts := workspaceTestOptions(t, HostPi)
	root := filepath.Join(opts.Home, ".pi", "agent", "sessions")
	active := workspaceTestDir(t, filepath.Join(opts.Home, "active"))
	ignored := workspaceTestDir(t, filepath.Join(opts.Home, "ignored"))
	workspaceTestWrite(t, filepath.Join(root, "active", "session.jsonl"),
		workspaceTestJSON(t, map[string]string{"type": "session", "cwd": active, "timestamp": "invalid"}))
	workspaceTestWrite(t, filepath.Join(root, "ignored", "session.jsonl"),
		workspaceTestJSON(t, map[string]string{"type": "message", "cwd": ignored, "timestamp": workspaceNewer})+"\n"+
			workspaceTestJSON(t, map[string]string{"type": "session", "cwd": ignored, "timestamp": workspaceNewer}))
	workspaceTestWant(t, opts, workspaceTestEntry(HostPi, active, ""))
}

func workspaceTestStoragePath(home, editor string) string {
	return filepath.Join(home, "Library", "Application Support", editor, "User", "globalStorage", "storage.json")
}

func workspaceTestURI(path string) string {
	return (&url.URL{Scheme: "file", Path: path}).String()
}

func TestDiscoverHostWorkspacesEditorStorage(t *testing.T) {
	for _, tc := range []struct {
		name, kind string
	}{
		{"Trae CN", HostTraeIDE},
		{"TRAE CN", HostTraeIDE},
		{"Cursor", HostCursor},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := workspaceTestOptions(t, tc.kind)
			backup := workspaceTestDir(t, filepath.Join(opts.Home, "backup space"))
			last := workspaceTestDir(t, filepath.Join(opts.Home, "last-项目"))
			opened := workspaceTestDir(t, filepath.Join(opts.Home, "opened-%20"))
			associated := workspaceTestDir(t, filepath.Join(opts.Home, "profile"))
			ignored := workspaceTestDir(t, filepath.Join(opts.Home, "ignored"))
			workspaceFile := filepath.Join(opts.Home, "workspace.code-workspace")
			workspaceTestWrite(t, workspaceFile, "{}")
			localURI := (&url.URL{Scheme: "FILE", Host: "LocalHost", Path: last}).String()
			state := map[string]any{
				"backupWorkspaces": map[string]any{
					"folders": []map[string]string{
						{"folderUri": workspaceTestURI(backup)},
						{"folderUri": "https://example.com" + ignored},
						{"folderUri": "file://remote" + ignored},
						{"folderUri": "file:" + ignored},
					},
				},
				"windowsState": map[string]any{
					"lastActiveWindow": map[string]string{"folder": localURI},
					"openedWindows": []map[string]string{
						{"folder": workspaceTestURI(opened)},
						{"folder": workspaceTestURI(workspaceFile)},
						{"folder": "file:///invalid-%ZZ"},
					},
				},
				"profileAssociations": map[string]any{
					"workspaces": map[string]string{workspaceTestURI(associated): "default"},
				},
			}
			workspaceTestWrite(t, workspaceTestStoragePath(opts.Home, tc.name), workspaceTestJSON(t, state))
			workspaceTestWant(t, opts,
				workspaceTestEntry(tc.kind, backup, ""),
				workspaceTestEntry(tc.kind, last, ""),
				workspaceTestEntry(tc.kind, opened, ""),
				workspaceTestEntry(tc.kind, associated, ""))
		})
	}
}

func TestDiscoverHostWorkspacesTraeScansBothStoragePaths(t *testing.T) {
	opts := workspaceTestOptions(t, HostTraeIDE)
	first := workspaceTestDir(t, filepath.Join(opts.Home, "first"))
	second := workspaceTestDir(t, filepath.Join(opts.Home, "second"))
	storage := func(path string) string {
		return workspaceTestJSON(t, map[string]any{
			"profileAssociations": map[string]any{
				"workspaces": map[string]string{workspaceTestURI(path): "default"},
			},
		})
	}
	workspaceTestWrite(t, workspaceTestStoragePath(opts.Home, "Trae CN"), storage(first))
	upper := workspaceTestStoragePath(opts.Home, "TRAE CN")
	_, err := os.Stat(upper)
	if err == nil {
		// On a case-insensitive volume both spellings refer to the same file.
		workspaceTestWant(t, opts, workspaceTestEntry(HostTraeIDE, first, ""))
		return
	}
	if !os.IsNotExist(err) {
		t.Fatal(err)
	}
	workspaceTestWrite(t, upper, storage(second))
	workspaceTestWant(t, opts, workspaceTestEntry(HostTraeIDE, first, ""), workspaceTestEntry(HostTraeIDE, second, ""))
}

func TestDiscoverHostWorkspacesTraeRejectedSymlinkDoesNotHideRealStorage(t *testing.T) {
	opts := workspaceTestOptions(t, HostTraeIDE)
	path := workspaceTestDir(t, filepath.Join(opts.Home, "workspace"))
	real := workspaceTestStoragePath(opts.Home, "TRAE CN")
	alias := workspaceTestStoragePath(opts.Home, "Trae CN")
	workspaceTestWrite(t, real, workspaceTestJSON(t, map[string]any{
		"profileAssociations": map[string]any{
			"workspaces": map[string]string{workspaceTestURI(path): "default"},
		},
	}))
	if _, err := os.Stat(alias); err == nil {
		t.Skip("the editor directory spellings refer to a single path on this volume")
	} else if !os.IsNotExist(err) {
		t.Fatal(err)
	}
	workspaceTestDir(t, filepath.Dir(alias))
	workspaceTestLink(t, real, alias)
	workspaceTestWant(t, opts, workspaceTestEntry(HostTraeIDE, path, ""))
}

func TestDiscoverHostWorkspacesOptionsIsolation(t *testing.T) {
	opts := workspaceTestOptions(t)
	processHome := t.TempDir()
	t.Setenv("HOME", processHome)
	t.Setenv("CODEX_HOME", filepath.Join(processHome, "codex-env"))
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(processHome, "claude-env"))
	t.Setenv("PI_CODING_AGENT_DIR", filepath.Join(processHome, "pi-env"))
	unwanted := workspaceTestDir(t, filepath.Join(opts.Home, "unwanted"))
	wanted := workspaceTestDir(t, filepath.Join(opts.Home, "wanted"))
	pi := workspaceTestDir(t, filepath.Join(opts.Home, "pi-workspace"))
	claude := workspaceTestDir(t, filepath.Join(opts.Home, "claude-workspace"))
	for _, dir := range []string{filepath.Join(opts.Home, ".codex"), filepath.Join(opts.Home, "injected-codex"),
		filepath.Join(processHome, ".codex"), filepath.Join(processHome, "codex-env")} {
		workspaceTestWrite(t, filepath.Join(dir, "config.toml"), fmt.Sprintf("[projects.%q]\n", unwanted))
	}
	workspaceTestClaudeConfig(t, processHome, unwanted)
	workspaceTestClaudeConfig(t, opts.Home, claude)
	for _, dir := range []string{filepath.Join(processHome, "pi-env"), filepath.Join(opts.Home, ".pi", "agent")} {
		workspaceTestWrite(t, filepath.Join(dir, "sessions", "session", "file.jsonl"),
			workspaceTestJSON(t, map[string]string{"type": "session", "cwd": unwanted}))
	}
	workspaceTestWrite(t, filepath.Join(processHome, "claude-env", "projects", "project", "file.jsonl"),
		workspaceTestJSON(t, map[string]string{"cwd": unwanted}))
	overridden := filepath.Join(opts.Home, "overridden-codex")
	workspaceTestWrite(t, filepath.Join(overridden, "config.toml"), fmt.Sprintf("[projects.%q]\n", wanted))
	workspaceTestWrite(t, filepath.Join(opts.Home, "injected-pi", "sessions", "session", "file.jsonl"),
		workspaceTestJSON(t, map[string]string{"type": "session", "cwd": pi}))
	opts.RuntimeOverrides = map[string]HostOverride{HostCodex: {ProfileDir: overridden}}
	opts.Environ = func(key string) string {
		switch key {
		case "CODEX_HOME":
			return "~/injected-codex"
		case "PI_CODING_AGENT_DIR":
			return "~/injected-pi"
		default:
			return ""
		}
	}

	for _, tc := range []struct {
		name  string
		kinds []string
		want  []HostWorkspace
	}{
		{"normalized selection", []string{"unknown", HostPi, HostCodex, HostPi}, []HostWorkspace{
			workspaceTestEntry(HostPi, pi, ""), workspaceTestEntry(HostCodex, wanted, ""),
		}},
		{"unknown only", []string{"unknown"}, nil},
		{"explicit empty defaults", []string{}, []HostWorkspace{
			workspaceTestEntry(HostClaudeCode, claude, ""), workspaceTestEntry(HostPi, pi, ""), workspaceTestEntry(HostCodex, wanted, ""),
		}},
		{"nil defaults", nil, []HostWorkspace{
			workspaceTestEntry(HostClaudeCode, claude, ""), workspaceTestEntry(HostPi, pi, ""), workspaceTestEntry(HostCodex, wanted, ""),
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts.Kinds = tc.kinds
			workspaceTestWant(t, opts, tc.want...)
		})
	}
}

func TestDiscoverHostWorkspacesForProfiles(t *testing.T) {
	opts := workspaceTestOptions(t, HostCodex, HostClaudeCode, HostPi)
	opts.RuntimeOverrides = map[string]HostOverride{HostCodex: {ProfileDir: filepath.Join(opts.Home, "codex-override")}}
	extra := make(map[string][]string)
	var want []HostWorkspace
	for _, tc := range []struct {
		kind, profile, session string
	}{
		{HostClaudeCode, ".claude", "projects/project/session.jsonl"},
		{HostCodex, "codex-override", "sessions/2025/12/03/session.jsonl"},
		{HostPi, ".pi/agent", "sessions/project/session.jsonl"},
	} {
		custom := filepath.Join(opts.Home, "profile-"+tc.kind)
		var wantPaths []string
		for _, profile := range []struct{ path, suffix string }{
			{custom, "custom"}, {filepath.Join(opts.Home, tc.profile), "default"},
		} {
			path := workspaceTestDir(t, filepath.Join(opts.Home, tc.kind+"-"+profile.suffix))
			record := workspaceTestJSON(t, map[string]string{"type": "session", "cwd": path, "timestamp": workspaceNewer})
			if tc.kind == HostCodex {
				record = workspaceTestCodexRecord(t, path, workspaceNewer)
			}
			workspaceTestWrite(t, filepath.Join(profile.path, tc.session), record+"\n")
			wantPaths = append(wantPaths, path)
			want = append(want, workspaceTestEntry(tc.kind, path, workspaceNewer))
		}
		alias := workspaceTestLink(t, custom, custom+"-alias")
		extra[tc.kind] = []string{"", custom, custom + "/.", alias}
		var scanned []string
		scanProfileWorkspaceHistory(t.Context(), opts, tc.kind, extra[tc.kind], func(path, _ string) {
			scanned = append(scanned, path)
		})
		slices.Sort(scanned)
		if !slices.Equal(scanned, wantPaths) {
			t.Fatalf("%s scans returned %q, want %q", tc.kind, scanned, wantPaths)
		}
	}
	if got := DiscoverHostWorkspacesForProfiles(t.Context(), opts, extra); !slices.Equal(got, want) {
		t.Fatalf("workspaces = %+v, want %+v", got, want)
	}
	opts.Kinds = []string{HostPi}
	if got := DiscoverHostWorkspacesForProfiles(t.Context(), opts, extra); !slices.Equal(got, want[4:]) {
		t.Fatalf("Pi-only workspaces = %+v, want %+v", got, want[4:])
	}
}

func TestDiscoverHostWorkspacesCancellation(t *testing.T) {
	opts := workspaceTestOptions(t, HostCodex, HostPi)
	path := workspaceTestDir(t, filepath.Join(opts.Home, "workspace"))
	root := filepath.Join(opts.Home, ".codex", "sessions")
	for _, name := range []string{"a.jsonl", "b.jsonl"} {
		workspaceTestWrite(t, filepath.Join(root, "2025", "12", "03", name), workspaceTestCodexRecord(t, path, workspaceNewer))
	}
	want := []HostWorkspace{workspaceTestEntry(HostCodex, path, workspaceNewer)}
	if got := DiscoverHostWorkspaces(nil, opts); !slices.Equal(got, want) {
		t.Fatalf("nil-context workspaces = %+v, want %+v", got, want)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got := DiscoverHostWorkspaces(ctx, opts); got != nil {
		t.Fatalf("pre-cancelled discovery returned %+v", got)
	}

	scanCtx, stopScan := context.WithCancel(t.Context())
	defer stopScan()
	var scanned int
	scanCodexWorkspaceSessions(scanCtx, root, func(_, _ string) {
		scanned++
		stopScan()
	})
	if scanned != 1 {
		t.Fatalf("read %d sessions after cancelling at the first record", scanned)
	}

	partialCtx, stopPartial := context.WithCancel(t.Context())
	defer stopPartial()
	opts.Environ = func(key string) string {
		if key == "PI_CODING_AGENT_DIR" {
			stopPartial()
		}
		return ""
	}
	if got := DiscoverHostWorkspaces(partialCtx, opts); got != nil || partialCtx.Err() == nil {
		t.Fatalf("discovery cancelled between profiles returned %+v, context error %v", got, partialCtx.Err())
	}
}

func TestDiscoverHostWorkspacesFilters(t *testing.T) {
	opts := workspaceTestOptions(t, HostClaudeCode)
	valid := workspaceTestDir(t, filepath.Join(opts.Home, "valid"))
	outside := t.TempDir()
	file := filepath.Join(opts.Home, "file")
	workspaceTestWrite(t, file, "")
	homeAlias := workspaceTestLink(t, opts.Home, filepath.Join(opts.Home, "home-alias"))
	rootAlias := workspaceTestLink(t, "/", filepath.Join(opts.Home, "root-alias"))
	outsideAlias := workspaceTestLink(t, outside, filepath.Join(opts.Home, "outside-alias"))
	library := workspaceTestDir(t, filepath.Join(opts.Home, "Library", "workspace"))
	libraryAlias := workspaceTestLink(t, library, filepath.Join(opts.Home, "library-alias"))
	paths := []string{
		"  " + opts.Home + "/valid/./  ", "   ", "relative/path", valid + "\x00", "/",
		opts.Home, homeAlias, rootAlias, file, filepath.Join(opts.Home, "missing"),
		"/tmp", "/private/tmp", "/var/folders", "/private/var/folders", os.TempDir(), outside, outsideAlias, libraryAlias,
	}
	for _, dir := range []string{"Library", "Documents/Codex", "Documents/ChatGPT"} {
		path := workspaceTestDir(t, filepath.Join(opts.Home, dir, "workspace"))
		paths = append(paths, filepath.Dir(path), path)
	}
	for _, segment := range []string{
		".local", ".cache", ".Trash", ".memlane", ".codex", ".claude", ".trae", ".trae-cn",
		".pi", ".gemini", ".cursor", ".opencode", "node_modules", ".worktrees", "worktrees",
	} {
		path := workspaceTestDir(t, filepath.Join(opts.Home, "scratch", segment, "workspace"))
		paths = append(paths, path)
	}
	for _, segment := range []string{
		".ssh", ".gnupg", ".aws", ".kube", ".docker", ".npm", ".cargo", ".rustup", ".nvm", ".pyenv",
	} {
		dir := workspaceTestDir(t, filepath.Join(opts.Home, segment, "workspace"))
		paths = append(paths, filepath.Dir(dir), dir)
	}
	sshAlias := workspaceTestLink(t, filepath.Join(opts.Home, ".ssh"), filepath.Join(opts.Home, "credential-alias"))
	paths = append(paths, sshAlias)
	if info, err := os.Stat(filepath.Join(opts.Home, ".SSH")); err == nil && info.IsDir() {
		paths = append(paths, filepath.Join(opts.Home, ".SSH", "workspace"))
	}
	scratch := filepath.Join(opts.Home, "scratch", ".cache", "workspace")
	paths = append(paths,
		workspaceTestLink(t, scratch, filepath.Join(opts.Home, "scratch-alias")),
		workspaceTestLink(t, valid, filepath.Join(opts.Home, "scratch", ".cache", "valid-alias")))
	nearMatch := workspaceTestDir(t, filepath.Join(opts.Home, "Documents", "CodexExamples"))
	paths = append(paths, nearMatch)
	workspaceTestClaudeConfig(t, opts.Home, paths...)
	workspaceTestWant(t, opts, workspaceTestEntry(HostClaudeCode, nearMatch, ""), workspaceTestEntry(HostClaudeCode, valid, ""))
}

func TestDiscoverHostWorkspacesExcludesSystemTrees(t *testing.T) {
	opts := workspaceTestOptions(t, HostClaudeCode)
	allowed := workspaceTestDir(t, filepath.Join(opts.Home, "workspace"))
	for i, path := range []string{
		"/System", "/usr", "/bin", "/sbin", "/etc", "/Library", "/Applications", "/private/etc",
		"/dev", "/proc", "/sys", "/opt/homebrew", "/private/var", "/private/var/log",
	} {
		t.Run(path, func(t *testing.T) {
			info, err := os.Stat(path)
			if os.IsNotExist(err) {
				t.Skip("system tree is absent")
			} else if err != nil {
				t.Fatal(err)
			}
			alias := workspaceTestLink(t, path, filepath.Join(opts.Home, fmt.Sprintf("system-alias-%d", i)))
			paths := []string{allowed, path, alias}
			variant := strings.ToUpper(path)
			if variantInfo, err := os.Stat(variant); err == nil && os.SameFile(info, variantInfo) {
				paths = append(paths, variant)
			}
			workspaceTestClaudeConfig(t, opts.Home, paths...)
			workspaceTestWant(t, opts, workspaceTestEntry(HostClaudeCode, allowed, ""))
		})
	}
}

func TestDiscoverHostWorkspacesFiltersRelativeToHome(t *testing.T) {
	opts := workspaceTestOptions(t, HostClaudeCode)
	opts.Home = workspaceTestDir(t, filepath.Join(opts.Home, ".cache", "home"))
	valid := workspaceTestDir(t, filepath.Join(opts.Home, "workspace"))
	workspaceTestClaudeConfig(t, opts.Home, valid)
	workspaceTestWant(t, opts, workspaceTestEntry(HostClaudeCode, valid, ""))
}

func TestDiscoverHostWorkspacesClimbsAndRechecksRepositoryRoot(t *testing.T) {
	opts := workspaceTestOptions(t, HostClaudeCode)
	home, err := filepath.EvalSymlinks(opts.Home)
	if err != nil {
		t.Fatal(err)
	}
	opts.Home = home
	dirRepo := filepath.Join(opts.Home, "dir-repo")
	fileRepo := filepath.Join(opts.Home, "file-repo")
	workspaceTestDir(t, filepath.Join(dirRepo, ".git"))
	workspaceTestWrite(t, filepath.Join(fileRepo, ".git"), "gitdir: /unread")
	dirChild := workspaceTestDir(t, filepath.Join(dirRepo, "deep", "dir"))
	fileChild := workspaceTestDir(t, filepath.Join(fileRepo, "deep", "dir"))
	childAlias := workspaceTestLink(t, fileChild, filepath.Join(opts.Home, "child-alias"))
	dirtyRepo := filepath.Join(opts.Home, "dirty-repo")
	workspaceTestDir(t, filepath.Join(dirtyRepo, ".git"))
	dirtyChild := workspaceTestDir(t, filepath.Join(dirtyRepo, "node_modules", "dir"))
	workspaceTestDir(t, filepath.Join(opts.Home, ".git"))
	ordinary := workspaceTestDir(t, filepath.Join(opts.Home, "ordinary", "deep"))
	scratch := workspaceTestDir(t, filepath.Join(opts.Home, ".cache", "scratch"))
	workspaceTestDir(t, filepath.Join(scratch, ".git"))
	bridge := workspaceTestLink(t, scratch, filepath.Join(opts.Home, "z-bridge"))
	workspaceTestLink(t, ordinary, filepath.Join(scratch, "return"))
	// The child resolves to an ordinary folder, while the logical repo resolves into .cache.
	escape := filepath.Join(bridge, "return")
	workspaceTestClaudeConfig(t, opts.Home, escape)
	workspaceTestWant(t, opts, workspaceTestEntry(HostClaudeCode, escape, ""))
	workspaceTestClaudeConfig(t, opts.Home, dirChild, childAlias, dirtyChild, ordinary, escape)
	workspaceTestWant(t, opts,
		workspaceTestEntry(HostClaudeCode, dirRepo, ""),
		workspaceTestEntry(HostClaudeCode, fileRepo, ""),
		workspaceTestEntry(HostClaudeCode, ordinary, ""))
}

func TestDiscoverHostWorkspacesUsesPhysicalRepositoryForSubdirSymlinks(t *testing.T) {
	opts := workspaceTestOptions(t, HostClaudeCode)
	home, err := filepath.EvalSymlinks(opts.Home)
	if err != nil {
		t.Fatal(err)
	}
	opts.Home = home
	repoA := filepath.Join(opts.Home, "RepoA")
	repoB := filepath.Join(opts.Home, "RepoB")
	workspaceTestDir(t, filepath.Join(repoA, ".git"))
	workspaceTestDir(t, filepath.Join(repoB, ".git"))
	packageDir := workspaceTestDir(t, filepath.Join(repoB, "pkg"))
	plain := workspaceTestDir(t, filepath.Join(opts.Home, "outside-plain-dir"))
	depLink := workspaceTestLink(t, packageDir, filepath.Join(repoA, "dep"))
	plainLink := workspaceTestLink(t, plain, filepath.Join(repoA, "plain-link"))
	workspaceTestClaudeConfig(t, opts.Home, depLink, plainLink)
	workspaceTestWant(t, opts,
		workspaceTestEntry(HostClaudeCode, plainLink, ""),
		workspaceTestEntry(HostClaudeCode, repoB, ""))
	alias := workspaceTestLink(t, repoB, filepath.Join(opts.Home, "repo-alias"))
	workspaceTestClaudeConfig(t, opts.Home, filepath.Join(alias, "pkg"))
	workspaceTestWant(t, opts, workspaceTestEntry(HostClaudeCode, alias, ""))
}

func TestDiscoverHostWorkspacesDeduplicatesCanonicalPaths(t *testing.T) {
	for _, tc := range []struct {
		name, realTime, aliasTime, kind, winner, timestamp string
	}{
		{"newest timestamp", workspaceOlder, workspaceNewer, HostCodex, "z-alias", workspaceNewer},
		{"timestamp over empty", "", workspaceOlder, HostCodex, "z-alias", workspaceOlder},
		{"equal timestamp uses path", workspaceOlder, workspaceOlder, HostPi, "a-real", workspaceOlder},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := workspaceTestOptions(t, HostPi, HostCodex, HostClaudeCode)
			real := workspaceTestDir(t, filepath.Join(opts.Home, "a-real"))
			alias := workspaceTestLink(t, real, filepath.Join(opts.Home, "z-alias"))
			workspaceTestClaudeConfig(t, opts.Home, real, alias)
			workspaceTestWrite(t, filepath.Join(opts.Home, ".codex", "sessions", "2025", "12", "03", "session.jsonl"),
				workspaceTestCodexRecord(t, alias, tc.aliasTime))
			workspaceTestWrite(t, filepath.Join(opts.Home, ".pi", "agent", "sessions", "session", "file.jsonl"),
				workspaceTestJSON(t, map[string]string{"type": "session", "cwd": real, "timestamp": tc.realTime}))
			workspaceTestWant(t, opts, workspaceTestEntry(tc.kind, filepath.Join(opts.Home, tc.winner), tc.timestamp))
		})
	}
	t.Run("equal path uses host kind", func(t *testing.T) {
		opts := workspaceTestOptions(t, HostCodex, HostClaudeCode)
		path := workspaceTestDir(t, filepath.Join(opts.Home, "shared"))
		workspaceTestClaudeConfig(t, opts.Home, path)
		workspaceTestWrite(t, filepath.Join(opts.Home, ".codex", "config.toml"), fmt.Sprintf("[projects.%q]\n", path))
		workspaceTestWant(t, opts, workspaceTestEntry(HostClaudeCode, path, ""))
	})
}

func TestDiscoverHostWorkspacesDeduplicatesCaseVariantsByIdentity(t *testing.T) {
	opts := workspaceTestOptions(t, HostCodex)
	upper := workspaceTestDir(t, filepath.Join(opts.Home, "Work", "Repo"))
	lower := filepath.Join(opts.Home, "work", "repo")
	upperInfo, err := os.Stat(upper)
	if err != nil {
		t.Fatal(err)
	}
	lowerInfo, err := os.Stat(lower)
	if os.IsNotExist(err) {
		workspaceTestDir(t, lower)
	} else if err != nil {
		t.Fatal(err)
	}
	day := filepath.Join(opts.Home, ".codex", "sessions", "2025", "12", "03")
	workspaceTestWrite(t, filepath.Join(day, "older.jsonl"), workspaceTestCodexRecord(t, upper, workspaceOlder))
	workspaceTestWrite(t, filepath.Join(day, "newer.jsonl"), workspaceTestCodexRecord(t, lower, workspaceNewer))
	want := []HostWorkspace{workspaceTestEntry(HostCodex, lower, workspaceNewer)}
	if lowerInfo == nil || !os.SameFile(upperInfo, lowerInfo) {
		want = append(want, workspaceTestEntry(HostCodex, upper, workspaceOlder))
	}
	workspaceTestWant(t, opts, want...)
}

func TestDiscoverHostWorkspacesSortsBeforeCapping(t *testing.T) {
	opts := workspaceTestOptions(t, HostClaudeCode, HostCodex)
	day := filepath.Join(opts.Home, ".codex", "sessions", "2025", "12", "03")
	var paths []string
	var want []HostWorkspace
	for _, item := range []struct{ name, timestamp, utc string }{
		{"z-newest", "2025-12-02T23:00:00-03:00", workspaceNewer},
		{"m-timestamp", workspaceOlder, workspaceOlder},
		{"n-same-time", workspaceOlder, workspaceOlder},
	} {
		path := workspaceTestDir(t, filepath.Join(opts.Home, item.name))
		workspaceTestWrite(t, filepath.Join(day, item.name+".jsonl"), workspaceTestCodexRecord(t, path, item.timestamp))
		want = append(want, workspaceTestEntry(HostCodex, path, item.utc))
	}
	for i := range 32 {
		path := workspaceTestDir(t, filepath.Join(opts.Home, fmt.Sprintf("empty-%02d", i)))
		paths = append(paths, path)
		want = append(want, workspaceTestEntry(HostClaudeCode, path, ""))
	}
	workspaceTestClaudeConfig(t, opts.Home, paths...)
	workspaceTestWant(t, opts, want...)
}

func TestDiscoverHostWorkspacesSkipsOversizedWholeFileSources(t *testing.T) {
	for _, tc := range []struct {
		kind  string
		limit int
		path  func(string) string
		body  func(*testing.T, string) string
	}{
		{HostCodex, 512 << 10, func(home string) string { return filepath.Join(home, ".codex", "config.toml") },
			func(_ *testing.T, path string) string { return fmt.Sprintf("[projects.%q]\n", path) }},
		{HostClaudeCode, 2 << 20, func(home string) string { return filepath.Join(home, ".claude.json") },
			func(t *testing.T, path string) string {
				return workspaceTestJSON(t, map[string]any{"projects": map[string]any{path: nil}})
			}},
		{HostCursor, 4 << 20, func(home string) string { return workspaceTestStoragePath(home, "Cursor") },
			func(t *testing.T, path string) string {
				return workspaceTestJSON(t, map[string]any{
					"profileAssociations": map[string]any{"workspaces": map[string]string{workspaceTestURI(path): "default"}},
				})
			}},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			opts := workspaceTestOptions(t, tc.kind)
			path := workspaceTestDir(t, filepath.Join(opts.Home, "workspace"))
			body := tc.body(t, path)
			source := tc.path(opts.Home)
			workspaceTestWrite(t, source, body+strings.Repeat(" ", tc.limit-len(body)))
			workspaceTestWant(t, opts, workspaceTestEntry(tc.kind, path, ""))
			workspaceTestWrite(t, source, body+strings.Repeat(" ", tc.limit+1-len(body)))
			workspaceTestWant(t, opts)
		})
	}
}
