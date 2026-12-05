package daemon

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
)

var (
	ErrOwnerLocked              = errors.New("service owner lock is already held")
	ErrRecoveryRequired         = errors.New("previous ownership record needs confirmed recovery before start")
	ErrRecoveryRefused          = errors.New("stale owner recovery refused")
	ErrOwnerMismatch            = errors.New("owner record configuration mismatch")
	ErrOwnerProcessChanged      = errors.New("owner process identity changed or exited")
	ErrOwnerFingerprintMismatch = errors.New("owner process fingerprint mismatch")
	ErrOwnerBusy                = errors.New("owner is busy starting or activating")
	ErrUpgradeLocked            = errors.New("store upgrade lock is already held")
)

type ReceiptCodec struct {
	Marshal   func(OwnerRecord) ([]byte, error)
	Unmarshal func([]byte) (OwnerRecord, error)
}

type LockConfig struct {
	OwnerLockFilename, OwnerReceiptFilename, RecoveredReceiptPrefix string
	UpgradeLockFilename, ActivationLockFilename                     string
	Codec                                                           ReceiptCodec
}

func DefaultLockConfig() LockConfig {
	return LockConfig{OwnerLockFilename: ".service-owner", OwnerReceiptFilename: ".daemon-owner.json",
		RecoveredReceiptPrefix: ".daemon-owner-recovered-", UpgradeLockFilename: ".daemon-upgrade.lock"}
}

func AcquireOwner(root string) (*OwnerLock, error) { return DefaultLockConfig().AcquireOwner(root) }
func AcquireUpgradeLock(root string) (*UpgradeLock, error) {
	return DefaultLockConfig().AcquireUpgradeLock(root)
}
func ReadOwnerRecord(root string) (OwnerRecord, []byte, error) {
	return DefaultLockConfig().ReadOwnerRecord(root)
}
func InspectOwnerReadOnly(root string) (OwnerInspection, error) {
	return DefaultLockConfig().InspectOwnerReadOnly(root)
}

func (cfg LockConfig) resolveStore(root string) (LockConfig, string, error) {
	defaults := DefaultLockConfig()
	cfg.OwnerLockFilename = cmp.Or(cfg.OwnerLockFilename, defaults.OwnerLockFilename)
	cfg.OwnerReceiptFilename = cmp.Or(cfg.OwnerReceiptFilename, defaults.OwnerReceiptFilename)
	cfg.RecoveredReceiptPrefix = cmp.Or(cfg.RecoveredReceiptPrefix, strings.TrimSuffix(cfg.OwnerReceiptFilename, ".json")+"-recovered-")
	cfg.UpgradeLockFilename = cmp.Or(cfg.UpgradeLockFilename, defaults.UpgradeLockFilename)
	for _, name := range []string{cfg.OwnerLockFilename, cfg.OwnerReceiptFilename, cfg.RecoveredReceiptPrefix, cfg.UpgradeLockFilename, cfg.ActivationLockFilename} {
		if name == "." || name == ".." || strings.ContainsAny(name, "/\\\x00") {
			return cfg, "", fmt.Errorf("invalid lock or receipt name %q", name)
		}
	}
	store, err := canonicalPath(root, false)
	if err == nil {
		info, statErr := os.Stat(store)
		err = statErr
		if err == nil && !info.IsDir() {
			err = errors.New("store root must be a directory")
		}
	}
	return cfg, store, err
}

type OwnerRecord struct {
	PID        int             `json:"pid"`
	Started    string          `json:"started"`
	Phase      string          `json:"phase"`
	ConfigPath string          `json:"config"`
	StoreRoot  string          `json:"store_root"`
	Endpoints  []string        `json:"endpoints,omitempty"`
	Children   []int           `json:"children"`
	Metadata   json.RawMessage `json:"metadata,omitempty"`
}

type UpgradeLock struct {
	mu   sync.Mutex
	file *os.File
}

type OwnerLock struct {
	*UpgradeLock
	store, receipt string
	codec          ReceiptCodec
}

func (l *OwnerLock) StoreRoot() string   { return l.store }
func (l *OwnerLock) ReceiptPath() string { return l.receipt }

func canonicalPath(path string, missing bool) (string, error) {
	if !filepath.IsAbs(path) {
		return "", errors.New("path must be absolute")
	}
	resolved, err := filepath.EvalSymlinks(path)
	if missing && errors.Is(err, os.ErrNotExist) {
		parent, err := filepath.EvalSymlinks(filepath.Dir(path))
		return filepath.Join(parent, filepath.Base(path)), err
	}
	return resolved, err
}

func OwnerFingerprint(rec OwnerRecord) string {
	start := strings.TrimSpace(rec.Started)
	if rec.PID <= 1 || start == "" {
		return ""
	}
	store, _ := canonicalPath(rec.StoreRoot, false)
	config, _ := canonicalPath(rec.ConfigPath, true)
	key := fmt.Sprintf("%d:%q:%q:%q", rec.PID, start, cmp.Or(store, filepath.Clean(rec.StoreRoot)), cmp.Or(config, filepath.Clean(rec.ConfigPath)))
	return fmt.Sprintf("%x", sha256.Sum256([]byte(key)))
}

func Flock(file *os.File, operation int) error {
	for {
		if err := syscall.Flock(int(file.Fd()), operation); !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}

func openRegularFile(path string, flags int, private bool) (*os.File, os.FileInfo, error) {
	// Reject special files before open, and verify the descriptor after open.
	valid := func(info os.FileInfo) bool {
		return info.Mode().IsRegular() && (!private || info.Mode().Perm()&0o077 == 0)
	}
	invalid := fmt.Errorf("invalid regular file or permissions: %s", path)
	if info, err := os.Lstat(path); err == nil && !valid(info) {
		return nil, nil, invalid
	}
	file, err := os.OpenFile(path, flags|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0o600)
	if err != nil {
		return nil, nil, err
	}
	info, err := file.Stat()
	if err == nil && valid(info) {
		return file, info, nil
	}
	_ = file.Close()
	return nil, nil, cmp.Or(err, invalid)
}

func lockFile(path string, private bool, busy error) (*UpgradeLock, error) {
	file, _, err := openRegularFile(path, os.O_CREATE|os.O_RDWR, private)
	if err != nil {
		return nil, err
	}
	if err = Flock(file, syscall.LOCK_EX|syscall.LOCK_NB); errors.Is(err, syscall.EWOULDBLOCK) {
		err = busy
	}
	if err == nil && !private {
		err = file.Chmod(0o600)
	}
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	return &UpgradeLock{file: file}, nil
}

func (l *UpgradeLock) Release() error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file == nil {
		return nil
	}
	err := errors.Join(Flock(l.file, syscall.LOCK_UN), l.file.Close())
	l.file = nil
	return err
}

func (cfg LockConfig) AcquireUpgradeLock(root string) (*UpgradeLock, error) {
	cfg, store, err := cfg.resolveStore(root)
	if err != nil {
		return nil, err
	}
	return lockFile(filepath.Join(store, cfg.UpgradeLockFilename), true, ErrUpgradeLocked)
}

func (cfg LockConfig) AcquireOwner(root string) (*OwnerLock, error) {
	cfg, store, err := cfg.resolveStore(root)
	if err != nil {
		return nil, err
	}
	file, err := lockFile(filepath.Join(store, cfg.OwnerLockFilename), false, ErrOwnerLocked)
	if err != nil {
		return nil, err
	}
	receipt := filepath.Join(store, cfg.OwnerReceiptFilename)
	if _, err := os.Lstat(receipt); !errors.Is(err, os.ErrNotExist) {
		return nil, errors.Join(cmp.Or(err, ErrRecoveryRequired), file.Release())
	}
	return &OwnerLock{file, store, receipt, cfg.Codec}, nil
}

func (l *OwnerLock) WriteRecord(rec OwnerRecord) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file == nil {
		return errors.New("owner lock already released")
	}
	if rec.Children == nil {
		rec.Children = []int{}
	}
	marshal := l.codec.Marshal
	if marshal == nil {
		marshal = func(r OwnerRecord) ([]byte, error) { return json.Marshal(r) }
	}
	raw, err := marshal(rec)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(l.store, ".owner-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := writePrivateFile(tmp, raw); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), l.receipt)
}

func writePrivateFile(file *os.File, raw []byte) (err error) {
	defer func() { err = errors.Join(err, file.Close()) }()
	if err := file.Chmod(0o600); err != nil {
		return err
	}
	if _, err := file.Write(raw); err != nil {
		return err
	}
	return file.Sync()
}

func (l *OwnerLock) RemoveRecord() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file == nil {
		return nil
	}
	err := os.Remove(l.receipt)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func (cfg LockConfig) ReadOwnerRecord(root string) (OwnerRecord, []byte, error) {
	cfg, store, err := cfg.resolveStore(root)
	if err != nil {
		return OwnerRecord{}, nil, err
	}
	return cfg.readRecord(store)
}

func (cfg LockConfig) readRecord(store string) (rec OwnerRecord, raw []byte, err error) {
	f, _, err := openRegularFile(filepath.Join(store, cfg.OwnerReceiptFilename), os.O_RDONLY, true)
	if err != nil {
		return rec, nil, err
	}
	defer f.Close()
	const limit = 2 << 20
	raw, err = io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || len(raw) > limit {
		return rec, nil, cmp.Or(err, errors.New("owner receipt exceeds size limit"))
	}
	if cfg.Codec.Unmarshal != nil {
		rec, err = cfg.Codec.Unmarshal(raw)
	} else {
		err = json.Unmarshal(raw, &rec)
	}
	return rec, raw, err
}

type OwnerInspection struct {
	StoreRoot          string
	Locked, HasReceipt bool
	Record             OwnerRecord
	ReceiptErr         error
}

func ProbeFileLockedReadOnly(path string) (locked, exists bool, err error) {
	file, _, err := openRegularFile(path, os.O_RDONLY, false)
	if errors.Is(err, os.ErrNotExist) {
		return false, false, nil
	}
	if err != nil {
		return false, true, err
	}
	defer file.Close()
	if err = Flock(file, syscall.LOCK_SH|syscall.LOCK_NB); errors.Is(err, syscall.EWOULDBLOCK) {
		return true, true, nil
	}
	if err != nil {
		return false, true, err
	}
	return false, true, Flock(file, syscall.LOCK_UN)
}

func (cfg LockConfig) InspectOwnerReadOnly(root string) (OwnerInspection, error) {
	cfg, store, err := cfg.resolveStore(root)
	if err != nil {
		return OwnerInspection{}, err
	}
	locked, _, err := ProbeFileLockedReadOnly(filepath.Join(store, cfg.OwnerLockFilename))
	if err != nil {
		return OwnerInspection{}, err
	}
	rec, _, err := cfg.readRecord(store)
	if errors.Is(err, os.ErrNotExist) {
		return OwnerInspection{StoreRoot: store, Locked: locked}, nil
	}
	return OwnerInspection{StoreRoot: store, Locked: locked, HasReceipt: true, Record: rec, ReceiptErr: err}, nil
}

func (cfg LockConfig) VerifyOwnerRecord(ctx context.Context, root, path string) (OwnerRecord, error) {
	rec, _, err := cfg.ReadOwnerRecord(root)
	if err != nil {
		return rec, err
	}
	if !ownerTargets(rec, root, path) {
		return rec, ErrOwnerMismatch
	}
	if match, err := ProcessStartMatches(ctx, rec.PID, rec.Started); err != nil || !match {
		return rec, ErrOwnerProcessChanged
	}
	return rec, nil
}

func ownerTargets(rec OwnerRecord, root, path string) bool {
	store, storeErr := canonicalPath(root, false)
	config, configErr := canonicalPath(path, true)
	recordedStore, recordStoreErr := canonicalPath(rec.StoreRoot, false)
	recordedPath, recordPathErr := canonicalPath(rec.ConfigPath, true)
	return storeErr == nil && configErr == nil && store == recordedStore && config == recordedPath && recordStoreErr == nil && recordPathErr == nil
}

type ProcessInfo struct {
	PID, PPID, PGID int
	Started         string
}

func processStart(ctx context.Context, pid int, locale string) (string, error) {
	cmd := exec.CommandContext(backgroundIfNil(ctx), "/bin/ps", "-p", strconv.Itoa(pid), "-o", "lstart=")
	if locale != "" {
		cmd.Env = append(os.Environ(), "LC_ALL="+locale)
	}
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err
}

func ProcessStartTime(ctx context.Context, pid int) (string, error) {
	start, err := processStart(ctx, pid, "")
	if err == nil && start == "" {
		err = ErrOwnerProcessChanged
	}
	return start, err
}

func ProcessStartMatches(ctx context.Context, pid int, expected string) (bool, error) {
	expected = strings.TrimSpace(expected)
	if pid <= 1 || expected == "" {
		return false, nil
	}
	start, err := ProcessStartTime(ctx, pid)
	if err == nil && start != expected {
		start, err = processStart(ctx, pid, "C")
	}
	return start == expected && err == nil, err
}

func ProcessTable(ctx context.Context) (map[int]ProcessInfo, error) {
	out, err := exec.CommandContext(backgroundIfNil(ctx), "/bin/ps", "-axo", "pid=,ppid=,pgid=,lstart=").Output()
	if err != nil {
		return nil, err
	}
	table := make(map[int]ProcessInfo)
	for line := range strings.SplitSeq(string(out), "\n") {
		var p ProcessInfo
		if n, _ := fmt.Sscanf(line, "%d%d%d", &p.PID, &p.PPID, &p.PGID); n != 3 {
			continue
		}
		for _, field := range strings.Fields(line)[:3] {
			_, line, _ = strings.Cut(line, field)
		}
		p.Started = strings.TrimSpace(line)
		table[p.PID] = p
	}
	return table, nil
}
