package daemon

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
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

const (
	ownerLockName    = ".service-owner"
	OwnerReceiptName = "daemon.json"
)

var receiptNames = []string{OwnerReceiptName, ".daemon-owner.json", ".memlane-dev-owner.json"}

func resolveStore(root string) (string, error) {
	store, err := canonicalPath(root, false)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(store)
	if err == nil && !info.IsDir() {
		err = errors.New("store root must be a directory")
	}
	return store, err
}

// A legacy receipt still blocks startup. Multiple receipts need manual review.
func receiptPath(store string) (string, error) {
	var found string
	for _, name := range receiptNames {
		path := filepath.Join(store, name)
		if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return "", err
		}
		if found != "" {
			return "", errors.Join(ErrRecoveryRefused, errors.New("multiple owner receipts"))
		}
		found = path
	}
	if found == "" {
		return "", os.ErrNotExist
	}
	return found, nil
}

type OwnerRecord struct {
	PID        int             `json:"pid"`
	Started    string          `json:"started"`
	Phase      string          `json:"phase"`
	ConfigPath string          `json:"config"`
	StoreRoot  string          `json:"store_root"`
	Endpoints  []string        `json:"endpoints,omitempty"`
	Children   []int           `json:"children,omitempty"`
	Metadata   json.RawMessage `json:"metadata,omitempty"`
}

type UpgradeLock struct {
	mu   sync.Mutex
	file *os.File
}

type OwnerLock struct {
	*UpgradeLock
	store string
}

func (l *OwnerLock) StoreRoot() string   { return l.store }
func (l *OwnerLock) ReceiptPath() string { return filepath.Join(l.store, OwnerReceiptName) }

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

func AcquireUpgradeLock(root string) (*UpgradeLock, error) {
	store, err := resolveStore(root)
	if err != nil {
		return nil, err
	}
	return lockFile(filepath.Join(store, ".memlane-upgrade.lock"), true, ErrUpgradeLocked)
}

func lockOwner(root string) (*OwnerLock, error) {
	store, err := resolveStore(root)
	if err != nil {
		return nil, err
	}
	file, err := lockFile(filepath.Join(store, ownerLockName), false, ErrOwnerLocked)
	if err != nil {
		return nil, err
	}
	return &OwnerLock{file, store}, nil
}

func AcquireOwner(root string) (*OwnerLock, error) {
	lock, err := lockOwner(root)
	if err == nil {
		if _, err = receiptPath(lock.store); errors.Is(err, os.ErrNotExist) {
			return lock, nil
		}
		err = errors.Join(cmp.Or(err, ErrRecoveryRequired), lock.Release())
	}
	return nil, err
}

func (l *OwnerLock) WriteRecord(rec OwnerRecord) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file == nil {
		return errors.New("owner lock already released")
	}
	raw, err := json.Marshal(rec)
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
	return os.Rename(tmp.Name(), l.ReceiptPath())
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
	err := os.Remove(l.ReceiptPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func ReadOwnerRecord(root string) (OwnerRecord, []byte, error) {
	store, err := resolveStore(root)
	if err != nil {
		return OwnerRecord{}, nil, err
	}
	path, err := receiptPath(store)
	if err != nil {
		return OwnerRecord{}, nil, err
	}
	return readRecordAt(path)
}

func readRecordAt(path string) (rec OwnerRecord, raw []byte, err error) {
	f, _, err := openRegularFile(path, os.O_RDONLY, true)
	if err != nil {
		return rec, nil, err
	}
	defer f.Close()
	if raw, err = readBounded(f, "owner receipt"); err != nil {
		return rec, nil, err
	}
	if filepath.Base(path) == OwnerReceiptName {
		err = json.Unmarshal(raw, &rec)
		return rec, raw, err
	}
	legacy := struct {
		*OwnerRecord
		OfficialData  string `json:"official_data"`
		ServiceURL    string `json:"service_url"`
		CompletionURL string `json:"completion_url"`
		ControlURL    string `json:"project_control_url"`
	}{OwnerRecord: &rec}
	if err = json.Unmarshal(raw, &legacy); err != nil {
		return rec, raw, err
	}
	rec.StoreRoot = cmp.Or(rec.StoreRoot, legacy.OfficialData)
	rec.Endpoints = append(rec.Endpoints, legacy.ControlURL, legacy.CompletionURL, legacy.ServiceURL)
	if len(rec.Metadata) == 0 {
		rec.Metadata = raw
	}
	return rec, raw, nil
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

func InspectOwnerReadOnly(root string) (OwnerInspection, error) {
	store, err := resolveStore(root)
	if err != nil {
		return OwnerInspection{}, err
	}
	locked, _, err := ProbeFileLockedReadOnly(filepath.Join(store, ownerLockName))
	if err != nil {
		return OwnerInspection{}, err
	}
	in := OwnerInspection{StoreRoot: store, Locked: locked}
	path, err := receiptPath(store)
	if err == nil {
		in.Record, _, err = readRecordAt(path)
	}
	if !errors.Is(err, os.ErrNotExist) {
		in.HasReceipt, in.ReceiptErr = true, err
	}
	return in, nil
}

func VerifyOwnerRecord(ctx context.Context, root, path string) (OwnerRecord, error) {
	rec, _, err := ReadOwnerRecord(root)
	if err != nil {
		return rec, err
	}
	if !ownerTargets(rec, root, path) {
		return rec, ErrOwnerMismatch
	}
	match, err := ProcessStartMatches(ctx, rec.PID, rec.Started)
	if err != nil && ctx != nil && ctx.Err() != nil {
		return rec, ctx.Err()
	}
	if err != nil || !match {
		return rec, ErrOwnerProcessChanged
	}
	return rec, nil
}

func ownerTargets(rec OwnerRecord, root, path string) bool {
	matches := func(a, b string, allowMissing bool) bool {
		actual, err := canonicalPath(a, allowMissing)
		recorded, recordErr := canonicalPath(b, allowMissing)
		return err == nil && recordErr == nil && actual == recorded
	}
	return matches(root, rec.StoreRoot, false) && matches(path, rec.ConfigPath, true)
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
