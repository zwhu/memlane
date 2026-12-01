package aiinstaller

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

type Status string

const (
	Available    Status = "available"
	Missing      Status = "missing"
	Incompatible Status = "incompatible"
	Installing   Status = "installing"
	Failed       Status = "failed"
	Cancelled    Status = "cancelled"
	Ready        Status = "ready"
)

// ComponentSpec is immutable installation consent scope. Unknown sizes must be
// explicit in the UI; zero never means an unmeasured download is free.
type ComponentSpec struct {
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
	Requirement ComponentSpec `json:"requirement"`
	Observation Observation   `json:"observation"`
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

type Installer struct{ Root string }

func (i Installer) WithLock(fn func() error) error {
	if err := PreparePrivateDir(i.Root); err != nil {
		return err
	}
	fd, err := syscall.Open(filepath.Join(i.Root, "installation.lock"), syscall.O_CREAT|syscall.O_RDWR|syscall.O_NOFOLLOW|syscall.O_CLOEXEC|syscall.O_NONBLOCK, 0600)
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(fd), "installation.lock")
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return errors.New("installation lock must be a private regular file")
	}
	if err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return ErrPreparationBusy
		}
		return err
	}
	defer syscall.Flock(fd, syscall.LOCK_UN)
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

type CommandFailure struct {
	ExitCode int
	Output   string
}

func (e *CommandFailure) Error() string {
	if e.ExitCode < 0 {
		return "安装命令未能启动：" + e.Output
	}
	return fmt.Sprintf("安装命令退出 %d：%s", e.ExitCode, e.Output)
}

func PreparePrivateDir(root string) error {
	if !filepath.IsAbs(root) {
		return errors.New("absolute installation state path required")
	}
	for p := filepath.Clean(root); ; p = filepath.Dir(p) {
		info, err := os.Lstat(p)
		if err == nil && info.Mode()&os.ModeSymlink != 0 {
			return errors.New("installation state path traverses symlink")
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if p == filepath.Dir(p) {
			break
		}
	}
	if err := os.MkdirAll(root, 0700); err != nil {
		return err
	}
	info, err := os.Stat(root)
	if err != nil {
		return err
	}
	if info.Mode().Perm()&0077 != 0 {
		return errors.New("installation state directory must be private")
	}
	return nil
}

func ClaimComponentRoot(root, marker string, identity []byte) error {
	if !filepath.IsAbs(root) {
		return errors.New("absolute managed component destination required")
	}
	root = filepath.Clean(root)
	for p := root; ; p = filepath.Dir(p) {
		info, err := os.Lstat(p)
		if err == nil && info.Mode()&os.ModeSymlink != 0 {
			return errors.New("component destination traverses symlink")
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if p == filepath.Dir(p) {
			break
		}
	}
	if info, err := os.Lstat(root); err == nil {
		if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
			return errors.New("component destination must be a private directory")
		}
		b, err := PrivateRead(filepath.Join(root, marker))
		if err != nil || string(b) != string(identity) {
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
	return os.WriteFile(filepath.Join(root, marker), identity, 0600)
}
