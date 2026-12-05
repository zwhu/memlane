package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/zwhu/memlane/internal/supervisor"
)

const (
	helperRunFlag       = "-test.run=^TestFirstRuntimeHelperProcess$"
	testManagementToken = "synthetic-management-token"
)

func managementHandler(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+testManagementToken {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next(w, r)
	}
}

func testJSONResponse(data map[string]any) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(data)
	}
}

func helperCheck(err error, code int, action string) {
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", action, err)
		os.Exit(code)
	}
}

// TestFirstRuntimeHelperProcess acts as a deterministic synthetic launcher or service
// child process for bootstrap-supervisor lifecycle tests.
func TestFirstRuntimeHelperProcess(t *testing.T) {
	if os.Getenv("MEMLANE_BOOTSTRAP_HELPER") != "1" {
		return
	}
	mode := os.Getenv("MEMLANE_BOOTSTRAP_MODE")
	if mode == "grandchild" {
		for {
			time.Sleep(time.Second)
		}
	}

	if mode == "crash" {
		fmt.Fprintln(os.Stderr, "Authorization: Bearer leak-me-never-token")
		fmt.Fprintln(os.Stderr, "api_key=super-secret-value")
		fmt.Fprintln(os.Stderr, "fatal: synthetic launcher crash")
		os.Exit(17)
	}

	// Launcher modes exercise the daemon lifecycle and activation contract.
	storeRoot := os.Getenv("MEMLANE_BOOTSTRAP_STORE")
	configPath := os.Getenv("MEMLANE_BOOTSTRAP_CONFIG")
	serviceAddr := os.Getenv("MEMLANE_BOOTSTRAP_SERVICE_ADDR")
	controlAddr := os.Getenv("MEMLANE_BOOTSTRAP_CONTROL_ADDR")
	triggerFile := os.Getenv("MEMLANE_BOOTSTRAP_TRIGGER_FILE")
	grandchildFile := os.Getenv("MEMLANE_BOOTSTRAP_GRANDCHILD_FILE")
	spawnLogFile := os.Getenv("MEMLANE_BOOTSTRAP_SPAWN_COUNT_FILE")
	logNoiseBytes, _ := strconv.Atoi(os.Getenv("MEMLANE_BOOTSTRAP_NOISE_BYTES"))

	if spawnLogFile != "" {
		if f, err := os.OpenFile(spawnLogFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
			_, _ = fmt.Fprintf(f, "%d\n", os.Getpid())
			_ = f.Close()
		}
	}

	lock, err := supervisor.AcquireOwner(storeRoot)
	helperCheck(err, 3, "acquire owner failed")
	defer func() { _ = lock.Release() }()

	started, err := supervisor.ProcessStartTime(context.Background(), os.Getpid())
	helperCheck(err, 4, "lstart failed")

	if grandchildFile != "" {
		exe, err := os.Executable()
		if err == nil {
			child := exec.Command(exe, helperRunFlag)
			child.Env = []string{"MEMLANE_BOOTSTRAP_HELPER=1", "MEMLANE_BOOTSTRAP_MODE=grandchild"}
			if child.Start() == nil {
				_ = os.WriteFile(grandchildFile, []byte(strconv.Itoa(child.Process.Pid)), 0o600)
			}
		}
	}

	rec := supervisor.OwnerRecord{
		PID:               os.Getpid(),
		Started:           started,
		Phase:             "starting",
		Config:            configPath,
		OfficialData:      storeRoot,
		ServiceURL:        "http://" + serviceAddr,
		ProjectControlURL: "http://" + controlAddr,
		Children:          []int{},
		ServiceChildren:   map[string]int{},
	}
	if resources, err := os.Getwd(); err == nil {
		if hash, managed := RuntimeHashFromDir(resources); managed {
			rec.ResourcesDir, rec.ResourcesHash = resources, hash
		}
	}
	helperCheck(lock.WriteRecord(rec), 5, "write starting owner failed")

	svcLn, err := net.Listen("tcp4", serviceAddr)
	helperCheck(err, 6, "service listen error")
	ctlLn, err := net.Listen("tcp4", controlAddr)
	helperCheck(err, 7, "control listen error")

	ctlMux := http.NewServeMux()
	if mode == "launcher_native" {
		ctlMux.HandleFunc("/api/health", managementHandler(testJSONResponse(map[string]any{
			"gateway_ok": true, "engine_ok": true, "owner_pid": os.Getpid(),
		})))
	}
	ctlMux.HandleFunc("/v1/projects", managementHandler(testJSONResponse(map[string]any{"revision": 1})))

	svcSrv := &http.Server{Handler: http.NewServeMux()}
	ctlSrv := &http.Server{Handler: ctlMux}
	go func() { _ = svcSrv.Serve(svcLn) }()
	go func() { _ = ctlSrv.Serve(ctlLn) }()

	sigCh := make(chan os.Signal, 4)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)

	stop := func() {
		_ = svcSrv.Close()
		_ = ctlSrv.Close()
		_ = lock.RemoveRecord()
		_ = lock.Release()
		os.Exit(0)
	}

	if triggerFile != "" {
		for {
			if b, readErr := os.ReadFile(triggerFile); readErr == nil {
				switch strings.TrimSpace(string(b)) {
				case "crash":
					// Simulate an abrupt failure. The kernel releases the owner's lock and sockets on exit.
					os.Exit(23)
				case "ok":
					break
				default:
					continue
				}
				break
			}
			select {
			case <-sigCh:
				stop()
			case <-time.After(20 * time.Millisecond):
			}
		}
	}

	if mode == "launcher_activate" {
		// Flip setup=false, write applied generation.json & client-state.json so FirstInitializationComplete passes.
		rawCfg, err := os.ReadFile(configPath)
		if err != nil {
			os.Exit(8)
		}
		var cfgMap map[string]any
		if err := json.Unmarshal(rawCfg, &cfgMap); err != nil {
			os.Exit(9)
		}
		firstMap := cfgMap["first_install"].(map[string]any)
		firstMap["setup"] = false
		cfgMap["generation_mode"] = "provider"
		cfgMap["model"] = "synthetic-model"
		cfgMap["generation_file"] = filepath.Join(storeRoot, "generation.json")
		if err := writeFirstRuntimeJSON(configPath, cfgMap); err != nil {
			os.Exit(9)
		}

		generationPath := filepath.Join(storeRoot, "generation.json")
		if _, err := os.Stat(generationPath); err == nil {
			if err := updateActivationJSON(generationPath, map[string]any{"active": FirstGenerationReference{ID: "cand", Revision: 1}}); err != nil {
				os.Exit(9)
			}
		} else {
			gen := map[string]any{
				"schema_version": 2, "active": FirstGenerationReference{ID: "cand", Revision: 1},
				"profiles": map[string]any{"cand": []any{map[string]any{
					"revision": 1, "profile": map[string]string{"mode": "provider", "model": "synthetic-model"},
				}}},
			}
			if err := writeFirstRuntimeJSON(generationPath, gen); err != nil {
				os.Exit(9)
			}
		}

		clientState := map[string]any{
			"schema_version":              1,
			"initialization_completed_at": "2026-11-20T05:00:00Z",
			"first_used_date":             "2026-11-20",
			"first_used_timezone":         "UTC",
		}
		if err := writeFirstRuntimeJSON(filepath.Join(storeRoot, "client-state.json"), clientState); err != nil {
			os.Exit(9)
		}
		rec.Phase = "ready"
	} else {
		rec.Phase = "first_install_setup"
	}

	helperCheck(lock.WriteRecord(rec), 10, "write ready owner failed")

	if logNoiseBytes > 0 {
		fmt.Fprintln(os.Stderr, "Authorization: Bearer super-secret-runtime-token")
		fmt.Fprintln(os.Stderr, strings.Repeat("L", logNoiseBytes))
	}

	<-sigCh
	stop()
}

type syntheticFirstRuntimeFixture struct {
	parent      string
	storeRoot   string
	configPath  string
	wrapperPath string
	serviceAddr string
	controlAddr string
	storeID     string
}

func (fix syntheticFirstRuntimeFixture) cleanup(t *testing.T) {
	t.Helper()
	t.Cleanup(func() { _ = shutdownRuntimeForTest(context.Background(), fix.configPath) })
}

func writeTestStoreReceipt(t *testing.T, root, id, owner, key string) {
	t.Helper()
	writeBootstrapTestJSON(t, filepath.Join(root, "store-identity.json"), StoreReceipt{
		Schema: 1, StoreID: id, SourceCommit: "fixed", OwnerID: owner, KeyID: key, StorageInitialized: true,
	})
}

func reserveTestLoopback(t *testing.T) (addr, origin string) {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	requireNoError(t, err)
	addr = ln.Addr().String()
	_ = ln.Close()
	return addr, "http://" + addr
}

func newSyntheticFirstRuntimeFixture(t *testing.T, mode string, extraEnv map[string]string) (syntheticFirstRuntimeFixture, FirstRuntime) {
	t.Helper()
	parent := privateTestRoot(t)
	storeRoot := filepath.Join(parent, "library")
	resourcesDir := filepath.Join(parent, "resources")
	hostHome := filepath.Join(parent, "home")
	for _, dir := range []string{storeRoot, resourcesDir, hostHome} {
		requireNoError(t, os.MkdirAll(dir, 0o700))
	}

	serviceAddr, serviceOrigin := reserveTestLoopback(t)
	controlAddr, controlOrigin := reserveTestLoopback(t)

	ownerToken := filepath.Join(storeRoot, "owner.token")
	mgmtToken := filepath.Join(storeRoot, "management.token")
	writeTestText(t, ownerToken, "synthetic-owner-token")
	writeTestText(t, mgmtToken, testManagementToken)

	storeID := strings.Repeat("b", 32)
	writeTestStoreReceipt(t, storeRoot, storeID, "synthetic-owner", "synthetic-key")

	exe, err := os.Executable()
	requireNoError(t, err)
	configPath := filepath.Join(parent, "runtime.json")
	wrapperPath := filepath.Join(parent, "daemon-launcher.sh")

	var envLines strings.Builder
	env := map[string]string{
		"HELPER": "1", "MODE": mode, "STORE": storeRoot, "CONFIG": configPath,
		"SERVICE_ADDR": serviceAddr, "CONTROL_ADDR": controlAddr,
	}
	for name, value := range env {
		fmt.Fprintf(&envLines, "export MEMLANE_BOOTSTRAP_%s=%q\n", name, value)
	}
	for name, value := range extraEnv {
		fmt.Fprintf(&envLines, "export %s=%q\n", name, value)
	}
	fmt.Fprintf(&envLines, "exec %q %s", exe, helperRunFlag)
	writeWarmBootstrapScript(t, wrapperPath, envLines.String())

	writeBootstrapTestJSON(t, configPath, map[string]any{
		"first_install":   FirstInstallation{Schema: 1, StoreID: storeID, Setup: true},
		"official_data":   storeRoot,
		"service_commit":  "fixed",
		"token_file":      ownerToken,
		"service_url":     serviceOrigin,
		"generation_file": filepath.Join(storeRoot, "generation.json"),
		"generation_mode": "unconfigured",
		"project_control": map[string]string{
			"url":                   controlOrigin,
			"registry_file":         filepath.Join(storeRoot, "projects.json"),
			"management_token_file": mgmtToken,
			"plugin_dir":            filepath.Join(parent, "plugin"),
		},
	})

	fix := syntheticFirstRuntimeFixture{
		parent:      parent,
		storeRoot:   storeRoot,
		configPath:  configPath,
		wrapperPath: wrapperPath,
		serviceAddr: serviceAddr,
		controlAddr: controlAddr,
		storeID:     storeID,
	}
	prepared := FirstRuntime{
		ConfigPath: configPath,
		StoreRoot:  storeRoot,
		Resources:  resourcesDir,
		Executable: wrapperPath,
		HostHome:   hostHome,
	}
	return fix, prepared
}

func waitPIDDead(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("process %d still alive after shutdown", pid)
}

func testContext(t *testing.T, timeout time.Duration) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), timeout)
	t.Cleanup(cancel)
	return ctx
}

func startTestRuntime(ctx context.Context, prepared FirstRuntime, extras ...firstRuntimeOption) (*FirstRuntimeHandle, error) {
	defaults := func(opts *firstRuntimeOptions) {
		opts.readyPollInterval = 25 * time.Millisecond
		shortTestStop(opts)
	}
	return StartFirstRuntimeHandle(ctx, prepared, append([]firstRuntimeOption{defaults}, extras...)...)
}

func shortTestStop(opts *firstRuntimeOptions) {
	opts.stopGrace, opts.killWait = 2*time.Second, 2*time.Second
}

func requireRuntimeReady(t *testing.T, ctx context.Context, config string) {
	t.Helper()
	ready, err := FirstRuntimeReady(ctx, config)
	requireNoError(t, err)
	requireTest(t, ready, "runtime did not become ready")
}

func requireErrorContains(t *testing.T, err error, want string) {
	t.Helper()
	requireTestf(t, err != nil && strings.Contains(err.Error(), want), "got %v, want error containing %q", err, want)
}

func requireSingleSpawn(t *testing.T, path string) {
	t.Helper()
	requireEqual(t, len(strings.Split(strings.TrimSpace(string(readTestFile(t, path))), "\n")), 1)
}

func requireNoRuntimeHandle(t *testing.T, config string) {
	t.Helper()
	handle, ok := runtimeHandleForTest(config)
	requireTest(t, !ok, "unexpected registered runtime handle", handle)
}

func requireReleasedOwner(t *testing.T, root string) {
	t.Helper()
	lock, err := supervisor.AcquireOwner(root)
	requireNoError(t, err)
	requireNoError(t, lock.Release())
}

func requireReleasedUpgradeLock(t *testing.T, root string) {
	t.Helper()
	lock, err := supervisor.AcquireUpgradeLock(root)
	requireNoError(t, err)
	requireNoError(t, lock.Release())
}

func waitTestPID(path string) int {
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(25 * time.Millisecond) {
		if data, err := os.ReadFile(path); err == nil {
			if pid, _ := strconv.Atoi(strings.TrimSpace(string(data))); pid > 1 {
				return pid
			}
		}
	}
	return 0
}

var bootstrapWarmDispatcher string

func TestMain(m *testing.M) {
	var warmDir string
	if os.Getenv("MEMLANE_BOOTSTRAP_HELPER") != "1" {
		if dir, err := os.MkdirTemp("", "memlane-launcher-warm-"); err == nil {
			warmDir = dir
			p := filepath.Join(dir, "warm-dispatcher.sh")
			body := "#!/bin/sh\nif [ -f \"$0.body.sh\" ]; then\n  . \"$0.body.sh\"\nfi\n"
			if os.WriteFile(p, []byte(body), 0500) == nil {
				_ = exec.Command(p).Run()
				bootstrapWarmDispatcher = p
			}
		}
	}
	code := m.Run()
	if warmDir != "" {
		_ = os.RemoveAll(warmDir)
	}
	os.Exit(code)
}

func writeWarmBootstrapScript(t *testing.T, target, script string) {
	t.Helper()
	if bootstrapWarmDispatcher != "" {
		if err := os.WriteFile(target+".body.sh", []byte(script+"\n"), 0600); err == nil {
			if err := os.Link(bootstrapWarmDispatcher, target); err == nil {
				return
			}
			_ = os.Remove(target + ".body.sh")
		}
	}
	requireNoError(t, os.WriteFile(target, []byte("#!/bin/sh\n"+script+"\n"), 0700))
}
