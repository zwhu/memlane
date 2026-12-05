package bootstrap

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"github.com/zwhu/memlane/kit/daemon"
)

type Status string

const (
	Available Status = "available"
	Missing   Status = "missing"
	Ready     Status = "ready"
)

// Requirement is immutable installation consent scope. Unknown sizes must be
// explicit in the UI; zero never means an unmeasured download is free.
type Requirement struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	Purpose        string `json:"purpose"`
	Version        string `json:"version"`
	Source         string `json:"source"`
	OfficialSource string `json:"official_source,omitempty"`
	Digest         string `json:"digest"`
	DownloadBytes  int64  `json:"download_bytes"`
	InstalledBytes int64  `json:"installed_bytes"`
	Destination    string `json:"destination"`
	SizeNote       string `json:"size_note,omitempty"`
}

type Observation struct {
	Status  Status `json:"status"`
	Path    string `json:"path,omitempty"`
	Version string `json:"version,omitempty"`
	Reason  string `json:"reason,omitempty"`
	// Fingerprint binds approval to the selected external dependencies too.
	Fingerprint      string `json:"fingerprint,omitempty"`
	TransientTimeout bool   `json:"-"`
}

type Item struct {
	Requirement Requirement `json:"requirement"`
	Observation Observation `json:"observation"`
}

type Plan struct {
	Items []Item `json:"items"`
}

func (p Plan) Digest() string {
	b, _ := json.Marshal(p)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

var ErrPreparationBusy = errors.New("runtime preparation is already in progress")

type installerLock struct{ Root string }

func (i installerLock) WithLock(fn func() error) error {
	if err := preparePrivateDir(i.Root); err != nil {
		return err
	}
	f, _, err := openStateFile(filepath.Join(i.Root, "installation.lock"), os.O_CREATE|os.O_RDWR, true,
		"installation lock must be a private regular file")
	if err != nil {
		return err
	}
	defer f.Close()
	switch err := daemon.Flock(f, syscall.LOCK_EX|syscall.LOCK_NB); {
	case errors.Is(err, syscall.EWOULDBLOCK):
		return ErrPreparationBusy
	case err != nil:
		return err
	}
	return fn()
}

func (p Plan) Complete() bool {
	if len(p.Items) == 0 {
		return false
	}
	for _, item := range p.Items {
		if item.Observation.Status != Available {
			return false
		}
	}
	return true
}

func preparePrivateDir(root string) error {
	if err := validateManagedResourcePath(root); err != nil {
		return err
	}
	if err := os.MkdirAll(root, 0700); err != nil {
		return err
	}
	info, err := os.Stat(root)
	if err != nil {
		return err
	}
	if !info.IsDir() || !isPrivate(info) {
		return errors.New("installation state directory must be private")
	}
	return nil
}

func claimComponentRoot(root, marker string, identity []byte) error {
	root = filepath.Clean(root)
	if err := validateManagedResourcePath(root); err != nil {
		return err
	}
	if info, err := os.Lstat(root); err == nil {
		if !info.IsDir() || !isPrivate(info) {
			return errors.New("component destination must be a private directory")
		}
		b, err := privateRead(filepath.Join(root, marker))
		if err != nil || !bytes.Equal(b, identity) {
			return errors.New("unowned component destination retained unchanged")
		}
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(root), 0700); err != nil {
		return err
	}
	if err := os.Mkdir(root, 0700); err != nil {
		return err
	}
	return atomicPrivateFile(filepath.Join(root, marker), identity)
}

func openStateFile(path string, flags int, requirePrivate bool, invalid string) (*os.File, os.FileInfo, error) {
	f, err := os.OpenFile(path, flags|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0600)
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err == nil && (!info.Mode().IsRegular() || requirePrivate && !isPrivate(info)) {
		err = errors.New(invalid)
	}
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	return f, info, nil
}

func isPrivate(info os.FileInfo) bool {
	return info.Mode().Perm()&0077 == 0
}

func privateRead(path string) ([]byte, error) {
	return privateReadBounded(path, 2<<20)
}

func privateReadBounded(path string, maxBytes int64) ([]byte, error) {
	if err := validateManagedResourcePath(filepath.Dir(path)); err != nil {
		return nil, err
	}
	return readStateFile(path, maxBytes, true)
}

func readStateFile(path string, maxBytes int64, requirePrivate bool) ([]byte, error) {
	const invalid = "private state must be a bounded private regular file"
	f, info, err := openStateFile(path, os.O_RDONLY, requirePrivate, invalid)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if info.Size() > maxBytes {
		return nil, errors.New(invalid)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if int64(len(data)) > maxBytes {
		return nil, errors.New(invalid)
	}
	return data, err
}

func atomicPrivateFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := validateManagedResourcePath(dir); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".memlane-state-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if _, err := f.Write(data); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), path); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
