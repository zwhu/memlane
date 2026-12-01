package engine

import (
	"io/fs"

	"github.com/zwhu/memlane"
)

// BootstrapAssets contains the pinned engine and model manifests.
// The official source archive and model snapshots ship beside the executable.
var BootstrapAssets fs.FS = func() fs.FS {
	assets, err := fs.Sub(memlane.RuntimeAssets, "engine")
	if err != nil {
		panic(err)
	}
	return assets
}()
