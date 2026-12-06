package officialgraph

import (
	"embed"
	"io/fs"
)

// Dist embeds the built official graph bundle under "dist/".
//
//go:embed dist/*
var Dist embed.FS

// DistFS returns a filesystem rooted at the built official graph bundle.
func DistFS() (fs.FS, error) {
	return fs.Sub(Dist, "dist")
}
