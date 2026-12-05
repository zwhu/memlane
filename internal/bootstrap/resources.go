package bootstrap

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/zwhu/memlane/kit/aiinstaller"
)

// PrepareRuntimeResources stages bundled code and manifests.
func PrepareRuntimeResources(ctx context.Context, root string, assets fs.FS) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return prepareRuntimeResources(ctx, root, assets, false)
}

func prepareRuntimeResources(ctx context.Context, root string, assets fs.FS, locked bool) (string, error) {
	id, data, names, err := readRuntimeAssets(ctx, assets)
	if err != nil {
		return "", err
	}
	destination := filepath.Join(root, "runtime-"+id[:16])
	materialize := func() error { return materializeRuntimeResources(ctx, destination, id, data, names) }
	if locked {
		err = materialize()
	} else if info, statErr := os.Lstat(root); !filepath.IsAbs(root) || statErr != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 ||
		!verifyPreparedRuntimeResourcesData(destination, id, data, names) {
		err = (aiinstaller.Installer{Root: root}).WithLock(materialize)
	}
	if err != nil {
		return "", err
	}
	return destination, nil
}

// bundledRuntimeSHA256 returns the digest used to name bundled runtime generations.
func bundledRuntimeSHA256(assets fs.FS) (string, error) {
	id, _, _, err := readRuntimeAssets(context.Background(), assets)
	return id, err
}

// BundledRuntimeHash returns the short generation hash without materializing assets.
func BundledRuntimeHash(assets fs.FS) (string, error) {
	id, err := bundledRuntimeSHA256(assets)
	if err != nil {
		return "", err
	}
	return id[:16], nil
}

func readRuntimeAssets(ctx context.Context, assets fs.FS) (string, map[string][]byte, []string, error) {
	if assets == nil {
		return "", nil, nil, errors.New("runtime assets missing")
	}
	data := map[string][]byte{}
	err := fs.WalkDir(assets, ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		if strings.HasSuffix(name, ".py") {
			return errors.New("unexpected python runtime asset")
		}
		if !fs.ValidPath(name) || entry.Type()&fs.ModeSymlink != 0 {
			return errors.New("invalid runtime asset")
		}
		b, err := fs.ReadFile(assets, name)
		if err != nil {
			return err
		}
		data[name] = b
		return ctx.Err()
	})
	switch {
	case err != nil:
		return "", nil, nil, err
	case len(data) == 0:
		return "", nil, nil, errors.New("runtime assets missing")
	}
	names := slices.Sorted(maps.Keys(data))
	hash := sha256.New()
	for _, name := range names {
		hash.Write([]byte(name + "\x00"))
		digest := sha256.Sum256(data[name])
		hash.Write(digest[:])
	}
	return hex.EncodeToString(hash.Sum(nil)), data, names, nil
}

const runtimeResourceMarker = ".memlane-runtime.json"

var runtimeWritableDirs = [...]string{".cache", "build", "build/disk-cleanup"}

func materializeRuntimeResources(ctx context.Context, destination, id string, data map[string][]byte, names []string) error {
	identity, _ := json.Marshal(map[string]string{"sha256": id})
	if err := aiinstaller.ClaimComponentRoot(destination, runtimeResourceMarker, identity); err != nil {
		return err
	}
	if err := checkRuntimeResourceTree(destination, data); err != nil {
		return err
	}
	if err := checkResourceFiles(ctx, destination, data, names, true); err != nil {
		return err
	}
	return checkResourceWorkspace(destination, true)
}

func checkResourceFiles(ctx context.Context, destination string, data map[string][]byte, names []string, stage bool) error {
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return err
		}
		target := filepath.Join(destination, filepath.FromSlash(name))
		if stage {
			if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
				return err
			}
		}
		b, err := aiinstaller.PrivateReadBounded(target, 8<<20)
		if stage && errors.Is(err, os.ErrNotExist) {
			err = aiinstaller.AtomicPrivateFile(target, data[name])
		} else if err == nil && !bytes.Equal(b, data[name]) {
			err = errors.New("runtime resource modified: " + path.Base(name))
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func checkResourceWorkspace(destination string, stage bool) error {
	for _, name := range runtimeWritableDirs {
		dir := filepath.Join(destination, name)
		if stage {
			if err := os.Mkdir(dir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
				return err
			}
		}
		if info, err := os.Lstat(dir); err != nil || !info.IsDir() {
			return errors.New("runtime workspace must be an unlinked directory: " + name)
		}
	}
	return nil
}

// verifyPreparedRuntimeResources checks immutable contents without the installation lock.
func verifyPreparedRuntimeResources(destination string, assets fs.FS) bool {
	id, data, names, err := readRuntimeAssets(context.Background(), assets)
	return err == nil && verifyPreparedRuntimeResourcesData(destination, id, data, names)
}

func verifyPreparedRuntimeResourcesData(destination, id string, data map[string][]byte, names []string) bool {
	if filepath.Base(destination) != "runtime-"+id[:16] ||
		checkRuntimeResourceTree(destination, data) != nil || checkResourceWorkspace(destination, false) != nil {
		return false
	}
	identity, _ := json.Marshal(map[string]string{"sha256": id})
	b, err := aiinstaller.PrivateRead(filepath.Join(destination, runtimeResourceMarker))
	return err == nil && bytes.Equal(b, identity) &&
		checkResourceFiles(context.Background(), destination, data, names, false) == nil
}

func checkRuntimeResourceTree(destination string, data map[string][]byte) error {
	// Unexpected files invalidate the resource generation even when every expected file
	// still matches. Reject them before executing anything from this directory.
	return filepath.WalkDir(destination, func(target string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.Type()&fs.ModeSymlink != 0 {
			return errors.New("linked runtime resource retained")
		}
		relative, err := filepath.Rel(destination, target)
		if err != nil {
			return err
		}
		name := filepath.ToSlash(relative)
		// The reused dev resource guard writes only its lock and small receipts
		// here. These directories are for runtime state.
		_, expected := data[name]
		switch {
		case entry.IsDir() && (name == ".cache" || name == "build"):
			return filepath.SkipDir
		case entry.IsDir(), entry.Type().IsRegular() && (expected || name == runtimeResourceMarker):
			return nil
		case !entry.Type().IsRegular():
			return errors.New("runtime resource is not a regular file: " + name)
		default:
			return errors.New("unexpected runtime resource retained: " + name)
		}
	})
}

var runtimeDirPattern = regexp.MustCompile(`^runtime-([0-9a-f]{16})$`)

// RuntimeHashFromDir extracts the generation hash from a managed directory name.
func RuntimeHashFromDir(dir string) (string, bool) {
	match := runtimeDirPattern.FindStringSubmatch(filepath.Base(filepath.Clean(dir)))
	if match == nil {
		return "", false
	}
	return match[1], true
}
