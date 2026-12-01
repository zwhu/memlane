package memlane

import "embed"

// RuntimeAssets ships Pi integration, prompts, and the official graph bundle.
//
//go:embed engine/agents/pi/*.ts engine/agents/pi/LICENSE.pi-cognee engine/prompts/* web/official-graph/dist/*
var RuntimeAssets embed.FS

// AppIconPNG supplies the macOS application icon for staged dev app bundles.
//
//go:embed assets/branding/memlane-icon.png
var AppIconPNG []byte
