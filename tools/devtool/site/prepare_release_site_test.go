package site

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const fixtureHTML = "before\n" + noindex + smallLink + "\n" + heroLink + "\n" + releaseStatus + "\nafter\n"
const fixtureDMG = "Memlane-1.2.3-arm64.dmg"

func writeFixture(t *testing.T, path, data string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func readFixture(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func releaseFixture(t *testing.T) (root, assets, output string) {
	t.Helper()
	root = t.TempDir()
	assets = filepath.Join(root, "release")
	output = filepath.Join(root, "output")
	writeFixture(t, filepath.Join(root, "go.mod"), "module test\n", 0644)
	writeFixture(t, filepath.Join(root, "mygo.json"), `{"version":"1.2.3"}`, 0644)
	writeFixture(t, filepath.Join(root, "web", "website", "index.html"), fixtureHTML, 0444)
	writeFixture(t, filepath.Join(root, "web", "website", "static", "nested", "logo.txt"), "logo", 0751)
	writeFixture(t, filepath.Join(assets, fixtureDMG), "package", 0644)
	writeFixture(t, filepath.Join(assets, checksumName), fmt.Sprintf("%x  %s\n", sha256.Sum256([]byte("package")), fixtureDMG), 0644)
	return root, assets, output
}

func assertPrepareResult(t *testing.T, root string, args []string, status int, diagnostic string) {
	t.Helper()
	var stderr bytes.Buffer
	if got := runPrepareReleaseSite(root, args, &stderr); got != status || !strings.Contains(stderr.String(), diagnostic) || (status == 0 && stderr.Len() != 0) {
		t.Fatalf("got exit %d, stderr %q; want exit %d and diagnostic %q", got, stderr.String(), status, diagnostic)
	}
}

func assertStaticCopy(t *testing.T, output string) {
	t.Helper()
	static := filepath.Join(output, "static", "nested", "logo.txt")
	if got := readFixture(t, static); got != "logo" {
		t.Fatalf("static file = %q", got)
	}
	for path, want := range map[string]os.FileMode{
		static: 0751, filepath.Join(output, "index.html"): 0444,
	} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != want {
			t.Errorf("%s mode = %o, want %o", path, got, want)
		}
	}
}

func TestPrepareReleaseSiteIntro(t *testing.T) {
	root, _, output := releaseFixture(t)
	assertPrepareResult(t, root, []string{output}, 0, "")
	if got, want := readFixture(t, filepath.Join(output, "index.html")), strings.Replace(fixtureHTML, noindex, "", 1); got != want {
		t.Fatalf("intro HTML = %q, want %q", got, want)
	}
	assertStaticCopy(t, output)
}

func TestPrepareReleaseSiteRealIntro(t *testing.T) {
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	root := findReleaseSiteRoot(cwd)
	source := filepath.Join(root, "web", "website")
	output := filepath.Join(t.TempDir(), "output")
	assertPrepareResult(t, root, []string{output}, 0, "")
	original := readFixture(t, filepath.Join(source, "index.html"))
	if got, want := readFixture(t, filepath.Join(output, "index.html")), strings.Replace(original, noindex, "", 1); got != want {
		t.Fatal("real intro HTML differs from source after removing noindex")
	}
	staticFiles := 0
	err = filepath.WalkDir(source, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() || path == filepath.Join(source, "index.html") {
			return err
		}
		rel, err := filepath.Rel(source, path)
		if err != nil {
			return err
		}
		staticFiles++
		if readFixture(t, path) != readFixture(t, filepath.Join(output, rel)) {
			t.Errorf("copied static file differs: %s", rel)
		}
		return nil
	})
	if err != nil || staticFiles == 0 {
		t.Fatalf("walked %d static files: %v", staticFiles, err)
	}
}

func TestPrepareReleaseSiteRelease(t *testing.T) {
	for _, tc := range []struct {
		name, repo string
		args       func(string, string) []string
	}{
		{"positional first", "custom-owner/custom.repo", func(output, assets string) []string {
			return []string{output, "--tag", "v1.2.3", "--assets", assets, "--repository", "custom-owner/custom.repo"}
		}},
		{"flags first", "zwhu/memlane", func(output, assets string) []string {
			return []string{"--tag=v1.2.3", "--assets=" + assets, output}
		}},
		{"interleaved", "custom-owner/custom.repo", func(output, assets string) []string {
			return []string{"--tag", "v1.2.3", output, "--repository=custom-owner/custom.repo", "--assets", assets}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, assets, output := releaseFixture(t)
			assertPrepareResult(t, root, tc.args(output, assets), 0, "")
			prefix := "https://github.com/" + tc.repo + "/releases/download/v1.2.3"
			want := fmt.Sprintf(`before
<a class="pill pill-small" href="#download">下载</a>
<a class="pill" href="%s/Memlane-1.2.3-arm64.dmg">下载 macOS 内测版</a>
<p class="release-status"><a class="pill" href="%s/Memlane-1.2.3-arm64.dmg">下载 v1.2.3</a></p>
      <p><a class="text-link" href="%s/SHA256SUMS.txt">SHA256 校验文件</a></p>
after
`, prefix, prefix, prefix)
			if got := readFixture(t, filepath.Join(output, "index.html")); got != want {
				t.Fatalf("release HTML = %q, want %q", got, want)
			}
			assertStaticCopy(t, output)
		})
	}
}

func TestPrepareReleaseSiteErrors(t *testing.T) {
	const pairing = "--tag and --assets must be supplied together"
	const identity = "release tag or GitHub repository does not match the website"
	const placeholder = "expected exactly one website release placeholder"
	for _, tc := range []struct {
		name       string
		args       []string
		diagnostic string
	}{
		{"tag only", []string{"OUTPUT", "--tag", "v1.2.3"}, pairing},
		{"assets only", []string{"--assets", "ASSETS", "OUTPUT"}, pairing},
		{"wrong tag", []string{"OUTPUT", "--tag=v9.9.9", "--assets", "ASSETS"}, identity},
		{"invalid repo", []string{"OUTPUT", "--tag=v1.2.3", "--assets", "ASSETS", "--repository=../bad"}, identity},
		{"no slash", []string{"OUTPUT", "--tag=v1.2.3", "--assets", "ASSETS", "--repository=noslash"}, identity},
		{"missing output", nil, "expected exactly one output path"},
		{"extra output", []string{"OUTPUT", "extra"}, "expected exactly one output path"},
		{"missing flag value", []string{"OUTPUT", "--tag", "--assets"}, "--tag requires a value"},
		{"unknown flag", []string{"OUTPUT", "--unknown"}, "unknown option"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, assets, output := releaseFixture(t)
			args := make([]string, 0, len(tc.args))
			for _, arg := range tc.args {
				switch arg {
				case "OUTPUT":
					arg = output
				case "ASSETS":
					arg = assets
				}
				args = append(args, arg)
			}
			assertPrepareResult(t, root, args, 2, tc.diagnostic)
		})
	}

	for _, tc := range []struct {
		name, html string
	}{
		{"missing placeholder", strings.Replace(fixtureHTML, noindex, "", 1)},
		{"duplicate release placeholder", fixtureHTML + releaseStatus},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, assets, output := releaseFixture(t)
			index := filepath.Join(root, "web", "website", "index.html")
			if err := os.Chmod(index, 0644); err != nil {
				t.Fatal(err)
			}
			writeFixture(t, index, tc.html, 0644)
			assertPrepareResult(t, root, []string{output, "--tag=v1.2.3", "--assets", assets}, 2, placeholder)
		})
	}

	t.Run("checksum mismatch", func(t *testing.T) {
		root, assets, output := releaseFixture(t)
		writeFixture(t, filepath.Join(assets, checksumName), "bad "+fixtureDMG, 0644)
		assertPrepareResult(t, root, []string{output, "--tag=v1.2.3", "--assets", assets}, 2, "SHA256SUMS.txt does not match the arm64 DMG")
	})
	t.Run("existing output", func(t *testing.T) {
		root, _, output := releaseFixture(t)
		sentinel := filepath.Join(output, "index.html")
		writeFixture(t, sentinel, "existing", 0644)
		assertPrepareResult(t, root, []string{output}, 1, "file exists")
		if got := readFixture(t, sentinel); got != "existing" {
			t.Fatalf("existing file was changed to %q", got)
		}
	})
	t.Run("symlink", func(t *testing.T) {
		root, _, output := releaseFixture(t)
		if err := os.Symlink("index.html", filepath.Join(root, "web", "website", "link")); err != nil {
			t.Fatal(err)
		}
		assertPrepareResult(t, root, []string{output}, 1, "unsupported website entry")
	})
}

func TestPrepareReleaseSiteHelp(t *testing.T) {
	for _, flag := range []string{"-h", "--help"} {
		assertPrepareResult(t, "", []string{"output", flag}, 0, "")
	}
}
