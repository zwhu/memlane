package aiinstaller

import (
	"archive/zip"
	"bytes"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestDiagnosticsUseCallerBrand(t *testing.T) {
	brand := AppBrand{Name: "AcmeTool", ExecutablePath: "/opt/acme/bin/acme"}
	if b := brand.Normalize(); b.UserAgent != "AIInstaller/1.0" || !slices.Equal(b.DoctorArgs, []string{"doctor", "--json"}) {
		t.Fatalf("defaults = %+v", b)
	}
	input := DiagnosticInput{Error: "token=stored-secret\nHTTPS_PROXY=http://proxy-password@private-proxy.test:2021\n/Users/build-user/tool"}
	report, prompt, err := Diagnostics(brand, input)
	if err != nil || !strings.Contains(prompt, brand.ExecutablePath+" doctor --json") || !strings.Contains(prompt, brand.Name) {
		t.Fatalf("diagnostics = %s, %v", prompt, err)
	}
	data, err := DiagnosticArchive(brand, input)
	must(t, err)
	z, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	must(t, err)
	readme, err := z.Open("README.txt")
	must(t, err)
	defer readme.Close()
	doc, err := io.ReadAll(readme)
	if err != nil || !bytes.Contains(doc, []byte(brand.Name)) {
		t.Fatalf("README = %s, %v", doc, err)
	}
	for _, secret := range []string{"stored-secret", "proxy-password", "private-proxy.test", "build-user", "Mem" + "lane"} {
		for _, output := range []string{report, prompt, string(doc)} {
			if strings.Contains(output, secret) {
				t.Fatalf("unexpected text in output: %q", secret)
			}
		}
	}
}

const componentMarker = ".component-owner.json"

var componentIdentity = []byte(`{"id":"tool","version":"1.0"}`)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestClaimComponentRoot(t *testing.T) {
	dest := filepath.Join(installerRoot(t), "nested", "component")
	marker := filepath.Join(dest, componentMarker)
	payload := filepath.Join(dest, "payload.txt")
	for _, reentry := range []bool{false, true} {
		must(t, ClaimComponentRoot(dest, componentMarker, componentIdentity))
		for path, mode := range map[string]os.FileMode{dest: os.ModeDir | 0700, marker: 0600} {
			info, err := os.Lstat(path)
			if err != nil || info.Mode() != mode {
				t.Fatalf("%s info=%v err=%v, want mode %v", path, info, err, mode)
			}
		}
		assertFile(t, marker, componentIdentity)
		if reentry {
			assertFile(t, payload, []byte("keep"))
		} else {
			must(t, os.WriteFile(payload, []byte("keep"), 0600))
		}
	}
}

func TestClaimComponentRootRefusals(t *testing.T) {
	for _, scenario := range []string{
		"no marker", "wrong marker", "regular file", "public directory", "public marker",
		"marker symlink", "relative", "ancestor symlink", "target symlink",
	} {
		t.Run(scenario, func(t *testing.T) {
			base := installerRoot(t)
			dest := filepath.Join(base, "component")
			marker := filepath.Join(dest, componentMarker)
			var retained string
			var content []byte
			var paths []string

			switch scenario {
			case "relative":
				paths = []string{"relative/component"}
			case "regular file":
				must(t, os.WriteFile(dest, []byte("file"), 0600))
			case "ancestor symlink", "target symlink":
				real := filepath.Join(base, "real")
				must(t, os.Mkdir(real, 0700))
				must(t, os.Symlink(real, dest))
				if scenario == "ancestor symlink" {
					paths = []string{filepath.Join(dest, "child")}
				} else {
					must(t, os.WriteFile(filepath.Join(real, componentMarker), componentIdentity, 0600))
					paths = []string{dest, dest + string(filepath.Separator)}
				}
			default:
				must(t, os.Mkdir(dest, 0700))
				switch scenario {
				case "no marker":
					retained, content = filepath.Join(dest, "user.txt"), []byte("retain")
					must(t, os.WriteFile(retained, content, 0600))
				case "wrong marker":
					retained, content = marker, []byte(`{"id":"tool","version":"0.9"}`)
					must(t, os.WriteFile(marker, content, 0600))
				case "public directory":
					must(t, os.WriteFile(marker, componentIdentity, 0600))
					must(t, os.Chmod(dest, 0755))
				case "public marker":
					must(t, os.WriteFile(marker, componentIdentity, 0600))
					must(t, os.Chmod(marker, 0644))
				case "marker symlink":
					real := filepath.Join(base, "real-marker.json")
					must(t, os.WriteFile(real, componentIdentity, 0600))
					must(t, os.Symlink(real, marker))
				}
			}
			if paths == nil {
				paths = []string{dest}
			}
			for _, path := range paths {
				if err := ClaimComponentRoot(path, componentMarker, componentIdentity); err == nil {
					t.Fatalf("accepted %q", path)
				}
			}
			if retained != "" {
				assertFile(t, retained, content)
			}
			if scenario == "no marker" {
				if entries, err := os.ReadDir(dest); err != nil || len(entries) != 1 || entries[0].Name() != "user.txt" {
					t.Fatalf("unowned directory modified: %v, %v", entries, err)
				}
			}
		})
	}
}

func assertFile(t *testing.T, path string, want []byte) {
	t.Helper()
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, want) {
		t.Fatalf("%s = %q, %v; want %q", path, got, err, want)
	}
}

func installerRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	must(t, err)
	return root
}
