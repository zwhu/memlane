package branding

import _ "embed"

// AppIconPNG supplies the macOS application icon for staged dev app bundles.
//
//go:embed memlane-icon.png
var AppIconPNG []byte
