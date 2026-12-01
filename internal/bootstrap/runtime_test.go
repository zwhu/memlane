package bootstrap

import (
	"path/filepath"
	"slices"
	"testing"
)

func TestFirstRuntimeLauncherEnvUsesNativeSettings(t *testing.T) {
	home := t.TempDir()
	t.Setenv("PATH", "/usr/bin:/bin")
	t.Setenv("PYTHONDONTWRITEBYTECODE", "1")
	t.Setenv("MEMLANE_RUNTIME_RESOURCES", "/legacy/resources")

	want := []string{
		"HOME=" + home,
		"PATH=" + filepath.Join(home, ".local/bin") + ":/usr/bin:/bin",
		"LANG=en_US.UTF-8",
	}
	if got := firstRuntimeLauncherEnv(home); !slices.Equal(got, want) {
		t.Fatalf("launcher environment = %v, want %v", got, want)
	}
}
