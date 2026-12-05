package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/zwhu/memlane"
	"github.com/zwhu/memlane/core/hooks"
	"github.com/zwhu/memlane/kit/agents"
	"github.com/zwhu/memlane/kit/daemon"
	"golang.org/x/image/draw"
)

func runDev(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		return reportError(stderr, errors.New("usage: memlane dev <start|status|open|stop|recover|sync-hooks> [flags]"))
	}
	if args[0] == "sync-hooks" {
		return runDevSyncHooks(args[1:], stdout, stderr)
	}
	flags := commandFlags("dev "+args[0], stderr)
	path := flags.String("config", "", "runtime configuration")
	noUI := flags.Bool("no-ui", false, "start gateway without the desktop app")
	jsonOut := flags.Bool("json", false, "print JSON")
	if ok, code := parseFlags(flags, args[1:], true); !ok {
		return code
	}
	cfg, err := readRuntime(*path)
	if err != nil {
		return reportError(stderr, err)
	}
	resolved, err := resolveRuntime(cfg)
	if err != nil {
		return reportError(stderr, err)
	}
	cfg.StoreRoot, cfg.GatewayURL = resolved.CanonicalStoreRoot, resolved.GatewayURL
	ownerConfig, err := daemonOwnerConfig(cfg, nil)
	if err != nil {
		return reportError(stderr, err)
	}
	var message string
	switch args[0] {
	case "start":
		err = startDev(ctx, cfg, ownerConfig.LockConfig, *noUI)
		message = "ready"
	case "status":
		inspection, err := ownerConfig.LockConfig.InspectOwnerReadOnly(cfg.StoreRoot)
		if err != nil {
			return reportError(stderr, err)
		}
		status := devStatus(ctx, cfg, inspection)
		return printResult(stdout, stderr, *jsonOut, status.Status, status)
	case "open":
		err, message = openDev(cfg), "opened"
	case "stop":
		err, message = stopResolvedOwner(ctx, cfg, ownerConfig.LockConfig), "stopped"
	case "recover":
		var recovery daemon.RecoverResult
		recovery, err = daemon.RecoverStaleOwner(ctx, daemon.RecoverOptions{LockConfig: ownerConfig.LockConfig, StoreRoot: cfg.StoreRoot, ConfigPath: cfg.Path, CheckURLs: []string{cfg.GatewayURL}})
		if err == nil {
			return printResult(stdout, stderr, *jsonOut, recovery.Status, recovery)
		}
	default:
		err = fmt.Errorf("unknown dev command %q", args[0])
	}
	if err != nil {
		return reportError(stderr, err)
	}
	return printResult(stdout, stderr, *jsonOut, message, map[string]string{"status": message})
}

type devRuntimeStatus struct {
	EngineOK    bool   `json:"engine_ok"`
	GatewayOK   bool   `json:"gateway_ok"`
	Healthy     bool   `json:"healthy"`
	OwnerLocked bool   `json:"owner_locked"`
	Status      string `json:"status"`
}

func devStatus(ctx context.Context, cfg runtimeConfig, owner daemon.OwnerInspection) devRuntimeStatus {
	if !owner.Locked {
		if owner.HasReceipt {
			return devRuntimeStatus{Status: "stale"}
		}
		return devRuntimeStatus{Status: "stopped"}
	}
	gatewayOK, engineOK, status, pid := gatewayHealth(ctx, cfg)
	if owner.HasReceipt && owner.Record.PID > 0 && pid != owner.Record.PID {
		return devRuntimeStatus{Status: "unavailable", OwnerLocked: true}
	}
	if !gatewayOK {
		status = "unavailable"
	}
	return devRuntimeStatus{
		Status: firstNonempty(status, "ready"), Healthy: gatewayOK,
		GatewayOK: gatewayOK, EngineOK: engineOK, OwnerLocked: true,
	}
}

func stopOwner(ctx context.Context, cfg runtimeConfig) error {
	resolved, err := resolveRuntime(cfg)
	if err != nil {
		return err
	}
	cfg.StoreRoot = resolved.OwnerLockDir
	ownerConfig, err := daemonOwnerConfig(cfg, nil)
	if err != nil {
		return err
	}
	return stopResolvedOwner(ctx, cfg, ownerConfig.LockConfig)
}

func stopResolvedOwner(ctx context.Context, cfg runtimeConfig, lock daemon.LockConfig) error {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	return lock.StopVerifiedOwner(ctx, cfg.StoreRoot, cfg.Path, 38*time.Second, 3*time.Second)
}

func printResult(stdout, stderr io.Writer, jsonOut bool, label string, result any) int {
	if jsonOut {
		return reportError(stderr, json.NewEncoder(stdout).Encode(result))
	}
	_, err := fmt.Fprintln(stdout, label)
	return reportError(stderr, err)
}

func gatewayHealth(ctx context.Context, cfg runtimeConfig) (gatewayOK, engineOK bool, status string, ownerPID int) {
	token, err := hooks.ReadPrivateKey(cfg.ManagementTokenFile)
	if err != nil {
		return false, false, "", 0
	}
	addr, err := loopbackAddress(cfg.GatewayURL)
	if err != nil {
		return false, false, "", 0
	}
	get := func(path string) map[string]any {
		result, _ := daemon.LoopbackGetJSON(ctx, "http://"+addr, path, map[string]string{"Authorization": "Bearer " + token}, time.Second)
		return result
	}
	state := get("/api/health")
	gatewayOK = state["gateway_ok"] == true || state["ok"] == true
	if rawEngineOK, exists := state["engine_ok"]; exists {
		engineOK = rawEngineOK == true
	} else {
		engineOK = state["ok"] == true
	}
	status, _ = state["status"].(string)
	pid, _ := state["owner_pid"].(float64)
	if gatewayOK && pid <= 0 {
		pid, _ = get("/v1/runtime/monitor")["owner_pid"].(float64)
	}
	return gatewayOK, engineOK, status, int(max(pid, 0))
}

func gatewayReadyForOwner(ctx context.Context, cfg runtimeConfig, expectedOwnerPID int) bool {
	gatewayOK, _, _, ownerPID := gatewayHealth(ctx, cfg)
	return gatewayOK && (expectedOwnerPID <= 0 || ownerPID == expectedOwnerPID)
}

func startDev(ctx context.Context, cfg runtimeConfig, lockConfig daemon.LockConfig, noUI bool) error {
	if err := cfg.validateNativeStore(); err != nil {
		return err
	}
	if err := ensureNativeStoreRoot(cfg.StoreRoot); err != nil {
		return err
	}
	inspection, err := lockConfig.InspectOwnerReadOnly(cfg.StoreRoot)
	if err != nil {
		return err
	}
	if inspection.Locked {
		owner, err := lockConfig.VerifyOwnerRecord(ctx, cfg.StoreRoot, cfg.Path)
		if err != nil {
			return err
		}
		if !gatewayReadyForOwner(ctx, cfg, owner.PID) {
			return errors.New("store owner is running but gateway is unhealthy")
		}
	} else {
		if inspection.HasReceipt {
			return errors.New("store has a stale owner receipt; run memlane dev recover")
		}
		if err := refuseLegacyRuntimeStore(ctx, cfg.StoreRoot); err != nil {
			return err
		}
		cmd, err := launchDetached(cfg, "daemon")
		if err != nil {
			return err
		}
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		wait, cancel := context.WithTimeout(ctx, 100*time.Second)
		defer cancel()
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
	ready:
		for {
			select {
			case err := <-done:
				return fmt.Errorf("daemon exited before readiness: %v", err)
			case <-wait.Done():
				signalErr := cmd.Process.Signal(syscall.SIGTERM)
				if errors.Is(signalErr, os.ErrProcessDone) {
					signalErr = nil
				}
				return errors.Join(wait.Err(), signalErr)
			case <-ticker.C:
				if owner, err := lockConfig.VerifyOwnerRecord(wait, cfg.StoreRoot, cfg.Path); err == nil && owner.PID == cmd.Process.Pid && gatewayReadyForOwner(wait, cfg, owner.PID) {
					break ready
				}
			}
		}
	}
	if !noUI {
		return openDev(cfg)
	}
	return nil
}

func openDev(cfg runtimeConfig) error {
	cmd, err := launchDetached(cfg, "app")
	if err != nil {
		return err
	}
	return cmd.Process.Release()
}

func launchDetached(cfg runtimeConfig, command string) (*exec.Cmd, error) {
	executable, err := os.Executable()
	if err != nil {
		return nil, err
	}
	executable, err = resolveDetachedExecutable(cfg.StoreRoot, executable)
	if err != nil {
		return nil, err
	}
	logPath := filepath.Join(cfg.StoreRoot, "logs", command+".log")
	log, err := daemon.OpenPrivateLog(logPath)
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(executable, command, "--config", cfg.Path)
	cmd.Env = detachedEnv(os.Environ())
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Stdout, cmd.Stderr = log, log
	startErr := cmd.Start()
	closeErr := log.Close()
	if startErr != nil {
		return nil, errors.Join(startErr, closeErr)
	}
	if closeErr != nil {
		return nil, errors.Join(closeErr, cmd.Process.Kill(), cmd.Wait())
	}
	return cmd, nil
}

const devAppInfoPlist = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>CFBundleDevelopmentRegion</key>
	<string>zh_CN</string>
	<key>CFBundleDisplayName</key>
	<string>Memlane</string>
	<key>CFBundleExecutable</key>
	<string>Memlane</string>
	<key>CFBundleIconFile</key>
	<string>AppIcon.icns</string>
	<key>CFBundleIdentifier</key>
	<string>com.memlane.desktop.dev</string>
	<key>CFBundleInfoDictionaryVersion</key>
	<string>6.0</string>
	<key>CFBundleName</key>
	<string>Memlane</string>
	<key>CFBundlePackageType</key>
	<string>APPL</string>
	<key>CFBundleShortVersionString</key>
	<string>0.1.0</string>
	<key>CFBundleVersion</key>
	<string>1</string>
	<key>NSHighResolutionCapable</key>
	<true/>
</dict>
</plist>
`

func resolveDetachedExecutable(_ string, executable string) (string, error) {
	if !isEphemeralExecutable(executable) {
		return executable, nil
	}
	return resolveStagedDevExecutable(executable, true)
}

func isEphemeralExecutable(executable string) bool {
	cleaned := filepath.Clean(executable)
	parts := strings.Split(cleaned, string(filepath.Separator))
	for _, part := range parts {
		if strings.HasPrefix(part, "go-build") || strings.HasPrefix(part, "memlane-task-") {
			return true
		}
	}
	tmp := filepath.Clean(os.TempDir())
	if tmp != "" && strings.HasPrefix(cleaned, tmp+string(filepath.Separator)) {
		return true
	}
	resolvedTmp, tmpErr := filepath.EvalSymlinks(tmp)
	resolvedExe, exeErr := filepath.EvalSymlinks(cleaned)
	return tmpErr == nil && exeErr == nil &&
		strings.HasPrefix(filepath.Clean(resolvedExe), filepath.Clean(resolvedTmp)+string(filepath.Separator))
}

type syncedHost struct {
	Host    string   `json:"host"`
	Changed bool     `json:"changed"`
	Applied bool     `json:"applied"`
	Files   []string `json:"files"`
}

func runDevSyncHooks(args []string, stdout, stderr io.Writer) int {
	flags := commandFlags("dev sync-hooks", stderr)
	path := flags.String("config", "", "runtime configuration")
	host := flags.String("host", "", "specific connected host to sync")
	binary := flags.String("binary", "", "absolute Memlane executable path for hook commands")
	dryRun := flags.Bool("dry-run", false, "preview managed hook changes without writing")
	apply := flags.Bool("apply", false, "apply managed hook changes")
	jsonOut := flags.Bool("json", false, "print JSON")
	if ok, code := parseFlags(flags, args, true); !ok {
		return code
	}
	if *apply && *dryRun {
		return 2
	}
	cfg, err := readRuntime(*path)
	if err != nil {
		return reportError(stderr, err)
	}
	if err := cfg.validateStore(); err != nil {
		return reportError(stderr, err)
	}
	if *apply {
		if cfg.Engine != "" && cfg.Engine != "native" {
			return reportError(stderr, fmt.Errorf("unsupported engine %q for hook sync", cfg.Engine))
		}
		if err := validateNativeStoreFiles(cfg.StoreRoot, cfg.Path); err != nil {
			return reportError(stderr, err)
		}
	}
	targets, err := resolveSyncHookTargets(cfg, *host)
	if err != nil {
		return reportError(stderr, err)
	}
	if len(targets) == 0 {
		return printResult(stdout, stderr, *jsonOut, "Memlane host hook files affected: 0",
			map[string]any{"schema_version": 1, "applied": *apply, "host_files_changed": 0, "binding_updated": false, "hosts": []syncedHost{}})
	}
	binaryPath, err := resolveSyncHooksBinary(*binary, *apply)
	if err != nil {
		return reportError(stderr, err)
	}
	if strings.ContainsAny(binaryPath, "\x00\r\n") {
		return reportError(stderr, errors.New("invalid hook binary path"))
	}
	bindingPath, err := hooks.ResolveBindingFilePath("", os.Getenv)
	if err != nil {
		return reportError(stderr, err)
	}
	bindingUpdates := make([]hooks.HookBindingUpdate, 0, len(targets))
	type hookEdit struct {
		preview hooks.InstallResult
		binary  hooks.SyncedHookBinary
	}
	edits := make([]hookEdit, 0, len(targets))
	for _, opts := range targets {
		opts.BinaryPath = binaryPath
		policy := hooks.DefaultConflictPolicy(hooks.ReadSyncedHookBinary(cfg.StoreRoot, opts.Host, opts.ProfileDir))
		opts.ConflictPolicy = &policy
		res, err := hooks.InstallHostConfig(opts)
		if err != nil {
			return reportError(stderr, fmt.Errorf("%s: %w", opts.Host, err))
		}
		edits = append(edits, hookEdit{preview: res, binary: hooks.SyncedHookBinary{
			Host: opts.Host, ConfigDir: opts.ProfileDir, BinaryPath: binaryPath,
		}})
		bindingUpdates = append(bindingUpdates, hooks.NewHookBindingUpdate(opts, "", hooks.ManagedHooksVersion))
	}
	plan, err := hooks.PlanHookBindingUpsert(bindingPath, cfg.StoreRoot, cfg.GatewayURL, bindingUpdates, false)
	if err != nil {
		return reportError(stderr, err)
	}
	results := make([]syncedHost, 0, len(targets))
	var synced []hooks.SyncedHookBinary
	affected := 0
	editHosts := func() error {
		for _, edit := range edits {
			files := previewPaths(edit.preview.Previews)
			changed := len(files) != 0
			applied := *apply && changed
			if applied {
				if err := hooks.ApplyHostInstallResult(edit.preview); err != nil {
					return errors.Join(fmt.Errorf("%s: %w", edit.binary.Host, err),
						hooks.RecordSyncedHookBinaries(cfg.StoreRoot, synced))
				}
			}
			if *apply {
				synced = append(synced, edit.binary)
			}
			affected += len(files)
			results = append(results, syncedHost{Host: edit.preview.Host, Changed: changed, Applied: applied, Files: files})
		}
		return hooks.RecordSyncedHookBinaries(cfg.StoreRoot, synced)
	}
	bindingUpdated := plan.Changed
	if *apply {
		bindingUpdated, err = plan.Apply(editHosts)
	} else if err = plan.Validate(); err == nil {
		err = editHosts()
	}
	if err != nil {
		return reportError(stderr, err)
	}
	skill, err := hooks.InstallHostSkill(hooks.SkillInstallOptions{DryRun: !*apply})
	if err != nil {
		return reportError(stderr, err)
	}
	return printResult(stdout, stderr, *jsonOut,
		fmt.Sprintf("Memlane host hook files affected: %d, skill: %s", affected, skill.Action),
		map[string]any{
			"schema_version":     1,
			"applied":            *apply,
			"binary":             binaryPath,
			"host_files_changed": affected,
			"binding_updated":    bindingUpdated,
			"skill":              skill,
			"hosts":              results,
		})
}

func previewPaths(previews []agents.EditPreview) []string {
	files := make([]string, len(previews))
	for i, preview := range previews {
		files[i] = preview.Path
	}
	return files
}

func resolveSyncHooksBinary(explicit string, apply bool) (string, error) {
	if explicit = strings.TrimSpace(explicit); explicit != "" {
		if !filepath.IsAbs(explicit) {
			return "", errors.New("binary path must be absolute")
		}
		cleaned := filepath.Clean(explicit)
		info, err := os.Stat(cleaned)
		if err != nil {
			return "", err
		}
		if info.IsDir() || info.Mode()&0o111 == 0 {
			return "", fmt.Errorf("binary path is not an executable file: %s", cleaned)
		}
		return cleaned, nil
	}
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	if !isEphemeralExecutable(exe) {
		return filepath.Clean(exe), nil
	}
	return resolveStagedDevExecutable(exe, apply)
}

func resolveStagedDevExecutable(executable string, apply bool) (string, error) {
	stateDir, err := hooks.UserStateDir("", os.Getenv)
	if err != nil {
		return "", err
	}
	if !apply {
		return hooks.DevStagedExecutablePath(stateDir), nil
	}
	return stageDevExecutable(stateDir, executable)
}

func resolveSyncHookTargets(cfg runtimeConfig, selectedHost string) ([]hooks.InstallOptions, error) {
	home, _ := os.UserHomeDir()
	discovery := agents.DiscoveryOptions{}
	detected := agents.DetectHosts(discovery)
	options := func(host, kind, profile string) hooks.InstallOptions {
		return hooks.InstallOptions{Host: host, ProfileDir: profile, HomeDir: home,
			GatewayURL: cfg.GatewayURL, KeyFile: existingHostKeyFile(cfg, host, kind, profile),
			MCPConfigPath: hooks.DefaultHostMCPConfigPath(host, home)}
	}
	if selectedHost != "" {
		host := hooks.CanonicalHost(selectedHost)
		if host == "" {
			return nil, fmt.Errorf("unknown hook host %q", selectedHost)
		}
		kind := discoveryHost(host)
		profile := agents.DefaultProfileDir(kind, discovery)
		for _, item := range detected {
			if hooks.CanonicalHost(item.Kind) == host && item.ProfileDir != "" {
				profile = item.ProfileDir
				break
			}
		}
		target := options(host, kind, profile)
		if target.KeyFile == "" {
			return nil, fmt.Errorf("host %s is not connected in store (missing agent key file)", host)
		}
		return []hooks.InstallOptions{target}, nil
	}
	var targets []hooks.InstallOptions
	for _, item := range detected {
		if host := hooks.CanonicalHost(item.Kind); host != "" && item.ProfileFound {
			if target := options(host, item.Kind, item.ProfileDir); target.KeyFile != "" {
				targets = append(targets, target)
			}
		}
	}
	return targets, nil
}

func existingHostKeyFile(cfg runtimeConfig, canonicalHost, agentKind, profileDir string) string {
	var profileKey string
	if profileDir != "" {
		profileKey = hooks.AgentKeyPath(cfg.StoreRoot, agentKind, profileDir)
	}
	for _, candidate := range []string{profileKey, cfg.agentKeyFile(canonicalHost)} {
		if candidate != "" {
			if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
				return candidate
			}
		}
	}
	return ""
}

func stageDevExecutable(stateDir, sourcePath string) (string, error) {
	target := hooks.DevStagedExecutablePath(stateDir)
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return "", err
	}
	if runtime.GOOS == "darwin" {
		contentsDir := filepath.Dir(filepath.Dir(target))
		for _, bundle := range []struct{ name, contents string }{
			{"PkgInfo", "APPL????"}, {"Info.plist", devAppInfoPlist},
		} {
			if err := ensureDevBundleFile(filepath.Join(contentsDir, bundle.name), []byte(bundle.contents)); err != nil {
				return "", err
			}
		}
		if err := ensureDevAppIcon(contentsDir); err != nil {
			return "", err
		}
	}

	srcHash, err := fileSHA256(sourcePath)
	if err != nil {
		return "", err
	}
	if dstHash, err := fileSHA256(target); err == nil && dstHash == srcHash {
		return target, nil
	}

	src, err := os.Open(sourcePath)
	if err != nil {
		return "", err
	}
	defer src.Close()
	tmp, err := os.CreateTemp(filepath.Dir(target), ".memlane-stage-*")
	if err != nil {
		return "", err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	_, copyErr := io.Copy(tmp, src)
	if err := errors.Join(copyErr, tmp.Chmod(0o700), tmp.Close()); err != nil {
		return "", err
	}
	if err := os.Rename(tmpPath, target); err != nil {
		return "", err
	}
	return target, nil
}

func ensureDevBundleFile(path string, content []byte) error {
	if existing, err := os.ReadFile(path); err == nil && string(existing) == string(content) {
		return nil
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return os.WriteFile(path, content, 0o600)
}

func ensureDevAppIcon(contentsDir string) error {
	if runtime.GOOS != "darwin" || len(memlane.AppIconPNG) == 0 {
		return nil
	}
	resourcesDir := filepath.Join(contentsDir, "Resources")
	if err := os.MkdirAll(resourcesDir, 0o700); err != nil {
		return err
	}
	icnsPath := filepath.Join(resourcesDir, "AppIcon.icns")
	stampPath := filepath.Join(resourcesDir, ".AppIcon.sha256")
	sum := sha256.Sum256(memlane.AppIconPNG)
	wantStamp := hex.EncodeToString(sum[:])
	if _, err := os.Stat(icnsPath); err == nil {
		if got, readErr := os.ReadFile(stampPath); readErr == nil && strings.TrimSpace(string(got)) == wantStamp {
			return nil
		}
	}
	icon, err := encodeDevAppIcon(memlane.AppIconPNG)
	if err != nil {
		return err
	}
	if err := agents.AtomicWriteFile(icnsPath, icon, 0o600); err != nil {
		return err
	}
	if err := os.WriteFile(stampPath, []byte(wantStamp+"\n"), 0o600); err != nil {
		return err
	}
	now := time.Now()
	_ = os.Chtimes(filepath.Dir(contentsDir), now, now)
	return nil
}

func encodeDevAppIcon(data []byte) ([]byte, error) {
	source, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	out.WriteString("icns")
	out.Write(make([]byte, 4)) // Container length, filled after writing the images.
	for _, entry := range []struct {
		size  int
		types string
	}{
		{16, "icp4"}, {32, "icp5ic11"}, {64, "icp6ic12"}, {128, "ic07"},
		{256, "ic08ic13"}, {512, "ic09ic14"}, {1024, "ic10"},
	} {
		resized := image.NewNRGBA(image.Rect(0, 0, entry.size, entry.size))
		draw.CatmullRom.Scale(resized, resized.Bounds(), source, source.Bounds(), draw.Src, nil)
		var encoded bytes.Buffer
		if err := png.Encode(&encoded, resized); err != nil {
			return nil, err
		}
		for i := 0; i < len(entry.types); i += 4 {
			out.WriteString(entry.types[i : i+4])
			out.Write(binary.BigEndian.AppendUint32(nil, uint32(8+encoded.Len())))
			out.Write(encoded.Bytes())
		}
	}
	icon := out.Bytes()
	binary.BigEndian.PutUint32(icon[4:8], uint32(len(icon)))
	return icon, nil
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// detachedEnv removes ephemeral scripts/task.py scratch paths so long-lived
// daemon and desktop children never inherit a TMPDIR that will be deleted on exit.
func detachedEnv(environ []string) []string {
	out := make([]string, 0, len(environ))
	for _, entry := range environ {
		key, value, ok := strings.Cut(entry, "=")
		if ok {
			switch key {
			case "MEMLANE_DISK_TASK", "MEMLANE_TASK_OWNER_PID":
				continue
			case "TMPDIR", "TMP", "TEMP":
				clean := filepath.Clean(value)
				if strings.HasPrefix(filepath.Base(clean), "memlane-task-") {
					if parent := filepath.Dir(clean); key == "TMPDIR" && parent != "." {
						out = append(out, "TMPDIR="+parent+string(filepath.Separator))
					}
					continue
				}
			}
		}
		out = append(out, entry)
	}
	return out
}
