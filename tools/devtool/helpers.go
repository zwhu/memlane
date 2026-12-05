package main

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
)

func commandIn(dir, name string, args ...string) *exec.Cmd {
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	return cmd
}

func commandExit(err error, signalBase int) (int, error) {
	if err == nil {
		return 0, nil
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		return 1, err
	}
	status, ok := exit.Sys().(syscall.WaitStatus)
	if !ok || !status.Signaled() {
		return exit.ExitCode(), nil
	}
	if signalBase == 0 {
		return -int(status.Signal()), nil
	}
	return signalBase + int(status.Signal()), nil
}

func reportError(output io.Writer, err error) int {
	if err != nil {
		return printError(output, 1, err)
	}
	return 0
}

func printError(output io.Writer, code int, err error) int {
	fmt.Fprintln(output, err)
	return code
}

func encodeJSON(output io.Writer, report any, indent string, escapeHTML bool) error {
	encoder := json.NewEncoder(output)
	encoder.SetIndent("", indent)
	encoder.SetEscapeHTML(escapeHTML)
	return encoder.Encode(report)
}

func writeReceipt(path string, report any) error {
	var data bytes.Buffer
	if err := encodeJSON(&data, report, "  ", true); err != nil {
		return err
	}
	return writeChanged(path, data.Bytes())
}

func optionalDirectory(dir string) (bool, error) {
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil && info.IsDir(), err
}

func readOptionalDir(dir string) ([]os.DirEntry, error) {
	if exists, err := optionalDirectory(dir); err != nil || !exists {
		return nil, err
	}
	return os.ReadDir(dir)
}

// resolvePrefix resolves symlinks in the deepest existing prefix of a path.
func resolvePrefix(path string, bestEffort bool) (string, string, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", "", err
	}
	var suffix string
	for prefix := absolute; ; prefix = filepath.Dir(prefix) {
		resolved, err := filepath.EvalSymlinks(prefix)
		if err == nil {
			return resolved, suffix, nil
		}
		if filepath.Dir(prefix) == prefix || (!bestEffort && !errors.Is(err, os.ErrNotExist)) {
			if bestEffort {
				return absolute, "", nil
			}
			return "", "", err
		}
		suffix = filepath.Join(filepath.Base(prefix), suffix)
	}
}

func executionStatus(ok bool) string {
	if ok {
		return "passed"
	}
	return "failed"
}

func validExecutableName(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.Contains(name, "/")
}

func relativeTo(root, path string) string {
	if filepath.IsAbs(path) {
		return path
	}
	return filepath.Join(root, path)
}

func expandUserHome(path string) (string, error) {
	if path != "~" && !strings.HasPrefix(path, "~/") {
		return path, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, path[1:]), nil
}

// parseFlags leaves positional argument validation to the caller.
func parseFlags(flags *flag.FlagSet, args []string) (int, bool) {
	switch flags.Parse(args) {
	case nil:
		return 0, true
	case flag.ErrHelp:
		return 0, false
	default:
		return 2, false
	}
}

func inRepo(run func(string) int) int {
	root, err := repoRoot()
	if err != nil {
		return reportError(os.Stderr, err)
	}
	return run(root)
}

func readJSON(path string, value any) ([]byte, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return data, json.Unmarshal(data, value)
}

func verifiedOutput(cmd *exec.Cmd, failure string) (string, error) {
	stdout, stderr, code, err := captureCommand(cmd)
	if err != nil || code != 0 {
		return "", fmt.Errorf("%s: %s", failure, commandDetail(stdout, stderr, code, err))
	}
	return stdout, nil
}

func writeCommandReport(output, stderr io.Writer, data any, escapeHTML bool, code int) int {
	if err := encodeJSON(output, data, "  ", escapeHTML); err != nil {
		return reportError(stderr, err)
	}
	return code
}

func copyExclusive(path string, mode os.FileMode, source io.Reader, joinErrors bool) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(file, source)
	closeErr := file.Close()
	if joinErrors {
		return errors.Join(copyErr, closeErr)
	}
	return cmp.Or(copyErr, closeErr)
}

func missingPath(path string) bool {
	_, err := os.Lstat(path)
	return errors.Is(err, os.ErrNotExist)
}
