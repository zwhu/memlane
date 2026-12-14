package main

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zwhu/memlane/core/domain"
)

func TestResolveDaemonSQLLogMode(t *testing.T) {
	cases := []struct {
		name     string
		cfgPath  string
		exe      string
		env      map[string]string
		wantMode domain.SQLLogMode
		wantSlow time.Duration
	}{
		{
			name:     "packaged_release_default_off",
			cfgPath:  "/Users/demo/Library/Application Support/Memlane/runtime.json",
			exe:      "/Applications/Memlane.app/Contents/MacOS/Memlane",
			wantMode: domain.SQLLogOff,
			wantSlow: domain.DefaultSQLSlowThreshold,
		},
		{
			name:     "test_binary_default_off",
			cfgPath:  "/tmp/test/runtime.json",
			exe:      "/var/folders/xx/go-build12345/b001/memlane.test",
			wantMode: domain.SQLLogOff,
			wantSlow: domain.DefaultSQLSlowThreshold,
		},
		{
			name:     "memlane_dev_marker_enables_folded",
			cfgPath:  "/Users/demo/Library/Application Support/Memlane/runtime.json",
			exe:      "/Applications/Memlane.app/Contents/MacOS/Memlane",
			env:      map[string]string{"MEMLANE_DEV": "1"},
			wantMode: domain.SQLLogFolded,
			wantSlow: domain.DefaultSQLSlowThreshold,
		},
		{
			name:     "staged_dev_app_bundle_enables_folded",
			cfgPath:  "/Users/demo/Library/Application Support/Memlane/runtime.json",
			exe:      "/Users/demo/Library/Application Support/Memlane/dev/Memlane.app/Contents/MacOS/Memlane",
			wantMode: domain.SQLLogFolded,
			wantSlow: domain.DefaultSQLSlowThreshold,
		},
		{
			name:     "go_run_build_binary_enables_folded",
			cfgPath:  "/Users/demo/Library/Application Support/Memlane/runtime.json",
			exe:      "/var/folders/xx/go-build98765/b001/exe/memlane",
			wantMode: domain.SQLLogFolded,
			wantSlow: domain.DefaultSQLSlowThreshold,
		},
		{
			name:     "local_daily_config_enables_folded",
			cfgPath:  "/Users/demo/work/memlane/.local/daily/runtime.json",
			exe:      "/usr/local/bin/memlane",
			wantMode: domain.SQLLogFolded,
			wantSlow: domain.DefaultSQLSlowThreshold,
		},
		{
			name:     "env_all_enables_raw_stream_and_custom_slow_ms",
			cfgPath:  "/Users/demo/Library/Application Support/Memlane/runtime.json",
			exe:      "/Applications/Memlane.app/Contents/MacOS/Memlane",
			env:      map[string]string{"MEMLANE_SQL_LOG": "all", "MEMLANE_SQL_SLOW_MS": "15"},
			wantMode: domain.SQLLogRaw,
			wantSlow: 15 * time.Millisecond,
		},
		{
			name:     "env_off_overrides_dev_marker",
			cfgPath:  "/Users/demo/work/memlane/.local/daily/runtime.json",
			exe:      "/Users/demo/Library/Application Support/Memlane/dev/Memlane.app/Contents/MacOS/Memlane",
			env:      map[string]string{"MEMLANE_DEV": "1", "MEMLANE_SQL_LOG": "off"},
			wantMode: domain.SQLLogOff,
			wantSlow: domain.DefaultSQLSlowThreshold,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			getenv := func(k string) string { return tc.env[k] }
			gotMode, gotSlow := resolveDaemonSQLLogMode(runtimeConfig{Path: tc.cfgPath}, getenv, tc.exe)
			if gotMode != tc.wantMode || gotSlow != tc.wantSlow {
				t.Fatalf("resolveDaemonSQLLogMode() = (%v, %v), want (%v, %v)", gotMode, gotSlow, tc.wantMode, tc.wantSlow)
			}
		})
	}
}

func TestDaemonDevWritesPrivateSQLLogAcrossDomainAndNativeEngine(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("MEMLANE_STATE_DIR", filepath.Join(home, "state"))
	t.Setenv("MEMLANE_DEV", "1")
	t.Setenv("MEMLANE_SQL_LOG", "")
	t.Setenv("MEMLANE_SQL_SLOW_MS", "25")

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	require(t, err)
	base := "http://" + listener.Addr().String()
	require(t, listener.Close())

	storage := filepath.Join(t.TempDir(), "store")
	require(t, os.Mkdir(storage, 0o700))
	workspace := t.TempDir()

	const management = "management-secret-token-sql-log-e2e"
	managementFile := filepath.Join(storage, "management.key")
	require(t, os.WriteFile(managementFile, []byte(management+"\n"), 0o600))

	daemonCtx, stop := context.WithCancel(ctx)
	finished := make(chan error, 1)
	go func() {
		finished <- serveDaemon(daemonCtx, runtimeConfig{
			Engine:              "native",
			Path:                filepath.Join(storage, "runtime.json"),
			ExplicitStore:       storage,
			ExplicitGateway:     base,
			ManagementTokenFile: managementFile,
		}, io.Discard)
	}()

	client := &http.Client{Timeout: 2 * time.Second}
	for {
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/health", nil)
		require(t, reqErr)
		req.Header.Set("Authorization", "Bearer "+management)
		if res, doErr := client.Do(req); doErr == nil {
			var health map[string]any
			decErr := json.NewDecoder(res.Body).Decode(&health)
			require(t, res.Body.Close())
			if decErr == nil && res.StatusCode == http.StatusOK && health["status"] == "ready" {
				break
			}
		}
		select {
		case serveErr := <-finished:
			t.Fatalf("daemon exited before ready: %v", serveErr)
		case <-ctx.Done():
			t.Fatal("daemon readiness timed out")
		case <-time.After(25 * time.Millisecond):
		}
	}

	const secretProjectLabel = "SecretAlphaProjectName"
	liveRequest(t, ctx, client, base, http.MethodPost, "/api/projects", "Authorization", "Bearer "+management, map[string]any{
		"expected_revision": 0,
		"id":                "proj-sql-log",
		"name":              secretProjectLabel,
		"aliases":           []string{workspace},
	}, http.StatusCreated)

	liveRequest(t, ctx, client, base, http.MethodGet, "/api/search?q=architecture&scope=all", "Authorization", "Bearer "+management, nil, http.StatusOK)

	stop()
	select {
	case serveErr := <-finished:
		require(t, serveErr)
	case <-time.After(10 * time.Second):
		t.Fatal("daemon shutdown timed out")
	}

	sqlLogPath := filepath.Join(storage, "logs", "sql.log")
	info, err := os.Lstat(sqlLogPath)
	require(t, err)
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		t.Fatalf("sql.log mode = %v, want regular 0600", info.Mode())
	}

	raw, err := os.ReadFile(sqlLogPath)
	require(t, err)
	content := string(raw)

	for _, want := range []string{
		`event=sql_logger status=started`,
		`mode=folded slow_threshold_ms=25.000 db=memlane.sqlite3`,
		`event=sql pool=writer`,
		`event=sql pool=reader`,
		`event=sql_tx pool=writer`,
		`op=COMMIT`,
		`search_fts`,
		`event=sql_logger status=stopped`,
	} {
		if !strings.Contains(content, want) {
			t.Errorf("sql.log missing %q; content:\n%s", want, content)
		}
	}

	for _, forbidden := range []string{management, secretProjectLabel, workspace} {
		if strings.Contains(content, forbidden) {
			t.Fatalf("bound value %q leaked into sql.log:\n%s", forbidden, content)
		}
	}

	// Verify built-in `memlane dev sql-report` and `--check` on the generated sql.log.
	var repOut, repErr strings.Builder
	if code := runDev(ctx, []string{"sql-report", "--log", sqlLogPath, "--check"}, &repOut, &repErr); code != 0 {
		t.Fatalf("dev sql-report --check failed (code=%d, stderr=%s):\n%s\nraw log:\n%s", code, repErr.String(), repOut.String(), content)
	}
	if !strings.Contains(repOut.String(), "SQL CHECK PASSED") || !strings.Contains(repOut.String(), "Top Cumulative SQLite Time") {
		t.Fatalf("unexpected sql-report human output:\n%s", repOut.String())
	}

	// Verify `--check` fails with exit code 1 when a slow query exceeds --max-slow=0.
	syntheticLog := filepath.Join(t.TempDir(), "slow-sample.log")
	sample := strings.Join([]string{
		`2026/12/13 22:00:00.000000 event=sql_logger status=started pid=111 mode=folded slow_threshold_ms=50.000 db=memlane.sqlite3`,
		`2026/12/13 22:00:01.000000 event=sql pool=reader tx=0 op=SELECT slow=true elapsed_ms=88.500 open_ms=88.400 cursor_ms=88.550 rows=0 args=1 qid=deadbeef caller=old_query.go:10 sql="SELECT * FROM old_slow"`,
		`2026/12/13 22:05:00.000000 event=sql_logger status=started pid=222 mode=folded slow_threshold_ms=50.000 db=memlane.sqlite3`,
		`2026/12/13 22:05:01.000000 event=sql_def qid=abcd1234 op=SELECT caller=fast_query.go:20 sql="SELECT count(*) FROM projects"`,
		`2026/12/13 22:05:01.000100 event=sql_poll_folded tag=gateway_monitor pool=reader op=SELECT count=12 total_ms=2.400 avg_ms=0.200 max_ms=0.350 rows_total=12 qid=abcd1234 caller=fast_query.go:20`,
	}, "\n") + "\n"
	require(t, os.WriteFile(syntheticLog, []byte(sample), 0o600))

	// Latest session (pid=222) has 0 slow queries -> --check passes!
	repOut.Reset()
	repErr.Reset()
	if code := runDev(ctx, []string{"sql-report", "--log", syntheticLog, "--check", "--json"}, &repOut, &repErr); code != 0 {
		t.Fatalf("latest session --check should pass, got code=%d stderr=%s out=%s", code, repErr.String(), repOut.String())
	}
	var parsed sqlPerfReport
	require(t, json.Unmarshal([]byte(repOut.String()), &parsed))
	if parsed.Summary.SessionPID != 222 || parsed.Summary.TotalExecutions != 12 || parsed.Summary.SlowQueries != 0 {
		t.Fatalf("unexpected latest-session report summary: %+v", parsed.Summary)
	}
	if len(parsed.ByTotalMS) != 1 || !strings.Contains(parsed.ByTotalMS[0].SQLPreview, "SELECT count(*) FROM projects") {
		t.Fatalf("expected qid definition resolved in report, got: %+v", parsed.ByTotalMS)
	}

	// --all-sessions includes pid=111's slow=true query -> --check exits 1!
	repOut.Reset()
	repErr.Reset()
	if code := runDev(ctx, []string{"sql-report", "--log", syntheticLog, "--all-sessions", "--check"}, &repOut, &repErr); code != 1 {
		t.Fatalf("--all-sessions --check should exit 1 on slow query, got code=%d:\n%s", code, repOut.String())
	}
}
