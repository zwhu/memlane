package bootstrap

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/zwhu/memlane/kit/daemon"
)

func TestFileSHA256AndAppBundleHelpers(t *testing.T) {
	t.Parallel()
	dir := privateTestRoot(t)
	file := filepath.Join(dir, "sample.bin")
	writeTestText(t, file, "memlane-binary-v1")
	h1, err := FileSHA256(file)
	requireNoError(t, err)
	requireTestf(t, len(h1) == 64, "expected 64-char sha256, got %q", h1)

	writeTestText(t, file, "memlane-binary-v2")
	h2, err := FileSHA256(file)
	requireNoError(t, err)
	requireTestf(t, h1 != h2, "expected distinct hashes after overwrite")

	curPath, err := CurrentExecutablePath()
	requireNoError(t, err)
	curHash, err := CurrentExecutableHash()
	requireNoError(t, err)
	requireTest(t, filepath.IsAbs(curPath) && len(curHash) == 64, curPath, curHash)

	requireTest(t, isAppBundleExecutable("/Applications/Memlane.app/Contents/MacOS/Memlane"), "expected .app path")
	requireTest(t, !isAppBundleExecutable("/usr/local/bin/memlane"), "unexpected non-.app path")
	bundleRoot, ok := AppBundleRootFromExecutable("/Applications/Memlane.app/Contents/MacOS/Memlane")
	requireTestf(t, ok && bundleRoot == "/Applications/Memlane.app", "bundleRoot=%q ok=%v", bundleRoot, ok)
	tempBundleExe := filepath.Join(dir, "Memlane.app/Contents/MacOS/Memlane")
	requireTest(t, !IsManagedAppBundleExecutable(tempBundleExe),
		"expected tempdir .app bundle to be treated as ephemeral")
	requireTest(t, IsManagedAppBundleForConfig(tempBundleExe, filepath.Join(dir, "runtime.json")),
		"expected tempdir .app bundle with tempdir config to qualify for isolated E2E")
	requireTest(t, !IsManagedAppBundleForConfig(tempBundleExe, "/Users/demo/Library/Application Support/Memlane/runtime.json"),
		"expected tempdir .app bundle never to qualify for host production config")
	requireTest(t, !IsManagedAppBundleForConfig(filepath.Join(dir, "go-build123/Memlane.app/Contents/MacOS/Memlane"), filepath.Join(dir, "runtime.json")),
		"expected go-build artifact never to qualify")
}

func TestInspectOwnerRuntimeStatusLegacyBeta6AndBinaryHashUpgrade(t *testing.T) {
	t.Parallel()
	pid := os.Getpid()
	started, err := daemon.ProcessStartTime(t.Context(), pid)
	if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) {
		t.Skipf("ps unavailable in sandbox: %v", err)
	}
	requireNoError(t, err)

	prepared := newReadOnlyRuntimeFixture(t)
	component := filepath.Join(prepared.HostHome, "components")
	assets := testRuntimeAssets("same resources")
	bundledHash, err := BundledRuntimeHash(assets)
	requireNoError(t, err)
	runtimeDir := filepath.Join(component, "installation", "runtime-"+bundledHash)
	requireNoError(t, os.MkdirAll(runtimeDir, 0o700))

	appExe := filepath.Join(prepared.HostHome, "Memlane.app", "Contents", "MacOS", "Memlane")
	requireNoError(t, os.MkdirAll(filepath.Dir(appExe), 0o700))
	writeTestText(t, appExe, "binary-v2-payload")
	appExeHash, err := FileSHA256(appExe)
	requireNoError(t, err)

	plainExe := filepath.Join(prepared.HostHome, "plain-launcher")
	writeTestText(t, plainExe, "plain-v2-payload")

	lock, err := daemon.AcquireOwner(prepared.StoreRoot)
	requireNoError(t, err)
	defer lock.Release()
	defer lock.RemoveRecord()

	writeRecord := func(meta RuntimeOwnerMetadata) {
		t.Helper()
		rec := daemon.OwnerRecord{
			PID: pid, Started: started, Phase: "ready", ConfigPath: prepared.ConfigPath,
			StoreRoot: prepared.StoreRoot, Metadata: meta.Encode(),
		}
		requireNoError(t, lock.WriteRecord(rec))
	}

	t.Run("legacy beta.6 owner without executable_hash is stale for .app executable", func(t *testing.T) {
		writeRecord(RuntimeOwnerMetadata{ResourcesDir: runtimeDir, ResourcesHash: bundledHash})
		status, err := InspectOwnerRuntimeStatusForExecutable(t.Context(), prepared.ConfigPath, component, appExe, assets)
		requireNoError(t, err)
		requireTestf(t, status.State == "stale_runtime" && status.StaleVersionDetected &&
			status.RunningExecutableHash == "" && status.CurrentExecutableHash == appExeHash,
			"expected stale_runtime for legacy beta.6 owner, got %+v", status)

		// Non-.app synthetic fixture without executable_hash must not false-positive.
		plainStatus, err := InspectOwnerRuntimeStatusForExecutable(t.Context(), prepared.ConfigPath, component, plainExe, assets)
		requireNoError(t, err)
		requireTestf(t, plainStatus.State == "ready" && !plainStatus.StaleVersionDetected,
			"unexpected stale_runtime for synthetic non-.app owner: %+v", plainStatus)
	})

	t.Run("mismatched executable_hash with identical resources_hash is stale", func(t *testing.T) {
		writeRecord(RuntimeOwnerMetadata{
			ResourcesDir: runtimeDir, ResourcesHash: bundledHash,
			ExecutablePath: appExe, ExecutableHash: strings.Repeat("a", 64),
		})
		status, err := InspectOwnerRuntimeStatusForExecutable(t.Context(), prepared.ConfigPath, component, appExe, assets)
		requireNoError(t, err)
		requireTestf(t, status.State == "stale_runtime" && status.StaleVersionDetected,
			"expected stale_runtime when executable hash changed, got %+v", status)

		// Unrelated non-.app binary at a different path must NOT mark the running .app daemon stale.
		plainStatus, err := InspectOwnerRuntimeStatusForExecutable(t.Context(), prepared.ConfigPath, component, plainExe, assets)
		requireNoError(t, err)
		requireTestf(t, plainStatus.State == "ready" && !plainStatus.StaleVersionDetected,
			"expected unrelated non-.app binary not to mark .app owner stale, got %+v", plainStatus)

		// In-place overwrite of the same non-.app binary path must still be detected as stale.
		writeRecord(RuntimeOwnerMetadata{
			ResourcesDir: runtimeDir, ResourcesHash: bundledHash,
			ExecutablePath: plainExe, ExecutableHash: strings.Repeat("a", 64),
		})
		samePlainStatus, err := InspectOwnerRuntimeStatusForExecutable(t.Context(), prepared.ConfigPath, component, plainExe, assets)
		requireNoError(t, err)
		requireTestf(t, samePlainStatus.State == "stale_runtime" && samePlainStatus.StaleVersionDetected,
			"expected in-place overwrite of same non-.app binary to be stale, got %+v", samePlainStatus)
	})

	t.Run("matching executable_hash and resources_hash is ready", func(t *testing.T) {
		writeRecord(RuntimeOwnerMetadata{
			ResourcesDir: runtimeDir, ResourcesHash: bundledHash,
			ExecutablePath: appExe, ExecutableHash: appExeHash,
		})
		status, err := InspectOwnerRuntimeStatusForExecutable(t.Context(), prepared.ConfigPath, component, appExe, assets)
		requireNoError(t, err)
		requireTestf(t, status.State == "ready" && !status.StaleVersionDetected,
			"expected ready when both hashes match, got %+v", status)
	})

	t.Run("developer checkout is never flagged stale", func(t *testing.T) {
		checkoutDir := filepath.Join(prepared.HostHome, "dev-checkout")
		requireNoError(t, os.MkdirAll(checkoutDir, 0o700))
		writeRecord(RuntimeOwnerMetadata{
			ResourcesDir: checkoutDir, ResourcesHash: bundledHash,
			ExecutablePath: appExe, ExecutableHash: strings.Repeat("b", 64),
		})
		status, err := InspectOwnerRuntimeStatusForExecutable(t.Context(), prepared.ConfigPath, component, appExe, assets)
		requireNoError(t, err)
		requireTestf(t, status.DeveloperCheckout && !status.StaleVersionDetected && status.State == "ready",
			"expected developer checkout to stay ready, got %+v", status)
	})
}

func TestStartLocalRuntimeHotReplacesStaleOwnerAndDeduplicatesConcurrency(t *testing.T) {
	requireRuntimeOwnerTestSupport(t)
	if runtime.GOOS != "darwin" {
		t.Skip("local runtime is macOS only")
	}
	dir := privateTestRoot(t)
	spawnLog := filepath.Join(dir, "spawns.log")
	payloadFile := filepath.Join(dir, "binary.payload")
	writeTestText(t, payloadFile, "daemon-binary-v1")

	fix, prepared := newSyntheticFirstRuntimeFixture(t, "launcher_native", map[string]string{
		"MEMLANE_BOOTSTRAP_SPAWN_COUNT_FILE": spawnLog,
		"MEMLANE_BOOTSTRAP_HASH_FILE":        payloadFile,
	})
	// Place the launcher executable inside a .app/Contents/MacOS layout so
	// InspectLocalRuntime / StartLocalRuntime enforce executable-hash matching.
	appExe := filepath.Join(fix.parent, "Memlane.app", "Contents", "MacOS", "Memlane")
	requireNoError(t, os.MkdirAll(filepath.Dir(appExe), 0o700))
	bodyScript, err := os.ReadFile(prepared.Executable + ".body.sh")
	if err != nil {
		bodyScript = readTestFile(t, prepared.Executable)
	}
	// Have the helper hash appExe directly so modifying appExe simulates an in-place .app overwrite.
	updatedScript := strings.ReplaceAll(string(bodyScript), payloadFile, appExe)
	if !strings.HasPrefix(updatedScript, "#!/bin/sh") {
		updatedScript = "#!/bin/sh\n" + updatedScript
	}
	requireNoError(t, os.WriteFile(appExe, []byte(updatedScript), 0o700))

	cfg := mustLoadRuntimeConfig(t, fix.configPath)
	cfg.Root, cfg.StoreRoot = "", fix.storeRoot
	cfg.Engine, cfg.TokenFile = "native", ""
	cfg.GatewayURL, cfg.CompletionURL = cfg.Control.URL, cfg.Control.URL
	writeBootstrapTestJSON(t, fix.configPath, cfg)

	assets := nativeTestAssets()
	opts := EnvironmentOptions{Root: filepath.Join(fix.parent, "components")}
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := ShutdownExternalRuntime(cleanup, fix.configPath); err != nil {
			t.Error(err)
		}
	})

	// 1. Cold start launches v1 daemon.
	requireNoError(t, StartLocalRuntime(ctx, fix.configPath, appExe, assets, opts))
	v1Status, err := InspectOwnerRuntimeStatusForExecutable(ctx, fix.configPath, opts.Root, appExe, assets)
	requireNoError(t, err)
	v1Hash, err := FileSHA256(appExe)
	requireNoError(t, err)
	requireTestf(t, v1Status.State == "ready" && !v1Status.StaleVersionDetected && v1Status.RunningExecutableHash == v1Hash,
		"v1 status = %+v, want hash %q", v1Status, v1Hash)

	// 2. Simulate in-place overwrite of Memlane.app binary (resources_hash unchanged).
	requireNoError(t, os.WriteFile(appExe, []byte(updatedScript+"\n# upgraded-to-v2\n"), 0o700))
	v2Hash, err := FileSHA256(appExe)
	requireNoError(t, err)
	requireTest(t, v2Hash != v1Hash, "expected appExe hash to change")

	// InspectLocalRuntime must detect stale_runtime without killing the daemon.
	inspected, err := InspectLocalRuntime(ctx, fix.configPath, appExe, assets, opts)
	requireNoError(t, err)
	requireTestf(t, inspected.State == "ready" && inspected.StaleRuntime, "expected StaleRuntime=true, got %+v", inspected)

	// 3. Two concurrent StartLocalRuntime callers must perform exactly one hot swap.
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range errs {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			errs[idx] = StartLocalRuntime(ctx, fix.configPath, appExe, assets, opts)
		}(i)
	}
	wg.Wait()
	for i, callErr := range errs {
		requireTestf(t, callErr == nil, "concurrent caller %d failed: %v", i, callErr)
	}

	v2Status, err := InspectOwnerRuntimeStatusForExecutable(ctx, fix.configPath, opts.Root, appExe, assets)
	requireNoError(t, err)
	requireTestf(t, v2Status.State == "ready" && !v2Status.StaleVersionDetected &&
		v2Status.OwnerFingerprint != v1Status.OwnerFingerprint &&
		v2Status.RunningExecutableHash == v2Hash,
		"v2 status = %+v, v1=%+v, want hash %q", v2Status, v1Status, v2Hash)

	lines := strings.Fields(string(readTestFile(t, spawnLog)))
	requireTestf(t, len(lines) == 2, "expected exactly 2 spawns (v1 + single v2 hot-swap), got %d: %v", len(lines), lines)
}
