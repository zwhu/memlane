package bootstrap

import (
	"bytes"
	"errors"
	"github.com/zwhu/memlane/kit/aiinstaller"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"testing/fstest"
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

func privateTestRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	requireNoError(t, err)
	return root
}

func requireNoError(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func readTestFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	requireNoError(t, err)
	return data
}

func mustLoadRuntimeConfig(t *testing.T, path string) firstRuntimeConfig {
	t.Helper()
	config, err := loadFirstRuntimeConfig(path)
	requireNoError(t, err)
	return config
}

func requireTest(t *testing.T, ok bool, detail ...any) {
	t.Helper()
	if !ok {
		t.Fatal(detail...)
	}
}

func requireTestf(t *testing.T, ok bool, format string, detail ...any) {
	t.Helper()
	if !ok {
		t.Fatalf(format, detail...)
	}
}

func testRuntimeAssets(prompt string) fstest.MapFS {
	return fstest.MapFS{"engine/prompts/runtime.txt": {Data: []byte(prompt)}}
}

func withInstallationLock(t *testing.T, installer aiinstaller.Installer, check func()) {
	t.Helper()
	requireNoError(t, installer.WithLock(func() error { check(); return nil }))
}

func requireEqual[T comparable](t *testing.T, got, want T) {
	t.Helper()
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func requireErrorIs(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("got %v, want %v", err, want)
	}
}

func requireMissing(t *testing.T, path string) {
	t.Helper()
	_, err := os.Lstat(path)
	requireErrorIs(t, err, os.ErrNotExist)
}

func requireFileContent(t *testing.T, path string, want []byte) {
	t.Helper()
	if got := readTestFile(t, path); !bytes.Equal(got, want) {
		t.Fatalf("%s contents = %q, want %q", path, got, want)
	}
}

func writeTestText(t *testing.T, path, content string) {
	t.Helper()
	requireNoError(t, os.WriteFile(path, []byte(content), 0600))
}
