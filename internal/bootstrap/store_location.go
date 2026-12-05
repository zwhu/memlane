package bootstrap

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"

	"github.com/zwhu/memlane/core/domain"
)

// ProspectiveStoreRoot resolves the store for a runtime configuration that has
// not been written yet. Callers with an existing configuration use its binding.
func ProspectiveStoreRoot(configPath string) (string, error) {
	if !filepath.IsAbs(configPath) {
		return "", errors.New("首次运行配置需要绝对路径")
	}
	adjacent := filepath.Join(filepath.Dir(configPath), "library")
	home, err := os.UserHomeDir()
	if err != nil {
		return adjacent, nil
	}
	canonicalHome, err := domain.CanonicalStorePath(home)
	if err != nil {
		if filepath.Clean(configPath) != filepath.Join(home, defaultRuntimeConfigRelativePath) {
			return adjacent, nil
		}
		return "", err
	}
	configPath = filepath.Clean(configPath)
	if configPath != filepath.Join(home, defaultRuntimeConfigRelativePath) && configPath != filepath.Join(canonicalHome, defaultRuntimeConfigRelativePath) {
		return adjacent, nil
	}
	parent := filepath.Join(canonicalHome, ".memlane")
	return filepath.Join(parent, "library-native"), checkDefaultStoreParent(parent)
}

func checkDefaultStoreParent(parent string) error {
	info, err := os.Lstat(parent)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !info.IsDir() || info.Mode().Perm() != 0o700 || !ok || int(stat.Uid) != os.Geteuid() {
		return errors.New("~/.memlane 必须是当前用户所有的 0700 目录")
	}
	return nil
}

// CheckProspectiveStoreLocation protects the future library from component
// installation before the runtime configuration has been written.
func CheckProspectiveStoreLocation(componentRoot, configPath string) error {
	root, err := ComponentRoot(componentRoot)
	if err != nil {
		return err
	}
	store, err := ProspectiveStoreRoot(configPath)
	if err != nil {
		return err
	}
	if err := domain.ValidateStorePath(context.Background(), store, configPath); err != nil {
		return err
	}
	return validateComponentLocation(root, store)
}

// PrepareDefaultStoreParent creates only the private parent, so the desktop can
// lock the default store before the installer initializes the library itself.
// For other libraries, it returns an empty path without creating a directory.
func PrepareDefaultStoreParent(root string) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", nil
	}
	home, err = domain.CanonicalStorePath(home)
	if err != nil {
		return "", nil
	}
	parent := filepath.Join(home, ".memlane")
	if filepath.Clean(root) != filepath.Join(parent, "library-native") {
		return "", nil
	}
	if err := checkDefaultStoreParent(parent); err != nil {
		return "", err
	}
	if err := preparePrivateDir(parent); err != nil {
		return "", err
	}
	return parent, checkDefaultStoreParent(parent)
}
