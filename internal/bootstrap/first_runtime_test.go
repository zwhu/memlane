package bootstrap

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/zwhu/memlane/internal/supervisor"
)

func TestFirstRuntimeReadyRequiresGatewayAndEngine(t *testing.T) {
	t.Parallel()
	parent := privateTestRoot(t)
	root := filepath.Join(parent, "library")
	requireNoError(t, os.Mkdir(root, 0o700))
	var healthOwnerPID atomic.Int64
	var monitorOwnerPID atomic.Int64
	var engineReady atomic.Bool
	var engineExited atomic.Bool
	healthOwnerPID.Store(int64(os.Getpid()))
	control := httptest.NewServer(managementHandler(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/health":
			resp := map[string]any{
				"ok":            engineReady.Load(),
				"gateway_ok":    true,
				"gateway_ready": true,
				"engine_ok":     engineReady.Load(),
				"engine_ready":  engineReady.Load(),
				"status":        "starting",
			}
			if engineExited.Load() {
				resp["status"] = "exited"
				resp["engine_error"] = "engine exited: token=private-synthetic-value"
			}
			if pid := healthOwnerPID.Load(); pid > 0 {
				resp["owner_pid"] = pid
			}
			_ = json.NewEncoder(w).Encode(resp)
		case "/v1/runtime/monitor":
			pid := monitorOwnerPID.Load()
			if pid <= 0 {
				http.NotFound(w, r)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"owner_pid": pid})
		default:
			http.NotFound(w, r)
		}
	}))
	defer control.Close()

	token := filepath.Join(root, "owner.token")
	management := filepath.Join(root, "management.token")
	for name, value := range map[string]string{token: "synthetic-owner-token", management: testManagementToken} {
		writeTestText(t, name, value)
	}
	writeTestStoreReceipt(t, root, strings.Repeat("b", 32), "synthetic-owner", "synthetic-key")
	configPath := filepath.Join(parent, "runtime.json")
	writeBootstrapTestJSON(t, configPath, map[string]any{
		"first_install":   FirstInstallation{Schema: 1, StoreID: strings.Repeat("b", 32), Setup: true},
		"official_data":   root,
		"service_commit":  "fixed",
		"token_file":      token,
		"service_url":     "http://127.0.0.1:1",
		"project_control": map[string]string{"url": control.URL, "management_token_file": management},
	})
	started, err := exec.Command("/bin/ps", "-p", strconv.Itoa(os.Getpid()), "-o", "lstart=").Output()
	requireNoError(t, err)
	ownerPath := filepath.Join(root, ".memlane-dev-owner.json")
	for _, phase := range []string{"starting", "first_install_setup", "ready"} {
		writeBootstrapTestJSON(t, ownerPath, supervisor.OwnerRecord{
			PID: os.Getpid(), Started: strings.TrimSpace(string(started)),
			Config: configPath, OfficialData: root, Phase: phase,
		})
		for _, tc := range []struct {
			name            string
			engine          bool
			health, monitor int
			want            bool
		}{
			{"gateway only", false, os.Getpid(), 0, false},
			{"both ready", true, os.Getpid(), 0, true},
			{"stale gateway", true, os.Getpid() + 99999, 0, false},
			{"no owner pid", true, 0, 0, false},
			{"legacy health with monitor pid", true, 0, os.Getpid(), true},
		} {
			t.Run(phase+"/"+tc.name, func(t *testing.T) {
				engineReady.Store(tc.engine)
				healthOwnerPID.Store(int64(tc.health))
				monitorOwnerPID.Store(int64(tc.monitor))
				ready, err := FirstRuntimeReady(t.Context(), configPath)
				requireNoError(t, err)
				requireEqual(t, ready, tc.want)
			})
		}
	}
	engineReady.Store(false)
	engineExited.Store(true)
	ready, err := FirstRuntimeReady(context.Background(), configPath)
	var fatal fatalFirstRuntimeReadiness
	requireTestf(t, !ready && errors.As(err, &fatal) && !strings.Contains(err.Error(), "private-synthetic-value"), "terminal engine error was absent or leaked private detail: ready=%t err=%v", ready, err)
}

func TestFirstRuntimeDoesNotReplaceExistingOrBrokenConfigurations(t *testing.T) {
	t.Parallel()
	parent := privateTestRoot(t)
	config := filepath.Join(parent, "runtime.json")
	environment := &environment{}
	for _, content := range []string{`{"official_data":"/synthetic/daily"}`, `{"first_install":{"schema":1,"store_id":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","setup":true},"official_data":"/synthetic/missing-store"}`} {
		writeTestText(t, config, content)
		if _, err := environment.prepareFirstRuntime(context.Background(), config, nil, false); err == nil {
			t.Fatal("existing configuration accepted as new")
		}
		requireFileContent(t, config, []byte(content))
		if _, err := os.Stat(filepath.Join(parent, "library")); !os.IsNotExist(err) {
			t.Fatal("replacement library created", err)
		}
	}
}

func TestFirstRuntimeRefusesRemoteOriginsBeforeReadingCredentials(t *testing.T) {
	t.Parallel()
	if _, err := loopbackJSON(context.Background(), "https://example.invalid:443", "/api/health", "/nonexistent/private-key"); err == nil || strings.Contains(err.Error(), "no such file") {
		t.Fatal("remote origin not rejected first", err)
	}
	requireTest(t, StartFirstRuntime(context.Background(), FirstRuntime{}) != nil, "incomplete runtime accepted")
}

func TestStartFirstRuntimeDelegatesLifecycleLogRotationAndGracefulShutdown(t *testing.T) {
	t.Parallel()

	tempMeta := privateTestRoot(t)
	grandchildFile := filepath.Join(tempMeta, "grandchild.pid")
	spawnCountFile := filepath.Join(tempMeta, "spawns.log")

	fix, prepared := newSyntheticFirstRuntimeFixture(t, "launcher", map[string]string{
		"MEMLANE_BOOTSTRAP_GRANDCHILD_FILE":  grandchildFile,
		"MEMLANE_BOOTSTRAP_SPAWN_COUNT_FILE": spawnCountFile,
		"MEMLANE_BOOTSTRAP_NOISE_BYTES":      "600",
	})
	fix.cleanup(t)

	ctx := testContext(t, 10*time.Second)
	handle, err := startTestRuntime(ctx, prepared, func(opts *firstRuntimeOptions) {
		opts.logLimitBytes, opts.monitorInterval = 256, 40*time.Millisecond
	})
	requireTestf(t, err == nil, "StartFirstRuntimeHandle failed: %v", err)
	requireTestf(t, handle.Owned() && handle.sup != nil, "expected owned handle with backing supervisor")
	got, registered := runtimeHandleForTest(fix.configPath)
	requireTest(t, registered && got == handle, "expected active owned handle", got)
	requireRuntimeReady(t, ctx, fix.configPath)

	launcherPID := handle.Snapshot().Services[0].PID
	requireTestf(t, launcherPID > 1, "unexpected launcher PID %d", launcherPID)

	// Second StartFirstRuntimeHandle while running must reuse the live handle without spawning another process.
	handle2, err := StartFirstRuntimeHandle(ctx, prepared, func(opts *firstRuntimeOptions) { opts.readyPollInterval = 25 * time.Millisecond })
	requireTestf(t, err == nil, "second StartFirstRuntimeHandle failed: %v", err)
	requireTestf(t, handle2 == handle, "expected second start to reuse live owned handle")
	requireSingleSpawn(t, spawnCountFile)

	// Wait for background supervisor monitor to rotate launcher.log while preserving live inode.
	logPath := filepath.Join(fix.parent, "runtime-logs", "launcher.log")
	prevPath := logPath + ".previous"
	infoBefore, err := os.Stat(logPath)
	requireNoError(t, err)
	inodeBefore := infoBefore.Sys().(*syscall.Stat_t).Ino

	deadline := time.Now().Add(3 * time.Second)
	rotated := false
	for time.Now().Before(deadline) {
		if prevInfo, statErr := os.Lstat(prevPath); statErr == nil {
			requireEqual(t, prevInfo.Mode().Perm(), os.FileMode(0600))
			rotated = true
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	requireTest(t, rotated, "expected supervisor monitor to rotate launcher.log into .previous")
	infoAfter, err := os.Stat(logPath)
	requireNoError(t, err)
	requireEqual(t, infoAfter.Sys().(*syscall.Stat_t).Ino, inodeBefore)

	// Verify grandchild was spawned in the same Setsid process group.
	grandchildPID := waitTestPID(grandchildFile)
	requireTest(t, grandchildPID > 1, "expected grandchild PID recorded")

	// Explicit graceful shutdown hook must stop launcher + grandchild cleanly and release .service-owner.
	requireNoError(t, shutdownRuntimeForTest(context.Background(), fix.configPath))
	requireNoError(t, handle.Shutdown(context.Background())) // Idempotent after shutdown.
	requireNoRuntimeHandle(t, fix.configPath)
	waitPIDDead(t, launcherPID)
	waitPIDDead(t, grandchildPID)

	requireReleasedOwner(t, fix.storeRoot)
}

func TestStartFirstRuntimeRecoversStaleOwnerAndRefusesForeignOrLiveReceipt(t *testing.T) {
	t.Parallel()

	fix, prepared := newSyntheticFirstRuntimeFixture(t, "launcher", nil)
	fix.cleanup(t)
	receiptPath := filepath.Join(fix.storeRoot, ".memlane-dev-owner.json")

	started, err := supervisor.ProcessStartTime(t.Context(), os.Getpid())
	requireNoError(t, err)
	for _, tc := range []struct {
		name, config, started string
		pid                   int
		want                  error
	}{
		{"foreign", filepath.Join(fix.parent, "other-runtime.json"), "synthetic-dead", 999991, nil},
		{"live without flock", fix.configPath, started, os.Getpid(), supervisor.ErrRecoveryRefused},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeBootstrapTestJSON(t, receiptPath, supervisor.OwnerRecord{
				PID: tc.pid, Started: tc.started, Phase: "ready", Config: tc.config, OfficialData: fix.storeRoot,
			})
			before := readTestFile(t, receiptPath)
			if _, err := StartFirstRuntimeHandle(t.Context(), prepared); err == nil || tc.want != nil && !errors.Is(err, tc.want) {
				t.Fatalf("startup did not refuse receipt: %v", err)
			}
			requireTest(t, bytes.Equal(readTestFile(t, receiptPath), before), "refused receipt changed")
		})
	}

	// Case C: stale dead-PID receipt with matching config/store and free ports is archived and recovered automatically.
	stale, _ := json.Marshal(supervisor.OwnerRecord{
		PID:               999992,
		Started:           "synthetic-dead",
		Phase:             "ready",
		Config:            fix.configPath,
		OfficialData:      fix.storeRoot,
		ServiceURL:        "http://" + fix.serviceAddr,
		ProjectControlURL: "http://" + fix.controlAddr,
	})
	requireNoError(t, os.WriteFile(receiptPath, stale, 0o600))

	ctx := testContext(t, 10*time.Second)
	handle, err := startTestRuntime(ctx, prepared)
	requireTestf(t, err == nil, "expected stale receipt to auto-recover and start cleanly, got %v", err)
	defer func() { _ = handle.Shutdown(context.Background()) }()

	// Verify exact archived stale receipt exists.
	archives, err := filepath.Glob(filepath.Join(fix.storeRoot, ".memlane-dev-owner-recovered-*.json"))
	requireTestf(t, err == nil && len(archives) == 1, "expected 1 archived stale receipt, got %v (err=%v)", archives, err)
	archivedBytes, err := os.ReadFile(archives[0])
	requireTestf(t, err == nil && bytes.Equal(archivedBytes, stale), "archived receipt content mismatch (err=%v)", err)
}

func TestStartFirstRuntimeAdoptsInFlightLauncher(t *testing.T) {
	t.Parallel()
	for _, outcome := range []string{"ok", "crash"} {
		t.Run(outcome, func(t *testing.T) {
			meta := privateTestRoot(t)
			trigger, spawns := filepath.Join(meta, "trigger"), filepath.Join(meta, "spawns.log")
			fix, prepared := newSyntheticFirstRuntimeFixture(t, "launcher", map[string]string{
				"MEMLANE_BOOTSTRAP_TRIGGER_FILE": trigger, "MEMLANE_BOOTSTRAP_SPAWN_COUNT_FILE": spawns,
			})
			fix.cleanup(t)
			short := testContext(t, 140*time.Millisecond)
			inFlight, err := startTestRuntime(short, prepared, func(opts *firstRuntimeOptions) {
				opts.monitorInterval = 30 * time.Millisecond
			})
			requireTest(t, err != nil && inFlight != nil, "expected timeout with preserved handle", inFlight, err)
			pid := inFlight.Snapshot().Services[0].PID
			requireNoError(t, syscall.Kill(pid, 0))

			if outcome == "crash" {
				// Trigger the exit while the second caller waits using the existing handle.
				go func() {
					time.Sleep(60 * time.Millisecond)
					_ = os.WriteFile(trigger, []byte(outcome), 0600)
				}()
			} else {
				writeTestText(t, trigger, outcome)
			}
			timeout := 10 * time.Second
			if outcome == "crash" {
				timeout = 5 * time.Second
			}
			adopted, err := startTestRuntime(testContext(t, timeout), prepared)
			if outcome == "crash" {
				requireTest(t, adopted == nil && err != nil, "expected retry crash", adopted, err)
				requireErrorContains(t, err, "首次运行入口退出")
				requireNoRuntimeHandle(t, fix.configPath)
				requireEqual(t, inFlight.Snapshot().State, supervisor.StateStopped)
			} else {
				requireNoError(t, err)
				requireEqual(t, adopted, inFlight)
				requireSingleSpawn(t, spawns)
				requireNoError(t, adopted.Shutdown(context.Background()))
			}
			waitPIDDead(t, pid)
		})
	}
}

func TestStartFirstRuntimeCrashRedactsSecretsAndLeavesNoLiveHandle(t *testing.T) {
	t.Parallel()

	fix, prepared := newSyntheticFirstRuntimeFixture(t, "crash", nil)
	fix.cleanup(t)

	ctx := testContext(t, 5*time.Second)
	handle, err := StartFirstRuntimeHandle(ctx, prepared, func(opts *firstRuntimeOptions) { opts.readyPollInterval = 20 * time.Millisecond })
	requireTestf(t, err != nil && handle == nil, "expected crash failure, got handle=%v err=%v", handle, err)
	requireErrorContains(t, err, "首次运行入口退出")
	requireNoRuntimeHandle(t, fix.configPath)

	logPath := filepath.Join(fix.parent, "runtime-logs", "launcher.log")
	tail, err := supervisor.ReadLogTail(logPath, 50, 64*1024)
	requireTestf(t, err == nil, "ReadLogTail failed: %v", err)
	joined := strings.Join(tail, "\n")
	requireTestf(t, !strings.Contains(joined, "leak-me-never-token") && !strings.Contains(joined, "super-secret-value"), "secrets leaked in redacted tail: %q", joined)
	requireTestf(t, strings.Contains(joined, "Bearer [REDACTED]") && strings.Contains(joined, "api_key=[REDACTED]"), "expected redacted credentials in tail, got %q", joined)
}

func TestStartFirstRuntimeCompletedActivationReplay(t *testing.T) {
	requireRuntimeOwnerTestSupport(t)
	for _, running := range []bool{false, true} {
		t.Run(fmt.Sprintf("owner running=%t", running), func(t *testing.T) {
			fix, prepared := newSyntheticFirstRuntimeFixture(t, "launcher_activate", nil)
			ctx := testContext(t, 15*time.Second)
			t.Cleanup(func() {
				cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if err := shutdownRuntimeForTest(cleanup, fix.configPath); err != nil {
					t.Error(err)
				}
			})
			requireNoError(t, StartFirstRuntimeDetached(ctx, prepared))
			owner, err := supervisor.VerifyOwnerRecord(ctx, fix.storeRoot, fix.configPath)
			requireNoError(t, err)
			if !running {
				requireNoError(t, shutdownRuntimeForTest(ctx, fix.configPath))
				waitPIDDead(t, owner.PID)
			}
			prepared.ActivationFile = filepath.Join(fix.storeRoot, "first-install-activation.json")
			writeBootstrapTestJSON(t, prepared.ActivationFile, FirstActivationRequest{
				Schema: 1, StoreID: fix.storeID, Operation: "first-replay", Status: "completed",
			})
			handle, err := StartFirstRuntimeHandle(ctx, prepared, func(opts *firstRuntimeOptions) { opts.readyPollInterval = 25 * time.Millisecond })
			requireTestf(t, err == nil && handle != nil && handle.attached == running && handle.Owned() != running, "completed replay handle = %+v, %v", handle, err)
			post, err := supervisor.VerifyOwnerRecord(ctx, fix.storeRoot, fix.configPath)
			requireTestf(t, err == nil && (supervisor.OwnerFingerprint(post) == supervisor.OwnerFingerprint(owner)) == running, "owner after completed replay = %+v, %v", post, err)
			requireRuntimeReady(t, ctx, fix.configPath)
		})
	}
}

func TestAttachedExternalOwnerShutdownStopsVerifiedOwnerAndRefusesForeign(t *testing.T) {
	t.Cleanup(func() { _ = ShutdownAllFirstRuntimes(context.Background()) })

	metaDir := privateTestRoot(t)
	grandchildFile := filepath.Join(metaDir, "grandchild.pid")
	fix, prepared := newSyntheticFirstRuntimeFixture(t, "launcher", map[string]string{
		"MEMLANE_BOOTSTRAP_GRANDCHILD_FILE": grandchildFile,
	})

	// Launch an external owner process (simulating a prior Memlane.app session that kept
	// services alive on quit, or an external dev.py owner holding .service-owner).
	extCmd := exec.Command(fix.wrapperPath)
	extCmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := extCmd.Start(); err != nil {
		t.Fatalf("start external owner failed: %v", err)
	}
	extPID := extCmd.Process.Pid
	extDone := make(chan error, 1)
	go func() { extDone <- extCmd.Wait() }()
	t.Cleanup(func() {
		_ = syscall.Kill(-extPID, syscall.SIGKILL)
		select {
		case <-extDone:
		case <-time.After(time.Second):
		}
	})

	// Wait until the external owner acquires .service-owner and reaches ready state.
	waitCtx := testContext(t, 10*time.Second)
	for {
		insp, inspErr := supervisor.InspectOwner(fix.storeRoot)
		ready, _ := FirstRuntimeReady(waitCtx, fix.configPath)
		if inspErr == nil && insp.Locked && ready {
			break
		}
		requireTestf(t, waitCtx.Err() == nil, "external owner did not become ready: insp=%+v err=%v", insp, inspErr)
		time.Sleep(30 * time.Millisecond)
	}

	grandchildPID := waitTestPID(grandchildFile)

	// Re-opening Memlane attaches to the locked external owner (owned=false, attached=true).
	handle, err := startTestRuntime(waitCtx, prepared)
	requireTestf(t, err == nil, "StartFirstRuntimeHandle attach failed: %v", err)
	requireTest(t, !handle.Owned(), "expected attached handle to report Owned()=false")
	requireTest(t, handle.attached, "expected attached handle to report Attached()=true")
	if got, ok := runtimeHandleForTest(fix.configPath); !ok || got != handle {
		t.Fatalf("expected attached handle registered in FirstRuntimeSupervisor, got %v %v", got, ok)
	}

	// Foreign config must never stop this external owner.
	foreignCfg := filepath.Join(fix.parent, "foreign-runtime.json")
	if err := supervisor.StopVerifiedOwner(waitCtx, fix.storeRoot, foreignCfg, time.Second, time.Second); !errors.Is(err, supervisor.ErrOwnerMismatch) {
		t.Fatalf("expected ErrOwnerMismatch for foreign config, got %v", err)
	}
	if err := syscall.Kill(extPID, 0); err != nil {
		t.Fatalf("foreign config must not have signaled external owner %d: %v", extPID, err)
	}

	// Explicit quit (ShutdownAllFirstRuntimes) must genuinely stop the attached external owner.
	stopCtx := testContext(t, 5*time.Second)
	if err := ShutdownAllFirstRuntimes(stopCtx); err != nil {
		t.Fatalf("ShutdownAllFirstRuntimes failed on attached handle: %v", err)
	}
	select {
	case <-extDone:
	case <-time.After(3 * time.Second):
		t.Fatalf("external owner %d did not exit after ShutdownAllFirstRuntimes", extPID)
	}
	waitPIDDead(t, extPID)
	if grandchildPID > 1 {
		_ = syscall.Kill(grandchildPID, syscall.SIGKILL)
	}

	lock, err := supervisor.AcquireOwner(fix.storeRoot)
	requireTestf(t, err == nil, "expected .service-owner cleanly released after attached shutdown, got %v", err)
	_ = lock.Release()
	requireNoRuntimeHandle(t, fix.configPath)
}

func TestShutdownAllFirstRuntimesCancelsInFlightStartupWithoutOrphan(t *testing.T) {
	t.Cleanup(func() { _ = ShutdownAllFirstRuntimes(context.Background()) })

	metaDir := privateTestRoot(t)
	triggerFile := filepath.Join(metaDir, "never-ready")
	grandchildFile := filepath.Join(metaDir, "grandchild.pid")
	fix, prepared := newSyntheticFirstRuntimeFixture(t, "launcher", map[string]string{
		"MEMLANE_BOOTSTRAP_TRIGGER_FILE":    triggerFile,
		"MEMLANE_BOOTSTRAP_GRANDCHILD_FILE": grandchildFile,
	})

	// Also verify TrackStartupContext is canceled by ShutdownAllFirstRuntimes.
	trackedCtx, releaseTracked := TrackStartupContext(context.Background())
	defer releaseTracked()

	startDone := make(chan error, 1)
	go func() {
		ctx := testContext(t, 30*time.Second)
		_, err := startTestRuntime(ctx, prepared)
		startDone <- err
	}()

	// Wait until the Setsid launcher & grandchild have spawned and written starting owner receipt,
	// while StartFirstRuntimeHandle is still blocked waiting for readiness.
	var launcherPID, grandchildPID int
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if rec, _, readErr := supervisor.ReadOwnerRecord(fix.storeRoot); readErr == nil && rec.PID > 1 {
			launcherPID = rec.PID
		}
		if b, readErr := os.ReadFile(grandchildFile); readErr == nil && len(bytes.TrimSpace(b)) > 0 {
			grandchildPID, _ = strconv.Atoi(strings.TrimSpace(string(b)))
		}
		if launcherPID > 1 && grandchildPID > 1 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	requireTestf(t, launcherPID > 1 && grandchildPID > 1, "expected in-flight launcher (%d) and grandchild (%d) to spawn before readiness", launcherPID, grandchildPID)

	// Simulate keep-alive-disabled quit during the first-startup window.
	stopCtx := testContext(t, 5*time.Second)
	if err := ShutdownAllFirstRuntimes(stopCtx); err != nil {
		t.Fatalf("ShutdownAllFirstRuntimes during in-flight startup failed: %v", err)
	}

	requireTest(t, trackedCtx.Err() != nil, "expected TrackStartupContext to be canceled by ShutdownAllFirstRuntimes")
	select {
	case err := <-startDone:
		requireTest(t, err != nil, "expected canceled StartFirstRuntimeHandle to return error")
	case <-time.After(5 * time.Second):
		t.Fatal("StartFirstRuntimeHandle hung after ShutdownAllFirstRuntimes")
	}

	waitPIDDead(t, launcherPID)
	waitPIDDead(t, grandchildPID)

	requireNoRuntimeHandle(t, fix.configPath)
	lock, err := supervisor.AcquireOwner(fix.storeRoot)
	requireTestf(t, err == nil, "expected .service-owner released after in-flight startup shutdown, got %v", err)
	_ = lock.Release()
}

func writeBootstrapTestJSON(t *testing.T, path string, value any) {
	t.Helper()
	data, err := json.Marshal(value)
	requireNoError(t, err)
	requireNoError(t, os.WriteFile(path, data, 0600))
}

func newReadOnlyRuntimeFixture(t *testing.T) FirstRuntime {
	t.Helper()
	home := privateTestRoot(t)
	store := filepath.Join(home, "library")
	requireNoError(t, os.Mkdir(store, 0700))
	storeID := strings.Repeat("c", 32)
	configPath := filepath.Join(home, "runtime.json")
	writeTestStoreReceipt(t, store, storeID, "owner", "key")
	writeBootstrapTestJSON(t, configPath, firstRuntimeConfig{
		StoreRoot: store, Engine: "native", TokenFile: filepath.Join(store, "owner.token"),
		First: &FirstInstallation{Schema: 1, StoreID: storeID, Setup: true},
	})
	return FirstRuntime{
		ConfigPath: configPath, StoreRoot: store, Resources: home, HostHome: home,
		Executable: filepath.Join(home, "nonexistent-launcher"),
	}
}

func TestStartFirstRuntimeRefusesHeldUpgradeLock(t *testing.T) {
	t.Parallel()
	prepared := newReadOnlyRuntimeFixture(t)
	lock, err := supervisor.AcquireUpgradeLock(prepared.StoreRoot)
	requireNoError(t, err)
	defer lock.Release()
	ctx := t.Context()
	for name, start := range map[string]func() error{
		"handle":   func() error { _, err := StartFirstRuntimeHandle(ctx, prepared); return err },
		"detached": func() error { return StartFirstRuntimeDetached(ctx, prepared) },
	} {
		if err := start(); !errors.Is(err, supervisor.ErrUpgradeLocked) {
			t.Errorf("%s startup returned %v", name, err)
		}
	}
}

func TestStartFirstRuntimeDetachedKeepsLauncherOnTimeout(t *testing.T) {
	t.Parallel()
	prepared := newReadOnlyRuntimeFixture(t)
	script := filepath.Join(prepared.HostHome, "launcher.sh")
	childPID := filepath.Join(prepared.HostHome, "launcher.pid")
	writeWarmBootstrapScript(t, script, "echo $$ > \"$HOME/launcher.pid\"\necho launcher-ready-to-wait\nexec /bin/sleep 30\n")
	prepared.Executable = script
	ctx := testContext(t, 200*time.Millisecond)
	err := StartFirstRuntimeDetached(ctx, prepared)
	requireTest(t, errors.Is(err, context.DeadlineExceeded), err)
	raw := readTestFile(t, childPID)
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	requireTest(t, err == nil && pid > 1, pid, err)
	defer syscall.Kill(pid, syscall.SIGKILL)
	if err := syscall.Kill(pid, 0); err != nil {
		t.Fatal("launcher stopped on timeout", err)
	}
	if group, err := syscall.Getpgid(pid); group != pid || err != nil {
		t.Fatal("launcher not detached", group, err)
	}
	logPath := filepath.Join(prepared.HostHome, "runtime-logs", "launcher.log")
	if info, err := os.Stat(logPath); err != nil || info.Mode().Perm() != 0600 {
		t.Fatal(info, err)
	}
	if log, err := os.ReadFile(logPath); err != nil || !strings.Contains(string(log), "launcher-ready-to-wait") {
		t.Fatal(string(log), err)
	}
}

func TestStartFirstRuntimeDetachedReportsEarlyExit(t *testing.T) {
	t.Parallel()
	prepared := newReadOnlyRuntimeFixture(t)
	script := filepath.Join(prepared.HostHome, "launcher.sh")
	writeWarmBootstrapScript(t, script, "exit 7\n")
	prepared.Executable = script
	ctx := testContext(t, 2*time.Second)
	var exitErr *exec.ExitError
	if err := StartFirstRuntimeDetached(ctx, prepared); !errors.As(err, &exitErr) || exitErr.ExitCode() != 7 {
		t.Fatal(err)
	}
}

func TestStartFirstRuntimeDetachedObservesOwnerAfterLauncherExit(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"releases lock", "different config"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			// FIFO rendezvous uses wall time while the launcher is blocked in a syscall.
			signalCtx := testContext(t, 3*time.Second)
			signalDeadline := signalCtx.Done()
			ticker := time.NewTicker(time.Millisecond)
			defer ticker.Stop()
			synctest.Test(t, func(t *testing.T) {
				prepared := newReadOnlyRuntimeFixture(t)
				fifo := filepath.Join(prepared.HostHome, "launcher-exit")
				requireNoError(t, syscall.Mkfifo(fifo, 0600))
				script := filepath.Join(prepared.HostHome, "launcher.sh")
				writeWarmBootstrapScript(t, script, "exec 3<> \"$HOME/launcher-exit\"\nread -r -t 5 line <&3\nexit 1\n")
				prepared.Executable = script
				ctx := testContext(t, 3*time.Second)
				done := make(chan error, 1)
				go func() { done <- StartFirstRuntimeDetached(ctx, prepared) }()
				signal := openDetachedTestSignal(t, signalDeadline, fifo, done, ticker.C)
				owner, err := supervisor.AcquireOwner(prepared.StoreRoot)
				requireNoError(t, err)
				defer owner.Release()
				if _, err := signal.WriteString("\n"); err != nil {
					t.Fatal(err)
				}
				requireNoError(t, signal.Close())
				// The launcher has exited and readiness is waiting on the next tick.
				synctest.Wait()
				requireStartupPending(t, done)
				if mode == "releases lock" {
					requireNoError(t, owner.Release())
					if err := <-done; err == nil || err.Error() != "competing runtime owner exited before readiness" {
						t.Fatalf("detached startup = %v, want competing owner exit", err)
					}
				} else {
					writeBootstrapTestJSON(t, filepath.Join(prepared.StoreRoot, ".memlane-dev-owner.json"), supervisor.OwnerRecord{
						PID: os.Getpid(), Config: filepath.Join(prepared.HostHome, "foreign.json"),
						OfficialData: prepared.StoreRoot, Phase: "starting",
					})
					if err := <-done; !errors.Is(err, supervisor.ErrOwnerMismatch) {
						t.Fatalf("detached startup = %v, want owner mismatch", err)
					}
				}
				upgrade, err := supervisor.AcquireUpgradeLock(prepared.StoreRoot)
				requireTestf(t, err == nil, "upgrade lock retained: %v", err)
				upgrade.Release()
			})
		})
	}
}

func TestStartFirstRuntimeDetachedCompetingOwner(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, want string }{
		{"releases lock", "competing runtime owner exited before readiness"},
		{"different config", supervisor.ErrOwnerMismatch.Error()},
		{"different process", supervisor.ErrOwnerProcessChanged.Error()},
		{"invalid receipt", "unexpected end of JSON input"},
		{"unexpected phase", `competing runtime owner entered unexpected phase "stopping" before readiness`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			verify := func(t *testing.T) {
				t.Helper()
				prepared := newReadOnlyRuntimeFixture(t)
				lock, err := supervisor.AcquireOwner(prepared.StoreRoot)
				requireNoError(t, err)
				t.Cleanup(func() { lock.Release() })
				path := filepath.Join(prepared.StoreRoot, ".memlane-dev-owner.json")
				rec := supervisor.OwnerRecord{PID: os.Getpid(), Config: prepared.ConfigPath, OfficialData: prepared.StoreRoot, Phase: "starting"}
				switch tc.name {
				case "different config":
					rec.Config = filepath.Join(prepared.HostHome, "foreign.json")
				case "different process":
					rec.Started = "different kernel identity"
				case "unexpected phase":
					rec.Phase = "stopping"
				}
				switch tc.name {
				case "invalid receipt":
					writeTestText(t, path, "{")
				case "releases lock":
				default:
					writeBootstrapTestJSON(t, path, rec)
				}
				ctx := testContext(t, 3*time.Second)
				done := make(chan error, 1)
				go func() { done <- StartFirstRuntimeDetached(ctx, prepared) }()
				if tc.name == "releases lock" {
					synctest.Wait()
					requireStartupPending(t, done)
					lock.Release()
				}
				select {
				case err := <-done:
					requireErrorContains(t, err, tc.want)
				case <-ctx.Done():
					t.Fatal("detached startup did not return promptly")
				}
				requireReleasedUpgradeLock(t, prepared.StoreRoot)
			}
			if tc.name == "releases lock" {
				synctest.Test(t, verify)
			} else {
				verify(t)
			}
		})
	}
}

func requireStartupPending(t *testing.T, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		t.Fatalf("detached startup exited before observing the competing owner: %v", err)
	default:
	}
}

func TestWaitFirstRuntimeDetachedRejectsInvalidConfig(t *testing.T) {
	t.Parallel()
	prepared := newReadOnlyRuntimeFixture(t)
	writeTestText(t, prepared.ConfigPath, "{")
	ctx := testContext(t, 3*time.Second)
	err := waitFirstRuntimeDetached(ctx, prepared.StoreRoot, prepared.ConfigPath, make(chan error))
	var syntaxErr *json.SyntaxError
	requireTestf(t, errors.As(err, &syntaxErr), "detached readiness = %v, want invalid configuration error", err)
}

func requireRuntimeOwnerTestSupport(t *testing.T) {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) {
		t.Skipf("loopback listen unavailable in sandbox: %v", err)
	}
	requireNoError(t, err)
	listener.Close()
	if _, err := supervisor.ProcessStartTime(context.Background(), os.Getpid()); errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) {
		t.Skipf("ps unavailable in sandbox: %v", err)
	} else if err != nil {
		t.Fatal(err)
	}
}

func openDetachedTestSignal(t *testing.T, deadline <-chan struct{}, fifo string, done <-chan error, ticks <-chan time.Time) *os.File {
	t.Helper()
	for {
		signal, err := os.OpenFile(fifo, os.O_WRONLY|syscall.O_NONBLOCK, 0)
		if err == nil {
			t.Cleanup(func() { signal.Close() })
			return signal
		}
		requireTest(t, errors.Is(err, syscall.ENXIO), err)
		select {
		case err := <-done:
			t.Fatalf("launcher exited before opening the test FIFO: %v", err)
		case <-deadline:
			t.Fatal("launcher did not open the test FIFO")
		case <-ticks:
		}
	}
}

func runtimeHandleForTest(configPath string) (*FirstRuntimeHandle, bool) {
	config, err := loadFirstRuntimeConfig(configPath)
	if err != nil {
		return nil, false
	}
	h := firstRuntimeHandles.get(canonicalRuntimePath(config.Root))
	return h, h != nil
}

func shutdownRuntimeForTest(ctx context.Context, configPath string) error {
	h, ok := runtimeHandleForTest(configPath)
	if !ok {
		return ShutdownExternalRuntime(ctx, configPath)
	}
	return h.Shutdown(ctx)
}
