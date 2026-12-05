package setupcli

import (
	"cmp"
	"context"
	"errors"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/hooks"
	"github.com/zwhu/memlane/core/setup"
	"github.com/zwhu/memlane/internal/bootstrap"
	"github.com/zwhu/memlane/internal/controlplane"
	"github.com/zwhu/memlane/kit/agents"
	"github.com/zwhu/memlane/kit/daemon"
)

const DefaultVersion = setup.DefaultVersion

func DispatchIO(ctx context.Context, args []string, runtimeAssets fs.FS, version string, stdout, stderr io.Writer) (bool, int) {
	return (Runner{}).DispatchIO(ctx, args, runtimeAssets, version, stdout, stderr)
}

type commandSpec struct {
	switches []string
	values   []string
	run      func(*session)
}

var specs = map[string]commandSpec{
	"doctor":     {[]string{"include-logs"}, []string{"agent"}, (*session).doctor},
	"start":      {run: (*session).startLocal},
	"generation": {[]string{"apply"}, []string{"bridge", "saved-profile"}, (*session).configureGeneration},
	"connect":    {[]string{"dry-run", "apply"}, []string{"agent", "profile", "reviewed-sha"}, (*session).connect},
	"repair":     {switches: []string{"dry-run", "apply"}, values: []string{"owner-fingerprint", "profile", "reviewed-sha"}},
	"verify":     {[]string{"expect-runtime-current"}, []string{"stage", "agent"}, (*session).verify},
	"stop":       {[]string{"dry-run", "apply"}, []string{"owner-fingerprint"}, (*session).stop},
	"version":    {},
	"help":       {},
}

type repairSpec struct {
	target        string
	applyRequires string
	run           func(*session)
}

var repairs = []repairSpec{
	{"stale-daemon", "owner-fingerprint", (*session).repairStaleDaemon},
	{"trae-hooks", "reviewed-sha", (*session).repairHooks},
	{"stale-owner", "", (*session).repairStaleOwner},
}

var commandAliases = map[string]string{"--help": "help", "-h": "help", "--version": "version"}

func commandManifest() *CommandManifest {
	m := &CommandManifest{SchemaVersion: 1, Commands: map[string][]string{"--cli": {}}, ExitCodes: maps.Clone(statuses)}
	for name := range specs {
		spec := flagsFor(name)
		for _, flag := range append(spec.switches, spec.values...) {
			m.Commands[name] = append(m.Commands[name], "--"+flag)
		}
	}
	for _, repair := range repairs {
		m.RepairTargets = append(m.RepairTargets, repair.target)
	}
	for alias, command := range commandAliases {
		m.Commands[alias] = m.Commands[command]
	}
	return m
}

var (
	componentIDs = setup.ComponentIDs()
	agentKinds   = bootstrap.AllowedAgentKinds()
)

func flagsFor(command string) commandSpec {
	spec := specs[command]
	spec.switches = append(slices.Clone(spec.switches), "json")
	if command != "help" && command != "version" {
		spec.values = append(slices.Clone(spec.values), "config", "component-root")
	}
	return spec
}

type options struct {
	values map[string]string
	repair *repairSpec
}

func (o options) get(name string) string { return o.values[name] }
func (o options) has(name string) bool   { return o.values[name] != "" }

func (o options) applying() bool { return o.has("apply") }

func (o options) wantsAgent(kind string) bool { return !o.has("agent") || o.get("agent") == kind }
func (o options) valid(command string) bool {
	for _, name := range []string{"config", "component-root", "profile"} {
		if o.has(name) && (!filepath.IsAbs(o.get(name)) || strings.ContainsRune(o.get(name), 0)) {
			return false
		}
	}
	if o.has("agent") && !isAgent(o.get("agent")) || o.applying() && o.has("dry-run") {
		return false
	}
	// Digests supplied by users are compared to fresh values. A stale value
	// is a preflight conflict even if a former version used a different format.
	switch command {
	case "generation":
		return !(o.has("bridge") && o.has("saved-profile")) && o.applying() == (o.has("bridge") || o.has("saved-profile"))
	case "connect":
		return o.has("agent") && (!o.applying() || o.has("reviewed-sha"))
	case "repair":
		return o.repair != nil &&
			(!o.applying() || o.repair.applyRequires == "" || o.has(o.repair.applyRequires))
	case "verify":
		return oneOf(o.get("stage"), "", "components", "setup", "connection")
	case "stop":
		return !o.applying() || o.has("owner-fingerprint")
	}
	return true
}

func oneOf(s string, options ...string) bool { return slices.Contains(options, s) }
func isAgent(s string) bool                  { return slices.Contains(agentKinds, s) }

func commandMode(command string, o options) string {
	if o.applying() || command == "start" {
		return "apply"
	}
	switch command {
	case "connect", "repair", "stop":
		return "dry_run"
	default:
		return "read_only"
	}
}

func (r Runner) DispatchIO(ctx context.Context, args []string, runtimeAssets fs.FS, version string, stdout, _ io.Writer) (bool, int) {
	if len(args) == 0 {
		return false, 0
	}
	explicit := args[0] == "--cli"
	if explicit {
		args = args[1:]
	}
	command := "cli"
	if len(args) > 0 {
		command = args[0]
		args = args[1:]
		command = cmp.Or(commandAliases[command], command)
	}
	if _, known := specs[command]; !known {
		if !explicit {
			return false, 0
		}
		// Include the unknown token in the secret scan, without echoing it.
		args = append([]string{command}, args...)
		command = "cli"
	}
	r.defaults()
	o, valid := parse(command, args)
	e := newEnvelope(command, commandMode(command, o))
	e.App = AppSummary{Version: DefaultVersion, Platform: runtime.GOOS + "/" + runtime.GOARCH}
	switch {
	case SecretGuard(args, r.Environ):
		e.Block(ExitFatal, "secret_input_forbidden")
	case !valid || command == "cli":
		e.Block(ExitInvalidArguments, "invalid_arguments")
	default:
		e.App = r.app(version, runtimeAssets)
		s := session{Runner: r, ctx: ctx, runtimeAssets: runtimeAssets, options: o, Envelope: &e}
		run := specs[command].run
		if o.repair != nil {
			run = o.repair.run
		}
		if run == nil {
			e.Capabilities = commandManifest()
		} else if s.loadPaths() {
			run(&s)
		}
	}
	e.OK, e.Status = e.ExitCode == ExitOK, statuses[e.ExitCode]
	if err := EncodeJSON(stdout, e); err != nil {
		return true, ExitFatal
	}
	return true, e.ExitCode
}

func (r Runner) app(version string, assets fs.FS) AppSummary {
	if version == "" {
		macos := filepath.Dir(r.Executable)
		contents := filepath.Dir(macos)
		bundle := filepath.Dir(contents)
		if filepath.Base(macos) == "MacOS" && filepath.Base(contents) == "Contents" && strings.HasSuffix(bundle, ".app") {
			if bundleVersion := bootstrap.ReadBundleVersion(bundle); ValidVersion(bundleVersion) {
				version = bundleVersion
			}
		}
	}
	hash, _ := bootstrap.BundledRuntimeHash(assets)
	return AppSummary{
		Version:            SanitizeString(cmp.Or(version, DefaultVersion), ""),
		Executable:         SanitizeString(r.Executable, r.HomeDir),
		BundledRuntimeHash: hash,
		Platform:           runtime.GOOS + "/" + runtime.GOARCH,
	}
}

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
	ProbeHookTrustFn    func(context.Context, string, string, string, []string) agents.HostHookTrustReport
	InstallHostConfigFn func(hooks.InstallOptions) (hooks.InstallResult, error)

	InspectLocalRuntimeFn func(context.Context, string, string, fs.FS, bootstrap.EnvironmentOptions) (bootstrap.LocalRuntimeStatus, error)
	StartLocalRuntimeFn   func(context.Context, string, string, fs.FS, bootstrap.EnvironmentOptions) error
	InspectOwnerStatusFn  func(context.Context, string, string, fs.FS) (bootstrap.OwnerRuntimeStatus, error)

	PrepareRuntimeForUpgradeFn func(context.Context, string, string, fs.FS, bootstrap.EnvironmentOptions) (bootstrap.FirstRuntime, error)
	RestartStaleOwnerFn        func(context.Context, bootstrap.FirstRuntime, string, fs.FS) error
	RecoverStaleOwnerFn        func(context.Context, string) (daemon.RecoverResult, error)
	StopOwnerBoundFn           func(context.Context, daemon.StopOwnerOptions) error
	ControlClientFn            func(controlplane.Config) *controlplane.Client

	ReadLogTailFn func(string, int, int64) ([]string, error)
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
	defaultProbe(&r.InstallHostConfigFn, hooks.InstallHostConfig)
	defaultProbe(&r.InspectOwnerStatusFn, bootstrap.InspectOwnerRuntimeStatus)
	defaultProbe(&r.PrepareRuntimeForUpgradeFn, bootstrap.PrepareLocalRuntimeForUpgrade)
	defaultProbe(&r.RestartStaleOwnerFn, bootstrap.RestartStaleRuntimeOwnerDetached)
	defaultProbe(&r.RecoverStaleOwnerFn, bootstrap.RecoverFirstRuntimeOwner)
	defaultProbe(&r.StopOwnerBoundFn, daemon.Stop)
	defaultProbe(&r.ControlClientFn, controlplane.NewClient)
	defaultProbe(&r.InspectLocalRuntimeFn, bootstrap.InspectLocalRuntime)
	defaultProbe(&r.StartLocalRuntimeFn, bootstrap.StartLocalRuntime)
	defaultProbe(&r.ReadLogTailFn, bootstrap.ReadLauncherLogTail)
}

type session struct {
	Runner
	*Envelope
	options
	ctx           context.Context
	runtimeAssets fs.FS
	configPath    string
	root          string
	config        runtimeConfig
}

func (s *session) storeRoot() string {
	root := s.config.Root
	if root == "" || filepath.IsAbs(root) {
		return root
	}
	return filepath.Join(filepath.Dir(s.configPath), root)
}

func (s *session) action(requires string, args ...string) {
	// Preserve explicit targets so a preview cannot accidentally authorize a
	// mutation against a different store. Suppress unsafe command suggestions.
	for _, name := range []string{"config", "component-root"} {
		if value := s.get(name); value != "" {
			if SanitizeString(value, s.HomeDir) != value {
				s.addHumanSteps("重试时沿用原命令指定的运行配置与组件路径。")
				return
			}
			args = append(args, "--"+name, value)
		}
	}
	args = append(slices.Clone(args), "--json")
	if !slices.ContainsFunc(s.NextActions, func(action NextAction) bool {
		return action.Requires == requires && slices.Equal(action.Args, args)
	}) {
		s.NextActions = append(s.NextActions, NextAction{Args: args, Requires: requires})
	}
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

type runtimeConfig struct {
	First          *bootstrap.FirstInstallation `json:"first_install"`
	Root           string                       `json:"official_data"`
	StoreRoot      string                       `json:"store_root"`
	GatewayURL     string                       `json:"gateway_url"`
	CompletionURL  string                       `json:"completion_url"`
	OwnerTokenFile string                       `json:"token_file"`
	Control        controlplane.Config          `json:"project_control"`
}

func (cfg runtimeConfig) firstInstall(ctx context.Context, configPath string) bool {
	if cfg.First == nil || cfg.First.Schema != 1 || len(cfg.First.StoreID) != 32 ||
		CheckPath(cfg.Root) != nil || domain.ValidateStorePath(ctx, cfg.Root, configPath) != nil {
		return false
	}
	var receipt bootstrap.StoreReceipt
	return ReadBoundedJSON(filepath.Join(cfg.Root, "store-identity.json"), &receipt) == nil &&
		receipt.Schema == 1 && receipt.StorageInitialized &&
		receipt.StoreID == cfg.First.StoreID &&
		(cfg.OwnerTokenFile == "" || cfg.OwnerTokenFile == filepath.Join(cfg.Root, "owner.token"))
}

func (s *session) loadPaths() bool {
	s.configPath, s.root = s.get("config"), s.get("component-root")
	var err error
	if s.configPath == "" {
		s.configPath, err = s.DefaultConfigFn()
		if s.reject(err != nil, ExitFatal, "config_path_unavailable") {
			return false
		}
	}
	if s.root == "" {
		s.root, err = s.DefaultComponentRootFn()
		if s.reject(err != nil, ExitFatal, "component_root_unavailable") {
			return false
		}
	}
	for _, path := range []*string{&s.configPath, &s.root} {
		*path, err = ResolveSafePath(*path)
		if s.reject(err != nil, ExitFatal, "unsafe_local_path") {
			return false
		}
	}
	s.Environment.ConfigPath = SanitizeString(s.configPath, s.HomeDir)
	s.Environment.ComponentRoot = SanitizeString(s.root, s.HomeDir)
	s.Environment.StoreMode = "uninitialized"
	s.config = runtimeConfig{}
	switch err := ReadBoundedJSON(s.configPath, &s.config); {
	case err == nil:
		s.config.Root = cmp.Or(s.config.StoreRoot, s.config.Root)
		switch {
		case !s.config.firstInstall(s.ctx, s.configPath):
			s.Environment.StoreMode = "external_readonly"
		case s.config.First.Setup:
			s.Environment.StoreMode = "first_install_setup"
		default:
			s.Environment.StoreMode = "ready"
		}
	case !errors.Is(err, os.ErrNotExist):
		s.Block(ExitFatal, "runtime_config_unreadable")
		return false
	}
	if s.reject(s.Mode == "apply" && s.Environment.StoreMode == "external_readonly", ExitFatal, "non_first_install_config_read_only") {
		return false
	}
	return true
}

func (s *session) firstInstall() bool {
	return oneOf(s.Environment.StoreMode, "first_install_setup", "ready")
}

func (s *session) loadSelections() bool {
	sel, err := bootstrap.LoadSelections(s.root, s.configPath)
	if s.reject(err != nil && !errors.Is(err, os.ErrNotExist), ExitFatal, "component_selections_unreadable") {
		return false
	}
	filter := s.get("agent")
	s.Environment.SelectedAgents = slices.DeleteFunc(append([]string{}, sel.SelectedAgents...), func(kind string) bool {
		return filter != "" && kind != filter
	})
	return true
}

func diskFree(path string) (uint64, error) {
	for {
		var stat syscall.Statfs_t
		if err := syscall.Statfs(path, &stat); err == nil {
			return uint64(stat.Bavail) * uint64(stat.Bsize), nil
		} else if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
			return 0, err
		}
		parent := filepath.Dir(path)
		if path == parent {
			return 0, os.ErrNotExist
		}
		path = parent
	}
}

func (s *session) startAdvice(reason string) {
	s.Block(ExitActionRequired, reason)
	s.action(confirmation, "start")
}

func (s *session) runtimeBusy(reason string) {
	s.Busy(reason)
	s.action(readOnly, "doctor")
}

func (s *session) inspectLocal() (bootstrap.EnvironmentOptions, string) {
	opts := s.localOptions()
	if s.Environment.StoreMode == "uninitialized" && s.reject(bootstrap.CheckProspectiveStoreLocation(s.root, s.configPath) != nil, ExitFatal, "unsafe_component_environment") {
		return opts, ""
	}
	status, err := s.InspectLocalRuntimeFn(s.ctx, s.configPath, s.Executable, s.runtimeAssets, opts)
	if err != nil {
		s.Block(ExitFatal, "runtime_inspection_failed")
		return opts, ""
	}
	if len(status.Plan.Items) > 0 {
		s.showPlan(status.Plan)
	}
	s.Daemon.State = status.State
	switch status.State {
	case "ready", "stopped":
		s.Components.Complete = true
		if status.State == "stopped" && s.Command != "start" && !(s.Command == "verify" && s.get("stage") == "components") {
			s.startAdvice("daemon_stopped")
		}
	case "starting":
		if s.Command != "start" {
			s.runtimeBusy("daemon_starting")
		}
	default:
		s.Block(ExitNeedsReview, "runtime_unavailable")
		s.HumanSteps = append(s.HumanSteps, "Memlane 原生运行时尚未就绪。")
	}
	if status.Detail != "" {
		s.HumanSteps = append(s.HumanSteps, SanitizeString(status.Detail, s.HomeDir))
	}
	return opts, status.State
}

func (s *session) startLocal() {
	if !s.checkDisk() || !s.loadSelections() {
		return
	}
	ctx, cancel := context.WithTimeout(s.ctx, 6*time.Minute)
	defer cancel()
	s.ctx = ctx
	opts, state := s.inspectLocal()
	switch state {
	case "stopped", "starting":
		if err := s.StartLocalRuntimeFn(ctx, s.configPath, s.Executable, s.runtimeAssets, opts); err != nil {
			s.Block(ExitNeedsReview, "runtime_start_failed")
			s.HumanSteps = append(s.HumanSteps, SanitizeString(err.Error(), s.HomeDir))
			return
		}
		// First launch publishes the config during startup.
		if !s.loadPaths() {
			return
		}
	case "ready":
	default:
		return
	}
	owner, ok := s.inspectOwner()
	if !ok {
		return
	}
	if !owner.OwnerLocked || owner.State != "ready" || s.Daemon.OwnerFingerprint == "" {
		s.ownerAdvice(owner)
		if s.ExitCode == ExitOK {
			s.Block(ExitNeedsReview, "runtime_owner_unconfirmed")
		}
		return
	}
	s.Components.Complete = true
}

func ownerCurrent(owner bootstrap.OwnerRuntimeStatus, bundled string) bool {
	return owner.State == "ready" && owner.OwnerLocked && !ownerStarting(owner) &&
		!owner.StaleVersionDetected && !owner.GraphAssetsStale && bundled != "" && owner.RunningRuntimeHash == bundled
}

func ownerStarting(owner bootstrap.OwnerRuntimeStatus) bool {
	return owner.State == "starting" || owner.OwnerPhase == "starting"
}

func (s *session) ownerAdvice(owner bootstrap.OwnerRuntimeStatus) {
	switch {
	case owner.State == "mismatch":
		s.Block(ExitNeedsReview, "owner_mismatch")
	case ownerStarting(owner):
		s.runtimeBusy("daemon_starting")
	case owner.StaleVersionDetected:
		s.Artifacts.OwnerFingerprint = s.Daemon.OwnerFingerprint
		s.Block(ExitActionRequired, "stale_daemon_runtime")
		s.action(readOnly, "repair", "stale-daemon", "--dry-run")
		if fp := s.Daemon.OwnerFingerprint; fp != "" {
			s.action(confirmation, "repair", "stale-daemon", "--apply", "--owner-fingerprint", fp)
		}
	case owner.State == "stale_owner":
		s.Block(ExitActionRequired, "stale_owner_receipt")
		s.action(readOnly, "repair", "stale-owner", "--dry-run")
		s.action(confirmation, "repair", "stale-owner", "--apply")
	case owner.State == "stopped" && s.Components.Complete:
		s.startAdvice("daemon_stopped")
	}
}

func (s *session) verify() {
	stage := s.get("stage")
	if stage == "connection" {
		s.verifyHostHooks()
		return
	}
	if !s.loadSelections() {
		return
	}
	if s.Environment.StoreMode == "external_readonly" {
		s.Block(ExitActionRequired, "first_install_config_required")
		return
	}
	_, state := s.inspectLocal()
	if state != "ready" || stage == "components" || !s.has("expect-runtime-current") {
		return
	}
	owner, ok := s.inspectOwner()
	if ok && !ownerCurrent(owner, s.App.BundledRuntimeHash) {
		s.Block(ExitActionRequired, "runtime_not_current")
		s.ownerAdvice(owner)
	}
}

func (s *session) checkDisk() bool {
	free, err := s.DiskFreeFn(s.root)
	s.Environment.DiskFreeBytes = free
	return !s.reject(err != nil, ExitFatal, "disk_space_unavailable") && !s.reject(free < diskMinimum, ExitFatal, "insufficient_disk_space")
}

func (s *session) localOptions() bootstrap.EnvironmentOptions {
	return bootstrap.EnvironmentOptions{Root: s.root, ProtectedStore: s.storeRoot()}
}

func (s *session) showPlan(plan bootstrap.Plan) {
	s.Components.Complete, s.Components.PlanDigest = plan.Complete(), plan.Digest()
	s.Artifacts.PlanDigest = s.Components.PlanDigest
	for _, item := range plan.Items {
		if slices.Contains(componentIDs, item.Requirement.ID) {
			s.Components.Items = append(s.Components.Items, componentItem{
				ID: item.Requirement.ID, Status: Known(string(item.Observation.Status), "available", "missing", "incompatible", "failed", "ready"),
				Reason:        Known(item.Observation.Reason, "missing", "incompatible", "digest_mismatch", "verification_failed", "policy_updated"),
				DownloadBytes: item.Requirement.DownloadBytes, InstalledBytes: item.Requirement.InstalledBytes,
			})
		}
	}
}

func (s *session) inspectOwner() (bootstrap.OwnerRuntimeStatus, bool) {
	var owner bootstrap.OwnerRuntimeStatus
	if !s.firstInstall() {
		owner.State = "stopped"
		if s.Environment.StoreMode == "uninitialized" {
			s.Daemon.State = owner.State
		}
		return owner, true
	}
	owner, err := s.InspectOwnerStatusFn(s.ctx, s.configPath, s.root, s.runtimeAssets)
	if err != nil {
		s.Block(ExitFatal, "owner_status_unavailable")
		return owner, false
	}
	s.Daemon.State = cmp.Or(Known(owner.State, "stopped", "starting", "ready", "stale_runtime", "stale_owner", "mismatch", "unknown"), "unknown")
	s.Daemon.OwnerLocked = owner.OwnerLocked
	s.Daemon.OwnerFingerprint = SafeHash(owner.OwnerFingerprint, false)
	s.Daemon.RunningRuntimeHash = SafeHash(owner.RunningRuntimeHash, true)
	s.Daemon.StaleVersionDetected = owner.StaleVersionDetected
	s.Daemon.GraphAssetsStale = owner.GraphAssetsStale
	s.Daemon.DeveloperCheckout = owner.DeveloperCheckout
	for name, value := range map[string]string{
		"gateway_url": cmp.Or(s.config.GatewayURL, s.config.Control.URL), "project_control_url": s.config.Control.URL, "completion_url": s.config.CompletionURL,
	} {
		if origin, err := daemon.ValidateLoopbackURL(value); err == nil {
			s.Daemon.Endpoints[name] = origin
		}
	}
	return owner, true
}

func (s *session) liveClient(owner bootstrap.OwnerRuntimeStatus) *controlplane.Client {
	if !owner.OwnerLocked || !oneOf(owner.State, "ready", "stale_runtime") || owner.OwnerPhase == "starting" {
		return nil
	}
	url, err := controlplane.ValidateLoopbackOrigin(s.config.Control.URL)
	if err != nil {
		return nil
	}
	if owner.Record != nil {
		if len(owner.Record.Endpoints) == 0 {
			return nil
		}
		boundURL, err := controlplane.ValidateLoopbackOrigin(owner.Record.Endpoints[0])
		if err != nil || boundURL != url {
			return nil
		}
	}
	cfg := s.config.Control
	cfg.URL = url
	return s.ControlClientFn(cfg)
}

func (s *session) requireClient() *controlplane.Client {
	owner, ok := s.inspectOwner()
	if !ok {
		return nil
	}
	if client := s.liveClient(owner); client != nil {
		return client
	}
	switch {
	case ownerStarting(owner):
		s.Busy("daemon_starting")
	case owner.State == "mismatch":
		s.Block(ExitNeedsReview, "owner_mismatch")
	case owner.OwnerLocked:
		s.Block(ExitNeedsReview, "control_origin_unavailable")
	default:
		s.startAdvice("daemon_stopped")
	}
	return nil
}

func controlError(err error) *controlplane.ControlError {
	var detail *controlplane.ControlError
	errors.As(err, &detail)
	return detail
}

func (s *session) controlOK(err error) bool {
	detail := controlError(err)
	switch {
	case err == nil:
		return true
	case detail != nil && detail.IsCode(409, "revision_conflict"):
		s.Block(ExitPreflightBlocked, "revision_conflict")
	case detail != nil && detail.IsPreMutationRejected():
		s.Block(ExitPreflightBlocked, "control_preflight_rejected")
	case detail != nil && detail.IsAuthDenied():
		s.Block(ExitFatal, "control_access_denied")
	default:
		s.Block(ExitPreflightBlocked, "control_request_failed")
	}
	return false
}

func (s *session) repairStaleDaemon() {
	owner, ok := s.inspectOwner()
	if !ok {
		return
	}
	s.Artifacts.OwnerFingerprint = s.Daemon.OwnerFingerprint
	if !s.restartOwnerReady(owner) {
		return
	}
	if !s.applying() || !owner.StaleVersionDetected {
		s.ownerAdvice(owner)
		return
	}
	if !s.matchFingerprint() {
		return
	}
	opts := s.localOptions()
	prepared, err := s.PrepareRuntimeForUpgradeFn(s.ctx, s.configPath, s.Executable, s.runtimeAssets, opts)
	switch {
	case errors.Is(err, bootstrap.ErrPreparationBusy):
		s.runtimeBusy("runtime_preparation_busy")
	case err != nil:
		s.ownerMutationError(err)
	default:
		s.ownerMutationError(s.RestartStaleOwnerFn(s.ctx, prepared, owner.OwnerFingerprint, s.runtimeAssets))
	}
}

func (s *session) matchFingerprint() bool {
	return !s.reject(s.Daemon.OwnerFingerprint == "" || s.get("owner-fingerprint") != s.Daemon.OwnerFingerprint, ExitPreflightBlocked, "owner_fingerprint_mismatch")
}

func (s *session) ownerMutationError(err error) {
	switch {
	case err == nil:
	case errors.Is(err, daemon.ErrOwnerFingerprintMismatch), errors.Is(err, daemon.ErrOwnerProcessChanged):
		s.Block(ExitPreflightBlocked, "owner_fingerprint_mismatch")
	case ownerBusy(err):
		s.runtimeBusy("owner_busy")
	case errors.Is(err, daemon.ErrRecoveryRefused):
		s.Block(ExitNeedsReview, "owner_recovery_refused")
	case errors.Is(err, daemon.ErrOwnerMismatch):
		s.Block(ExitFatal, "owner_mismatch")
	default:
		s.Block(ExitFatal, "owner_operation_failed")
	}
}

func ownerBusy(err error) bool {
	return errors.Is(err, daemon.ErrUpgradeLocked) || errors.Is(err, daemon.ErrOwnerBusy) || errors.Is(err, daemon.ErrOwnerLocked)
}

func (s *session) repairStaleOwner() {
	owner, ok := s.inspectOwner()
	if !ok {
		return
	}
	switch {
	case owner.OwnerLocked:
		s.runtimeBusy("owner_locked")
	case !owner.HasReceipt:
	case !s.applying():
		s.Block(ExitActionRequired, "stale_owner_receipt")
		s.action(confirmation, "repair", "stale-owner", "--apply")
	default:
		_, err := s.RecoverStaleOwnerFn(s.ctx, s.configPath)
		s.ownerMutationError(err)
	}
}

func (s *session) stop() {
	owner, ok := s.inspectOwner()
	if !ok {
		return
	}
	s.Artifacts.OwnerFingerprint = s.Daemon.OwnerFingerprint
	switch {
	case owner.State == "stopped":
		return
	case s.applying() && owner.DeveloperCheckout:
		s.Block(ExitFatal, "developer_checkout")
		return
	case ownerStarting(owner):
		s.runtimeBusy("daemon_starting")
		return
	case owner.State == "stale_owner" || owner.State == "mismatch":
		s.ownerAdvice(owner)
		return
	case !s.applying():
		s.Block(ExitActionRequired, "daemon_stop_confirmation_required")
		if s.Daemon.OwnerFingerprint != "" && !owner.DeveloperCheckout {
			s.action(confirmation, "stop", "--apply", "--owner-fingerprint", s.Daemon.OwnerFingerprint)
		}
		return
	}
	if !s.matchFingerprint() {
		return
	}
	err := s.StopOwnerBoundFn(s.ctx, daemon.StopOwnerOptions{
		StoreRoot: s.storeRoot(), ConfigPath: s.configPath, ExpectedFingerprint: owner.OwnerFingerprint,
		PID: owner.OwnerPID, Started: owner.OwnerStarted,
		ActivationLockPath: filepath.Join(s.storeRoot(), "first-install-activation.lock"),
	})
	if err != nil {
		s.ownerMutationError(err)
		return
	}
	if owner, ok := s.inspectOwner(); ok && (owner.OwnerLocked || owner.State != "stopped") {
		s.Block(ExitNeedsReview, "daemon_stop_unconfirmed")
	}
}

func (s *session) restartOwnerReady(owner bootstrap.OwnerRuntimeStatus) bool {
	switch {
	case owner.DeveloperCheckout:
		s.Block(ExitFatal, "developer_checkout")
		return false
	case ownerStarting(owner):
		s.runtimeBusy("daemon_starting")
		return false
	case owner.State == "mismatch":
		s.Block(ExitNeedsReview, "owner_mismatch")
		return false
	}
	return true
}

func (s *session) repairHooks() { s.configureHostHooks(agents.HostTraeIDE, true) }
func parse(command string, args []string) (options, bool) {
	o := options{values: map[string]string{}}
	spec := flagsFor(command)
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if !strings.HasPrefix(arg, "--") {
			if command != "repair" || o.repair != nil {
				return o, false
			}
			index := slices.IndexFunc(repairs, func(spec repairSpec) bool { return spec.target == arg })
			if index < 0 {
				return o, false
			}
			o.repair = &repairs[index]
			continue
		}
		name, value, inline := strings.Cut(arg[2:], "=")
		switch {
		case slices.Contains(spec.switches, name):
			if inline && value != "true" {
				return o, false
			}
			o.values[name] = "true"
		case slices.Contains(spec.values, name):
			if !inline {
				i++
				if i == len(args) || strings.HasPrefix(args[i], "-") {
					return o, false
				}
				value = args[i]
			}
			if old := o.get(name); value == "" || old != "" && old != value {
				return o, false
			}
			o.values[name] = value
		default:
			return o, false
		}
	}
	return o, o.valid(command)
}
