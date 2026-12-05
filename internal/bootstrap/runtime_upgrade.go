package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/zwhu/memlane/internal/supervisor"
)

type OwnerRuntimeStatus struct {
	State                string                  `json:"state"`
	OwnerLocked          bool                    `json:"owner_locked"`
	HasReceipt           bool                    `json:"has_receipt"`
	OwnerPID             int                     `json:"owner_pid,omitempty"`
	OwnerStarted         string                  `json:"owner_started,omitempty"`
	OwnerPhase           string                  `json:"owner_phase,omitempty"`
	OwnerFingerprint     string                  `json:"owner_fingerprint,omitempty"`
	RunningRuntimeDir    string                  `json:"running_runtime_dir,omitempty"`
	RunningRuntimeHash   string                  `json:"running_runtime_hash,omitempty"`
	BundledRuntimeHash   string                  `json:"bundled_runtime_hash,omitempty"`
	StaleVersionDetected bool                    `json:"stale_version_detected"`
	GraphAssetsPath      string                  `json:"graph_assets_path,omitempty"`
	GraphAssetsStale     bool                    `json:"graph_assets_stale"`
	DeveloperCheckout    bool                    `json:"developer_checkout,omitempty"`
	Record               *supervisor.OwnerRecord `json:"-"`
}

// InspectOwnerRuntimeStatus compares the verified owner with bundled assets without writing files.
func InspectOwnerRuntimeStatus(ctx context.Context, configPath, componentRoot string, assets fs.FS) (OwnerRuntimeStatus, error) {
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
	return inspectOwnerRuntimeStatus(ctx, configPath, filepath.Join(root, "installation"), bundledHash)
}

func inspectOwnerRuntimeStatus(ctx context.Context, configPath, installationRoot, bundledHash string) (OwnerRuntimeStatus, error) {
	status := OwnerRuntimeStatus{BundledRuntimeHash: bundledHash}
	config, err := loadFirstRuntimeConfig(configPath)
	if err != nil {
		return status, err
	}
	installationRoot, err = prospectivePath(installationRoot)
	if err != nil {
		return status, err
	}
	status.GraphAssetsPath, _ = jsonString(config.GraphAssets)
	if graphHash, ok := managedGraphAssetsHash(installationRoot, status.GraphAssetsPath); ok {
		status.GraphAssetsStale = bundledHash != "" && graphHash != bundledHash
	}
	inspection, err := supervisor.InspectOwnerReadOnly(config.Root)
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
		rec, err := supervisor.VerifyOwnerRecord(ctx, config.Root, configPath)
		if ctx.Err() != nil {
			return status, ctx.Err()
		}
		fingerprint := supervisor.OwnerFingerprint(rec)
		if err != nil || fingerprint != supervisor.OwnerFingerprint(inspection.Record) {
			status.State = "mismatch"
			return status, nil
		}
		status.OwnerPID, status.OwnerStarted, status.OwnerPhase = rec.PID, rec.Started, rec.Phase
		status.OwnerFingerprint, status.Record = fingerprint, &rec
		detectOwnerRuntime(&status, installationRoot, rec)
		status.StaleVersionDetected = !status.DeveloperCheckout && bundledHash != "" &&
			status.RunningRuntimeHash != "" && status.RunningRuntimeHash != bundledHash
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

func detectOwnerRuntime(status *OwnerRuntimeStatus, root string, rec supervisor.OwnerRecord) {
	if !filepath.IsAbs(rec.ResourcesDir) {
		return
	}
	resolved, err := filepath.EvalSymlinks(rec.ResourcesDir)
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
	if ok && (rec.ResourcesHash == "" || rec.ResourcesHash == hash ||
		(len(rec.ResourcesHash) == 64 && strings.HasPrefix(rec.ResourcesHash, hash))) {
		status.RunningRuntimeDir, status.RunningRuntimeHash = resolved, hash
	}
}

func RestartStaleRuntimeOwner(ctx context.Context, prepared FirstRuntime, expectedFingerprint string, assets fs.FS, opts ...firstRuntimeOption) (handle *FirstRuntimeHandle, err error) {
	options := resolveFirstRuntimeOptions(opts)
	err = restartStaleRuntimeOwner(ctx, prepared, expectedFingerprint, assets, options, func(prepared FirstRuntime, config firstRuntimeConfig, canonicalStore string) error {
		var startErr error
		handle, startErr = startFirstRuntimeHandleLocked(ctx, prepared, config, options, canonicalStore)
		return startErr
	})
	return handle, err
}

func RestartStaleRuntimeOwnerDetached(ctx context.Context, prepared FirstRuntime, expectedFingerprint string, assets fs.FS) error {
	return restartStaleRuntimeOwner(ctx, prepared, expectedFingerprint, assets, defaultFirstRuntimeOptions(), func(prepared FirstRuntime, config firstRuntimeConfig, _ string) error {
		return startFirstRuntimeDetachedLocked(ctx, prepared, config)
	})
}

func restartStaleRuntimeOwner(ctx context.Context, prepared FirstRuntime, fingerprint string, assets fs.FS, options firstRuntimeOptions, start func(FirstRuntime, firstRuntimeConfig, string) error) error {
	if strings.TrimSpace(fingerprint) == "" {
		return errors.New("restart requires an owner fingerprint")
	}
	if _, err := validateFirstRuntimeLaunch(prepared); err != nil {
		return err
	}
	if prepared.ActivationFile != "" {
		return errors.New("runtime restart cannot perform activation")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	canonicalStore, unlock, err := lockFirstRuntimeStore(prepared.StoreRoot)
	if err != nil {
		return err
	}
	defer unlock()

	installationRoot := filepath.Dir(filepath.Clean(prepared.Resources))
	if err := validateManagedResourcePath(installationRoot); err != nil {
		return err
	}
	bundledHash, managed := RuntimeHashFromDir(prepared.Resources)
	var bundle runtimeAssets
	if assets != nil {
		bundle, err = readRuntimeAssets(ctx, assets)
		if err != nil {
			return err
		}
		bundledHash = bundle.id[:16]
	} else if !managed {
		return errors.New("restart requires a prepared managed runtime generation")
	}
	target := filepath.Join(installationRoot, "runtime-"+bundledHash)
	if err := validateManagedResourcePath(target); err != nil {
		return err
	}
	status, err := inspectOwnerRuntimeStatus(ctx, prepared.ConfigPath, installationRoot, bundledHash)
	if err != nil {
		return err
	}
	switch {
	case status.OwnerFingerprint != fingerprint:
		return supervisor.ErrOwnerFingerprintMismatch
	case !status.StaleVersionDetected || status.DeveloperCheckout || status.OwnerPhase == "starting":
		return errors.New("restart requires a stale managed runtime owner that has finished starting")
	case assets == nil:
		marker, err := os.Lstat(filepath.Join(prepared.Resources, runtimeResourceMarker))
		if err != nil || !marker.Mode().IsRegular() {
			return errors.New("prepared runtime marker is missing or invalid")
		}
	case filepath.Clean(prepared.Resources) != target || !bundle.verify(ctx, target):
		prepared.Resources, err = bundle.prepare(ctx, installationRoot, false)
		if err != nil {
			return err
		}
	default:
		prepared.Resources = target
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	h := firstRuntimeHandles.get(canonicalStore)
	opts := supervisor.StopOwnerOptions{
		StoreRoot: prepared.StoreRoot, ConfigPath: prepared.ConfigPath,
		Grace: options.stopGrace, KillWait: options.killWait, ExpectedFingerprint: fingerprint,
	}
	if err := supervisor.StopVerifiedOwnerBound(ctx, opts, status.OwnerPID, status.OwnerStarted); err != nil {
		return err
	}
	if h.Owned() {
		if err := h.Shutdown(ctx); err != nil {
			return err
		}
	} else {
		firstRuntimeHandles.unregister(h)
	}
	if _, err := RefreshManagedGraphAssets(prepared.ConfigPath, installationRoot, prepared.Resources); err != nil {
		return err
	}
	config, err := validateFirstRuntimeLaunch(prepared)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := start(prepared, config, canonicalStore); err != nil {
		return err
	}
	post, err := inspectOwnerRuntimeStatus(ctx, prepared.ConfigPath, installationRoot, bundledHash)
	if err != nil {
		return fmt.Errorf("verify restarted runtime generation: %w", err)
	}
	return verifyRestartedRuntimeGeneration(post, bundledHash)
}

func verifyRestartedRuntimeGeneration(post OwnerRuntimeStatus, bundledHash string) error {
	if !post.OwnerLocked || !post.HasReceipt || post.State != "ready" || post.StaleVersionDetected ||
		post.GraphAssetsStale || post.DeveloperCheckout || post.RunningRuntimeHash != bundledHash {
		return fmt.Errorf("restarted runtime generation mismatch: state=%s running=%q want=%q", post.State, post.RunningRuntimeHash, bundledHash)
	}
	return nil
}
