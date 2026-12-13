package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/zwhu/memlane/assets/branding"
	"github.com/zwhu/memlane/internal/bootstrap"
	"github.com/zwhu/memlane/kit/daemon"
)

func TestDaemonOwnerConfigUsesSingleReceipt(t *testing.T) {
	store := t.TempDir()
	cfg := runtimeConfig{Path: filepath.Join(store, "runtime.json"), StoreRoot: store, GatewayURL: "http://127.0.0.1:18792"}
	require(t, json.Unmarshal([]byte(`{
		"first_install": {"schema": 1, "store_id": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "setup": true},
		"resources_dir": "runtime-0123456789abcdef",
		"generation_mode": "agent_bridge",
		"generation_reference": {"id": "codex-default", "revision": 4}
	}`), &cfg))
	owner, err := daemon.AcquireOwnerSession(context.Background(), daemonOwnerConfig(cfg))
	require(t, err)
	t.Cleanup(func() { require(t, owner.Stop()) })
	require(t, owner.MarkReady())

	record, _, err := daemon.ReadOwnerRecord(store)
	require(t, err)
	if _, err := os.Stat(filepath.Join(store, daemon.OwnerReceiptName)); err != nil {
		t.Fatal(err)
	}
	if record.Phase != "first_install_setup" || len(record.Endpoints) != 1 || record.Endpoints[0] != cfg.GatewayURL {
		t.Fatalf("unexpected owner record: %+v", record)
	}
	var meta bootstrap.RuntimeOwnerMetadata
	require(t, json.Unmarshal(record.Metadata, &meta))
	if meta.ResourcesDir != filepath.Join(store, cfg.ResourcesDir) || meta.ResourcesHash != "0123456789abcdef" ||
		meta.ExecutablePath == "" || len(meta.ExecutableHash) != 64 ||
		meta.RuntimeConfig != cfg.Path || meta.GenerationMode != cfg.GenerationMode ||
		meta.GenerationReference == nil || *meta.GenerationReference != *cfg.GenerationReference {
		t.Fatalf("owner metadata lost on round-trip: %+v", meta)
	}
}

func TestGatewayReadyForOwnerRejectsForeignOwnerPID(t *testing.T) {
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "mgmt.token")
	require(t, os.WriteFile(tokenFile, []byte("test-management-token-0000000001\n"), 0o600))

	includeHealthPID := true
	monitorPID := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/health":
			resp := map[string]any{
				"ok":         false,
				"gateway_ok": true,
				"engine_ok":  false,
				"status":     "starting",
			}
			if includeHealthPID {
				resp["owner_pid"] = 7777
			}
			_ = json.NewEncoder(w).Encode(resp)
		case "/api/runtime/monitor":
			if monitorPID == 0 {
				http.NotFound(w, r)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"owner_pid": monitorPID})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := runtimeConfig{
		GatewayURL:          srv.URL,
		ManagementTokenFile: tokenFile,
	}
	if gatewayReadyForOwner(context.Background(), cfg, 8888) {
		t.Fatal("expected gatewayReadyForOwner to reject mismatched owner_pid")
	}
	if !gatewayReadyForOwner(context.Background(), cfg, 7777) {
		t.Fatal("expected gatewayReadyForOwner to accept matching owner_pid")
	}

	// Legacy /api/health omitting owner_pid must fall back to /api/runtime/monitor and reject if missing/mismatched.
	includeHealthPID = false
	monitorPID = 0
	if gatewayReadyForOwner(context.Background(), cfg, 7777) {
		t.Fatal("expected gatewayReadyForOwner to reject legacy /api/health when monitor owner_pid is unavailable")
	}
	monitorPID = 8888
	if gatewayReadyForOwner(context.Background(), cfg, 7777) {
		t.Fatal("expected gatewayReadyForOwner to reject mismatched monitor owner_pid")
	}
	monitorPID = 7777
	if !gatewayReadyForOwner(context.Background(), cfg, 7777) {
		t.Fatal("expected gatewayReadyForOwner to accept matching fallback monitor owner_pid")
	}
}

func TestDefaultStoreAppLockSurvivesLibraryCreationAcrossConfigDirectories(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	require(t, err)
	t.Setenv("HOME", home)
	config, err := bootstrap.DefaultRuntimeConfig()
	require(t, err)
	store, err := resolveAppStoreRoot(config, "", "", true)
	require(t, err)
	want, err := bootstrap.ProspectiveStoreRoot(config)
	require(t, err)
	if store != want {
		t.Fatalf("store = %q, want %q", store, want)
	}
	lock, acquired, err := acquireAppInstanceLock(config, store)
	require(t, err)
	if !acquired || lock == nil {
		t.Fatal("could not acquire app lock before initialization")
	}
	defer func() { _ = lock.Release() }()
	if _, err := os.Stat(store); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("locking created the library: %v", err)
	}
	require(t, os.Mkdir(store, 0o700))
	other := filepath.Join(home, "custom", "runtime.json")
	otherLock, acquired, err := acquireAppInstanceLock(other, store)
	require(t, err)
	if acquired || otherLock != nil {
		t.Fatal("second config acquired lock for the same library")
	}
	require(t, lock.Release())
	otherLock, acquired, err = acquireAppInstanceLock(other, store)
	require(t, err)
	if !acquired || otherLock == nil {
		t.Fatal("second config could not acquire lock after the first app released it")
	}
	require(t, otherLock.Release())
}

func TestAppInstanceLockIsolationAndQuitGuard(t *testing.T) {
	storeA := t.TempDir()
	storeB := t.TempDir()
	cfgA := filepath.Join(storeA, "runtime.json")
	cfgB := filepath.Join(storeB, "runtime.json")

	lockA1, acquiredA1, err := acquireAppInstanceLock(cfgA, storeA)
	require(t, err)
	if !acquiredA1 || lockA1 == nil {
		t.Fatal("expected first instance lock on storeA to succeed")
	}
	defer func() { _ = lockA1.Release() }()

	// Second instance for same storeA must fail to acquire and return cleanly without error.
	lockA2, acquiredA2, err := acquireAppInstanceLock(cfgA, storeA)
	require(t, err)
	if acquiredA2 || lockA2 != nil {
		t.Fatal("expected second instance lock on same storeA to be rejected")
	}

	// Different storeB must be completely isolated and acquire cleanly.
	lockB, acquiredB, err := acquireAppInstanceLock(cfgB, storeB)
	require(t, err)
	if !acquiredB || lockB == nil {
		t.Fatal("expected instance lock on distinct storeB to succeed")
	}
	require(t, lockB.Release())

	// Release storeA and verify re-acquisition succeeds.
	require(t, lockA1.Release())
	lockA3, acquiredA3, err := acquireAppInstanceLock(cfgA, storeA)
	require(t, err)
	if !acquiredA3 || lockA3 == nil {
		t.Fatal("expected re-acquiring storeA lock after release to succeed")
	}
	require(t, lockA3.Release())

	// Brand-new first install: .app starts before library/ exists, wizard creates
	// library/, then a second launch via --config must hit the same configDir anchor lock.
	firstDir := t.TempDir()
	firstCfg := filepath.Join(firstDir, "runtime.json")
	firstStore, err := resolveAppStoreRoot(firstCfg, "", "", true)
	require(t, err)
	if firstStore != filepath.Join(firstDir, "library") {
		t.Fatalf("unexpected deterministic first-install store root: %q", firstStore)
	}
	appLock, ok, err := acquireAppInstanceLock(firstCfg, firstStore)
	require(t, err)
	if !ok || appLock == nil {
		t.Fatal("expected brand-new first-install .app lock to succeed")
	}
	defer func() { _ = appLock.Release() }()
	require(t, os.MkdirAll(firstStore, 0o700))
	secondLock, ok2, err := acquireAppInstanceLock(firstCfg, firstStore)
	require(t, err)
	if ok2 || secondLock != nil {
		t.Fatal("expected --config launch targeting same first-install store to be blocked by dual-anchor lock")
	}

	// KeepAliveOnQuit==false shutdown guard: non-owning instance must NEVER stop runtime/daemon.
	var firstCalls, explicitCalls, externalCalls int
	err = shutdownAppRuntimeOnQuit(
		context.Background(),
		false, // ownsInstance == false
		true,
		filepath.Join(storeA, "runtime.json"),
		func(context.Context) error { firstCalls++; return nil },
		func(context.Context, string) error { explicitCalls++; return nil },
		func(context.Context, string) error { externalCalls++; return nil },
	)
	require(t, err)
	if firstCalls != 0 || explicitCalls != 0 || externalCalls != 0 {
		t.Fatalf("non-owning instance must not stop daemon/runtime: first=%d explicit=%d external=%d", firstCalls, explicitCalls, externalCalls)
	}

	// Owning instance with explicit --config calls shutdownFirstRuntimes and stopExplicitOwner.
	err = shutdownAppRuntimeOnQuit(
		context.Background(),
		true,
		true,
		filepath.Join(storeA, "runtime.json"),
		func(context.Context) error { firstCalls++; return nil },
		func(context.Context, string) error { explicitCalls++; return nil },
		func(context.Context, string) error { externalCalls++; return nil },
	)
	require(t, err)
	if firstCalls != 1 || explicitCalls != 1 || externalCalls != 0 {
		t.Fatalf("unexpected owning explicit-config shutdown calls: first=%d explicit=%d external=%d", firstCalls, explicitCalls, externalCalls)
	}
}

func TestDaemonTokenUsesPrivateStore(t *testing.T) {
	store := t.TempDir()
	t.Setenv("TMPDIR", t.TempDir())
	path, err := writeDaemonToken(store, "test-token")
	require(t, err)
	info, err := os.Stat(path)
	require(t, err)
	raw, err := os.ReadFile(path)
	require(t, err)
	if filepath.Dir(path) != store || info.Mode().Perm() != 0o600 || string(raw) != "test-token" {
		t.Fatalf("invalid daemon token at %s", path)
	}
}

func TestResolveDetachedExecutableStagesEphemeralBinary(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	t.Setenv("MEMLANE_STATE_DIR", stateDir)
	ephemeralDir := filepath.Join(root, "memlane-task-xyz", "go-build123", "b001", "exe")
	require(t, os.MkdirAll(ephemeralDir, 0o700))
	ephemeralBin := filepath.Join(ephemeralDir, "memlane")
	payload := []byte("#!/bin/sh\necho ok\n")
	require(t, os.WriteFile(ephemeralBin, payload, 0o700))

	staged, err := resolveDetachedExecutable(ephemeralBin)
	require(t, err)
	if staged == ephemeralBin {
		t.Fatalf("expected ephemeral binary %q to be staged persistently", ephemeralBin)
	}
	devRoot := filepath.Join(stateDir, "dev")
	if !strings.HasPrefix(staged, devRoot+string(filepath.Separator)) {
		t.Fatalf("unexpected staged binary path %q", staged)
	}
	if runtime.GOOS == "darwin" {
		if !strings.HasSuffix(staged, filepath.Join("Memlane.app", "Contents", "MacOS", "Memlane")) {
			t.Fatalf("expected macOS app bundle staged binary, got %q", staged)
		}
		if _, err := os.Stat(filepath.Join(devRoot, "Memlane.app", "Contents", "Info.plist")); err != nil {
			t.Fatalf("expected Info.plist in staged dev bundle: %v", err)
		}
		icon, err := os.ReadFile(filepath.Join(devRoot, "Memlane.app", "Contents", "Resources", "AppIcon.icns"))
		require(t, err)
		if len(icon) < 16 || string(icon[:4]) != "icns" || string(icon[8:12]) != "ic10" ||
			int(binary.BigEndian.Uint32(icon[4:8])) != len(icon) ||
			int(binary.BigEndian.Uint32(icon[12:16])) != len(icon)-8 ||
			!bytes.Equal(icon[16:], branding.AppIconPNG) {
			t.Fatal("staged AppIcon.icns must contain the embedded PNG in a complete ic10 chunk")
		}
	}

	// Re-resolving identical payload reuses staged binary cleanly.
	stagedAgain, err := resolveDetachedExecutable(ephemeralBin)
	require(t, err)
	if stagedAgain != staged {
		t.Fatalf("expected stable staged path %q, got %q", staged, stagedAgain)
	}

	// Non-ephemeral binary outside temp/go-build is returned as-is.
	stableBin := filepath.Join("/usr/local/bin", "memlane")
	gotStable, err := resolveDetachedExecutable(stableBin)
	require(t, err)
	if gotStable != stableBin {
		t.Fatalf("expected stable binary %q unchanged, got %q", stableBin, gotStable)
	}
}

func TestDetachedEnvScrubsTaskScratchVars(t *testing.T) {
	in := []string{
		"PATH=/usr/bin",
		"TMPDIR=/var/folders/aa/bb/T/memlane-task-abc123/",
		"TMP=/var/folders/aa/bb/T/memlane-task-abc123",
		"TEMP=/var/folders/aa/bb/T/memlane-task-abc123",
		"MEMLANE_DISK_TASK=1",
		"MEMLANE_TASK_OWNER_PID=4242",
	}
	got := detachedEnv(in)
	envMap := map[string]string{}
	for _, kv := range got {
		k, v, _ := strings.Cut(kv, "=")
		envMap[k] = v
	}
	if envMap["PATH"] != "/usr/bin" {
		t.Fatalf("PATH lost: %v", envMap)
	}
	if envMap["TMPDIR"] != "/var/folders/aa/bb/T/" {
		t.Fatalf("expected parent TMPDIR, got %q", envMap["TMPDIR"])
	}
	for _, dropped := range []string{"TMP", "TEMP", "MEMLANE_DISK_TASK", "MEMLANE_TASK_OWNER_PID"} {
		if _, exists := envMap[dropped]; exists {
			t.Fatalf("expected %s to be stripped from detached env", dropped)
		}
	}
}
