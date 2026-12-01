package engine

import (
	"io/fs"

	"github.com/zwhu/memlane"
)

// BootstrapAssets contains the embedded Pi extension and prompt assets.
var BootstrapAssets fs.FS = func() fs.FS {
	assets, err := fs.Sub(memlane.RuntimeAssets, "engine")
	if err != nil {
		panic(err)
	}
	return assets
}()
