package bootstrap

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"path"
	"path/filepath"
	"regexp"
	"slices"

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
