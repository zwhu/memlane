package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"math"
	"net/url"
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

var RequiredLicenseFiles = []string{"LICENSE", "NOTICE", "THIRD_PARTY_LICENSES.md"}
var SecretMarkers = []string{"Bearer ", "X-Api-Key", "management.token", "owner.token", ".local/"}
var secretPrefix = regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9_])sk-`)

func jsonObject(raw []byte) (map[string]any, error) {
	if utf8.Valid(raw) {
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.UseNumber()
		value, err := jsonValue(decoder, 0)
		object, ok := value.(map[string]any)
		if err == nil && ok {
			if _, end := decoder.Token(); end == io.EOF {
				return object, nil
			}
		}
	}
	return nil, errors.New("expected a single valid JSON object")
}

func jsonValue(decoder *json.Decoder, depth int) (any, error) {
	if depth >= 10000 {
		return nil, errors.New("JSON nesting limit exceeded")
	}
	token, err := decoder.Token()
	if err != nil {
		return nil, err
	}
	var value any
	switch token {
	case json.Delim('{'):
		object := make(map[string]any)
		for decoder.More() {
			key, err := decoder.Token()
			if err != nil {
				return nil, err
			}
			name := key.(string) // Decoder.Token requires a string key here.
			if _, exists := object[name]; exists {
				return nil, errors.New("duplicate JSON key")
			}
			if object[name], err = jsonValue(decoder, depth+1); err != nil {
				return nil, err
			}
		}
		value = object
	case json.Delim('['):
		array := []any{}
		for decoder.More() {
			item, err := jsonValue(decoder, depth+1)
			if err != nil {
				return nil, err
			}
			array = append(array, item)
		}
		value = array
	default:
		return token, nil
	}
	_, err = decoder.Token()
	return value, err
}

func checkOutputPrivacy(raw string, payload map[string]any, extraMarkers []string) error {
	var encoded bytes.Buffer
	if err := encodeJSON(&encoded, payload, "", false); err != nil {
		return err
	}
	markers := slices.Concat(SecretMarkers, extraMarkers)
	for _, output := range []string{raw, encoded.String()} {
		folded := strings.ToLower(output)
		if secretPrefix.MatchString(output) || slices.ContainsFunc(markers, func(marker string) bool {
			return marker != "" && strings.Contains(folded, strings.ToLower(marker))
		}) {
			return errors.New("JSON output contains a private value or path")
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

func sha256Digest(path string) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return nil, err
	}
	return hash.Sum(nil), nil
}

func sha256File(path string) (string, error) {
	digest, err := sha256Digest(path)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", digest), nil
}

func parseUpdatePublicKey(raw string) (ed25519.PublicKey, error) {
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(raw))
	if err != nil || len(decoded) != ed25519.PublicKeySize {
		return nil, errors.New("invalid Ed25519 public key")
	}
	return ed25519.PublicKey(decoded), nil
}

func parseUpdatePrivateKey(raw string) (ed25519.PrivateKey, error) {
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(raw))
	if err != nil || len(decoded) != ed25519.PrivateKeySize {
		return nil, errors.New("invalid Ed25519 private key")
	}
	return ed25519.PrivateKey(decoded), nil
}

func validGitHubRepository(repo string) bool {
	if !repositoryPattern.MatchString(repo) {
		return false
	}
	owner, name, ok := strings.Cut(repo, "/")
	return ok && owner != "." && owner != ".." && name != "." && name != ".."
}

func manifestString(object map[string]any, key string) string {
	switch value, ok := object[key]; {
	case !ok:
		return ""
	case value == nil:
		return "None"
	case value == true:
		return "True"
	case value == false:
		return "False"
	default:
		return strings.TrimSpace(fmt.Sprint(value))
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
	manifest := map[string]string{
		"name": cmp.Or(name, "Memlane"), "slug": slug, "version": version,
		"minimum_system_version": minimum, "signing_identity": cmp.Or(signing, "-"),
	}
	if rawUpdates, present := cfg["updates"]; present {
		updates, ok := rawUpdates.(map[string]any)
		if !ok {
			return nil, errors.New("mygo.json updates must be an object")
		}
		publicKey := manifestString(updates, "publicKey")
		githubRepo := manifestString(updates, "github")
		if _, err := parseUpdatePublicKey(publicKey); err != nil {
			return nil, fmt.Errorf("mygo.json updates.publicKey: %w", err)
		}
		if !validGitHubRepository(githubRepo) {
			return nil, fmt.Errorf("mygo.json updates.github must be owner/repo, got %q", githubRepo)
		}
		manifest["updates_public_key"] = publicKey
		manifest["updates_github"] = githubRepo
	}
	return manifest, nil
}

func verifyLicenseSources(root string) ([]string, error) {
	cfg, err := readReleaseManifest(root)
	if err != nil {
		return nil, err
	}
	resources, _ := cfg["resources"].([]any)
	if missing := slices.DeleteFunc(slices.Clone(RequiredLicenseFiles), func(name string) bool {
		return slices.Contains(resources, any(name))
	}); len(missing) > 0 {
		return nil, fmt.Errorf("mygo.json resources must declare license files: %s", strings.Join(missing, ", "))
	}
	if missing := missingAssets(root, RequiredLicenseFiles); len(missing) > 0 {
		return nil, fmt.Errorf("missing or invalid license files: %s", strings.Join(missing, ", "))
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

func missingAssets(root string, paths []string) []string {
	return slices.DeleteFunc(slices.Clone(paths), func(path string) bool { return validAsset(filepath.Join(root, path)) })
}

func plistStrings(raw []byte) (map[string]string, error) {
	decoder := xml.NewDecoder(bytes.NewReader(raw))
	invalid := errors.New("expected a plist dictionary")
	next := func() xml.Token {
		for {
			token, err := decoder.Token()
			if err == io.EOF {
				return io.EOF
			}
			switch value := token.(type) {
			case nil, xml.StartElement, xml.EndElement:
				return token
			case xml.CharData:
				if strings.TrimSpace(string(value)) != "" {
					return nil
				}
			}
		}
	}
	for _, name := range []string{"plist", "dict"} {
		if start, ok := next().(xml.StartElement); !ok || start.Name.Local != name {
			return nil, invalid
		}
	}
	values := make(map[string]string)
	for token := next(); ; token = next() {
		if end, ok := token.(xml.EndElement); ok && end.Name.Local == "dict" {
			break
		}
		key, ok := token.(xml.StartElement)
		if !ok || key.Name.Local != "key" {
			return nil, invalid
		}
		var name, text string
		if err := decoder.DecodeElement(&name, &key); err != nil {
			return nil, err
		}
		switch value, ok := next().(xml.StartElement); {
		case !ok:
			return nil, invalid
		case value.Name.Local == "string":
			if err := decoder.DecodeElement(&text, &value); err != nil {
				return nil, err
			}
			values[name] = text
		default:
			if err := decoder.Skip(); err != nil {
				return nil, err
			}
			delete(values, name)
		}
	}
	if end, ok := next().(xml.EndElement); !ok || end.Name.Local != "plist" || next() != io.EOF {
		return nil, invalid
	}
	return values, nil
}

func readPlist(appPath string, release bool) (map[string]string, error) {
	path := filepath.Join(appPath, "Contents", "Info.plist")
	if release && !isRegular(path, false) {
		return nil, fmt.Errorf("missing bundle Info.plist: %s", path)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if bytes.HasPrefix(raw, []byte("bplist")) {
		plutil, label := "plutil", path
		if release {
			plutil, label = "/usr/bin/plutil", "bundle Info.plist"
		}
		if raw, err = exec.Command(plutil, "-convert", "xml1", "-o", "-", path).Output(); err != nil {
			return nil, fmt.Errorf("convert %s: %w", label, err)
		}
	}
	return plistStrings(raw)
}

func verifyInfoPlist(appPath, expectedVersion, expectedMinMacOS string) (map[string]string, error) {
	info, err := readPlist(appPath, true)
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
	const timeout = 5 * time.Second
	started := deps.now()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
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
	case elapsed >= timeout:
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
	app, ok := payload["app"].(map[string]any)
	if _, present := payload["app"]; present && !ok {
		return nil, errors.New("packaged doctor returned invalid app metadata")
	}
	if expectedVersion != "" && app["version"] != expectedVersion {
		return nil, errors.New("packaged doctor app version does not match the manifest")
	}
	receipt := map[string]any{"status": "passed", "exit_code": 10, "schema_version": 1,
		"elapsed_s": math.RoundToEven(elapsed.Seconds()*1000) / 1000, "bundled_runtime_hash": "", "version": ""}
	for _, key := range []string{"bundled_runtime_hash", "version"} {
		if value, found := app[key]; found {
			receipt[key] = value
		}
	}
	return receipt, nil
}

type commandRunner func(*exec.Cmd) (int, error)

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
	cmd.Env = setEnv(removeEnv(environ, "MEMLANE_RELEASE_SMOKE_VERSION"), "MEMLANE_RELEASE_SMOKE_BIN", absolute)
	if expectedVersion != "" {
		cmd.Env = append(cmd.Env, "MEMLANE_RELEASE_SMOKE_VERSION="+expectedVersion)
	}
	code, err := run(cmd)
	return code, map[string]any{"status": executionStatus(code == 0 && err == nil), "returncode": code}, err
}

func normalizeDMGFilename(platformDir, slug, name, version, arch string) (string, error) {
	suffix := "-" + version + "-" + arch + ".dmg"
	canonical, raw := name+suffix, slug+suffix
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
	path := filepath.Join(platformDir, checksumName)
	temporary := filepath.Join(platformDir, fmt.Sprintf(".SHA256SUMS.%d.tmp", os.Getpid()))
	file, err := os.OpenFile(temporary, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0666)
	if err != nil {
		return "", nil, err
	}
	if err := publishTempFile(file, path, []byte(lines.String()), true); err != nil {
		return "", nil, err
	}
	return path, sums, nil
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
	// Git removes the worktree and its symlinks without following their targets.
	defer func() { err = errors.Join(err, worktree("remove", "--force", wt)) }()
	root, err := resolvePrefix(repoRoot, false)
	if err != nil {
		return err
	}
	wtCache := filepath.Join(wt, ".cache")
	info, err := os.Lstat(wtCache)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		err = os.Mkdir(wtCache, 0755)
	case err == nil && !info.IsDir():
		err = fmt.Errorf("worktree cache is not a directory: %s", wtCache)
	}
	if err != nil {
		return err
	}
	for _, name := range []string{".local", filepath.Join(".cache", "go-build")} {
		source, target := filepath.Join(root, name), filepath.Join(wt, name)
		if _, err := os.Stat(source); err == nil {
			if err := os.Symlink(source, target); err != nil && !errors.Is(err, fs.ErrExist) {
				return err
			}
		}
	}
	return use(wt)
}

type updateManifestFile struct {
	Version   string             `json:"version"`
	Notes     string             `json:"notes,omitempty"`
	Date      string             `json:"date,omitempty"`
	URL       string             `json:"url"`
	Size      int64              `json:"size"`
	Signature string             `json:"signature"`
	Deltas    []updateDeltaEntry `json:"deltas,omitempty"`
}

type updateDeltaEntry struct {
	From      string `json:"from"`
	URL       string `json:"url"`
	Size      int64  `json:"size"`
	Signature string `json:"signature"`
}

type updateArtifacts struct {
	manifestPath string
	archivePath  string
	deltas       []string
}

func resolveUpdateSigningKey(repoRoot string, environ []string) (string, error) {
	if key := strings.TrimSpace(envValue(environ, "MYGO_UPDATER_PRIVATE_KEY")); key != "" {
		return key, nil
	}
	keyPath := filepath.Join(repoRoot, ".local", "update-keys", "mygo-update.key")
	raw, err := os.ReadFile(keyPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", nil
		}
		return "", fmt.Errorf("read local update signing key: %w", err)
	}
	return strings.TrimSpace(string(raw)), nil
}

func verifySigningKeyMatchesPublicKey(privateKeyRaw, publicKeyRaw string) error {
	priv, err := parseUpdatePrivateKey(privateKeyRaw)
	if err != nil {
		return fmt.Errorf("update signing key: %w", err)
	}
	pub, err := parseUpdatePublicKey(publicKeyRaw)
	if err != nil {
		return fmt.Errorf("updates.publicKey: %w", err)
	}
	derived := priv.Public().(ed25519.PublicKey)
	if !bytes.Equal(derived, pub) {
		return errors.New("update signing key does not match updates.publicKey in mygo.json")
	}
	return nil
}

func verifySignedUpdateFile(path string, expectedSize int64, signature string, pubKey ed25519.PublicKey) error {
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("update artifact missing: %s: %w", filepath.Base(path), err)
	}
	if !info.Mode().IsRegular() || info.Size() <= 0 {
		return fmt.Errorf("update artifact is not a non-empty regular file: %s", filepath.Base(path))
	}
	if info.Size() != expectedSize {
		return fmt.Errorf("update artifact %s size=%d != manifest size=%d", filepath.Base(path), info.Size(), expectedSize)
	}
	digest, err := sha256Digest(path)
	if err != nil {
		return err
	}
	sigBytes, err := base64.StdEncoding.DecodeString(strings.TrimSpace(signature))
	if err != nil || len(sigBytes) != ed25519.SignatureSize || !ed25519.Verify(pubKey, digest, sigBytes) {
		return fmt.Errorf("Ed25519 signature verification failed for %s", filepath.Base(path))
	}
	return nil
}

func verifyUpdateArtifacts(platformDir string, manifest map[string]string, target string) (updateArtifacts, error) {
	var out updateArtifacts
	pubKey, err := parseUpdatePublicKey(manifest["updates_public_key"])
	if err != nil {
		return out, fmt.Errorf("updates.publicKey: %w", err)
	}
	githubRepo := manifest["updates_github"]
	if !validGitHubRepository(githubRepo) {
		return out, fmt.Errorf("invalid updates.github: %q", githubRepo)
	}
	manifestPath := filepath.Join(platformDir, "update-"+target+".json")
	if !validAsset(manifestPath) {
		return out, fmt.Errorf("missing or empty update manifest: %s", manifestPath)
	}
	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		return out, err
	}
	if _, err := jsonObject(raw); err != nil {
		return out, fmt.Errorf("invalid update manifest JSON %s: %w", filepath.Base(manifestPath), err)
	}
	var parsed updateManifestFile
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return out, fmt.Errorf("decode update manifest %s: %w", filepath.Base(manifestPath), err)
	}
	version := manifest["version"]
	slug := manifest["slug"]
	if parsed.Version != version {
		return out, fmt.Errorf("update manifest version=%q != expected %q", parsed.Version, version)
	}
	archiveName := fmt.Sprintf("%s-%s-%s.tar.gz", slug, version, target)
	expectedArchiveURL := fmt.Sprintf("https://github.com/%s/releases/download/%s/%s",
		githubRepo, url.PathEscape("v"+version), url.PathEscape(archiveName))
	if parsed.URL != expectedArchiveURL {
		return out, fmt.Errorf("update manifest url=%q != expected %q", parsed.URL, expectedArchiveURL)
	}
	archivePath := filepath.Join(platformDir, archiveName)
	if err := verifySignedUpdateFile(archivePath, parsed.Size, parsed.Signature, pubKey); err != nil {
		return out, err
	}
	deltas := make([]string, 0, len(parsed.Deltas))
	for _, d := range parsed.Deltas {
		from := strings.TrimSpace(d.From)
		if from == "" || strings.ContainsAny(from, `/\`) || strings.Contains(from, "..") {
			return out, fmt.Errorf("invalid delta source version %q", d.From)
		}
		deltaName := fmt.Sprintf("%s-%s-to-%s-%s.delta", slug, from, version, target)
		expectedDeltaURL := fmt.Sprintf("https://github.com/%s/releases/download/%s/%s",
			githubRepo, url.PathEscape("v"+version), url.PathEscape(deltaName))
		if d.URL != expectedDeltaURL {
			return out, fmt.Errorf("delta url=%q != expected %q", d.URL, expectedDeltaURL)
		}
		deltaPath := filepath.Join(platformDir, deltaName)
		if err := verifySignedUpdateFile(deltaPath, d.Size, d.Signature, pubKey); err != nil {
			return out, err
		}
		deltas = append(deltas, deltaPath)
	}
	out = updateArtifacts{
		manifestPath: manifestPath,
		archivePath:  archivePath,
		deltas:       deltas,
	}
	return out, nil
}

func cleanupStrayMygoBuildArtifacts(outDir, platformDir string) error {
	for _, stray := range []string{
		filepath.Join(platformDir, "install.sh"),
		filepath.Join(outDir, "SHA256SUMS"),
	} {
		if err := os.Remove(stray); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("remove stray build artifact %s: %w", stray, err)
		}
	}
	return nil
}

type buildOptions struct {
	outDir, platform, gitRef                                       string
	skipDMG, skipContractSmoke, requireUpdateSigning, dryRun, json bool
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
	flags.BoolVar(&opts.requireUpdateSigning, "require-update-signing", false, "Require updates.publicKey and signing key to sign and verify update artifacts.")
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
	build   commandRunner
	verify  func([]string) error
	doctor  func(string, string) (map[string]any, error)
	smoke   func(string, string, string) (int, map[string]any, error)
	environ []string
}

func runBuild(repoRoot string, opts buildOptions, deps buildDeps) (code int, receipt map[string]any, err error) {
	if opts.gitRef == "" {
		return executeBuild(repoRoot, repoRoot, "", opts, deps)
	}
	cmd := commandIn(repoRoot, "git", "rev-parse", "--verify", "--end-of-options", opts.gitRef+"^{commit}")
	commit, err := verifiedOutput(cmd, fmt.Sprintf("cannot resolve git ref %q", opts.gitRef))
	if err != nil {
		return 1, nil, err
	}
	commit = strings.TrimSpace(commit)
	code = 1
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
	licenses, err := verifyLicenseSources(buildRoot)
	if err != nil {
		return 1, nil, err
	}
	hasUpdates := manifest["updates_public_key"] != ""
	baseEnv := deps.environ
	if baseEnv == nil {
		baseEnv = os.Environ()
	}
	signingKey := ""
	if hasUpdates || opts.requireUpdateSigning {
		signingKey, err = resolveUpdateSigningKey(repoRoot, baseEnv)
		if err != nil {
			return 1, nil, err
		}
	}
	if opts.requireUpdateSigning {
		if !hasUpdates {
			return 1, nil, errors.New("--require-update-signing requires updates.publicKey and updates.github in mygo.json")
		}
		if signingKey == "" {
			return 1, nil, errors.New("--require-update-signing requires MYGO_UPDATER_PRIVATE_KEY or local update signing key")
		}
	}
	updateSigningEnabled := hasUpdates && signingKey != ""
	if updateSigningEnabled {
		if err := verifySigningKeyMatchesPublicKey(signingKey, manifest["updates_public_key"]); err != nil {
			return 1, nil, err
		}
	}
	outDir := opts.outDir
	if outDir == "" {
		outDir = filepath.Join(repoRoot, "build", "release-v"+manifest["version"])
	} else if !filepath.IsAbs(outDir) {
		if outDir, err = resolvePrefix(filepath.Join(repoRoot, outDir), false); err != nil {
			return 1, nil, err
		}
	}
	_, arch, ok := strings.Cut(opts.platform, "/")
	if !ok {
		arch = "arm64"
	}
	platformTarget := strings.ReplaceAll(opts.platform, "/", "-")
	platformDir := filepath.Join(outDir, platformTarget)
	appPath := filepath.Join(platformDir, manifest["name"]+".app")
	dmgPath := ""
	if !opts.skipDMG {
		dmgPath = filepath.Join(platformDir, fmt.Sprintf("%s-%s-%s.dmg", manifest["name"], manifest["version"], arch))
	}
	args := []string{"sh", filepath.Join(buildRoot, "scripts/go.sh"), "tool", "mygo", "build", "-platform", opts.platform, "-o", outDir, "-sign", manifest["signing_identity"], "-skip-notarize"}
	if opts.skipDMG {
		args = append(args, "-skip-dmg")
	}
	receipt := map[string]any{"dry_run": opts.dryRun, "update_signing": updateSigningEnabled}
	if opts.gitRef != "" {
		receipt["git_ref"], receipt["commit"] = opts.gitRef, commit
	}
	details := map[string]any{"manifest": manifest, "out_dir": outDir, "platform_dir": platformDir}
	if opts.dryRun {
		maps.Copy(receipt, map[string]any{
			"status": "dry_run", "license_files": licenses,
			"command": args, "planned_app": appPath, "planned_dmg": dmgPath, "planned_checksums": filepath.Join(platformDir, checksumName),
		})
		maps.Copy(receipt, details)
		return 0, receipt, nil
	}
	if err := os.MkdirAll(outDir, 0755); err != nil {
		return 1, nil, err
	}
	buildCmd := commandIn(buildRoot, args[0], args[1:]...)
	if updateSigningEnabled {
		buildCmd.Env = setEnv(baseEnv, "MYGO_UPDATER_PRIVATE_KEY", signingKey)
	}
	if code, err := deps.build(buildCmd); err != nil {
		return 1, nil, err
	} else if code != 0 {
		receipt["status"], receipt["returncode"], receipt["command"] = "build_failed", code, args
		return code, receipt, nil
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
		switch {
		case err != nil:
			return 1, nil, err
		case code != 0:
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
	var verifiedUpdates updateArtifacts
	if updateSigningEnabled {
		verifiedUpdates, err = verifyUpdateArtifacts(platformDir, manifest, platformTarget)
		if err != nil {
			return 1, nil, err
		}
	}
	if err := cleanupStrayMygoBuildArtifacts(outDir, platformDir); err != nil {
		return 1, nil, err
	}
	sumsPath, sums, err := writeSHA256Sums(platformDir, []string{target})
	if err != nil {
		return 1, nil, err
	}
	updateDeltas := verifiedUpdates.deltas
	if updateDeltas == nil {
		updateDeltas = []string{}
	}
	uploadAssets := make([]string, 0, 3+len(updateDeltas))
	if dmgPath != "" {
		uploadAssets = append(uploadAssets, dmgPath)
	}
	uploadAssets = append(uploadAssets, sumsPath)
	if verifiedUpdates.archivePath != "" {
		uploadAssets = append(uploadAssets, verifiedUpdates.archivePath)
		uploadAssets = append(uploadAssets, updateDeltas...)
		uploadAssets = append(uploadAssets, verifiedUpdates.manifestPath)
	}
	maps.Copy(receipt, map[string]any{
		"status": "ok", "app_path": appPath, "dmg_path": dmgPath, "checksums_path": sumsPath,
		"sha256sums": sums, "info_plist": plist, "bundled_licenses": bundledLicenses,
		"packaged_cli_doctor": doctor, "contract_smoke": smoke,
		"update_manifest_path": verifiedUpdates.manifestPath,
		"update_archive_path":  verifiedUpdates.archivePath,
		"update_deltas":        updateDeltas,
		"release_upload_assets": uploadAssets,
	})
	maps.Copy(receipt, details)
	if signingKey != "" {
		var encoded bytes.Buffer
		if err := encodeJSON(&encoded, receipt, "", false); err != nil {
			return 1, nil, err
		}
		if strings.Contains(encoded.String(), signingKey) {
			return 1, nil, errors.New("release receipt leaked update signing key")
		}
	}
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
	switch {
	case err == flag.ErrHelp:
		return 0
	case err != nil:
		return printError(os.Stderr, 2, err)
	}
	root, err := findRepoRoot()
	if err != nil {
		return printError(os.Stderr, 1, err)
	}
	output := os.Stdout
	if opts.json {
		output = os.Stderr
	}
	stream := func(cmd *exec.Cmd) (int, error) {
		cmd.Stdout, cmd.Stderr = output, os.Stderr
		return commandExit(cmd.Run(), 0)
	}
	smoke := func(executable, version, repo string) (int, map[string]any, error) {
		return contractSmoke(executable, version, repo, os.Environ(), stream)
	}
	verify := func(args []string) error {
		_, err := verifiedOutput(exec.Command(args[0], args[1:]...), args[0]+" verify failed")
		return err
	}
	code, result, err := runBuild(root, opts, buildDeps{build: stream, verify: verify, doctor: verifyPackagedCLIDoctor, smoke: smoke, environ: os.Environ()})
	if err != nil {
		return printError(os.Stderr, 1, err)
	}
	if opts.json {
		return writeCommandReport(os.Stdout, os.Stderr, result, false, code)
	}
	manifest, _ := result["manifest"].(map[string]string)
	fmt.Printf("Memlane release build [%s]: version=%s\n", result["status"], manifest["version"])
	for _, item := range []struct{ key, label string }{
		{"dmg_path", "DMG"},
		{"checksums_path", "SHA256SUMS"},
		{"update_archive_path", "Update Archive"},
		{"update_manifest_path", "Update Manifest"},
	} {
		if path, _ := result[item.key].(string); path != "" {
			fmt.Printf("  %s: %s\n", item.label, path)
		}
	}
	return code
}
