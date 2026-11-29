package controlplane

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

const testManagementToken = "controlmanagedtokenabcdef0123456789"

func testClient(t *testing.T, origin string) *Client {
	t.Helper()
	tokenFile := filepath.Join(t.TempDir(), "management.token")
	if err := os.WriteFile(tokenFile, []byte(testManagementToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return NewClient(Config{URL: origin, ManagementTokenFile: tokenFile})
}

// Use a real IPv4 listener when available. On restricted runners, send the
// same HTTP requests over an in-memory connection to the test handler.
func testHTTPServer(t *testing.T, fallbackAddress string, handler http.HandlerFunc) (string, func(*Client)) {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err == nil {
		server := &httptest.Server{Listener: listener, Config: &http.Server{Handler: handler}}
		server.Start()
		t.Cleanup(server.Close)
		return server.URL, func(*Client) {}
	}
	if !errors.Is(err, syscall.EPERM) && !errors.Is(err, syscall.EACCES) {
		t.Fatal(err)
	}
	t.Log("TCP bind denied, testing HTTP over net.Pipe")
	return "http://" + fallbackAddress, func(client *Client) {
		transport := NewLoopbackTransport()
		transport.DisableKeepAlives = true
		transport.DialContext = func(_ context.Context, _, address string) (net.Conn, error) {
			if address != fallbackAddress {
				t.Errorf("unexpected dial address %q", address)
				return nil, errors.New("unexpected address")
			}
			conn, peer := net.Pipe()
			go func() {
				defer peer.Close()
				req, err := http.ReadRequest(bufio.NewReader(peer))
				if err != nil {
					t.Error(err)
					return
				}
				defer req.Body.Close()
				response := httptest.NewRecorder()
				handler.ServeHTTP(response, req)
				result := response.Result()
				defer result.Body.Close()
				if err := result.Write(peer); err != nil && !errors.Is(err, io.ErrClosedPipe) {
					t.Error(err)
				}
			}()
			return conn, nil
		}
		client.HTTP = &http.Client{Transport: transport, Timeout: 5 * time.Second}
	}
}

func TestControlPlaneHasZeroMyGoDependency(t *testing.T) {
	goCommand := filepath.Join(runtime.GOROOT(), "bin", "go")
	cmd := exec.Command(goCommand, "list", "-deps", "github.com/zwhu/memlane/internal/controlplane")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go list: %v\n%s", err, out)
	}
	for _, name := range []string{"github.com/egoist/mygo", "github.com/zwhu/memlane/app", "github.com/ebitengine/purego", "internal/bootstrap", "internal/supervisor"} {
		if strings.Contains(string(out), name) {
			t.Errorf("unexpected dependency: %s", name)
		}
	}
}

func TestLoopbackClientDisablesProxy(t *testing.T) {
	var redirected atomic.Bool
	proxyURL, _ := testHTTPServer(t, "127.0.0.1:12346", func(w http.ResponseWriter, r *http.Request) {
		t.Error("intercepting proxy received a request")
		w.WriteHeader(http.StatusBadGateway)
	})
	for _, name := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "ALL_PROXY"} {
		t.Setenv(name, proxyURL)
	}
	if NewLoopbackTransport().Proxy != nil {
		t.Fatal("loopback transport has a proxy function")
	}
	original := &http.Client{Timeout: time.Second}
	cloned := NewLoopbackHTTPClient(original, 0)
	if cloned == original || cloned.Transport != sharedLoopbackTransport || original.Transport != nil ||
		cloned.Timeout != original.Timeout || cloned.CheckRedirect(nil, nil) != http.ErrUseLastResponse {
		t.Fatal("override was not cloned with the loopback defaults")
	}
	if got := NewLoopbackHTTPClient(nil, 0); got.Timeout != 125*time.Second || got.Transport != cloned.Transport {
		t.Fatal("unexpected default loopback client")
	}

	const canary = "raw-canary-secret"
	origin, configureTransport := testHTTPServer(t, "127.0.0.1:12345", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+testManagementToken {
			t.Error("management authorization missing")
		}
		switch r.URL.Path {
		case "/direct":
			if r.Header.Get("X-Test") != "forwarded" {
				t.Error("custom header missing")
			}
			fmt.Fprint(w, `{"direct":true}`)
		case "/redirect":
			http.Redirect(w, r, "/redirected", http.StatusFound)
		case "/redirected":
			redirected.Store(true)
		case "/error":
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprintf(w, `{"error":"%s %s","code":"%s","phase":"%s"}`, canary, testManagementToken, testManagementToken, canary)
		default:
			t.Error("unexpected request")
		}
	})

	client := testClient(t, origin+"/")
	configureTransport(client)
	ctx := context.Background()
	var output map[string]bool
	headers := map[string]string{"authorization": "Bearer unwanted", "X-Test": "forwarded"}
	if err := client.RequestWithHeaders(ctx, "GET", "/direct", headers, nil, &output, 20); err != nil || !output["direct"] {
		t.Fatalf("direct request: output=%v, err=%v", output, err)
	}
	if err := client.RequestWithHeaders(ctx, "GET", "/direct", headers, nil, &output, 5); err == nil {
		t.Error("oversize response succeeded")
	}
	if client.HTTP == nil {
		client.HTTP = &http.Client{}
	}
	client.HTTP.CheckRedirect = func(*http.Request, []*http.Request) error { return nil }
	var ce *ControlError
	err := client.Request(ctx, "GET", "/redirect", nil, nil)
	if !errors.As(err, &ce) || ce.Status != http.StatusFound || redirected.Load() {
		t.Fatalf("redirect refusal: %v", err)
	}
	err = client.Request(ctx, "GET", "/error", nil, nil)
	if !errors.As(err, &ce) || !ce.IsAuthDenied() {
		t.Fatalf("auth denial: %v", err)
	}
	encoded, err := json.Marshal(ce)
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{canary, testManagementToken, "management.token"} {
		if strings.Contains(ce.Error(), bad) || strings.Contains(string(encoded), bad) {
			t.Error("structured error exposed a canary")
		}
	}

	for _, path := range []string{"http://example.com/a", "//example.com", "/%2Fexample.com", "/\\example.com", "/foo/%2e%2e/bar", "/a#"} {
		if err := client.Request(ctx, "GET", path, nil, nil); err == nil {
			t.Errorf("accepted malformed path %q", path)
		}
	}
	for _, origin := range []string{"http://localhost:123", "http://127.0.0.1:65536", "http://127.0.0.1:0",
		"https://127.0.0.1:12", "http://someone@127.0.0.1:12", "http://127.0.0.1:12?", "http://127.0.0.1:12#", "http://127.0.0.1:12/api"} {
		client.Config.URL = origin
		if err := client.Request(ctx, "GET", "/direct", nil, nil); err == nil {
			t.Errorf("accepted malformed origin %q", origin)
		}
	}
}

type failingTransport struct{}

func (failingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return nil, fmt.Errorf("%s via http://proxyuser:proxypass@example.test", req.Header.Get("Authorization"))
}

func TestTransportErrorIsSafe(t *testing.T) {
	client := testClient(t, "http://127.0.0.1:123")
	client.HTTP = &http.Client{Transport: failingTransport{}}
	for _, method := range []string{"GET", "POST"} {
		err := client.Request(context.Background(), method, "/v1/connections?secret=hidden", nil, nil)
		if err == nil {
			t.Fatal("failing transport succeeded")
		}
		for _, bad := range []string{testManagementToken, "proxyuser", "proxypass", "hidden"} {
			if strings.Contains(err.Error(), bad) {
				t.Error("transport error exposed a credential")
			}
		}
	}
}

func TestReadPrivateToken(t *testing.T) {
	path := filepath.Join(t.TempDir(), "management.token")
	if err := os.WriteFile(path, []byte("  "+testManagementToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if token, err := ReadPrivateToken(path, 32, true); err != nil || token != testManagementToken {
		t.Fatal("private token was not read and trimmed")
	}
	if _, err := ReadPrivateToken(path, len(testManagementToken)+1, true); err == nil {
		t.Fatal("short token accepted")
	}
	link := path + "-link"
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadPrivateToken(link, 32, true); err == nil {
		t.Fatal("private symlink accepted")
	}
	if _, err := ReadPrivateToken(link, 32, false); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadPrivateToken(path, 32, true); err == nil {
		t.Fatal("non-private token accepted")
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, make([]byte, 64<<10+1), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadPrivateToken(path, 32, true); err == nil {
		t.Fatal("oversize token accepted")
	}
}

func TestRedactSecretText(t *testing.T) {
	input := `Authorization: Bearer auth-canary
Proxy-Authorization: Basic proxy-auth-canary
{"X-Api-Key":"api-canary","password":"quoted pass-canary","token":"token-canary","secret":"secret-canary"}
Cookie: session=cookie-canary; id=second-cookie-canary
api_key=key-canary&keep=yes
Bearer bearer-canary, Basic basic-canary
sk-canary-key eyJcanary.header.signature
https://proxy-user:proxy-pass@proxy.example:4321 /Users/local-user/project /home/home-user/project`
	got := RedactSecretText(input)
	for _, bad := range []string{"canary", "proxy-user", "proxy-pass", "local-user", "home-user", ".signature"} {
		if strings.Contains(got, bad) {
			t.Errorf("redaction left %q in %q", bad, got)
		}
	}
	for _, want := range []string{"keep=yes", "proxy.example:4321", "/[REDACTED]/project"} {
		if !strings.Contains(got, want) {
			t.Errorf("redaction removed context %q", want)
		}
	}
}

func TestControlErrorReadIsBounded(t *testing.T) {
	reader := strings.NewReader(strings.Repeat("x", 8192))
	ce := decodeControlError(http.StatusBadGateway, reader, "")
	if reader.Len() != 4096 || ce.Code != "" || !strings.Contains(ce.Error(), "502") {
		t.Fatalf("unexpected error read: remaining=%d, error=%#v", reader.Len(), ce)
	}
}

func resultOf[T any](result T, err error) (any, error) { return result, err }

func TestTypedClientMethods(t *testing.T) {
	ctx := context.Background()
	const (
		id        = "codex+home?#"
		path      = "/v1/connections/codex+home%3F%23/"
		op        = "ui-cli-example"
		opPath    = "/v1/connections/operations/" + op
		dryRun    = `{"dry_run":true}`
		revision  = 4
		body      = `{"expected_revision":4,"operation_id":"ui-cli-example"}`
		shaBody   = `{"expected_revision":4,"operation_id":"ui-cli-example","proposed_sha256":"reviewed"}`
		action    = `{"revision":4,"operation_id":"ui-cli-example","outcome":"ok","phase":"complete","connection":{"instance_id":"codex+home?#","needs_hook_repair":true,"repair_reason":"stale","repair_summary":"remove stale hook"}}`
		receipt   = `{"recorded":true,"operation_id":"ui-cli-example","safe_to_unlock":true,"result":` + action + `}`
		directory = `{"revision":4,"connections":[{"instance_id":"codex+home?#"}]}`
	)
	wantAction := ConnectionActionResult{
		Revision: revision, OperationID: op, Outcome: "ok", Phase: "complete",
		Connection: AgentConnection{ID: id, NeedsHookRepair: true, RepairReason: "stale", RepairSummary: "remove stale hook"},
	}
	wantReceipt := ConnectionOperationReceipt{Recorded: true, OperationID: op, SafeToUnlock: true, Result: &wantAction}
	wantDirectory := ConnectionsDirectory{Revision: revision, Connections: []AgentConnection{{ID: id}}}
	tests := []struct {
		name, method, target, body, response string
		call                                 func(*Client) (any, error)
		want                                 any
	}{
		{"capabilities", "GET", "/v1/capabilities", "", `{"api_versions":["v1"],"reading_contract":"catalog-cursor-v1","features":["demo"]}`,
			func(c *Client) (any, error) { return resultOf(c.Capabilities(ctx)) },
			ControlCapabilities{APIVersions: []string{"v1"}, ReadingContract: "catalog-cursor-v1", Features: []string{"demo"}}},
		{"connections", "GET", "/v1/connections", "", directory,
			func(c *Client) (any, error) { return resultOf(c.Connections(ctx, false)) }, wantDirectory},
		{"force connections", "GET", "/v1/connections?force=1", "", directory,
			func(c *Client) (any, error) { return resultOf(c.Connections(ctx, true)) }, wantDirectory},
		{"preview", "GET", path + "preview", "", `{"revision":4,"ok":true,"target":"/host/config","preview":{"baseline_sha256":"before","proposed_sha256":"new"},"diff_summary":"change","preserve_other_plugins":true,"requires_reload":false,"requires_host_trust":true}`,
			func(c *Client) (any, error) { return resultOf(c.PreviewConnection(ctx, id)) },
			ConnectionPreview{Revision: revision, OK: true, Target: "/host/config", Preview: &CodexConnectionPreview{BaselineSHA256: "before", ProposedSHA: "new"},
				DiffSummary: "change", PreserveOtherPlugins: new(true), RequiresReload: new(false), RequiresHostTrust: new(true)}},
		{"blocked preview", "GET", path + "preview", "", `{"revision":4,"ok":false,"blockers":["host_configuration_changed"],"blocker_details":[{"code":"host_configuration_changed","status":409,"phase":"pre_mutation"}]}`,
			func(c *Client) (any, error) { return resultOf(c.PreviewConnection(ctx, id)) },
			ConnectionPreview{Revision: revision, Blockers: []string{"host_configuration_changed"},
				BlockerDetails: []BlockerDetail{{Code: "host_configuration_changed", Status: 409, Phase: "pre_mutation"}}}},
		{"prepare", "POST", path + "prepare", body, action,
			func(c *Client) (any, error) { return resultOf(c.PrepareConnection(ctx, id, revision, op)) }, wantAction},
		{"activate", "POST", path + "activate", shaBody, action,
			func(c *Client) (any, error) { return resultOf(c.ActivateConnection(ctx, id, revision, op, "reviewed")) }, wantAction},
		{"review", "POST", path + "review", body, action,
			func(c *Client) (any, error) { return resultOf(c.ReviewConnection(ctx, id, revision, op)) }, wantAction},
		{"allow capture", "POST", path + "allow_capture", shaBody, action,
			func(c *Client) (any, error) { return resultOf(c.AllowCapture(ctx, id, revision, op, "reviewed")) }, wantAction},
		{"defer capture", "POST", path + "defer_capture", shaBody, action,
			func(c *Client) (any, error) { return resultOf(c.DeferCapture(ctx, id, revision, op, "reviewed")) }, wantAction},
		{"environment", "POST", "/v1/connections/environment", `{"kind":"codex","profile":"default","expected_revision":4}`, directory,
			func(c *Client) (any, error) { return resultOf(c.SelectEnvironment(ctx, "codex", "default", revision)) }, wantDirectory},
		{"repair", "POST", path + "repair-trae-hooks", `{"expected_revision":4,"operation_id":"ui-cli-example","reviewed_sha":"reviewed"}`,
			`{"revision":4,"operation_id":"ui-cli-example","repaired":true,"preserved_third_party_groups":2,"removed_events":["end"],"reviewed_sha":"reviewed"}`,
			func(c *Client) (any, error) { return resultOf(c.RepairTraeHooks(ctx, id, revision, op, "reviewed")) },
			TraeHooksRepairResult{Revision: revision, OperationID: op, Repaired: true, PreservedThirdPartyGroups: 2, RemovedEvents: []string{"end"}, ReviewedSHA: "reviewed"}},
		{"preview repair", "POST", "/v1/connections/trae%2Fhome/repair-trae-hooks", dryRun,
			`{"needs_hook_repair":true,"repairable":true,"mode":"roll_forward","repair_reason":"stale","repair_summary":"update hooks","baseline_sha256":"baseline","proposed_sha256":"proposed","reviewed_sha":"reviewed","removed_events":["end"],"retained_events":["start"],"updated_events":["stop"],"preserved_third_party_groups":2,"backup_plan":"backup hooks","roll_forward_artifact":true,"blockers":[{"code":"example","status":409,"phase":"pre_mutation"}]}`,
			func(c *Client) (any, error) { return resultOf(c.PreviewRepairTraeHooks(ctx, "trae/home")) },
			TraeHooksRepairResult{NeedsHookRepair: true, Repairable: true, Mode: "roll_forward", RepairReason: "stale",
				RepairSummary: "update hooks", BaselineSHA256: "baseline", ProposedSHA256: "proposed", ReviewedSHA: "reviewed",
				RemovedEvents: []string{"end"}, RetainedEvents: []string{"start"}, UpdatedEvents: []string{"stop"},
				PreservedThirdPartyGroups: 2, BackupPlan: "backup hooks", RollForwardArtifact: true,
				Blockers: []BlockerDetail{{Code: "example", Status: 409, Phase: "pre_mutation"}}}},
		{"operation", "GET", opPath, "", receipt,
			func(c *Client) (any, error) { return resultOf(c.ConnectionOperation(ctx, op)) }, wantReceipt},
		{"hook repair receipt", "GET", opPath, "",
			`{"recorded":true,"operation_id":"ui-cli-example","action":"repair-trae-hooks","status":"complete","result":{"repaired":true,"mode":"orphan_cleanup","removed_events":["SessionEnd"],"retained_events":["Stop"],"preserved_third_party_groups":2}}`,
			func(c *Client) (any, error) { return resultOf(c.ConnectionOperation(ctx, op)) },
			ConnectionOperationReceipt{Recorded: true, OperationID: op, Action: "repair-trae-hooks", Status: "complete",
				Result: &ConnectionActionResult{Repaired: true, Mode: "orphan_cleanup", RemovedEvents: []string{"SessionEnd"},
					RetainedEvents: []string{"Stop"}, PreservedThirdPartyGroups: 2}}},
		{"reconcile with revision", "POST", opPath + "/reconcile", `{"expected_revision":4}`, receipt,
			func(c *Client) (any, error) { return resultOf(c.ReconcilePendingOperation(ctx, op, revision)) }, wantReceipt},
		{"reconcile with zero revision", "POST", opPath + "/reconcile", `{"expected_revision":0}`, receipt,
			func(c *Client) (any, error) { return resultOf(c.ReconcilePendingOperation(ctx, op, 0)) }, wantReceipt},
		{"preview reconcile", "POST", "/v1/connections/operations/ui%2Fcli/reconcile", dryRun,
			`{"recorded":true,"operation_id":"ui/cli","revision":4,"instance_id":"codex+home?#","action":"activate","status":"unknown","phase":"pre_mutation","error_code":"interrupted","reconcilable":true,"safe_to_unlock":false,"result":null}`,
			func(c *Client) (any, error) { return resultOf(c.PreviewReconcilePendingOperation(ctx, "ui/cli")) },
			ConnectionOperationReceipt{Recorded: true, OperationID: "ui/cli", Revision: revision, InstanceID: id,
				Action: "activate", Status: "unknown", Phase: "pre_mutation", ErrorCode: "interrupted", Reconcilable: true}},
		{"preview reconcile already complete", "POST", opPath + "/reconcile", dryRun,
			`{"recorded":true,"operation_id":"ui-cli-example","revision":4,"action":"activate","status":"complete","outcome":"ok","phase":"complete","already_complete":true,"safe_to_unlock":true,"result":` + action + `}`,
			func(c *Client) (any, error) { return resultOf(c.PreviewReconcilePendingOperation(ctx, op)) },
			ConnectionOperationReceipt{Recorded: true, OperationID: op, Revision: revision, Action: "activate", Status: "complete",
				Outcome: "ok", Phase: "complete", AlreadyComplete: true, SafeToUnlock: true, Result: &wantAction}},
		{"preview reconcile unrecorded", "POST", opPath + "/reconcile", `{"dry_run":true,"instance_id":"codex+home?#","action":"activate"}`,
			`{"recorded":false,"status":"unrecorded","reconcilable":true,"safe_to_unlock":false}`,
			func(c *Client) (any, error) {
				return resultOf(c.PreviewReconcilePendingOperationFor(ctx, op, id, "activate"))
			}, ConnectionOperationReceipt{Status: "unrecorded", Reconcilable: true}},
		{"apply reconcile unrecorded", "POST", opPath + "/reconcile", `{"expected_revision":4,"instance_id":"codex+home?#","action":"activate"}`,
			`{"recorded":true,"revision":5,"operation_id":"ui-cli-example","instance_id":"codex+home?#","action":"activate","status":"complete","outcome":"rejected","phase":"pre_mutation","reconcilable":true,"reconciled":true,"safe_to_unlock":true}`,
			func(c *Client) (any, error) {
				return resultOf(c.ReconcilePendingOperationFor(ctx, op, revision, id, "activate"))
			}, ConnectionOperationReceipt{Recorded: true, Revision: 5, OperationID: op, InstanceID: id, Action: "activate",
				Status: "complete", Outcome: "rejected", Phase: "pre_mutation", Reconcilable: true, Reconciled: true, SafeToUnlock: true}},
		{"apply reconcile with context and zero revision", "POST", opPath + "/reconcile", `{"expected_revision":0,"instance_id":"codex+home?#","action":"activate"}`, receipt,
			func(c *Client) (any, error) {
				return resultOf(c.ReconcilePendingOperationFor(ctx, op, 0, id, "activate"))
			}, wantReceipt},
		{"runtime monitor", "GET", "/v1/runtime/monitor", "", `{"state":"running","processes":{"worker":{"pid":42}}}`,
			func(c *Client) (any, error) { return resultOf(c.RuntimeMonitor(ctx, false)) },
			ServiceMonitorSnapshot{State: "running", Processes: map[string]MonitoredProcess{"worker": {PID: 42}}}},
		{"runtime monitor with logs", "GET", "/v1/runtime/monitor?include_logs=1", "", `{"log_tail":["log"]}`,
			func(c *Client) (any, error) { return resultOf(c.RuntimeMonitor(ctx, true)) }, ServiceMonitorSnapshot{LogTail: []string{"log"}}},
		{"generation", "GET", "/v1/generation", "", `{"revision":4,"active":{"id":"model","revision":2},"profiles":{"model":[{"revision":2,"profile":{"temperature":0}}]}}`,
			func(c *Client) (any, error) { return resultOf(c.GenerationState(ctx)) },
			GenerationDirectory{Revision: revision, Active: &GenerationRef{ID: "model", Revision: 2},
				Profiles: map[string][]GenerationRow{"model": {{Revision: 2, Profile: GenerationProfile{Temperature: new(float64)}}}}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			origin, configureTransport := testHTTPServer(t, "127.0.0.1:12345", func(w http.ResponseWriter, r *http.Request) {
				if r.Method != tc.method || r.RequestURI != tc.target {
					t.Errorf("request = %s %s, want %s %s", r.Method, r.RequestURI, tc.method, tc.target)
				}
				raw, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
				}
				if tc.body == "" {
					if len(raw) != 0 {
						t.Errorf("unexpected request body %s", raw)
					}
				} else {
					var got, want map[string]any
					err := json.Unmarshal(raw, &got)
					if err != nil || json.Unmarshal([]byte(tc.body), &want) != nil || !reflect.DeepEqual(got, want) {
						t.Errorf("request body %s, want %s", raw, tc.body)
					}
				}
				fmt.Fprint(w, tc.response)
			})
			client := testClient(t, origin)
			configureTransport(client)

			got, err := tc.call(client)
			if err != nil || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("result=%#v err=%v, want %#v", got, err, tc.want)
			}
		})
	}
}

func TestReconcilePendingOperationRejectsNegativeRevision(t *testing.T) {
	origin, configureTransport := testHTTPServer(t, "127.0.0.1:12345", func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected reconcile request: %s %s", r.Method, r.RequestURI)
		w.WriteHeader(http.StatusBadRequest)
	})
	client := testClient(t, origin)
	configureTransport(client)
	_, err := client.ReconcilePendingOperationFor(t.Context(), "reviewed-operation", -1, "", "activate")
	if err == nil || err.Error() != "expected_revision must be non-negative" {
		t.Fatalf("reconcile error = %v", err)
	}
}

func TestPreMutationControlError(t *testing.T) {
	origin, configureTransport := testHTTPServer(t, "127.0.0.1:12345", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
		fmt.Fprint(w, `{"error":"loud secret canary","code":"revision_conflict","phase":"pre_mutation"}`)
	})
	client := testClient(t, origin)
	configureTransport(client)
	_, err := client.ActivateConnection(context.Background(), "codex", 4, "ui-cli-example", "sha")
	var ce *ControlError
	if !errors.As(err, &ce) || !ce.IsConflict() || !ce.IsPreMutationRejected() ||
		!ce.IsCode(http.StatusConflict, "revision_conflict") || strings.Contains(ce.Error(), "canary") {
		t.Fatalf("unexpected conflict: %#v, %v", ce, err)
	}
	ce = decodeControlError(http.StatusConflict, strings.NewReader(`{"error":"revision_conflict"}`), "")
	if ce.IsPreMutationRejected() || !ce.IsCode(http.StatusConflict, "revision_conflict") {
		t.Fatalf("unexpected legacy conflict: %#v", ce)
	}
}

func TestConnectionPreviewAndCapabilitiesHelpers(t *testing.T) {
	var decoded ConnectionPreview
	if err := json.Unmarshal([]byte(`{"revision":4,"plan_digest":"reviewed-plan"}`), &decoded); err != nil || decoded.PlanDigest != "reviewed-plan" {
		t.Fatalf("decoded preview = %+v, %v", decoded, err)
	}
	preview := ConnectionPreview{
		ProposedSHA256: "top", ReviewedSHA: "reviewed",
		Preview:    &CodexConnectionPreview{ProposedSHA: "preview"},
		Connection: &AgentConnection{Preview: &CodexConnectionPreview{ProposedSHA: "connection"}},
	}
	for _, want := range []string{"top", "preview", "connection", "reviewed"} {
		if got := preview.EffectiveProposedSHA(); got != want {
			t.Fatalf("effective SHA = %q, want %q", got, want)
		}
		switch want {
		case "top":
			preview.ProposedSHA256 = ""
		case "preview":
			preview.Preview = nil
		case "connection":
			preview.Connection = nil
		}
	}
	caps := ControlCapabilities{ReadingContract: "catalog-cursor-v1", Features: []string{"demo"}}
	if !caps.HasFeature("catalog-cursor-v1") || !caps.HasFeature("demo") || caps.HasFeature("missing") {
		t.Fatal("unexpected capability lookup")
	}
}

func TestUIOperationConnectionAction(t *testing.T) {
	for kind, want := range map[string]string{
		"connection_prepare": "prepare", "connection_activate": "activate",
		"connection_repair_trae_hooks": "repair-trae-hooks", "connection_allow_capture": "allow_capture",
		"connection_defer_capture": "defer_capture", "connection_review": "review",
		"save": "", "next": "", "handoffs": "", "validations": "", "delete": "", "": "", "connection_other": "",
	} {
		if got := (UIOperation{Kind: kind}).ConnectionAction(); got != want {
			t.Errorf("ConnectionAction(%q) = %q, want %q", kind, got, want)
		}
	}
}

func TestAtomicUIOperationsJournal(t *testing.T) {
	gui, cli := NewUIOperationID(), NewCLIOperationID()
	if !ValidOperationID(gui) || !ValidOperationID(cli) || !strings.HasPrefix(gui, "ui-") || !strings.HasPrefix(cli, "ui-cli-") || gui == cli {
		t.Fatalf("unexpected operation IDs %q, %q", gui, cli)
	}
	for _, id := range []string{"../x", "cli-123", "ui-", "ui-a\n", "ui-" + strings.Repeat("a", 62)} {
		if ValidOperationID(id) {
			t.Errorf("accepted malformed ID %q", id)
		}
	}
	parent := t.TempDir()
	root := OperationsDir(filepath.Join(parent, "generation.json"), filepath.Join(parent, "management.token"))
	if root != filepath.Join(parent, "generation.json.ui-operations") ||
		OperationsDir("", filepath.Join(parent, "management.token")) != filepath.Join(parent, "generation-ui-operations") ||
		OperationsDir("", "") != "" {
		t.Fatal("unexpected operation journal location")
	}
	loaded, err := LoadUIOperations(root)
	if err != nil || loaded != nil {
		t.Fatalf("missing journal: %v, %v", loaded, err)
	}
	entries, err := os.ReadDir(parent)
	if err != nil || len(entries) != 0 {
		t.Fatalf("read-only load created files: %v, %v", entries, err)
	}

	guiOp := UIOperation{Operation: gui, Kind: "save", Profile: "shared", Revision: 3}
	cliOp := UIOperation{Operation: cli, Kind: "connection_repair_trae_hooks", Profile: "shared"}
	if !guiOp.Valid() || guiOp.IsConnection() || !cliOp.Valid() || !cliOp.IsConnection() {
		t.Fatal("operation validation or classification failed")
	}
	if got, err := RecordUIOperation(root, guiOp); err != nil || !reflect.DeepEqual(got, []UIOperation{guiOp}) {
		t.Fatalf("record GUI operation: %v, %v", got, err)
	}
	for path, mode := range map[string]os.FileMode{
		root: 0o700, root + ".lock": 0o600, filepath.Join(root, gui+".json"): 0o600,
	} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != mode {
			t.Errorf("%s mode = %o, want %o", filepath.Base(path), info.Mode().Perm(), mode)
		}
	}

	tmp := filepath.Join(root, ".tmp-leftover")
	if err := os.WriteFile(tmp, []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}
	duplicateProfile := UIOperation{Operation: NewCLIOperationID(), Kind: "delete", Profile: guiOp.Profile}
	if _, err := RecordUIOperation(root, duplicateProfile); err == nil {
		t.Fatal("accepted duplicate generation profile")
	}
	duplicateID := cliOp
	duplicateID.Operation = gui
	if _, err := RecordUIOperation(root, duplicateID); err == nil {
		t.Fatal("accepted duplicate operation ID")
	}
	if got, err := RecordUIOperation(root, cliOp); err != nil || !reflect.DeepEqual(got, []UIOperation{guiOp, cliOp}) {
		t.Fatalf("record CLI operation: %v, %v", got, err)
	}
	loaded, err = LoadUIOperations(root)
	if err != nil || len(loaded) != 2 {
		t.Fatalf("load two operations: %v, %v", loaded, err)
	}
	if err := FinishUIOperation(root, gui); err != nil {
		t.Fatal(err)
	}
	if err := FinishUIOperation(root, gui); err != nil {
		t.Fatal(err)
	}
	loaded, err = LoadUIOperations(root)
	if err != nil || !reflect.DeepEqual(loaded, []UIOperation{cliOp}) {
		t.Fatalf("load remaining operation: %v, %v", loaded, err)
	}
	if err := FinishUIOperation(root, cli); err != nil {
		t.Fatal(err)
	}
	entries, err = os.ReadDir(root)
	if err != nil || len(entries) != 1 || entries[0].Name() != filepath.Base(tmp) {
		t.Fatalf("journal should only contain leftover temp: %v, %v", entries, err)
	}

	alias := filepath.Join(parent, "journal-link")
	if err := os.Symlink(root, alias); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadUIOperations(alias + "/"); err == nil {
		t.Error("loaded directory symlink")
	}
	if _, err := RecordUIOperation(alias, guiOp); err == nil {
		t.Error("recorded through directory symlink")
	}
	if err := FinishUIOperation(alias, gui); err == nil {
		t.Error("finished through directory symlink")
	}
	if err := os.Symlink(tmp, filepath.Join(root, gui+".json")); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadUIOperations(root); err == nil {
		t.Error("loaded operation symlink")
	}
}

func TestJournalRejectsInvalidMetadataAndBusyLock(t *testing.T) {
	root := filepath.Join(t.TempDir(), "journal")
	op := UIOperation{Operation: "ui-test", Kind: "next", Profile: "model"}
	if _, err := RecordUIOperation(root, op); err != nil {
		t.Fatal(err)
	}
	lock, err := lockOperations(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if lock != nil {
			unlockOperations(lock)
		}
	})
	if err := FinishUIOperation(root, op.Operation); err == nil {
		t.Fatal("finished while another writer held the lock")
	}
	unlockOperations(lock)
	lock = nil
	oversize := UIOperation{Operation: "ui-oversize", Kind: "save", Profile: strings.Repeat("x", maxOperationBytes)}
	if _, err := RecordUIOperation(root, oversize); err == nil {
		t.Fatal("recorded oversized metadata")
	}
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != 1 {
		t.Fatalf("failed write left journal files: %v, %v", entries, err)
	}
	path := filepath.Join(root, op.Operation+".json")
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadUIOperations(root); err == nil {
		t.Fatal("accepted non-private metadata")
	}
	if err := os.Remove(root + ".lock"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(path, root+".lock"); err != nil {
		t.Fatal(err)
	}
	if err := FinishUIOperation(root, op.Operation); err == nil {
		t.Fatal("accepted symlink lock")
	}
}
