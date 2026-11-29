package bootstrap

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zwhu/memlane/engine"
)

func TestSourcePreparationResumesVerifiedArchiveWithoutNetwork(t *testing.T) {
	archive, _, digest := sourceFixture(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(root, "engine")
	if err := os.Mkdir(destination, 0700); err != nil {
		t.Fatal(err)
	}
	d := SourceDriver{Spec: SourceSpec{Commit: "fixed-commit", URL: "https://invalid.example.test/must-not-download", SHA256: digest, Packages: []string{"cognee"}}}
	marker, _ := json.Marshal(d.Spec)
	if err := os.WriteFile(filepath.Join(destination, ".memlane-source.json"), marker, 0600); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(archive)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(destination, "service.tar.gz"), b, 0600); err != nil {
		t.Fatal(err)
	}
	r := Requirement{ID: "cognee-source", Version: d.Spec.Commit, Source: d.Spec.URL, Digest: d.Spec.SHA256, Destination: destination}
	if err := d.Install(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	o, err := d.Probe(context.Background(), r)
	if err != nil || o.Status != Available {
		t.Fatal(o, err)
	}
	// A second invocation validates and reuses; it never downloads over good data.
	if err := d.Install(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(destination, "source/cognee/__init__.py"), []byte("# modified"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := d.Install(context.Background(), r); err == nil {
		t.Fatal("modified source overwritten")
	}
}

func TestSourceInstallPreservesUnownedDirectory(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(root, "existing")
	if err := os.Mkdir(destination, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(destination, "user.txt"), []byte("retain"), 0600); err != nil {
		t.Fatal(err)
	}
	d := SourceDriver{Spec: SourceSpec{Commit: "fixed", URL: "https://invalid.example.test/no-download", SHA256: "fixed-sha"}}
	r := Requirement{ID: "cognee-source", Version: d.Spec.Commit, Source: d.Spec.URL, Digest: d.Spec.SHA256, Destination: destination}
	if err := d.Install(context.Background(), r); err == nil {
		t.Fatal("unowned destination accepted")
	}
	entries, _ := os.ReadDir(destination)
	if len(entries) != 1 || entries[0].Name() != "user.txt" {
		t.Fatal(entries)
	}
}

const testArtifact = "pinned artifact content"

func artifactTestServer(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	server := httptest.NewTLSServer(handler)
	oldFactory := artifactHTTPClientFactory
	artifactHTTPClientFactory = func(ctx context.Context) *http.Client {
		client := *server.Client()
		client.CheckRedirect = newArtifactHTTPClient(ctx).CheckRedirect
		return &client
	}
	t.Cleanup(func() {
		artifactHTTPClientFactory = oldFactory
		server.Close()
	})
	return server
}

func fetchTestArtifacts(server *httptest.Server, destination string, paths ...string) (ArtifactCandidate, error) {
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(testArtifact)))
	var candidates []ArtifactCandidate
	for _, path := range paths {
		candidates = append(candidates, ArtifactCandidate{URL: server.URL + path, SHA256: digest})
	}
	return fetchArtifactCandidates(context.Background(), candidates, func(ArtifactCandidate) string { return destination })
}

func checkTestArtifact(t *testing.T, destination string) {
	t.Helper()
	body, err := os.ReadFile(destination)
	if err != nil || string(body) != testArtifact {
		t.Fatalf("unexpected artifact: %q, %v", body, err)
	}
}

func TestArtifactUserAgentAndForbiddenMirrorFailover(t *testing.T) {
	server := artifactTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("User-Agent"); got != "Memlane/0.1.0-beta.3" {
			t.Errorf("unexpected user agent on %s: %q", r.URL.Path, got)
			http.Error(w, "user agent rejected", http.StatusForbidden)
			return
		}
		if r.Header.Get("Authorization") != "" {
			t.Error("authorization sent to a mirror")
		}
		switch r.URL.Path {
		case "/mirror":
			io.WriteString(w, testArtifact)
		case "/forbidden":
			http.Error(w, "unavailable", http.StatusForbidden)
		case "/fallback":
			http.Redirect(w, r, "/mirror", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	})
	dest := filepath.Join(t.TempDir(), "artifact")
	chosen, err := fetchTestArtifacts(server, dest, "/forbidden", "/fallback")
	if err != nil || chosen.URL != server.URL+"/fallback" {
		t.Fatalf("fallback failed: %+v, %v", chosen, err)
	}
	checkTestArtifact(t, dest)
}

func TestArtifactRedirectScopesAuthorizationAndRequiresHTTPS(t *testing.T) {
	redirect := newArtifactHTTPClient(context.Background()).CheckRedirect
	for _, tc := range []struct {
		url     string
		want    string
		blocked bool
	}{
		{"https://ghcr.io/v2/homebrew/core/openssl", "Bearer QQ==", false},
		{"https://ghcr.io/v2/other", "", false},
		{"https://mirror.example/openssl", "", false},
		{"https://sub.ghcr.io/v2/homebrew/core/openssl", "", false},
		{"http://mirror.example/openssl", "", true},
		{"https://user:password@mirror.example/openssl", "", true},
	} {
		req, err := http.NewRequest(http.MethodGet, tc.url, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer QQ==")
		err = redirect(req, nil)
		if (err != nil) != tc.blocked {
			t.Fatalf("unexpected redirect result for %s: %v", tc.url, err)
		}
		if !tc.blocked && (req.Header.Get("Authorization") != tc.want || req.Header.Get("User-Agent") != artifactUserAgent) {
			t.Fatalf("unexpected redirect headers for %s: %v", tc.url, req.Header)
		}
	}
}

func TestArtifactCandidateErrorsIncludeAllHostsPathsAndStatuses(t *testing.T) {
	server := artifactTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/empty":
			w.WriteHeader(http.StatusNoContent)
		case "/blocked":
			w.WriteHeader(http.StatusForbidden)
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	})
	dest := filepath.Join(t.TempDir(), "artifact")
	_, err := fetchTestArtifacts(server, dest, "/empty?secret=hidden", "/blocked", "/error")
	if err == nil {
		t.Fatal("failed candidates were accepted")
	}
	host := strings.TrimPrefix(server.URL, "https://")
	for _, expected := range []string{"/empty: artifact HTTP 204", "/blocked: artifact HTTP 403", "/error: artifact HTTP 500"} {
		if !strings.Contains(err.Error(), host+expected) {
			t.Errorf("missing %q in %v", host+expected, err)
		}
	}
	if strings.Contains(err.Error(), "hidden") {
		t.Fatalf("query leaked: %v", err)
	}
}

func TestArtifactStallCancelsBodyAndCleansPartialFileBeforeFallback(t *testing.T) {
	oldTimeout := artifactReadStallTimeout
	artifactReadStallTimeout = 100 * time.Millisecond
	t.Cleanup(func() { artifactReadStallTimeout = oldTimeout })
	dest := filepath.Join(t.TempDir(), "artifact")
	server := artifactTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/stalled" {
			io.WriteString(w, "partial")
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
			case <-time.After(3 * time.Second):
			}
			return
		}
		entries, err := os.ReadDir(filepath.Dir(dest))
		if err != nil || len(entries) != 0 {
			t.Errorf("first attempt left a file before fallback: %v, %v", entries, err)
		}
		io.WriteString(w, testArtifact)
	})
	start := time.Now()
	_, err := fetchTestArtifacts(server, dest, "/stalled")
	if err == nil || !strings.Contains(err.Error(), "artifact download stalled (no data for 100ms)") {
		t.Fatalf("missing stall diagnosis: %v", err)
	}
	chosen, err := fetchTestArtifacts(server, dest, "/stalled", "/healthy")
	if err != nil || chosen.URL != server.URL+"/healthy" || time.Since(start) >= 2*time.Second {
		t.Fatalf("stall did not fail over promptly: %+v, %v", chosen, err)
	}
	checkTestArtifact(t, dest)
	entries, err := os.ReadDir(filepath.Dir(dest))
	if err != nil || len(entries) != 1 || entries[0].Name() != filepath.Base(dest) {
		t.Fatalf("unexpected download files: %v, %v", entries, err)
	}
}

func TestArtifactDigestMismatchFailsClosedAcrossCandidates(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "artifact")
	server := artifactTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/verified" {
			if _, err := os.Stat(dest); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("destination was written before verification: %v", err)
			}
			io.WriteString(w, testArtifact)
			return
		}
		io.WriteString(w, "corrupted artifact")
	})
	_, err := fetchTestArtifacts(server, dest, "/bad", "/also-bad")
	if err == nil || strings.Count(err.Error(), "artifact digest mismatch") != 2 {
		t.Fatalf("expected both candidates to fail verification: %v", err)
	}
	if _, err := os.Stat(dest); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unverified destination exists: %v", err)
	}
	chosen, err := fetchTestArtifacts(server, dest, "/bad", "/verified")
	if err != nil || chosen.URL != server.URL+"/verified" {
		t.Fatalf("fallback failed: %+v, %v", chosen, err)
	}
	checkTestArtifact(t, dest)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestArtifactErrorsDoNotLeakMalformedRedirectOrProxySecrets(t *testing.T) {
	t.Run("malformed relative redirect with signed query", func(t *testing.T) {
		server := artifactTestServer(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Location", "/signed/%zz?sig=top-secret-signature")
			w.WriteHeader(http.StatusFound)
		})
		dest := filepath.Join(t.TempDir(), "artifact")
		_, err := fetchTestArtifacts(server, dest, "/redirect")
		if err == nil {
			t.Fatal("malformed redirect accepted")
		}
		if strings.Contains(err.Error(), "top-secret-signature") || strings.Contains(err.Error(), "%zz") {
			t.Fatalf("malformed redirect location leaked into error: %v", err)
		}
	})

	t.Run("proxy connect error hides upstream text", func(t *testing.T) {
		oldFactory := artifactHTTPClientFactory
		artifactHTTPClientFactory = func(context.Context) *http.Client {
			return &http.Client{
				Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					return nil, &url.Error{
						Op:  "Get",
						URL: req.URL.String(),
						Err: errors.New("proxyconnect tcp: 407 Proxy Authentication Required realm=corp-secret-token"),
					}
				}),
			}
		}
		t.Cleanup(func() { artifactHTTPClientFactory = oldFactory })

		dest := filepath.Join(t.TempDir(), "artifact")
		digest := fmt.Sprintf("%x", sha256.Sum256([]byte(testArtifact)))
		_, err := fetchArtifactCandidates(context.Background(), []ArtifactCandidate{
			{URL: "https://mirror.example.test/archive.tar.gz?token=hidden-query", SHA256: digest},
		}, func(ArtifactCandidate) string { return dest })
		if err == nil {
			t.Fatal("proxy failure accepted")
		}
		if strings.Contains(err.Error(), "corp-secret-token") || strings.Contains(err.Error(), "hidden-query") {
			t.Fatalf("proxy or query secret leaked into error: %v", err)
		}
		if !strings.Contains(err.Error(), "mirror.example.test/archive.tar.gz: proxy connection failed") {
			t.Fatalf("expected structured proxy classification, got: %v", err)
		}
	})
}

func TestManualInstallCommandsReflectSourceModeAndExcludeSecrets(t *testing.T) {
	root := "/tmp/memlane-manual-cmd-test"
	env, err := NewEnvironment(context.Background(), engine.BootstrapAssets, EnvironmentOptions{
		Root:           root,
		DownloadSource: DownloadSourceChina,
	})
	if err != nil {
		t.Fatalf("NewEnvironment failed: %v", err)
	}
	var items []Item
	for _, id := range []string{"uv", "python", "runtime", "cognee-source", "embedding"} {
		r, reqErr := env.Requirement(id)
		if reqErr != nil {
			t.Fatalf("Requirement(%s): %v", id, reqErr)
		}
		items = append(items, Item{Requirement: r, Observation: Observation{Status: Missing}})
	}
	plan := Plan{Items: items}

	chinaScript := ManualInstallScript(plan, env, DownloadSourceChina)
	for _, want := range []string{
		"astral.sh/uv/install.sh",
		"registry.npmmirror.com/-/binary/python-build-standalone/",
		"pypi.tuna.tsinghua.edu.cn/simple/",
		"mirrors.ustc.edu.cn/homebrew-bottles/v2/homebrew/core/",
		"modelscope.cn/models/Qdrant/bge-small-zh-v1.5/resolve/master/model_optimized.onnx",
		"gh-proxy.org/https://codeload.github.com/topoteretes/cognee/tar.gz/",
		"重新检测",
	} {
		if !strings.Contains(chinaScript, want) {
			t.Fatalf("china manual script missing %q\n%s", want, chinaScript)
		}
	}

	officialScript := ManualInstallScript(plan, env, DownloadSourceOfficial)
	for _, want := range []string{
		"uv python install 3.12.12",
		"ghcr.io/v2/homebrew/core/openssl/3/blobs/sha256:",
		"huggingface.co/Qdrant/bge-small-zh-v1.5/resolve/",
		"codeload.github.com/topoteretes/cognee/tar.gz/",
	} {
		if !strings.Contains(officialScript, want) {
			t.Fatalf("official manual script missing %q\n%s", want, officialScript)
		}
	}
	clean := func(s string) string {
		// Strip the fixed anonymous public GHCR pull header (`Bearer QQ==`) before secret scanning.
		return strings.ReplaceAll(strings.ToLower(s), "authorization: bearer qq==", "")
	}
	for _, forbidden := range []string{"authorization:", "bearer ", "access_token", "refresh_token", "api_key", "sk-", "eyj", "password", "secret"} {
		if strings.Contains(clean(chinaScript), forbidden) || strings.Contains(clean(officialScript), forbidden) {
			t.Fatalf("manual script must never include %q", forbidden)
		}
	}
}

func TestManualRuntimeCommandsRequireMaterializedLock(t *testing.T) {
	item := Item{Requirement: Requirement{ID: "runtime", Destination: t.TempDir()}}
	lock := filepath.Join(item.Requirement.Destination, "requirements.lock")
	script := ManualInstallCommand(item, nil, DownloadSourceChina)
	if strings.Contains(script, "uv pip sync") || strings.Contains(script, lock) ||
		!strings.Contains(script, "install --plan --component runtime --mirror china --json") ||
		!strings.Contains(script, "install --apply --plan-digest <PLAN_DIGEST> --component runtime") ||
		!strings.Contains(script, "artifacts.plan_digest") || !strings.Contains(script, PyPIIndexURLs(DownloadSourceChina)[0]) {
		t.Fatal(script)
	}
	if err := os.WriteFile(lock, []byte("# materialized"), 0600); err != nil {
		t.Fatal(err)
	}
	script = ManualInstallCommand(item, nil, DownloadSourceChina)
	if !strings.Contains(script, "uv pip sync") || !strings.Contains(script, lock) {
		t.Fatal(script)
	}
}

func TestMirrorMappingsPreserveDigestsAndDistinguishOfficialSources(t *testing.T) {
	if got := NormalizeDownloadSource(""); got != DownloadSourceChina {
		t.Fatalf("expected empty source to default to china, got %q", got)
	}
	if got := NormalizeDownloadSource("official"); got != DownloadSourceOfficial {
		t.Fatalf("expected official source, got %q", got)
	}

	uvOfficial := "https://github.com/astral-sh/uv/releases/download/0.12.3/uv-aarch64-apple-darwin.tar.gz"
	uvChina := ToolCandidates("uv", uvOfficial, pinnedUV0123Arm64OfficialSHA256, DownloadSourceChina)
	if len(uvChina) != 5 || uvChina[0].Format != "wheel" || !strings.Contains(uvChina[0].URL, "pypi.tuna.tsinghua.edu.cn") {
		t.Fatalf("unexpected uv china candidates: %+v", uvChina)
	}
	if uvChina[0].SHA256 != pinnedUV0123Arm64WheelSHA256 {
		t.Fatalf("unexpected uv wheel digest: %q", uvChina[0].SHA256)
	}

	pyOfficial := "https://github.com/astral-sh/python-build-standalone/releases/download/20260211/cpython-3.12.12%2B20260211-aarch64-apple-darwin-install_only_stripped.tar.gz"
	const pySHA = "22625deaf5757e7c266cf1a096c9151a06b598b1e14632a2ec9993d58ec5fe84"
	pyChina := ToolCandidates("python", pyOfficial, pySHA, DownloadSourceChina)
	if !strings.HasPrefix(pyChina[0].URL, "https://registry.npmmirror.com/-/binary/python-build-standalone/20260211/cpython-3.12.12%2B20260211-") {
		t.Fatalf("unexpected python china mirror URL: %q", pyChina[0].URL)
	}
	if pyChina[0].SHA256 != pySHA {
		t.Fatalf("python mirror must preserve SHA256")
	}

	sslOfficial := "https://ghcr.io/v2/homebrew/core/openssl/3/blobs/sha256:" + pinnedOpenSSL359Arm64BlobSHA256
	sslChina := NativeCandidates(sslOfficial, pinnedOpenSSL359Arm64BlobSHA256, DownloadSourceChina)
	if len(sslChina) != 3 || sslChina[0].URL != "https://mirrors.ustc.edu.cn/homebrew-bottles"+strings.TrimPrefix(sslOfficial, "https://ghcr.io") || sslChina[1].URL != "https://mirrors.tuna.tsinghua.edu.cn/homebrew-bottles/openssl%403-3.5.9.arm64_sequoia.bottle.tar.gz" {
		t.Fatalf("unexpected openssl china candidates: %+v", sslChina)
	}

	srcOfficial := "https://codeload.github.com/topoteretes/cognee/tar.gz/ec6f40859e5f2df9e7862dde27d580ac3268ed43"
	const srcSHA = "6e11047ef690efedac06653c67a11bea0c0e0a8c6af0c89dad634574f4bc01bc"
	srcChina := SourceCandidates(srcOfficial, srcSHA, DownloadSourceChina)
	if len(srcChina) != 3 || srcChina[0].URL != "https://gh-proxy.org/"+srcOfficial || srcChina[1].URL != "https://gh-proxy.com/"+srcOfficial {
		t.Fatalf("unexpected source china candidates: %+v", srcChina)
	}

	mf := ModelFile{
		Name:   "model_optimized.onnx",
		SHA256: "1294ea4b6331115a353d81f96b85e8c8d7fdcc284453d5b2fab5b016230aad38",
		URL:    "https://huggingface.co/Qdrant/bge-small-zh-v1.5/resolve/46fbe35fd4374a00fee7de77dfddaeb6dd6a2c59/model_optimized.onnx",
	}
	mfChina := ModelFileCandidates("Qdrant/bge-small-zh-v1.5", mf, DownloadSourceChina)
	if len(mfChina) != 2 || mfChina[0].URL != "https://modelscope.cn/models/Qdrant/bge-small-zh-v1.5/resolve/master/model_optimized.onnx" || mfChina[0].SHA256 != mf.SHA256 {
		t.Fatalf("unexpected model china candidate: %+v", mfChina)
	}
	for _, tc := range []struct {
		mirrors             []ArtifactCandidate
		url, digest, format string
		wheels              int
	}{
		{uvChina, uvOfficial, pinnedUV0123Arm64OfficialSHA256, "tar.gz", 2},
		{pyChina, pyOfficial, pySHA, "tar.gz", 0},
		{sslChina, sslOfficial, pinnedOpenSSL359Arm64BlobSHA256, "tar.gz", 0},
		{srcChina, srcOfficial, srcSHA, "tar.gz", 0},
		{mfChina, mf.URL, mf.SHA256, "raw", 0},
	} {
		if last := tc.mirrors[len(tc.mirrors)-1]; last != (ArtifactCandidate{URL: tc.url, SHA256: tc.digest, Format: tc.format}) {
			t.Fatalf("unexpected official fallback: %+v", last)
		}
		seen := map[string]bool{}
		for i, candidate := range tc.mirrors {
			digest := tc.digest
			if i < tc.wheels {
				digest = pinnedUV0123Arm64WheelSHA256
			}
			if seen[candidate.URL] || candidate.SHA256 != digest {
				t.Fatalf("duplicate candidate or changed digest: %+v", candidate)
			}
			seen[candidate.URL] = true
		}
	}

	mfOff := ModelFileCandidates("Qdrant/bge-small-zh-v1.5", mf, DownloadSourceOfficial)
	if mfOff[0].URL != mf.URL {
		t.Fatalf("expected official URL untouched, got %q", mfOff[0].URL)
	}
}

func TestParseScutilProxyAndMatching(t *testing.T) {
	sample := `<dictionary> {
  ExceptionsList : <array> {
    0 : *.local
    1 : 127.0.0.1
    2 : localhost
  }
  HTTPEnable : 1
  HTTPPort : 7890
  HTTPProxy : 127.0.0.1
  HTTPSEnable : 1
  HTTPSPort : 7890
  HTTPSProxy : 127.0.0.1
  SOCKSEnable : 1
  SOCKSPort : 7891
  SOCKSProxy : 127.0.0.1
}`
	cfg := parseScutilProxy(sample)
	if cfg.HTTPProxy != "http://127.0.0.1:7890" {
		t.Fatalf("unexpected HTTPProxy: %q", cfg.HTTPProxy)
	}
	if cfg.HTTPSProxy != "http://127.0.0.1:7890" {
		t.Fatalf("unexpected HTTPSProxy: %q", cfg.HTTPSProxy)
	}
	if cfg.SOCKSProxy != "socks5://127.0.0.1:7891" {
		t.Fatalf("unexpected SOCKSProxy: %q", cfg.SOCKSProxy)
	}

	req := httptest.NewRequest(http.MethodGet, "https://pypi.tuna.tsinghua.edu.cn/simple/", nil)
	u, err := cfg.proxyURLFor(req)
	if err != nil || u == nil || u.String() != "http://127.0.0.1:7890" {
		t.Fatalf("unexpected proxy URL for external host: %v %v", u, err)
	}

	localReq := httptest.NewRequest(http.MethodGet, "https://127.0.0.1:8080/health", nil)
	u, err = cfg.proxyURLFor(localReq)
	if err != nil || u != nil {
		t.Fatalf("expected exception host to bypass proxy, got %v %v", u, err)
	}

	localDomainReq := httptest.NewRequest(http.MethodGet, "https://myhost.local/test", nil)
	u, err = cfg.proxyURLFor(localDomainReq)
	if err != nil || u != nil {
		t.Fatalf("expected *.local host to bypass proxy, got %v %v", u, err)
	}
}
