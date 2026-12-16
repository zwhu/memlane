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
	StoreRoot, ConfigPath string
	CheckURLs, LockFiles  []string
	processRemains        func(context.Context, int, string) (bool, error)
}

type RecoverResult struct {
	Status  string `json:"status"`
	Archive string `json:"archive,omitempty"`
}

func RecoverStaleOwner(ctx context.Context, opts RecoverOptions) (RecoverResult, error) {
	return recoverOwner(ctx, opts, nil)
}

func recoverOwner(ctx context.Context, opts RecoverOptions, verify func(OwnerRecord) error) (RecoverResult, error) {
	lock, err := lockOwner(opts.StoreRoot)
	if err != nil {
		return RecoverResult{}, err
	}
	defer lock.Release()
	path, err := receiptPath(lock.store)
	if errors.Is(err, os.ErrNotExist) {
		return RecoverResult{Status: "already_released"}, nil
	}
	if err != nil {
		return RecoverResult{}, err
	}
	rec, raw, err := readRecordAt(path)
	if err != nil {
		return RecoverResult{}, errors.Join(ErrRecoveryRefused, err)
	}
	if !ownerTargets(rec, lock.store, opts.ConfigPath) {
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
	latest, pathErr := receiptPath(lock.store)
	_, current, err := readRecordAt(path)
	if pathErr != nil || latest != path || err != nil || !bytes.Equal(current, raw) {
		return RecoverResult{}, errors.Join(ErrRecoveryRefused, errors.New("owner receipt changed during recovery"), err)
	}
	archive := fmt.Sprintf("%s-recovered-%d.json", strings.TrimSuffix(path, ".json"), time.Now().UnixNano())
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
	if err := json.Unmarshal(raw, &legacy); err != nil {
		return err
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
	check := opts.processRemains
	if check == nil {
		check = recordedProcessRemains
	}
	for pid, start := range starts {
		if pid <= 1 {
			return ErrOwnerProcessChanged
		}
		remains, err := check(ctx, pid, start)
		if err != nil {
			return err
		}
		if remains {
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

// A matching PID or a surviving group can still own resources after a crash.
func recordedProcessRemains(ctx context.Context, pid int, start string) (bool, error) {
	err := syscall.Kill(pid, 0)
	switch {
	case errors.Is(err, syscall.ESRCH):
		return ProcessGroupExists(pid), nil
	case err != nil:
		return false, err
	}
	if start == "" {
		return true, nil
	}
	return boundedStartMatch(ctx, pid, start)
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
	PID                   int
	Started               string
	StoreRoot, ConfigPath string
	Grace, KillWait       time.Duration
	ExpectedFingerprint   string
	ActivationLockPath    string
}

func Stop(ctx context.Context, opts StopOwnerOptions) error {
	ctx = backgroundIfNil(ctx)
	pid, started := opts.PID, strings.TrimSpace(opts.Started)
	bound := pid != 0 || started != "" || opts.ExpectedFingerprint != ""
	if bound && (pid <= 1 || pid == os.Getpid() || started == "") {
		return ErrOwnerFingerprintMismatch
	}
	inspect := func() (OwnerInspection, error) { return InspectOwnerReadOnly(opts.StoreRoot) }
	var in OwnerInspection
	if err := pollUntil(ctx, time.Second, 40*time.Millisecond, func() (bool, error) {
		var err error
		in, err = inspect()
		return bound || !in.Locked || in.HasReceipt, err
	}); err != nil {
		return err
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
	if !ownerTargets(rec, opts.StoreRoot, opts.ConfigPath) {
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
	verify := func(current OwnerRecord) error {
		if OwnerFingerprint(current) != fingerprint {
			return ErrOwnerFingerprintMismatch
		}
		if bound && (parent || current.Phase == "starting") {
			return ErrOwnerBusy
		}
		if bound && opts.ActivationLockPath != "" {
			locked, _, err := ProbeFileLockedReadOnly(opts.ActivationLockPath)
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
	pgid, pgidErr := syscall.Getpgid(pid)
	isGroupLeader := pgidErr == nil && pgid == pid
	match := func() (bool, error) {
		alive, err := boundedStartMatch(context.WithoutCancel(ctx), pid, started)
		if err != nil && !processGone(pid) {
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
		if err != nil {
			return err
		}
		if !alive {
			if isGroupLeader && ProcessGroupExists(pid) {
				return signal(-pid, sig)
			}
			return nil
		}
		if sig == syscall.SIGKILL && isGroupLeader {
			return signal(-pid, sig)
		}
		return signal(pid, sig)
	}
	if alive, err := match(); err != nil || !alive && bound {
		return cmp.Or(err, ErrOwnerProcessChanged)
	}
	if parent {
		return send(syscall.SIGTERM)
	}
	if err := terminate(ctx, opts.Grace, opts.KillWait, send, released); err != nil {
		return err
	}
	if isGroupLeader && ProcessGroupExists(pid) {
		if err := cleanupProcessGroup(context.WithoutCancel(ctx), pid, opts.Grace, opts.KillWait); err != nil {
			return err
		}
	}
	if !dirty {
		return nil
	}
	reconcile, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	_, err := recoverOwner(reconcile, RecoverOptions{StoreRoot: opts.StoreRoot, ConfigPath: opts.ConfigPath}, verify)
	return err
}

func cleanupProcessGroup(ctx context.Context, pid int, grace, killWait time.Duration) error {
	if !ProcessGroupExists(pid) {
		return nil
	}
	groupGrace := min(positiveOr(grace, DefaultShutdownTimeout), 500*time.Millisecond)
	send := func(sig syscall.Signal) error {
		if !ProcessGroupExists(pid) {
			return nil
		}
		return signal(-pid, sig)
	}
	done := func() (bool, error) {
		return !ProcessGroupExists(pid), nil
	}
	return terminate(ctx, groupGrace, killWait, send, done)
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

// StopDetached stops the session started by SpawnDetached while its leader is
// still owned by the caller. done must be closed immediately after Cmd.Wait.
func StopDetached(ctx context.Context, process *os.Process, done <-chan struct{}, grace, killWait time.Duration) error {
	ctx = backgroundIfNil(ctx)
	probeCtx := context.WithoutCancel(ctx)
	exited := func() bool {
		select {
		case <-done:
			return true
		default:
			return false
		}
	}
	if exited() {
		return nil
	}
	probe, cancel := context.WithTimeout(probeCtx, time.Second)
	start, err := ProcessStartTime(probe, process.Pid)
	cancel()
	if err != nil {
		if exited() || processGone(process.Pid) {
			return nil
		}
		return err
	}
	send := func(sig syscall.Signal) error {
		if exited() {
			return nil
		}
		match, err := boundedStartMatch(probeCtx, process.Pid, start)
		if !match {
			if exited() || processGone(process.Pid) {
				return nil
			}
			return cmp.Or(err, ErrOwnerProcessChanged)
		}
		return signal(-process.Pid, sig)
	}
	return terminate(ctx, grace, killWait, send, func() (bool, error) { return exited(), nil })
}

func processGone(pid int) bool { return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) }

func signal(pid int, sig syscall.Signal) error {
	if err := syscall.Kill(pid, sig); !errors.Is(err, syscall.ESRCH) {
		return err
	}
	return nil
}
