package release

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"encoding/xml"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"
)

// PrepareSDKFunc optionally supplies the patched SDK modfile for the CLI.
var PrepareSDKFunc func(root, manifestPath string) (string, error)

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
	if err != nil {
		return nil, err
	}
	switch token {
	case json.Delim('{'):
		object := make(map[string]any)
		for decoder.More() {
			key, err := decoder.Token()
			if err != nil {
				return nil, err
			}
			name, ok := key.(string)
			if !ok {
				return nil, errors.New("invalid JSON key")
			}
			if _, exists := object[name]; exists {
				return nil, errors.New("duplicate JSON key")
			}
			value, err := jsonValue(decoder, depth+1)
			if err != nil {
				return nil, err
			}
			object[name] = value
		}
		_, err := decoder.Token()
		return object, err
	case json.Delim('['):
		array := []any{}
		for decoder.More() {
			value, err := jsonValue(decoder, depth+1)
			if err != nil {
				return nil, err
			}
			array = append(array, value)
		}
		_, err := decoder.Token()
		return array, err
	default:
		return token, nil
	}
}

func checkOutputPrivacy(raw string, payload map[string]any, extraMarkers []string) error {
	var encoded bytes.Buffer
	encoder := json.NewEncoder(&encoded)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(payload); err != nil {
		return err
	}
	private := errors.New("JSON output contains a private value or path")
	markers := append(append([]string(nil), SecretMarkers...), extraMarkers...)
	for _, output := range []string{raw, encoded.String()} {
		if secretPrefix.MatchString(output) {
			return private
		}
		folded := strings.ToLower(output)
		for _, marker := range markers {
			if marker != "" && strings.Contains(folded, strings.ToLower(marker)) {
				return private
			}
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

func regularFile(path string, nonEmpty bool) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode().IsRegular() && (!nonEmpty || info.Size() > 0)
}

func validAsset(path string) bool { return regularFile(path, true) }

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

func loadReleaseManifest(root string) (map[string]string, error) {
	path := filepath.Join(root, "mygo.json")
	if !regularFile(path, false) {
		return nil, fmt.Errorf("missing mygo.json: %s", path)
	}
	cfg, err := readJSONObject(path)
	if err != nil {
		return nil, err
	}
	macOS, _ := cfg["macos"].(map[string]any)
	version, slug, name := manifestString(cfg, "version"), manifestString(cfg, "slug"), manifestString(cfg, "name")
	minimum, signing := manifestString(macOS, "minimumSystemVersion"), manifestString(macOS, "signingIdentity")
	if version == "" || version == "0.0.1" {
		return nil, fmt.Errorf("mygo.json version must be set to release version, got %q", version)
	}
	if slug == "" {
		return nil, errors.New("mygo.json slug is required")
	}
	if minimum != "26.0" {
		return nil, fmt.Errorf("mygo.json macos.minimumSystemVersion expected %q, got %q", "26.0", minimum)
	}
	if name == "" {
		name = "Memlane"
	}
	if signing == "" {
		signing = "-"
	}
	return map[string]string{"name": name, "slug": slug, "version": version, "minimum_system_version": minimum, "signing_identity": signing}, nil
}

func verifyLicenseSources(root string) ([]string, error) {
	path := filepath.Join(root, "mygo.json")
	if !regularFile(path, false) {
		return nil, fmt.Errorf("missing mygo.json: %s", path)
	}
	cfg, err := readJSONObject(path)
	if err != nil {
		return nil, err
	}
	resources, _ := cfg["resources"].([]any)
	declared := make(map[string]bool)
	for _, resource := range resources {
		if name, ok := resource.(string); ok {
			declared[name] = true
		}
	}
	var missing, invalid []string
	for _, name := range RequiredLicenseFiles {
		if !declared[name] {
			missing = append(missing, name)
		}
		if !validAsset(filepath.Join(root, name)) {
			invalid = append(invalid, name)
		}
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("mygo.json resources must declare license files: %s", strings.Join(missing, ", "))
	}
	if len(invalid) > 0 {
		return nil, fmt.Errorf("missing or invalid license files: %s", strings.Join(invalid, ", "))
	}
	return append([]string(nil), RequiredLicenseFiles...), nil
}

func verifyBundledLicenses(appPath, sourceRoot string) (map[string]string, error) {
	digests := make(map[string]string)
	for _, name := range RequiredLicenseFiles {
		rel := filepath.Join("Contents", "Resources", name)
		bundled := filepath.Join(appPath, rel)
		if !regularFile(bundled, false) {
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
	var missing []string
	for _, rel := range RequiredGraphFiles {
		if !validAsset(filepath.Join(root, rel)) {
			missing = append(missing, rel)
		}
	}
	if len(missing) > 0 {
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
	for _, name := range RequiredGraphDistFiles {
		if _, ok := files[name]; !ok {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return nil, fmt.Errorf("graph assets.json missing required entries: %s", strings.Join(missing, ", "))
	}
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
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
	return append([]string(nil), RequiredGraphFiles...), nil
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

func verifyInfoPlist(appPath, expectedVersion, expectedMinMacOS string) (map[string]string, error) {
	path := filepath.Join(appPath, "Contents", "Info.plist")
	if !regularFile(path, false) {
		return nil, fmt.Errorf("missing bundle Info.plist: %s", path)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if bytes.HasPrefix(raw, []byte("bplist")) {
		raw, err = exec.Command("/usr/bin/plutil", "-convert", "xml1", "-o", "-", path).Output()
		if err != nil {
			return nil, fmt.Errorf("convert bundle Info.plist: %w", err)
		}
	}
	info, err := plistStrings(raw)
	if err != nil {
		return nil, err
	}
	version := strings.TrimSpace(info["CFBundleShortVersionString"])
	minimum := strings.TrimSpace(info["LSMinimumSystemVersion"])
	if version != expectedVersion {
		return nil, fmt.Errorf("CFBundleShortVersionString=%q != expected %q", version, expectedVersion)
	}
	if minimum != expectedMinMacOS {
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
	code, err := commandExit(cmd.Run())
	return stdout.String(), stderr.String(), code, err
}

func commandExit(err error) (int, error) {
	if err == nil {
		return 0, nil
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			return -int(status.Signal()), nil
		}
		return exit.ExitCode(), nil
	}
	return 1, err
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
	if ctx.Err() == context.DeadlineExceeded || errors.Is(err, context.DeadlineExceeded) {
		return nil, errors.New("packaged doctor timed out")
	}
	if err != nil || !utf8.ValidString(stdout) || !utf8.ValidString(stderr) {
		return nil, errors.New("could not execute packaged doctor or decode its output")
	}
	if elapsed >= 5*time.Second {
		return nil, errors.New("packaged doctor took at least 5 seconds")
	}
	if stderr != "" {
		return nil, errors.New("packaged doctor stderr must be empty")
	}
	if code != 10 {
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

func runStreamingCommand(cmd *exec.Cmd) (int, error) {
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	return commandExit(cmd.Run())
}

func runLocalContractSmoke(executable, expectedVersion, repoRoot string) (int, map[string]any, error) {
	return contractSmoke(executable, expectedVersion, repoRoot, os.Environ(), runStreamingCommand)
}

func contractSmoke(executable, expectedVersion, repoRoot string, environ []string, run commandRunner) (int, map[string]any, error) {
	if executable == "~" || strings.HasPrefix(executable, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return 1, nil, err
		}
		executable = filepath.Join(home, strings.TrimPrefix(strings.TrimPrefix(executable, "~"), "/"))
	}
	absolute, err := filepath.Abs(executable)
	if err != nil {
		return 1, nil, err
	}
	cmd := exec.Command("sh", filepath.Join(repoRoot, "scripts/go.sh"), "test", "-count=1", "-run", "TestReleaseContractSmoke", "./cmd/memlane")
	cmd.Dir = repoRoot
	for _, value := range environ {
		key, _, _ := strings.Cut(value, "=")
		if key != "MEMLANE_RELEASE_SMOKE_BIN" && key != "MEMLANE_RELEASE_SMOKE_VERSION" {
			cmd.Env = append(cmd.Env, value)
		}
	}
	cmd.Env = append(cmd.Env, "MEMLANE_RELEASE_SMOKE_BIN="+absolute)
	if expectedVersion != "" {
		cmd.Env = append(cmd.Env, "MEMLANE_RELEASE_SMOKE_VERSION="+expectedVersion)
	}
	code, err := run(cmd)
	status := "passed"
	if code != 0 || err != nil {
		status = "failed"
	}
	return code, map[string]any{"status": status, "returncode": code}, err
}

func normalizeDMGFilename(platformDir, slug, name, version, arch string) (string, error) {
	canonical := fmt.Sprintf("%s-%s-%s.dmg", name, version, arch)
	raw := fmt.Sprintf("%s-%s-%s.dmg", slug, version, arch)
	target := filepath.Join(platformDir, canonical)
	entries, err := os.ReadDir(platformDir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	foundRaw := false
	for _, entry := range entries {
		if entry.Name() == canonical {
			return target, nil
		}
		foundRaw = foundRaw || entry.Name() == raw
	}
	if !foundRaw {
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
	path := filepath.Join(platformDir, "SHA256SUMS.txt")
	if err := os.Rename(temporary, path); err != nil {
		return "", nil, err
	}
	return path, sums, nil
}

func gitCommand(root string, args ...string) *exec.Cmd {
	cmd := exec.Command("git", args...)
	cmd.Dir = root
	return cmd
}

func commandDetail(stdout, stderr string, code int, err error) string {
	for _, output := range []string{stderr, stdout} {
		if detail := strings.TrimSpace(output); detail != "" {
			return detail
		}
	}
	if err != nil {
		return err.Error()
	}
	return fmt.Sprintf("exit %d", code)
}

func resolveGitCommit(repoRoot, gitRef string) (string, error) {
	stdout, stderr, code, err := captureCommand(gitCommand(repoRoot, "rev-parse", "--verify", "--end-of-options", gitRef+"^{commit}"))
	if err != nil || code != 0 {
		return "", fmt.Errorf("cannot resolve git ref %q: %s", gitRef, commandDetail(stdout, stderr, code, err))
	}
	return strings.TrimSpace(stdout), nil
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
	stdout, stderr, code, err := captureCommand(gitCommand(repoRoot, "worktree", "add", "--detach", wt, commit))
	if err != nil || code != 0 {
		return fmt.Errorf("git worktree add failed: %s", commandDetail(stdout, stderr, code, err))
	}
	var linked []string
	defer func() {
		for _, link := range linked {
			err = errors.Join(err, os.Remove(link))
		}
		stdout, stderr, code, removeErr := captureCommand(gitCommand(repoRoot, "worktree", "remove", "--force", wt))
		if removeErr != nil || code != 0 {
			err = errors.Join(err, fmt.Errorf("git worktree remove failed: %s", commandDetail(stdout, stderr, code, removeErr)))
		}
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
	stdout, stderr, code, err := captureCommand(exec.Command(args[0], args[1:]...))
	if err != nil || code != 0 {
		return fmt.Errorf("%s verify failed: %s", args[0], commandDetail(stdout, stderr, code, err))
	}
	return nil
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
	code = 1
	if opts.gitRef == "" {
		return executeBuild(repoRoot, repoRoot, "", opts, deps)
	}
	commit, err := resolveGitCommit(repoRoot, opts.gitRef)
	if err != nil {
		return 1, nil, err
	}
	err = withWorktreeForRef(repoRoot, commit, func(buildRoot string) error {
		var buildErr error
		code, receipt, buildErr = executeBuild(repoRoot, buildRoot, commit, opts, deps)
		return buildErr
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
	prepare := deps.prepareSDK
	if prepare == nil {
		prepare = prepareMyGoSDK
	}
	modfile, err := prepare(buildRoot, filepath.Join(buildRoot, "scripts/patches/mygo-antialiased.json"))
	if err != nil {
		return 1, nil, err
	}
	outDir := opts.outDir
	if outDir == "" {
		outDir = filepath.Join(repoRoot, "build", "release-v"+manifest["version"])
	} else if !filepath.IsAbs(outDir) {
		outDir, err = resolveOutputDir(filepath.Join(repoRoot, outDir))
		if err != nil {
			return 1, nil, err
		}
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
		cmd := exec.Command(args[0], args[1:]...)
		cmd.Dir = buildRoot
		code, err := deps.build(cmd)
		if err != nil {
			return 1, nil, err
		}
		if code != 0 {
			receipt["status"], receipt["returncode"], receipt["command"] = "build_failed", code, args
			return code, receipt, nil
		}
	}
	receipt["manifest"], receipt["modfile"], receipt["out_dir"], receipt["platform_dir"] = manifest, modfile, outDir, platformDir
	if opts.dryRun {
		receipt["status"], receipt["graph_assets"], receipt["license_files"] = "dry_run", graphFiles, licenses
		receipt["command"], receipt["planned_app"], receipt["planned_dmg"] = args, appPath, dmgPath
		receipt["planned_checksums"] = filepath.Join(platformDir, "SHA256SUMS.txt")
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
	if executableName == "" || executableName == "." || executableName == ".." || strings.Contains(executableName, "/") {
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
	receipt["status"], receipt["app_path"], receipt["dmg_path"] = "ok", appPath, dmgPath
	receipt["checksums_path"], receipt["sha256sums"], receipt["info_plist"] = sumsPath, sums, plist
	receipt["bundled_licenses"], receipt["packaged_cli_doctor"], receipt["contract_smoke"] = bundledLicenses, doctor, smoke
	return 0, receipt, nil
}

func resolveOutputDir(path string) (string, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	var suffix []string
	for {
		resolved, err := filepath.EvalSymlinks(path)
		if err == nil {
			return filepath.Join(append([]string{resolved}, suffix...)...), nil
		}
		parent := filepath.Dir(path)
		if !errors.Is(err, fs.ErrNotExist) || parent == path {
			return "", err
		}
		suffix = append([]string{filepath.Base(path)}, suffix...)
		path = parent
	}
}

func findRepoRoot() (string, error) {
	cwd, _ := os.Getwd()
	exe, err := os.Executable()
	var executableDir string
	if err == nil {
		if resolved, err := filepath.EvalSymlinks(exe); err == nil {
			exe = resolved
		}
		executableDir = filepath.Dir(exe)
	}
	for _, start := range []string{cwd, executableDir} {
		for dir := start; dir != ""; dir = filepath.Dir(dir) {
			if regularFile(filepath.Join(dir, "go.mod"), false) && regularFile(filepath.Join(dir, "mygo.json"), false) {
				return dir, nil
			}
			if filepath.Dir(dir) == dir {
				break
			}
		}
	}
	return "", errors.New("could not locate the Memlane repository (go.mod and mygo.json)")
}

// RunBuildRelease runs the release build command and prints its receipt.
func RunBuildRelease(args []string) int {
	opts, err := parseBuildOptions(args, os.Stderr)
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	root, err := findRepoRoot()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	stream := runStreamingCommand
	smoke := runLocalContractSmoke
	if opts.json {
		stream = func(cmd *exec.Cmd) (int, error) {
			cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
			return commandExit(cmd.Run())
		}
		smoke = func(executable, version, repo string) (int, map[string]any, error) {
			return contractSmoke(executable, version, repo, os.Environ(), stream)
		}
	}
	deps := buildDeps{PrepareSDKFunc, stream, verifyCommand, verifyPackagedCLIDoctor, smoke}
	code, result, err := runBuild(root, opts, deps)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if opts.json {
		encoder := json.NewEncoder(os.Stdout)
		encoder.SetIndent("", "  ")
		encoder.SetEscapeHTML(false)
		if err := encoder.Encode(result); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
	} else {
		manifest, _ := result["manifest"].(map[string]string)
		fmt.Printf("Memlane release build [%s]: version=%s\n", result["status"], manifest["version"])
		if path, _ := result["dmg_path"].(string); path != "" {
			fmt.Printf("  DMG: %s\n", path)
		}
		if path, _ := result["checksums_path"].(string); path != "" {
			fmt.Printf("  SHA256SUMS: %s\n", path)
		}
	}
	return code
}

type sdkPatch struct {
	Module, Version string
	Files           map[string]struct {
		SHA256       string
		Replacements []struct{ Old, New string }
	}
}

func prepareMyGoSDK(root, manifestPath string) (string, error) {
	manifestBytes, err := os.ReadFile(manifestPath)
	if err != nil {
		return "", err
	}
	var manifest sdkPatch
	if err := json.Unmarshal(manifestBytes, &manifest); err != nil {
		return "", err
	}
	if !filepath.IsLocal(manifest.Module) || !filepath.IsLocal(manifest.Version) ||
		strings.Contains(manifest.Version, "/") || manifest.Files == nil {
		return "", errors.New("invalid MyGo SDK patch manifest")
	}
	projectMod, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		return "", err
	}
	requirement := regexp.MustCompile(`(?m)^\s*(?:require\s+)?` + regexp.QuoteMeta(manifest.Module) + `\s+` + regexp.QuoteMeta(manifest.Version) + `(?:\s|$)`)
	if !requirement.Match(projectMod) {
		return "", errors.New("Project MyGo version changed; review the pinned SDK patch before building")
	}
	sdk := filepath.Join(root, ".local/gopath/pkg/mod", manifest.Module+"@"+manifest.Version)
	parent := filepath.Join(root, ".local/mygo-sdk")
	hash := fmt.Sprintf("%x", sha256.Sum256(manifestBytes))
	target := filepath.Join(parent, manifest.Version+"-"+hash[:12])
	patched := make(map[string][]byte, len(manifest.Files))
	for name, patch := range manifest.Files {
		if !filepath.IsLocal(name) || filepath.Clean(name) != name || name == "." || name == ".prepared" {
			return "", fmt.Errorf("invalid MyGo overlay filename: %q", name)
		}
		source := filepath.Join(sdk, name)
		info, err := os.Stat(source)
		if err != nil || !info.Mode().IsRegular() {
			return "", errors.New("MyGo SDK missing; run the documented bootstrap first")
		}
		data, err := os.ReadFile(source)
		if err != nil {
			return "", err
		}
		if fmt.Sprintf("%x", sha256.Sum256(data)) != patch.SHA256 {
			return "", fmt.Errorf("MyGo overlay input changed: %s; review the pinned patch before building", name)
		}
		if !utf8.Valid(data) {
			return "", fmt.Errorf("invalid UTF-8 in MyGo overlay input: %s", name)
		}
		body := string(data)
		for _, change := range patch.Replacements {
			if strings.Count(body, change.Old) != 1 {
				return "", fmt.Errorf("MyGo overlay context is not unique: %s", name)
			}
			body = strings.Replace(body, change.Old, change.New, 1)
		}
		patched[name] = []byte(body)
	}
	if err := os.MkdirAll(parent, 0755); err != nil {
		return "", err
	}
	lock, err := os.OpenFile(filepath.Join(parent, ".prepare.lock"), os.O_CREATE|os.O_APPEND|os.O_RDWR, 0666)
	if err != nil {
		return "", err
	}
	defer lock.Close()
	for {
		err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if err != nil {
			return "", err
		}
		break
	}
	prepared := filepath.Join(target, ".prepared")
	if _, err := os.Stat(prepared); errors.Is(err, fs.ErrNotExist) {
		if _, err := os.Lstat(target); !errors.Is(err, fs.ErrNotExist) {
			return "", errors.New("Incomplete private MyGo SDK; preserve it and inspect before cleanup")
		}
		if err := stageSDK(sdk, target, manifestBytes, patched); err != nil {
			return "", err
		}
	} else if err != nil {
		return "", err
	}
	patched[".prepared"] = manifestBytes
	for name, expected := range patched {
		actual, err := os.ReadFile(filepath.Join(target, name))
		if err != nil || !bytes.Equal(actual, expected) {
			return "", errors.New("Private MyGo SDK changed after preparation; do not build an unverified copy")
		}
	}
	resolved, err := filepath.EvalSymlinks(target)
	if err != nil {
		return "", err
	}
	resolved, err = filepath.Abs(resolved)
	if err != nil {
		return "", err
	}
	var quoted bytes.Buffer
	encoder := json.NewEncoder(&quoted)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(resolved); err != nil {
		return "", err
	}
	body := string(projectMod) + "\nreplace " + manifest.Module + " => " + quoted.String()
	modfile := filepath.Join(parent, "project-"+filepath.Base(target)+".mod")
	sum, err := os.ReadFile(filepath.Join(root, "go.sum"))
	if err != nil {
		return "", err
	}
	if err := writeChanged(modfile, []byte(body)); err != nil {
		return "", err
	}
	if err := writeChanged(strings.TrimSuffix(modfile, ".mod")+".sum", sum); err != nil {
		return "", err
	}
	return modfile, nil
}

func stageSDK(source, target string, manifest []byte, patched map[string][]byte) error {
	staging, err := os.MkdirTemp(filepath.Dir(target), ".prepare-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(staging)
	copyDir := filepath.Join(staging, "sdk")
	if err := copySDK(source, copyDir, make(map[string]bool)); err != nil {
		return err
	}
	for name, body := range patched {
		if err := writeChanged(filepath.Join(copyDir, name), body); err != nil {
			return err
		}
	}
	if err := writeChanged(filepath.Join(copyDir, ".prepared"), manifest); err != nil {
		return err
	}
	return os.Rename(copyDir, target)
}

func copySDK(source, target string, ancestors map[string]bool) error {
	resolved, err := filepath.EvalSymlinks(source)
	if err != nil {
		return err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return err
	}
	if info.IsDir() {
		if ancestors[resolved] {
			return fmt.Errorf("symlink cycle in MyGo SDK: %s", source)
		}
		ancestors[resolved] = true
		defer delete(ancestors, resolved)
		if err := os.Mkdir(target, 0755); err != nil {
			return err
		}
		if err := os.Chmod(target, 0755); err != nil {
			return err
		}
		entries, err := os.ReadDir(resolved)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if err := copySDK(filepath.Join(resolved, entry.Name()), filepath.Join(target, entry.Name()), ancestors); err != nil {
				return err
			}
		}
		return nil
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("unsupported MyGo SDK file: %s", source)
	}
	in, err := os.Open(resolved)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, info.Mode().Perm())
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	return errors.Join(copyErr, out.Chmod(info.Mode().Perm()), out.Close())
}

func writeChanged(path string, data []byte) error {
	if old, err := os.ReadFile(path); err == nil && bytes.Equal(old, data) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".write-")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, writeErr := file.Write(data)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}
