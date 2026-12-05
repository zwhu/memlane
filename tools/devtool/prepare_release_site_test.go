package main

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
const siteIndex = "web/website/index.html"
const siteLogo = "static/nested/logo.txt"
const fixtureDMG = "Memlane-1.2.3-arm64.dmg"

func writeFixture(t *testing.T, path, data string, mode os.FileMode) {
	t.Helper()
	putTest(t, path, data)
	must(t, os.Chmod(path, mode))
}

func releaseFixture(t *testing.T) (root, assets, output string) {
	t.Helper()
	root = t.TempDir()
	assets = filepath.Join(root, "release")
	output = filepath.Join(root, "output")
	putFiles(t, root, map[string]string{
		"go.mod": "module test\n", "mygo.json": `{"version":"1.2.3"}`,
		"release/" + fixtureDMG: "package", "release/" + checksumName: fmt.Sprintf("%x  %s\n", sha256.Sum256([]byte("package")), fixtureDMG),
	})
	writeFixture(t, filepath.Join(root, siteIndex), fixtureHTML, 0444)
	writeFixture(t, filepath.Join(root, "web/website", siteLogo), "logo", 0751)
	return root, assets, output
}

func assertPrepareResult(t *testing.T, root string, args []string, status int, diagnostic string) {
	t.Helper()
	var stderr bytes.Buffer
	if got := runPrepareReleaseSite(root, args, &stderr); got != status || !strings.Contains(stderr.String(), diagnostic) || (status == 0 && stderr.Len() != 0) {
		t.Fatalf("got exit %d, stderr %q; want exit %d and diagnostic %q", got, stderr.String(), status, diagnostic)
	}
}

func TestPrepareReleaseSiteRealIntro(t *testing.T) {
	root := findReleaseRoot(true, false)
	source := filepath.Join(root, "web", "website")
	output := filepath.Join(t.TempDir(), "output")
	assertPrepareResult(t, root, []string{output}, 0, "")
	original := readTest(t, filepath.Join(source, "index.html"))
	requireEqual(t, readTest(t, filepath.Join(output, "index.html")), strings.Replace(original, noindex, "", 1))
	staticFiles := 0
	err := filepath.WalkDir(source, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() || path == filepath.Join(source, "index.html") {
			return err
		}
		rel := result(filepath.Rel(source, path)).must(t)
		staticFiles++
		expect(t, readTest(t, path) == readTest(t, filepath.Join(output, rel)), "copied static file differs: %s", rel)
		return nil
	})
	must(t, err)
	require(t, staticFiles > 0, "no static files checked")
}

func TestPrepareReleaseSiteOutput(t *testing.T) {
	for _, tc := range []struct{ name, repo, flags string }{
		{"intro", "", "OUTPUT"},
		{"positional first", "custom-owner/custom.repo", "OUTPUT --tag v1.2.3 --assets ASSETS --repository custom-owner/custom.repo"},
		{"flags first", "zwhu/memlane", "--tag=v1.2.3 --assets=ASSETS OUTPUT"},
		{"interleaved", "custom-owner/custom.repo", "--tag v1.2.3 OUTPUT --repository=custom-owner/custom.repo --assets ASSETS"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, assets, output := releaseFixture(t)
			assertPrepareResult(t, root, siteArgs(tc.flags, output, assets), 0, "")
			want := strings.Replace(fixtureHTML, noindex, "", 1)
			if tc.repo != "" {
				want = fmt.Sprintf(`before
<a class="pill pill-small" href="#download">下载</a>
<a class="pill" href="%[1]s/Memlane-1.2.3-arm64.dmg">下载 macOS 内测版</a>
<p class="release-status"><a class="pill" href="%[1]s/Memlane-1.2.3-arm64.dmg">下载 v1.2.3</a></p>
      <p><a class="text-link" href="%[1]s/SHA256SUMS.txt">SHA256 校验文件</a></p>
after
`, "https://github.com/"+tc.repo+"/releases/download/v1.2.3")
			}
			index, logo := filepath.Join(output, "index.html"), filepath.Join(output, siteLogo)
			requireEqual(t, readTest(t, index), want)
			requireEqual(t, readTest(t, logo), "logo")
			for path, mode := range map[string]os.FileMode{index: 0444, logo: 0751} {
				requireEqual(t, result(os.Stat(path)).must(t).Mode().Perm(), mode)
			}
		})
	}
}

func TestPrepareReleaseSiteErrors(t *testing.T) {
	const pairing = "--tag and --assets must be supplied together"
	const identity = "release tag or GitHub repository does not match the website"
	const placeholder = "expected exactly one website release placeholder"
	const release = "OUTPUT --tag=v1.2.3 --assets ASSETS"
	for _, tc := range []struct {
		name, flags, diagnostic string
		status                  int
		path, content           string
	}{
		{"tag only", "OUTPUT --tag v1.2.3", pairing, 2, "", ""},
		{"assets only", "--assets ASSETS OUTPUT", pairing, 2, "", ""},
		{"wrong tag", "OUTPUT --tag=v9.9.9 --assets ASSETS", identity, 2, "", ""},
		{"invalid repo", release + " --repository=../bad", identity, 2, "", ""},
		{"no slash", release + " --repository=noslash", identity, 2, "", ""},
		{"missing output", "", "expected exactly one output path", 2, "", ""},
		{"extra output", "OUTPUT extra", "expected exactly one output path", 2, "", ""},
		{"missing flag value", "OUTPUT --tag --assets", "--tag requires a value", 2, "", ""},
		{"unknown flag", "OUTPUT --unknown", "unknown option", 2, "", ""},
		{"missing placeholder", release, placeholder, 2, siteIndex, strings.Replace(fixtureHTML, noindex, "", 1)},
		{"duplicate placeholder", release, placeholder, 2, siteIndex, fixtureHTML + releaseStatus},
		{"checksum mismatch", release, "SHA256SUMS.txt does not match the arm64 DMG", 2, "release/" + checksumName, "bad " + fixtureDMG},
		{"existing output", "OUTPUT", "file exists", 1, "output/index.html", "existing"},
		{"symlink", "OUTPUT", "unsupported website entry", 1, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, assets, output := releaseFixture(t)
			if tc.path == siteIndex {
				must(t, os.Chmod(filepath.Join(root, siteIndex), 0644))
			}
			if tc.path != "" {
				writeTestFile(t, root, tc.path, tc.content)
			}
			if tc.name == "symlink" {
				must(t, os.Symlink("index.html", filepath.Join(root, "web/website/link")))
			}
			assertPrepareResult(t, root, siteArgs(tc.flags, output, assets), tc.status, tc.diagnostic)
			if tc.name == "existing output" {
				requireEqual(t, readTest(t, filepath.Join(output, "index.html")), tc.content)
			}
		})
	}
}

func TestPrepareReleaseSiteHelp(t *testing.T) {
	for _, flag := range []string{"-h", "--help"} {
		assertPrepareResult(t, "", []string{"output", flag}, 0, "")
	}
}

func siteArgs(flags, output, assets string) []string {
	args := strings.Fields(flags)
	replacer := strings.NewReplacer("OUTPUT", output, "ASSETS", assets)
	for i, arg := range args {
		args[i] = replacer.Replace(arg)
	}
	return args
}
