package agents

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
)

// ValidatePrivateDir verifies that dir is an existing, non-symlink directory
// owned by the current effective user and not writable by group or others.
func ValidatePrivateDir(dir string) (os.FileInfo, error) {
	if !filepath.IsAbs(dir) {
		return nil, fmt.Errorf("private directory path must be absolute: %q", dir)
	}
	clean := filepath.Clean(dir)
	info, err := os.Lstat(clean)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("private directory must not be a symlink: %s", clean)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("private directory is not a directory: %s", clean)
	}
	fd, err := syscall.Open(clean, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open private directory %s: %w", clean, err)
	}
	f := os.NewFile(uintptr(fd), clean)
	defer f.Close()

	finfo, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat private directory %s: %w", clean, err)
	}
	if !os.SameFile(info, finfo) || !finfo.IsDir() {
		return nil, fmt.Errorf("private directory changed during validation: %s", clean)
	}
	st, ok := finfo.Sys().(*syscall.Stat_t)
	if !ok {
		return nil, fmt.Errorf("unable to inspect ownership of directory: %s", clean)
	}
	if st.Uid != uint32(os.Geteuid()) {
		return nil, fmt.Errorf("private directory %s is owned by uid %d, expected %d", clean, st.Uid, os.Geteuid())
	}
	if perm := finfo.Mode().Perm(); perm&0o022 != 0 {
		return nil, fmt.Errorf("insecure directory permissions %04o on %s (run: chmod 700 %q)", perm, clean, clean)
	}
	return finfo, nil
}

// SafeReadPrivateFile safely reads a private 0600 regular file owned by the
// current user, rejecting symlinks (on the file or its parent directory),
// hardlinks (nlink != 1), group/world-writable parent directories, and files
// exceeding maxBytes.
func SafeReadPrivateFile(path string, maxBytes int64) ([]byte, os.FileInfo, error) {
	if !filepath.IsAbs(path) {
		return nil, nil, fmt.Errorf("private file path must be absolute: %q", path)
	}
	if maxBytes <= 0 {
		return nil, nil, errors.New("maxBytes must be positive")
	}
	clean := filepath.Clean(path)
	dir := filepath.Dir(clean)
	if _, err := ValidatePrivateDir(dir); err != nil {
		return nil, nil, err
	}

	initial, err := os.Lstat(clean)
	if err != nil {
		return nil, nil, err
	}
	if initial.Mode()&os.ModeSymlink != 0 {
		return nil, nil, fmt.Errorf("private file must not be a symlink: %s", clean)
	}
	if !initial.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("private file must be a regular file: %s", clean)
	}

	fd, err := syscall.Open(clean, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("open private file %s: %w", clean, err)
	}
	f := os.NewFile(uintptr(fd), clean)
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil, nil, fmt.Errorf("stat private file %s: %w", clean, err)
	}
	if !os.SameFile(initial, info) {
		return nil, nil, fmt.Errorf("private file changed during open: %s", clean)
	}
	if !info.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("private file must be a regular file: %s", clean)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		return nil, nil, fmt.Errorf("insecure private file permissions %04o on %s (expected 0600)", perm, clean)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return nil, nil, fmt.Errorf("unable to inspect metadata of private file: %s", clean)
	}
	if st.Uid != uint32(os.Geteuid()) {
		return nil, nil, fmt.Errorf("private file %s is owned by uid %d, expected %d", clean, st.Uid, os.Geteuid())
	}
	if st.Nlink != 1 {
		return nil, nil, fmt.Errorf("private file %s must not have hardlinks (nlink=%d)", clean, st.Nlink)
	}
	if info.Size() > maxBytes {
		return nil, nil, fmt.Errorf("private file %s exceeds size limit (%d > %d)", clean, info.Size(), maxBytes)
	}

	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, nil, fmt.Errorf("read private file %s: %w", clean, err)
	}
	if int64(len(data)) > maxBytes {
		return nil, nil, fmt.Errorf("private file %s exceeds size limit (%d bytes)", clean, maxBytes)
	}
	return data, info, nil
}
