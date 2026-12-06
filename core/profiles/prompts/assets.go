package prompts

import "embed"

// Assets embeds the built-in user profile export prompt.
//
//go:embed user-profile-export.md
var Assets embed.FS
