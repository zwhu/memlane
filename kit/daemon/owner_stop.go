package daemon

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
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
	store, err := canonicalDir(opts.StoreRoot)
	if err != nil {
		return RecoverResult{}, err
	}
	lock, err := cfg.lockStore(store)
	if err != nil {
		return RecoverResult{}, err
	}
	defer lock.Release()

	if _, statErr := os.Lstat(lock.receiptPath); os.IsNotExist(statErr) {
		return RecoverResult{Status: "already_released"}, nil
	} else if statErr != nil {
		return RecoverResult{}, statErr
	}

	canonicalConfig, err := canonicalPathMaybeMissing(opts.ConfigPath)
	if err != nil {
		return RecoverResult{}, fmt.Errorf("%w: %v", ErrOwnerMismatch, err)
	}

	rec, original, err := cfg.readOwnerRecord(store)
	if err != nil {
		return RecoverResult{}, fmt.Errorf("%w: %v", ErrRecoveryRefused, err)
	}
	if checkReceipt != nil {
		if err := checkReceipt(rec); err != nil {
			return RecoverResult{}, err
		}
	}

	if !ownerTargets(rec, store, canonicalConfig) {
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
		if expected == "" || curStarted == "" || curStarted == expected {
			return false
		}
		// When inspecting the live process table (not an injected mock table),
		// double-check with ProcessStartMatches to tolerate LC_ALL/locale formatting differences.
		if opts.ProcessTable != nil {
			return true
		}
		pCtx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		matched, err := ProcessStartMatches(pCtx, pid, expected)
		return err == nil && !matched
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

	checked := make(map[string]bool)
	for _, raw := range slices.Concat(rec.Endpoints, opts.CheckURLs) {
		raw = strings.TrimSpace(raw)
		if raw == "" || checked[raw] {
			continue
		}
		checked[raw] = true
		if err := CheckPortFree(raw); err != nil {
			return RecoverResult{}, fmt.Errorf("%w: endpoint %s unavailable: %v", ErrRecoveryRefused, raw, err)
		}
	}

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
		if f, err = chmodPrivate(f, nil); err != nil {
			return RecoverResult{}, fmt.Errorf("%w: %v", ErrRecoveryRefused, err)
		}
		if err := acquireFileLock(f, ErrOwnerLocked); err != nil {
			return RecoverResult{}, fmt.Errorf("%w: lock file %s check failed: %v", ErrRecoveryRefused, lockFile, err)
		}
		defer unlockFile(f)
	}

	_, current, err := cfg.readOwnerRecord(store)
	if err != nil {
		return RecoverResult{}, fmt.Errorf("%w: %v", ErrRecoveryRefused, err)
	}
	if !bytes.Equal(current, original) {
		return RecoverResult{}, fmt.Errorf("%w: owner receipt changed during recovery", ErrRecoveryRefused)
	}

	archiveName := fmt.Sprintf("%s%d.json", cfg.RecoveredReceiptPrefix, time.Now().UnixNano())
	archivePath := filepath.Join(store, archiveName)
	if err := os.Rename(lock.receiptPath, archivePath); err != nil {
		return RecoverResult{}, err
	}
	return RecoverResult{Status: "released", Archive: archivePath}, nil
}

func ownerChildPIDs(rec OwnerRecord) map[int]struct{} {
	pids := make(map[int]struct{}, len(rec.Children)+len(rec.ServiceChildren))
	for _, pid := range slices.AppendSeq(slices.Clone(rec.Children), maps.Values(rec.ServiceChildren)) {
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
	verifiedStart := func(pid int, expected string) string {
		started := table[pid].Started
		expected = strings.TrimSpace(expected)
		if pid > 1 && pid != selfPID && started != "" && expected != "" &&
			(started == expected || matchStartForStop(ctx, pid, expected)) {
			return started
		}
		return ""
	}

	for rawPID, expected := range rec.ObservedDescendants {
		if pid, err := strconv.Atoi(rawPID); err == nil {
			if started := verifiedStart(pid, expected); started != "" {
				tracked[pid] = started
			}
		}
	}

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
			started = verifiedStart(pid, recorded)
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
	TrackDescendantsFromTable(verifiedRoots, tracked, table)
	delete(tracked, selfPID)
	delete(tracked, rec.PID)
	return tracked
}

// StopVerifiedOwner stops a live external owner after verifying its store,
// configuration path, and kernel start identity.
// When the owner exits or had already died leaving a dirty receipt, verified children are
// stopped and the receipt is reconciled under the exclusive .service-owner flock before returning nil.
func (cfg LockConfig) StopVerifiedOwner(ctx context.Context, storeRoot, configPath string, grace, killWait time.Duration) error {
	ctx = backgroundIfNil(ctx)
	insp, err := cfg.InspectOwner(storeRoot)
	if err != nil {
		return err
	}
	// A launcher can hold the lock briefly before it publishes its receipt.
	if insp.Locked && !insp.HasReceipt {
		_ = pollUntil(ctx, time.Second, 40*time.Millisecond, func() (bool, error) {
			if current, err := cfg.InspectOwner(storeRoot); err == nil {
				insp = current
			}
			return !insp.Locked || insp.HasReceipt, nil
		})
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
		if !missing && !errors.Is(err, ErrOwnerProcessChanged) {
			return err
		}
		next, inspectErr := cfg.InspectOwner(storeRoot)
		if inspectErr != nil && !missing {
			return inspectErr
		}
		if inspectErr != nil || next.Locked {
			return err
		}
		if missing {
			return nil
		}
		// A dirty receipt can outlive the owner and still name live descendants.
		var stopErr error
		if table, err := probeProcessTable(ctx, ProcessTable); err == nil {
			grace, kill := partitionStopBudget(ctx, grace, killWait)
			stopErr = StopTrackedDescendants(ctx, collectVerifiedOwnerChildren(ctx, rec, false, table), grace, kill)
		}
		return errors.Join(stopErr, reconcileReceipt())
	}
	if rec.PID <= 1 || rec.PID == os.Getpid() {
		return nil
	}

	// If the external owner directly supervises this process,
	// send SIGTERM and return immediately so this process can exit without deadlocking
	// the launcher's reverse-order teardown.
	if slices.Contains(rec.Children, os.Getpid()) && os.Getppid() == rec.PID {
		return signalProcess(syscall.Kill, rec.PID, syscall.SIGTERM)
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
	ctx = backgroundIfNil(ctx)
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
	send := func(sig syscall.Signal) (bool, error) {
		alive := ownerStillMatches()
		if checkReceipt != nil {
			if err := checkReceipt(); err != nil {
				return false, err
			}
		}
		if !alive {
			return false, nil
		}
		err := signalProcess(syscall.Kill, rec.PID, sig)
		if sig == syscall.SIGTERM && errors.Is(err, syscall.EPERM) && !ownerStillMatches() {
			err = nil
		}
		return true, err
	}
	waitForRelease := func(waitCtx context.Context, duration, interval time.Duration) (OwnerInspection, error) {
		var latest OwnerInspection
		err := pollUntil(waitCtx, duration, interval, func() (bool, error) {
			current, err := inspect(storeRoot)
			latest = current
			if errors.Is(err, ErrOwnerFingerprintMismatch) {
				return false, err
			}
			return !ownerStillMatches() && err == nil && !current.Locked, nil
		})
		return latest, err
	}

	// The owner gets a chance to release its receipt during orderly teardown.
	if effGrace > 0 && ctx.Err() == nil {
		alive, err := send(syscall.SIGTERM)
		if err != nil {
			return err
		}
		if alive {
			insp, err := waitForRelease(ctx, effGrace, 50*time.Millisecond)
			if errors.Is(err, ErrOwnerFingerprintMismatch) || (err == nil && checkReceipt == nil && !insp.HasReceipt) {
				return err
			}
		}
	}

	alive, err := send(syscall.SIGKILL)
	if !alive && err != nil {
		return err // Receipt verification failed before signaling.
	}
	errs := []error{err}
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
	insp, err := waitForRelease(context.Background(), killWindow, 30*time.Millisecond)
	if err == nil {
		if insp.HasReceipt {
			errs = append(errs, reconcileReceipt())
		}
		return errors.Join(errs...)
	}
	if errors.Is(err, ErrOwnerFingerprintMismatch) {
		return errors.Join(append(errs, err)...)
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
