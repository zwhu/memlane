package bootstrap

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/zwhu/memlane/engine"
)

func TestDiscoverUVWithLocalBinAndCargoFallback(t *testing.T) {
	home := t.TempDir()
	missLookPath := func(string) (string, error) { return "", errors.New("not found") }

	// Non-executable ~/.local/bin/uv is ignored; falls through to executable ~/.cargo/bin/uv.
	localBin := filepath.Join(home, ".local/bin")
	cargoBin := filepath.Join(home, ".cargo/bin")
	if err := os.MkdirAll(localBin, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cargoBin, 0700); err != nil {
		t.Fatal(err)
	}
	localUV := filepath.Join(localBin, "uv")
	cargoUV := filepath.Join(cargoBin, "uv")
	if err := os.WriteFile(localUV, []byte("#!/bin/sh\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cargoUV, []byte("#!/bin/sh\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if got := discoverUVWith(missLookPath, home); got != cargoUV {
		t.Fatalf("expected cargo fallback %s, got %s", cargoUV, got)
	}

	if err := os.Chmod(localUV, 0700); err != nil {
		t.Fatal(err)
	}
	if got := discoverUVWith(missLookPath, home); got != localUV {
		t.Fatalf("expected ~/.local/bin/uv %s, got %s", localUV, got)
	}
}

func TestNewEnvironmentChinaDefaultAndOfficialSources(t *testing.T) {
	root := t.TempDir()
	envChina, err := NewEnvironment(context.Background(), engine.BootstrapAssets, EnvironmentOptions{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	if envChina.Options.DownloadSource != DownloadSourceChina {
		t.Fatalf("expected default DownloadSource=%q, got %q", DownloadSourceChina, envChina.Options.DownloadSource)
	}
	reqByID := map[string]Requirement{}
	for _, r := range envChina.requirements {
		reqByID[r.ID] = r
		if r.OfficialSource == "" {
			t.Fatalf("expected non-empty OfficialSource for %s", r.ID)
		}
	}
	if !strings.Contains(reqByID["python"].Source, "registry.npmmirror.com") {
		t.Fatalf("expected python china mirror, got %s", reqByID["python"].Source)
	}
	if !strings.Contains(reqByID["runtime"].Source, "pypi.tuna.tsinghua.edu.cn") {
		t.Fatalf("expected runtime china PyPI mirror, got %s", reqByID["runtime"].Source)
	}
	if !strings.Contains(reqByID["cognee-source"].Source, "gh-proxy.org") {
		t.Fatalf("expected source china mirror, got %s", reqByID["cognee-source"].Source)
	}
	if !strings.Contains(reqByID["embedding"].Source, "modelscope.cn") {
		t.Fatalf("expected embedding china mirror, got %s", reqByID["embedding"].Source)
	}

	envOfficial, err := NewEnvironment(context.Background(), engine.BootstrapAssets, EnvironmentOptions{
		Root:           root,
		DownloadSource: DownloadSourceOfficial,
	})
	if err != nil {
		t.Fatal(err)
	}
	if envOfficial.Options.DownloadSource != DownloadSourceOfficial {
		t.Fatalf("expected DownloadSource=%q, got %q", DownloadSourceOfficial, envOfficial.Options.DownloadSource)
	}
	for _, r := range envOfficial.requirements {
		if r.Source != r.OfficialSource {
			t.Fatalf("official mode %s Source=%q != OfficialSource=%q", r.ID, r.Source, r.OfficialSource)
		}
	}
}

func TestSelectionsPersistsDownloadSource(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(root, "runtime.json")
	if err := SaveSelections(EnvironmentOptions{
		Root:           root,
		DownloadSource: DownloadSourceOfficial,
	}, cfg); err != nil {
		t.Fatal(err)
	}
	got, err := LoadSelections(root, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if got.DownloadSource != DownloadSourceOfficial {
		t.Fatalf("expected persisted DownloadSource=%q, got %q", DownloadSourceOfficial, got.DownloadSource)
	}
}

func TestDetectTraeCLIAlias(t *testing.T) {
	for _, bin := range []string{"path-bin", ".local/bin", ".bun/bin"} {
		t.Run(bin, func(t *testing.T) {
			home := t.TempDir()
			executable := filepath.Join(home, bin, "trae-cli")
			if err := os.MkdirAll(filepath.Dir(executable), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(executable, []byte("#!/bin/sh\n"), 0700); err != nil {
				t.Fatal(err)
			}
			wantOrder := []string{"traecli", "traex", "trae-cli"}
			var lookups []string
			hosts := DetectLocalHosts(HostDetectOptions{
				Home: home, AppDirs: []string{}, Environ: func(string) string { return "" },
				LookPath: func(name string) (string, error) {
					if slices.Contains(wantOrder, name) {
						lookups = append(lookups, name)
					}
					if bin == "path-bin" && name == "trae-cli" {
						return executable, nil
					}
					return "", os.ErrNotExist
				},
			})
			index := slices.IndexFunc(hosts, func(host DetectedHost) bool { return host.Kind == "traex" })
			if !slices.Equal(lookups, wantOrder) || index < 0 || hosts[index].Executable != executable ||
				!HasDetectedProcessingCLI(hosts[index:index+1]) {
				t.Fatalf("Trae CLI discovery = %+v, looked up %v", hosts, lookups)
			}
		})
	}
}

func TestHostDetectFixesTraeCN(t *testing.T) {
	for _, variant := range []struct{ trae, codex string }{
		{"Trae CN.app", "Codex.app"},
		{"TRAE CN.app", "ChatGPT.app"},
	} {
		t.Run(variant.trae, func(t *testing.T) {
			home := t.TempDir()
			apps := filepath.Join(home, "Applications")
			write := func(path, data string, mode os.FileMode) {
				t.Helper()
				if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(data), mode); err != nil {
					t.Fatal(err)
				}
			}
			const plist = `<plist><dict><key>CFBundleVersion</key><string>999</string><key>CFBundleShortVersionString</key><string>3.1.4</string></dict></plist>`
			marker := filepath.Join(home, "executed")
			for _, app := range []string{variant.trae, variant.codex, "Gemini.app"} {
				write(filepath.Join(apps, app, "Contents/Info.plist"), plist, 0600)
			}
			executable := func(path string) { write(path, "#!/bin/sh\ntouch '"+marker+"'\n", 0700) }
			electron := filepath.Join(apps, variant.trae, "Contents/MacOS/Electron")
			codex := filepath.Join(apps, variant.codex, "Contents/Resources/codex-cli/bin/codex")
			agy := filepath.Join(apps, "Gemini.app/Contents/Helpers/agy")
			for _, path := range []string{electron, codex, agy} {
				executable(path)
			}
			lookup := func(name string) (string, error) {
				if name == "" {
					t.Fatal("looked up an empty command")
				}
				return "", os.ErrNotExist
			}
			opts := HostDetectOptions{Home: home, AppDirs: []string{apps}, LookPath: lookup, Environ: func(string) string { return "" }, BetaPrimaryOnly: true}
			hosts := DetectLocalHosts(opts)
			if len(hosts) != 5 {
				t.Fatal(hosts)
			}
			byKind := map[string]DetectedHost{}
			for _, host := range hosts {
				byKind[host.Kind] = host
			}
			for kind, executable := range map[string]string{"trae_ide": electron, "codex": codex, "antigravity": agy} {
				if host := byKind[kind]; !host.Detected || !sameHostFile(host.Executable, executable) || host.Version != "3.1.4" {
					t.Fatalf("%s: %+v", kind, host)
				}
			}
			if host := byKind["traex"]; host.Detected || host.Application != "" {
				t.Fatal(host)
			}
			bunCodex := filepath.Join(home, ".bun/bin/codex")
			executable(bunCodex)
			if got := DetectLocalHosts(opts)[1]; got.Executable != bunCodex || got.Application != filepath.Join(apps, variant.codex) {
				t.Fatal(got)
			}
			diagnoses := map[string]DiagnosticAgent{}
			for _, agent := range ExistingDiagnosticAgents(opts.AppDirs, lookup) {
				diagnoses[agent.Name] = agent
			}
			if !sameHostFile(diagnoses["TRAE CN"].Application, filepath.Join(apps, variant.trae)) || diagnoses["Antigravity"].Executable != agy {
				t.Fatal(diagnoses)
			}
			if _, found := diagnoses["TraeX"]; found {
				t.Fatal(diagnoses)
			}
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Fatal("host executable ran", err)
			}
			write(filepath.Join(apps, variant.codex, "Contents/Info.plist"), `<plist><dict><key>CFBundleVersion</key><string>999</string></dict></plist>`, 0600)
			if got := ReadBundleVersion(filepath.Join(apps, variant.codex)); got != "999" {
				t.Fatal(got)
			}
		})
	}
}

func TestHostProcessingCapabilities(t *testing.T) {
	want := []RecommendedProcessingCLI{
		{
			Kind: "codex", DisplayName: "Codex", BundlesProcessingCLI: true,
			InstallCommand: "npm i -g @openai/codex",
			DocsURL:        "https://developers.openai.com/codex/cli", LoginHint: "安装后在终端运行 codex 完成登录",
		},
		{
			Kind: "pi", DisplayName: "pi",
			InstallCommand: "npm i -g @mariozechner/pi-coding-agent",
			DocsURL:        "https://github.com/badlogic/pi-mono", LoginHint: "安装后运行 pi 并配置模型登录",
		},
		{
			Kind: "traex", DisplayName: "TRAE CLI",
			InstallCommand: "curl -fsSL https://lf-cdn.trae.com.cn/obj/trae-com-cn/pkg/cli/install.sh | bash",
			DocsURL:        "https://www.trae.cn/", LoginHint: "安装后运行 traecli / traex 完成登录",
		},
		{
			Kind: "antigravity", DisplayName: "Antigravity", BundlesProcessingCLI: true,
			DocsURL: "https://gemini.google.com/", LoginHint: "安装并登录 Gemini App 后即可使用内置 agy CLI",
		},
	}
	if got := RecommendedProcessingCLIs(); !reflect.DeepEqual(got, want) {
		t.Fatalf("recommended CLIs = %+v, want %+v", got, want)
	}
	processing := make(map[string]RecommendedProcessingCLI)
	for _, cli := range want {
		processing[cli.Kind] = cli
	}
	hosts := DetectLocalHosts(HostDetectOptions{
		Home: t.TempDir(), AppDirs: []string{},
		LookPath: func(string) (string, error) { return "", os.ErrNotExist },
		Environ:  func(string) string { return "" },
	})
	var kinds []string
	for _, host := range hosts {
		kinds = append(kinds, host.Kind)
		cli, supported := processing[host.Kind]
		docsURL := cli.DocsURL
		if host.Kind == "trae_ide" {
			docsURL = "https://www.trae.cn/"
		}
		if !host.SupportsCapture || host.SupportsProcessingCLI != supported ||
			host.BundlesProcessingCLI != cli.BundlesProcessingCLI || host.InstallCommand != cli.InstallCommand ||
			host.DocsURL != docsURL || host.LoginHint != cli.LoginHint {
			t.Errorf("unexpected capabilities for %s: %+v", host.Kind, host)
		}
	}
	wantKinds := []string{"trae_ide", "codex", "pi", "traex", "antigravity", "claude_code", "cursor", "opencode"}
	if !reflect.DeepEqual(kinds, wantKinds) {
		t.Fatalf("detected host kinds = %v, want %v", kinds, wantKinds)
	}
}

func TestHasDetectedProcessingCLI(t *testing.T) {
	ineligible := []DetectedHost{
		{Detected: true, Executable: "/app/Electron"},
		{Detected: true, SupportsProcessingCLI: true, Application: "/app/Codex.app"},
		{SupportsProcessingCLI: true, Executable: "/bin/pi"},
	}
	if HasDetectedProcessingCLI(nil) || HasDetectedProcessingCLI(ineligible) {
		t.Fatal("reported a processing CLI without a detected, supported executable")
	}
	if !HasDetectedProcessingCLI(append(ineligible, DetectedHost{Detected: true, SupportsProcessingCLI: true, Executable: "/bin/pi"})) {
		t.Fatal("missed a detected, supported executable")
	}
}

func sameHostFile(first, second string) bool {
	a, err := os.Stat(first)
	if err != nil {
		return false
	}
	b, err := os.Stat(second)
	return err == nil && os.SameFile(a, b)
}

func TestPrivateReadRejectsFIFOWithoutBlocking(t *testing.T) {
	path := filepath.Join(workerTestRoot(t), "state.fifo")
	if err := syscall.Mkfifo(path, 0600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := privateRead(path)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "private regular file") {
			t.Fatalf("privateRead FIFO error = %v", err)
		}
	case <-time.After(2 * time.Second):
		// Release a blocked open before reporting a regression.
		if fd, err := syscall.Open(path, syscall.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			_ = syscall.Close(fd)
		}
		t.Fatal("privateRead blocked opening a FIFO")
	}
}

func TestManualPathsSurviveRestartWithoutGrantingInstallConsent(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(base, "components")
	options := EnvironmentOptions{Root: root, Python: "/existing/venv/bin/python", UV: "/existing/uv", Source: "/existing/source", Archive: "/existing/archive", ModelCache: "/existing/model"}
	if _, err := LoadSelections(root, "/daily/runtime.json"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if _, err := os.Stat(root); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("reading selections created state")
	}
	if err := SaveSelections(options, "/daily/runtime.json"); err != nil {
		t.Fatal(err)
	}
	reopened, err := LoadSelections(root, "/daily/runtime.json")
	if err != nil || reopened.Python != options.Python || reopened.ModelCache != options.ModelCache {
		t.Fatal(reopened, err)
	}
	if _, err := LoadSelections(root, "/different/runtime.json"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("another configuration inherited selected paths", err)
	}
	if _, err := os.Stat(filepath.Join(root, "installation/installation.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("path choice granted installation permission")
	}
	if err := SaveSelections(EnvironmentOptions{Root: root}, "/daily/runtime.json"); err != nil {
		t.Fatal(err)
	}
	reopened, err = LoadSelections(root, "/daily/runtime.json")
	if err != nil || reopened.Python != "" {
		t.Fatal("explicit automatic selection was not retained", reopened, err)
	}
}

func TestSelectionsProtectDailyStoreAndRejectPublicOrLinkedState(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	store := filepath.Join(base, "daily")
	if err := os.Mkdir(store, 0700); err != nil {
		t.Fatal(err)
	}
	if err := SaveSelections(EnvironmentOptions{Root: filepath.Join(store, "components"), ProtectedStore: store}, "daily"); err == nil {
		t.Fatal("selection state written inside content store")
	}
	root := filepath.Join(base, "components")
	if err := SaveSelections(EnvironmentOptions{Root: root}, "daily"); err != nil {
		t.Fatal(err)
	}
	file := selectionPath(root, "daily")
	if err := os.Chmod(file, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadSelections(root, "daily"); err == nil {
		t.Fatal("public state accepted")
	}
	if err := os.Rename(file, file+".original"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(file+".original", file); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadSelections(root, "daily"); err == nil {
		t.Fatal("linked state accepted")
	}
}

func TestDiagnosticExportWorksWithoutRuntimeAndContainsOnlyRedactedContext(t *testing.T) {
	code := 7
	input := DiagnosticInput{Operation: "original-operation", Stage: "runtime", ExitCode: &code, Error: "network failed", InstallerLog: "API_KEY=private-value\nhttps://user:pw@example.test/install?secret=query-value", Plan: &Plan{Items: []Item{{Requirement: Requirement{ID: "runtime", Version: "fixed"}, Observation: Observation{Status: Missing}}}}}
	file := filepath.Join(t.TempDir(), "diagnostic.zip")
	if err := ExportDiagnostic(file, input); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(file)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal(info, err)
	}
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	bundle, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
	if err != nil {
		t.Fatal(err)
	}
	if len(bundle.File) != 3 {
		t.Fatal("incomplete diagnostic bundle")
	}
	for _, entry := range bundle.File {
		stream, err := entry.Open()
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(stream)
		stream.Close()
		if err != nil {
			t.Fatal(err)
		}
		for _, secret := range []string{"private-value", "user:pw", "query-value"} {
			if strings.Contains(string(body), secret) {
				t.Fatal("secret in export", entry.Name)
			}
		}
		if entry.Name == "diagnostic.json" {
			var report DiagnosticInput
			if err := json.Unmarshal(body, &report); err != nil {
				t.Fatal(err)
			}
			if report.ExitCode == nil || *report.ExitCode != 7 || report.Operation != input.Operation || report.Plan == nil {
				t.Fatal("original context lost", report)
			}
		}
	}
}

func TestExistingDiagnosticAgentsNeverTreatMissingHostAsInstalled(t *testing.T) {
	root := t.TempDir()
	lookup := func(name string) (string, error) {
		if name == "pi" {
			return "/existing/bin/pi", nil
		}
		return "", os.ErrNotExist
	}
	if err := os.Mkdir(filepath.Join(root, "Codex.app"), 0700); err != nil {
		t.Fatal(err)
	}
	agents := ExistingDiagnosticAgents([]string{root}, lookup)
	if len(agents) != 1 || agents[0].Name != "pi" || agents[0].Application != "" {
		t.Fatal(agents)
	}
	contents := filepath.Join(root, "Codex.app/Contents")
	if err := os.Mkdir(contents, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(contents, "Info.plist"), []byte("synthetic installed host"), 0600); err != nil {
		t.Fatal(err)
	}
	agents = ExistingDiagnosticAgents([]string{root}, lookup)
	if len(agents) != 2 || agents[0].Name != "Codex" || agents[0].Application != filepath.Join(root, "Codex.app") {
		t.Fatal(agents)
	}
}

func TestSelectedAgentsPersistAcrossDownloadSourceChanges(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(root, "runtime.json")
	assertSelections := func(agents, python, mirror string) {
		t.Helper()
		got, err := LoadSelections(root, config)
		if err != nil || !got.SelectedAgentsConfigured || strings.Join(got.SelectedAgents, ",") != agents || got.Python != python || got.DownloadSource != mirror {
			t.Fatal(got, err)
		}
	}
	if err := SaveSelectedAgents(root, config, []string{"antigravity", "invalid", "codex", "codex"}); err != nil {
		t.Fatal(err)
	}
	assertSelections("codex,antigravity", "", "")
	opts := EnvironmentOptions{Root: root, Python: "/usr/bin/python3", DownloadSource: DownloadSourceChina}
	if err := SaveSelections(opts, config); err != nil {
		t.Fatal(err)
	}
	assertSelections("codex,antigravity", opts.Python, DownloadSourceChina)
	selection := selectionPath(root, config)
	raw, err := os.ReadFile(selection)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	doc["future_field"] = json.RawMessage(`{"value":9007199254740993}`)
	writeBootstrapTestJSON(t, selection, doc)
	if err := SaveSelectedAgents(root, config, []string{"pi", "trae_ide"}); err != nil {
		t.Fatal(err)
	}
	assertSelections("trae_ide,pi", opts.Python, DownloadSourceChina)
	if raw, err := os.ReadFile(selection); err != nil || !strings.Contains(string(raw), "9007199254740993") {
		t.Fatal(string(raw), err)
	}
	opts.SelectedAgents = []string{}
	if err := SaveSelections(opts, config); err != nil {
		t.Fatal(err)
	}
	assertSelections("", opts.Python, DownloadSourceChina)
}

func TestSelectedAgentsConfiguredDistinguishesLegacyAndExplicitEmpty(t *testing.T) {
	root := workerTestRoot(t)
	config := filepath.Join(root, "runtime.json")
	path := selectionPath(root, config)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	writeBootstrapTestJSON(t, path, map[string]any{
		"schema": 1, "binding": selectionBinding(config), "selected_agents": []string{"codex"},
	})
	got, err := LoadSelections(root, config)
	if err != nil || got.SelectedAgentsConfigured || strings.Join(got.SelectedAgents, ",") != "codex" {
		t.Fatalf("legacy selections = %+v, %v", got, err)
	}
	if err := SaveSelections(EnvironmentOptions{Root: root}, config); err != nil {
		t.Fatal(err)
	}
	got, err = LoadSelections(root, config)
	if err != nil || got.SelectedAgentsConfigured || strings.Join(got.SelectedAgents, ",") != "codex" {
		t.Fatalf("retained legacy selections = %+v, %v", got, err)
	}
	if err := SaveSelectedAgents(root, config, []string{}); err != nil {
		t.Fatal(err)
	}
	assertExplicitEmpty := func() {
		t.Helper()
		got, err := LoadSelections(root, config)
		if err != nil || !got.SelectedAgentsConfigured || len(got.SelectedAgents) != 0 {
			t.Fatalf("explicitly empty selections = %+v, %v", got, err)
		}
	}
	assertExplicitEmpty()
	if err := SaveSelections(EnvironmentOptions{Root: root}, config); err != nil {
		t.Fatal(err)
	}
	assertExplicitEmpty()
}

var bootstrapWarmDispatcher string

func TestMain(m *testing.M) {
	var warmDir string
	if os.Getenv("MEMLANE_BOOTSTRAP_HELPER") != "1" && os.Getenv("MEMLANE_TEST_WORKER_ROLE") == "" {
		if dir, err := os.MkdirTemp("", "memlane-probe-warm-"); err == nil {
			warmDir = dir
			p := filepath.Join(dir, "warm-dispatcher.sh")
			body := "#!/bin/sh\nif [ -f \"$0.body.sh\" ]; then\n  . \"$0.body.sh\"\nfi\n"
			if os.WriteFile(p, []byte(body), 0500) == nil {
				_ = exec.Command(p).Run()
				bootstrapWarmDispatcher = p
			}
		}
	}
	code := m.Run()
	if warmDir != "" {
		_ = os.RemoveAll(warmDir)
	}
	os.Exit(code)
}

func writeWarmBootstrapScript(t *testing.T, target, script string) {
	t.Helper()
	if bootstrapWarmDispatcher != "" {
		if err := os.WriteFile(target+".body.sh", []byte(script+"\n"), 0600); err == nil {
			if err := os.Link(bootstrapWarmDispatcher, target); err == nil {
				return
			}
			_ = os.Remove(target + ".body.sh")
		}
	}
	if err := os.WriteFile(target, []byte("#!/bin/sh\n"+script+"\n"), 0700); err != nil {
		t.Fatal(err)
	}
}

func sourceFixture(t *testing.T) (archive, source, digest string) {
	t.Helper()
	root := t.TempDir()
	archive, source = filepath.Join(root, "source.tar.gz"), filepath.Join(root, "source")
	f, err := os.Create(archive)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: "pax_global_header", Typeflag: tar.TypeXGlobalHeader, PAXRecords: map[string]string{"comment": "fixed upstream commit"}}); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"pyproject.toml": "version='1.6.7'", "cognee/__init__.py": "# pinned upstream"} {
		if err := tw.WriteHeader(&tar.Header{Name: "upstream/" + name, Mode: 0600, Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(source, name)
		if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(archive)
	h := sha256.Sum256(b)
	return archive, source, hex.EncodeToString(h[:])
}

func TestFixedSourceRequiresArchiveAndExactFiles(t *testing.T) {
	t.Parallel()
	archive, source, digest := sourceFixture(t)
	if err := VerifySource(archive, source, digest, []string{"cognee"}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "cognee/__init__.py"), []byte("# modified but same version"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := VerifySource(archive, source, digest, []string{"cognee"}); err == nil {
		t.Fatal("version-equivalent mutation accepted")
	}
}

func TestFixedSourceRejectsExtraModulesAndMissingPackages(t *testing.T) {
	t.Parallel()
	archive, source, digest := sourceFixture(t)
	if err := VerifySource(archive, source, digest, []string{"cognee", "missing"}); err == nil {
		t.Fatal("missing package accepted")
	}
	if err := os.WriteFile(filepath.Join(source, "cognee/injected.py"), []byte("# extra"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := VerifySource(archive, source, digest, []string{"cognee"}); err == nil {
		t.Fatal("extra module accepted")
	}
}

func TestFixedSourceRejectsLinkedPackageAndWrongDigest(t *testing.T) {
	t.Parallel()
	archive, source, digest := sourceFixture(t)
	if err := VerifySource(archive, source, "wrong", []string{"cognee"}); err == nil {
		t.Fatal("wrong digest accepted")
	}
	target := filepath.Join(source, "cognee/__init__.py")
	if err := os.Rename(target, target+".original"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target+".original", target); err != nil {
		t.Fatal(err)
	}
	if err := VerifySource(archive, source, digest, []string{"cognee"}); err == nil {
		t.Fatal("linked package accepted")
	}
}

func setShortProbeTimeouts(t *testing.T) {
	t.Helper()
	routine, postInstall := routineProbeTimeout, postInstallProbeTimeout
	routineProbeTimeout, postInstallProbeTimeout = 150*time.Millisecond, 400*time.Millisecond
	t.Cleanup(func() { routineProbeTimeout, postInstallProbeTimeout = routine, postInstall })
}

func fakePython(t *testing.T, script string) string {
	t.Helper()
	executable := filepath.Join(t.TempDir(), "python")
	writeWarmBootstrapScript(t, executable, script)
	return executable
}

func pythonVersionScript() string {
	machine := map[string]string{"arm64": "arm64", "amd64": "x86_64"}[runtime.GOARCH]
	return `printf '%s\n' '{"version":"3.12.12","machine":"` + machine + `"}'`
}

func TestPythonProbeTimeoutModes(t *testing.T) {
	setShortProbeTimeouts(t)
	ctx := context.Background()
	// The subprocess inherits stdout. Killing only the shell would leave the pipe open.
	python := fakePython(t, "sleep 10 & wait")
	start := time.Now()
	for _, tc := range []struct {
		ctx    context.Context
		reason string
	}{
		{ctx, "Python 版本检测超时（150 毫秒）"},
		{withPostInstallProbe(ctx), "Python 版本检测超时（400 毫秒）"},
	} {
		o, err := ProbePython(tc.ctx, python)
		if err != nil || o.Status != Incompatible || !o.transientTimeout || o.Reason != tc.reason {
			t.Fatalf("unexpected probe result: %+v, %v", o, err)
		}
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("probe subprocess pipe remained open for %s", elapsed)
	}

	parent, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	o, err := ProbePython(withPostInstallProbe(parent), python)
	if !errors.Is(err, context.DeadlineExceeded) || o.transientTimeout {
		t.Fatalf("parent deadline was classified as a probe timeout: %+v, %v", o, err)
	}
}

func TestPythonProbeDeterministicResults(t *testing.T) {
	t.Parallel()
	ctx := withPostInstallProbe(context.Background())
	for _, script := range []string{"echo invalid-json", "exit 23", `echo '{"version":"3.11.0"}'`} {
		o, err := ProbePython(ctx, fakePython(t, script))
		if err != nil || o.Status != Incompatible || o.transientTimeout {
			t.Fatalf("unexpected result for %q: %+v, %v", script, o, err)
		}
	}
	o, err := ProbePython(ctx, fakePython(t, pythonVersionScript()))
	if err != nil || o.Status != Available || o.transientTimeout {
		t.Fatalf("unexpected valid Python result: %+v, %v", o, err)
	}
}

func TestIsolatedPythonPreservesDeterministicExitAndReapsDescendant(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	// Parent exits deterministically with 42 while a grandchild keeps stdout open.
	script := "sleep 15 &\necho $! > '" + pidFile + "'\nexit 42"
	python := fakeDependencyPython(t, script)
	routine, postInstall, waitDelay := routineProbeTimeout, postInstallProbeTimeout, probeWaitDelay
	// Keep timeout below isolatedPython's WaitDelay so probeCtx expires while draining pipes.
	routineProbeTimeout, postInstallProbeTimeout, probeWaitDelay = 150*time.Millisecond, 150*time.Millisecond, 300*time.Millisecond
	t.Cleanup(func() {
		routineProbeTimeout, postInstallProbeTimeout, probeWaitDelay = routine, postInstall, waitDelay
	})

	o, err := ProbeDependencies(withPostInstallProbe(context.Background()), python, []byte("locked==1"))
	if err != nil || o.Status != Incompatible || o.transientTimeout || !strings.Contains(o.Reason, "exit_code=42") {
		t.Fatalf("deterministic exit 42 lost or misclassified as timeout: %+v, %v", o, err)
	}
	raw, readErr := os.ReadFile(pidFile)
	if readErr != nil {
		t.Fatalf("missing descendant pid file: %v", readErr)
	}
	pid, parseErr := strconv.Atoi(strings.TrimSpace(string(raw)))
	if parseErr != nil || pid <= 0 {
		t.Fatalf("invalid descendant pid %q: %v", string(raw), parseErr)
	}
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
	t.Fatalf("descendant pid %d survived after probe exited", pid)
}

func TestIsolatedPythonPreservesCrashSignalWhenDescendantHoldsPipeUntilTimeout(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	// Parent terminates with SIGABRT while a grandchild keeps stdout open past the probe timeout.
	script := "sleep 15 &\necho $! > '" + pidFile + "'\nkill -ABRT $$"
	python := fakeDependencyPython(t, script)
	routine, postInstall, waitDelay := routineProbeTimeout, postInstallProbeTimeout, probeWaitDelay
	// Keep timeout below isolatedPython's WaitDelay so probeCtx expires while draining pipes.
	routineProbeTimeout, postInstallProbeTimeout, probeWaitDelay = 150*time.Millisecond, 150*time.Millisecond, 300*time.Millisecond
	t.Cleanup(func() {
		routineProbeTimeout, postInstallProbeTimeout, probeWaitDelay = routine, postInstall, waitDelay
	})

	o, err := ProbeDependencies(withPostInstallProbe(context.Background()), python, []byte("locked==1"))
	if err != nil || o.Status != Incompatible || o.transientTimeout || !strings.Contains(o.Reason, "exit_code=-1") {
		t.Fatalf("deterministic SIGABRT misclassified as retryable timeout: %+v, %v", o, err)
	}
	raw, readErr := os.ReadFile(pidFile)
	if readErr != nil {
		t.Fatalf("missing descendant pid file: %v", readErr)
	}
	pid, parseErr := strconv.Atoi(strings.TrimSpace(string(raw)))
	if parseErr != nil || pid <= 0 {
		t.Fatalf("invalid descendant pid %q: %v", string(raw), parseErr)
	}
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
	t.Fatalf("descendant pid %d survived after SIGABRT probe exited", pid)
}
