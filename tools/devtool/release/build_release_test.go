package release

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

const fixtureVersion = "0.1.0-beta.2"
const newerVersion = "0.1.0-beta.3"
const doctorEnvelope = `{"schema_version":1,"command":"doctor","exit_code":10,"status":"action_required","ok":false}`

func requireError(t *testing.T, err error, detail string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), detail) {
		t.Fatalf("error = %v, want error containing %q", err, detail)
	}
}

func requireEqual(t *testing.T, got, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}
}

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func writeFixture(t *testing.T, path, body string) {
	t.Helper()
	check(t, os.MkdirAll(filepath.Dir(path), 0755))
	check(t, os.WriteFile(path, []byte(body), 0600))
}

func encodeFixture(t *testing.T, value any) string {
	t.Helper()
	raw, err := json.Marshal(value)
	check(t, err)
	return string(raw)
}

func readFixture(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	check(t, err)
	return string(raw)
}

func envValue(env []string, key string) string {
	for _, entry := range env {
		if name, value, ok := strings.Cut(entry, "="); ok && name == key {
			return value
		}
	}
	return ""
}

func TestGoLevelZeroSmokeCommand(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		code            int
		version, status string
	}{{0, newerVersion, "passed"}, {1, "", "failed"}} {
		code, report, err := contractSmoke("Memlane", tc.version, "/repo", []string{"MEMLANE_RELEASE_SMOKE_VERSION=ambient"}, func(cmd *exec.Cmd) (int, error) {
			requireEqual(t, cmd.Args, []string{"sh", "/repo/scripts/go.sh", "test", "-count=1", "-run", "TestReleaseContractSmoke", "./cmd/memlane"})
			requireEqual(t, cmd.Dir, "/repo")
			abs, err := filepath.Abs("Memlane")
			check(t, err)
			requireEqual(t, envValue(cmd.Env, "MEMLANE_RELEASE_SMOKE_BIN"), abs)
			requireEqual(t, envValue(cmd.Env, "MEMLANE_RELEASE_SMOKE_VERSION"), tc.version)
			if tc.version == "" {
				requireEqual(t, len(cmd.Env), 1)
			}
			return tc.code, nil
		})
		check(t, err)
		requireEqual(t, code, tc.code)
		requireEqual(t, report, map[string]any{"status": tc.status, "returncode": tc.code})
	}
}

func TestStrictJSONAndPrivacyHelpers(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{`[]`, `{} {}`, `{"k":1,"k":2}`, `{"a":{"k":1,"k":2}}`, `{"a":[{"k":1,"k":2}]}`, `{"v":NaN}`, `{"v":Infinity}`, `{"v":-Infinity}`} {
		t.Run(raw, func(t *testing.T) {
			_, err := jsonObject([]byte(raw))
			requireError(t, err, "expected a single valid JSON object")
		})
	}
	good := `{"agent_guidance":"Use the local CLI to check prerequisites.","label":"disk-cleanup memlane-task-run"}`
	payload, err := jsonObject([]byte(good))
	check(t, err)
	check(t, checkOutputPrivacy(good, payload, nil))
	for _, raw := range []string{`{"x":"\u0073k-secret"}`, `{"x":"Bearer secret"}`, `{"x":"management.token"}`, `{"x":"owner.token"}`, `{"x":"X-Api-Key"}`, `{"x":".local/private"}`, `{"agent_guidance":"Read .local/private"}`} {
		payload, err := jsonObject([]byte(raw))
		check(t, err)
		requireError(t, checkOutputPrivacy(raw, payload, nil), "JSON output contains a private value or path")
	}
}

func TestPackagedCLIDoctorIsolatedEnvironment(t *testing.T) {
	t.Setenv("MEMLANE_DEV_RUNTIME_CONFIG", "/private/config")
	t.Setenv("USER", "tester")
	t.Setenv("HTTPS_PROXY", "http://proxy.invalid")
	t.Setenv("RANDOM_SENTINEL", "present")
	executable := filepath.Join(t.TempDir(), "Memlane")
	writeFixture(t, executable, `#!/bin/sh
[ "$*" = "doctor --json" ] && [ "$HOME" = "$TMPDIR" ] && [ "$PWD" = "$HOME" ] && [ "$PATH" = "/bin:/usr/bin" ] && [ ! -e "$HOME/sentinel" ] || exit 97
[ -z "${MEMLANE_DEV_RUNTIME_CONFIG+x}${HTTPS_PROXY+x}${USER+x}${RANDOM_SENTINEL+x}" ] || exit 98
printf '%s\n' '`+strings.TrimSuffix(doctorEnvelope, "}")+`,"app":{"bundled_runtime_hash":"runtime-hash"}}'
exit 10
`)
	check(t, os.Chmod(executable, 0700))
	report, err := verifyPackagedCLIDoctor(executable, "")
	check(t, err)
	if elapsed := report["elapsed_s"].(float64); elapsed >= 5 || elapsed < 0 {
		t.Fatalf("elapsed_s = %v", elapsed)
	}
	delete(report, "elapsed_s")
	requireEqual(t, report, map[string]any{"status": "passed", "schema_version": 1, "exit_code": 10, "bundled_runtime_hash": "runtime-hash", "version": ""})
}

func TestPackagedCLIDoctorChecksManifestVersion(t *testing.T) {
	t.Parallel()
	for _, version := range []string{newerVersion, fixtureVersion} {
		report, err := probeDoctor("/fake/Memlane", newerVersion, doctorDeps{
			run: func(context.Context, *exec.Cmd) (string, string, int, error) {
				return strings.TrimSuffix(doctorEnvelope, "}") + `,"app":{"version":"` + version + `"}}`, "", 10, nil
			},
			now: time.Now,
		})
		if version == newerVersion {
			check(t, err)
			requireEqual(t, report["version"], version)
		} else {
			requireError(t, err, "version does not match")
		}
	}
}

func TestPackagedCLIDoctorRejectsBadReceipts(t *testing.T) {
	t.Parallel()
	cases := []struct {
		code           int
		stdout, stderr string
	}{
		{0, doctorEnvelope, ""}, {1, doctorEnvelope, ""}, {10, doctorEnvelope, "warning"},
		{10, "not JSON", ""}, {10, doctorEnvelope + doctorEnvelope, ""},
	}
	for _, field := range []string{
		`"schema_version":2`, `"schema_version":true`, `"schema_version":1.0`, `"command":"version"`, `"exit_code":0`,
		`"status":"ok"`, `"ok":true`, `"leak":"Bearer secret"`, `"leak":"sk-secret"`,
		`"leak":".local/daily"`, `"leak":"/Users/tester/private"`, `"app":[]`, `"app":null`,
	} {
		payload := make(map[string]json.RawMessage)
		check(t, json.Unmarshal([]byte(doctorEnvelope), &payload))
		check(t, json.Unmarshal([]byte("{"+field+"}"), &payload))
		cases = append(cases, struct {
			code           int
			stdout, stderr string
		}{10, encodeFixture(t, payload), ""})
	}
	for i, tc := range cases {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			_, err := probeDoctor("/fake/Memlane", "", doctorDeps{
				run: func(context.Context, *exec.Cmd) (string, string, int, error) {
					return tc.stdout, tc.stderr, tc.code, nil
				},
				now: time.Now, user: "tester",
			})
			requireError(t, err, "")
		})
	}
}

func TestPackagedCLIDoctorRejectsTimeoutSlowExecutionAndTempPath(t *testing.T) {
	t.Parallel()
	executable := "/fake/Memlane"
	started := time.Now()
	_, err := probeDoctor(executable, "", doctorDeps{
		run: func(ctx context.Context, _ *exec.Cmd) (string, string, int, error) {
			deadline, ok := ctx.Deadline()
			if !ok || deadline.Sub(started) < 5*time.Second || time.Until(deadline) > 5*time.Second {
				t.Fatalf("unexpected deadline %v (has deadline %v)", deadline, ok)
			}
			return "", "", 0, context.DeadlineExceeded
		}, now: time.Now,
	})
	requireError(t, err, "timed out")
	clock := started.Add(-5 * time.Second)
	_, err = probeDoctor(executable, "", doctorDeps{
		run: func(context.Context, *exec.Cmd) (string, string, int, error) { return "{}", "", 10, nil },
		now: func() time.Time { clock = clock.Add(5 * time.Second); return clock },
	})
	requireError(t, err, "at least 5 seconds")
	_, err = probeDoctor(executable, "", doctorDeps{
		run: func(_ context.Context, cmd *exec.Cmd) (string, string, int, error) {
			return encodeFixture(t, map[string]string{"leak": envValue(cmd.Env, "HOME")}), "", 10, nil
		}, now: time.Now,
	})
	requireError(t, err, "private value")
}

type repoFixture struct {
	version, minSystem  string
	noGraph, undeclared bool
	missingLicenses     []string
}

func writeFakeRepo(t *testing.T, root string, fixture repoFixture) {
	t.Helper()
	version, minimum := fixture.version, fixture.minSystem
	if version == "" {
		version = fixtureVersion
	}
	if minimum == "" {
		minimum = "26.0"
	}
	resources := RequiredLicenseFiles
	if fixture.undeclared {
		resources = []string{}
	}
	writeFixture(t, filepath.Join(root, "mygo.json"), encodeFixture(t, map[string]any{
		"name": "Memlane", "slug": "memlane", "identifier": "io.github.zwhu.memlane", "version": version,
		"icon": "assets/branding/memlane-icon.png", "main": "./cmd/memlane", "out": "build", "resources": resources,
		"macos": map[string]string{"minimumSystemVersion": minimum, "signingIdentity": "-"},
	}))
	for _, name := range RequiredLicenseFiles {
		writeFixture(t, filepath.Join(root, name), name+" text\n")
	}
	if fixture.noGraph {
		return
	}
	upstream := "8853378eae5366addb064e758e560a456146ae1a"
	missing := append([]string{}, fixture.missingLicenses...)
	payloads := map[string]string{
		"index.html": "<!doctype html><html></html>\n", "app.js": "console.log(\"ok\");\n",
		"app.css": "body{margin:0}\n", "host.css": ".host{display:block}\n", "app.js.LEGAL.txt": "/* MIT */\n",
		"THIRD-PARTY-LICENSES.txt": "react@19.2.4\nMIT\n",
		"build.json":               encodeFixture(t, map[string]any{"upstream": upstream, "modifications": []string{}, "missingLicenseTexts": missing, "inputs": map[string]any{}, "outputs": map[string]any{}}) + "\n",
	}
	hashes := make(map[string]string)
	for name, body := range payloads {
		writeFixture(t, filepath.Join(root, graphDist, name), body)
		hashes[name] = fmt.Sprintf("%x", sha256.Sum256([]byte(body)))
	}
	writeFixture(t, filepath.Join(root, graphDist, "assets.json"), encodeFixture(t, map[string]any{"protocol": 1, "upstream": upstream, "files": hashes}))
}

func TestValidateManifestAndGraphAssetsIntegrity(t *testing.T) {
	t.Parallel()
	for _, fixture := range []repoFixture{{version: "0.0.1"}, {minSystem: "14.0"}} {
		root := t.TempDir()
		writeFakeRepo(t, root, fixture)
		_, err := loadReleaseManifest(root)
		requireError(t, err, "mygo.json")
	}
	for _, tc := range []struct {
		fixture repoFixture
		change  func(*testing.T, string)
		want    string
	}{
		{fixture: repoFixture{noGraph: true}, want: "assets directory"},
		{change: func(t *testing.T, root string) {
			graph, err := verifyGraphAssets(root)
			check(t, err)
			requireEqual(t, graph, RequiredGraphFiles)
			writeFixture(t, filepath.Join(root, graphDist, "app.css"), "body{color:red}\n")
		}, want: "sha256 mismatch for app.css"},
		{change: func(t *testing.T, root string) { check(t, os.Remove(filepath.Join(root, graphDist, "host.css"))) }, want: "host.css"},
		{fixture: repoFixture{missingLicenses: []string{"example-pkg@1.0.0"}}, want: "missingLicenseTexts"},
	} {
		root := t.TempDir()
		writeFakeRepo(t, root, tc.fixture)
		if tc.change != nil {
			tc.change(t, root)
		}
		_, err := verifyGraphAssets(root)
		requireError(t, err, tc.want)
	}
}

func fakeSDK(string, string) (string, error) { return "/tmp/fake.mod", nil }

func TestLicenseFilesDeclaredPresentAndBundled(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeFakeRepo(t, root, repoFixture{})
	licenses, err := verifyLicenseSources(root)
	check(t, err)
	requireEqual(t, licenses, RequiredLicenseFiles)
	undeclared := filepath.Join(root, "undeclared")
	writeFakeRepo(t, undeclared, repoFixture{undeclared: true})
	_, err = verifyLicenseSources(undeclared)
	requireError(t, err, "must declare license files")
	_, _, err = runBuild(undeclared, buildOptions{dryRun: true}, buildDeps{prepareSDK: fakeSDK})
	requireError(t, err, "must declare license files")
	missing := filepath.Join(root, "missing")
	writeFakeRepo(t, missing, repoFixture{})
	check(t, os.Remove(filepath.Join(missing, "NOTICE")))
	_, err = verifyLicenseSources(missing)
	requireError(t, err, "NOTICE")
	app := filepath.Join(root, "Memlane.app")
	resources := filepath.Join(app, "Contents", "Resources")
	for _, name := range RequiredLicenseFiles {
		writeFixture(t, filepath.Join(resources, name), readFixture(t, filepath.Join(root, name)))
	}
	digests, err := verifyBundledLicenses(app, root)
	check(t, err)
	requireEqual(t, len(digests), len(RequiredLicenseFiles))
	for _, name := range RequiredLicenseFiles {
		digest, err := sha256File(filepath.Join(root, name))
		check(t, err)
		requireEqual(t, digests[name], digest)
	}
	license := filepath.Join(resources, "LICENSE")
	writeFixture(t, license, "tampered\n")
	_, err = verifyBundledLicenses(app, root)
	requireError(t, err, "differs from source: LICENSE")
	check(t, os.Remove(license))
	_, err = verifyBundledLicenses(app, root)
	requireError(t, err, "not bundled in app: Contents/Resources/LICENSE")
}

func fixturePlist(version, executable string) string {
	return `<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict>
<key>CFBundleIdentifier</key><string>io.github.zwhu.memlane</string>
<key>CFBundleShortVersionString</key><string>` + version + `</string>
<key>LSMinimumSystemVersion</key><string>26.0</string>
<key>CFBundleExecutable</key><string>` + executable + `</string>
<key>BooleanTrue</key><true/><key>BooleanFalse</key><false/>
<key>Integer</key><integer>1</integer><key>Real</key><real>1.5</real>
<key>Date</key><date>2026-01-01T00:00:00Z</date><key>Data</key><data>YQ==</data>
<key>Array</key><array><dict><key>Ignored</key><string>nested</string></dict></array>
<key>Dict</key><dict><key>Ignored</key><array><true/></array></dict>
</dict></plist>`
}

func TestVerifyInfoPlistNormalizeDMGAndSHA256Sums(t *testing.T) {
	t.Parallel()
	platformDir := filepath.Join(t.TempDir(), "darwin-arm64")
	app := filepath.Join(platformDir, "Memlane.app")
	plistPath := filepath.Join(app, "Contents", "Info.plist")
	writeFixture(t, plistPath, fixturePlist(fixtureVersion, ""))
	info, err := verifyInfoPlist(app, fixtureVersion, "26.0")
	check(t, err)
	requireEqual(t, info, map[string]string{"bundle_identifier": "io.github.zwhu.memlane", "short_version": fixtureVersion, "minimum_system_version": "26.0", "executable": ""})
	_, err = verifyInfoPlist(app, newerVersion, "26.0")
	requireError(t, err, "CFBundleShortVersionString")
	if _, err := os.Stat("/usr/bin/plutil"); err == nil {
		t.Run("binary plist", func(t *testing.T) {
			if output, err := exec.Command("/usr/bin/plutil", "-convert", "binary1", plistPath).CombinedOutput(); err != nil {
				t.Fatalf("convert fixture: %v: %s", err, output)
			}
			if !strings.HasPrefix(readFixture(t, plistPath), "bplist") {
				t.Fatal("expected binary plist")
			}
			binaryInfo, err := verifyInfoPlist(app, fixtureVersion, "26.0")
			check(t, err)
			requireEqual(t, binaryInfo, info)
		})
	}
	raw := filepath.Join(platformDir, "memlane-"+fixtureVersion+"-arm64.dmg")
	writeFixture(t, raw, "fake-dmg-payload")
	canonical, err := normalizeDMGFilename(platformDir, "memlane", "Memlane", fixtureVersion, "arm64")
	check(t, err)
	name := "Memlane-" + fixtureVersion + "-arm64.dmg"
	requireEqual(t, filepath.Base(canonical), name)
	entries, err := os.ReadDir(platformDir)
	check(t, err)
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	requireEqual(t, names, []string{name, "Memlane.app"})
	sumsPath, sums, err := writeSHA256Sums(platformDir, []string{canonical})
	check(t, err)
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte("fake-dmg-payload")))
	requireEqual(t, sums, map[string]string{name: digest})
	requireEqual(t, readFixture(t, sumsPath), digest+"  "+name+"\n")
}

func fixtureGit(t *testing.T, root string, args ...string) string {
	t.Helper()
	cmd := gitCommand(root, args...)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Tester", "GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Tester", "GIT_COMMITTER_EMAIL=test@example.com",
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, output)
	}
	return strings.TrimSpace(string(output))
}

func initGitRepo(t *testing.T, root string, noGraph bool) string {
	t.Helper()
	writeFakeRepo(t, root, repoFixture{noGraph: noGraph})
	writeFixture(t, filepath.Join(root, "README.md"), "# fixture\n")
	fixtureGit(t, root, "init", "-q")
	fixtureGit(t, root, "add", ".")
	tree := fixtureGit(t, root, "write-tree")
	commit := fixtureGit(t, root, "commit-tree", tree, "-m", "init")
	fixtureGit(t, root, "update-ref", "HEAD", commit)
	return commit
}

func TestDryRunGitRefValidatesTargetRefNotDirtyWorkspace(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	head := initGitRepo(t, root, false)
	writeFakeRepo(t, root, repoFixture{version: "0.0.1"})
	writeFixture(t, filepath.Join(root, graphDist, "app.css"), "dirty-tamper\n")
	out := filepath.Join(root, "out")
	opts, err := parseBuildOptions([]string{"--git-ref", "HEAD", "--out-dir", out, "--dry-run", "--json"}, io.Discard)
	check(t, err)
	deps := buildDeps{prepareSDK: fakeSDK}
	code, receipt, err := runBuild(root, opts, deps)
	check(t, err)
	requireEqual(t, code, 0)
	requireEqual(t, receipt["git_ref"], "HEAD")
	requireEqual(t, receipt["commit"], head)
	requireEqual(t, receipt["status"], "dry_run")
	requireEqual(t, receipt["license_files"], RequiredLicenseFiles)
	requireEqual(t, receipt["manifest"].(map[string]string)["version"], fixtureVersion)
	requireEqual(t, receipt["planned_dmg"], filepath.Join(out, "darwin-arm64", "Memlane-"+fixtureVersion+"-arm64.dmg"))
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Fatalf("output dir stat = %v", err)
	}
	files := map[string]string{
		".local/toolchain.txt":      "keep-local\n",
		".cache/go-build/entry.txt": "keep-cache\n",
		".cache/devtool/devtool":    "main-v2\n",
	}
	for name, body := range files {
		writeFixture(t, filepath.Join(root, name), body)
	}
	var worktreeParent string
	check(t, withWorktreeForRef(root, head, func(wt string) error {
		worktreeParent = filepath.Dir(wt)
		for _, name := range []string{".local", ".cache/go-build"} {
			info, err := os.Lstat(filepath.Join(wt, name))
			check(t, err)
			if info.Mode()&os.ModeSymlink == 0 {
				t.Errorf("%s is not a symlink", name)
			}
		}
		info, err := os.Lstat(filepath.Join(wt, ".cache"))
		check(t, err)
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			t.Fatal("worktree .cache is not a real directory")
		}
		requireEqual(t, readFixture(t, filepath.Join(wt, ".local/toolchain.txt")), "keep-local\n")
		requireEqual(t, readFixture(t, filepath.Join(wt, ".cache/go-build/entry.txt")), "keep-cache\n")
		if _, err := os.Lstat(filepath.Join(wt, ".cache/devtool")); !os.IsNotExist(err) {
			t.Fatalf("worktree devtool cache stat = %v", err)
		}
		writeFixture(t, filepath.Join(wt, ".cache/devtool/devtool"), "old-v1\n")
		requireEqual(t, readFixture(t, filepath.Join(root, ".cache/devtool/devtool")), "main-v2\n")
		return nil
	}))
	if _, err := os.Stat(worktreeParent); !os.IsNotExist(err) {
		t.Fatalf("worktree parent stat = %v", err)
	}
	for name, body := range files {
		requireEqual(t, readFixture(t, filepath.Join(root, name)), body)
	}
	if strings.Contains(fixtureGit(t, root, "worktree", "list", "--porcelain"), worktreeParent) {
		t.Fatal("temporary worktree still registered")
	}
	noGraph := t.TempDir()
	commit := initGitRepo(t, noGraph, true)
	writeFakeRepo(t, noGraph, repoFixture{})
	opts.gitRef = commit
	_, _, err = runBuild(noGraph, opts, deps)
	requireError(t, err, "embedded graph assets directory")
}

func prepareBuiltAppFixture(t *testing.T, root, out string) (string, string) {
	t.Helper()
	writeFakeRepo(t, root, repoFixture{version: newerVersion})
	platform := filepath.Join(out, "darwin-arm64")
	contents := filepath.Join(platform, "Memlane.app", "Contents")
	writeFixture(t, filepath.Join(contents, "Info.plist"), fixturePlist(newerVersion, "Memlane"))
	for _, name := range RequiredLicenseFiles {
		writeFixture(t, filepath.Join(contents, "Resources", name), readFixture(t, filepath.Join(root, name)))
	}
	executable := filepath.Join(contents, "MacOS", "Memlane")
	writeFixture(t, executable, "#!/bin/sh\nexit 0\n")
	check(t, os.Chmod(executable, 0700))
	return platform, executable
}

func TestExecuteBuildRunsContractSmokeFailClosedAndSupportsSkip(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		smokeCode int
		skip      bool
	}{{0, false}, {1, false}, {2, false}, {3, false}, {0, true}} {
		t.Run(fmt.Sprintf("exit_%d_skip_%t", tc.smokeCode, tc.skip), func(t *testing.T) {
			root := t.TempDir()
			out := filepath.Join(root, "out")
			platform, executable := prepareBuiltAppFixture(t, root, out)
			var calls int
			opts, err := parseBuildOptions([]string{"--out-dir", out, "--skip-dmg", "--json"}, io.Discard)
			check(t, err)
			opts.skipContractSmoke = tc.skip
			code, receipt, err := runBuild(root, opts, buildDeps{
				prepareSDK: fakeSDK,
				build: func(cmd *exec.Cmd) (int, error) {
					requireEqual(t, cmd.Dir, root)
					requireEqual(t, cmd.Args, []string{"sh", filepath.Join(root, "scripts/go.sh"), "tool", "mygo", "build", "-platform", "darwin/arm64", "-o", out, "-sign", "-", "-skip-notarize", "-skip-dmg"})
					return 0, nil
				},
				verify: func(args []string) error {
					requireEqual(t, args, []string{"codesign", "--verify", "--deep", "--strict", filepath.Join(platform, "Memlane.app")})
					return nil
				},
				doctor: func(path, version string) (map[string]any, error) {
					requireEqual(t, path, executable)
					requireEqual(t, version, newerVersion)
					return map[string]any{"status": "passed"}, nil
				},
				smoke: func(path, version, repo string) (int, map[string]any, error) {
					calls++
					requireEqual(t, path, executable)
					requireEqual(t, version, newerVersion)
					requireEqual(t, repo, root)
					status := "passed"
					if tc.smokeCode != 0 {
						status = "failed"
					}
					return tc.smokeCode, map[string]any{"status": status, "returncode": tc.smokeCode}, nil
				},
			})
			sums := filepath.Join(platform, "SHA256SUMS.txt")
			switch {
			case tc.skip:
				check(t, err)
				requireEqual(t, code, 0)
				requireEqual(t, calls, 0)
				requireEqual(t, receipt["contract_smoke"], map[string]any{"status": "skipped", "returncode": 0})
			case tc.smokeCode == 0:
				check(t, err)
				requireEqual(t, code, 0)
				requireEqual(t, calls, 1)
				requireEqual(t, receipt["contract_smoke"].(map[string]any)["status"], "passed")
				if !validAsset(sums) {
					t.Fatal("checksum file missing or empty")
				}
			default:
				requireError(t, err, fmt.Sprintf("exit %d", tc.smokeCode))
				requireEqual(t, calls, 1)
				if _, err := os.Stat(sums); !os.IsNotExist(err) {
					t.Fatalf("checksum stat = %v", err)
				}
			}
		})
	}
}

func TestRealRepoGraphAssetsAndReleaseDryRun(t *testing.T) {
	t.Parallel()
	root, err := findRepoRoot()
	check(t, err)
	graph, err := verifyGraphAssets(root)
	check(t, err)
	opts, err := parseBuildOptions([]string{"--dry-run", "--json"}, io.Discard)
	check(t, err)
	code, receipt, err := runBuild(root, opts, buildDeps{prepareSDK: fakeSDK})
	check(t, err)
	requireEqual(t, code, 0)
	requireEqual(t, receipt["status"], "dry_run")
	requireEqual(t, receipt["graph_assets"], graph)
}

func TestPrepareMyGoSDKConcurrentAndTamperCheck(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	const module = "example.com/mygo"
	const version = "v1.2.3"
	manifest := filepath.Join(root, "patch.json")
	project := "module example.com/project\n\nrequire " + module + " " + version + "\n"
	writeFixture(t, filepath.Join(root, "go.mod"), project)
	writeFixture(t, filepath.Join(root, "go.sum"), "original checksums\n")
	original := "old\n"
	data := encodeFixture(t, map[string]any{
		"module": module, "version": version, "files": map[string]any{
			"ui/paint.go": map[string]any{"sha256": fmt.Sprintf("%x", sha256.Sum256([]byte(original))),
				"replacements": []map[string]string{{"old": "old", "new": "new"}}},
		},
	})
	writeFixture(t, manifest, data)
	source := filepath.Join(root, ".local/gopath/pkg/mod", module+"@"+version, "ui/paint.go")
	writeFixture(t, source, original)
	hash := fmt.Sprintf("%x", sha256.Sum256([]byte(data)))
	name := version + "-" + hash[:12]
	parent := filepath.Join(root, ".local/mygo-sdk")
	expectedMod := filepath.Join(parent, "project-"+name+".mod")
	for i := range 4 {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			t.Parallel()
			mod, err := prepareMyGoSDK(root, manifest)
			check(t, err)
			requireEqual(t, mod, expectedMod)
		})
	}
	t.Cleanup(func() {
		target := filepath.Join(parent, name)
		requireEqual(t, readFixture(t, source), original)
		requireEqual(t, readFixture(t, filepath.Join(target, "ui/paint.go")), "new\n")
		requireEqual(t, readFixture(t, filepath.Join(target, ".prepared")), data)
		requireEqual(t, readFixture(t, strings.TrimSuffix(expectedMod, ".mod")+".sum"), "original checksums\n")
		resolved, err := filepath.EvalSymlinks(target)
		check(t, err)
		requireEqual(t, readFixture(t, expectedMod), project+"\nreplace "+module+" => "+encodeFixture(t, resolved)+"\n")
		writeFixture(t, filepath.Join(target, "ui/paint.go"), "tampered\n")
		_, err = prepareMyGoSDK(root, manifest)
		requireError(t, err, "Private MyGo SDK changed")
	})
}
