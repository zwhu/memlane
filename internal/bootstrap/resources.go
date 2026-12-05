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
)

type runtimeAssets struct {
	id    string
	files map[string][]byte
	dirs  map[string]bool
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
	stage := func() error { return bundle.check(ctx, destination, true) }
	var err error
	switch info, statErr := os.Lstat(root); {
	case locked:
		err = stage()
	case !filepath.IsAbs(root), statErr != nil, !info.IsDir(), info.Mode().Perm()&0077 != 0, !bundle.verify(ctx, destination):
		err = (installerLock{Root: root}).WithLock(stage)
	}
	if err != nil {
		return "", err
	}
	return destination, nil
}

// BundledRuntimeHash returns the short generation hash without materializing assets.
func BundledRuntimeHash(assets fs.FS) (string, error) {
	bundle, err := readRuntimeAssets(context.Background(), assets)
	if err != nil {
		return "", err
	}
	return bundle.id[:16], nil
}

func readRuntimeAssets(ctx context.Context, assets fs.FS) (runtimeAssets, error) {
	if err := ctx.Err(); err != nil {
		return runtimeAssets{}, err
	}
	if assets == nil {
		return runtimeAssets{}, errors.New("runtime assets missing")
	}
	data := map[string][]byte{}
	dirs := map[string]bool{".": true}

	err := fs.WalkDir(assets, ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if strings.HasSuffix(name, ".py") {
			return errors.New("unexpected python runtime asset")
		}
		if entry.IsDir() {
			return nil
		}
		if !fs.ValidPath(name) || !entry.Type().IsRegular() {
			return errors.New("invalid runtime asset")
		}
		b, err := fs.ReadFile(assets, name)
		if err != nil {
			return err
		}
		data[name] = b
		for parent := path.Dir(name); !dirs[parent]; parent = path.Dir(parent) {
			dirs[parent] = true
		}
		return ctx.Err()
	})
	switch {
	case err != nil:
		return runtimeAssets{}, err
	case len(data) == 0:
		return runtimeAssets{}, errors.New("runtime assets missing")
	}
	hash := sha256.New()
	for _, name := range slices.Sorted(maps.Keys(data)) {
		hash.Write([]byte(name + "\x00"))
		digest := sha256.Sum256(data[name])
		hash.Write(digest[:])
	}
	return runtimeAssets{id: hex.EncodeToString(hash.Sum(nil)), files: data, dirs: dirs}, nil
}

const runtimeResourceMarker = ".memlane-runtime.json"

func (bundle runtimeAssets) verify(ctx context.Context, destination string) bool {
	info, err := os.Lstat(destination)
	return err == nil && info.IsDir() && isPrivate(info) &&
		filepath.Base(destination) == "runtime-"+bundle.id[:16] && bundle.check(ctx, destination, false) == nil
}

func (bundle runtimeAssets) check(ctx context.Context, destination string, stage bool) error {
	identity, _ := json.Marshal(map[string]string{"sha256": bundle.id})
	if stage {
		if err := claimComponentRoot(destination, runtimeResourceMarker, identity); err != nil {
			return err
		}
	} else if marker, err := privateRead(filepath.Join(destination, runtimeResourceMarker)); err != nil || !bytes.Equal(marker, identity) {
		return errors.New("runtime resource identity differs")
	}
	// Inspect the bundle's directories directly. An unknown directory never becomes
	// part of the executable generation, and old private workspace dirs are ignored.
	for dir := range bundle.dirs {
		target := filepath.Join(destination, filepath.FromSlash(dir))
		if err := validateManagedResourcePath(target); err != nil {
			return err
		}
		entries, err := os.ReadDir(target)
		if stage && errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		for _, entry := range entries {
			name := path.Join(dir, entry.Name())
			_, expected := bundle.files[name]
			switch {
			case entry.IsDir() && (bundle.dirs[name] || name == ".cache" || name == "build"):
			case entry.Type().IsRegular() && (name == runtimeResourceMarker || expected):
			default:
				return errors.New("unexpected runtime resource retained: " + name)
			}
		}
	}
	for name, expected := range bundle.files {
		if err := ctx.Err(); err != nil {
			return err
		}
		target := filepath.Join(destination, filepath.FromSlash(name))
		if stage {
			if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
				return err
			}
		}
		actual, err := privateReadBounded(target, 8<<20)
		if stage && errors.Is(err, os.ErrNotExist) {
			err = atomicPrivateFile(target, expected)
		} else if err == nil && !bytes.Equal(actual, expected) {
			err = errors.New("runtime resource modified: " + name)
		}
		if err != nil {
			return err
		}
	}
	return nil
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
