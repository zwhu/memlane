package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"unicode"
	"unicode/utf8"
)

const sdkManifestPath = "scripts/patches/mygo-antialiased.json"

type sdkPatch struct {
	SHA256       string
	Replacements []struct{ Old, New string }
}

type sdkManifest struct {
	Module, Version string
	Files           map[string]sdkPatch
}

func writeChanged(path string, data []byte) error {
	current, err := os.ReadFile(path)
	if err == nil && bytes.Equal(current, data) {
		return nil
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	temp, err := os.CreateTemp(dir, ".write-*")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	_, writeErr := temp.Write(data)
	if err := errors.Join(writeErr, temp.Close()); err != nil {
		return err
	}
	return os.Rename(temp.Name(), path)
}

func copySDK(source, target string) error {
	return filepath.WalkDir(source, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(source, path)
		if err != nil {
			return err
		}
		dest := filepath.Join(target, rel)
		if entry.IsDir() {
			if err := os.Mkdir(dest, 0755); err != nil {
				return err
			}
			return os.Chmod(dest, 0755)
		}
		if entry.Type()&os.ModeSymlink != 0 {
			link, err := os.Readlink(path)
			if err != nil {
				return err
			}
			return os.Symlink(link, dest)
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("unsupported SDK file: %s", rel)
		}
		in, err := os.Open(path)
		if err != nil {
			return err
		}
		defer in.Close()
		out, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, info.Mode().Perm())
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(out, in)
		return errors.Join(copyErr, out.Close())
	})
}

func prepareMyGoSDK(root, manifestPath string) (string, error) {
	root, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	manifestBytes, err := os.ReadFile(manifestPath)
	if err != nil {
		return "", err
	}
	var manifest sdkManifest
	if err := json.Unmarshal(manifestBytes, &manifest); err != nil {
		return "", err
	}
	if !filepath.IsLocal(manifest.Module) || manifest.Module == "." ||
		!filepath.IsLocal(manifest.Version) || manifest.Version == "." || filepath.Base(manifest.Version) != manifest.Version || len(manifest.Files) == 0 {
		return "", errors.New("invalid pinned MyGo SDK manifest")
	}
	projectMod, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		return "", err
	}
	requirement := regexp.MustCompile(`(?m)^[ \t]*(?:require[ \t]+)?` + regexp.QuoteMeta(manifest.Module) +
		`[ \t]+` + regexp.QuoteMeta(manifest.Version) + `(?:\s|$)`)
	if !requirement.Match(projectMod) {
		return "", errors.New("Project MyGo version changed; review the pinned SDK patch before building")
	}
	sdk := filepath.Join(root, ".local/gopath/pkg/mod", manifest.Module+"@"+manifest.Version)
	sdkDir := filepath.Join(root, ".local/mygo-sdk")
	hash := fmt.Sprintf("%x", sha256.Sum256(manifestBytes))
	name := manifest.Version + "-" + hash[:12]
	target := filepath.Join(sdkDir, name)
	patched := make(map[string][]byte, len(manifest.Files)+1)
	for name, patch := range manifest.Files {
		if !filepath.IsLocal(name) || filepath.Clean(name) != name || name == "." || name == ".prepared" {
			return "", fmt.Errorf("invalid MyGo overlay path: %s", name)
		}
		source := filepath.Join(sdk, name)
		info, err := os.Stat(source)
		if errors.Is(err, os.ErrNotExist) || (err == nil && !info.Mode().IsRegular()) {
			return "", errors.New("MyGo SDK missing; run the documented bootstrap first")
		}
		if err != nil {
			return "", err
		}
		data, err := os.ReadFile(source)
		if err != nil {
			return "", err
		}
		if fmt.Sprintf("%x", sha256.Sum256(data)) != patch.SHA256 || !utf8.Valid(data) {
			return "", fmt.Errorf("MyGo overlay input changed: %s; review the pinned patch before building", name)
		}
		for _, change := range patch.Replacements {
			if change.Old == "" || bytes.Count(data, []byte(change.Old)) != 1 {
				return "", fmt.Errorf("MyGo overlay context is not unique: %s", name)
			}
			data = bytes.Replace(data, []byte(change.Old), []byte(change.New), 1)
		}
		patched[name] = data
	}
	patched[".prepared"] = manifestBytes
	projectSum, err := os.ReadFile(filepath.Join(root, "go.sum"))
	if err != nil {
		return "", err
	}
	lock, err := lockExclusive(filepath.Join(sdkDir, ".prepare.lock"))
	if err != nil {
		return "", err
	}
	defer lock.Close()
	if _, err := os.Lstat(target); errors.Is(err, os.ErrNotExist) {
		staging, err := os.MkdirTemp(sdkDir, ".prepare-")
		if err != nil {
			return "", err
		}
		defer os.RemoveAll(staging)
		staged := filepath.Join(staging, "sdk")
		if err := copySDK(sdk, staged); err != nil {
			return "", err
		}
		for path, data := range patched {
			dest := filepath.Join(staged, path)
			// Never follow a module-cache symlink while applying the patch.
			if !pathContains(canonicalPath(staged), canonicalPath(dest)) {
				return "", fmt.Errorf("MyGo overlay path escapes private SDK: %s", path)
			}
			if err := writeChanged(dest, data); err != nil {
				return "", err
			}
		}
		if err := os.Rename(staged, target); err != nil {
			return "", err
		}
	} else if err != nil {
		return "", err
	}
	if _, err := os.Lstat(filepath.Join(target, ".prepared")); errors.Is(err, os.ErrNotExist) {
		return "", errors.New("Incomplete private MyGo SDK; preserve it and inspect before cleanup")
	}
	for path, expected := range patched {
		file := filepath.Join(target, path)
		info, statErr := os.Lstat(file)
		if statErr != nil || !info.Mode().IsRegular() || !pathContains(canonicalPath(target), canonicalPath(file)) {
			return "", errors.New("Private MyGo SDK changed after preparation; do not build an unverified copy")
		}
		actual, err := os.ReadFile(file)
		if err != nil || !bytes.Equal(actual, expected) {
			return "", errors.New("Private MyGo SDK changed after preparation; do not build an unverified copy")
		}
	}
	modfile := filepath.Join(sdkDir, "project-"+name+".mod")
	replacement, _ := json.Marshal(canonicalPath(target))
	body := fmt.Appendf(projectMod, "\nreplace %s => %s\n", manifest.Module, replacement)
	if err := writeChanged(modfile, body); err != nil {
		return "", err
	}
	if err := writeChanged(strings.TrimSuffix(modfile, ".mod")+".sum", projectSum); err != nil {
		return "", err
	}
	return modfile, nil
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
			if r == quote {
				quote = 0
			} else {
				word.WriteRune(r)
			}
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

func withPatchedSDK(env []string, root, manifestPath string) ([]string, error) {
	raw := envValue(env, "GOFLAGS")
	flags, err := shellWords(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid GOFLAGS: %w", err)
	}
	modfile, err := prepareMyGoSDK(root, manifestPath)
	if err != nil {
		return nil, err
	}
	expected := "-modfile=" + modfile
	present := false
	for _, flag := range flags {
		if flag == "-modfile" || (strings.HasPrefix(flag, "-modfile=") && flag != expected) {
			return nil, errors.New("An unrelated Go modfile is active; preserve it and resolve the build configuration explicitly")
		}
		present = present || flag == expected
	}
	if present {
		return env, nil
	}
	// The Go tool accepts single or double quotes around a complete flag.
	if strings.ContainsAny(expected, " \t\r\n'\042") {
		switch {
		case !strings.ContainsRune(expected, '\''):
			expected = "'" + expected + "'"
		case !strings.ContainsRune(expected, '"'):
			expected = "\"" + expected + "\""
		default:
			return nil, errors.New("MyGo modfile path cannot be quoted in GOFLAGS")
		}
	}
	return setEnv(env, "GOFLAGS", strings.TrimSpace(raw+" "+expected)), nil
}

func runMyGoSDK(args []string) int {
	if len(args) < 2 || args[0] != "--exec" {
		fmt.Fprintln(os.Stderr, "usage: devtool mygo-sdk --exec GO [arguments...]")
		return 2
	}
	root, err := repoRoot()
	if err == nil {
		var env []string
		env, err = withPatchedSDK(os.Environ(), root, filepath.Join(root, sdkManifestPath))
		if err == nil {
			var bin string
			bin, err = exec.LookPath(args[1])
			if err == nil {
				err = syscall.Exec(bin, args[1:], env)
			}
		}
	}
	fmt.Fprintln(os.Stderr, err)
	return 1
}

func runGoExec(args []string) int {
	args = stripSeparator(args)
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: devtool go-exec GO [arguments...]")
		return 2
	}
	root, err := repoRoot()
	if err == nil {
		var env []string
		env, err = withPatchedSDK(os.Environ(), root, filepath.Join(root, sdkManifestPath))
		if err == nil {
			return newTaskRunner(root).run(args, env)
		}
	}
	fmt.Fprintln(os.Stderr, err)
	return 1
}
