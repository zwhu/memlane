package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

const stateName = ".library-migration"

type migration struct {
	Old     string    `json:"old"`
	New     string    `json:"new"`
	Configs [2]string `json:"configs"`
	Device  int32     `json:"device"`
	Inode   uint64    `json:"inode"`
}

func main() {
	args := os.Args[1:]
	if len(args) != 5 || (args[0] != "move" && args[0] != "rollback") {
		fmt.Fprintln(os.Stderr, "usage: store-move {move|rollback} OLD NEW WORKTREE_RUNTIME INSTALLED_RUNTIME")
		fmt.Fprintln(os.Stderr, "Requires two external runtime configurations already bound to the same library.")
		os.Exit(2)
	}
	if err := migrate(args[0], migration{Old: args[1], New: args[2], Configs: [2]string{args[3], args[4]}}); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func migrate(action string, m migration) error {
	for _, path := range []string{m.Old, m.New, m.Configs[0], m.Configs[1]} {
		if !filepath.IsAbs(path) || filepath.Clean(path) != path || path == "/" {
			return errors.New("store and configuration paths must be clean absolute paths")
		}
	}
	for _, path := range m.Configs {
		if inside(m.Old, path) || inside(m.New, path) {
			return errors.New("runtime configurations must be outside the store")
		}
	}
	if inside(m.Old, m.New) || inside(m.New, m.Old) || m.Configs[0] == m.Configs[1] {
		return errors.New("source, destination and runtime configurations must be distinct")
	}
	if filepath.Dir(m.Old) == filepath.Dir(m.New) {
		return errors.New("source and destination require distinct parents for a continuous store exchange")
	}
	for _, path := range []string{m.Old, m.New, m.Configs[0], m.Configs[1]} {
		parent := filepath.Dir(path)
		if path == m.New && action == "move" {
			if err := createPrivateParent(parent); err != nil {
				return err
			}
		}
		canonical, err := filepath.EvalSymlinks(parent)
		if err != nil {
			return err
		}
		if canonical != parent {
			return fmt.Errorf("use canonical parent path %s", canonical)
		}
		if _, err := private(parent, true); err != nil {
			return err
		}
	}
	parent := filepath.Dir(m.New)
	oldParent, err := private(filepath.Dir(m.Old), true)
	if err != nil {
		return err
	}
	newParent, err := private(parent, true)
	if err != nil {
		return err
	}
	if oldParent.Dev != newParent.Dev {
		return errors.New("source and destination are on different volumes")
	}
	if err := localAPFS(parent); err != nil {
		return err
	}
	lock, err := acquire(filepath.Join(parent, stateName+".lock"))
	if err != nil {
		return err
	}
	defer lock.Close()
	appAnchor, err := acquire(filepath.Join(parent, ".app-instance.lock"))
	if err != nil {
		return err
	}
	defer appAnchor.Close()
	state := filepath.Join(parent, stateName)

	moved, err := m.identify(state, action)
	if err != nil {
		return err
	}
	root := m.Old
	if moved {
		root = m.New
	}
	if err := localAPFS(root); err != nil {
		return err
	}
	if m.Device != newParent.Dev {
		return errors.New("store is a different mounted volume")
	}
	if err := m.checkExchangeLinks(); err != nil {
		return err
	}
	for _, name := range []string{".app-instance.lock", ".memlane-upgrade.lock", ".daemon-upgrade.lock", "first-install-activation.lock", ".service-owner"} {
		lock, err := acquire(filepath.Join(root, name))
		if err != nil {
			return err
		}
		defer lock.Close()
	}
	if err := checkStopped(root); err != nil {
		return err
	}
	from, to := m.Old, m.New
	if action == "rollback" {
		from, to = to, from
	}
	var configs [2]configEdit
	for i, path := range m.Configs {
		configs[i], err = prepareConfig(path, from, to)
		if err != nil {
			return err
		}
	}
	if os.SameFile(configs[0].info, configs[1].info) {
		return errors.New("runtime configurations must be separate files")
	}
	if action == "move" {
		if !moved {
			if err := archiveRolledBackSnapshot(state); err != nil {
				return err
			}
		}
		if err := m.ensureBackup(state, root); err != nil {
			return err
		}
		if !moved {
			if err := m.exchangeStore(m.Old, m.New); err != nil {
				return err
			}
		} else if err := m.finishExchange(m.Old, m.New); err != nil {
			return err
		}
	}
	for _, edit := range configs {
		if err := edit.apply(); err != nil {
			return err
		}
	}
	if action == "rollback" {
		if err := recordRollback(state); err != nil {
			return err
		}
		if moved {
			if err := m.exchangeStore(m.New, m.Old); err != nil {
				return err
			}
		} else if err := m.finishExchange(m.New, m.Old); err != nil {
			return err
		}
	}
	fmt.Printf("Store %s complete. Recovery snapshot: %s\n", action, state)
	return nil
}

func inside(root, path string) bool {
	return path == root || strings.HasPrefix(path, root+string(os.PathSeparator))
}

func createPrivateParent(path string) error {
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	parent := filepath.Dir(path)
	canonical, err := filepath.EvalSymlinks(parent)
	if err != nil {
		return err
	}
	if canonical != parent {
		return fmt.Errorf("use canonical parent path %s", canonical)
	}
	if _, err := owned(parent, true, 0o022); err != nil {
		return err
	}
	if err := os.Mkdir(path, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	return syncDir(parent)
}

func localAPFS(path string) error {
	var volume unix.Statfs_t
	if err := unix.Statfs(path, &volume); err != nil {
		return err
	}
	if volume.Flags&unix.MNT_LOCAL == 0 || unix.ByteSliceToString(volume.Fstypename[:]) != "apfs" {
		return fmt.Errorf("%s must be on a local APFS volume", path)
	}
	return nil
}

func private(path string, dir bool) (syscall.Stat_t, error) {
	return owned(path, dir, 0o077)
}

func owned(path string, dir bool, forbidden fs.FileMode) (syscall.Stat_t, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return syscall.Stat_t{}, err
	}
	stat := *info.Sys().(*syscall.Stat_t)
	if stat.Uid != uint32(os.Geteuid()) || info.Mode().Perm()&forbidden != 0 ||
		(dir && !info.IsDir()) || (!dir && !info.Mode().IsRegular()) {
		return syscall.Stat_t{}, fmt.Errorf("%s is not a user-owned path of the expected type and permissions", path)
	}
	return stat, nil
}

func acquire(path string) (*os.File, error) {
	fd, err := unix.Open(path, unix.O_CREAT|unix.O_RDWR|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open lock %s: %w", path, err)
	}
	file := os.NewFile(uintptr(fd), path)
	info, err := file.Stat()
	if err == nil {
		stat := info.Sys().(*syscall.Stat_t)
		if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 || stat.Uid != uint32(os.Geteuid()) || stat.Nlink != 1 {
			err = errors.New("lock must be a private, user-owned regular file")
		} else {
			err = unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB)
		}
	}
	if err != nil {
		file.Close()
		return nil, fmt.Errorf("acquire %s: %w", path, err)
	}
	return file, nil
}

func checkStopped(root string) error {
	for _, name := range []string{".daemon-owner.json", ".memlane-dev-owner.json"} {
		path := filepath.Join(root, name)
		if _, err := private(path, false); errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err != nil {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		var receipt struct {
			PID                 int               `json:"pid"`
			Children            []int             `json:"children"`
			ServiceChildren     map[string]int    `json:"service_children"`
			ObservedDescendants map[string]string `json:"observed_descendants"`
		}
		if err := json.Unmarshal(data, &receipt); err != nil {
			return fmt.Errorf("cannot establish whether %s is stopped", name)
		}
		pids := append(receipt.Children, receipt.PID)
		for _, pid := range receipt.ServiceChildren {
			pids = append(pids, pid)
		}
		for value := range receipt.ObservedDescendants {
			pid, err := strconv.Atoi(value)
			if err != nil {
				return fmt.Errorf("cannot establish whether %s is stopped", name)
			}
			pids = append(pids, pid)
		}
		for _, pid := range pids {
			if pid > 1 && !errors.Is(unix.Kill(pid, 0), unix.ESRCH) {
				return fmt.Errorf("owner receipt %s records a live PID %d", name, pid)
			}
		}
	}
	var stderr bytes.Buffer
	cmd := exec.Command("/usr/sbin/lsof", "-nP", "-Fpf", "+D", root)
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	var status *exec.ExitError
	if stderr.Len() > 0 || (err != nil && !(errors.As(err, &status) && status.ExitCode() == 1)) {
		return fmt.Errorf("lsof could not establish exclusive store access (%v): %s", err, stderr.String())
	}
	ownPID := strconv.Itoa(os.Getpid())
	var pid string
	for _, line := range strings.Fields(string(output)) {
		switch line[0] {
		case 'p':
			pid = line[1:]
		case 'f':
			// A long-lived stdio connector may still map the executable
			// that launched it. Its data writes go through the daemon.
			if pid != ownPID && line[1:] != "txt" {
				return fmt.Errorf("store is open by another process (PID %s, descriptor %s)", pid, line[1:])
			}
		default:
			return errors.New("unexpected lsof output while checking store access")
		}
	}
	return nil
}
