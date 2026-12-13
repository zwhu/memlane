package bootstrap

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/zwhu/memlane/internal/runtimeassets"
)

const piExtensionPath = "engine/agents/pi/index.ts"

type runtimeAsset struct {
	name      string
	directory bool
	data      []byte
}

func BundledRuntimeHash(assets fs.FS) (string, error) {
	return bundledRuntimeHash(context.Background(), assets)
}

func bundledRuntimeHash(ctx context.Context, assets fs.FS) (string, error) {
	_, hash, err := readRuntimeBundle(ctx, assets)
	return hash, err
}

func readRuntimeBundle(ctx context.Context, assets fs.FS) ([]runtimeAsset, string, error) {
	if assets == nil {
		assets = runtimeassets.FS
	}
	var bundle []runtimeAsset
	hash := sha256.New()
	// Use a new generation name for the complete tree, alongside existing Pi-only bundles.
	hash.Write([]byte("embedded-runtime-tree\x00"))
	err := fs.WalkDir(assets, ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		asset := runtimeAsset{name: name, directory: entry.IsDir()}
		if asset.directory {
			hash.Write([]byte(name + "/\x00"))
		} else {
			if !entry.Type().IsRegular() || path.Ext(name) == ".py" {
				return fmt.Errorf("unexpected runtime asset: %s", name)
			}
			asset.data, err = fs.ReadFile(assets, name)
			if err != nil {
				return err
			}
			hash.Write([]byte(name + "\x00"))
			digest := sha256.Sum256(asset.data)
			hash.Write(digest[:])
		}
		bundle = append(bundle, asset)
		return nil
	})
	if err != nil {
		return nil, "", err
	}
	if !slices.ContainsFunc(bundle, func(asset runtimeAsset) bool {
		return asset.name == piExtensionPath && !asset.directory
	}) {
		return nil, "", &fs.PathError{Op: "read", Path: piExtensionPath, Err: fs.ErrNotExist}
	}
	return bundle, hex.EncodeToString(hash.Sum(nil)[:8]), nil
}

var runtimeDirPattern = regexp.MustCompile("^runtime-([0-9a-f]{16})$")

func RuntimeHashFromDir(dir string) (string, bool) {
	match := runtimeDirPattern.FindStringSubmatch(filepath.Base(filepath.Clean(dir)))
	if match == nil {
		return "", false
	}
	return match[1], true
}

// FileSHA256 streams the file at path and returns its lowercase hex SHA-256 digest.
func FileSHA256(filePath string) (string, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

var (
	currentExeOnce sync.Once
	currentExePath string
	currentExeHash string
	currentExeErr  error
)

func loadCurrentExecutableIdentity() {
	currentExeOnce.Do(func() {
		exe, err := os.Executable()
		if err != nil {
			currentExeErr = err
			return
		}
		resolved, err := filepath.EvalSymlinks(exe)
		if err != nil {
			resolved = filepath.Clean(exe)
		}
		hash, err := FileSHA256(resolved)
		if err != nil {
			currentExePath = resolved
			currentExeErr = err
			return
		}
		currentExePath, currentExeHash = resolved, hash
	})
}

// CurrentExecutablePath returns the resolved real path of the running executable.
func CurrentExecutablePath() (string, error) {
	loadCurrentExecutableIdentity()
	return currentExePath, currentExeErr
}

// CurrentExecutableHash returns the cached SHA-256 hex digest of the running executable.
func CurrentExecutableHash() (string, error) {
	loadCurrentExecutableIdentity()
	return currentExeHash, currentExeErr
}

// isBuildArtifactExecutable reports whether executable is a transient go-build compiler artifact.
func isBuildArtifactExecutable(executable string) bool {
	cleaned := filepath.Clean(executable)
	for part := range strings.SplitSeq(cleaned, string(filepath.Separator)) {
		if strings.HasPrefix(part, "go-build") {
			return true
		}
	}
	return false
}

// IsEphemeralExecutable reports whether executable resides in a temporary or go-build directory.
func IsEphemeralExecutable(executable string) bool {
	cleaned := filepath.Clean(executable)
	for part := range strings.SplitSeq(cleaned, string(filepath.Separator)) {
		if strings.HasPrefix(part, "go-build") || strings.HasPrefix(part, "memlane-task-") {
			return true
		}
	}
	tmp := filepath.Clean(os.TempDir())
	if tmp != "" && strings.HasPrefix(cleaned, tmp+string(filepath.Separator)) {
		return true
	}
	resolvedTmp, tmpErr := filepath.EvalSymlinks(tmp)
	resolvedExe, exeErr := filepath.EvalSymlinks(cleaned)
	return tmpErr == nil && exeErr == nil &&
		strings.HasPrefix(filepath.Clean(resolvedExe), filepath.Clean(resolvedTmp)+string(filepath.Separator))
}

// isAppBundleExecutable reports whether path has the macOS .app/Contents/MacOS/<bin> layout.
func isAppBundleExecutable(executable string) bool {
	if !filepath.IsAbs(executable) {
		return false
	}
	cleaned := filepath.Clean(executable)
	macos := filepath.Dir(cleaned)
	contents := filepath.Dir(macos)
	bundle := filepath.Dir(contents)
	return filepath.Base(macos) == "MacOS" &&
		filepath.Base(contents) == "Contents" &&
		strings.HasSuffix(filepath.Base(bundle), ".app")
}

// IsManagedAppBundleExecutable reports whether executable is a non-ephemeral macOS .app bundle binary.
func IsManagedAppBundleExecutable(executable string) bool {
	return isAppBundleExecutable(executable) && !IsEphemeralExecutable(executable)
}

// IsManagedAppBundleForConfig reports whether executable is a managed macOS .app bundle binary
// eligible to manage configPath. Non-ephemeral bundles always qualify; bundles inside os.TempDir()
// qualify only when configPath also resides in os.TempDir() (excluding go-build/memlane-task artifacts),
// preventing ephemeral test bundles from disturbing host production instances.
func IsManagedAppBundleForConfig(executable, configPath string) bool {
	if !isAppBundleExecutable(executable) || isBuildArtifactExecutable(executable) {
		return false
	}
	if !IsEphemeralExecutable(executable) {
		return true
	}
	return strings.TrimSpace(configPath) != "" && IsEphemeralExecutable(configPath)
}

// AppBundleRootFromExecutable returns the enclosing *.app directory if executable is inside Contents/MacOS.
func AppBundleRootFromExecutable(executable string) (string, bool) {
	if !isAppBundleExecutable(executable) {
		return "", false
	}
	return filepath.Dir(filepath.Dir(filepath.Dir(filepath.Clean(executable)))), true
}
