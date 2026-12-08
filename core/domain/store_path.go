package domain

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"

	"github.com/zwhu/memlane/core/domain/internal/privatesqlite"
)

func validateStoreVersion(ctx context.Context, root string) error {
	path := filepath.Join(root, "memlane.sqlite3")
	if _, err := os.Lstat(path); err == nil {
		if err := privatesqlite.CheckPath(path); err != nil {
			return err
		}
		return probeUnifiedDatabase(path, func(db *sql.DB) error {
			_, err := unifiedVersion(ctx, db, false)
			return err
		})
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if _, err := os.Lstat(filepath.Join(root, "memory.sqlite3")); !errors.Is(err, os.ErrNotExist) {
		return errors.Join(fmt.Errorf("unsupported native store; expected a v31 database: %w", ErrConflict), err)
	}
	return nil
}

func validateNativeAncestors(path string) error {
	for dir := filepath.Dir(path); ; dir = filepath.Dir(dir) {
		info, err := os.Lstat(dir)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err == nil && (!info.IsDir() || info.Mode()&os.ModeSymlink != 0 ||
			(info.Mode().Perm()&0o022 != 0 && info.Mode()&os.ModeSticky == 0)) {
			return fmt.Errorf("unsafe native store ancestor %q", dir)
		}
		if filepath.Dir(dir) == dir {
			return nil
		}
	}
}

// ValidateStorePath checks a daily store location and schema without writing to the store.
func ValidateStorePath(ctx context.Context, root, configPath string) error {
	if !filepath.IsAbs(root) {
		return errors.New("native store root must be absolute")
	}
	canonical, err := validateStoreLocation(root, configPath, true)
	if err != nil {
		return err
	}
	if err := validateStoreEntries(canonical); err != nil {
		return err
	}
	return validateStoreVersion(ctx, canonical)
}

// A configured store owns its directory tree, so it also reserves separation
// from historical roots beneath it. Opening a standalone DB only owns its files.
func validateStoreLocation(root, configPath string, reserveAncestors bool) (string, error) {
	canonical, err := CanonicalStorePath(root)
	if err != nil {
		return "", err
	}
	protected := cogneeStoreRoots(configPath)
	for _, path := range slices.Compact([]string{filepath.Clean(root), canonical}) {
		if err := rejectHistoricalStore(path, protected, reserveAncestors); err != nil {
			return "", err
		}
	}
	return canonical, nil
}

func rejectHistoricalStore(root string, protected []string, reserveAncestors bool) error {
	const official = "/.local/daily/official-store/"
	if strings.Contains(strings.ToLower(filepath.ToSlash(root))+"/", official) {
		return fmt.Errorf("native store path %q overlaps with Cognee library: %w", root, ErrConflict)
	}
	for _, old := range protected {
		if storePathContains(old, root) || reserveAncestors && storePathContains(root, old) {
			return fmt.Errorf("native store path %q overlaps with Cognee library: %w", root, ErrConflict)
		}
	}
	for _, marker := range []string{"cognee_db", "cache.db", "system/databases/cognee_db",
		"system/databases/cache.db", "cognee.lancedb", "cognee_graph_kuzu"} {
		if _, err := os.Lstat(filepath.Join(root, marker)); !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("native store_root %q contains legacy Cognee store artifact %q: %w", root, marker, errors.Join(ErrConflict, err))
		}
	}
	return nil
}

func validateStoreEntries(root string) error {
	if err := validateNativeAncestors(root); err != nil {
		return err
	}
	for _, name := range []string{"", "memlane.sqlite3", "memlane.sqlite3-wal", "memlane.sqlite3-shm",
		"memory.sqlite3", "memory.sqlite3-wal", "memory.sqlite3-shm", ".service-owner", ".app-instance.lock"} {
		path := filepath.Join(root, name)
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("native store path %q must not be a symlink", path)
		}
		if name == "" {
			if err := ValidateStoreRootInfo(path, info); err != nil {
				return err
			}
			continue
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("invalid native store entry %q", path)
		}
		f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if err != nil {
			return err
		}
		opened, statErr := f.Stat()
		if err := errors.Join(statErr, f.Close()); err != nil {
			return err
		}
		if hasMultipleLinks(opened) {
			return fmt.Errorf("native store path %q has multiple hard links", path)
		}
		if !os.SameFile(info, opened) {
			return fmt.Errorf("native store entry %q changed during validation", path)
		}
	}
	return nil
}

func ValidateStoreRootInfo(path string, info os.FileInfo) error {
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("native store_root %q must be a directory without a symlink", path)
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Geteuid() {
		return fmt.Errorf("native store_root %q must be owned by the effective user", path)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("native store_root %q must have private permissions", path)
	}
	return nil
}

func hasMultipleLinks(info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && st.Nlink > 1
}

func cogneeStoreRoots(configPath string) []string {
	var roots, dailyDirs []string
	if home, err := os.UserHomeDir(); err == nil {
		roots = append(roots, filepath.Join(home, ".memlane", "library"))
	}
	if cwd, err := os.Getwd(); err == nil {
		dailyDirs = append(dailyDirs, filepath.Join(cwd, ".local", "daily"))
	}
	if configPath != "" {
		configDir := filepath.Dir(configPath)
		dailyDirs = append(dailyDirs, filepath.Join(configDir, "..", "daily"))
		if canonicalDir, err := CanonicalStorePath(configDir); err == nil && canonicalDir != configDir {
			dailyDirs = append(dailyDirs, filepath.Join(canonicalDir, "..", "daily"))
		}
	}
	for _, dir := range dailyDirs {
		roots = append(roots, filepath.Join(dir, "official-store"))
		data, err := os.ReadFile(filepath.Join(dir, "runtime.json"))
		if err != nil {
			continue
		}
		var cfg struct {
			Engine       string `json:"engine"`
			StoreRoot    string `json:"store_root"`
			OfficialData string `json:"official_data"`
		}
		if json.Unmarshal(data, &cfg) != nil {
			continue
		}
		if strings.TrimSpace(cfg.Engine) == "native" {
			cfg.StoreRoot = ""
		}
		for _, configured := range []string{cfg.StoreRoot, cfg.OfficialData} {
			// Historical readers could use either the literal or trimmed path.
			for _, path := range slices.Compact([]string{configured, strings.TrimSpace(configured)}) {
				if path != "" {
					if !filepath.IsAbs(path) {
						path = filepath.Join(dir, path)
					}
					roots = append(roots, path)
				}
			}
		}
	}
	for _, path := range roots {
		if canonical, err := CanonicalStorePath(path); err == nil && canonical != path {
			roots = append(roots, canonical)
		}
	}
	return roots
}

func CanonicalStorePath(path string) (string, error) {
	parent, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	var tail string
	for next := filepath.Dir(parent); ; next = filepath.Dir(parent) {
		if _, err := os.Lstat(parent); !errors.Is(err, os.ErrNotExist) {
			if err != nil {
				return "", err
			}
			canonical, err := filepath.EvalSymlinks(parent)
			if err != nil {
				return "", err
			}
			return filepath.Join(canonical, tail), nil
		}
		if next == parent {
			return "", fmt.Errorf("no existing ancestor for %q", path)
		}
		tail = filepath.Join(filepath.Base(parent), tail)
		parent = next
	}
}

func StorePathsOverlap(a, b string) bool {
	return storePathContains(a, b) || storePathContains(b, a)
}

func storePathContains(parent, child string) bool {
	// Reserve case variants on macOS, including paths with missing components.
	left, right := parent, child
	if runtime.GOOS == "darwin" {
		left, right = strings.ToLower(parent), strings.ToLower(child)
	}
	if rel, err := filepath.Rel(left, right); err == nil && filepath.IsLocal(rel) {
		return true
	}
	// Compare the original paths by identity as well.
	parentInfo, err := os.Stat(parent)
	if err != nil {
		return false
	}
	for current := child; ; current = filepath.Dir(current) {
		if info, err := os.Stat(current); err == nil && os.SameFile(parentInfo, info) {
			return true
		}
		if filepath.Dir(current) == current {
			return false
		}
	}
}
