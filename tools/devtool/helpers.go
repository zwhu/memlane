package main

import (
	"cmp"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"unicode"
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

func printError(output io.Writer, code int, err error) int {
	if err == nil {
		return 0
	}
	fmt.Fprintln(output, err)
	return code
}

func encodeJSON(output io.Writer, report any, indent string, escapeHTML bool) error {
	encoder := json.NewEncoder(output)
	encoder.SetIndent("", indent)
	encoder.SetEscapeHTML(escapeHTML)
	return encoder.Encode(report)
}

// resolvePrefix resolves symlinks in the deepest existing prefix of a path.
func resolvePrefix(path string, bestEffort bool) (string, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	var suffix string
	for prefix := absolute; ; prefix = filepath.Dir(prefix) {
		resolved, err := filepath.EvalSymlinks(prefix)
		switch {
		case err == nil:
			return filepath.Join(resolved, suffix), nil
		case bestEffort && filepath.Dir(prefix) == prefix:
			return absolute, nil
		case !bestEffort && (filepath.Dir(prefix) == prefix || !errors.Is(err, os.ErrNotExist)):
			return "", err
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
		return printError(os.Stderr, 1, err)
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
	if err == nil && code == 0 {
		return stdout, nil
	}
	detail := cmp.Or(strings.TrimSpace(stderr), strings.TrimSpace(stdout))
	if detail == "" {
		if err != nil {
			detail = err.Error()
		} else {
			detail = fmt.Sprintf("exit %d", code)
		}
	}
	return "", fmt.Errorf("%s: %s", failure, detail)
}

func writeCommandReport(output, stderr io.Writer, data any, escapeHTML bool, code int) int {
	if err := encodeJSON(output, data, "  ", escapeHTML); err != nil {
		return printError(stderr, 1, err)
	}
	return code
}

func copyFile(from, to string, mode os.FileMode, content io.Reader) error {
	if content == nil {
		file, err := os.Open(from)
		if err != nil {
			return err
		}
		defer file.Close()
		content = file
	}
	file, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(file, content)
	return errors.Join(copyErr, file.Close())
}

func sortedKeys[K ~string | ~int, V any](values map[K]V) []K {
	return append([]K{}, slices.Sorted(maps.Keys(values))...)
}

type treeCopy struct {
	preserveMode bool
	replace      string
	content      io.Reader
}

func (c treeCopy) copy(source, target string) error {
	info, err := os.Lstat(source)
	if err != nil {
		return err
	}
	mode := info.Mode()
	switch {
	case mode.IsDir():
		return c.directory(source, target, mode)
	case mode.IsRegular():
		if !c.preserveMode {
			return copyFile(source, target, mode.Perm(), nil)
		}
		var content io.Reader
		if source == c.replace {
			content = c.content
		}
		if err := copyFile(source, target, 0600, content); err != nil {
			return err
		}
		return os.Chmod(target, mode)
	case !c.preserveMode && mode&os.ModeSymlink != 0:
		link, err := os.Readlink(source)
		if err != nil {
			return err
		}
		return os.Symlink(link, target)
	case c.preserveMode:
		return fmt.Errorf("unsupported website entry: %s", source)
	default:
		return fmt.Errorf("unsupported SDK file: %s", source)
	}
}

func (c treeCopy) directory(source, target string, mode os.FileMode) error {
	entries, err := os.ReadDir(source)
	if err != nil {
		return err
	}
	if err := os.Mkdir(target, 0700); err != nil {
		return err
	}
	if !c.preserveMode {
		if err := os.Chmod(target, 0755); err != nil {
			return err
		}
	}
	for _, entry := range entries {
		if err := c.copy(filepath.Join(source, entry.Name()), filepath.Join(target, entry.Name())); err != nil {
			return err
		}
	}
	if c.preserveMode {
		// Keep the destination writable until all descendants have been copied.
		return os.Chmod(target, mode)
	}
	return nil
}

func publishTempFile(temp *os.File, path string, data []byte, sync bool) error {
	defer os.Remove(temp.Name())
	_, err := temp.Write(data)
	if sync {
		err = errors.Join(err, temp.Sync())
	}
	if err := errors.Join(err, temp.Close()); err != nil {
		return err
	}
	return os.Rename(temp.Name(), path)
}

func shellWords(input string) ([]string, error) {
	var words []string
	var word strings.Builder
	var quote rune
	started, escaped := false, false
	for _, r := range input {
		switch {
		case escaped:
			if quote == '"' && r != '"' && r != '\\' {
				word.WriteRune('\\')
			}
			word.WriteRune(r)
			escaped = false
		case r == '\\' && quote != '\'':
			escaped, started = true, true
		case quote != 0:
			if r != quote {
				word.WriteRune(r)
				continue
			}
			quote = 0
		case r == '\'' || r == '"':
			quote, started = r, true
		case unicode.IsSpace(r):
			if started {
				words = append(words, word.String())
				word.Reset()
				started = false
			}
		default:
			started = true
			word.WriteRune(r)
		}
	}
	if escaped || quote != 0 {
		return nil, errors.New("unterminated quote or escape")
	}
	if started {
		words = append(words, word.String())
	}
	return words, nil
}
