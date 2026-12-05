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

type runtimeAssets struct {
	id    string
	files map[string][]byte
	names []string
}

// PrepareRuntimeResources stages bundled code and manifests.
func PrepareRuntimeResources(ctx context.Context, root string, assets fs.FS) (string, error) {
	return prepareRuntimeResources(ctx, root, assets, false)
}

func prepareRuntimeResources(ctx context.Context, root string, assets fs.FS, locked bool) (string, error) {
	bundle, err := readRuntimeAssets(ctx, assets)
	if err != nil {
		return "", err
	}
	return bundle.prepare(ctx, root, locked)
}

func (bundle runtimeAssets) prepare(ctx context.Context, root string, locked bool) (string, error) {
	destination := filepath.Join(root, "runtime-"+bundle.id[:16])
	stage := func() error { return bundle.materialize(ctx, destination) }
	var err error
	switch info, statErr := os.Lstat(root); {
	case locked:
		err = stage()
	case !filepath.IsAbs(root), statErr != nil, !info.IsDir(), info.Mode().Perm()&0077 != 0, !bundle.verify(ctx, destination):
		err = (aiinstaller.Installer{Root: root}).WithLock(stage)
	}
	if err != nil {
		return "", err
	}
	return destination, nil
}

func bundledRuntimeSHA256(assets fs.FS) (string, error) {
	bundle, err := readRuntimeAssets(context.Background(), assets)
	return bundle.id, err
}

// BundledRuntimeHash returns the short generation hash without materializing assets.
func BundledRuntimeHash(assets fs.FS) (string, error) {
	id, err := bundledRuntimeSHA256(assets)
	if err != nil {
		return "", err
	}
	return id[:16], nil
}

func readRuntimeAssets(ctx context.Context, assets fs.FS) (runtimeAssets, error) {
	if err := ctx.Err(); err != nil {
		return runtimeAssets{}, err
	}
	if assets == nil {
		return runtimeAssets{}, errors.New("runtime assets missing")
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
		return runtimeAssets{}, err
	case len(data) == 0:
		return runtimeAssets{}, errors.New("runtime assets missing")
	}
	names := slices.Sorted(maps.Keys(data))
	hash := sha256.New()
	for _, name := range names {
		hash.Write([]byte(name + "\x00"))
		digest := sha256.Sum256(data[name])
		hash.Write(digest[:])
	}
	return runtimeAssets{id: hex.EncodeToString(hash.Sum(nil)), files: data, names: names}, nil
}

const runtimeResourceMarker = ".memlane-runtime.json"

var runtimeWritableDirs = [...]string{".cache", "build", "build/disk-cleanup"}

func (bundle runtimeAssets) materialize(ctx context.Context, destination string) error {
	if err := aiinstaller.ClaimComponentRoot(destination, runtimeResourceMarker, bundle.marker()); err != nil {
		return err
	}
	if err := checkRuntimeResourceTree(destination, bundle.files); err != nil {
		return err
	}
	if err := bundle.checkFiles(ctx, destination, true); err != nil {
		return err
	}
	return checkResourceWorkspace(destination, true)
}

func (bundle runtimeAssets) checkFiles(ctx context.Context, destination string, stage bool) error {
	for _, name := range bundle.names {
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
			err = aiinstaller.AtomicPrivateFile(target, bundle.files[name])
		} else if err == nil && !bytes.Equal(b, bundle.files[name]) {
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

func verifyPreparedRuntimeResources(destination string, assets fs.FS) bool {
	ctx := context.Background()
	bundle, err := readRuntimeAssets(ctx, assets)
	return err == nil && bundle.verify(ctx, destination)
}

func (bundle runtimeAssets) marker() []byte {
	identity, _ := json.Marshal(map[string]string{"sha256": bundle.id})
	return identity
}

func (bundle runtimeAssets) verify(ctx context.Context, destination string) bool {
	if filepath.Base(destination) != "runtime-"+bundle.id[:16] ||
		checkRuntimeResourceTree(destination, bundle.files) != nil || checkResourceWorkspace(destination, false) != nil {
		return false
	}
	marker, err := aiinstaller.PrivateRead(filepath.Join(destination, runtimeResourceMarker))
	return err == nil && bytes.Equal(marker, bundle.marker()) && bundle.checkFiles(ctx, destination, false) == nil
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
