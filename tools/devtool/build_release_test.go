package main

import (
	"cmp"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

const fixtureVersion = "0.1.0-beta.2"
const newerVersion = "0.1.0-beta.3"
const doctorEnvelope = `{"schema_version":1,"command":"doctor","exit_code":10,"status":"action_required","ok":false}`

func requireError(t *testing.T, err error, detail string) {
	t.Helper()
	require(t, !(err == nil || !strings.Contains(err.Error(), detail)), "error = %v, want error containing %q", err, detail)
}

func requireEqual(t *testing.T, got, want any) {
	t.Helper()
	require(t, reflect.DeepEqual(got, want), "got %#v, want %#v", got, want)
}

func encodeFixture(t *testing.T, value any) string {
	t.Helper()
	raw := result(json.Marshal(value)).must(t)
	return string(raw)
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
			abs := result(filepath.Abs("Memlane")).must(t)
			requireEqual(t, envValue(cmd.Env, "MEMLANE_RELEASE_SMOKE_BIN"), abs)
			requireEqual(t, envValue(cmd.Env, "MEMLANE_RELEASE_SMOKE_VERSION"), tc.version)
			if tc.version == "" {
				requireEqual(t, len(cmd.Env), 1)
			}
			return tc.code, nil
		})
		must(t, err)
		requireEqual(t, code, tc.code)
		requireEqual(t, report, map[string]any{"status": tc.status, "returncode": tc.code})
	}
}

func TestStrictJSONAndPrivacyHelpers(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{`[]`, `{} {}`, `{"k":1,"k":2}`, `{"a":{"k":1,"k":2}}`, `{"a":[{"k":1,"k":2}]}`, `{"v":NaN}`, `{"v":Infinity}`, `{"v":-Infinity}`} {
		t.Run(raw, func(t *testing.T) {
			result(jsonObject([]byte(raw))).fails(t, "expected a single valid JSON object")
		})
	}
	good := `{"agent_guidance":"Use the local CLI to check prerequisites.","label":"disk-cleanup memlane-task-run"}`
	payload := result(jsonObject([]byte(good))).must(t)
	must(t, checkOutputPrivacy(good, payload, nil))
	for _, raw := range []string{`{"x":"\u0073k-secret"}`, `{"x":"Bearer secret"}`, `{"x":"management.token"}`, `{"x":"owner.token"}`, `{"x":"X-Api-Key"}`, `{"x":".local/private"}`, `{"agent_guidance":"Read .local/private"}`} {
		payload := result(jsonObject([]byte(raw))).must(t)
		requireError(t, checkOutputPrivacy(raw, payload, nil), "JSON output contains a private value or path")
	}
}

func TestPackagedCLIDoctorIsolatedEnvironment(t *testing.T) {
	t.Setenv("MEMLANE_DEV_RUNTIME_CONFIG", "/private/config")
	t.Setenv("USER", "tester")
	t.Setenv("HTTPS_PROXY", "http://proxy.invalid")
	t.Setenv("RANDOM_SENTINEL", "present")
	executable := filepath.Join(t.TempDir(), "Memlane")
	putTest(t, executable, `#!/bin/sh
[ "$*" = "doctor --json" ] && [ "$HOME" = "$TMPDIR" ] && [ "$PWD" = "$HOME" ] && [ "$PATH" = "/bin:/usr/bin" ] && [ ! -e "$HOME/sentinel" ] || exit 97
[ -z "${MEMLANE_DEV_RUNTIME_CONFIG+x}${HTTPS_PROXY+x}${USER+x}${RANDOM_SENTINEL+x}" ] || exit 98
printf '%s\n' '`+strings.TrimSuffix(doctorEnvelope, "}")+`,"app":{"bundled_runtime_hash":"runtime-hash"}}'
exit 10
`)
	must(t, os.Chmod(executable, 0700))
	report := result(verifyPackagedCLIDoctor(executable, "")).must(t)
	if elapsed := report["elapsed_s"].(float64); elapsed >= 5 || elapsed < 0 {
		t.Fatalf("elapsed_s = %v", elapsed)
	}
	delete(report, "elapsed_s")
	requireEqual(t, report, map[string]any{"status": "passed", "schema_version": 1, "exit_code": 10, "bundled_runtime_hash": "runtime-hash", "version": ""})
}

func TestPackagedCLIDoctorReceipts(t *testing.T) {
	t.Parallel()
	type receipt struct {
		code                      int
		stdout, stderr, wantError string
		version                   string
	}
	cases := []receipt{
		{0, doctorEnvelope, "", "exited 0", ""}, {1, doctorEnvelope, "", "exited 1", ""},
		{10, doctorEnvelope, "warning", "stderr", ""}, {10, "not JSON", "", "valid JSON", ""},
		{10, doctorEnvelope + doctorEnvelope, "", "valid JSON", ""},
		{10, strings.TrimSuffix(doctorEnvelope, "}") + `,"app":{"version":"` + newerVersion + `"}}`, "", "", newerVersion},
		{10, strings.TrimSuffix(doctorEnvelope, "}") + `,"app":{"version":"` + fixtureVersion + `"}}`, "", "version does not match", newerVersion},
	}
	for _, group := range []struct {
		want   string
		fields []string
	}{
		{"packaged doctor", []string{`"schema_version":2`, `"schema_version":true`, `"schema_version":1.0`, `"command":"version"`, `"exit_code":0`, `"status":"ok"`, `"ok":true`, `"app":[]`, `"app":null`}},
		{"private value or path", []string{`"leak":"Bearer secret"`, `"leak":"sk-secret"`, `"leak":".local/daily"`, `"leak":"/Users/tester/private"`}},
	} {
		for _, field := range group.fields {
			var payload map[string]json.RawMessage
			must(t, json.Unmarshal([]byte(doctorEnvelope), &payload))
			must(t, json.Unmarshal([]byte("{"+field+"}"), &payload))
			cases = append(cases, receipt{10, encodeFixture(t, payload), "", group.want, ""})
		}
	}
	for i, tc := range cases {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			report, err := probeDoctor("/fake/Memlane", tc.version, doctorDeps{
				run: func(context.Context, *exec.Cmd) (string, string, int, error) {
					return tc.stdout, tc.stderr, tc.code, nil
				},
				now: time.Now, user: "tester",
			})
			if tc.wantError != "" {
				requireError(t, err, tc.wantError)
				return
			}
			must(t, err)
			requireEqual(t, report["version"], newerVersion)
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
			require(t, !(!ok || deadline.Sub(started) < 5*time.Second || time.Until(deadline) > 5*time.Second), "unexpected deadline %v (has deadline %v)", deadline, ok)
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
	version, minSystem string
	undeclared         bool
	updates            map[string]any
}

func writeFakeRepo(t *testing.T, root string, fixture repoFixture) {
	t.Helper()
	version := cmp.Or(fixture.version, fixtureVersion)
	minimum := cmp.Or(fixture.minSystem, "26.0")
	resources := RequiredLicenseFiles
	if fixture.undeclared {
		resources = []string{}
	}
	cfg := map[string]any{
		"name": "Memlane", "slug": "memlane", "identifier": "io.github.zwhu.memlane", "version": version,
		"icon": "assets/branding/memlane-icon.png", "main": "./cmd/memlane", "out": "build", "resources": resources,
		"macos": map[string]string{"minimumSystemVersion": minimum, "signingIdentity": "-"},
	}
	if fixture.updates != nil {
		cfg["updates"] = fixture.updates
	}
	putTest(t, filepath.Join(root, "mygo.json"), encodeFixture(t, cfg))
	for _, name := range RequiredLicenseFiles {
		putTest(t, filepath.Join(root, name), name+" text\n")
	}
}

func TestValidateReleaseManifest(t *testing.T) {
	t.Parallel()
	for _, fixture := range []repoFixture{{version: "0.0.1"}, {minSystem: "14.0"}} {
		root := t.TempDir()
		writeFakeRepo(t, root, fixture)
		result(loadReleaseManifest(root)).fails(t, "mygo.json")
	}
}

func TestLicenseFilesDeclaredPresentAndBundled(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeFakeRepo(t, root, repoFixture{})
	requireEqual(t, result(verifyLicenseSources(root)).must(t), RequiredLicenseFiles)
	undeclared := filepath.Join(root, "undeclared")
	writeFakeRepo(t, undeclared, repoFixture{undeclared: true})
	result(verifyLicenseSources(undeclared)).fails(t, "must declare license files")
	_, _, err := runBuild(undeclared, buildOptions{dryRun: true}, buildDeps{})
	requireError(t, err, "must declare license files")
	missing := filepath.Join(root, "missing")
	writeFakeRepo(t, missing, repoFixture{})
	must(t, os.Remove(filepath.Join(missing, "NOTICE")))
	result(verifyLicenseSources(missing)).fails(t, "NOTICE")
	app := filepath.Join(root, "Memlane.app")
	resources := filepath.Join(app, "Contents", "Resources")
	for _, name := range RequiredLicenseFiles {
		putTest(t, filepath.Join(resources, name), readTest(t, filepath.Join(root, name)))
	}
	digests := result(verifyBundledLicenses(app, root)).must(t)
	requireEqual(t, len(digests), len(RequiredLicenseFiles))
	for _, name := range RequiredLicenseFiles {
		digest := result(sha256File(filepath.Join(root, name))).must(t)
		requireEqual(t, digests[name], digest)
	}
	license := filepath.Join(resources, "LICENSE")
	putTest(t, license, "tampered\n")
	result(verifyBundledLicenses(app, root)).fails(t, "differs from source: LICENSE")
	must(t, os.Remove(license))
	result(verifyBundledLicenses(app, root)).fails(t, "not bundled in app: Contents/Resources/LICENSE")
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
	putTest(t, plistPath, fixturePlist(fixtureVersion, ""))
	info := result(verifyInfoPlist(app, fixtureVersion, "26.0")).must(t)
	requireEqual(t, info, map[string]string{"bundle_identifier": "io.github.zwhu.memlane", "short_version": fixtureVersion, "minimum_system_version": "26.0", "executable": ""})
	result(verifyInfoPlist(app, newerVersion, "26.0")).fails(t, "CFBundleShortVersionString")
	if _, err := os.Stat("/usr/bin/plutil"); err == nil {
		t.Run("binary plist", func(t *testing.T) {
			if output, err := exec.Command("/usr/bin/plutil", "-convert", "binary1", plistPath).CombinedOutput(); err != nil {
				t.Fatalf("convert fixture: %v: %s", err, output)
			}
			require(t, strings.HasPrefix(readTest(t, plistPath), "bplist"), "expected binary plist")
			requireEqual(t, result(verifyInfoPlist(app, fixtureVersion, "26.0")).must(t), info)
		})
	}
	raw := filepath.Join(platformDir, "memlane-"+fixtureVersion+"-arm64.dmg")
	putTest(t, raw, "fake-dmg-payload")
	canonical := result(normalizeDMGFilename(platformDir, "memlane", "Memlane", fixtureVersion, "arm64")).must(t)
	name := "Memlane-" + fixtureVersion + "-arm64.dmg"
	requireEqual(t, filepath.Base(canonical), name)
	requireEqual(t, slices.Collect(entryNames(result(os.ReadDir(platformDir)).must(t))), []string{name, "Memlane.app"})
	sumsPath, sums, err := writeSHA256Sums(platformDir, []string{canonical})
	must(t, err)
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte("fake-dmg-payload")))
	requireEqual(t, sums, map[string]string{name: digest})
	requireEqual(t, readTest(t, sumsPath), digest+"  "+name+"\n")
}

func initGitRepo(t *testing.T, root string, fixture repoFixture) string {
	t.Helper()
	writeFakeRepo(t, root, fixture)
	putTest(t, filepath.Join(root, "README.md"), "# fixture\n")
	commitFixtures(t, root)
	return strings.TrimSpace(devtoolGit(t, root, "rev-parse", "HEAD"))
}

func TestDryRunGitRefValidatesTargetRefNotDirtyWorkspace(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	head := initGitRepo(t, root, repoFixture{})
	writeFakeRepo(t, root, repoFixture{version: "0.0.1"})
	out := filepath.Join(root, "out")
	opts := result(parseBuildOptions([]string{"--git-ref", "HEAD", "--out-dir", out, "--dry-run", "--json"}, io.Discard)).must(t)
	deps := buildDeps{}
	code, receipt, err := runBuild(root, opts, deps)
	must(t, err)
	requireEqual(t, code, 0)
	requireFields(t, receipt, map[string]any{
		"git_ref": "HEAD", "commit": head, "status": "dry_run", "license_files": RequiredLicenseFiles,
		"planned_dmg": filepath.Join(out, "darwin-arm64", "Memlane-"+fixtureVersion+"-arm64.dmg"),
	})
	requireEqual(t, receipt["manifest"].(map[string]string)["version"], fixtureVersion)
	existsTest(t, out, false)
	files := map[string]string{
		".local/toolchain.txt":      "keep-local\n",
		".cache/go-build/entry.txt": "keep-cache\n",
		".cache/devtool/devtool":    "main-v2\n",
	}
	putFiles(t, root, files)
	var worktreeParent string
	must(t, withWorktreeForRef(root, head, func(wt string) error {
		worktreeParent = filepath.Dir(wt)
		for _, name := range []string{".local", ".cache/go-build"} {
			info := result(os.Lstat(filepath.Join(wt, name))).must(t)
			expect(t, !(info.Mode()&os.ModeSymlink == 0), "%s is not a symlink", name)
		}
		info := result(os.Lstat(filepath.Join(wt, ".cache"))).must(t)
		require(t, !(!info.IsDir() || info.Mode()&os.ModeSymlink != 0), "worktree .cache is not a real directory")
		for _, name := range []string{".local/toolchain.txt", ".cache/go-build/entry.txt"} {
			requireEqual(t, readTest(t, filepath.Join(wt, name)), files[name])
		}
		existsTest(t, filepath.Join(wt, ".cache/devtool"), false)
		putTest(t, filepath.Join(wt, ".cache/devtool/devtool"), "old-v1\n")
		requireEqual(t, readTest(t, filepath.Join(root, ".cache/devtool/devtool")), "main-v2\n")
		return nil
	}))
	existsTest(t, worktreeParent, false)
	for name, body := range files {
		requireEqual(t, readTest(t, filepath.Join(root, name)), body)
	}
	require(t, !strings.Contains(devtoolGit(t, root, "worktree", "list", "--porcelain"), worktreeParent), "temporary worktree still registered")
	undeclared := t.TempDir()
	commit := initGitRepo(t, undeclared, repoFixture{undeclared: true})
	writeFakeRepo(t, undeclared, repoFixture{})
	opts.gitRef = commit
	_, _, err = runBuild(undeclared, opts, deps)
	requireError(t, err, "must declare license files")
}

func prepareBuiltAppFixture(t *testing.T, root, out string) (string, string) {
	t.Helper()
	writeFakeRepo(t, root, repoFixture{version: newerVersion})
	platform := filepath.Join(out, "darwin-arm64")
	contents := filepath.Join(platform, "Memlane.app", "Contents")
	putTest(t, filepath.Join(contents, "Info.plist"), fixturePlist(newerVersion, "Memlane"))
	for _, name := range RequiredLicenseFiles {
		putTest(t, filepath.Join(contents, "Resources", name), readTest(t, filepath.Join(root, name)))
	}
	executable := filepath.Join(contents, "MacOS", "Memlane")
	putTest(t, executable, "#!/bin/sh\nexit 0\n")
	must(t, os.Chmod(executable, 0700))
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
			opts := result(parseBuildOptions([]string{"--out-dir", out, "--skip-dmg", "--json"}, io.Discard)).must(t)
			opts.skipContractSmoke = tc.skip
			code, receipt, err := runBuild(root, opts, buildDeps{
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
					return tc.smokeCode, map[string]any{"status": executionStatus(tc.smokeCode == 0), "returncode": tc.smokeCode}, nil
				},
			})
			sums := filepath.Join(platform, "SHA256SUMS.txt")
			if tc.smokeCode != 0 {
				requireError(t, err, fmt.Sprintf("exit %d", tc.smokeCode))
				requireEqual(t, calls, 1)
				existsTest(t, sums, false)
				return
			}
			must(t, err)
			requireEqual(t, code, 0)
			callsExpected, status := 1, "passed"
			if tc.skip {
				callsExpected, status = 0, "skipped"
				requireEqual(t, receipt["contract_smoke"], map[string]any{"status": status, "returncode": 0})
			}
			requireEqual(t, calls, callsExpected)
			requireEqual(t, receipt["contract_smoke"].(map[string]any)["status"], status)
			require(t, validAsset(sums), "checksum file missing or empty")
		})
	}
}

func TestRealRepoReleaseDryRun(t *testing.T) {
	t.Parallel()
	root := result(findRepoRoot()).must(t)
	licenses := result(verifyLicenseSources(root)).must(t)
	opts := result(parseBuildOptions([]string{"--dry-run", "--json"}, io.Discard)).must(t)
	code, receipt, err := runBuild(root, opts, buildDeps{environ: []string{}})
	must(t, err)
	requireEqual(t, code, 0)
	requireEqual(t, receipt["status"], "dry_run")
	requireEqual(t, receipt["license_files"], licenses)
	manifest := receipt["manifest"].(map[string]string)
	requireEqual(t, manifest["updates_github"], "zwhu/memlane")
	pubKey := result(parseUpdatePublicKey(manifest["updates_public_key"])).must(t)
	requireEqual(t, len(pubKey), ed25519.PublicKeySize)
}

func generateTestUpdateKeyPair(t *testing.T) (string, string, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	must(t, err)
	return base64.StdEncoding.EncodeToString(pub), base64.StdEncoding.EncodeToString(priv), priv
}

func signTestPayload(t *testing.T, priv ed25519.PrivateKey, payload []byte) string {
	t.Helper()
	digest := sha256.Sum256(payload)
	return base64.StdEncoding.EncodeToString(ed25519.Sign(priv, digest[:]))
}

func TestVerifyUpdateArtifactsEd25519PassAndTamperFail(t *testing.T) {
	t.Parallel()
	pubB64, _, priv := generateTestUpdateKeyPair(t)
	otherPubB64, _, _ := generateTestUpdateKeyPair(t)
	manifest := map[string]string{
		"slug":               "memlane",
		"version":            newerVersion,
		"updates_github":     "zwhu/memlane",
		"updates_public_key": pubB64,
	}
	target := "darwin-arm64"
	archiveName := "memlane-" + newerVersion + "-" + target + ".tar.gz"
	deltaName := "memlane-" + fixtureVersion + "-to-" + newerVersion + "-" + target + ".delta"
	archiveBody := []byte("signed-archive-payload")
	deltaBody := []byte("signed-delta-payload")

	writeFixtures := func(t *testing.T) (string, string, string, string) {
		t.Helper()
		dir := filepath.Join(t.TempDir(), target)
		archivePath := filepath.Join(dir, archiveName)
		deltaPath := filepath.Join(dir, deltaName)
		putTest(t, archivePath, string(archiveBody))
		putTest(t, deltaPath, string(deltaBody))
		manifestPath := filepath.Join(dir, "update-"+target+".json")
		putTest(t, manifestPath, encodeFixture(t, updateManifestFile{
			Version:   newerVersion,
			URL:       "https://github.com/zwhu/memlane/releases/download/v" + newerVersion + "/" + archiveName,
			Size:      int64(len(archiveBody)),
			Signature: signTestPayload(t, priv, archiveBody),
			Deltas: []updateDeltaEntry{{
				From:      fixtureVersion,
				URL:       "https://github.com/zwhu/memlane/releases/download/v" + newerVersion + "/" + deltaName,
				Size:      int64(len(deltaBody)),
				Signature: signTestPayload(t, priv, deltaBody),
			}},
		}))
		return dir, manifestPath, archivePath, deltaPath
	}

	dir, manifestPath, archivePath, deltaPath := writeFixtures(t)
	verified := result(verifyUpdateArtifacts(dir, manifest, target)).must(t)
	requireEqual(t, verified.manifestPath, manifestPath)
	requireEqual(t, verified.archivePath, archivePath)
	requireEqual(t, verified.deltas, []string{deltaPath})

	// Tampered archive bytes (same size) must fail Ed25519 verification.
	dir, _, archivePath, _ = writeFixtures(t)
	tampered := slices.Clone(archiveBody)
	tampered[0] ^= 0xff
	putTest(t, archivePath, string(tampered))
	result(verifyUpdateArtifacts(dir, manifest, target)).fails(t, "Ed25519 signature verification failed")

	// Tampered delta bytes (same size) must fail Ed25519 verification.
	dir, _, _, deltaPath = writeFixtures(t)
	tamperedDelta := slices.Clone(deltaBody)
	tamperedDelta[0] ^= 0xff
	putTest(t, deltaPath, string(tamperedDelta))
	result(verifyUpdateArtifacts(dir, manifest, target)).fails(t, "Ed25519 signature verification failed")

	// Wrong public key must fail Ed25519 verification.
	dir, _, _, _ = writeFixtures(t)
	wrongKeyManifest := map[string]string{
		"slug":               "memlane",
		"version":            newerVersion,
		"updates_github":     "zwhu/memlane",
		"updates_public_key": otherPubB64,
	}
	result(verifyUpdateArtifacts(dir, wrongKeyManifest, target)).fails(t, "Ed25519 signature verification failed")

	// Size mismatch must fail.
	dir, _, archivePath, _ = writeFixtures(t)
	putTest(t, archivePath, string(archiveBody)+"extra")
	result(verifyUpdateArtifacts(dir, manifest, target)).fails(t, "size=")
}

func TestExecuteBuildSignedUpdateArtifactsCleanupAndReceipt(t *testing.T) {
	t.Parallel()
	pubB64, privB64, priv := generateTestUpdateKeyPair(t)
	root := t.TempDir()
	out := filepath.Join(root, "out")
	platform, executable := prepareBuiltAppFixture(t, root, out)
	// Overwrite mygo.json with valid updates block.
	writeFakeRepo(t, root, repoFixture{
		version: newerVersion,
		updates: map[string]any{
			"publicKey": pubB64,
			"github":    "zwhu/memlane",
			"deltas":    3,
		},
	})
	// Place signing key in .local/update-keys/mygo-update.key with whitespace to test local fallback.
	putTest(t, filepath.Join(root, ".local", "update-keys", "mygo-update.key"), "  "+privB64+"\n")

	rawDMG := filepath.Join(platform, "memlane-"+newerVersion+"-arm64.dmg")
	canonicalDMG := filepath.Join(platform, "Memlane-"+newerVersion+"-arm64.dmg")
	archiveName := "memlane-" + newerVersion + "-darwin-arm64.tar.gz"
	archivePath := filepath.Join(platform, archiveName)
	manifestPath := filepath.Join(platform, "update-darwin-arm64.json")
	strayInstall := filepath.Join(platform, "install.sh")
	staleSums := filepath.Join(out, "SHA256SUMS")
	archiveBody := []byte("fake-signed-archive")

	opts := result(parseBuildOptions([]string{"--out-dir", out, "--require-update-signing", "--skip-contract-smoke", "--json"}, io.Discard)).must(t)
	code, receipt, err := runBuild(root, opts, buildDeps{
		environ: []string{},
		build: func(cmd *exec.Cmd) (int, error) {
			requireEqual(t, envValue(cmd.Env, "MYGO_UPDATER_PRIVATE_KEY"), privB64)
			putTest(t, rawDMG, "fake-dmg-bytes")
			putTest(t, archivePath, string(archiveBody))
			putTest(t, manifestPath, encodeFixture(t, updateManifestFile{
				Version:   newerVersion,
				URL:       "https://github.com/zwhu/memlane/releases/download/v" + newerVersion + "/" + archiveName,
				Size:      int64(len(archiveBody)),
				Signature: signTestPayload(t, priv, archiveBody),
			}))
			putTest(t, strayInstall, "#!/bin/sh\necho stray\n")
			putTest(t, staleSums, "deadbeef  memlane-"+newerVersion+"-arm64.dmg\n")
			return 0, nil
		},
		verify: func(args []string) error { return nil },
		doctor: func(path, version string) (map[string]any, error) {
			requireEqual(t, path, executable)
			requireEqual(t, version, newerVersion)
			return map[string]any{"status": "passed"}, nil
		},
	})
	must(t, err)
	requireEqual(t, code, 0)
	requireEqual(t, receipt["status"], "ok")
	requireEqual(t, receipt["update_signing"], true)
	requireEqual(t, receipt["update_manifest_path"], manifestPath)
	requireEqual(t, receipt["update_archive_path"], archivePath)
	requireEqual(t, receipt["update_deltas"], []string{})

	// Stray artifacts must be deleted.
	existsTest(t, strayInstall, false)
	existsTest(t, staleSums, false)

	// SHA256SUMS.txt must stay strictly 2-field DMG-only.
	sumsPath := filepath.Join(platform, "SHA256SUMS.txt")
	fields := strings.Fields(readTest(t, sumsPath))
	requireEqual(t, len(fields), 2)
	requireEqual(t, fields[1], filepath.Base(canonicalDMG))

	// release_upload_assets must list DMG, SHA256SUMS.txt, archive, and manifest LAST.
	requireEqual(t, receipt["release_upload_assets"], []string{canonicalDMG, sumsPath, archivePath, manifestPath})

	// Receipt must never contain the private key.
	encoded := encodeFixture(t, receipt)
	require(t, !strings.Contains(encoded, privB64), "receipt leaked private key")
}

func TestHistoricalManifestWithoutUpdatesAndRequireSigningFlag(t *testing.T) {
	t.Parallel()
	// Historical mygo.json without updates works when --require-update-signing is false.
	root := t.TempDir()
	writeFakeRepo(t, root, repoFixture{version: fixtureVersion})
	manifest := result(loadReleaseManifest(root)).must(t)
	requireEqual(t, manifest["updates_public_key"], "")
	requireEqual(t, manifest["updates_github"], "")

	// --require-update-signing fails when updates block is absent.
	opts := result(parseBuildOptions([]string{"--dry-run", "--require-update-signing"}, io.Discard)).must(t)
	_, _, err := runBuild(root, opts, buildDeps{environ: []string{}})
	requireError(t, err, "--require-update-signing requires updates.publicKey")

	// --require-update-signing fails when updates block exists but signing key is absent.
	pubB64, _, _ := generateTestUpdateKeyPair(t)
	writeFakeRepo(t, root, repoFixture{
		version: fixtureVersion,
		updates: map[string]any{"publicKey": pubB64, "github": "zwhu/memlane", "deltas": 3},
	})
	_, _, err = runBuild(root, opts, buildDeps{environ: []string{}})
	requireError(t, err, "--require-update-signing requires MYGO_UPDATER_PRIVATE_KEY")

	// Invalid updates.publicKey fails manifest load.
	writeFakeRepo(t, root, repoFixture{
		version: fixtureVersion,
		updates: map[string]any{"publicKey": "not-valid-base64!", "github": "zwhu/memlane"},
	})
	result(loadReleaseManifest(root)).fails(t, "updates.publicKey")
}
