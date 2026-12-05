package bootstrap

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

func PrepareRuntimeResources(ctx context.Context, root string, assets fs.FS) (string, error) {
	return prepareRuntimeResources(ctx, root, assets, false)
}

func prepareRuntimeResources(ctx context.Context, root string, assets fs.FS, locked bool) (string, error) {
	bundle, hash, err := readRuntimeBundle(ctx, assets)
	if err != nil {
		return "", err
	}
	destination := filepath.Join(root, "runtime-"+hash)
	syncBundle := func(write bool) (missing bool, err error) {
		if err := validateManagedResourcePath(root); err != nil {
			return false, err
		}
		err = syncRuntimeAsset(root, runtimeAsset{directory: true}, write)
		if errors.Is(err, os.ErrNotExist) && !write {
			return true, nil
		}
		if err != nil {
			return false, err
		}
		for _, asset := range bundle {
			if err := ctx.Err(); err != nil {
				return false, err
			}
			path := filepath.Join(destination, asset.name)
			if err := syncRuntimeAsset(path, asset, write); errors.Is(err, os.ErrNotExist) && !write {
				missing = true
			} else if err != nil {
				return false, err
			}
		}
		return missing, nil
	}
	missing, err := syncBundle(false)
	if err != nil {
		return "", err
	}
	if !missing {
		return destination, nil
	}
	stage := func() error {
		_, err := syncBundle(true)
		return err
	}
	if locked {
		err = stage()
	} else {
		err = (installerLock{Root: root}).WithLock(stage)
	}
	if err != nil {
		return "", err
	}
	return destination, nil
}

func syncRuntimeAsset(path string, asset runtimeAsset, write bool) error {
	if asset.directory {
		if write {
			return preparePrivateDir(path)
		}
		info, err := os.Lstat(path)
		if err == nil && (!info.IsDir() || !isPrivate(info)) {
			err = fmt.Errorf("runtime resource directory must be private: %q", path)
		}
		return err
	}
	actual, err := privateReadBounded(path, int64(len(asset.data)))
	if errors.Is(err, os.ErrNotExist) && write {
		return atomicPrivateFile(path, asset.data)
	}
	if err == nil && !bytes.Equal(actual, asset.data) {
		err = fmt.Errorf("runtime asset modified: %s", asset.name)
	}
	return err
}
