package pi

import "embed"

// Assets contains the Pi extension and the license distributed with it.
//
//go:embed index.ts tools.ts LICENSE.pi-cognee
var Assets embed.FS
