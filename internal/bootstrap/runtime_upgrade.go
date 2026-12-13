package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/kit/daemon"
)

type OwnerRuntimeStatus struct {
	State                 string              `json:"state"`
	OwnerLocked           bool                `json:"owner_locked"`
	HasReceipt            bool                `json:"has_receipt"`
	OwnerPID              int                 `json:"owner_pid,omitempty"`
	OwnerStarted          string              `json:"owner_started,omitempty"`
	OwnerPhase            string              `json:"owner_phase,omitempty"`
	OwnerFingerprint      string              `json:"owner_fingerprint,omitempty"`
	RunningRuntimeDir     string              `json:"running_runtime_dir,omitempty"`
	RunningRuntimeHash    string              `json:"running_runtime_hash,omitempty"`
	BundledRuntimeHash    string              `json:"bundled_runtime_hash,omitempty"`
	RunningExecutablePath string              `json:"running_executable_path,omitempty"`
	RunningExecutableHash string              `json:"running_executable_hash,omitempty"`
	CurrentExecutableHash string              `json:"current_executable_hash,omitempty"`
	StaleVersionDetected  bool                `json:"stale_version_detected"`
	DeveloperCheckout     bool                `json:"developer_checkout,omitempty"`
	Record                *daemon.OwnerRecord `json:"-"`
}

// InspectOwnerRuntimeStatus compares the verified owner with bundled assets and the current managed binary without writing files.
func InspectOwnerRuntimeStatus(ctx context.Context, configPath, componentRoot string, assets fs.FS) (OwnerRuntimeStatus, error) {
	return InspectOwnerRuntimeStatusForExecutable(ctx, configPath, componentRoot, "", assets)
}

// InspectOwnerRuntimeStatusForExecutable compares the verified owner with bundled assets and the target executable without writing files.
func InspectOwnerRuntimeStatusForExecutable(ctx context.Context, configPath, componentRoot, executable string, assets fs.FS) (OwnerRuntimeStatus, error) {
	root, err := ComponentRoot(componentRoot)
	if err != nil {
		return OwnerRuntimeStatus{}, err
	}
	var bundledHash string
	if assets != nil {
		bundledHash, err = BundledRuntimeHash(assets)
		if err != nil {
			return OwnerRuntimeStatus{}, err
		}
	}
	expectedExePath, expectedExeHash, requireExeMatch := resolveExpectedExecutableHash(executable, configPath)
	return inspectOwnerRuntimeStatus(ctx, configPath, filepath.Join(root, "installation"), bundledHash, expectedExePath, expectedExeHash, requireExeMatch)
}

func resolveExpectedExecutableHash(executable, configPath string) (resolvedPath, hash string, requireMatch bool) {
	if strings.TrimSpace(executable) == "" {
		exePath, err := CurrentExecutablePath()
		if err != nil || !IsManagedAppBundleForConfig(exePath, configPath) {
			return "", "", false
		}
		exeHash, err := CurrentExecutableHash()
		if err != nil {
			return "", "", false
		}
		return exePath, exeHash, true
	}
	cleaned := filepath.Clean(executable)
	if isBuildArtifactExecutable(cleaned) {
		return "", "", false
	}
	if IsEphemeralExecutable(cleaned) && (strings.TrimSpace(configPath) == "" || !IsEphemeralExecutable(configPath)) {
		return "", "", false
	}
	resolved, err := filepath.EvalSymlinks(cleaned)
	if err != nil {
		resolved = cleaned
	}
	var exeHash string
	if curPath, curErr := CurrentExecutablePath(); curErr == nil && curPath == resolved {
		exeHash, err = CurrentExecutableHash()
	} else {
		exeHash, err = FileSHA256(resolved)
	}
	if err != nil {
		return "", "", false
	}
	return resolved, exeHash, IsManagedAppBundleForConfig(cleaned, configPath)
}

func inspectOwnerRuntimeStatus(ctx context.Context, configPath, installationRoot, bundledHash, expectedExePath, expectedExeHash string, requireExeMatch bool) (OwnerRuntimeStatus, error) {
	status := OwnerRuntimeStatus{
		BundledRuntimeHash:    bundledHash,
		CurrentExecutableHash: expectedExeHash,
	}
	config, err := loadFirstRuntimeConfig(configPath)
	if err != nil {
		return status, err
	}
	installationRoot, err = domain.CanonicalStorePath(installationRoot)
	if err != nil {
		return status, err
	}
	inspection, err := daemon.InspectOwnerReadOnly(config.Root)
	if err != nil {
		return status, err
	}
	status.OwnerLocked, status.HasReceipt = inspection.Locked, inspection.HasReceipt
	switch {
	case !inspection.Locked && !inspection.HasReceipt:
		status.State = "stopped"
	case !inspection.Locked:
		status.State = "stale_owner"
	case !inspection.HasReceipt:
		status.State = "starting"
	default:
		rec, err := daemon.VerifyOwnerRecord(ctx, config.Root, configPath)
		if ctx.Err() != nil {
			return status, ctx.Err()
		}
		fingerprint := daemon.OwnerFingerprint(rec)
		if err != nil || fingerprint != daemon.OwnerFingerprint(inspection.Record) {
			status.State = "mismatch"
			return status, nil
		}
		status.OwnerPID, status.OwnerStarted, status.OwnerPhase = rec.PID, rec.Started, rec.Phase
		status.OwnerFingerprint, status.Record = fingerprint, &rec
		detectOwnerRuntime(&status, installationRoot, rec)
		resourcesStale := bundledHash != "" && status.RunningRuntimeHash != "" && status.RunningRuntimeHash != bundledHash
		sameExecutablePath := expectedExePath != "" && status.RunningExecutablePath != "" &&
			canonicalRuntimePath(status.RunningExecutablePath) == canonicalRuntimePath(expectedExePath)
		executableStale := expectedExeHash != "" && status.RunningRuntimeHash != "" &&
			((requireExeMatch && status.RunningExecutableHash != expectedExeHash) ||
				(!requireExeMatch && sameExecutablePath && status.RunningExecutableHash != "" && status.RunningExecutableHash != expectedExeHash))
		status.StaleVersionDetected = !status.DeveloperCheckout && (resourcesStale || executableStale)
		switch {
		case status.StaleVersionDetected:
			status.State = "stale_runtime"
		case rec.Phase == "starting":
			status.State = "starting"
		default:
			status.State = "ready"
		}
	}
	return status, nil
}

func detectOwnerRuntime(status *OwnerRuntimeStatus, root string, rec daemon.OwnerRecord) {
	var meta RuntimeOwnerMetadata
	if json.Unmarshal(rec.Metadata, &meta) != nil {
		return
	}
	status.RunningExecutablePath = meta.ExecutablePath
	status.RunningExecutableHash = meta.ExecutableHash
	if !filepath.IsAbs(meta.ResourcesDir) {
		return
	}
	resolved, err := filepath.EvalSymlinks(meta.ResourcesDir)
	if err != nil {
		return
	}
	if filepath.Dir(resolved) != root {
		status.DeveloperCheckout = true
		return
	}
	info, err := os.Stat(resolved)
	if err != nil || !info.IsDir() {
		return
	}
	hash, ok := RuntimeHashFromDir(resolved)
	if ok && (meta.ResourcesHash == "" || meta.ResourcesHash == hash ||
		(len(meta.ResourcesHash) == 64 && strings.HasPrefix(meta.ResourcesHash, hash))) {
		status.RunningRuntimeDir, status.RunningRuntimeHash = resolved, hash
	}
}

func RestartStaleRuntimeOwnerDetached(ctx context.Context, prepared FirstRuntime, fingerprint string, assets fs.FS) error {
	_, err := restartStaleRuntimeOwner(ctx, prepared, fingerprint, assets, defaultFirstRuntimeOptions())
	return err
}

func restartStaleRuntimeOwner(ctx context.Context, prepared FirstRuntime, fingerprint string, assets fs.FS, options firstRuntimeOptions) (*FirstRuntimeHandle, error) {
	ctx, release := TrackStartupContext(ctx)
	defer release()
	if strings.TrimSpace(fingerprint) == "" {
		return nil, errors.New("restart requires an owner fingerprint")
	}
	config, err := validateFirstRuntimeLaunch(prepared)
	if err != nil {
		return nil, err
	}
	canonicalStore, unlock, err := lockFirstRuntimeStore(prepared.StoreRoot)
	if err != nil {
		return nil, err
	}
	defer unlock()

	installationRoot := filepath.Dir(filepath.Clean(prepared.Resources))
	if err := validateManagedResourcePath(installationRoot); err != nil {
		return nil, err
	}
	bundledHash, managed := RuntimeHashFromDir(prepared.Resources)
	if assets != nil {
		bundledHash, err = bundledRuntimeHash(ctx, assets)
		if err != nil {
			return nil, err
		}
	} else if !managed {
		return nil, errors.New("restart requires a prepared managed runtime generation")
	}
	expectedExePath, expectedExeHash, requireExeMatch := resolveExpectedExecutableHash(prepared.Executable, prepared.ConfigPath)
	status, err := inspectOwnerRuntimeStatus(ctx, prepared.ConfigPath, installationRoot, bundledHash, expectedExePath, expectedExeHash, requireExeMatch)
	if err != nil {
		return nil, err
	}
	switch {
	case status.OwnerFingerprint != fingerprint:
		return nil, daemon.ErrOwnerFingerprintMismatch
	case !status.StaleVersionDetected || status.DeveloperCheckout || status.OwnerPhase == "starting":
		return nil, errors.New("restart requires a stale managed runtime owner that has finished starting")
	}
	if assets != nil {
		prepared.Resources, err = PrepareRuntimeResources(ctx, installationRoot, assets)
	} else {
		_, err = privateRead(filepath.Join(prepared.Resources, piExtensionPath))
	}
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	stop := daemon.StopOwnerOptions{
		StoreRoot: prepared.StoreRoot, ConfigPath: prepared.ConfigPath,
		Grace: options.stopGrace, KillWait: options.killWait, ExpectedFingerprint: fingerprint,
		PID: status.OwnerPID, Started: status.OwnerStarted,
		ActivationLockPath: filepath.Join(prepared.StoreRoot, "first-install-activation.lock"),
	}
	if err := daemon.Stop(ctx, stop); err != nil {
		return nil, err
	}
	firstRuntimeHandles.unregister(firstRuntimeHandles.get(canonicalStore))
	if err := updateRuntimeResources(prepared.ConfigPath, config, prepared.Resources); err != nil {
		return nil, err
	}
	handle, err := launchFirstRuntime(ctx, prepared, config, options, canonicalStore)
	if err != nil {
		return handle, err
	}
	post, err := inspectOwnerRuntimeStatus(ctx, prepared.ConfigPath, installationRoot, bundledHash, expectedExePath, expectedExeHash, requireExeMatch)
	if err != nil {
		return handle, fmt.Errorf("verify restarted runtime generation: %w", err)
	}
	return handle, verifyRestartedRuntimeGenerationWithExecutable(post, bundledHash, expectedExeHash, requireExeMatch)
}

func verifyRestartedRuntimeGeneration(post OwnerRuntimeStatus, bundledHash string) error {
	return verifyRestartedRuntimeGenerationWithExecutable(post, bundledHash, "", false)
}

func verifyRestartedRuntimeGenerationWithExecutable(post OwnerRuntimeStatus, bundledHash, expectedExeHash string, requireExeMatch bool) error {
	if !post.OwnerLocked || !post.HasReceipt || post.State != "ready" || post.StaleVersionDetected ||
		post.DeveloperCheckout || post.RunningRuntimeHash != bundledHash {
		return fmt.Errorf("restarted runtime generation mismatch: state=%s running=%q want=%q", post.State, post.RunningRuntimeHash, bundledHash)
	}
	if expectedExeHash != "" && (requireExeMatch || post.RunningExecutableHash != "") && post.RunningExecutableHash != expectedExeHash {
		return fmt.Errorf("restarted runtime executable mismatch: running=%q want=%q", post.RunningExecutableHash, expectedExeHash)
	}
	return nil
}
