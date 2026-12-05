package setupcli

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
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
	RestartStaleOwnerFn        func(context.Context, bootstrap.FirstRuntime, string, fs.FS) error
	RecoverStaleOwnerFn        func(context.Context, string) (supervisor.RecoverResult, error)
	StopOwnerBoundFn           func(context.Context, supervisor.StopOwnerOptions, int, string) error
	ControlClientFn            func(controlplane.Config) *controlplane.Client

	ReadLogTailFn func(string, int, int64) ([]string, error)
	SleepFn       func(context.Context, time.Duration) error
}

func defaultProbe[F any](target *F, fallback F) {
	// Only function fields use this helper. Compare their typed zero value.
	if reflect.ValueOf(*target).IsNil() {
		*target = fallback
	}
}

func (r *Runner) defaults() {
	defaultProbe(&r.Environ, os.Getenv)
	if r.Executable == "" {
		r.Executable, _ = os.Executable()
	}
	homeOverride := r.HomeDir != ""
	if !homeOverride {
		r.HomeDir, _ = os.UserHomeDir()
	}
	config := bootstrap.DefaultRuntimeConfig
	components := func() (string, error) { return bootstrap.ComponentRoot("") }
	if homeOverride {
		base := filepath.Join(r.HomeDir, "Library/Application Support/Memlane")
		config = func() (string, error) { return filepath.Join(base, "runtime.json"), nil }
		components = func() (string, error) {
			return filepath.Join(base, "components"), nil
		}
	}
	defaultProbe(&r.DefaultConfigFn, config)
	defaultProbe(&r.DefaultComponentRootFn, components)
	defaultProbe(&r.DiskFreeFn, diskFree)
	defaultProbe(&r.DetectAgentsFn, agents.DetectHosts)
	defaultProbe(&r.ScanConflictsFn, agents.ScanHostConflicts)
	defaultProbe(&r.InstallHostConfigFn, hooks.InstallHostConfig)
	defaultProbe(&r.InspectOwnerStatusFn, bootstrap.InspectOwnerRuntimeStatus)
	defaultProbe(&r.PrepareRuntimeForUpgradeFn, bootstrap.PrepareLocalRuntimeForUpgrade)
	defaultProbe(&r.RestartStaleOwnerFn, bootstrap.RestartStaleRuntimeOwnerDetached)
	defaultProbe(&r.RecoverStaleOwnerFn, bootstrap.RecoverFirstRuntimeOwner)
	defaultProbe(&r.StopOwnerBoundFn, supervisor.StopVerifiedOwnerBound)
	defaultProbe(&r.ControlClientFn, controlplane.NewClient)
	defaultProbe(&r.InspectLocalRuntimeFn, bootstrap.InspectLocalRuntime)
	defaultProbe(&r.StartLocalRuntimeFn, bootstrap.StartLocalRuntime)
	defaultProbe(&r.ReadLogTailFn, supervisor.ReadLogTail)
	defaultProbe(&r.SleepFn, sleep)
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
}

func (s *session) storeRoot() string {
	root := s.config.Root
	if root == "" || filepath.IsAbs(root) {
		return root
	}
	return filepath.Join(filepath.Dir(s.configPath), root)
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
	s.AddAction(requires, append(slices.Clone(args), "--json")...)
}

func (s *session) addHumanSteps(steps ...string) {
	for _, step := range steps {
		if !slices.Contains(s.HumanSteps, step) {
			s.HumanSteps = append(s.HumanSteps, step)
		}
	}
}

const readOnly = "read_only"
const confirmation = "explicit_confirmation"
