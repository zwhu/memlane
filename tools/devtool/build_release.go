package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"encoding/xml"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const graphDist = "web/official-graph/dist"

var RequiredGraphDistFiles = []string{"index.html", "app.js", "app.css", "host.css", "app.js.LEGAL.txt", "THIRD-PARTY-LICENSES.txt", "build.json"}
var RequiredGraphFiles = func() []string {
	files := []string{graphDist + "/assets.json"}
	for _, name := range RequiredGraphDistFiles {
		files = append(files, graphDist+"/"+name)
	}
	return files
}()
var RequiredLicenseFiles = []string{"LICENSE", "NOTICE", "THIRD_PARTY_LICENSES.md"}
var SecretMarkers = []string{"Bearer ", "X-Api-Key", "management.token", "owner.token", ".local/"}
var secretPrefix = regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9_])sk-`)

func jsonObject(raw []byte) (map[string]any, error) {
	invalid := errors.New("expected a single valid JSON object")
	if !utf8.Valid(raw) {
		return nil, invalid
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	value, err := jsonValue(decoder, 0)
	object, ok := value.(map[string]any)
	if err != nil || !ok {
		return nil, invalid
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, invalid
	}
	return object, nil
}

func jsonValue(decoder *json.Decoder, depth int) (any, error) {
	if depth >= 10000 {
		return nil, errors.New("JSON nesting limit exceeded")
	}
	token, err := decoder.Token()
	if err != nil || (token != json.Delim('{') && token != json.Delim('[')) {
		return token, err
	}
	var array []any
	var object map[string]any
	if token == json.Delim('{') {
		object = make(map[string]any)
	} else {
		array = []any{}
	}
	for decoder.More() {
		var name string
		if object != nil {
			key, err := decoder.Token()
			if err != nil {
				return nil, err
			}
			name = key.(string) // Decoder.Token requires a string key at this position.
			if _, exists := object[name]; exists {
				return nil, errors.New("duplicate JSON key")
			}
		}
		value, err := jsonValue(decoder, depth+1)
		if err != nil {
			return nil, err
		}
		if object != nil {
			object[name] = value
		} else {
			array = append(array, value)
		}
	}
	_, err = decoder.Token()
	if object != nil {
		return object, err
	}
	return array, err
}

func checkOutputPrivacy(raw string, payload map[string]any, extraMarkers []string) error {
	var encoded bytes.Buffer
	if err := encodeJSON(&encoded, payload, "", false); err != nil {
		return err
	}
	private := errors.New("JSON output contains a private value or path")
	markers := slices.Concat(SecretMarkers, extraMarkers)
	for _, output := range []string{raw, encoded.String()} {
		folded := strings.ToLower(output)
		if secretPrefix.MatchString(output) || slices.ContainsFunc(markers, func(marker string) bool {
			return marker != "" && strings.Contains(folded, strings.ToLower(marker))
		}) {
			return private
		}
	}
	return nil
}

func readJSONObject(path string) (map[string]any, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return jsonObject(raw)
}

func validAsset(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode().IsRegular() && info.Size() > 0
}

func sha256File(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.CopyBuffer(hash, file, make([]byte, 1<<20)); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", hash.Sum(nil)), nil
}

func valueOr(object map[string]any, key string, fallback any) any {
	if value, ok := object[key]; ok {
		return value
	}
	return fallback
}

func manifestString(object map[string]any, key string) string {
	return strings.TrimSpace(pythonString(valueOr(object, key, "")))
}

func pythonString(value any) string {
	switch value {
	case nil:
		return "None"
	case true:
		return "True"
	case false:
		return "False"
	default:
		return fmt.Sprint(value)
	}
}

func readReleaseManifest(root string) (map[string]any, error) {
	path := filepath.Join(root, "mygo.json")
	if !isRegular(path, false) {
		return nil, fmt.Errorf("missing mygo.json: %s", path)
	}
	return readJSONObject(path)
}

func loadReleaseManifest(root string) (map[string]string, error) {
	cfg, err := readReleaseManifest(root)
	if err != nil {
		return nil, err
	}
	macOS, _ := cfg["macos"].(map[string]any)
	version, slug, name := manifestString(cfg, "version"), manifestString(cfg, "slug"), manifestString(cfg, "name")
	minimum, signing := manifestString(macOS, "minimumSystemVersion"), manifestString(macOS, "signingIdentity")
	switch {
	case version == "" || version == "0.0.1":
		return nil, fmt.Errorf("mygo.json version must be set to release version, got %q", version)
	case slug == "":
		return nil, errors.New("mygo.json slug is required")
	case minimum != "26.0":
		return nil, fmt.Errorf("mygo.json macos.minimumSystemVersion expected %q, got %q", "26.0", minimum)
	}
	return map[string]string{
		"name": cmp.Or(name, "Memlane"), "slug": slug, "version": version,
		"minimum_system_version": minimum, "signing_identity": cmp.Or(signing, "-"),
	}, nil
}

func verifyLicenseSources(root string) ([]string, error) {
	cfg, err := readReleaseManifest(root)
	if err != nil {
		return nil, err
	}
	resources, _ := cfg["resources"].([]any)
	for _, check := range []struct {
		diagnostic string
		valid      func(string) bool
	}{
		{"mygo.json resources must declare license files", func(name string) bool { return slices.Contains(resources, any(name)) }},
		{"missing or invalid license files", func(name string) bool { return validAsset(filepath.Join(root, name)) }},
	} {
		if missing := failingItems(RequiredLicenseFiles, check.valid); len(missing) != 0 {
			return nil, fmt.Errorf("%s: %s", check.diagnostic, strings.Join(missing, ", "))
		}
	}
	return slices.Clone(RequiredLicenseFiles), nil
}

func verifyBundledLicenses(appPath, sourceRoot string) (map[string]string, error) {
	digests := make(map[string]string)
	for _, name := range RequiredLicenseFiles {
		rel := filepath.Join("Contents", "Resources", name)
		bundled := filepath.Join(appPath, rel)
		if !isRegular(bundled, false) {
			return nil, fmt.Errorf("license file not bundled in app: %s", rel)
		}
		digest, err := sha256File(bundled)
		if err != nil {
			return nil, err
		}
		expected, err := sha256File(filepath.Join(sourceRoot, name))
		if err != nil {
			return nil, err
		}
		if digest != expected {
			return nil, fmt.Errorf("bundled license file differs from source: %s", name)
		}
		digests[name] = digest
	}
	return digests, nil
}

func failingItems(items []string, valid func(string) bool) []string {
	return slices.DeleteFunc(slices.Clone(items), valid)
}

func graphManifest(path string) (map[string]any, error) {
	manifest, err := readJSONObject(path)
	if err != nil {
		return nil, fmt.Errorf("invalid graph %s: %w", filepath.Base(path), err)
	}
	return manifest, nil
}

func verifyGraphAssets(root string) ([]string, error) {
	dir := filepath.Join(root, graphDist)
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() {
		return nil, fmt.Errorf("missing or invalid embedded graph assets directory: %s", dir)
	}
	if missing := failingItems(RequiredGraphFiles, func(rel string) bool { return validAsset(filepath.Join(root, rel)) }); len(missing) != 0 {
		return nil, fmt.Errorf("missing or invalid embedded graph assets: %s", strings.Join(missing, ", "))
	}
	manifest, err := graphManifest(filepath.Join(dir, "assets.json"))
	if err != nil {
		return nil, err
	}
	if manifest["protocol"] != json.Number("1") || manifestString(manifest, "upstream") == "" {
		return nil, errors.New("invalid graph assets.json protocol or upstream metadata")
	}
	files, _ := manifest["files"].(map[string]any)
	if len(files) == 0 {
		return nil, errors.New("graph assets.json missing files digest map")
	}
	if missing := failingItems(RequiredGraphDistFiles, func(name string) bool { _, ok := files[name]; return ok }); len(missing) != 0 {
		slices.Sort(missing)
		return nil, fmt.Errorf("graph assets.json missing required entries: %s", strings.Join(missing, ", "))
	}
	for _, name := range slices.Sorted(maps.Keys(files)) {
		if name == "" || name == "." || filepath.Base(name) != name || strings.ContainsAny(name, "/\\") {
			return nil, fmt.Errorf("invalid graph asset filename in assets.json: %q", name)
		}
		expected, ok := files[name].(string)
		if !ok || len(expected) != 64 {
			return nil, fmt.Errorf("invalid sha256 digest in assets.json for %s", name)
		}
		target := filepath.Join(dir, name)
		if !validAsset(target) {
			return nil, fmt.Errorf("missing or invalid graph asset listed in assets.json: %s", name)
		}
		digest, err := sha256File(target)
		if err != nil {
			return nil, err
		}
		if digest != expected {
			return nil, fmt.Errorf("graph asset sha256 mismatch for %s: got %s, expected %s", name, digest, expected)
		}
	}
	build, err := graphManifest(filepath.Join(dir, "build.json"))
	if err != nil {
		return nil, err
	}
	missingLicenses, ok := build["missingLicenseTexts"].([]any)
	if !ok || len(missingLicenses) > 0 {
		return nil, fmt.Errorf("graph build.json has unresolved missingLicenseTexts: %v", build["missingLicenseTexts"])
	}
	return slices.Clone(RequiredGraphFiles), nil
}

func plistElement(decoder *xml.Decoder) (xml.Token, error) {
	for {
		token, err := decoder.Token()
		if err != nil {
			return nil, err
		}
		switch value := token.(type) {
		case xml.StartElement, xml.EndElement:
			return token, nil
		case xml.CharData:
			if strings.TrimSpace(string(value)) != "" {
				return nil, errors.New("unexpected plist text")
			}
		}
	}
}

func plistStrings(raw []byte) (map[string]string, error) {
	decoder := xml.NewDecoder(bytes.NewReader(raw))
	invalid := errors.New("expected a plist dictionary")
	for _, name := range []string{"plist", "dict"} {
		token, err := plistElement(decoder)
		start, ok := token.(xml.StartElement)
		if err != nil || !ok || start.Name.Local != name {
			return nil, invalid
		}
	}
	values := make(map[string]string)
	for {
		token, err := plistElement(decoder)
		if err != nil {
			return nil, err
		}
		if end, ok := token.(xml.EndElement); ok && end.Name.Local == "dict" {
			break
		}
		key, ok := token.(xml.StartElement)
		if !ok || key.Name.Local != "key" {
			return nil, invalid
		}
		var name string
		if err := decoder.DecodeElement(&name, &key); err != nil {
			return nil, err
		}
		token, err = plistElement(decoder)
		value, ok := token.(xml.StartElement)
		if err != nil || !ok {
			return nil, invalid
		}
		if value.Name.Local == "string" {
			var text string
			if err := decoder.DecodeElement(&text, &value); err != nil {
				return nil, err
			}
			values[name] = text
		} else {
			delete(values, name)
			if err := decoder.Skip(); err != nil {
				return nil, err
			}
		}
	}
	token, err := plistElement(decoder)
	end, ok := token.(xml.EndElement)
	if err != nil || !ok || end.Name.Local != "plist" {
		return nil, invalid
	}
	if _, err := plistElement(decoder); err != io.EOF {
		return nil, invalid
	}
	return values, nil
}

func readPlist(appPath string, release bool) ([]byte, error) {
	path := filepath.Join(appPath, "Contents", "Info.plist")
	if release && !isRegular(path, false) {
		return nil, fmt.Errorf("missing bundle Info.plist: %s", path)
	}
	raw, err := os.ReadFile(path)
	if err != nil || !bytes.HasPrefix(raw, []byte("bplist")) {
		return raw, err
	}
	plutil, label := "plutil", path
	if release {
		plutil, label = "/usr/bin/plutil", "bundle Info.plist"
	}
	raw, err = exec.Command(plutil, "-convert", "xml1", "-o", "-", path).Output()
	if err != nil {
		return nil, fmt.Errorf("convert %s: %w", label, err)
	}
	return raw, nil
}

func verifyInfoPlist(appPath, expectedVersion, expectedMinMacOS string) (map[string]string, error) {
	raw, err := readPlist(appPath, true)
	if err != nil {
		return nil, err
	}
	info, err := plistStrings(raw)
	if err != nil {
		return nil, err
	}
	version := strings.TrimSpace(info["CFBundleShortVersionString"])
	minimum := strings.TrimSpace(info["LSMinimumSystemVersion"])
	switch {
	case version != expectedVersion:
		return nil, fmt.Errorf("CFBundleShortVersionString=%q != expected %q", version, expectedVersion)
	case minimum != expectedMinMacOS:
		return nil, fmt.Errorf("LSMinimumSystemVersion=%q != expected %q", minimum, expectedMinMacOS)
	}
	return map[string]string{"bundle_identifier": info["CFBundleIdentifier"], "short_version": version, "minimum_system_version": minimum, "executable": info["CFBundleExecutable"]}, nil
}

type doctorDeps struct {
	run  func(context.Context, *exec.Cmd) (string, string, int, error)
	now  func() time.Time
	user string
}

func captureCommand(cmd *exec.Cmd) (string, string, int, error) {
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	code, err := commandExit(cmd.Run(), 0)
	return stdout.String(), stderr.String(), code, err
}

func verifyPackagedCLIDoctor(executable, expectedVersion string) (map[string]any, error) {
	return probeDoctor(executable, expectedVersion, doctorDeps{func(_ context.Context, cmd *exec.Cmd) (string, string, int, error) {
		return captureCommand(cmd)
	}, time.Now, os.Getenv("USER")})
}

func probeDoctor(executable, expectedVersion string, deps doctorDeps) (map[string]any, error) {
	temporary, err := os.MkdirTemp("", "memlane-cli-doctor-check-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(temporary)
	workDir, err := filepath.EvalSymlinks(temporary)
	if err != nil {
		return nil, err
	}
	absolute, err := filepath.Abs(executable)
	if err != nil {
		return nil, err
	}
	started := deps.now()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, absolute, "doctor", "--json")
	cmd.Dir = workDir
	cmd.Env = []string{"HOME=" + workDir, "TMPDIR=" + workDir, "PATH=/bin:/usr/bin"}
	cmd.WaitDelay = 100 * time.Millisecond
	stdout, stderr, code, err := deps.run(ctx, cmd)
	elapsed := deps.now().Sub(started)
	switch {
	case ctx.Err() == context.DeadlineExceeded || errors.Is(err, context.DeadlineExceeded):
		return nil, errors.New("packaged doctor timed out")
	case err != nil || !utf8.ValidString(stdout) || !utf8.ValidString(stderr):
		return nil, errors.New("could not execute packaged doctor or decode its output")
	case elapsed >= 5*time.Second:
		return nil, errors.New("packaged doctor took at least 5 seconds")
	case stderr != "":
		return nil, errors.New("packaged doctor stderr must be empty")
	case code != 10:
		return nil, fmt.Errorf("packaged doctor exited %d, expected 10", code)
	}
	payload, err := jsonObject([]byte(stdout))
	if err != nil {
		return nil, err
	}
	markers := []string{temporary, workDir}
	if deps.user != "" {
		markers = append(markers, "/Users/"+deps.user)
	}
	if err := checkOutputPrivacy(stdout, payload, markers); err != nil {
		return nil, err
	}
	if payload["schema_version"] != json.Number("1") || payload["command"] != "doctor" ||
		payload["exit_code"] != json.Number("10") || payload["status"] != "action_required" || payload["ok"] != false {
		return nil, errors.New("packaged doctor returned an unexpected JSON envelope")
	}
	app, ok := valueOr(payload, "app", map[string]any{}).(map[string]any)
	if !ok {
		return nil, errors.New("packaged doctor returned invalid app metadata")
	}
	if expectedVersion != "" && app["version"] != expectedVersion {
		return nil, errors.New("packaged doctor app version does not match the manifest")
	}
	return map[string]any{"status": "passed", "exit_code": 10, "elapsed_s": math.RoundToEven(elapsed.Seconds()*1000) / 1000,
		"schema_version": 1, "bundled_runtime_hash": valueOr(app, "bundled_runtime_hash", ""), "version": valueOr(app, "version", "")}, nil
}

type commandRunner func(*exec.Cmd) (int, error)

func streamCommand(stdout io.Writer) commandRunner {
	return func(cmd *exec.Cmd) (int, error) {
		cmd.Stdout, cmd.Stderr = stdout, os.Stderr
		return commandExit(cmd.Run(), 0)
	}
}

var releaseSmokeArgs = []string{"test", "-count=1", "-run", "TestReleaseContractSmoke", "./cmd/memlane"}

func contractSmoke(executable, expectedVersion, repoRoot string, environ []string, run commandRunner) (int, map[string]any, error) {
	executable, err := expandUserHome(executable)
	if err != nil {
		return 1, nil, err
	}
	absolute, err := filepath.Abs(executable)
	if err != nil {
		return 1, nil, err
	}
	cmd := commandIn(repoRoot, "sh", append([]string{filepath.Join(repoRoot, "scripts/go.sh")}, releaseSmokeArgs...)...)
	cmd.Env = slices.DeleteFunc(slices.Clone(environ), func(entry string) bool {
		key, _, _ := strings.Cut(entry, "=")
		return key == "MEMLANE_RELEASE_SMOKE_BIN" || key == "MEMLANE_RELEASE_SMOKE_VERSION"
	})
	cmd.Env = append(cmd.Env, "MEMLANE_RELEASE_SMOKE_BIN="+absolute)
	if expectedVersion != "" {
		cmd.Env = append(cmd.Env, "MEMLANE_RELEASE_SMOKE_VERSION="+expectedVersion)
	}
	code, err := run(cmd)
	return code, map[string]any{"status": executionStatus(code == 0 && err == nil), "returncode": code}, err
}

func normalizeDMGFilename(platformDir, slug, name, version, arch string) (string, error) {
	canonical := fmt.Sprintf("%s-%s-%s.dmg", name, version, arch)
	raw := fmt.Sprintf("%s-%s-%s.dmg", slug, version, arch)
	target := filepath.Join(platformDir, canonical)
	entries, err := os.ReadDir(platformDir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	hasName := func(name string) bool {
		return slices.ContainsFunc(entries, func(entry os.DirEntry) bool { return entry.Name() == name })
	}
	if hasName(canonical) {
		return target, nil
	}
	if !hasName(raw) {
		return "", fmt.Errorf("expected DMG not found in %s: tried %q and %q: %w", platformDir, canonical, raw, fs.ErrNotExist)
	}
	source := filepath.Join(platformDir, raw)
	temporary := filepath.Join(platformDir, fmt.Sprintf(".rename-%d-%s", os.Getpid(), canonical))
	if err := os.Rename(source, temporary); err != nil {
		return "", err
	}
	if err := os.Rename(temporary, target); err != nil {
		return "", errors.Join(err, os.Rename(temporary, source))
	}
	return target, nil
}

var sumsMutex sync.Mutex

func writeSHA256Sums(platformDir string, targets []string) (string, map[string]string, error) {
	sums := make(map[string]string, len(targets))
	var lines strings.Builder
	for _, target := range targets {
		digest, err := sha256File(target)
		if err != nil {
			return "", nil, err
		}
		name := filepath.Base(target)
		sums[name] = digest
		fmt.Fprintf(&lines, "%s  %s\n", digest, name)
	}
	sumsMutex.Lock()
	defer sumsMutex.Unlock()
	temporary := filepath.Join(platformDir, fmt.Sprintf(".SHA256SUMS.%d.tmp", os.Getpid()))
	file, err := os.OpenFile(temporary, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0666)
	if err != nil {
		return "", nil, err
	}
	defer os.Remove(temporary)
	_, writeErr := io.WriteString(file, lines.String())
	syncErr := file.Sync()
	if err := errors.Join(writeErr, syncErr, file.Close()); err != nil {
		return "", nil, err
	}
	path := filepath.Join(platformDir, checksumName)
	if err := os.Rename(temporary, path); err != nil {
		return "", nil, err
	}
	return path, sums, nil
}

func commandDetail(stdout, stderr string, code int, err error) string {
	if detail := cmp.Or(strings.TrimSpace(stderr), strings.TrimSpace(stdout)); detail != "" {
		return detail
	}
	if err != nil {
		return err.Error()
	}
	return fmt.Sprintf("exit %d", code)
}

func resolveGitCommit(repoRoot, gitRef string) (string, error) {
	stdout, err := verifiedOutput(commandIn(repoRoot, "git", "rev-parse", "--verify", "--end-of-options", gitRef+"^{commit}"), fmt.Sprintf("cannot resolve git ref %q", gitRef))
	return strings.TrimSpace(stdout), err
}

func withWorktreeForRef(repoRoot, commit string, use func(string) error) (err error) {
	temporary, err := os.MkdirTemp("", "memlane-release-wt-*")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(temporary)) }()
	resolved, err := filepath.EvalSymlinks(temporary)
	if err != nil {
		return err
	}
	wt := filepath.Join(resolved, "repo")
	worktree := func(action string, args ...string) error {
		cmd := commandIn(repoRoot, "git", append([]string{"worktree", action}, args...)...)
		_, err := verifiedOutput(cmd, "git worktree "+action+" failed")
		return err
	}
	if err := worktree("add", "--detach", wt, commit); err != nil {
		return err
	}
	var linked []string
	defer func() {
		for _, link := range linked {
			err = errors.Join(err, os.Remove(link))
		}
		err = errors.Join(err, worktree("remove", "--force", wt))
	}()
	root, err := filepath.Abs(repoRoot)
	if err != nil {
		return err
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return err
	}
	wtCache := filepath.Join(wt, ".cache")
	info, err := os.Lstat(wtCache)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if err := os.Mkdir(wtCache, 0755); err != nil {
			return err
		}
	case err != nil:
		return err
	case !info.IsDir():
		return fmt.Errorf("worktree cache is not a directory: %s", wtCache)
	}
	for _, name := range []string{".local", filepath.Join(".cache", "go-build")} {
		source, target := filepath.Join(root, name), filepath.Join(wt, name)
		_, sourceErr := os.Stat(source)
		_, targetErr := os.Lstat(target)
		if sourceErr == nil && errors.Is(targetErr, fs.ErrNotExist) {
			if err := os.Symlink(source, target); err != nil {
				return err
			}
			linked = append(linked, target)
		}
	}
	return use(wt)
}

func verifyCommand(args []string) error {
	_, err := verifiedOutput(exec.Command(args[0], args[1:]...), args[0]+" verify failed")
	return err
}

type buildOptions struct {
	outDir, platform, gitRef                 string
	skipDMG, skipContractSmoke, dryRun, json bool
}

func parseBuildOptions(args []string, output io.Writer) (buildOptions, error) {
	var opts buildOptions
	flags := flag.NewFlagSet("build-release", flag.ContinueOnError)
	flags.SetOutput(output)
	flags.StringVar(&opts.outDir, "out-dir", "", "Output directory (defaults to build/release-v<version>).")
	flags.StringVar(&opts.platform, "platform", "darwin/arm64", "Target GOOS/GOARCH.")
	flags.StringVar(&opts.gitRef, "git-ref", "", "Build from a clean detached git worktree at this ref.")
	flags.BoolVar(&opts.skipDMG, "skip-dmg", false, "Skip DMG creation.")
	flags.BoolVar(&opts.skipContractSmoke, "skip-contract-smoke", false, "Skip local Level 0 contract smoke.")
	flags.BoolVar(&opts.dryRun, "dry-run", false, "Validate inputs and print the planned command.")
	flags.BoolVar(&opts.json, "json", false, "Emit machine-readable JSON.")
	if err := flags.Parse(args); err != nil {
		return opts, err
	}
	if flags.NArg() != 0 {
		return opts, fmt.Errorf("unexpected arguments: %s", strings.Join(flags.Args(), " "))
	}
	opts.gitRef = strings.TrimSpace(opts.gitRef)
	return opts, nil
}

type buildDeps struct {
	prepareSDK func(string, string) (string, error)
	build      commandRunner
	verify     func([]string) error
	doctor     func(string, string) (map[string]any, error)
	smoke      func(string, string, string) (int, map[string]any, error)
}

func runBuild(repoRoot string, opts buildOptions, deps buildDeps) (code int, receipt map[string]any, err error) {
	if opts.gitRef == "" {
		return executeBuild(repoRoot, repoRoot, "", opts, deps)
	}
	code = 1
	commit, err := resolveGitCommit(repoRoot, opts.gitRef)
	if err != nil {
		return code, nil, err
	}
	err = withWorktreeForRef(repoRoot, commit, func(buildRoot string) error {
		code, receipt, err = executeBuild(repoRoot, buildRoot, commit, opts, deps)
		return err
	})
	return code, receipt, err
}

func executeBuild(repoRoot, buildRoot, commit string, opts buildOptions, deps buildDeps) (int, map[string]any, error) {
	manifest, err := loadReleaseManifest(buildRoot)
	if err != nil {
		return 1, nil, err
	}
	graphFiles, err := verifyGraphAssets(buildRoot)
	if err != nil {
		return 1, nil, err
	}
	licenses, err := verifyLicenseSources(buildRoot)
	if err != nil {
		return 1, nil, err
	}
	if deps.prepareSDK == nil {
		deps.prepareSDK = prepareMyGoSDK
	}
	modfile, err := deps.prepareSDK(buildRoot, filepath.Join(buildRoot, sdkManifestPath))
	if err != nil {
		return 1, nil, err
	}
	outDir := opts.outDir
	if outDir == "" {
		outDir = filepath.Join(repoRoot, "build", "release-v"+manifest["version"])
	} else if !filepath.IsAbs(outDir) {
		prefix, suffix, err := resolvePrefix(filepath.Join(repoRoot, outDir), false)
		if err != nil {
			return 1, nil, err
		}
		outDir = filepath.Join(prefix, suffix)
	}
	_, arch, hasArch := strings.Cut(opts.platform, "/")
	if !hasArch {
		arch = "arm64"
	}
	platformDir := filepath.Join(outDir, strings.ReplaceAll(opts.platform, "/", "-"))
	appPath := filepath.Join(platformDir, manifest["name"]+".app")
	dmgPath := ""
	if !opts.skipDMG {
		dmgPath = filepath.Join(platformDir, fmt.Sprintf("%s-%s-%s.dmg", manifest["name"], manifest["version"], arch))
	}
	args := []string{"sh", filepath.Join(buildRoot, "scripts/go.sh"), "tool", "mygo", "build", "-platform", opts.platform, "-o", outDir, "-sign", manifest["signing_identity"], "-skip-notarize"}
	if opts.skipDMG {
		args = append(args, "-skip-dmg")
	}
	receipt := map[string]any{"dry_run": opts.dryRun}
	if opts.gitRef != "" {
		receipt["git_ref"], receipt["commit"] = opts.gitRef, commit
	}
	if !opts.dryRun {
		if err := os.MkdirAll(outDir, 0755); err != nil {
			return 1, nil, err
		}
		code, err := deps.build(commandIn(buildRoot, args[0], args[1:]...))
		if err != nil {
			return 1, nil, err
		}
		if code != 0 {
			receipt["status"], receipt["returncode"], receipt["command"] = "build_failed", code, args
			return code, receipt, nil
		}
	}
	maps.Copy(receipt, map[string]any{"manifest": manifest, "modfile": modfile, "out_dir": outDir, "platform_dir": platformDir})
	if opts.dryRun {
		maps.Copy(receipt, map[string]any{
			"status": "dry_run", "graph_assets": graphFiles, "license_files": licenses,
			"command": args, "planned_app": appPath, "planned_dmg": dmgPath, "planned_checksums": filepath.Join(platformDir, checksumName),
		})
		return 0, receipt, nil
	}
	plist, err := verifyInfoPlist(appPath, manifest["version"], manifest["minimum_system_version"])
	if err != nil {
		return 1, nil, err
	}
	bundledLicenses, err := verifyBundledLicenses(appPath, buildRoot)
	if err != nil {
		return 1, nil, err
	}
	if err := deps.verify([]string{"codesign", "--verify", "--deep", "--strict", appPath}); err != nil {
		return 1, nil, err
	}
	executableName := plist["executable"]
	if !validExecutableName(executableName) {
		return 1, nil, errors.New("invalid CFBundleExecutable")
	}
	executable := filepath.Join(appPath, "Contents", "MacOS", executableName)
	doctor, err := deps.doctor(executable, manifest["version"])
	if err != nil {
		return 1, nil, err
	}
	smoke := map[string]any{"status": "skipped", "returncode": 0}
	if !opts.skipContractSmoke {
		code, result, err := deps.smoke(executable, manifest["version"], buildRoot)
		if err != nil {
			return 1, nil, err
		}
		if code != 0 {
			return 1, nil, fmt.Errorf("local contract smoke failed (exit %d)", code)
		}
		smoke = result
	}
	target := executable
	if !opts.skipDMG {
		dmgPath, err = normalizeDMGFilename(platformDir, manifest["slug"], manifest["name"], manifest["version"], arch)
		if err != nil {
			return 1, nil, err
		}
		if err := deps.verify([]string{"hdiutil", "verify", dmgPath}); err != nil {
			return 1, nil, err
		}
		target = dmgPath
	}
	sumsPath, sums, err := writeSHA256Sums(platformDir, []string{target})
	if err != nil {
		return 1, nil, err
	}
	maps.Copy(receipt, map[string]any{
		"status": "ok", "app_path": appPath, "dmg_path": dmgPath, "checksums_path": sumsPath,
		"sha256sums": sums, "info_plist": plist, "bundled_licenses": bundledLicenses,
		"packaged_cli_doctor": doctor, "contract_smoke": smoke,
	})
	return 0, receipt, nil
}

func findRepoRoot() (string, error) {
	root := findReleaseRoot(false, true)
	if root == "" {
		return "", errors.New("could not locate the Memlane repository (go.mod and mygo.json)")
	}
	return root, nil
}

func runBuildRelease(args []string) int {
	opts, err := parseBuildOptions(args, os.Stderr)
	if err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return printError(os.Stderr, 2, err)
	}
	root, err := findRepoRoot()
	if err != nil {
		return reportError(os.Stderr, err)
	}
	stdout := os.Stdout
	if opts.json {
		stdout = os.Stderr
	}
	stream := streamCommand(stdout)
	smoke := func(executable, version, repo string) (int, map[string]any, error) {
		return contractSmoke(executable, version, repo, os.Environ(), stream)
	}
	deps := buildDeps{prepareMyGoSDK, stream, verifyCommand, verifyPackagedCLIDoctor, smoke}
	code, result, err := runBuild(root, opts, deps)
	if err != nil {
		return reportError(os.Stderr, err)
	}
	if opts.json {
		return writeCommandReport(os.Stdout, os.Stderr, result, false, code)
	}
	manifest, _ := result["manifest"].(map[string]string)
	fmt.Printf("Memlane release build [%s]: version=%s\n", result["status"], manifest["version"])
	for _, item := range []struct{ key, label string }{{"dmg_path", "DMG"}, {"checksums_path", "SHA256SUMS"}} {
		if path, _ := result[item.key].(string); path != "" {
			fmt.Printf("  %s: %s\n", item.label, path)
		}
	}
	return code
}
