package setupcli

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/zwhu/memlane/core/hooks"
	"github.com/zwhu/memlane/internal/bootstrap"
	"github.com/zwhu/memlane/internal/controlplane"
	"github.com/zwhu/memlane/internal/supervisor"
	"github.com/zwhu/memlane/kit/agents"
)

// Runner allows offline callers to substitute system probes and mutation entry
// points. Its zero value uses the production implementations.
type Runner struct {
	Executable             string
	HomeDir                string
	Environ                func(string) string
	DefaultConfigFn        func() (string, error)
	DefaultComponentRootFn func() (string, error)
	DiskFreeFn             func(string) (uint64, error)

	DetectAgentsFn      func(agents.DiscoveryOptions) []agents.DetectedHost
	ScanConflictsFn     func(agents.DetectedHost, agents.ConflictPolicy) (agents.ConflictReport, error)
	ProbeHookTrustFn    func(context.Context, string, string, string, []string) agents.HostHookTrustReport
	InstallHostConfigFn func(hooks.InstallOptions) (hooks.InstallResult, error)

	InspectLocalRuntimeFn func(context.Context, string, string, fs.FS, bootstrap.EnvironmentOptions) (bootstrap.LocalRuntimeStatus, error)
	StartLocalRuntimeFn   func(context.Context, string, string, fs.FS, bootstrap.EnvironmentOptions) error
	InspectOwnerStatusFn  func(context.Context, string, string, fs.FS) (bootstrap.OwnerRuntimeStatus, error)

	PrepareRuntimeForUpgradeFn func(context.Context, string, string, fs.FS, bootstrap.EnvironmentOptions) (bootstrap.FirstRuntime, error)
	PlanUpgradeCleanupFn       func(bootstrap.UpgradeCleanupOptions) (bootstrap.UpgradeCleanupPlan, error)
	ApplyUpgradeCleanupFn      func(context.Context, bootstrap.UpgradeCleanupOptions, string) (bootstrap.UpgradeCleanupResult, error)
	RestartStaleOwnerFn        func(context.Context, bootstrap.FirstRuntime, string, fs.FS) error
	RecoverStaleOwnerFn        func(context.Context, string) (supervisor.RecoverResult, error)
	StopOwnerBoundFn           func(context.Context, supervisor.StopOwnerOptions, int, string) error
	ControlClientFn            func(controlplane.Config) *controlplane.Client

	ReadLogTailFn func(string, int, int64) ([]string, error)
	SleepFn       func(context.Context, time.Duration) error
}

func (r *Runner) defaults() {
	if r.Environ == nil {
		r.Environ = os.Getenv
	}
	if r.Executable == "" {
		r.Executable = executable()
	}
	homeOverride := r.HomeDir != ""
	if r.HomeDir == "" {
		r.HomeDir, _ = os.UserHomeDir()
	}
	if r.DefaultConfigFn == nil {
		r.DefaultConfigFn = bootstrap.DefaultRuntimeConfig
		if homeOverride {
			r.DefaultConfigFn = func() (string, error) {
				return filepath.Join(r.HomeDir, "Library/Application Support/Memlane/runtime.json"), nil
			}
		}
	}
	if r.DefaultComponentRootFn == nil {
		r.DefaultComponentRootFn = func() (string, error) { return bootstrap.ComponentRoot("") }
		if homeOverride {
			r.DefaultComponentRootFn = func() (string, error) {
				return filepath.Join(r.HomeDir, "Library/Application Support/Memlane/components"), nil
			}
		}
	}
	if r.DiskFreeFn == nil {
		r.DiskFreeFn = diskFree
	}
	if r.DetectAgentsFn == nil {
		r.DetectAgentsFn = agents.DetectHosts
	}
	if r.ScanConflictsFn == nil {
		r.ScanConflictsFn = agents.ScanHostConflicts
	}
	if r.InstallHostConfigFn == nil {
		r.InstallHostConfigFn = hooks.InstallHostConfig
	}
	if r.InspectOwnerStatusFn == nil {
		r.InspectOwnerStatusFn = bootstrap.InspectOwnerRuntimeStatus
	}
	if r.PrepareRuntimeForUpgradeFn == nil {
		r.PrepareRuntimeForUpgradeFn = bootstrap.PrepareLocalRuntimeForUpgrade
	}
	if r.PlanUpgradeCleanupFn == nil {
		r.PlanUpgradeCleanupFn = bootstrap.PlanUpgradeCleanup
	}
	if r.ApplyUpgradeCleanupFn == nil {
		r.ApplyUpgradeCleanupFn = bootstrap.ApplyUpgradeCleanup
	}
	if r.RestartStaleOwnerFn == nil {
		r.RestartStaleOwnerFn = bootstrap.RestartStaleRuntimeOwnerDetached
	}
	if r.RecoverStaleOwnerFn == nil {
		r.RecoverStaleOwnerFn = bootstrap.RecoverFirstRuntimeOwner
	}
	if r.StopOwnerBoundFn == nil {
		r.StopOwnerBoundFn = supervisor.StopVerifiedOwnerBound
	}
	if r.ControlClientFn == nil {
		r.ControlClientFn = controlplane.NewClient
	}
	if r.InspectLocalRuntimeFn == nil {
		r.InspectLocalRuntimeFn = bootstrap.InspectLocalRuntime
	}
	if r.StartLocalRuntimeFn == nil {
		r.StartLocalRuntimeFn = bootstrap.StartLocalRuntime
	}
	if r.ReadLogTailFn == nil {
		r.ReadLogTailFn = supervisor.ReadLogTail
	}
	if r.SleepFn == nil {
		r.SleepFn = sleep
	}
}

type session struct {
	Runner
	*envelope
	options
	ctx           context.Context
	runtimeAssets fs.FS
	configPath    string
	root          string
	config        runtimeConfig
	opsDir        string
	selections    bootstrap.Selections
}

func (s *session) storeRoot() string {
	root := s.config.Root
	if root == "" || filepath.IsAbs(root) {
		return root
	}
	return filepath.Join(filepath.Dir(s.configPath), root)
}

func (s *session) hookBinaryPath(host agents.DetectedHost) string {
	path, isDev, err := hooks.ResolveStableHookBinary(s.Executable, s.HomeDir, s.Environ)
	if err == nil && !isDev && strings.Contains(filepath.ToSlash(filepath.Clean(s.Executable)), ".app/Contents/MacOS/") {
		return path
	}
	if synced := hooks.ReadSyncedHookBinary(s.storeRoot(), host.Kind, host.ProfileDir); synced != "" {
		var env []string
		if s.Environ != nil {
			env = []string{"MEMLANE_STATE_DIR=" + s.Environ("MEMLANE_STATE_DIR")}
		}
		if !hooks.IsDevHookBinary(synced, s.HomeDir, env) {
			return synced
		}
	}
	if err == nil {
		return path
	}
	return s.Executable
}

func (s *session) probeHookTrust(ctx context.Context, host agents.DetectedHost, hookPaths []string) agents.HostHookTrustReport {
	if s.ProbeHookTrustFn != nil {
		return s.ProbeHookTrustFn(ctx, host.Kind, host.Executable, host.ProfileDir, hookPaths)
	}
	binary := hooks.ReadSyncedHookBinary(s.storeRoot(), host.Kind, host.ProfileDir)
	if binary == "" {
		binary = s.hookBinaryPath(host)
	}
	return agents.ProbeHostHookTrustWithBinary(ctx, host.Kind, host.Executable, host.ProfileDir, hookPaths, binary)
}

func sleep(ctx context.Context, delay time.Duration) error {
	t := time.NewTimer(delay)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *session) action(requires string, args ...string) {
	// Preserve explicit targets so a preview cannot accidentally authorize a
	// mutation against a different store. Suppress unsafe command suggestions.
	for _, name := range []string{"config", "component-root"} {
		if value := s.get(name); value != "" {
			if SanitizeString(value, "") != value {
				return
			}
			args = append(args, "--"+name, value)
		}
	}
	args = append(slices.Clone(args), "--json")
	for _, action := range s.NextActions {
		if action.Requires == requires && slices.Equal(action.Args, args) {
			return
		}
	}
	s.NextActions = append(s.NextActions, nextAction{Args: args, Requires: requires})
}

const readOnly = "read_only"
const confirmation = "explicit_confirmation"
