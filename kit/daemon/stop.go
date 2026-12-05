package daemon

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type RecoverOptions struct {
	LockConfig            LockConfig
	StoreRoot, ConfigPath string
	CheckURLs, LockFiles  []string
	ProcessTable          func(context.Context) (map[int]ProcessInfo, error)
}

type RecoverResult struct {
	Status  string `json:"status"`
	Archive string `json:"archive,omitempty"`
}

func RecoverStaleOwner(ctx context.Context, opts RecoverOptions) (RecoverResult, error) {
	return recoverOwner(ctx, opts, nil)
}

func recoverOwner(ctx context.Context, opts RecoverOptions, verify func(OwnerRecord) error) (RecoverResult, error) {
	cfg, store, err := opts.LockConfig.resolveStore(opts.StoreRoot)
	if err != nil {
		return RecoverResult{}, err
	}
	path := filepath.Join(store, cfg.OwnerReceiptFilename)
	lock, err := lockFile(filepath.Join(store, cfg.OwnerLockFilename), false, ErrOwnerLocked)
	if err != nil {
		return RecoverResult{}, err
	}
	defer lock.Release()
	rec, raw, err := cfg.readRecord(store)
	if errors.Is(err, os.ErrNotExist) {
		return RecoverResult{Status: "already_released"}, nil
	}
	if err != nil {
		return RecoverResult{}, errors.Join(ErrRecoveryRefused, err)
	}
	if !ownerTargets(rec, store, opts.ConfigPath) {
		return RecoverResult{}, ErrOwnerMismatch
	}
	if verify != nil {
		if err := verify(rec); err != nil {
			return RecoverResult{}, err
		}
	}
	if err := checkRecovery(backgroundIfNil(ctx), opts, rec, raw); err != nil {
		return RecoverResult{}, errors.Join(ErrRecoveryRefused, err)
	}
	for _, path := range opts.LockFiles {
		path = strings.TrimSpace(path)
		if path == "" {
			continue
		}
		if !filepath.IsAbs(path) {
			return RecoverResult{}, fmt.Errorf("%w: lock path must be absolute: %s", ErrRecoveryRefused, path)
		}
		lock, err := lockFile(path, true, ErrOwnerLocked)
		if err != nil {
			return RecoverResult{}, errors.Join(ErrRecoveryRefused, err)
		}
		defer lock.Release()
	}
	_, current, err := cfg.readRecord(store)
	if err != nil || !bytes.Equal(current, raw) {
		return RecoverResult{}, errors.Join(ErrRecoveryRefused, errors.New("owner receipt changed during recovery"), err)
	}
	archive := filepath.Join(store, fmt.Sprintf("%s%d.json", cfg.RecoveredReceiptPrefix, time.Now().UnixNano()))
	if err := os.Rename(path, archive); err != nil {
		return RecoverResult{}, err
	}
	return RecoverResult{Status: "released", Archive: archive}, nil
}

func checkRecovery(ctx context.Context, opts RecoverOptions, rec OwnerRecord, raw []byte) error {
	// Retired JSON fields can still identify live processes in existing receipts.
	var legacy struct {
		Services    map[string]int    `json:"service_children"`
		Children    map[string]string `json:"child_start_times"`
		Descendants map[string]string `json:"observed_descendants"`
	}
	if json.Valid(raw) {
		if err := json.Unmarshal(raw, &legacy); err != nil {
			return err
		}
	}
	starts := make(map[int]string)
	for _, pid := range rec.Children {
		starts[pid] = ""
	}
	for _, pid := range legacy.Services {
		starts[pid] = ""
	}
	for _, group := range []map[string]string{legacy.Descendants, legacy.Children} {
		for key, start := range group {
			pid, err := strconv.Atoi(key)
			if err != nil {
				return err
			}
			starts[pid] = cmp.Or(strings.TrimSpace(start), starts[pid])
		}
	}
	starts[rec.PID] = strings.TrimSpace(rec.Started)
	tableFn := opts.ProcessTable
	if tableFn == nil {
		tableFn = ProcessTable
	}
	table, err := tableFn(ctx)
	if err != nil {
		return err
	}
	for pid, start := range starts {
		if pid <= 1 {
			return ErrOwnerProcessChanged
		}
		if p, ok := table[pid]; ok && start != "" && p.Started != "" && start != p.Started {
			if opts.ProcessTable != nil {
				continue
			}
			if match, err := boundedStartMatch(ctx, pid, start); err == nil && !match {
				continue // The original PID and its session have been recycled.
			}
		}
		if _, exists := table[pid]; exists || tableHasGroup(table, pid) {
			return fmt.Errorf("recorded process or group %d remains", pid)
		}
	}
	for _, endpoint := range slices.Concat(rec.Endpoints, opts.CheckURLs) {
		if strings.TrimSpace(endpoint) != "" {
			if err := checkPortFree(endpoint); err != nil {
				return err
			}
		}
	}
	return nil
}

func tableHasGroup(table map[int]ProcessInfo, pid int) bool {
	for _, process := range table {
		if process.PGID == pid {
			return true
		}
	}
	return false
}

func checkPortFree(endpoint string) error {
	origin, err := ValidateLoopbackURL(endpoint)
	if err != nil {
		return err
	}
	listener, err := net.Listen("tcp4", strings.TrimPrefix(origin, "http://"))
	if err != nil {
		return err
	}
	return listener.Close()
}

type StopOwnerOptions struct {
	LockConfig            LockConfig
	StoreRoot, ConfigPath string
	Grace, KillWait       time.Duration
	ExpectedFingerprint   string
	AllowStarting         bool
	ActivationLockPath    string
}

func (cfg LockConfig) StopVerifiedOwner(ctx context.Context, root, path string, grace, killWait time.Duration) error {
	return stopOwner(ctx, StopOwnerOptions{LockConfig: cfg, StoreRoot: root, ConfigPath: path, Grace: grace, KillWait: killWait, AllowStarting: true}, 0, "")
}

func StopVerifiedOwnerBound(ctx context.Context, opts StopOwnerOptions, pid int, started string) error {
	if pid <= 1 || pid == os.Getpid() || strings.TrimSpace(started) == "" {
		return ErrOwnerFingerprintMismatch
	}
	return stopOwner(ctx, opts, pid, strings.TrimSpace(started))
}

func stopOwner(ctx context.Context, opts StopOwnerOptions, pid int, started string) error {
	ctx = backgroundIfNil(ctx)
	cfg, root, path := opts.LockConfig, opts.StoreRoot, opts.ConfigPath
	inspect := func() (OwnerInspection, error) { return cfg.InspectOwnerReadOnly(root) }
	bound := pid != 0
	in, err := inspect()
	if err != nil {
		return err
	}
	if !bound && in.Locked && !in.HasReceipt {
		err = pollUntil(ctx, time.Second, 40*time.Millisecond, func() (bool, error) {
			in, err = inspect()
			return !in.Locked || in.HasReceipt, err
		})
		if err != nil {
			return err
		}
	}
	if !in.HasReceipt {
		switch {
		case in.Locked:
			return ErrOwnerBusy
		case bound:
			return ErrOwnerProcessChanged
		default:
			return nil
		}
	}
	if in.ReceiptErr != nil {
		return in.ReceiptErr
	}
	rec := in.Record
	if !ownerTargets(rec, root, path) {
		return ErrOwnerMismatch
	}
	fingerprint := OwnerFingerprint(rec)
	if bound {
		if pid != rec.PID || (opts.ExpectedFingerprint != "" && opts.ExpectedFingerprint != fingerprint) {
			return ErrOwnerFingerprintMismatch
		}
		if started != strings.TrimSpace(rec.Started) {
			if match, err := boundedStartMatch(ctx, pid, started); err != nil || !match {
				return ErrOwnerFingerprintMismatch
			}
		}
	}
	pid, started = rec.PID, rec.Started
	parent := os.Getppid() == pid && slices.Contains(rec.Children, os.Getpid())
	activation := opts.ActivationLockPath
	if bound && activation == "" && cfg.ActivationLockFilename != "" {
		activation = filepath.Join(in.StoreRoot, cfg.ActivationLockFilename)
	}
	verify := func(current OwnerRecord) error {
		if OwnerFingerprint(current) != fingerprint {
			return ErrOwnerFingerprintMismatch
		}
		if bound && (parent || !opts.AllowStarting && current.Phase == "starting") {
			return ErrOwnerBusy
		}
		if bound && activation != "" {
			locked, _, err := ProbeFileLockedReadOnly(activation)
			if locked {
				return ErrOwnerBusy
			}
			return err
		}
		return nil
	}
	if err := verify(rec); err != nil {
		return err
	}
	if pid <= 1 || pid == os.Getpid() {
		return ErrOwnerProcessChanged
	}
	match := func() (bool, error) {
		alive, err := boundedStartMatch(context.WithoutCancel(ctx), pid, started)
		if err != nil && !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			return false, errors.Join(ErrOwnerProcessChanged, err)
		}
		return alive, nil
	}
	dirty := in.HasReceipt
	released := func() (bool, error) {
		in, err := inspect()
		dirty = in.HasReceipt
		if err == nil && dirty {
			err = cmp.Or(in.ReceiptErr, verify(in.Record))
		}
		if err != nil || in.Locked {
			return false, err
		}
		alive, err := match()
		return !alive, err
	}
	send := func(sig syscall.Signal) error {
		done, err := released()
		if done || err != nil {
			return err
		}
		alive, err := match()
		if err != nil || !alive {
			return err
		}
		if err := syscall.Kill(pid, sig); !errors.Is(err, syscall.ESRCH) {
			return err
		}
		return nil
	}
	if alive, err := match(); err != nil || !alive && bound {
		return cmp.Or(err, ErrOwnerProcessChanged)
	}
	if parent {
		return send(syscall.SIGTERM)
	}
	err = terminate(ctx, opts.Grace, opts.KillWait, send, released)
	if err == nil && dirty {
		reconcile, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		_, err = recoverOwner(reconcile, RecoverOptions{LockConfig: cfg, StoreRoot: root, ConfigPath: path}, verify)
	}
	return err
}

func boundedStartMatch(ctx context.Context, pid int, start string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	return ProcessStartMatches(ctx, pid, start)
}

// Always attempt escalation even when the caller has exhausted its deadline.
func terminate(ctx context.Context, grace, kill time.Duration, send func(syscall.Signal) error, done func() (bool, error)) error {
	grace, kill = positiveOr(grace, DefaultShutdownTimeout), positiveOr(kill, 5*time.Second)
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < grace+kill {
		left := max(0, time.Until(deadline))
		kill = min(kill, left/3)
		grace = min(grace, left-kill)
	}
	if grace > 0 && ctx.Err() == nil {
		if err := send(syscall.SIGTERM); err != nil {
			return err
		}
		err := pollUntil(ctx, grace, 30*time.Millisecond, done)
		if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			return err
		}
	}
	if err := send(syscall.SIGKILL); err != nil {
		return err
	}
	return pollUntil(context.WithoutCancel(ctx), positiveOr(kill, 500*time.Millisecond), 30*time.Millisecond, done)
}

func pollUntil(ctx context.Context, duration, interval time.Duration, check func() (bool, error)) error {
	ctx, cancel := context.WithTimeout(ctx, duration)
	defer cancel()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if done, err := check(); done || err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}
