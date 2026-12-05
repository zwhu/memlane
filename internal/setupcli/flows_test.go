package setupcli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/zwhu/memlane"
	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/gateway"
	"github.com/zwhu/memlane/core/hooks"
	"github.com/zwhu/memlane/internal/bootstrap"
	"github.com/zwhu/memlane/internal/controlplane"
	"github.com/zwhu/memlane/internal/supervisor"
	"github.com/zwhu/memlane/kit/agents"
)

func TestExternalSetupDiagnosesPrerequisitesAndReusesReadyService(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.leaveFirstSetup()
	f.markCaptureHealthy()
	f.owner.State, f.owner.OwnerLocked = "stopped", false
	f.plan.Items[0].Observation.Status = bootstrap.Missing
	f.plan.Items[0].Observation.Reason = "原生运行资源未通过验证"
	for _, command := range []string{"doctor", "start"} {
		e := f.command(ExitNeedsReview, command, "--json")
		failIf(t, e.Daemon.State != "error" || e.Components.Complete || len(e.Components.Items) != 1 ||
			e.Components.Items[0].Status != "missing" || !slices.Contains(e.HumanSteps, f.plan.Items[0].Observation.Reason), "%s did not report its missing prerequisite: %+v", command, e)
	}
	f.plan.Items[0].Observation.Status = bootstrap.Available
	e := f.command(ExitActionRequired, "doctor", "--json")
	failIf(t, e.Daemon.State != "stopped" || !hasAction(e, "start", "--json"), "doctor did not distinguish stopped services from missing prerequisites: %+v", e)
	starts := 0
	f.r.StartLocalRuntimeFn = func(_ context.Context, config, executable string, _ fs.FS, _ bootstrap.EnvironmentOptions) error {
		starts++
		failIf(t, config != f.config || executable != f.r.Executable, "start abandoned the existing runtime configuration")
		f.owner.State, f.owner.OwnerLocked = "ready", true
		return nil
	}
	before := readTestFile(t, f.config)
	for _, command := range []string{"start", "doctor", "start"} {
		e := f.command(ExitOK, command, "--json")
		failIf(t, e.Daemon.State != "ready" || !e.Daemon.OwnerLocked || e.Daemon.OwnerFingerprint != f.owner.OwnerFingerprint, "%s did not confirm readiness: %+v", command, e)
	}
	failIf(t, starts != 1 || !bytes.Equal(before, readTestFile(t, f.config)) || f.writes != 0, "expected one launch and unchanged configuration and host connections, got starts=%d writes=%d", starts, f.writes)
}

func TestDoctorDistinguishesStartingFromUnhealthyService(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.owner = bootstrap.OwnerRuntimeStatus{State: "starting", OwnerLocked: true, OwnerPhase: "starting"}
	e := f.command(ExitInProgressOrBusy, "doctor", "--json")
	failIf(t, e.Daemon.State != "starting" || !hasAction(e, "doctor", "--json") || hasAction(e, "start", "--json"), "doctor did not offer read-only polling for the starting service: %+v", e)
	f.owner.State, f.owner.OwnerPhase = "ready", "ready"
	f.r.InspectLocalRuntimeFn = func(context.Context, string, string, fs.FS, bootstrap.EnvironmentOptions) (bootstrap.LocalRuntimeStatus, error) {
		return bootstrap.LocalRuntimeStatus{State: "error", Detail: "记忆引擎健康检查未通过"}, nil
	}
	for _, command := range []string{"doctor", "start"} {
		e = f.command(ExitNeedsReview, command, "--json")
		failIf(t, e.Daemon.State != "error" || !slices.Contains(e.HumanSteps, "记忆引擎健康检查未通过"), "%s did not report the unhealthy engine: %+v", command, e)
	}
}

func TestVerifyConnectionRequiresPostActivationEvidence(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.markCaptureHealthy()
	args := []string{"verify", "--stage", "connection", "--agent", testAgent}
	f.handler = func(req *http.Request, _ requestBody) (*http.Response, error) {
		if req.URL.Path == "/v1/connections" && req.URL.Query().Get("force") != "1" {
			t.Error("verification did not request fresh evidence")
		}
		return nil, nil
	}
	checkHuman := func() {
		t.Helper()
		e := f.command(ExitHumanRequired, args...)
		copy := strings.Join(e.HumanSteps, " ")
		failIf(t, !strings.Contains(copy, "全局开关") || !strings.Contains(copy, "记忆") || !strings.Contains(copy, "⌘Q") ||
			strings.Contains(copy, "xattr") || strings.Contains(copy, "知识") || strings.Contains(copy, "提炼模型配置并启用"), "incomplete human steps: %q", copy)
	}
	f.command(ExitOK, args...)
	f.row.Capture.State = "waiting_session"
	checkHuman()
	f.row.Capture.State = "healthy"
	f.leaveFirstSetup()
	f.command(ExitOK, args...)
	f.row.AwaitingPostUpgradeReceipt = true
	checkHuman()
	f.row.AwaitingPostUpgradeReceipt = false
	for _, state := range []string{"awaiting_generation_activation", "waiting_session", "waiting_for_first_session", "awaiting_first_session", "permission_pending", "check_failed"} {
		f.row.Capture = &controlplane.AgentCaptureState{State: state}
		checkHuman()
	}
	f.row.Capture = nil
	f.row.NewSessions, f.row.EnvironmentVerified = 1, true
	checkHuman()
	f.row.Status = "environment_receipt_unconfirmed"
	checkHuman()
	f.row.Status = "preparation_unknown"
	f.command(ExitNeedsReview, args...)
	f.row.Status, f.row.NeedsHookRepair = "configured_pending_new_session", true
	f.row.Capture = &controlplane.AgentCaptureState{State: "healthy"}
	f.command(ExitActionRequired, args...)
	f.row.Kind, f.row.ID = agents.HostTraeX, "agent-traex"
	traexRepair := f.command(ExitActionRequired, "verify", "--stage", "connection", "--agent", agents.HostTraeX)
	failIf(t, !hasBlocker(traexRepair, "hook_repair_required") || !hasAction(traexRepair, "connect", "--agent", agents.HostTraeX, "--dry-run", "--json"), "traex NeedsHookRepair did not recommend connect --agent traex --dry-run: %+v", traexRepair)
	f.row.Kind, f.row.ID = testAgent, testInstance
	f.row.Status, f.row.NeedsHookRepair = "not_connected", false
	f.row.Capture = nil
	f.command(ExitActionRequired, args...)

}

func TestDoctorGenerationAndOperationReceipt(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	e := f.command(ExitActionRequired, "doctor", "--operation-id", testOperation)
	failIf(t, e.Artifacts.ConnectionOperation == nil || !e.Artifacts.ConnectionOperation.Recorded, "doctor missed the requested receipt: %+v", e)
	f.handler = func(req *http.Request, _ requestBody) (*http.Response, error) {
		if req.URL.Path == "/v1/generation/snapshot" {
			return response(200, controlplane.GenerationDirectory{
				Active:       &controlplane.GenerationRef{ID: "sensitive-provider-profile", Revision: 2},
				AgentBridges: map[string]controlplane.GenerationProfile{"pi": {Endpoint: "https://example.com/?private=value"}},
			})
		}
		return nil, nil
	}
	f.leaveFirstSetup()
	f.markCaptureHealthy()
	e = f.command(ExitOK, "doctor", "--agent", testAgent)
	failIf(t, e.Generation.Active == nil || e.Generation.Active.Revision != 2 || !slices.Equal(e.Generation.AvailableBridges, []string{"pi"}) ||
		len(e.Generation.RecommendedProcessingCLIs) != 0 || e.Generation.MissingProcessingCLIHint != "", "unexpected processing configuration: %+v", e.Generation)
	f.doc.GatewayURL = "http://127.0.0.1:12346/?token=secret"
	f.doc.CompletionURL = "https://example.com"
	f.writeConfig()
	e = f.command(ExitOK, "doctor")
	failIf(t, len(e.Daemon.Endpoints) != 1 || e.Daemon.Endpoints["project_control_url"] == "", "unsafe daemon endpoints: %v", e.Daemon.Endpoints)
}

func TestOnlineDoctorProcessingCLIGuidance(t *testing.T) {
	t.Parallel()
	const untrusted = "private-untrusted-host-value"
	for _, tc := range []struct {
		name                                    string
		server, local, configured, wantDetected []string
		active, unavailable                     bool
	}{
		{name: "server only", server: []string{"traex"}, wantDetected: []string{"traex"}},
		{name: "local only", local: []string{"pi"}, wantDetected: []string{"pi"}},
		{name: "merge and deduplicate", server: []string{"traex", "traex", "codex", untrusted, "cursor"},
			local: []string{"traex", "pi", "pi", "cursor"}, wantDetected: []string{"codex", "pi", "traex"}},
		{name: "absent"},
		{name: "untrusted only", server: []string{untrusted, "cursor"}},
		{name: "configured", server: []string{"pi"}, local: []string{"pi"}, configured: []string{"pi"}},
		{name: "active", server: []string{"traex"}, wantDetected: []string{"traex"}, active: true},
		{name: "generation unavailable", local: []string{"pi"}, unavailable: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.leaveFirstSetup()
			f.markCaptureHealthy()
			f.r.DetectAgentsFn = func(agents.DiscoveryOptions) []agents.DetectedHost {
				hosts := []agents.DetectedHost{
					{Kind: "codex", Detected: true, SupportsProcessingCLI: true},
					{Kind: "antigravity", SupportsProcessingCLI: true, Executable: "/bin/fake"},
					{Kind: "trae_ide", Detected: true, Executable: "/bin/fake"},
				}
				for _, kind := range tc.local {
					hosts = append(hosts, agents.DetectedHost{
						Kind: kind, Detected: true, SupportsProcessingCLI: true, Executable: "/bin/fake",
					})
				}
				return hosts
			}
			f.handler = func(req *http.Request, _ requestBody) (*http.Response, error) {
				if req.URL.Path != "/v1/generation/snapshot" {
					return nil, nil
				}
				if tc.unavailable {
					return response(503, nil)
				}
				dir := controlplane.GenerationDirectory{
					DetectedProcessingCLIs: tc.server, AgentBridges: map[string]controlplane.GenerationProfile{},
				}
				for _, kind := range tc.configured {
					dir.AgentBridges[kind] = controlplane.GenerationProfile{BridgeKind: kind}
				}
				if tc.active {
					dir.Active = &controlplane.GenerationRef{Revision: 2}
				}
				return response(200, dir)
			}
			exit := ExitOK
			if tc.unavailable {
				exit = ExitPreflightBlocked
			}
			out := f.rawCommand(exit, []string{"doctor"})
			got := out.Generation
			failIf(t, !slices.Equal(got.AvailableBridges, tc.configured) || !slices.Equal(got.DetectedUnconfiguredCLIs, tc.wantDetected) ||
				strings.Contains(out.raw, untrusted) || (got.Active != nil) != tc.active, "unexpected generation detection: %+v", got)
			hint := got.MissingProcessingCLIHint
			want := bootstrap.RecommendedProcessingCLIs()
			switch {
			case tc.unavailable:
				failIf(t, hint != "" || len(got.RecommendedProcessingCLIs) != 0 || len(got.DetectedUnconfiguredCLIs) != 0 ||
					strings.Contains(out.raw, "detected_unconfigured_clis"), "generation failure supplied processing CLI guidance: %+v", got)
				want = nil
			case tc.active || len(tc.configured) > 0:
				want = nil
				failIf(t, hint != "", "unexpected guidance for configured generation: %q", hint)
			case len(tc.wantDetected) == 0:
				failIf(t, hint != processingHint, "unexpected installation guidance: %q", hint)
				if !slices.ContainsFunc(got.RecommendedProcessingCLIs, func(rec bootstrap.RecommendedProcessingCLI) bool {
					return rec.InstallCommand != ""
				}) {
					t.Fatalf("missing installation guidance: %+v", got.RecommendedProcessingCLIs)
				}
			default:
				want = slices.DeleteFunc(want, func(rec bootstrap.RecommendedProcessingCLI) bool {
					return !slices.Contains(tc.wantDetected, rec.Kind)
				})
				failIf(t, !strings.Contains(hint, "本机已检测到") || !strings.Contains(hint, "记忆") ||
					!strings.Contains(hint, "尚未完成登录或未配置默认模型") ||
					!strings.Contains(hint, strings.Join(tc.wantDetected, "、")) ||
					strings.Contains(hint, "本机尚未检测到") || strings.Contains(hint, "知识"), "unexpected login guidance: %q", hint)
				for _, rec := range got.RecommendedProcessingCLIs {
					failIf(t, rec.LoginHint == "" || rec.InstallCommand != "", "expected login-only guidance for %s: %+v", rec.Kind, rec)
				}
				for i := range want {
					want[i].InstallCommand = ""
				}
			}
			failIf(t, !slices.Equal(got.RecommendedProcessingCLIs, want), "recommendations = %+v, want %+v", got.RecommendedProcessingCLIs, want)
		})
	}
}

func TestOfflineDoctorAvailableBridges(t *testing.T) {
	t.Parallel()
	gui := agents.DetectedHost{Kind: "trae_ide", Detected: true, Executable: "/Applications/Trae CN.app/Contents/MacOS/Electron"}
	codex := agents.DetectedHost{Kind: "codex", Detected: true, SupportsProcessingCLI: true, Executable: "/usr/local/bin/codex"}
	for _, tc := range []struct {
		name    string
		hosts   []agents.DetectedHost
		bridges []string
	}{
		{"processing CLI", []agents.DetectedHost{gui, codex, codex}, []string{"codex"}},
		{"GUI only", []agents.DetectedHost{gui}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.owner = bootstrap.OwnerRuntimeStatus{State: "stopped"}
			f.r.DetectAgentsFn = func(agents.DiscoveryOptions) []agents.DetectedHost { return tc.hosts }
			generation := f.command(ExitActionRequired, "doctor", "--json").Generation
			failIf(t, !slices.Equal(generation.AvailableBridges, tc.bridges) || len(generation.DetectedUnconfiguredCLIs) != 0, "available bridges: %v, want %v", generation.AvailableBridges, tc.bridges)
			missing := len(tc.bridges) == 0
			failIf(t, (len(generation.RecommendedProcessingCLIs) > 0) != missing ||
				(generation.MissingProcessingCLIHint != "") != missing, "unexpected processing CLI guidance: %+v", generation)
		})
	}
}

func TestOwnerRepairAndStop(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.owner.State, f.owner.StaleVersionDetected = "stale_runtime", true
	configBefore := readTestFile(t, f.config)
	preparations := 0
	f.r.PrepareRuntimeForUpgradeFn = func(_ context.Context, config, executable string, assets fs.FS, opts bootstrap.EnvironmentOptions) (bootstrap.FirstRuntime, error) {
		preparations++
		failIf(t, opts.ProtectedStore != f.store || config != f.config || executable != f.r.Executable || assets == nil, "upgrade preparation target mismatch")
		return bootstrap.FirstRuntime{ConfigPath: f.config}, nil
	}
	var restartErr error
	calls := 0
	f.r.RestartStaleOwnerFn = func(_ context.Context, rt bootstrap.FirstRuntime, fingerprint string, _ fs.FS) error {
		calls++
		failIf(t, rt.ConfigPath != f.config || fingerprint != testFingerprint || preparations != calls, "restart did not bind reviewed owner")
		failIf(t, !bytes.Equal(configBefore, readTestFile(t, f.config)), "upgrade preparation changed runtime.json before restart")
		return restartErr
	}
	e := f.command(ExitActionRequired, "repair", "--json", "stale-daemon")
	failIf(t, e.Artifacts.OwnerFingerprint != testFingerprint, "stale daemon preview did not expose the owner fingerprint")
	args := []string{"repair", "stale-daemon", "--apply", "--owner-fingerprint"}
	f.command(ExitPreflightBlocked, append(slices.Clone(args), "changed")...)
	failIf(t, calls != 0, "stale fingerprint attempted a restart")
	for _, tc := range []struct {
		err  error
		code int
	}{{supervisor.ErrUpgradeLocked, ExitInProgressOrBusy},
		{supervisor.ErrOwnerFingerprintMismatch, ExitPreflightBlocked}, {nil, ExitOK}} {
		restartErr = tc.err
		f.command(tc.code, append(slices.Clone(args), testFingerprint)...)
	}
	f.owner.DeveloperCheckout = true
	f.command(ExitFatal, "repair", "stale-daemon")
	f.command(ExitFatal, "stop", "--apply", "--owner-fingerprint", testFingerprint)
	f.owner.DeveloperCheckout = false

	f.owner = bootstrap.OwnerRuntimeStatus{State: "stale_owner", HasReceipt: true}
	f.command(ExitActionRequired, "repair", "stale-owner")
	var recoverErr error
	f.r.RecoverStaleOwnerFn = func(_ context.Context, config string) (supervisor.RecoverResult, error) {
		failIf(t, config != f.config, "recovery config mismatch")
		return supervisor.RecoverResult{}, recoverErr
	}
	for _, tc := range []struct {
		err  error
		code int
	}{{supervisor.ErrOwnerLocked, ExitInProgressOrBusy},
		{supervisor.ErrRecoveryRefused, ExitNeedsReview}, {supervisor.ErrOwnerMismatch, ExitFatal}, {nil, ExitOK}} {
		recoverErr = tc.err
		f.command(tc.code, "repair", "stale-owner", "--apply")
	}

	f.owner = bootstrap.OwnerRuntimeStatus{State: "ready", OwnerLocked: true, OwnerPID: 99, OwnerStarted: "bound-start", OwnerFingerprint: testFingerprint}
	f.r.StopOwnerBoundFn = func(_ context.Context, opts supervisor.StopOwnerOptions, pid int, started string) error {
		failIf(t, opts.ConfigPath != f.config || opts.StoreRoot != f.store || opts.ExpectedFingerprint != testFingerprint || pid != 99 || started != "bound-start", "stop did not bind reviewed owner: %+v pid=%d started=%q", opts, pid, started)
		f.owner = bootstrap.OwnerRuntimeStatus{State: "stopped"}
		return nil
	}
	stop := []string{"stop", "--apply", "--owner-fingerprint"}
	f.command(ExitPreflightBlocked, append(slices.Clone(stop), "changed")...)
	f.command(ExitOK, append(slices.Clone(stop), testFingerprint)...)
	f.command(ExitOK, append(slices.Clone(stop), testFingerprint)...)
}

func TestConnectionActionsJournalAndConflicts(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, phase, errorCode, errorPhase, receipt string
		code                                        int
		retain                                      bool
	}{
		{"prepare", "prepare", "", "", "", ExitOK, false},
		{"activate", "activate", "", "", "", ExitHumanRequired, false},
		{"pre-rejection", "activate", "revision_conflict", "pre_mutation", "rejected", ExitPreflightBlocked, false},
		{"pre-rejection-without-action", "activate", "revision_conflict", "pre_mutation", "rejected_without_action", ExitNeedsReview, true},
		{"pre-unknown", "activate", "revision_conflict", "pre_mutation", "unknown", ExitNeedsReview, true},
		{"pre-unrecorded", "activate", "revision_conflict", "pre_mutation", "unrecorded", ExitNeedsReview, true},
		{"pre-query-error", "activate", "revision_conflict", "pre_mutation", "error", ExitNeedsReview, true},
		{"ambiguous", "activate", "connection_result_requires_review", "post_mutation", "", ExitNeedsReview, true},
		{"transport", "activate", "transport", "", "", ExitNeedsReview, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			phase := strings.ReplaceAll(tc.phase, "-", "_")
			var opID string
			var queried bool
			f.handler = func(req *http.Request, body requestBody) (*http.Response, error) {
				if req.Method != http.MethodPost {
					if opID == "" || req.URL.Path != "/v1/connections/operations/"+opID {
						return nil, nil
					}
					queried = true
					f.assertRetained(opID, true)
					switch tc.receipt {
					case "rejected", "rejected_without_action":
						receipt := controlplane.ConnectionOperationReceipt{
							Recorded: true, Status: "complete", Outcome: "rejected",
							OperationID: opID, InstanceID: f.row.ID, Action: phase,
						}
						if tc.receipt == "rejected_without_action" {
							receipt.Action = ""
						}
						return response(200, receipt)
					case "unknown":
						return response(200, map[string]any{"recorded": true, "status": "unknown", "outcome": ""})
					case "unrecorded":
						return response(200, map[string]any{"recorded": false})
					default:
						return response(503, nil)
					}
				}
				opID = body.OperationID
				assertAtomicOperation(t, f, body, "connection_"+phase)
				failIf(t, !strings.HasSuffix(req.URL.Path, "/"+phase) || phase != "prepare" && body.ProposedSHA != testSHA, "wrong mutation %s %+v", req.URL.Path, body)
				switch tc.errorCode {
				case "transport":
					return nil, errors.New("disconnected")
				case "":
					row := f.row
					row.Status = "configured_pending_new_session"
					return response(200, controlplane.ConnectionActionResult{Revision: f.revision + 1, Connection: row})
				default:
					return response(409, map[string]string{"code": tc.errorCode, "phase": tc.errorPhase})
				}
			}
			args := []string{"connect", "--agent", testAgent, "--phase", tc.phase, "--apply"}
			if tc.phase != "prepare" {
				args = append(args, "--reviewed-sha", testSHA)
			}
			e := f.command(tc.code, args...)
			failIf(t, f.writes != 1 || !strings.HasPrefix(e.OperationID, "ui-cli-"), "missing operation execution: %+v", e)
			f.assertRetained(e.OperationID, tc.retain)
			failIf(t, queried != (tc.errorPhase == "pre_mutation"), "looked up terminal rejection=%v for %q", queried, tc.errorPhase)
			failIf(t, tc.retain && (!hasBlocker(e, "connection_operation_unconfirmed") ||
				!hasAction(e, "repair", "pending-ops", "--operation-id", e.OperationID, "--dry-run", "--json")), "missing pending repair instructions: %+v", e)
		})
	}
}

func assertAtomicOperation(t *testing.T, f *fixture, body requestBody, kind string) {
	t.Helper()
	journal, err := controlplane.LoadUIOperations(f.ops)
	failIf(t, err != nil || len(journal) != 1 || journal[0].Operation != body.OperationID || journal[0].Kind != kind ||
		journal[0].Profile != f.row.ID || journal[0].Revision != body.Revision || body.Revision != f.revision, "missing atomic operation before request: %v %v %+v", journal, err, body)
}

func (f *fixture) assertRetained(id string, retained bool) {
	f.t.Helper()
	ops, err := controlplane.LoadUIOperations(f.ops)
	failIf(f.t, err != nil || (len(ops) != 0) != retained || retained && (len(ops) != 1 || ops[0].Operation != id), "journal retention = %v; wanted %v for %q (err=%v)", ops, retained, id, err)
}

func TestConnectionAutoConnect(t *testing.T) {
	t.Parallel()
	for _, changed := range []bool{false, true} {
		t.Run(map[bool]string{false: "matching", true: "changed"}[changed], func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.row.Status = "not_connected"
			f.handler = func(req *http.Request, body requestBody) (*http.Response, error) {
				switch {
				case strings.HasSuffix(req.URL.Path, "/preview") && f.row.Status == "not_connected":
					return response(200, controlplane.ConnectionPreview{Revision: f.revision})
				case strings.HasSuffix(req.URL.Path, "/preview") && changed:
					return response(200, controlplane.ConnectionPreview{Revision: f.revision, ProposedSHA256: strings.Repeat("b", 64)})
				case strings.HasSuffix(req.URL.Path, "/prepare"):
					assertAtomicOperation(t, f, body, "connection_prepare")
					f.row.Status = "prepared"
					f.revision++
					return response(200, controlplane.ConnectionActionResult{Revision: f.revision, Connection: f.row})
				case strings.HasSuffix(req.URL.Path, "/activate"):
					assertAtomicOperation(t, f, body, "connection_activate")
					f.row.Status = "configured_pending_new_session"
					return response(200, controlplane.ConnectionActionResult{Revision: f.revision + 1, Connection: f.row})
				}
				return nil, nil
			}
			dry := f.command(ExitActionRequired, "connect", "--agent", testAgent)
			failIf(t, len(dry.NextActions) != 1 || !slices.Contains(dry.NextActions[0].Args, "prepare"), "unprepared connection did not offer the prepare phase")
			code, writes := ExitHumanRequired, 2
			if changed {
				code, writes = ExitPreflightBlocked, 1
			}
			f.command(code, "connect", "--agent", testAgent, "--apply", "--reviewed-sha", testSHA)
			f.assertRetained("", false)
			failIf(t, f.writes != writes, "auto-connect writes=%d want %d", f.writes, writes)
		})
	}
}

func TestRepairPendingReconciliation(t *testing.T) {
	t.Parallel()
	type receipt = controlplane.ConnectionOperationReceipt
	for _, tc := range []struct {
		name             string
		code             int
		errorCode        string
		ambiguousPreview bool
		alter            func(*receipt)
	}{
		{name: "complete", code: ExitOK},
		{name: "ambiguous", code: ExitNeedsReview, errorCode: "connection_operation_ambiguous_requires_review", ambiguousPreview: true},
		{name: "revision conflict", code: ExitPreflightBlocked, errorCode: "revision_conflict"},
		{name: "unrecorded", alter: func(r *receipt) { r.Recorded = false }},
		{name: "unknown", alter: func(r *receipt) { r.Status = "unknown" }},
		{name: "wrong operation", alter: func(r *receipt) { r.OperationID = "ui-other" }},
		{name: "wrong instance", alter: func(r *receipt) { r.InstanceID = "other-instance" }},
		{name: "wrong action", alter: func(r *receipt) { r.Action = "prepare" }},
		{name: "empty operation", alter: func(r *receipt) { r.OperationID = "" }},
		{name: "empty instance", alter: func(r *receipt) { r.InstanceID = "" }},
		{name: "empty action", alter: func(r *receipt) { r.Action = "" }},
		{name: "no unlock evidence", alter: func(r *receipt) { r.SafeToUnlock, r.Reconciled = false, false }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.pending()
			dryCode, phase := ExitActionRequired, "pre_mutation"
			if tc.ambiguousPreview {
				dryCode, phase = ExitNeedsReview, "post_mutation"
				f.command(ExitOK, "verify", "--stage", "setup", "--expect-runtime-current")
			}
			f.handler = func(req *http.Request, body requestBody) (*http.Response, error) {
				if !strings.HasSuffix(req.URL.Path, "/reconcile") {
					return nil, nil
				}
				if body.DryRun {
					return response(200, receipt{Recorded: true, Status: "unknown", Phase: phase, Reconcilable: !tc.ambiguousPreview})
				}
				failIf(t, body.Revision != f.revision, "mismatched reconciliation revision: %+v", body)
				f.assertRetained(testOperation, true)
				if tc.errorCode != "" {
					return response(409, map[string]string{"code": tc.errorCode})
				}
				res := receipt{Recorded: true, Status: "complete", Outcome: "rejected", Phase: "pre_mutation", Reconciled: true, SafeToUnlock: true,
					OperationID: testOperation, InstanceID: f.row.ID, Action: "activate"}
				if tc.alter != nil {
					tc.alter(&res)
				}
				return response(200, res)
			}
			preview := f.pendingRepair(dryCode, "--dry-run").Artifacts.ConnectionOperation
			failIf(t, preview == nil || !preview.Recorded || preview.Status != "unknown" || preview.SafeToUnlock ||
				preview.Reconcilable != !tc.ambiguousPreview || preview.Phase != phase, "incorrect reconciliation evidence: %+v", preview)
			f.command(dryCode, "doctor")
			f.command(dryCode, "connect", "--agent", testAgent, "--apply", "--reviewed-sha", testSHA)
			failIf(t, f.writes != 0, "pending operation did not block a new connection mutation")
			want := tc.code
			if tc.alter != nil {
				want = ExitNeedsReview
			}
			applied := f.pendingRepair(want, "--apply")
			failIf(t, want == ExitOK && len(applied.Connections.Pending) != 0, "cleaned operation still shown as pending: %+v", applied.Connections.Pending)
			failIf(t, tc.alter != nil && (!hasBlocker(applied, "pending_connection_operation_ambiguous") ||
				len(applied.Connections.Pending) != 1), "pending operation was not preserved: %+v", applied)
			f.assertRetained(testOperation, want != ExitOK)
		})
	}
}

func (f *fixture) pendingRepair(want int, mode string) envelope {
	f.t.Helper()
	return f.command(want, "repair", "pending-ops", mode, "--operation-id", testOperation)
}

func TestRepairTraeHooksReviewedAndJournaled(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		code  int
		phase string
	}{
		{ExitOK, ""}, {ExitPreflightBlocked, "pre_mutation"}, {ExitNeedsReview, "post_mutation"},
	} {
		t.Run(statuses[tc.code], func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.handler = func(req *http.Request, body requestBody) (*http.Response, error) {
				if tc.phase == "pre_mutation" && req.Method == http.MethodGet && strings.Contains(req.URL.Path, "/operations/") {
					return response(200, controlplane.ConnectionOperationReceipt{
						Recorded: true, Status: "complete", Outcome: "rejected", Action: "repair-trae-hooks",
						OperationID: filepath.Base(req.URL.Path), InstanceID: f.row.ID,
					})
				}
				if !strings.HasSuffix(req.URL.Path, "/repair-trae-hooks") {
					return nil, nil
				}
				if body.DryRun {
					return response(200, controlplane.TraeHooksRepairResult{
						Revision: f.revision, ReviewedSHA: testSHA, NeedsHookRepair: true, Repairable: true, PreservedThirdPartyGroups: 2,
					})
				}
				assertAtomicOperation(t, f, body, "connection_repair_trae_hooks")
				failIf(t, body.ReviewedSHA != testSHA, "repair sent a different reviewed digest")
				if tc.phase != "" {
					return response(409, map[string]string{"code": "revision_conflict", "phase": tc.phase})
				}
				return response(200, controlplane.TraeHooksRepairResult{Repaired: true, Mode: "active_migration", PreservedThirdPartyGroups: 2, RemovedEvents: []string{"SessionStart", "untrusted"}})
			}
			dry := f.command(ExitActionRequired, "repair", "trae-hooks", "--dry-run")
			failIf(t, dry.Artifacts.HookRepair == nil || dry.Artifacts.HookRepair.PreservedThirdPartyGroups != 2, "dry-run lost preserved group count: %+v", dry.Artifacts)
			args := []string{"repair", "trae-hooks", "--apply", "--instance-id", testInstance, "--reviewed-sha"}
			f.command(ExitPreflightBlocked, append(slices.Clone(args), "wrong")...)
			failIf(t, f.writes != 0, "mismatched repair SHA wrote state")
			e := f.command(tc.code, append(slices.Clone(args), testSHA)...)
			f.assertRetained(e.OperationID, tc.code == ExitNeedsReview)
			if tc.code == 0 && (len(e.HumanSteps) == 0 || e.Artifacts.HookRepair == nil || !e.Artifacts.HookRepair.Repaired ||
				e.Artifacts.HookRepair.PreservedThirdPartyGroups != 2 || !slices.Equal(e.Artifacts.HookRepair.RemovedEvents, []string{"SessionStart"})) {
				t.Fatalf("missing safe repair summary: %+v", e.Artifacts)
			}
		})
	}
}

func TestMalformedFirstInstallIdentityRemainsReadOnly(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	requireNoError(t, os.Remove(filepath.Join(f.store, "store-identity.json")))
	f.command(ExitOK, "doctor")
	f.command(ExitFatal, "start", "--json")
}

func hasAction(e envelope, args ...string) bool {
	return slices.ContainsFunc(e.NextActions, func(action nextAction) bool { return slices.Equal(action.Args, args) })
}

func TestUnavailableConnectionTargets(t *testing.T) {
	t.Parallel()
	checkNoWrites := func(t *testing.T, f *fixture) {
		t.Helper()
		failIf(t, f.writes != 0, "unavailable host caused %d writes", f.writes)
		if _, err := os.Lstat(f.ops); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected no operation journal directory, got %v", err)
		}
	}
	newUnavailableFixture := func(t *testing.T, row controlplane.AgentConnection) *fixture {
		t.Helper()
		f := newFixture(t)
		f.row = row
		f.handler = func(req *http.Request, _ requestBody) (*http.Response, error) {
			failIf(t, req.Method != http.MethodGet || !oneOf(req.URL.Path, "/v1/connections", "/v1/generation/snapshot"), "unavailable host triggered %s %s", req.Method, req.URL.Path)
			return nil, nil
		}
		return f
	}
	checkOutcome := func(t *testing.T, e envelope, wantText ...string) {
		t.Helper()
		failIf(t, !hasBlocker(e, "connection_target_unavailable") || hasBlocker(e, "control_request_failed") ||
			e.Artifacts.ReviewedSHA != "" || len(e.NextActions) != 0, "unexpected unavailable-host result: %+v", e)
		steps := strings.Join(e.HumanSteps, " ")
		for _, part := range wantText {
			if !strings.Contains(steps, part) {
				t.Errorf("human steps missing %q: %v", part, e.HumanSteps)
			}
		}
		if strings.Contains(steps, "xattr") || strings.Contains(steps, "知识") || strings.Contains(steps, testToken) {
			t.Error("human steps contain forbidden content")
		}
		for i, step := range e.HumanSteps {
			if slices.Contains(e.HumanSteps[:i], step) {
				t.Errorf("duplicate human step: %q", step)
			}
		}
	}

	codex := controlplane.AgentConnection{ID: "codex-unavailable", Kind: "codex", Status: "not_connected", Detected: false}
	for _, args := range [][]string{
		{"connect", "--agent", "codex", "--dry-run"},
		{"connect", "--agent", "codex", "--instance-id", "codex-unavailable", "--dry-run"},
		{"connect", "--agent", "codex", "--phase", "prepare", "--apply"},
		{"connect", "--agent", "codex", "--phase", "activate", "--apply", "--reviewed-sha", testSHA},
		{"connect", "--agent", "codex", "--phase", "review", "--dry-run"},
		{"connect", "--agent", "codex", "--phase", "review", "--apply"},
		{"doctor", "--agent", "codex"},
		{"verify", "--stage", "connection", "--agent", "codex"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			t.Parallel()
			f := newUnavailableFixture(t, codex)
			e := f.command(ExitActionRequired, args...)
			const install = "npm i -g @openai/codex"
			checkOutcome(t, e, "Codex", install, "记忆", "安装完成后运行 connect --agent codex --dry-run --json 检查接入预览。")
			if !slices.ContainsFunc(e.Generation.RecommendedProcessingCLIs, func(rec bootstrap.RecommendedProcessingCLI) bool {
				return rec.Kind == "codex" && rec.InstallCommand == install
			}) {
				t.Fatal("Codex installation recommendation missing")
			}
			checkNoWrites(t, f)
		})
	}
	t.Run("explicit unavailable status", func(t *testing.T) {
		t.Parallel()
		f := newUnavailableFixture(t, controlplane.AgentConnection{
			ID: testInstance, Kind: "trae_ide", Status: "unavailable", Detected: false,
		})
		e := f.command(ExitActionRequired, "connect", "--agent", "trae_ide", "--dry-run")
		checkOutcome(t, e, "TRAE CN", "记忆")
		failIf(t, len(e.Connections.Hosts) != 1 || e.Connections.Hosts[0].Status != "unavailable", "unavailable status missing from host summary: %+v", e.Connections.Hosts)
		checkNoWrites(t, f)
	})
	t.Run("unknown explicit instance", func(t *testing.T) {
		t.Parallel()
		f := newUnavailableFixture(t, codex)
		e := f.command(ExitInvalidArguments, "connect", "--agent", "codex", "--instance-id", "codex-0123456789abcdef01234567", "--dry-run")
		failIf(t, !hasBlocker(e, "unknown_connection_target") || hasBlocker(e, "connection_target_unavailable"), "unexpected unknown-target result: %+v", e)
		checkNoWrites(t, f)
	})
}

func (f *fixture) selectAgents(kinds ...string) {
	f.t.Helper()
	requireNoError(f.t, bootstrap.SaveSelections(bootstrap.EnvironmentOptions{Root: f.root, SelectedAgents: kinds}, f.config))
}

func TestVerifyConnectionRequestedAgentAndNonCaptureReceipts(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.leaveFirstSetup()
	f.selectAgents("codex", "trae_ide")
	f.markCaptureHealthy()
	e := f.command(ExitOK, "verify", "--stage", "connection", "--agent", "trae_ide")
	failIf(t, !slices.Equal(e.Environment.SelectedAgents, []string{"trae_ide"}) || len(e.Connections.Hosts) != 1, "unexpected verification scope: %+v", e)
	f.command(ExitActionRequired, "verify", "--stage", "connection")
	f.command(ExitActionRequired, "verify", "--stage", "connection", "--agent", "codex")

	f.row.Capture = nil
	for _, tc := range []struct {
		kind                string
		sessions            int
		environmentVerified bool
		exit                int
	}{
		{"opencode", 0, true, ExitHumanRequired},
		{"opencode", 1, false, ExitOK},
		{"cursor", 1, false, ExitHumanRequired},
		{"cursor", 1, true, ExitOK},
	} {
		f.row.Kind, f.row.ID = tc.kind, tc.kind+"-0123456789abcdef01234567"
		f.row.NewSessions, f.row.EnvironmentVerified = tc.sessions, tc.environmentVerified
		f.command(tc.exit, "verify", "--stage", "connection", "--agent", tc.kind)
	}
}

func TestDoctorOffersConnectionForTemplateAAndC(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, kind, status        string
		setup, selected, explicit bool
	}{
		{"template-a-not-connected", "trae_ide", "not_connected", true, false, false},
		{"template-a-prepared", "trae_ide", "prepared", true, false, false},
		{"template-c", "codex", "not_connected", false, false, true},
		{"selected-agent", "cursor", "ready_to_activate", false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.doc.First.Setup = tc.setup
			f.writeConfig()
			if tc.selected {
				f.selectAgents(tc.kind)
			}
			f.row.Kind, f.row.Status = tc.kind, tc.status
			f.row.ID = tc.kind + "-0123456789abcdef01234567"
			args := []string{"doctor"}
			if tc.explicit {
				f.command(ExitOK, args...)
				args = append(args, "--agent", tc.kind)
			}
			e := f.command(ExitActionRequired, args...)
			failIf(t, !hasBlocker(e, "connection_not_activated") || !hasAction(e, "connect", "--agent", tc.kind, "--dry-run", "--json"), "doctor did not offer a connection preview: %+v", e)
		})
	}
}

func TestRepairOrphanTraeHooksOffersFreshConnection(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.handler = func(req *http.Request, body requestBody) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/repair-trae-hooks") && !body.DryRun {
			assertAtomicOperation(t, f, body, "connection_repair_trae_hooks")
			return response(200, controlplane.TraeHooksRepairResult{Repaired: true, Mode: "orphan_cleanup", PreservedThirdPartyGroups: 2})
		}
		if req.Method == http.MethodGet && strings.Contains(req.URL.Path, "/operations/") {
			return response(200, controlplane.ConnectionOperationReceipt{
				Recorded: true, Status: "complete", Action: "repair-trae-hooks",
				Result: &controlplane.ConnectionActionResult{
					Repaired: true, Mode: "orphan_cleanup", PreservedThirdPartyGroups: 2,
					RemovedEvents: []string{"SessionEnd", "untrusted-removed"}, RetainedEvents: []string{"Stop", "untrusted-retained"},
				},
			})
		}
		return nil, nil
	}
	e := f.command(ExitOK, "repair", "trae-hooks", "--apply", "--instance-id", testInstance, "--reviewed-sha", testSHA)
	failIf(t, len(e.HumanSteps) != 0 || len(e.NextActions) != 1 || !hasAction(e, "connect", "--agent", "trae_ide", "--dry-run", "--json") ||
		e.Artifacts.HookRepair == nil || e.Artifacts.HookRepair.PreservedThirdPartyGroups != 2, "orphan cleanup did not offer fresh connection: %+v", e)
	e = f.command(ExitActionRequired, "doctor", "--operation-id", e.OperationID)
	if receipt := e.Artifacts.ConnectionOperation; receipt == nil || receipt.Kind != "repair-trae-hooks" ||
		receipt.Status != "complete" || receipt.PreservedThirdPartyGroups != 2 {
		t.Fatalf("missing real TRAE action in receipt: %+v", receipt)
	}
	assertRecoveredHookRepair(t, e)
}

func assertRecoveredHookRepair(t *testing.T, e envelope) {
	t.Helper()
	repair := e.Artifacts.HookRepair
	if repair == nil || !repair.Repaired || repair.PreservedThirdPartyGroups != 2 ||
		!slices.Equal(repair.RemovedEvents, []string{"SessionEnd"}) || !slices.Equal(repair.RetainedEvents, []string{"Stop"}) {
		t.Fatalf("unexpected hook repair artifact: %+v", repair)
	}
}

func TestRepairStaleDaemonStagesNativeResourcesWithoutChangingConfig(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "darwin" {
		t.Skip("local runtime is macOS only")
	}
	for _, setup := range []bool{true, false} {
		name := "ready"
		if setup {
			name = "first_install_setup"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.assets = memlane.RuntimeAssets
			f.doc.First.Setup = setup
			f.owner.State, f.owner.StaleVersionDetected = "stale_runtime", true
			f.writeConfig()
			before := readTestFile(t, f.config)
			python := filepath.Join(f.root, "test-python")
			probe := filepath.Join(f.root, "runtime-probe-called")
			writeFile(t, python, []byte("#!/bin/sh\n: > \"$(/usr/bin/dirname \"$0\")/runtime-probe-called\"\nexit 1\n"))
			requireNoError(t, os.Chmod(python, 0700))
			requireNoError(t, bootstrap.SaveSelections(bootstrap.EnvironmentOptions{Root: f.root}, f.config))
			matches, err := filepath.Glob(filepath.Join(f.root, "installation", "selection-*.json"))
			failIf(t, err != nil || len(matches) != 1, "selection file glob = %v, %v", matches, err)
			var selDoc map[string]any
			requireNoError(t, json.Unmarshal(readTestFile(t, matches[0]), &selDoc))
			selDoc["python"] = python
			selDoc["uv"] = "/legacy/uv"
			selBytes, err := json.MarshalIndent(selDoc, "", "  ")
			requireNoError(t, err)
			writeFile(t, matches[0], selBytes)
			restarted := false
			f.r.RestartStaleOwnerFn = func(_ context.Context, prepared bootstrap.FirstRuntime, fingerprint string, assets fs.FS) error {
				restarted = true
				hash, err := bootstrap.BundledRuntimeHash(assets)
				failIf(t, err != nil || prepared.StoreRoot != f.store || filepath.Base(prepared.Resources) != "runtime-"+hash || fingerprint != testFingerprint, "unexpected upgrade preparation: %+v, %q, %v", prepared, fingerprint, err)
				return nil
			}
			f.command(ExitOK, "repair", "stale-daemon", "--apply", "--owner-fingerprint", testFingerprint)
			failIf(t, !restarted, "repair did not request a native restart")
			if _, err := os.Stat(probe); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("upgrade preparation ran the legacy interpreter: %v", err)
			}
			failIf(t, !bytes.Equal(before, readTestFile(t, f.config)), "real upgrade preparation changed runtime.json")
		})
	}
}

func readTestFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	requireNoError(t, err)
	return data
}

func TestRepairPendingUnrecordedBeta2RevisionConflict(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	const id = "ui-beta2-conflict"
	f.recordOperation(controlplane.UIOperation{
		Operation: id, Profile: f.row.ID, Kind: "connection_activate", Revision: f.revision - 1,
	})
	f.handler = func(req *http.Request, body requestBody) (*http.Response, error) {
		if req.URL.Path != "/v1/connections/operations/"+id+"/reconcile" {
			return nil, nil
		}
		failIf(t, req.Method != http.MethodPost || body.InstanceID != f.row.ID || body.Action != "activate", "reconciliation lost the beta.2 target: %s %+v", req.Method, body)
		f.assertRetained(id, true)
		if body.DryRun {
			failIf(t, body.Revision != 0, "unexpected preview revision: %d", body.Revision)
			return response(200, controlplane.ConnectionOperationReceipt{
				InstanceID: f.row.ID, Action: "activate", Status: "unrecorded", Reconcilable: true, Phase: "pre_mutation",
			})
		}
		failIf(t, body.Revision != f.revision, "reconciliation used revision %d, want %d", body.Revision, f.revision)
		return response(200, controlplane.ConnectionOperationReceipt{
			Recorded: true, Status: "complete", Reconciled: true, SafeToUnlock: true,
			OperationID: id, InstanceID: f.row.ID, Action: "activate",
		})
	}
	f.command(ExitActionRequired, "doctor")
	args := []string{"repair", "pending-ops", "--operation-id", id}
	preview := f.command(ExitActionRequired, append(slices.Clone(args), "--dry-run")...)
	receipt := preview.Artifacts.ConnectionOperation
	failIf(t, receipt == nil || receipt.Recorded || receipt.Status != "unrecorded" || receipt.Kind != "activate" ||
		!receipt.Reconcilable || receipt.SafeToUnlock || receipt.Phase != "pre_mutation" || f.writes != 0, "incorrect unrecorded preview: %+v", preview)
	applied := f.command(ExitOK, append(slices.Clone(args), "--apply")...)
	if receipt := applied.Artifacts.ConnectionOperation; receipt == nil || !receipt.Recorded || !receipt.Reconciled || f.writes != 1 {
		t.Fatalf("missing completed reconciliation: %+v", applied)
	}
	f.assertRetained(id, false)
}

func TestReviewRecoversInterruptedTraeHookRepair(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		mutate func(*controlplane.ConnectionOperationReceipt)
	}{
		{"matching", nil},
		{"unknown", func(r *controlplane.ConnectionOperationReceipt) { r.Status = "unknown" }},
		{"wrong operation", func(r *controlplane.ConnectionOperationReceipt) { r.OperationID = "ui-other" }},
		{"wrong instance", func(r *controlplane.ConnectionOperationReceipt) { r.InstanceID = "other-instance" }},
		{"wrong action", func(r *controlplane.ConnectionOperationReceipt) { r.Action = "activate" }},
		{"empty operation", func(r *controlplane.ConnectionOperationReceipt) { r.OperationID = "" }},
		{"empty instance", func(r *controlplane.ConnectionOperationReceipt) { r.InstanceID = "" }},
		{"empty action", func(r *controlplane.ConnectionOperationReceipt) { r.Action = "" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			args := []string{"connect", "--agent", testAgent, "--phase", "review"}
			f.command(ExitOK, append(slices.Clone(args), "--dry-run")...)
			f.row.Status = "activation_unknown"
			f.recordOperation(controlplane.UIOperation{
				Operation: testOperation, Profile: f.row.ID, Kind: "connection_repair_trae_hooks", Revision: f.revision,
			})
			reviewed, queried := false, false
			f.handler = func(req *http.Request, body requestBody) (*http.Response, error) {
				switch req.URL.Path {
				case "/v1/connections/operations/" + testOperation + "/reconcile":
					failIf(t, !body.DryRun || body.InstanceID != f.row.ID || body.Action != "repair-trae-hooks", "wrong hook repair preview: %+v", body)
					return response(200, controlplane.ConnectionOperationReceipt{Recorded: true, Status: "unknown", Phase: "post_mutation"})
				case "/v1/connections/" + f.row.ID + "/review":
					failIf(t, req.Method != http.MethodPost || body.Revision != f.revision || !strings.HasPrefix(body.OperationID, "ui-cli-") ||
						body.ProposedSHA != "" || body.ReviewedSHA != "", "wrong host review request: %+v", body)
					f.assertRetained(testOperation, true)
					reviewed = true
					f.row.Status = "prepared"
					return response(200, controlplane.ConnectionActionResult{Revision: f.revision + 1, Connection: f.row})
				case "/v1/connections/operations/" + testOperation:
					failIf(t, req.Method != http.MethodGet || !reviewed, "queried pending receipt before review")
					queried = true
					f.assertRetained(testOperation, true)
					receipt := controlplane.ConnectionOperationReceipt{
						Recorded: true, Status: "complete", OperationID: testOperation, InstanceID: f.row.ID,
						Action: "repair_trae_hooks", Reconciled: true, SafeToUnlock: true,
						Result: &controlplane.ConnectionActionResult{
							Repaired: true, PreservedThirdPartyGroups: 2,
							RemovedEvents: []string{"SessionEnd", "untrusted-removed"}, RetainedEvents: []string{"Stop", "untrusted-retained"},
						},
					}
					if tc.mutate != nil {
						tc.mutate(&receipt)
					}
					return response(200, receipt)
				}
				return nil, nil
			}
			dryAdvice := []string{"connect", "--agent", testAgent, "--instance-id", f.row.ID, "--phase", "review", "--dry-run", "--json"}
			applyAdvice := []string{"connect", "--agent", testAgent, "--instance-id", f.row.ID, "--phase", "review", "--apply", "--json"}
			for _, command := range [][]string{{"doctor"}, {"repair", "pending-ops", "--dry-run"}} {
				e := f.command(ExitNeedsReview, command...)
				if !hasAction(e, dryAdvice...) || !slices.ContainsFunc(e.NextActions, func(action nextAction) bool {
					return action.Requires == confirmation && slices.Equal(action.Args, applyAdvice)
				}) {
					t.Fatalf("missing host review advice: %+v", e)
				}
			}
			e := f.command(ExitActionRequired, append(slices.Clone(args), "--dry-run")...)
			failIf(t, !hasBlocker(e, "connection_review_required") || !hasAction(e, applyAdvice...) || f.writes != 0 || reviewed || queried, "host review preview was not read-only: %+v", e)
			want := ExitOK
			if tc.mutate != nil {
				want = ExitNeedsReview
			}
			e = f.command(want, append(slices.Clone(args), "--apply")...)
			failIf(t, !reviewed || !queried || f.writes != 1 || e.Connections.Hosts[0].Status != "prepared" ||
				hasBlocker(e, "connection_operation_unconfirmed") != (want == ExitNeedsReview), "unexpected review outcome: %+v", e)
			f.assertRetained(testOperation, want == ExitNeedsReview)
			if want == ExitOK {
				assertRecoveredHookRepair(t, e)
			} else if e.Artifacts.HookRepair != nil {
				t.Fatalf("unconfirmed receipt produced a hook repair artifact: %+v", e.Artifacts.HookRepair)
			}
		})
	}
}

func TestSingleConfirmationBlocksBaselineDrift(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.row.Kind, f.row.ID, f.row.Status = "antigravity", "antigravity-0123456789abcdef01234567", "not_connected"
	f.handler = func(req *http.Request, body requestBody) (*http.Response, error) {
		switch req.URL.Path {
		case "/v1/connections/" + f.row.ID + "/preview":
			baseline := strings.Repeat("b", 64)
			if f.row.Status == "prepared" {
				baseline = strings.Repeat("c", 64)
			}
			return response(200, controlplane.ConnectionPreview{
				Revision: f.revision, ProposedSHA256: testSHA, BaselineSHA256: baseline,
			})
		case "/v1/connections/" + f.row.ID + "/prepare":
			assertAtomicOperation(t, f, body, "connection_prepare")
			f.row.Status = "prepared"
			f.revision++
			return response(200, controlplane.ConnectionActionResult{Revision: f.revision, Connection: f.row})
		case "/v1/connections/" + f.row.ID + "/activate":
			t.Fatal("activation started after configuration baseline drift")
		}
		return nil, nil
	}
	e := f.command(ExitPreflightBlocked, "connect", "--agent", f.row.Kind, "--apply", "--reviewed-sha", testSHA)
	failIf(t, !hasBlocker(e, "host_configuration_changed") || f.writes != 1 ||
		!hasAction(e, "connect", "--agent", f.row.Kind, "--apply", "--instance-id", f.row.ID, "--phase", "activate", "--reviewed-sha", testSHA, "--json"), "missing baseline drift blocker or updated advice: %+v", e)
}

func TestRepairRespectsRuntimePreparationLocks(t *testing.T) {
	t.Parallel()
	for _, cause := range []error{supervisor.ErrUpgradeLocked, supervisor.ErrOwnerBusy, supervisor.ErrOwnerLocked} {
		t.Run(cause.Error(), func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.owner.State, f.owner.StaleVersionDetected = "stale_runtime", true
			f.r.PrepareRuntimeForUpgradeFn = func(context.Context, string, string, fs.FS, bootstrap.EnvironmentOptions) (bootstrap.FirstRuntime, error) {
				return bootstrap.FirstRuntime{}, cause
			}
			f.r.RestartStaleOwnerFn = func(context.Context, bootstrap.FirstRuntime, string, fs.FS) error {
				t.Fatal("attempted restart after lock contention")
				return nil
			}
			e := f.command(ExitInProgressOrBusy, "repair", "stale-daemon", "--apply", "--owner-fingerprint", testFingerprint)
			failIf(t, e.RetryAfterMS != 10000 || !hasBlocker(e, "owner_busy"), "missing lock retry advice: %+v", e)
		})
	}
}

func TestHealthyAntigravityConnectionSkipsDefaultPreview(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.leaveFirstSetup()
	f.row.Kind, f.row.ID = "antigravity", "antigravity-0123456789abcdef01234567"
	f.markCaptureHealthy()
	const blocker = "active_antigravity_upgrade_requires_review"
	previews := 0
	f.handler = func(req *http.Request, _ requestBody) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/preview") {
			failIf(t, req.Method != http.MethodGet, "connection preview did not use GET")
			previews++
			return response(200, controlplane.ConnectionPreview{Blockers: []string{blocker}})
		}
		return nil, nil
	}
	f.command(ExitOK, "connect", "--agent", "antigravity", "--dry-run")
	failIf(t, previews != 0 || f.writes != 0, "default healthy connection requests: previews=%d writes=%d", previews, f.writes)
	for _, mode := range []string{"--dry-run", "--apply"} {
		e := f.command(ExitPreflightBlocked, "connect", "--agent", "antigravity", mode, "--reviewed-sha", testSHA)
		failIf(t, !hasBlocker(e, blocker), "%s did not honor preview blocker: %+v", mode, e)
	}
	for _, phase := range []string{"prepare", "activate"} {
		e := f.command(ExitPreflightBlocked, "connect", "--agent", "antigravity", "--phase", phase, "--dry-run")
		failIf(t, !hasBlocker(e, blocker), "explicit phase did not honor preview blocker: %+v", e)
	}
	failIf(t, previews != 4 || f.writes != 0, "unexpected explicit phase requests: previews=%d writes=%d", previews, f.writes)

	f.recordOperation(controlplane.UIOperation{
		Operation: testOperation, Profile: f.row.ID, Kind: "connection_activate", Revision: f.revision,
	})
	path := filepath.Join(f.ops, testOperation+".json")
	before := readTestFile(t, path)
	for _, args := range [][]string{
		{"connect", "--agent", "antigravity", "--dry-run"},
		{"connect", "--agent", "antigravity", "--apply", "--reviewed-sha", testSHA},
	} {
		e := f.command(ExitActionRequired, args...)
		failIf(t, !hasBlocker(e, "pending_connection_operation") || e.OperationID != testOperation || previews != 4 || f.writes != 0 ||
			!bytes.Equal(before, readTestFile(t, path)), "%v bypassed or changed the pending operation: %+v", args, e)
	}
}

func TestHealthyConnectionValidatesExplicitReviewedSHA(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.leaveFirstSetup()
	f.markCaptureHealthy()
	previews := 0
	f.handler = func(req *http.Request, _ requestBody) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/preview") {
			failIf(t, req.Method != http.MethodGet, "connection preview did not use GET")
			previews++
		}
		return nil, nil
	}
	for _, mode := range []string{"--dry-run", "--apply"} {
		args := []string{"connect", "--agent", testAgent, mode, "--reviewed-sha"}
		e := f.command(ExitPreflightBlocked, append(slices.Clone(args), strings.Repeat("b", 64))...)
		failIf(t, !hasBlocker(e, "reviewed_sha_mismatch"), "%s accepted the stale review: %+v", mode, e)
		f.command(ExitOK, append(args, testSHA)...)
	}
	failIf(t, previews != 4 || f.writes != 0, "unexpected reviewed connection requests: previews=%d writes=%d", previews, f.writes)
	if _, err := os.Lstat(f.ops); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("healthy connection created an operation journal: %v", err)
	}
}

func TestCorruptUpgradeReceiptDoesNotHideOwnerStatus(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"fixture", "real inspector"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			receiptPath, err := bootstrap.RuntimeUpgradeReceiptPath(f.root, f.config)
			requireNoError(t, err)
			corrupt := []byte(`{"token":"corrupt-receipt-canary",`)
			writeFile(t, receiptPath, corrupt)
			f.owner.UpgradeReceiptError = "fixture-receipt-canary"
			if mode == "real inspector" {
				f.owner.State = "stopped"
				f.r.InspectOwnerStatusFn = bootstrap.InspectOwnerRuntimeStatus
				for _, tc := range []struct {
					args []string
					exit int
				}{
					{[]string{"doctor"}, ExitActionRequired},
					{[]string{"stop", "--dry-run"}, ExitOK},
					{[]string{"repair", "stale-daemon", "--dry-run"}, ExitOK},
				} {
					e := f.command(tc.exit, tc.args...)
					failIf(t, e.Daemon.State != "stopped" || hasBlocker(e, "upgrade_receipt_unreadable"), "%v did not report the stopped owner: %+v", tc.args, e)
				}
			}
			t.Run("live owner", func(t *testing.T) {
				f.t = t
				const oldHash = "1111111111111111"
				fingerprint := testFingerprint
				f.owner.State, f.owner.RunningRuntimeHash = "stale_runtime", oldHash
				f.owner.StaleVersionDetected = true
				if mode == "real inspector" {
					pid := os.Getpid()
					started, err := supervisor.ProcessStartTime(t.Context(), pid)
					if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) {
						t.Skipf("process inspection unavailable in sandbox: %v", err)
					}
					requireNoError(t, err)
					oldRuntime := filepath.Join(filepath.Dir(receiptPath), "runtime-"+oldHash)
					requireNoError(t, os.MkdirAll(oldRuntime, 0700))
					lock, err := supervisor.AcquireOwner(f.store)
					requireNoError(t, err)
					defer lock.Release()
					defer lock.RemoveRecord()
					record := supervisor.OwnerRecord{
						PID: pid, Started: started, Phase: "ready", Config: f.config,
						OfficialData: f.store, ResourcesDir: oldRuntime, ResourcesHash: oldHash,
						ProjectControlURL: f.doc.Control.URL,
					}
					requireNoError(t, lock.WriteRecord(record))
					fingerprint = supervisor.OwnerFingerprint(record)
				}
				for _, tc := range []struct {
					args    []string
					blocker string
				}{
					{[]string{"doctor"}, "stale_daemon_runtime"},
					{[]string{"stop", "--dry-run"}, "daemon_stop_confirmation_required"},
					{[]string{"repair", "stale-daemon", "--dry-run"}, "stale_daemon_runtime"},
				} {
					e := f.command(ExitActionRequired, tc.args...)
					failIf(t, !hasBlocker(e, tc.blocker) || hasBlocker(e, "owner_status_unavailable") ||
						e.Daemon.State != "stale_runtime" || !e.Daemon.OwnerLocked || e.Daemon.OwnerFingerprint != fingerprint ||
						e.Daemon.RunningRuntimeHash != oldHash || !e.Daemon.StaleVersionDetected, "%v lost live status: %+v", tc.args, e)
				}
				failIf(t, f.writes != 0 || !bytes.Equal(corrupt, readTestFile(t, receiptPath)), "inspection mutated the corrupt receipt or sent a mutating request")
			})
		})
	}
}

func hasHostHookRepair(e envelope, kind string) bool {
	return slices.ContainsFunc(e.Connections.Hosts, func(h hostSummary) bool { return h.Kind == kind && h.NeedsHookRepair })
}

func (f *fixture) assertHookRepairNeeded(kind string) {
	f.t.Helper()
	e := f.command(ExitActionRequired, "doctor")
	failIf(f.t, !hasBlocker(e, "hook_repair_required") || !hasHostHookRepair(e, kind) ||
		kind == agents.HostAntigravity && hasBlocker(e, "connection_config_unreadable"), "missing legacy repair guidance for %s: %+v", kind, e)
}

func (f *fixture) assertHookRepairComplete(kind string) {
	f.t.Helper()
	e := f.command(ExitOK, "doctor")
	failIf(f.t, hasBlocker(e, "hook_repair_required") || hasHostHookRepair(e, kind), "%s still needs hook repair: %+v", kind, e)
}

func TestOptionCHostConfiguration(t *testing.T) {
	for _, kind := range []string{agents.HostCodex, agents.HostTraeX, agents.HostPi, agents.HostTraeIDE, agents.HostAntigravity} {
		t.Run(kind, func(t *testing.T) {
			f := newFixture(t)
			f.useLocalConnections()
			profile := filepath.Join(f.base, "host-profile")
			f.detectHosts(agents.DetectedHost{Kind: kind, Detected: true, ProfileDir: profile})
			f.handler = localConnectionResponses
			args := []string{"connect", "--agent", kind}
			var config string
			switch kind {
			case agents.HostCodex, agents.HostTraeX:
				file, canary := "config.toml", "raw-test-canary"
				original := "[mcp_servers.user]\nurl = \"http://localhost:9910\"\n"
				if kind == agents.HostCodex {
					original = "[mcp_servers.memlane-cognee]\ncommand = \"legacy helper\"\n" + original
				} else {
					file, canary = "traecli.toml", "raw-traex-canary"
					writeFile(t, filepath.Join(profile, "hooks.json"), []byte(`{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"echo keep-legacy-traex"}]},{"_memlane_managed":"memlane-hook","hooks":[{"type":"command","command":"'/old/memlane' hook traex Stop --gateway-url 'http://127.0.0.1:18790' --key-file '/tmp/old.key'","_memlane_managed":"memlane-hook"}]}]}}`))
					writeFile(t, filepath.Join(profile, "cli", "hooks.json"), []byte(`{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"/opt/flux/flux-hook session-start"}]}]}}`))
				}
				config = filepath.Join(profile, file)
				conflicting := original + "[mcp_servers.third-party-cognee]\ncommand = \"external-cognee --token " + canary + "\"\n"
				writeFile(t, config, []byte(conflicting))
				f.command(ExitPreflightBlocked, append(slices.Clone(args), "--dry-run")...)
				out := f.rawCommand(ExitPreflightBlocked, []string{"doctor", "--json"})
				assertText(t, out.raw, []string{"third_party_cognee_conflict"}, []string{canary})
				failIf(t, string(readTestFile(t, config)) != conflicting, "%s third-party integration was changed", kind)
				writeFile(t, config, []byte(original))
				f.assertHookRepairNeeded(kind)
			case agents.HostTraeIDE:
				args = []string{"repair", "trae-hooks"}
				config = filepath.Join(profile, "hooks.json")
				writeFile(t, config, []byte(`{"version":1,"hooks":{"SessionStart":[{"hooks":[
					{"type":"command","command":"python3 -B '/synthetic/.trae/managed-marketplaces/trae_ide-0123456789abcdef01234567/0123456789abcdef0123/plugins/cognee/scripts/trae_ide_hook.py' SessionStart"},
					{"type":"command","command":"/opt/memlane-cognee/custom-review SessionStart"}
				]},{"hooks":[{"command":"keep-user-command"}]}]}}`))
			case agents.HostPi:
				config = filepath.Join(profile, "extensions", "memlane-cognee", "host-binding.json")
			case agents.HostAntigravity:
				config = filepath.Join(profile, "config.json")
				writeFile(t, filepath.Join(profile, "mcp_config.json"), nil)
				writeFile(t, filepath.Join(profile, "plugins", "memlane-cognee", "plugin.json"), []byte(`{"name":"memlane-cognee"}`))
				writeFile(t, config, []byte(`{"plugins":{"memlane-cognee":{"enabled":true},"swarm":{"enabled":true}}}`))
				thirdPartyDir := filepath.Join(profile, "plugins", "third-party-cognee")
				writeFile(t, filepath.Join(thirdPartyDir, "plugin.json"), []byte(`{"name":"third-party-cognee"}`))
				f.command(ExitPreflightBlocked, append(slices.Clone(args), "--dry-run")...)
				requireNoError(t, os.RemoveAll(thirdPartyDir))
				f.assertHookRepairNeeded(kind)
			}
			preview := f.command(ExitActionRequired, append(slices.Clone(args), "--dry-run")...)
			failIf(t, len(preview.Artifacts.ReviewedSHA) != 64 || f.writes != 0, "dry-run did not return a digest or issued a write")
			// Both user commands survive, including the custom script inside the old namespace.
			failIf(t, kind == agents.HostTraeIDE && (preview.Artifacts.HookRepair == nil || preview.Artifacts.HookRepair.PreservedThirdPartyGroups != 2), "repair did not account for the user hook")
			keyDir := filepath.Join(f.store, "agent-keys")
			f.command(ExitPreflightBlocked, append(slices.Clone(args), "--apply", "--reviewed-sha", strings.Repeat("0", 64))...)
			if _, err := os.Stat(keyDir); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("preview or mismatched apply created key directory: %v", err)
			}
			f.command(ExitHumanRequired, append(slices.Clone(args), "--apply", "--reviewed-sha", preview.Artifacts.ReviewedSHA)...)
			keys, err := os.ReadDir(keyDir)
			failIf(t, err != nil || len(keys) != 1, "managed agent key missing: %v", err)
			if info, err := keys[0].Info(); err != nil || info.Mode().Perm() != 0600 {
				t.Fatalf("managed agent key mode: %v, %v", info, err)
			}
			raw := readTestFile(t, config)
			switch kind {
			case agents.HostCodex, agents.HostTraeX:
				required := []string{`"mcp"`, `"--host"`, "mcp_servers.user"}
				forbidden := []string{`"--key-file"`}
				if kind == agents.HostCodex {
					assertText(t, string(readTestFile(t, filepath.Join(profile, "hooks.json"))), []string{" hook codex "}, nil)
					forbidden = append(forbidden, "bearer_token_file", "memlane-cognee")
				} else {
					assertText(t, string(readTestFile(t, filepath.Join(profile, "cli", "hooks.json"))), []string{" hook traex ", "/opt/flux/flux-hook session-start"}, nil)
					assertText(t, string(readTestFile(t, filepath.Join(profile, "hooks.json"))), []string{"echo keep-legacy-traex"}, []string{"memlane-hook", " hook traex "})
				}
				assertText(t, string(raw), required, forbidden)
				if kind == agents.HostTraeX {
					f.assertHookRepairComplete(kind)
				}
			case agents.HostTraeIDE:
				assertText(t, string(raw), []string{" hook trae-ide ", "keep-user-command", "memlane-cognee/custom-review"}, []string{"scripts/trae_ide_hook.py"})
			case agents.HostPi:
				assertText(t, string(raw), []string{"managed_by", "token_file"}, nil)
			case agents.HostAntigravity:
				assertText(t, string(readTestFile(t, filepath.Join(profile, "hooks.json"))), []string{"hook antigravity PreInvocation", `"matcher"`}, []string{`"UserPromptSubmit"`})
				assertText(t, string(readTestFile(t, filepath.Join(profile, "mcp_config.json"))), []string{`"command"`, `"--host"`}, []string{`"--key-file"`, `"serverUrl"`})
				assertText(t, string(raw), []string{`"swarm"`}, nil)
				cfgDoc, err := agents.ParseJSONC(raw)
				failIf(t, err != nil || cfgDoc["plugins"].(map[string]any)["memlane-cognee"].(map[string]any)["enabled"] != false, "Antigravity legacy plugin not disabled: %s %v", raw, err)
				f.assertHookRepairComplete(kind)
			}
			f.command(ExitOK, append(slices.Clone(args), "--dry-run")...)
			verify := []string{"verify", "--stage", "connection", "--agent", kind}
			sum := sha256.Sum256([]byte(profile))
			f.row = controlplane.AgentConnection{Kind: kind, ID: kind + "-" + hex.EncodeToString(sum[:12]), Profile: profile,
				AgentRegistered: true, Detected: true, Status: "configured_pending_new_session", Capture: &controlplane.AgentCaptureState{State: "waiting_session"}}
			f.command(ExitHumanRequired, verify...)
			f.row.Capture.State = "healthy"
			out := f.command(ExitOK, verify...)
			failIf(t, len(out.Connections.Hosts) != 1 || out.Connections.Hosts[0].Status != "connected", "healthy capture missing from connection result")
		})
	}
}

func TestConnectApplyReconcilesRegisteredHookAgentKey(t *testing.T) {
	f := newFixture(t)
	f.useLocalConnections()
	const kind = agents.HostPi
	profile := filepath.Join(f.base, "pi-profile")
	executable := filepath.Join(f.base, "bin", "pi")
	writeExecutable(t, executable, "#!/bin/sh\nexit 0\n")
	f.detectHosts(agents.DetectedHost{Kind: kind, Detected: true, ProfileDir: profile, Executable: executable})
	hash := sha256.Sum256([]byte(profile))
	id := kind + "-" + hex.EncodeToString(hash[:12])
	oldKey := filepath.Join(f.base, "previous-store", "agent-keys", id+".token")
	newKey := filepath.Join(f.store, "agent-keys", id+".token")
	writeFile(t, oldKey, []byte("old-test-key"))
	writeFile(t, newKey, []byte("new-test-key"))
	if _, err := hooks.InstallHostConfig(hooks.InstallOptions{
		Host: kind, ProfileDir: profile, GatewayURL: f.doc.Control.URL, KeyFile: newKey, Apply: true,
	}); err != nil {
		t.Fatal(err)
	}
	store, err := domain.OpenStore(filepath.Join(f.base, "gateway.sqlite3"))
	requireNoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	original := domain.Agent{
		ID: id, Name: "Pi", Kind: kind, HostProfile: profile, KeyFile: oldKey, PrincipalID: "u-pi", DefaultAccess: domain.AccessRead,
	}
	requireNoError(t, store.UpsertAgent(t.Context(), original))
	project := domain.Project{ID: "project", DatasetID: "project-ds", Name: "Project"}
	requireNoError(t, store.UpsertProject(t.Context(), project))
	access, capture := domain.AccessMaintain, false
	override := domain.ACLOverride{TargetKind: "project", TargetID: project.ID, AgentID: id, Access: &access, Capture: &capture}
	requireNoError(t, store.SetACLOverride(t.Context(), override))
	server, err := gateway.NewServer(gateway.Config{
		Store: store, Engine: generationTestEngine{}, ManagementToken: testToken, GatewayURL: f.doc.Control.URL,
		DiscoveryOptions: agents.DiscoveryOptions{
			Home: f.base, Kinds: []string{kind}, AppDirs: []string{f.base},
			LookPath: func(string) (string, error) { return "", os.ErrNotExist },
			Environ:  func(string) string { return "" },
			RuntimeOverrides: map[string]agents.HostOverride{
				kind: {Executable: executable, ProfileDir: profile},
			},
		},
	})
	requireNoError(t, err)
	var posted struct {
		ID          string `json:"id"`
		Kind        string `json:"kind"`
		KeyFile     string `json:"key_file"`
		HostProfile string `json:"host_profile"`
		Reconcile   bool   `json:"reconcile"`
	}
	var posts int
	f.transport(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodPost && req.URL.Path == "/api/agents" {
			posts++
			body, err := req.GetBody()
			if err != nil {
				return nil, err
			}
			defer body.Close()
			if err := json.NewDecoder(body).Decode(&posted); err != nil {
				return nil, err
			}
		}
		w := httptest.NewRecorder()
		server.Handler().ServeHTTP(w, req)
		return w.Result(), nil
	})
	client := f.r.ControlClientFn(f.doc.Control)
	connection := func() controlplane.AgentConnection {
		t.Helper()
		var dir controlplane.ConnectionsDirectory
		err := client.Request(t.Context(), http.MethodGet, "/api/connections", nil, &dir)
		failIf(t, err != nil || len(dir.Connections) != 1 || dir.Connections[0].ID != id, "expected Pi connection %q: %+v, %v", id, dir, err)
		return dir.Connections[0]
	}
	if row := connection(); !row.NeedsHookRepair || row.Capture == nil || row.Capture.Reason != "hook_binding_mismatch" {
		t.Fatalf("expected stale key mismatch before reconnect: %+v", row)
	}
	preview := f.command(ExitActionRequired, "connect", "--agent", kind, "--dry-run")
	failIf(t, !hasBlocker(preview, "connection_confirmation_required") || preview.Artifacts.ReviewedSHA != hookPreviewSHA(nil) || posts != 0, "expected read-only registration confirmation with no hook edits: %+v (posts=%d)", preview, posts)
	wantArgs := []string{"connect", "--agent", kind, "--apply", "--reviewed-sha", preview.Artifacts.ReviewedSHA, "--json"}
	action := slices.IndexFunc(preview.NextActions, func(action nextAction) bool {
		return action.Requires == confirmation && slices.Equal(action.Args, wantArgs)
	})
	failIf(t, action == -1, "expected confirmation command %v, got %+v", wantArgs, preview.NextActions)
	f.command(ExitOK, preview.NextActions[action].Args...)
	failIf(t, posts != 1 || !posted.Reconcile || posted.ID != id || posted.Kind != kind || posted.KeyFile != newKey || posted.HostProfile != profile, "expected one reconciliation with the current key and profile, got %d: %+v", posts, posted)
	got, err := store.GetAgent(t.Context(), id)
	failIf(t, err != nil || got.KeyFile != newKey || got.PrincipalID != original.PrincipalID || got.DefaultAccess != original.DefaultAccess, "expected reconciled key and preserved agent identity and access: %+v, %v", got, err)
	if got, err := store.GetACLOverride(t.Context(), override.TargetKind, override.TargetID, id); err != nil || !reflect.DeepEqual(got, override) {
		t.Fatalf("expected preserved project ACL override: %+v, %v", got, err)
	}
	if row := connection(); row.NeedsHookRepair || row.Capture == nil || row.Capture.State != "waiting_session" || row.Capture.Reason != "" {
		t.Fatalf("expected binding mismatch to clear after reconnect: %+v", row)
	}
}

func TestHookTrustDetectionInDoctorVerifyAndConnect(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.leaveFirstSetup()
	f.row = controlplane.AgentConnection{
		ID: "agent-codex", Kind: agents.HostCodex, Detected: true, AgentRegistered: true,
		Status: "configured_pending_new_session", NewSessions: 2, NeedsHookTrust: true,
		UntrustedHookCount: 3, ModifiedHookCount: 3,
		Capture: &controlplane.AgentCaptureState{State: "needs_hook_trust", Permission: "observed", Reason: "host_hooks_untrusted"},
	}
	for _, args := range [][]string{{"verify", "--stage", "connection"}, {"doctor"}} {
		t.Run(args[0], func(t *testing.T) {
			out := f.command(ExitHumanRequired, append(args, "--agent", agents.HostCodex)...)
			assertHookTrust(t, out, agents.HostCodex, 3, 3)
			assertText(t, strings.Join(out.HumanSteps, "\n"), []string{"/hooks", "Trust all"}, nil)
		})
	}

	// 2. Option C local mode: connect --apply guides user to confirm trust, and doctor/verify catch untrusted hooks via fake app-server.
	for _, kind := range []string{agents.HostCodex, agents.HostTraeX} {
		t.Run("option_c_"+kind, func(t *testing.T) {
			lf := newFixture(t)
			lf.r.Executable = "/opt/memlane-beta"
			lf.useLocalConnections()
			profile := filepath.Join(lf.base, "profile-"+kind)
			binPath := filepath.Join(lf.base, "bin", kind)
			respPath := filepath.Join(lf.base, kind+"_hooks_list.json")
			hooksPath := filepath.Join(profile, "hooks.json")
			if kind == agents.HostTraeX {
				hooksPath = filepath.Join(profile, "cli", "hooks.json")
			}
			stableBin, _, err := hooks.ResolveStableHookBinary(lf.r.Executable, lf.r.HomeDir, lf.r.Environ)
			if err != nil || stableBin == "" {
				stableBin = lf.r.Executable
			}
			stopCommand := fmt.Sprintf("'%s' hook %s Stop --profile '%s'", stableBin, kind, profile)
			writeResp := func(trustStatus string) {
				hook := map[string]any{
					"key": hooksPath + ":stop:0:0", "eventName": "stop", "command": stopCommand,
					"sourcePath": hooksPath, "enabled": true, "trustStatus": trustStatus,
				}
				data := []any{map[string]any{"hooks": []any{hook}}}
				writeJSON(t, respPath, map[string]any{"id": 2, "result": map[string]any{"data": data}})
			}
			writeResp("untrusted")
			script := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" != \"app-server\" ]; then exit 0; fi\nwhile IFS= read -r line; do\n  case \"$line\" in\n    *'\"method\":\"initialize\"'*) printf '%%s\\n' '{\"id\":1,\"result\":{}}' ;;\n    *'\"method\":\"hooks/list\"'*) IFS= read -r resp < %q; printf '%%s\\n' \"$resp\" ;;\n  esac\ndone\n", respPath)
			writeExecutable(t, binPath, script)
			lf.detectHosts(agents.DetectedHost{Kind: kind, Detected: true, Executable: binPath, ProfileDir: profile})
			lf.handler = localConnectionResponses

			preview := lf.command(ExitActionRequired, "connect", "--agent", kind, "--dry-run")
			applied := lf.command(ExitHumanRequired, "connect", "--agent", kind, "--apply", "--reviewed-sha", preview.Artifacts.ReviewedSHA)
			assertText(t, strings.Join(applied.HumanSteps, "\n"), []string{"/hooks", "Trust all"}, nil)
			assertHookTrust(t, lf.command(ExitHumanRequired, "doctor", "--agent", kind), kind, 1, -1)
			localVer := lf.command(ExitHumanRequired, "verify", "--stage", "connection", "--agent", kind)
			failIf(t, !hasBlocker(localVer, "host_hooks_untrusted") || !strings.Contains(strings.Join(localVer.HumanSteps, "\n"), "/hooks"), "local verify for %s did not flag host_hooks_untrusted: %+v", kind, localVer)

			// After user trusts hooks in CLI, both doctor and verify turn green.
			writeResp("trusted")
			lf.command(ExitOK, "doctor", "--agent", kind)
			lf.command(ExitHumanRequired, "verify", "--stage", "connection", "--agent", kind)
		})
	}
}

func assertHookTrust(t *testing.T, out envelope, kind string, untrusted, modified int) {
	t.Helper()
	failIf(t, !hasBlocker(out, "host_hooks_untrusted"), "missing trust blocker: %+v", out.Blockers)
	failIf(t, !slices.ContainsFunc(out.Connections.Hosts, func(h hostSummary) bool {
		return h.Kind == kind && h.NeedsHookTrust && h.UntrustedHookCount == untrusted && (modified < 0 || h.ModifiedHookCount == modified)
	}), "missing trust counts for %s: %+v", kind, out.Connections.Hosts)
}

func writeLegacyManagedHook(t *testing.T, path, kind string) {
	t.Helper()
	writeFile(t, path, []byte(fmt.Sprintf(`{"hooks":{"Stop":[{"_memlane_managed":"memlane-hook","hooks":[{"type":"command","command":"'/bin/memlane' hook %s Stop --gateway-url 'http://127.0.0.1:18174' --key-file '/tmp/k'","_memlane_managed":"memlane-hook"}]}]}}`, kind)))
}

func TestDoctorHookTrustSkipsControlCoveredThirdPartyAndProbesConcurrently(t *testing.T) {
	t.Parallel()
	cleanConflicts := func(agents.DetectedHost, agents.ConflictPolicy) (agents.ConflictReport, error) {
		return agents.ConflictReport{}, nil
	}

	// 1. Control-plane mode: when client.Connections already returned a healthy host,
	// doctor must NOT launch a second local hook trust probe even if Memlane hooks exist on disk.
	t.Run("control_plane_healthy_host_not_reprobed", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.leaveFirstSetup()
		codexProfile := filepath.Join(f.base, ".codex")
		writeLegacyManagedHook(t, filepath.Join(codexProfile, "hooks.json"), "codex")
		f.row = controlplane.AgentConnection{
			ID:                  "agent-codex",
			Kind:                agents.HostCodex,
			Detected:            true,
			AgentRegistered:     true,
			Status:              "configured_pending_new_session",
			NewSessions:         2,
			EnvironmentVerified: true,
			Capture:             &controlplane.AgentCaptureState{State: "healthy", Permission: "observed"},
		}
		f.detectHosts(agents.DetectedHost{Kind: agents.HostCodex, Detected: true, Executable: "/usr/local/bin/codex", ProfileDir: codexProfile})
		f.r.ScanConflictsFn = cleanConflicts
		var probeCalls atomic.Int32
		f.r.ProbeHookTrustFn = func(_ context.Context, kind, _, _ string, _ []string) agents.HostHookTrustReport {
			probeCalls.Add(1)
			t.Errorf("unexpected local hook trust re-probe for control-covered host %s", kind)
			return agents.HostHookTrustReport{HostKind: kind, Source: "app_server", Evaluated: true}
		}

		doc := f.command(ExitOK, "doctor", "--agent", agents.HostCodex)
		failIf(t, slices.ContainsFunc(doc.Connections.Hosts, func(h hostSummary) bool { return h.NeedsHookRepair }), "test fixture unexpectedly triggered hook repair: %+v", doc.Connections.Hosts)
		if got := probeCalls.Load(); got != 0 {
			t.Fatalf("local ProbeHookTrustFn calls = %d, want 0", got)
		}
	})

	// 2. Third-party-only hooks.json (no Memlane hooks) with untrusted/disabled [hooks.state] in TOML:
	// doctor must neither invoke ProbeHookTrustFn nor falsely report host_hooks_untrusted.
	t.Run("third_party_only_hooks_skipped_with_zero_false_positive", func(t *testing.T) {
		t.Parallel()
		lf := newFixture(t)
		lf.useLocalConnections()
		codexProfile := filepath.Join(lf.base, ".codex")
		hooksPath := filepath.Join(codexProfile, "hooks.json")
		writeFile(t, hooksPath, []byte(`{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"/opt/flux/flux-hook stop"}]}]}}`))
		writeFile(t, filepath.Join(codexProfile, "config.toml"), []byte(fmt.Sprintf("[hooks.state.%q]\nenabled = false\n", hooksPath+":stop:0:0")))
		stubBin := filepath.Join(lf.base, "bin", "codex")
		writeExecutable(t, stubBin, "#!/bin/sh\nexit 0\n")
		lf.detectHosts(agents.DetectedHost{Kind: agents.HostCodex, Detected: true, Executable: stubBin, ProfileDir: codexProfile})
		lf.r.ScanConflictsFn = cleanConflicts
		lf.handler = localGenerationResponse

		var probeCalls atomic.Int32
		lf.r.ProbeHookTrustFn = func(ctx context.Context, kind, exe, profile string, paths []string) agents.HostHookTrustReport {
			probeCalls.Add(1)
			return agents.ProbeHostHookTrust(ctx, kind, exe, profile, paths)
		}
		doc := lf.command(ExitOK, "doctor")
		if got := probeCalls.Load(); got != 0 {
			t.Fatalf("doctor probed third-party-only host %d times, want 0", got)
		}
		failIf(t, hasBlocker(doc, "host_hooks_untrusted"), "doctor falsely reported host_hooks_untrusted: %+v", doc.Blockers)

		// Even with production ProbeHostHookTrust directly, zero false positives.
		lf.r.ProbeHookTrustFn = nil
		docReal := lf.command(ExitOK, "doctor")
		failIf(t, hasBlocker(docReal, "host_hooks_untrusted"), "real probe doctor falsely reported host_hooks_untrusted: %+v", docReal.Blockers)
	})

	// 3. Multi-host local Option C mode: Codex and TRAE CLI with Memlane hooks are probed concurrently
	// with independent per-host timeout budgets (no shared 4s serial starvation).
	t.Run("multi_host_local_concurrent_probes_with_independent_budgets", func(t *testing.T) {
		t.Parallel()
		lf := newFixture(t)
		lf.useLocalConnections()

		codexProfile := filepath.Join(lf.base, ".codex")
		traexProfile := filepath.Join(lf.base, ".trae")
		writeLegacyManagedHook(t, filepath.Join(codexProfile, "hooks.json"), "codex")
		writeLegacyManagedHook(t, filepath.Join(traexProfile, "cli", "hooks.json"), "traex")

		lf.r.DetectAgentsFn = func(agents.DiscoveryOptions) []agents.DetectedHost {
			return []agents.DetectedHost{
				{Kind: agents.HostCodex, Detected: true, Executable: "/usr/local/bin/codex", ProfileDir: codexProfile},
				{Kind: agents.HostTraeX, Detected: true, Executable: "/usr/local/bin/traecli", ProfileDir: traexProfile},
			}
		}
		lf.r.ScanConflictsFn = cleanConflicts
		lf.handler = localGenerationResponse

		// Barrier proves both host probes run concurrently: serial execution would deadlock until timeout.
		var entered atomic.Int32
		bothEntered := make(chan struct{})
		var closeOnce sync.Once
		var concurrentOK atomic.Bool
		lf.r.ProbeHookTrustFn = func(ctx context.Context, kind, _, _ string, _ []string) agents.HostHookTrustReport {
			if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) < 2*time.Second {
				t.Errorf("host %s received insufficient probe budget: ok=%v remaining=%v", kind, ok, time.Until(deadline))
			}
			if entered.Add(1) == 2 {
				concurrentOK.Store(true)
				closeOnce.Do(func() { close(bothEntered) })
			}
			select {
			case <-bothEntered:
			case <-time.After(2 * time.Second):
				t.Errorf("host %s probe waited for peer but ran serially instead of concurrently", kind)
			}
			return agents.HostHookTrustReport{
				HostKind:        kind,
				Source:          "app_server",
				Evaluated:       true,
				TotalManaged:    1,
				UntrustedCount:  1,
				UntrustedEvents: []string{"Stop"},
			}
		}

		doc := lf.command(ExitHumanRequired, "doctor")
		failIf(t, entered.Load() != 2 || !concurrentOK.Load(), "expected 2 concurrent host probes, entered=%d concurrent=%v", entered.Load(), concurrentOK.Load())
		for _, kind := range []string{agents.HostCodex, agents.HostTraeX} {
			assertHookTrust(t, doc, kind, 1, -1)
		}
	})
}

func TestDoctorRecognizesSyncedCustomCodexBinary(t *testing.T) {
	f := newFixture(t)
	f.doc.Control.PluginDir = ""
	f.doc.StoreRoot = "library"
	f.writeConfig()
	f.r.Executable = "/usr/local/bin/memlane"
	profile := filepath.Join(f.base, ".codex")
	binary := "/opt/custom-cognee-codex"
	sum := sha256.Sum256([]byte(profile))
	key := filepath.Join(f.store, "agent-keys", "codex-"+hex.EncodeToString(sum[:12])+".token")
	if _, err := hooks.InstallHostConfig(hooks.InstallOptions{
		Host: agents.HostCodex, ProfileDir: profile, BinaryPath: binary,
		GatewayURL: f.doc.Control.URL, KeyFile: key, Apply: true,
	}); err != nil {
		t.Fatal(err)
	}
	writeJSON(t, filepath.Join(f.store, "cache", "hook-binaries.json"), map[string]map[string]string{
		"codex": {profile: binary},
	})
	cli := filepath.Join(f.base, "bin", "codex")
	writeExecutable(t, cli, "#!/bin/sh\nexit 0\n")
	f.detectHosts(agents.DetectedHost{Kind: agents.HostCodex, Detected: true, Executable: cli, ProfileDir: profile})
	f.r.ScanConflictsFn = agents.ScanHostConflicts
	f.handler = localGenerationResponse
	path := filepath.Join(profile, "hooks.json")
	toml := filepath.Join(profile, "config.toml")
	installedConfig := readTestFile(t, toml)
	events := []string{"session_start", "user_prompt_submit", "post_tool_use", "post_tool_use_failure", "stop", "pre_compact", "session_end"}
	seedTrust := func(trusted bool) {
		var state strings.Builder
		state.Write(installedConfig)
		state.WriteByte('\n')
		for _, event := range events {
			fmt.Fprintf(&state, "[hooks.state.%q]\n", path+":"+event+":0:0")
			if trusted || event != "stop" {
				state.WriteString("trusted_hash = 'hash'\n")
			} else {
				state.WriteString("enabled = true\n")
			}
		}
		writeFile(t, toml, []byte(state.String()))
	}
	seedTrust(false)
	doc := f.command(ExitHumanRequired, "doctor")
	if !hasBlocker(doc, "host_hooks_untrusted") || hasBlocker(doc, "third_party_cognee_conflict") ||
		!slices.ContainsFunc(doc.Connections.Hosts, func(host hostSummary) bool {
			return host.Kind == agents.HostCodex && host.NeedsHookTrust && !host.NeedsHookRepair && host.UntrustedHookCount == 1
		}) {
		t.Fatalf("expected one untrusted custom hook without conflicts or repair: %+v, %+v", doc.Blockers, doc.Connections.Hosts)
	}
	seedTrust(true)
	doc = f.command(ExitOK, "doctor")
	if len(doc.Blockers) != 0 || slices.ContainsFunc(doc.Connections.Hosts, func(host hostSummary) bool {
		return host.NeedsHookTrust || host.NeedsHookRepair
	}) {
		t.Fatalf("trusted custom hook was flagged: %+v, %+v", doc.Blockers, doc.Connections.Hosts)
	}
}
