package daemon

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// RecoverOptions configures dead-owner receipt recovery.
type RecoverOptions struct {
	LockConfig   LockConfig
	StoreRoot    string
	ConfigPath   string
	CheckURLs    []string
	LockFiles    []string
	ProcessTable func(context.Context) (map[int]ProcessInfo, error)
}

// RecoverResult summarizes stale owner receipt archival.
type RecoverResult struct {
	Status  string `json:"status"`
	Archive string `json:"archive,omitempty"`
}

// RecoverStaleOwner verifies an unowned store receipt belongs only to exited
// processes whose loopback ports are free, then archives it out of the way.
func RecoverStaleOwner(ctx context.Context, opts RecoverOptions) (RecoverResult, error) {
	return recoverStaleOwner(ctx, opts, nil)
}

func recoverStaleOwner(ctx context.Context, opts RecoverOptions, checkReceipt func(OwnerRecord) error) (RecoverResult, error) {
	cfg, err := opts.LockConfig.normalized()
	if err != nil {
		return RecoverResult{}, err
	}
	lock, err := cfg.acquireStoreLock(opts.StoreRoot)
	if err != nil {
		return RecoverResult{}, err
	}
	defer func() {
		_ = lock.Release()
	}()

	if _, statErr := os.Lstat(lock.receiptPath); os.IsNotExist(statErr) {
		return RecoverResult{Status: "already_released"}, nil
	} else if statErr != nil {
		return RecoverResult{}, statErr
	}

	canonicalConfig, err := canonicalPathMaybeMissing(opts.ConfigPath)
	if err != nil {
		return RecoverResult{}, fmt.Errorf("%w: %v", ErrOwnerMismatch, err)
	}

	rec, original, err := cfg.ReadOwnerRecord(lock.StoreRoot())
	if err != nil {
		return RecoverResult{}, fmt.Errorf("%w: %v", ErrRecoveryRefused, err)
	}
	if checkReceipt != nil {
		if err := checkReceipt(rec); err != nil {
			return RecoverResult{}, err
		}
	}

	if !ownerTargets(rec, lock.StoreRoot(), canonicalConfig) {
		return RecoverResult{}, fmt.Errorf("%w: receipt targets different store or config", ErrOwnerMismatch)
	}

	expectedStarts, err := recoveryIdentities(rec)
	if err != nil {
		return RecoverResult{}, err
	}
	inspectTable := opts.ProcessTable
	if inspectTable == nil {
		inspectTable = ProcessTable
	}
	table, err := inspectTable(ctx)
	if err != nil {
		return RecoverResult{}, fmt.Errorf("%w: process inspection failed: %v", ErrRecoveryRefused, err)
	}
	isReusedPID := func(pid int, info ProcessInfo) bool {
		expected := expectedStarts[pid]
		curStarted := strings.TrimSpace(info.Started)
		if expected == "" || curStarted == "" {
			return false
		}
		if curStarted == expected {
			return false
		}
		// When inspecting the live process table (not an injected mock table),
		// double-check with ProcessStartMatches to tolerate LC_ALL/locale formatting differences.
		if opts.ProcessTable == nil {
			pCtx, cancel := context.WithTimeout(ctx, time.Second)
			matched, mErr := ProcessStartMatches(pCtx, pid, expected)
			cancel()
			if mErr != nil || matched {
				return false
			}
		}
		return true
	}
	for pid := range expectedStarts {
		if info, exists := table[pid]; exists {
			if isReusedPID(pid, info) {
				// POSIX/macOS kernels never recycle pid while any process still has
				// PID/PGID/SID == pid, so a proven lstart mismatch means the original
				// process and its process group have already exited.
				continue
			}
			return RecoverResult{}, fmt.Errorf("%w: recorded process %d remains", ErrRecoveryRefused, pid)
		}
		if tableHasGroup(table, pid) {
			return RecoverResult{}, fmt.Errorf("%w: recorded process group %d remains", ErrRecoveryRefused, pid)
		}
	}

	urlSet := make(map[string]struct{})
	for _, raw := range slices.Concat(rec.Endpoints, opts.CheckURLs) {
		trimmed := strings.TrimSpace(raw)
		if trimmed != "" {
			urlSet[trimmed] = struct{}{}
		}
	}
	for raw := range urlSet {
		if err := CheckPortFree(raw); err != nil {
			return RecoverResult{}, fmt.Errorf("%w: endpoint %s unavailable: %v", ErrRecoveryRefused, raw, err)
		}
	}

	var extraLocks []*os.File
	defer func() {
		for _, lf := range extraLocks {
			_ = unlockFile(lf)
		}
	}()
	for _, rawLock := range opts.LockFiles {
		lockFile := strings.TrimSpace(rawLock)
		if lockFile == "" {
			continue
		}
		if !filepath.IsAbs(lockFile) {
			return RecoverResult{}, fmt.Errorf("%w: lock file must be absolute: %s", ErrRecoveryRefused, lockFile)
		}
		f, _, err := openRegularFile(lockFile, os.O_CREATE|os.O_RDWR, true, "lock file must be private regular file")
		if err != nil {
			return RecoverResult{}, fmt.Errorf("%w: %s: %v", ErrRecoveryRefused, lockFile, err)
		}
		if err := f.Chmod(0o600); err != nil {
			_ = f.Close()
			return RecoverResult{}, fmt.Errorf("%w: %v", ErrRecoveryRefused, err)
		}
		if err := acquireFileLock(f, ErrOwnerLocked); err != nil {
			return RecoverResult{}, fmt.Errorf("%w: lock file %s check failed: %v", ErrRecoveryRefused, lockFile, err)
		}
		extraLocks = append(extraLocks, f)
	}

	_, current, err := cfg.ReadOwnerRecord(lock.StoreRoot())
	if err != nil {
		return RecoverResult{}, fmt.Errorf("%w: %v", ErrRecoveryRefused, err)
	}
	if !bytes.Equal(current, original) {
		return RecoverResult{}, fmt.Errorf("%w: owner receipt changed during recovery", ErrRecoveryRefused)
	}

	archiveName := fmt.Sprintf("%s%d.json", cfg.RecoveredReceiptPrefix, time.Now().UnixNano())
	archivePath := filepath.Join(lock.StoreRoot(), archiveName)
	if err := os.Rename(lock.receiptPath, archivePath); err != nil {
		return RecoverResult{}, err
	}
	return RecoverResult{Status: "released", Archive: archivePath}, nil
}

func ownerChildPIDs(rec OwnerRecord) map[int]struct{} {
	pids := make(map[int]struct{}, len(rec.Children)+len(rec.ServiceChildren))
	for _, pid := range rec.Children {
		pids[pid] = struct{}{}
	}
	for _, pid := range rec.ServiceChildren {
		pids[pid] = struct{}{}
	}
	return pids
}

func recoveryIdentities(rec OwnerRecord) (map[int]string, error) {
	starts := make(map[int]string)
	for pid := range ownerChildPIDs(rec) {
		starts[pid] = ""
	}
	starts[rec.PID] = strings.TrimSpace(rec.Started)
	add := func(entries map[string]string, source string, overwrite bool) error {
		for rawPID, rawStart := range entries {
			pid, err := strconv.Atoi(rawPID)
			if err != nil {
				return fmt.Errorf("%w: invalid %s pid %q", ErrRecoveryRefused, source, rawPID)
			}
			if _, exists := starts[pid]; !exists {
				starts[pid] = ""
			}
			if started := strings.TrimSpace(rawStart); started != "" && (overwrite || starts[pid] == "") {
				starts[pid] = started
			}
		}
		return nil
	}
	if err := add(rec.ChildStartTimes, "child start", true); err != nil {
		return nil, err
	}
	if err := add(rec.ObservedDescendants, "descendant", false); err != nil {
		return nil, err
	}
	for pid := range starts {
		if pid <= 1 {
			return nil, fmt.Errorf("%w: owner process identity unavailable (%d)", ErrRecoveryRefused, pid)
		}
	}
	return starts, nil
}

func matchStartForStop(ctx context.Context, pid int, expected string) bool {
	if ctx == nil || ctx.Err() != nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	matched, err := ProcessStartMatches(ctx, pid, expected)
	return err == nil && matched
}

// collectVerifiedOwnerChildren builds the killable descendant set strictly from
// kernel-start-verified identities (ObservedDescendants and ChildStartTimes) plus
// live direct children whose current PPID equals the verified live ownerPID.
// Bare PIDs from legacy receipts without a verified lstart or live parent link are
// never trusted, preventing PID-reuse kills of unrelated processes.
func collectVerifiedOwnerChildren(
	ctx context.Context,
	rec OwnerRecord,
	ownerAlive bool,
	table map[int]ProcessInfo,
) map[int]string {
	tracked := make(map[int]string)
	if len(table) == 0 {
		return tracked
	}
	selfPID := os.Getpid()
	matchesRecordedStart := func(pid int, expected string) (string, bool) {
		expected = strings.TrimSpace(expected)
		if pid <= 1 || pid == selfPID || expected == "" {
			return "", false
		}
		info, ok := table[pid]
		if !ok || info.Started == "" {
			return "", false
		}
		if info.Started == expected {
			return info.Started, true
		}
		if matchStartForStop(ctx, pid, expected) {
			return info.Started, true
		}
		return "", false
	}

	// 1. Seed strictly from persisted ObservedDescendants (preserving their recorded identity).
	for rawPID, started := range rec.ObservedDescendants {
		pid, convErr := strconv.Atoi(rawPID)
		if convErr != nil {
			continue
		}
		if canonicalStarted, ok := matchesRecordedStart(pid, started); ok {
			tracked[pid] = canonicalStarted
		}
	}

	// 2. Verify direct children via persisted ChildStartTimes or (only while ownerAlive)
	// strict kernel PPID == rec.PID parentage. Never overwrite an existing tracked entry.
	var verifiedRoots []int
	if ownerAlive && rec.PID > 1 && rec.PID != selfPID {
		verifiedRoots = append(verifiedRoots, rec.PID)
	}
	for pid := range ownerChildPIDs(rec) {
		if pid <= 1 || pid == selfPID {
			continue
		}
		var started string
		if recorded := strings.TrimSpace(rec.ChildStartTimes[strconv.Itoa(pid)]); recorded != "" {
			started, _ = matchesRecordedStart(pid, recorded)
		} else if info := table[pid]; ownerAlive && info.PPID == rec.PID {
			// Legacy receipt: require live kernel parentage.
			started = info.Started
		}
		if started != "" {
			verifiedRoots = append(verifiedRoots, pid)
			if _, exists := tracked[pid]; !exists {
				tracked[pid] = started
			}
		}
	}
	if len(verifiedRoots) > 0 {
		TrackDescendantsFromTable(verifiedRoots, tracked, table)
	}
	delete(tracked, selfPID)
	delete(tracked, rec.PID)
	return tracked
}

// StopVerifiedOwner stops a live external owner after verifying its store,
// configuration path, and kernel start identity.
// When the owner exits or had already died leaving a dirty receipt, verified children are
// stopped and the receipt is reconciled under the exclusive .service-owner flock before returning nil.
func (cfg LockConfig) StopVerifiedOwner(ctx context.Context, storeRoot, configPath string, grace, killWait time.Duration) error {
	if ctx == nil {
		ctx = context.Background()
	}
	insp, err := cfg.InspectOwner(storeRoot)
	if err != nil {
		return err
	}
	// If another launcher just acquired the owner lock and hasn't
	// written the owner receipt yet, wait briefly for the receipt to appear.
	if insp.Locked && !insp.HasReceipt {
		waitDeadline := time.Now().Add(time.Second)
		if d, ok := ctx.Deadline(); ok && d.Before(waitDeadline) {
			waitDeadline = d
		}
		for time.Now().Before(waitDeadline) {
			if ctx.Err() != nil {
				break
			}
			time.Sleep(40 * time.Millisecond)
			if nextInsp, nextErr := cfg.InspectOwner(storeRoot); nextErr == nil {
				insp = nextInsp
				if !insp.Locked || insp.HasReceipt {
					break
				}
			}
		}
	}
	if !insp.Locked && !insp.HasReceipt {
		return nil
	}

	reconcileReceipt := func() error {
		return cfg.reconcileOwnerReceipt(ctx, storeRoot, configPath, nil)
	}

	rec, err := cfg.VerifyOwnerRecord(ctx, storeRoot, configPath)
	if err != nil {
		missing := errors.Is(err, os.ErrNotExist)
		if missing || errors.Is(err, ErrOwnerProcessChanged) {
			next, inspectErr := cfg.InspectOwner(storeRoot)
			if !missing && inspectErr != nil {
				return inspectErr
			}
			if inspectErr == nil && !next.Locked {
				if missing {
					return nil
				}
				// Owner already died and released flock, but receipt remained (dirty/unconfirmed stop).
				// Stop any kernel-start-verified children/descendants and reconcile the receipt under lock.
				var stopErr error
				if table, err := probeProcessTable(ctx, ProcessTable); err == nil {
					grace, kill := partitionStopBudget(ctx, grace, killWait)
					stopErr = StopTrackedDescendants(ctx, collectVerifiedOwnerChildren(ctx, rec, false, table), grace, kill)
				}
				return errors.Join(stopErr, reconcileReceipt())
			}
		}
		return err
	}
	if rec.PID <= 1 || rec.PID == os.Getpid() {
		return nil
	}

	// If the external owner directly supervises this process,
	// send SIGTERM and return immediately so this process can exit without deadlocking
	// the launcher's reverse-order teardown.
	if slices.Contains(rec.Children, os.Getpid()) && os.Getppid() == rec.PID {
		if err := syscall.Kill(rec.PID, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
			return err
		}
		return nil
	}

	return stopLiveOwner(ctx, rec, rec.Started, storeRoot, grace, killWait, cfg.InspectOwner, nil, reconcileReceipt)
}

// StopOwnerOptions configures shutdown of a specific verified owner.
type StopOwnerOptions struct {
	LockConfig          LockConfig
	StoreRoot           string
	ConfigPath          string
	Grace               time.Duration
	KillWait            time.Duration
	ExpectedFingerprint string
	AllowStarting       bool
	ActivationLockPath  string
}

// StopVerifiedOwnerBound stops the owner selected by PID, start time and optional fingerprint.
func StopVerifiedOwnerBound(ctx context.Context, opts StopOwnerOptions, expectedPID int, expectedStarted string) error {
	expectedStarted = strings.TrimSpace(expectedStarted)
	if expectedPID <= 1 || expectedPID == os.Getpid() || expectedStarted == "" {
		return ErrOwnerFingerprintMismatch
	}
	if ctx == nil {
		ctx = context.Background()
	}
	cfg, err := opts.LockConfig.normalized()
	if err != nil {
		return err
	}
	insp, err := cfg.InspectOwnerReadOnly(opts.StoreRoot)
	if err != nil {
		return err
	}
	if !insp.HasReceipt {
		if insp.Locked {
			return ErrOwnerBusy
		}
		return ErrOwnerProcessChanged
	}
	rec, err := cfg.VerifyOwnerRecord(ctx, insp.StoreRoot, opts.ConfigPath)
	if rec.PID != 0 && rec.PID != expectedPID {
		return ErrOwnerFingerprintMismatch
	}
	if rec.PID == expectedPID && strings.TrimSpace(rec.Started) != expectedStarted {
		matched, matchErr := ProcessStartMatches(ctx, expectedPID, expectedStarted)
		if matchErr != nil || !matched {
			return ErrOwnerFingerprintMismatch
		}
	}
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ErrOwnerProcessChanged
		}
		return err
	}
	checkReceipt := func(current OwnerRecord) error {
		if current.PID != expectedPID || strings.TrimSpace(current.Started) != strings.TrimSpace(rec.Started) ||
			(opts.ExpectedFingerprint != "" && OwnerFingerprint(current) != opts.ExpectedFingerprint) {
			return ErrOwnerFingerprintMismatch
		}
		return nil
	}
	if err := checkReceipt(rec); err != nil {
		return err
	}
	if !opts.AllowStarting && rec.Phase == "starting" {
		return ErrOwnerBusy
	}
	actLock := opts.ActivationLockPath
	if actLock == "" && cfg.ActivationLockFilename != "" {
		actLock = filepath.Join(insp.StoreRoot, cfg.ActivationLockFilename)
	}
	if actLock != "" {
		locked, _, err := ProbeFileLockedReadOnly(actLock)
		if err != nil {
			return err
		}
		if locked {
			return ErrOwnerBusy
		}
	}
	if slices.Contains(rec.Children, os.Getpid()) && os.Getppid() == rec.PID {
		return fmt.Errorf("%w: cannot bound-stop supervising parent", ErrOwnerBusy)
	}

	checkCurrentReceipt := func() error {
		current, _, err := cfg.ReadOwnerRecord(insp.StoreRoot)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		return checkReceipt(current)
	}
	inspectBoundOwner := func(storeRoot string) (OwnerInspection, error) {
		current, err := cfg.InspectOwnerReadOnly(storeRoot)
		if err == nil && current.HasReceipt && current.ReceiptErr == nil {
			err = checkReceipt(current.Record)
		}
		return current, err
	}
	reconcileReceipt := func() error {
		return cfg.reconcileOwnerReceipt(ctx, insp.StoreRoot, opts.ConfigPath, checkReceipt)
	}
	return stopLiveOwner(ctx, rec, expectedStarted, insp.StoreRoot, opts.Grace, opts.KillWait,
		inspectBoundOwner, checkCurrentReceipt, reconcileReceipt)
}

func (cfg LockConfig) reconcileOwnerReceipt(ctx context.Context, storeRoot, configPath string, checkReceipt func(OwnerRecord) error) error {
	if ctx.Err() != nil {
		ctx = context.WithoutCancel(ctx)
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	_, err := recoverStaleOwner(ctx, RecoverOptions{LockConfig: cfg, StoreRoot: storeRoot, ConfigPath: configPath}, checkReceipt)
	return err
}

func stopLiveOwner(ctx context.Context, rec OwnerRecord, expectedStarted, storeRoot string, grace, killWait time.Duration,
	inspect func(string) (OwnerInspection, error), checkReceipt, reconcileReceipt func() error,
) error {
	// Snapshot strictly verified child/descendant kernel identities before signaling the owner.
	var tracked map[int]string
	table, tableErr := probeProcessTable(ctx, ProcessTable)
	if tableErr == nil {
		// Trust live parentage only if the bound owner's identity also appears
		// in this snapshot. Persisted descendant identities can stand alone.
		owner := table[rec.PID]
		ownerVerified := owner.Started != "" && (owner.Started == strings.TrimSpace(rec.Started) || owner.Started == expectedStarted)
		tracked = collectVerifiedOwnerChildren(ctx, rec, ownerVerified, table)
	}

	effGrace, effKill := partitionStopBudget(ctx, grace, killWait)

	ownerStillMatches := func() bool { return matchStartForStop(ctx, rec.PID, expectedStarted) }

	// Phase 1: send SIGTERM directly to the verified owner PID so it runs
	// its own reverse-order shutdown and removes the owner receipt cleanly.
	if effGrace > 0 && ctx.Err() == nil {
		alive := ownerStillMatches()
		if checkReceipt != nil {
			if err := checkReceipt(); err != nil {
				return err
			}
		}
		if !alive {
			goto escalate
		}
		if err := syscall.Kill(rec.PID, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
			if !errors.Is(err, syscall.EPERM) || ownerStillMatches() {
				return err
			}
		}
		graceDeadline := time.Now().Add(effGrace)
		for time.Now().Before(graceDeadline) {
			inspNow, inspErr := inspect(storeRoot)
			if errors.Is(inspErr, ErrOwnerFingerprintMismatch) {
				return inspErr
			}
			alive := ownerStillMatches()
			if checkReceipt == nil && !alive && inspErr == nil && !inspNow.Locked && !inspNow.HasReceipt {
				return nil
			}
			if !alive && inspErr == nil && !inspNow.Locked {
				break
			}
			select {
			case <-ctx.Done():
				goto escalate
			case <-time.After(50 * time.Millisecond):
			}
		}
	}

escalate:
	// Phase 2: if the verified owner or any verified children remain alive, escalate to SIGKILL.
	var errs []error
	alive := ownerStillMatches()
	if checkReceipt != nil {
		if err := checkReceipt(); err != nil {
			return err
		}
	}
	if alive {
		if err := syscall.Kill(rec.PID, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			errs = append(errs, err)
		}
	}
	killWindow := effKill
	if killWindow <= 0 || ctx.Err() != nil {
		killWindow = 500 * time.Millisecond
	}
	if len(tracked) > 0 {
		descCtx, descCancel := context.WithTimeout(context.Background(), killWindow)
		if err := StopTrackedDescendants(descCtx, tracked, killWindow/3, killWindow*2/3); err != nil {
			errs = append(errs, err)
		}
		descCancel()
	}
	killDeadline := time.Now().Add(killWindow)
	for time.Now().Before(killDeadline) {
		inspNow, inspErr := inspect(storeRoot)
		if errors.Is(inspErr, ErrOwnerFingerprintMismatch) {
			return errors.Join(append(errs, inspErr)...)
		}
		if !ownerStillMatches() && inspErr == nil && !inspNow.Locked {
			if inspNow.HasReceipt {
				errs = append(errs, reconcileReceipt())
			}
			return errors.Join(errs...)
		}
		time.Sleep(30 * time.Millisecond)
	}
	if ownerStillMatches() {
		errs = append(errs, fmt.Errorf("external owner process exit unconfirmed: %d", rec.PID))
	} else if inspNow, inspErr := inspect(storeRoot); inspErr == nil {
		if inspNow.Locked {
			errs = append(errs, ErrOwnerLocked)
		} else if inspNow.HasReceipt {
			errs = append(errs, reconcileReceipt())
		}
	} else if checkReceipt != nil {
		errs = append(errs, inspErr)
	}
	return errors.Join(errs...)
}
