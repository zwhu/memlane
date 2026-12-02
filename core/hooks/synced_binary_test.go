package hooks

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestSyncedHookBinaryCanonicalProfileAndLegacyFallback(t *testing.T) {
	store, profiles := t.TempDir(), t.TempDir()
	realDir, aliasDir := filepath.Join(profiles, "real"), filepath.Join(profiles, "alias")
	if err := os.Mkdir(realDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realDir, aliasDir); err != nil {
		t.Fatal(err)
	}
	// Discovery can identify a profile before its directory exists.
	aliasProfile := filepath.Join(aliasDir, "missing-parent", "profile")
	realProfile := filepath.Join(realDir, "missing-parent", "profile")
	otherProfile := filepath.Join(realDir, "another-profile")
	const legacy = "/opt/legacy"
	const binary = "/opt/custom"
	cache := filepath.Join(store, "cache")
	if err := os.Mkdir(cache, 0o700); err != nil {
		t.Fatal(err)
	}
	writeConfig(t, filepath.Join(cache, "hook-binary.path"), legacy+"\n")
	check := func(host, profile, want string) {
		t.Helper()
		if got := ReadSyncedHookBinary(store, host, profile); got != want {
			t.Errorf("lookup for %s at %s = %q, want %q", host, profile, got, want)
		}
	}
	check("codex", realProfile, legacy)
	check("traex", realProfile, legacy)

	// Exercise a cleaned-key spelling and a corrupt value shared with the legacy cache.
	raw, err := json.Marshal(map[string]map[string]any{
		"codex": {aliasProfile: binary, otherProfile: "/opt/../invalid"},
		"traex": {realProfile: false},
	})
	if err != nil {
		t.Fatal(err)
	}
	writeConfig(t, filepath.Join(cache, "hook-binaries.json"), string(raw))
	check("codex", realProfile, binary)
	check(" Trae_CLI ", realProfile, "")
	check("codex", otherProfile, "")
	check("codex", filepath.Join(profiles, "unregistered"), legacy)
	if got := ResolveHookBinary(store, "codex", otherProfile, " /opt/default "); got != "/opt/default" {
		t.Fatalf("fallback for corrupt target = %q", got)
	}

	macAlias := filepath.Join(aliasDir, "profile")
	const next = "/opt/next"
	if err := RecordSyncedHookBinaries(store, []SyncedHookBinary{
		{Host: "codex", ConfigDir: macAlias, BinaryPath: next},
	}); err != nil {
		t.Fatal(err)
	}
	check("codex", aliasDir+"/./profile", next)
	check("codex", filepath.Join(realDir, "profile"), next)
	check("codex", realProfile, binary)
	check("codex", otherProfile, "")
	check("traex", realProfile, "")
}
