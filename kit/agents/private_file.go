package agents

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"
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
	if !filepath.IsAbs(path) || maxBytes <= 0 {
		return nil, nil, errors.New("absolute private file path and positive size limit required")
	}
	dir, name, err := OpenPrivateFileParent(path, false)
	if err != nil {
		return nil, nil, err
	}
	defer dir.Close()
	return readPrivateFileAt(dir, name, maxBytes)
}

// OpenPrivateFileParent pins the directory used for private reads and writes.
func OpenPrivateFileParent(path string, create bool) (*os.File, string, error) {
	if !filepath.IsAbs(path) {
		return nil, "", errors.New("absolute private file path required")
	}
	dir, name, err := openParentWithCreation(path, create)
	if err != nil {
		return nil, "", fmt.Errorf("open private file directory %s: %w", filepath.Dir(path), err)
	}
	if err := checkPrivateDirectory(dir, false); err != nil {
		dir.Close()
		return nil, "", err
	}
	return dir, name, nil
}

// ReadPrivateFileAt reads a single file from a pinned private directory.
func ReadPrivateFileAt(dir *os.File, name string, maxBytes int64) ([]byte, os.FileInfo, error) {
	if maxBytes <= 0 || !privateLeafName(name) {
		return nil, nil, errors.New("private file name and positive size limit required")
	}
	if err := checkPrivateDirectory(dir, false); err != nil {
		return nil, nil, err
	}
	return readPrivateFileAt(dir, name, maxBytes)
}

// AtomicWritePrivateFileAt publishes a 0600 file in a pinned private directory.
func AtomicWritePrivateFileAt(dir *os.File, name string, data []byte) error {
	if !privateLeafName(name) {
		return errors.New("private file name required")
	}
	if err := checkPrivateDirectory(dir, false); err != nil {
		return err
	}
	return atomicWriteFileAt(dir, name, data, 0o600, "", 0, false)
}

func privateLeafName(name string) bool {
	return name != "" && name != "." && name != ".." && filepath.Base(name) == name && !filepath.IsAbs(name)
}

// SafeReadPrivateFileInPrivateDir reads from a private child directory of a
// private root. All path components are opened without following symlinks.
func SafeReadPrivateFileInPrivateDir(path string, maxBytes int64) ([]byte, os.FileInfo, error) {
	if !filepath.IsAbs(path) || maxBytes <= 0 {
		return nil, nil, errors.New("absolute private file path and positive size limit required")
	}
	dirPath := filepath.Dir(path)
	root, dirName, err := openParent(dirPath)
	if err != nil {
		return nil, nil, fmt.Errorf("open private root %s: %w", filepath.Dir(dirPath), err)
	}
	defer root.Close()
	if err := checkPrivateDirectory(root, true); err != nil {
		return nil, nil, err
	}
	fd, err := unix.Openat(int(root.Fd()), dirName, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("open private directory %s: %w", dirPath, err)
	}
	dir := os.NewFile(uintptr(fd), dirPath)
	defer dir.Close()
	if err := checkPrivateDirectory(dir, true); err != nil {
		return nil, nil, err
	}
	return readPrivateFileAt(dir, filepath.Base(path), maxBytes)
}

func checkPrivateDirectory(dir *os.File, ownerOnly bool) error {
	info, err := dir.Stat()
	if err != nil {
		return err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st.Uid != uint32(os.Geteuid()) {
		return fmt.Errorf("unexpected private directory owner: %s", dir.Name())
	}
	perm := info.Mode() & (os.ModePerm | os.ModeSetuid | os.ModeSetgid | os.ModeSticky)
	if perm&0o022 != 0 || ownerOnly && perm != 0o700 {
		return fmt.Errorf("insecure directory permissions %04o on %s (run: chmod 700 %q)", perm, dir.Name(), dir.Name())
	}
	return nil
}

func readPrivateFileAt(dir *os.File, name string, maxBytes int64) ([]byte, os.FileInfo, error) {
	clean := filepath.Join(dir.Name(), name)
	fd, err := unix.Openat(int(dir.Fd()), name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("open private file %s: %w", clean, err)
	}
	f := os.NewFile(uintptr(fd), clean)
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, nil, fmt.Errorf("stat private file %s: %w", clean, err)
	}
	if !info.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("private file must be a regular file: %s", clean)
	}
	if perm := info.Mode(); perm != 0o600 {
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
