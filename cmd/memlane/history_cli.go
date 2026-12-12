package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/gateway"
	"github.com/zwhu/memlane/core/wire"
	"github.com/zwhu/memlane/internal/controlplane"
	"github.com/zwhu/memlane/kit/agents"
	"github.com/zwhu/memlane/kit/daemon"
)

const setupHistoryUsage = `Usage: memlane setup history <scan|import|status> [flags]

  scan      Preview local Coding Agent historical conversations (read-only)
  import    Import historical conversations as archive-only records
  status    Show active or recent historical import runs and watermarks
`

// historyCLIDiscoveryOverride allows hermetic unit tests to isolate host transcript roots.
var historyCLIDiscoveryOverride *agents.DiscoveryOptions

func resolveHistoryCLIDiscovery() agents.DiscoveryOptions {
	if historyCLIDiscoveryOverride != nil {
		return *historyCLIDiscoveryOverride
	}
	return agents.DiscoveryOptions{}
}

type repeatableStringFlag []string

func (f *repeatableStringFlag) String() string {
	return strings.Join(*f, ",")
}

func (f *repeatableStringFlag) Set(val string) error {
	for part := range strings.SplitSeq(val, ",") {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			*f = append(*f, trimmed)
		}
	}
	return nil
}

func runSetupHistory(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		return reportError(stderr, errors.New("usage: memlane setup history <scan|import|status> [flags]"))
	}
	switch args[0] {
	case "help", "--help", "-h":
		_, err := io.WriteString(stdout, setupHistoryUsage)
		return reportError(stderr, err)
	case "scan":
		return runSetupHistoryScan(ctx, args[1:], stdout, stderr)
	case "import":
		return runSetupHistoryImport(ctx, args[1:], stdout, stderr)
	case "status":
		return runSetupHistoryStatus(ctx, args[1:], stdout, stderr)
	default:
		return reportError(stderr, fmt.Errorf("unknown setup history command %q", args[0]))
	}
}

func runSetupHistoryScan(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	flags := commandFlags("setup history scan", stderr)
	configPath := flags.String("config", "", "runtime configuration")
	projectID := flags.String("project", "", "limit scan to one active project ID")
	var agentKinds repeatableStringFlag
	flags.Var(&agentKinds, "agent", "agent kind filter (repeatable or comma-separated)")
	includeTraces := flags.Bool("include-traces", false, "include tool invocation traces in scan preview")
	jsonOut := flags.Bool("json", false, "print JSON")
	if ok, code := parseFlags(flags, args, true); !ok {
		return code
	}

	req := wire.HistoryImportScanRequest{
		ProjectID:         strings.TrimSpace(*projectID),
		AgentKinds:        []string(agentKinds),
		IncludeToolTraces: *includeTraces,
	}
	var resp wire.HistoryImportScanResponse
	err := executeHistoryAction(ctx, *configPath, true,
		func(cp *controlplane.Client) error {
			return cp.RequestWithHeaders(ctx, http.MethodPost, "/api/history-imports/scan", nil, req, &resp, 24<<20)
		},
		func(opts gateway.HistoryImportOptions) error {
			var scanErr error
			resp, scanErr = gateway.ScanHistoryImports(ctx, opts, req)
			return scanErr
		},
	)
	if err != nil {
		return reportError(stderr, err)
	}
	return printResult(stdout, stderr, *jsonOut, formatHistoryScanText(resp), resp)
}

func runSetupHistoryImport(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	flags := commandFlags("setup history import", stderr)
	configPath := flags.String("config", "", "runtime configuration")
	projectID := flags.String("project", "", "limit import to one active project ID")
	var agentKinds repeatableStringFlag
	flags.Var(&agentKinds, "agent", "agent kind filter (repeatable or comma-separated)")
	includeTraces := flags.Bool("include-traces", false, "import tool invocation traces alongside Q&A")
	discoverWS := flags.Bool("discover-workspaces", false, "record unmatched directories into discovered_workspaces")
	jsonOut := flags.Bool("json", false, "print JSON")
	if ok, code := parseFlags(flags, args, true); !ok {
		return code
	}

	req := wire.HistoryImportRunRequest{
		ProjectID:          strings.TrimSpace(*projectID),
		AgentKinds:         []string(agentKinds),
		IncludeToolTraces:  *includeTraces,
		DiscoverWorkspaces: *discoverWS,
		Trigger:            "cli",
	}
	var resp wire.HistoryImportRunResponse
	err := executeHistoryAction(ctx, *configPath, false,
		func(cp *controlplane.Client) error {
			return cp.RequestWithHeaders(ctx, http.MethodPost, "/api/history-imports", nil, req, &resp, 24<<20)
		},
		func(opts gateway.HistoryImportOptions) error {
			var runErr error
			resp, runErr = gateway.ExecuteHistoryImport(ctx, opts, req)
			return runErr
		},
	)
	if err != nil {
		return reportError(stderr, err)
	}
	if code := printResult(stdout, stderr, *jsonOut, formatHistoryRunText(resp), resp); code != 0 {
		return code
	}
	switch resp.Run.Status {
	case domain.HistoryStatusFailed, domain.HistoryStatusAbortedUnbind, domain.HistoryStatusCancelled, domain.HistoryStatusInterrupted:
		if !*jsonOut {
			errCode := strings.TrimSpace(resp.Run.ErrorCode)
			if errCode != "" {
				_, _ = fmt.Fprintf(stderr, "memlane: history import %s (%s)\n", resp.Run.Status, errCode)
			} else {
				_, _ = fmt.Fprintf(stderr, "memlane: history import %s\n", resp.Run.Status)
			}
		}
		return 1
	}
	return 0
}

func runSetupHistoryStatus(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	flags := commandFlags("setup history status", stderr)
	configPath := flags.String("config", "", "runtime configuration")
	projectID := flags.String("project", "", "filter status by project ID")
	jsonOut := flags.Bool("json", false, "print JSON")
	if ok, code := parseFlags(flags, args, true); !ok {
		return code
	}

	pid := strings.TrimSpace(*projectID)
	var resp wire.HistoryImportStatusResponse
	err := executeHistoryAction(ctx, *configPath, true,
		func(cp *controlplane.Client) error {
			endpoint := "/api/history-imports/status"
			if pid != "" {
				endpoint += "?project_id=" + url.QueryEscape(pid)
			}
			return cp.RequestWithHeaders(ctx, http.MethodGet, endpoint, nil, nil, &resp, 24<<20)
		},
		func(opts gateway.HistoryImportOptions) error {
			var stErr error
			resp, stErr = gateway.ReadHistoryImportStatus(ctx, opts.Store, pid, nil)
			return stErr
		},
	)
	if err != nil {
		return reportError(stderr, err)
	}
	return printResult(stdout, stderr, *jsonOut, formatHistoryStatusText(resp), resp)
}

func verifyOnlineHistoryDaemon(ctx context.Context, cfg runtimeConfig, resolved resolvedRuntime) error {
	inspection, err := daemon.InspectOwnerReadOnly(resolved.OwnerLockDir)
	if err != nil {
		return err
	}
	if !inspection.Locked || !inspection.HasReceipt {
		return daemon.ErrOwnerLocked
	}
	owner, err := daemon.VerifyOwnerRecord(ctx, resolved.OwnerLockDir, cfg.Path)
	if err != nil {
		return err
	}
	if strings.TrimSpace(cfg.ManagementTokenFile) == "" {
		return errors.New("runtime daemon is active, but management_token_file is missing in runtime configuration")
	}
	healthCfg := cfg
	healthCfg.GatewayURL = resolved.GatewayURL
	if !gatewayReadyForOwner(ctx, healthCfg, owner.PID) {
		return fmt.Errorf("store owner is active (pid %d) but gateway is not ready: %w", owner.PID, daemon.ErrOwnerLocked)
	}
	return nil
}

func executeHistoryAction(
	ctx context.Context,
	rawConfigPath string,
	readOnly bool,
	onlineFn func(*controlplane.Client) error,
	offlineFn func(gateway.HistoryImportOptions) error,
) error {
	cfg, err := readRuntime(rawConfigPath)
	if err != nil {
		return err
	}
	resolved, err := resolveRuntime(cfg)
	if err != nil {
		return err
	}
	cpClient := func() *controlplane.Client {
		return controlplane.NewClient(controlplane.Config{
			URL:                 resolved.GatewayURL,
			ManagementTokenFile: cfg.ManagementTokenFile,
			Timeout:             125 * time.Second,
		})
	}

	if dirInfo, dirErr := os.Stat(resolved.OwnerLockDir); dirErr == nil && dirInfo.IsDir() {
		inspection, inspErr := daemon.InspectOwnerReadOnly(resolved.OwnerLockDir)
		if inspErr != nil {
			return inspErr
		}
		if inspection.Locked {
			if err := verifyOnlineHistoryDaemon(ctx, cfg, resolved); err != nil {
				return err
			}
			return onlineFn(cpClient())
		}
	} else if dirErr != nil && !errors.Is(dirErr, os.ErrNotExist) {
		return dirErr
	}

	if err := domain.ValidateStorePath(ctx, cfg.StoreRoot, cfg.Path); err != nil {
		return err
	}

	if readOnly {
		if _, statErr := os.Lstat(resolved.GovernanceDBPath); errors.Is(statErr, os.ErrNotExist) {
			return offlineFn(gateway.HistoryImportOptions{
				Store:     nil,
				Discovery: resolveHistoryCLIDiscovery(),
			})
		} else if statErr != nil {
			return statErr
		}
		roStore, openErr := domain.OpenUnifiedStoreReadOnly(resolved.GovernanceDBPath)
		if errors.Is(openErr, os.ErrNotExist) {
			return offlineFn(gateway.HistoryImportOptions{
				Store:     nil,
				Discovery: resolveHistoryCLIDiscovery(),
			})
		}
		if openErr != nil {
			return openErr
		}
		defer func() {
			_ = roStore.Close()
		}()
		return offlineFn(gateway.HistoryImportOptions{
			Store:     roStore,
			Discovery: resolveHistoryCLIDiscovery(),
		})
	}

	if err := ensureNativeStoreRoot(resolved.OwnerLockDir); err != nil {
		return err
	}
	ownerLock, lockErr := daemon.AcquireOwner(resolved.OwnerLockDir)
	if errors.Is(lockErr, daemon.ErrOwnerLocked) {
		if err := verifyOnlineHistoryDaemon(ctx, cfg, resolved); err != nil {
			return err
		}
		return onlineFn(cpClient())
	}
	if lockErr != nil {
		return lockErr
	}
	defer func() {
		_ = ownerLock.Release()
	}()

	store, openErr := domain.OpenUnifiedStore(resolved.GovernanceDBPath)
	if openErr != nil {
		return openErr
	}
	defer func() {
		_ = store.Close()
	}()

	return offlineFn(gateway.HistoryImportOptions{
		Store:     store,
		Discovery: resolveHistoryCLIDiscovery(),
	})
}

func formatHistoryScanText(resp wire.HistoryImportScanResponse) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Scanned %d files (%d unchanged): %d new sessions, %d updated sessions, %d new Q&A turns",
		resp.FilesScanned, resp.FilesUnchanged, resp.NewSessions, resp.UpdatedSessions, resp.NewQACount)
	if resp.NewTraceCount > 0 {
		fmt.Fprintf(&b, ", %d new traces", resp.NewTraceCount)
	}
	for _, p := range resp.MatchedProjects {
		fmt.Fprintf(&b, "\n  project %s (%s): %d new sessions, %d updated sessions, %d new Q&A",
			p.ProjectID, p.ProjectName, p.NewSessions, p.UpdatedSessions, p.NewQACount)
	}
	if len(resp.UnmatchedWorkspaces) > 0 {
		fmt.Fprintf(&b, "\n  unmatched workspaces: %d", len(resp.UnmatchedWorkspaces))
	}
	return b.String()
}

func formatHistoryRunText(resp wire.HistoryImportRunResponse) string {
	r := resp.Run
	summary := fmt.Sprintf("Import run %s (%s): %d sessions touched, %d Q&A imported, %d traces imported, %d duplicates skipped",
		r.RunID, r.Status, r.SessionsTouched, r.ImportedQACount, r.ImportedTraceCount, r.DedupSkippedCount)
	if r.DiscoveredRecordedCount > 0 {
		summary += fmt.Sprintf(", %d workspaces recorded", r.DiscoveredRecordedCount)
	}
	return summary
}

func formatHistoryStatusText(resp wire.HistoryImportStatusResponse) string {
	state := "idle"
	if resp.Running {
		state = "running"
	}
	return fmt.Sprintf("History import status: %s (%d watermarks, %d recent runs)",
		state, resp.WatermarkCount, len(resp.LatestRuns))
}
